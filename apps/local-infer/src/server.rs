use std::collections::VecDeque;
use std::fs;
use std::future::Future;
use std::io::ErrorKind;
use std::net::SocketAddr;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use axum::Router;
use axum::extract::{DefaultBodyLimit, FromRequest, Multipart, State};
use axum::http::{HeaderMap, HeaderValue, Request, StatusCode, header};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, post};
use hyper::body::Incoming;
use hyper::service::service_fn;
use hyper_util::rt::TokioIo;
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use tokio::io::{AsyncWriteExt, BufWriter};
use tokio::net::{TcpListener, TcpStream};
use tokio::sync::oneshot;
use tokio::task::JoinSet;
use tower::ServiceExt;
use uuid::Uuid;

use crate::audio::{self, AudioError, MediaFormat};
use crate::config::{Config, SERVICE_IDENTITY};
use crate::engine::{InferenceService, TranscribeJob};
use crate::hotwords::parse_hotwords;
use crate::pipeline::{EngineError, ResponseFormat};

const MAX_TEXT_FIELD_BYTES: usize = 64 * 1024;
const DISCONNECT_POLL_INTERVAL: Duration = Duration::from_millis(15);
const RETRY_AFTER_SECONDS: &str = "5";

#[derive(Clone, Default)]
pub struct DisconnectProbe(Option<Arc<std::net::TcpStream>>);

impl DisconnectProbe {
    pub fn from_tokio_stream(stream: &TcpStream) -> Self {
        Self(clone_nonblocking_probe_socket(stream).map(Arc::new))
    }

    pub fn is_disconnected_now(&self) -> bool {
        let Some(sock) = &self.0 else {
            return false;
        };
        let mut buf = [0u8; 1];
        match sock.peek(&mut buf) {
            Ok(0) => true, // TCP FIN
            Ok(_) => false,
            Err(e) if e.kind() == ErrorKind::WouldBlock || e.kind() == ErrorKind::Interrupted => {
                false
            }
            Err(_) => true, // ECONNRESET / broken pipe / aborted
        }
    }
}

fn clone_nonblocking_probe_socket(stream: &TcpStream) -> Option<std::net::TcpStream> {
    #[cfg(unix)]
    {
        use std::os::fd::AsFd;
        let owned = stream.as_fd().try_clone_to_owned().ok()?;
        let std_sock = std::net::TcpStream::from(owned);
        std_sock.set_nonblocking(true).ok()?;
        Some(std_sock)
    }
    #[cfg(windows)]
    {
        use std::os::windows::io::AsSocket;
        let owned = stream.as_socket().try_clone_to_owned().ok()?;
        let std_sock = std::net::TcpStream::from(owned);
        std_sock.set_nonblocking(true).ok()?;
        Some(std_sock)
    }
    #[cfg(not(any(unix, windows)))]
    {
        let _ = stream;
        None
    }
}

async fn wait_for_disconnect_or_shutdown(probe: &DisconnectProbe, shutdown: &AtomicBool) {
    loop {
        if shutdown.load(Ordering::Acquire) || probe.is_disconnected_now() {
            return;
        }
        tokio::time::sleep(DISCONNECT_POLL_INTERVAL).await;
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum AcquireError {
    QueueFull,
    ClientDisconnected,
}

struct PromotedSlotGuard {
    limiter: Option<Arc<FifoLimiter>>,
}

impl Drop for PromotedSlotGuard {
    fn drop(&mut self) {
        if let Some(lim) = self.limiter.take() {
            lim.release_one();
        }
    }
}

struct WaiterEntry {
    id: u64,
    tx: oneshot::Sender<PromotedSlotGuard>,
}

struct LimiterInner {
    admitted: usize,
    active: usize,
    waiters: VecDeque<WaiterEntry>,
}

pub struct FifoLimiter {
    max_active: usize,
    max_queue_size: usize,
    next_id: AtomicU64,
    inner: Mutex<LimiterInner>,
}

pub struct AdmissionPermit {
    limiter: Option<Arc<FifoLimiter>>,
}

impl Drop for AdmissionPermit {
    fn drop(&mut self) {
        if let Some(lim) = self.limiter.take() {
            lim.release_admission();
        }
    }
}

pub struct ActivePermit {
    limiter: Option<Arc<FifoLimiter>>,
    _admission: AdmissionPermit,
}

impl Drop for ActivePermit {
    fn drop(&mut self) {
        if let Some(lim) = self.limiter.take() {
            lim.release_one();
        }
    }
}

struct WaiterGuard {
    limiter: Arc<FifoLimiter>,
    waiter_id: u64,
    armed: bool,
}

impl Drop for WaiterGuard {
    fn drop(&mut self) {
        if self.armed {
            self.limiter.cancel_waiter(self.waiter_id);
        }
    }
}

impl FifoLimiter {
    pub fn new(max_active: usize, max_queue_size: usize) -> Arc<Self> {
        Arc::new(Self {
            max_active: max_active.max(1),
            max_queue_size,
            next_id: AtomicU64::new(1),
            inner: Mutex::new(LimiterInner {
                admitted: 0,
                active: 0,
                waiters: VecDeque::new(),
            }),
        })
    }

    pub fn counts(&self) -> (usize, usize) {
        let guard = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        (guard.active, guard.waiters.len())
    }

    pub fn max_queue_size(&self) -> usize {
        self.max_queue_size
    }

    /// Atomically reserves total in-flight admission capacity (`1 + max_queue_size`)
    /// BEFORE creating temporary directories or streaming upload bodies so excess requests fail
    /// immediately with `503 Service Unavailable`.
    pub fn try_admit(self: &Arc<Self>) -> Result<AdmissionPermit, AcquireError> {
        let cap = self.max_active.saturating_add(self.max_queue_size);
        let mut guard = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        if guard.admitted >= cap {
            return Err(AcquireError::QueueFull);
        }
        guard.admitted += 1;
        Ok(AdmissionPermit {
            limiter: Some(Arc::clone(self)),
        })
    }

    fn release_admission(&self) {
        let mut guard = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        guard.admitted = guard.admitted.saturating_sub(1);
    }

    pub async fn acquire_active(
        self: &Arc<Self>,
        admission: AdmissionPermit,
        probe: &DisconnectProbe,
        shutdown: &AtomicBool,
    ) -> Result<ActivePermit, AcquireError> {
        if shutdown.load(Ordering::Acquire) || probe.is_disconnected_now() {
            return Err(AcquireError::ClientDisconnected);
        }

        let (mut rx, mut waiter_guard) = {
            let mut guard = self.inner.lock().unwrap_or_else(|e| e.into_inner());
            if guard.active < self.max_active {
                guard.active += 1;
                drop(guard);
                if shutdown.load(Ordering::Acquire) || probe.is_disconnected_now() {
                    self.release_one();
                    return Err(AcquireError::ClientDisconnected);
                }
                return Ok(ActivePermit {
                    limiter: Some(Arc::clone(self)),
                    _admission: admission,
                });
            }

            if guard.waiters.len() >= self.max_queue_size {
                return Err(AcquireError::QueueFull);
            }

            let id = self.next_id.fetch_add(1, Ordering::Relaxed);
            let (tx, rx) = oneshot::channel();
            guard.waiters.push_back(WaiterEntry { id, tx });
            (
                rx,
                WaiterGuard {
                    limiter: Arc::clone(self),
                    waiter_id: id,
                    armed: true,
                },
            )
        };

        let mut slot_guard = tokio::select! {
            biased;
            _ = wait_for_disconnect_or_shutdown(probe, shutdown) => {
                // If `release_one` already placed a `PromotedSlotGuard` into `rx`, dropping `rx`
                // on return automatically invokes `PromotedSlotGuard::drop` -> `release_one()`.
                return Err(AcquireError::ClientDisconnected);
            }
            res = &mut rx => {
                match res {
                    Ok(g) => g,
                    Err(_) => return Err(AcquireError::ClientDisconnected),
                }
            }
        };
        waiter_guard.armed = false;

        let permit = ActivePermit {
            limiter: slot_guard.limiter.take(),
            _admission: admission,
        };

        // Yield once and synchronously peek the socket to close the exact post-promotion race window:
        // never run inference for a client that disconnected right as its queue slot was promoted!
        tokio::task::yield_now().await;
        if shutdown.load(Ordering::Acquire) || probe.is_disconnected_now() {
            drop(permit);
            return Err(AcquireError::ClientDisconnected);
        }

        Ok(permit)
    }

    fn cancel_waiter(&self, waiter_id: u64) {
        let mut guard = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        if let Some(pos) = guard.waiters.iter().position(|w| w.id == waiter_id) {
            guard.waiters.remove(pos);
        }
    }

    fn release_one(self: &Arc<Self>) {
        loop {
            let next_tx = {
                let mut guard = self.inner.lock().unwrap_or_else(|e| e.into_inner());
                if let Some(entry) = guard.waiters.pop_front() {
                    Some(entry.tx)
                } else {
                    guard.active = guard.active.saturating_sub(1);
                    None
                }
            };

            match next_tx {
                None => return,
                Some(tx) => {
                    let guard = PromotedSlotGuard {
                        limiter: Some(Arc::clone(self)),
                    };
                    match tx.send(guard) {
                        Ok(()) => return,
                        Err(mut unreceived) => {
                            // Receiver already dropped before send: disarm Drop without `mem::forget`
                            // so `Arc<FifoLimiter>` releases cleanly while we try the next waiter.
                            unreceived.limiter = None;
                            continue;
                        }
                    }
                }
            }
        }
    }
}

struct RequestTempDir {
    path: PathBuf,
    cleaned: bool,
}

impl RequestTempDir {
    fn create(base_temp_dir: &Path) -> Result<Self, std::io::Error> {
        fs::create_dir_all(base_temp_dir)?;
        let dir = base_temp_dir.join(format!("req-{}", Uuid::new_v4()));
        fs::create_dir(&dir)?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let _ = fs::set_permissions(&dir, fs::Permissions::from_mode(0o700));
        }
        Ok(Self {
            path: dir,
            cleaned: false,
        })
    }

    fn path(&self) -> &Path {
        &self.path
    }

    fn cleanup_now(&mut self) {
        if !self.cleaned {
            match fs::remove_dir_all(&self.path) {
                Ok(()) => self.cleaned = true,
                Err(e) if e.kind() == ErrorKind::NotFound => self.cleaned = true,
                Err(e) => {
                    tracing::warn!(
                        path = %self.path.display(),
                        "failed to remove temporary request directory (will retry on drop): {e}"
                    );
                }
            }
        }
    }
}

impl Drop for RequestTempDir {
    fn drop(&mut self) {
        self.cleanup_now();
    }
}

struct CancelOnDrop {
    flag: Arc<AtomicBool>,
    armed: bool,
}

impl CancelOnDrop {
    fn new(flag: Arc<AtomicBool>) -> Self {
        Self { flag, armed: true }
    }
    fn disarm(&mut self) {
        self.armed = false;
    }
}

impl Drop for CancelOnDrop {
    fn drop(&mut self) {
        if self.armed {
            self.flag.store(true, Ordering::Release);
        }
    }
}

fn open_and_try_lock_exclusive(lock_path: &Path) -> Option<fs::File> {
    #[cfg(unix)]
    {
        use std::os::fd::AsRawFd;
        let file = fs::OpenOptions::new()
            .create(true)
            .read(true)
            .write(true)
            .truncate(false)
            .open(lock_path)
            .ok()?;
        let rc = unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) };
        (rc == 0).then_some(file)
    }
    #[cfg(windows)]
    {
        use std::os::windows::fs::OpenOptionsExt;
        fs::OpenOptions::new()
            .create(true)
            .read(true)
            .write(true)
            .truncate(false)
            .share_mode(0)
            .open(lock_path)
            .ok()
    }
    #[cfg(not(any(unix, windows)))]
    {
        fs::OpenOptions::new()
            .create(true)
            .read(true)
            .write(true)
            .truncate(false)
            .open(lock_path)
            .ok()
    }
}

/// Per-server-instance isolated temporary directory holding an exclusive OS file lock so
/// concurrent/duplicate startups sharing `server.temp_dir` never delete a live instance's uploads,
/// while dead crashed-instance directories are safely reclaimed on startup.
pub struct InstanceTempRoot {
    dir: PathBuf,
    _lock_file: fs::File,
}

impl InstanceTempRoot {
    fn initialize(base_temp_root: &Path) -> Result<Self, std::io::Error> {
        let base_existed = base_temp_root.exists();
        fs::create_dir_all(base_temp_root)?;
        if !base_existed {
            #[cfg(unix)]
            {
                use std::os::unix::fs::PermissionsExt;
                let _ = fs::set_permissions(base_temp_root, fs::Permissions::from_mode(0o700));
            }
        }

        // Sweep orphaned `inst-*` directories from crashed instances ONLY when their `.lock` is unlocked.
        let mut live_peer_detected = false;
        if let Ok(entries) = fs::read_dir(base_temp_root) {
            for entry in entries.flatten() {
                let path = entry.path();
                if !path.is_dir() {
                    continue;
                }
                let name = entry.file_name();
                let name_str = name.to_string_lossy();
                if name_str.starts_with("inst-") {
                    let lock_path = path.join(".lock");
                    if let Some(lock_guard) = open_and_try_lock_exclusive(&lock_path) {
                        drop(lock_guard);
                        let _ = fs::remove_dir_all(&path);
                    } else {
                        live_peer_detected = true;
                    }
                }
            }
        }

        // Sweep legacy top-level `req-*` leftovers only when no live peer instance shares this root.
        if !live_peer_detected && let Ok(entries) = fs::read_dir(base_temp_root) {
            for entry in entries.flatten() {
                if entry.file_name().to_string_lossy().starts_with("req-") {
                    let _ = fs::remove_dir_all(entry.path());
                }
            }
        }

        let inst_dir = base_temp_root.join(format!("inst-{}", Uuid::new_v4()));
        fs::create_dir(&inst_dir)?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let _ = fs::set_permissions(&inst_dir, fs::Permissions::from_mode(0o700));
        }
        let lock_file = open_and_try_lock_exclusive(&inst_dir.join(".lock")).ok_or_else(|| {
            std::io::Error::new(
                ErrorKind::AddrInUse,
                format!("failed to lock instance temp dir {}", inst_dir.display()),
            )
        })?;

        Ok(Self {
            dir: inst_dir,
            _lock_file: lock_file,
        })
    }

    pub fn path(&self) -> &Path {
        &self.dir
    }
}

impl Drop for InstanceTempRoot {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.dir);
    }
}

pub struct AppState {
    pub api_key: String,
    pub allow_unauthenticated_loopback: bool,
    pub voiceprint_model_id: String,
    pub temp_dir: PathBuf,
    pub instance_temp: InstanceTempRoot,
    pub max_upload_bytes: u64,
    pub upload_timeout: Duration,
    pub ffmpeg_bin: String,
    pub limiter: Arc<FifoLimiter>,
    pub shutdown_flag: Arc<AtomicBool>,
    pub engine: Arc<dyn InferenceService>,
}

impl AppState {
    pub fn new(
        cfg: &Config,
        engine: Arc<dyn InferenceService>,
    ) -> Result<Arc<Self>, std::io::Error> {
        let instance_temp = InstanceTempRoot::initialize(&cfg.server.temp_dir)?;
        Ok(Arc::new(Self {
            api_key: cfg.auth.api_key.clone(),
            allow_unauthenticated_loopback: cfg.is_loopback_no_key(),
            voiceprint_model_id: cfg.models.voiceprint_model_id.clone(),
            temp_dir: cfg.server.temp_dir.clone(),
            instance_temp,
            max_upload_bytes: cfg.server.max_upload_bytes,
            upload_timeout: Duration::from_secs(cfg.server.upload_timeout_sec),
            ffmpeg_bin: cfg.server.ffmpeg_bin.clone(),
            limiter: FifoLimiter::new(1, cfg.server.max_queue_size),
            shutdown_flag: Arc::new(AtomicBool::new(false)),
            engine,
        }))
    }
}

pub fn build_router(state: Arc<AppState>) -> Router {
    let max_body = usize::try_from(state.max_upload_bytes).unwrap_or(usize::MAX);
    Router::new()
        .route("/healthz", get(handle_healthz))
        .route("/v1/audio/transcriptions", post(handle_transcriptions))
        .layer(DefaultBodyLimit::max(max_body))
        .with_state(state)
}

pub async fn serve_with_shutdown<F>(
    listener: TcpListener,
    state: Arc<AppState>,
    shutdown: F,
) -> Result<(), std::io::Error>
where
    F: Future<Output = ()> + Send + 'static,
{
    let app = build_router(Arc::clone(&state));
    tokio::pin!(shutdown);
    let mut conn_tasks = JoinSet::new();

    loop {
        tokio::select! {
            _ = &mut shutdown => {
                tracing::info!("shutdown signal received; stopping HTTP listener and active workers");
                state.shutdown_flag.store(true, Ordering::Release);
                state.engine.signal_shutdown();
                break;
            }
            Some(_) = conn_tasks.join_next(), if !conn_tasks.is_empty() => {}
            accept_res = listener.accept() => {
                let (stream, peer_addr) = match accept_res {
                    Ok(pair) => pair,
                    Err(err) => {
                        tracing::warn!("TCP accept error: {err}");
                        continue;
                    }
                };
                let _ = stream.set_nodelay(true);
                let probe = DisconnectProbe::from_tokio_stream(&stream);
                let io = TokioIo::new(stream);
                let app_clone = app.clone();

                conn_tasks.spawn(async move {
                    let svc = service_fn(move |mut req: Request<Incoming>| {
                        req.extensions_mut().insert(probe.clone());
                        req.extensions_mut().insert(peer_addr);
                        let router = app_clone.clone();
                        async move { router.oneshot(req).await }
                    });
                    if let Err(err) = hyper::server::conn::http1::Builder::new()
                        .keep_alive(true)
                        .serve_connection(io, svc)
                        .await
                    {
                        tracing::debug!(%peer_addr, "HTTP connection closed: {err}");
                    }
                });
            }
        }
    }

    let drain_deadline = tokio::time::sleep(Duration::from_secs(2));
    tokio::pin!(drain_deadline);
    loop {
        if conn_tasks.is_empty() {
            break;
        }
        tokio::select! {
            _ = &mut drain_deadline => {
                conn_tasks.abort_all();
                break;
            }
            res = conn_tasks.join_next() => {
                if res.is_none() {
                    break;
                }
            }
        }
    }
    Ok(())
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct HealthResponse {
    pub service: String,
    pub status: String,
    pub device: String,
    pub asr_backend: String,
    pub diarizer_backend: String,
    pub vad_backend: String,
    pub models_loaded: bool,
    pub active_jobs: usize,
    pub queued_jobs: usize,
    pub max_queue_size: usize,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub voiceprint_model_id: Option<String>,
}

async fn handle_healthz(State(state): State<Arc<AppState>>) -> impl IntoResponse {
    let snap = state.engine.health_snapshot();
    let (active_jobs, queued_jobs) = state.limiter.counts();
    let voiceprint_model_id = (!state.voiceprint_model_id.is_empty())
        .then(|| state.voiceprint_model_id.clone());
    let body = HealthResponse {
        service: SERVICE_IDENTITY.to_owned(),
        status: "ok".to_owned(),
        device: snap.device,
        asr_backend: snap.asr_backend,
        diarizer_backend: snap.diarizer_backend,
        vad_backend: snap.vad_backend,
        models_loaded: snap.models_loaded,
        active_jobs,
        queued_jobs,
        max_queue_size: state.limiter.max_queue_size(),
        voiceprint_model_id,
    };
    (StatusCode::OK, axum::Json(body))
}

#[derive(Debug, Serialize)]
struct OpenAiErrorEnvelope {
    error: OpenAiErrorDetail,
}

#[derive(Debug, Serialize)]
struct OpenAiErrorDetail {
    message: String,
    #[serde(rename = "type")]
    error_type: &'static str,
}

fn error_response(
    status: StatusCode,
    error_type: &'static str,
    message: impl Into<String>,
) -> Response {
    let payload = OpenAiErrorEnvelope {
        error: OpenAiErrorDetail {
            message: message.into(),
            error_type,
        },
    };
    (status, axum::Json(payload)).into_response()
}

fn busy_503_response() -> Response {
    let mut resp = error_response(
        StatusCode::SERVICE_UNAVAILABLE,
        "server_busy",
        "inference worker and queue are saturated; retry after backoff",
    );
    resp.headers_mut().insert(
        header::RETRY_AFTER,
        HeaderValue::from_static(RETRY_AFTER_SECONDS),
    );
    resp
}

fn client_closed_499_response() -> Response {
    let status = StatusCode::from_u16(499).unwrap_or(StatusCode::BAD_REQUEST);
    error_response(status, "client_closed_request", "client disconnected")
}

/// Constant-time Bearer token comparison over SHA-256 digests so neither token contents nor
/// secret length leak through timing side channels.
pub fn verify_bearer_token(headers: &HeaderMap, expected_api_key: &str) -> bool {
    let Some(raw_val) = headers.get(header::AUTHORIZATION) else {
        return false;
    };
    let Ok(header_str) = raw_val.to_str() else {
        return false;
    };
    let trimmed = header_str.trim();
    let Some((scheme, rest)) = trimmed.split_once(' ') else {
        return false;
    };
    if !scheme.eq_ignore_ascii_case("Bearer") {
        return false;
    }
    let provided = rest.trim();
    if provided.is_empty() || expected_api_key.is_empty() {
        return false;
    }

    let expected_hash = Sha256::digest(expected_api_key.as_bytes());
    let provided_hash = Sha256::digest(provided.as_bytes());

    let mut diff = 0u8;
    for (&a, &b) in expected_hash.iter().zip(provided_hash.iter()) {
        diff |= std::hint::black_box(a ^ b);
    }
    std::hint::black_box(diff) == 0
}

struct ParsedUpload {
    file_path: PathBuf,
    media_format: MediaFormat,
    response_format: ResponseFormat,
    language: Option<String>,
    prompt: Option<String>,
}

async fn handle_transcriptions(
    State(state): State<Arc<AppState>>,
    req: Request<axum::body::Body>,
) -> Response {
    let t_req = Instant::now();
    let probe = req
        .extensions()
        .get::<DisconnectProbe>()
        .cloned()
        .unwrap_or_default();
    let peer = req.extensions().get::<SocketAddr>().copied();

    // 1. Constant-time Bearer token check BEFORE touching disk, body, or queue.
    //    Skipped ONLY when loopback zero-config mode is active (loopback listen_addr + empty api_key).
    if !(state.allow_unauthenticated_loopback && state.api_key.is_empty())
        && !verify_bearer_token(req.headers(), &state.api_key)
    {
        return error_response(
            StatusCode::UNAUTHORIZED,
            "authentication_error",
            "missing or invalid Authorization Bearer token",
        );
    }

    // 2. Early Content-Length check against max_upload_bytes.
    if let Some(cl_val) = req.headers().get(header::CONTENT_LENGTH) {
        match cl_val
            .to_str()
            .ok()
            .and_then(|s| s.trim().parse::<u64>().ok())
        {
            Some(cl) if cl > state.max_upload_bytes => {
                return error_response(
                    StatusCode::PAYLOAD_TOO_LARGE,
                    "invalid_request_error",
                    format!(
                        "upload Content-Length {cl} exceeds max_upload_bytes ({})",
                        state.max_upload_bytes
                    ),
                );
            }
            None => {
                return error_response(
                    StatusCode::BAD_REQUEST,
                    "invalid_request_error",
                    "malformed Content-Length header",
                );
            }
            _ => {}
        }
    }

    // 3. Validate Content-Type is multipart/form-data before extracting Multipart.
    let is_multipart = req
        .headers()
        .get(header::CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .is_some_and(|ct| {
            ct.trim_start()
                .to_ascii_lowercase()
                .starts_with("multipart/form-data")
        });
    if !is_multipart {
        return error_response(
            StatusCode::UNSUPPORTED_MEDIA_TYPE,
            "invalid_request_error",
            "Content-Type must be multipart/form-data",
        );
    }

    // 4. Reserve bounded server admission capacity (`1 + max_queue_size`) BEFORE
    //    creating temp dirs or streaming uploads so excess concurrent callers get immediate 503.
    let admission = match state.limiter.try_admit() {
        Ok(adm) => adm,
        Err(AcquireError::QueueFull) => return busy_503_response(),
        Err(AcquireError::ClientDisconnected) => return client_closed_499_response(),
    };

    // 5. Create isolated per-request directory under instance temp root (unconditionally deleted on drop).
    let mut req_temp_dir = match RequestTempDir::create(state.instance_temp.path()) {
        Ok(d) => d,
        Err(err) => {
            tracing::error!("failed to create request temp dir: {err}");
            return error_response(
                StatusCode::INTERNAL_SERVER_ERROR,
                "server_error",
                "failed to initialize temporary upload storage",
            );
        }
    };

    let multipart = match Multipart::from_request(req, &state).await {
        Ok(mp) => mp,
        Err(rej) => {
            if rej.status() == StatusCode::PAYLOAD_TOO_LARGE {
                return error_response(
                    StatusCode::PAYLOAD_TOO_LARGE,
                    "invalid_request_error",
                    format!(
                        "upload exceeds max_upload_bytes ({} bytes)",
                        state.max_upload_bytes
                    ),
                );
            }
            return error_response(
                StatusCode::BAD_REQUEST,
                "invalid_request_error",
                format!("invalid multipart request: {}", rej.body_text()),
            );
        }
    };

    // 6. Stream multipart upload directly to disk with upload_timeout_sec & max_upload_bytes bounds.
    let upload_outcome = tokio::time::timeout(
        state.upload_timeout,
        stream_multipart_to_disk(
            multipart,
            req_temp_dir.path(),
            state.max_upload_bytes,
            &probe,
            &state.shutdown_flag,
        ),
    )
    .await;

    let parsed = match upload_outcome {
        Err(_) => {
            tracing::warn!(?peer, "multipart upload timed out");
            return error_response(
                StatusCode::REQUEST_TIMEOUT,
                "request_timeout",
                format!(
                    "upload exceeded upload_timeout_sec ({}s)",
                    state.upload_timeout.as_secs()
                ),
            );
        }
        Ok(Err(resp)) => return resp,
        Ok(Ok(p)) => p,
    };

    if state.shutdown_flag.load(Ordering::Acquire) || probe.is_disconnected_now() {
        tracing::info!(?peer, "client disconnected immediately after upload");
        return client_closed_499_response();
    }

    // 7. Acquire active execution slot (or wait in FIFO queue).
    let permit = match state
        .limiter
        .acquire_active(admission, &probe, &state.shutdown_flag)
        .await
    {
        Ok(permit) => permit,
        Err(AcquireError::QueueFull) => return busy_503_response(),
        Err(AcquireError::ClientDisconnected) => {
            tracing::info!(
                ?peer,
                "client disconnected while waiting in inference queue"
            );
            return client_closed_499_response();
        }
    };

    let cancel_flag = Arc::new(AtomicBool::new(false));
    let mut cancel_guard = CancelOnDrop::new(Arc::clone(&cancel_flag));

    // 8. Decode audio to 16 kHz mono f32 PCM via cancellable async decoder while holding `permit`
    //    and `req_temp_dir`, killing & reaping `ffmpeg` before releasing either on disconnect.
    let decode_res = {
        let decode_fut = audio::decode_audio_16k_mono_async(
            &parsed.file_path,
            parsed.media_format,
            &state.ffmpeg_bin,
            &cancel_flag,
            state.upload_timeout,
        );
        tokio::pin!(decode_fut);
        tokio::select! {
            biased;
            _ = wait_for_disconnect_or_shutdown(&probe, &state.shutdown_flag) => {
                cancel_flag.store(true, Ordering::Release);
                let _ = (&mut decode_fut).await;
                req_temp_dir.cleanup_now();
                cancel_guard.disarm();
                tracing::info!(?peer, "aborted in-flight audio decode due to disconnect/shutdown");
                return client_closed_499_response();
            }
            r = &mut decode_fut => r,
        }
    };

    // Zero retention: remove uploaded file from disk immediately once decoded (Drop is also armed as backup).
    req_temp_dir.cleanup_now();

    let decoded_audio = match decode_res {
        Err(AudioError::Cancelled) => {
            cancel_guard.disarm();
            return client_closed_499_response();
        }
        Err(AudioError::UnsupportedMediaType(msg)) => {
            cancel_guard.disarm();
            return error_response(
                StatusCode::UNSUPPORTED_MEDIA_TYPE,
                "invalid_request_error",
                msg,
            );
        }
        Err(AudioError::PayloadTooLarge(msg)) => {
            cancel_guard.disarm();
            return error_response(StatusCode::PAYLOAD_TOO_LARGE, "invalid_request_error", msg);
        }
        Err(AudioError::InvalidAudio(msg)) => {
            cancel_guard.disarm();
            return error_response(StatusCode::BAD_REQUEST, "invalid_request_error", msg);
        }
        Err(AudioError::DecodeTimeout(msg))
        | Err(AudioError::DecoderUnavailable(msg))
        | Err(AudioError::StorageIo(msg)) => {
            cancel_guard.disarm();
            tracing::error!("{msg}");
            return error_response(StatusCode::INTERNAL_SERVER_ERROR, "server_error", msg);
        }
        Ok(audio) => audio,
    };

    if state.shutdown_flag.load(Ordering::Acquire) || probe.is_disconnected_now() {
        cancel_guard.disarm();
        tracing::info!(?peer, "client disconnected before inference dispatch");
        return client_closed_499_response();
    }

    let hotwords = parse_hotwords(parsed.prompt.as_deref());
    let audio_dur = decoded_audio.duration_sec;
    let resp_fmt = parsed.response_format;
    // Move `permit` into `TranscribeJob` so the concurrency slot is held until the GPU worker
    // genuinely finishes (or finishes aborting/killing child if the client disconnects).
    let mut gpu_rx = state.engine.transcribe(TranscribeJob {
        audio: decoded_audio,
        format: resp_fmt,
        language: parsed.language,
        hotwords,
        cancel: Arc::clone(&cancel_flag),
        permit: Some(permit),
    });

    // 9. Monitor client disconnect or server shutdown while GPU inference runs.
    let infer_result = tokio::select! {
        biased;
        _ = wait_for_disconnect_or_shutdown(&probe, &state.shutdown_flag) => {
            cancel_flag.store(true, Ordering::Release);
            let _ = (&mut gpu_rx).await;
            cancel_guard.disarm();
            tracing::info!(?peer, "aborted in-flight inference due to client disconnect/shutdown (499)");
            return client_closed_499_response();
        }
        res = &mut gpu_rx => res,
    };
    cancel_guard.disarm();

    match infer_result {
        Err(_) => error_response(
            StatusCode::INTERNAL_SERVER_ERROR,
            "server_error",
            "inference worker dropped response channel",
        ),
        Ok(Err(EngineError::Cancelled)) => client_closed_499_response(),
        Ok(Err(EngineError::UnsupportedLanguage(lang))) => error_response(
            StatusCode::BAD_REQUEST,
            "invalid_request_error",
            format!("unsupported language code: {lang:?}"),
        ),
        Ok(Err(EngineError::Internal(msg))) => {
            tracing::error!("inference failed: {msg}");
            error_response(StatusCode::INTERNAL_SERVER_ERROR, "server_error", msg)
        }
        Ok(Ok((transcript, metrics))) => {
            let total_sec = t_req.elapsed().as_secs_f64();
            let rtf = if audio_dur > 0.0 {
                total_sec / audio_dur
            } else {
                0.0
            };
            tracing::info!(
                format = ?resp_fmt,
                audio_sec = format!("{audio_dur:.2}"),
                total_sec = format!("{total_sec:.3}"),
                rtf = format!("{rtf:.4}"),
                vad_ms = format!("{:.1}", metrics.vad_ms),
                asr_ms = format!("{:.1}", metrics.asr_ms),
                diar_ms = format!("{:.1}", metrics.diar_ms),
                align_ms = format!("{:.1}", metrics.align_ms),
                chunks = metrics.vad_chunks,
                retranscribed = metrics.retranscribed_slices,
                segments = transcript.segments.len(),
                "completed transcription"
            );
            (StatusCode::OK, axum::Json(transcript)).into_response()
        }
    }
}

async fn stream_multipart_to_disk(
    mut multipart: Multipart,
    temp_dir: &Path,
    max_upload_bytes: u64,
    probe: &DisconnectProbe,
    shutdown: &AtomicBool,
) -> Result<ParsedUpload, Response> {
    let mut total_streamed_bytes = 0u64;
    let mut saved_file: Option<(PathBuf, MediaFormat, u64)> = None;
    let mut model: Option<String> = None;
    let mut response_format_raw: Option<String> = None;
    let mut language: Option<String> = None;
    let mut prompt: Option<String> = None;

    loop {
        if shutdown.load(Ordering::Acquire) || probe.is_disconnected_now() {
            return Err(client_closed_499_response());
        }

        let field_opt = match multipart.next_field().await {
            Ok(opt) => opt,
            Err(err) => {
                return Err(classify_multipart_err(
                    &err,
                    max_upload_bytes,
                    probe,
                    shutdown,
                ));
            }
        };

        let Some(mut field) = field_opt else {
            break;
        };

        let field_name = field.name().unwrap_or("").to_owned();
        if field_name == "file" {
            if saved_file.is_some() {
                return Err(error_response(
                    StatusCode::BAD_REQUEST,
                    "invalid_request_error",
                    "duplicate 'file' field in multipart form",
                ));
            }

            let file_name = field.file_name().map(ToOwned::to_owned);
            let content_type = field.content_type().map(ToOwned::to_owned);
            let media_fmt =
                match audio::validate_media_type(file_name.as_deref(), content_type.as_deref()) {
                    Ok(fmt) => fmt,
                    Err(AudioError::UnsupportedMediaType(msg)) => {
                        return Err(error_response(
                            StatusCode::UNSUPPORTED_MEDIA_TYPE,
                            "invalid_request_error",
                            msg,
                        ));
                    }
                    Err(other) => {
                        return Err(error_response(
                            StatusCode::BAD_REQUEST,
                            "invalid_request_error",
                            other.to_string(),
                        ));
                    }
                };

            let dest_path = temp_dir.join(format!("upload.{}", media_fmt.extension()));
            let out_file = tokio::fs::File::create(&dest_path).await.map_err(|e| {
                tracing::error!("failed to create temp upload file: {e}");
                error_response(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    "server_error",
                    "failed to write temporary upload file",
                )
            })?;
            let mut writer = BufWriter::with_capacity(128 * 1024, out_file);
            let mut file_bytes = 0u64;

            loop {
                match field.chunk().await {
                    Ok(Some(chunk)) => {
                        let len = chunk.len() as u64;
                        total_streamed_bytes = total_streamed_bytes.saturating_add(len);
                        file_bytes = file_bytes.saturating_add(len);
                        if total_streamed_bytes > max_upload_bytes {
                            return Err(error_response(
                                StatusCode::PAYLOAD_TOO_LARGE,
                                "invalid_request_error",
                                format!(
                                    "upload exceeds max_upload_bytes ({max_upload_bytes} bytes)"
                                ),
                            ));
                        }
                        writer.write_all(&chunk).await.map_err(|e| {
                            tracing::error!("disk write failed during upload: {e}");
                            error_response(
                                StatusCode::INTERNAL_SERVER_ERROR,
                                "server_error",
                                "disk write error during upload",
                            )
                        })?;
                    }
                    Ok(None) => break,
                    Err(err) => {
                        return Err(classify_multipart_err(
                            &err,
                            max_upload_bytes,
                            probe,
                            shutdown,
                        ));
                    }
                }
            }

            writer.flush().await.map_err(|e| {
                tracing::error!("disk flush failed during upload: {e}");
                error_response(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    "server_error",
                    "disk flush error during upload",
                )
            })?;

            if file_bytes == 0 {
                return Err(error_response(
                    StatusCode::BAD_REQUEST,
                    "invalid_request_error",
                    "uploaded audio file is empty (0 bytes)",
                ));
            }
            saved_file = Some((dest_path, media_fmt, file_bytes));
        } else {
            let mut field_buf = Vec::new();
            loop {
                match field.chunk().await {
                    Ok(Some(chunk)) => {
                        total_streamed_bytes =
                            total_streamed_bytes.saturating_add(chunk.len() as u64);
                        if total_streamed_bytes > max_upload_bytes {
                            return Err(error_response(
                                StatusCode::PAYLOAD_TOO_LARGE,
                                "invalid_request_error",
                                format!(
                                    "upload exceeds max_upload_bytes ({max_upload_bytes} bytes)"
                                ),
                            ));
                        }
                        if field_buf.len() + chunk.len() > MAX_TEXT_FIELD_BYTES {
                            return Err(error_response(
                                StatusCode::BAD_REQUEST,
                                "invalid_request_error",
                                format!(
                                    "form field {field_name:?} exceeds {MAX_TEXT_FIELD_BYTES}-byte limit"
                                ),
                            ));
                        }
                        field_buf.extend_from_slice(&chunk);
                    }
                    Ok(None) => break,
                    Err(err) => {
                        return Err(classify_multipart_err(
                            &err,
                            max_upload_bytes,
                            probe,
                            shutdown,
                        ));
                    }
                }
            }

            let val = String::from_utf8_lossy(&field_buf).into_owned();
            match field_name.as_str() {
                "model" => model = Some(val),
                "response_format" => response_format_raw = Some(val),
                "language" => language = Some(val),
                "prompt" => prompt = Some(val),
                _ => {}
            }
        }
    }

    let Some((file_path, media_format, _)) = saved_file else {
        return Err(error_response(
            StatusCode::BAD_REQUEST,
            "invalid_request_error",
            "missing required 'file' field in multipart form",
        ));
    };

    let Some(model_str) = model.map(|m| m.trim().to_owned()).filter(|m| !m.is_empty()) else {
        return Err(error_response(
            StatusCode::BAD_REQUEST,
            "invalid_request_error",
            "missing required 'model' field in multipart form",
        ));
    };
    let _ = model_str;

    let response_format = match ResponseFormat::parse_opt(response_format_raw.as_deref()) {
        Ok(fmt) => fmt,
        Err(msg) => {
            return Err(error_response(
                StatusCode::BAD_REQUEST,
                "invalid_request_error",
                msg,
            ));
        }
    };

    Ok(ParsedUpload {
        file_path,
        media_format,
        response_format,
        language,
        prompt,
    })
}

fn classify_multipart_err(
    err: &axum::extract::multipart::MultipartError,
    max_upload_bytes: u64,
    probe: &DisconnectProbe,
    shutdown: &AtomicBool,
) -> Response {
    if err.status() == StatusCode::PAYLOAD_TOO_LARGE {
        return error_response(
            StatusCode::PAYLOAD_TOO_LARGE,
            "invalid_request_error",
            format!("upload exceeds max_upload_bytes ({max_upload_bytes} bytes)"),
        );
    }
    if shutdown.load(Ordering::Acquire)
        || probe.is_disconnected_now()
        || is_transport_disconnect_err(err)
    {
        return client_closed_499_response();
    }
    error_response(
        StatusCode::BAD_REQUEST,
        "invalid_request_error",
        format!("malformed multipart stream: {}", err.body_text()),
    )
}

fn is_transport_disconnect_err(err: &axum::extract::multipart::MultipartError) -> bool {
    let msg = format!("{err:?} {}", err.body_text()).to_ascii_lowercase();
    msg.contains("connection reset")
        || msg.contains("broken pipe")
        || msg.contains("connection closed before message completed")
        || msg.contains("error reading a body from connection")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn fifo_limiter_closed_waiter_promotion_never_leaks_arc_or_slot() {
        let limiter = FifoLimiter::new(1, 1);
        let weak = Arc::downgrade(&limiter);

        let adm1 = limiter.try_admit().unwrap();
        let adm2 = limiter.try_admit().unwrap();
        assert!(matches!(limiter.try_admit(), Err(AcquireError::QueueFull)));

        // Simulate active slot held + a queued waiter whose receiver was already dropped before promotion:
        let (tx_dead, rx_dead) = oneshot::channel::<PromotedSlotGuard>();
        drop(rx_dead);
        {
            let mut g = limiter.inner.lock().unwrap();
            g.active = 1;
            g.waiters.push_back(WaiterEntry { id: 1, tx: tx_dead });
        }
        let active_permit = ActivePermit {
            limiter: Some(Arc::clone(&limiter)),
            _admission: adm1,
        };
        drop(active_permit);
        drop(adm2);

        assert_eq!(limiter.counts(), (0, 0));
        assert_eq!(Arc::strong_count(&limiter), 1);
        drop(limiter);
        assert!(weak.upgrade().is_none(), "FifoLimiter Arc leaked");
    }
}
