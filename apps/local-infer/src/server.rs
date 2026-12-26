use std::collections::{HashMap, HashSet, VecDeque};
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

use crate::audio::{
    self, AudioError, DecodedAudio, MAX_VOICEPRINT_SLICE_SAMPLES, MediaFormat, TARGET_SAMPLE_RATE,
    VAD_CHUNK_OVERLAP_SAMPLES, VAD_CHUNK_SAMPLES,
};
use crate::config::{Config, PipelineConfig, SERVICE_IDENTITY};
use crate::engine::{
    InferenceService, SpeakerEmbeddingsJob, SpeakerSlicePcm, TranscribeJob, VadChunkJob,
    VadResponse, stitch_vad_segments,
};
use crate::hotwords::parse_hotwords;
use crate::pipeline::{
    EngineError, ResponseFormat, compute_span_loudness, filter_nearfield_spans_ms,
};
use crate::voiceprint::{MAX_SPEAKER_SLICES, SpeakerSlicesMeta, resolve_voiceprint_model_id};

const MAX_TEXT_FIELD_BYTES: usize = 64 * 1024;
const MAX_META_FIELD_BYTES: usize = 256 * 1024;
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

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum InterruptReason {
    ServerShutdown,
    ClientDisconnected,
}

fn check_interrupt_now(probe: &DisconnectProbe, shutdown: &AtomicBool) -> Option<InterruptReason> {
    if shutdown.load(Ordering::Acquire) {
        Some(InterruptReason::ServerShutdown)
    } else if probe.is_disconnected_now() {
        Some(InterruptReason::ClientDisconnected)
    } else {
        None
    }
}

async fn wait_for_disconnect_or_shutdown(
    probe: &DisconnectProbe,
    shutdown: &AtomicBool,
) -> InterruptReason {
    loop {
        if let Some(reason) = check_interrupt_now(probe, shutdown) {
            return reason;
        }
        tokio::time::sleep(DISCONNECT_POLL_INTERVAL).await;
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum AcquireError {
    QueueFull,
    ClientDisconnected,
    ServerShutdown,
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
        if let Some(reason) = check_interrupt_now(probe, shutdown) {
            return Err(match reason {
                InterruptReason::ServerShutdown => AcquireError::ServerShutdown,
                InterruptReason::ClientDisconnected => AcquireError::ClientDisconnected,
            });
        }

        let (mut rx, mut waiter_guard) = {
            let mut guard = self.inner.lock().unwrap_or_else(|e| e.into_inner());
            if guard.active < self.max_active {
                guard.active += 1;
                drop(guard);
                if let Some(reason) = check_interrupt_now(probe, shutdown) {
                    self.release_one();
                    return Err(match reason {
                        InterruptReason::ServerShutdown => AcquireError::ServerShutdown,
                        InterruptReason::ClientDisconnected => AcquireError::ClientDisconnected,
                    });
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
            reason = wait_for_disconnect_or_shutdown(probe, shutdown) => {
                // If `release_one` already placed a `PromotedSlotGuard` into `rx`, dropping `rx`
                // on return automatically invokes `PromotedSlotGuard::drop` -> `release_one()`.
                return Err(match reason {
                    InterruptReason::ServerShutdown => AcquireError::ServerShutdown,
                    InterruptReason::ClientDisconnected => AcquireError::ClientDisconnected,
                });
            }
            res = &mut rx => {
                match res {
                    Ok(g) => g,
                    Err(_) => {
                        return Err(if shutdown.load(Ordering::Acquire) {
                            AcquireError::ServerShutdown
                        } else {
                            AcquireError::ClientDisconnected
                        });
                    }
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
        if let Some(reason) = check_interrupt_now(probe, shutdown) {
            drop(permit);
            return Err(match reason {
                InterruptReason::ServerShutdown => AcquireError::ServerShutdown,
                InterruptReason::ClientDisconnected => AcquireError::ClientDisconnected,
            });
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
    pub fn initialize(base_temp_root: &Path) -> Result<Self, std::io::Error> {
        let base_existed = base_temp_root.exists();
        fs::create_dir_all(base_temp_root)?;
        if !base_existed {
            #[cfg(unix)]
            {
                use std::os::unix::fs::PermissionsExt;
                let _ = fs::set_permissions(base_temp_root, fs::Permissions::from_mode(0o700));
            }
        }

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
    pub voiceprint_model_id: Option<String>,
    pub runtime_snapshot: HealthRuntimeSnapshot,
    pub pipeline_snapshot: HealthPipelineSnapshot,
    pub pipeline_cfg: PipelineConfig,
    pub default_vad_threshold: f64,
    pub vad_min_silence_ms: i32,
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
        Ok(Self::new_with_temp_root(cfg, engine, instance_temp))
    }

    pub fn new_with_temp_root(
        cfg: &Config,
        engine: Arc<dyn InferenceService>,
        instance_temp: InstanceTempRoot,
    ) -> Arc<Self> {
        let voiceprint_model_id = resolve_voiceprint_model_id(
            &cfg.models.voiceprint_model_id,
            cfg.models.voiceprint_path.as_deref(),
            &cfg.models.voiceprint_file,
        );
        Arc::new(Self {
            api_key: cfg.auth.api_key.clone(),
            allow_unauthenticated_loopback: cfg.is_loopback_no_key(),
            voiceprint_model_id,
            runtime_snapshot: HealthRuntimeSnapshot::from_config(cfg),
            pipeline_snapshot: HealthPipelineSnapshot::from_config(&cfg.pipeline),
            pipeline_cfg: cfg.pipeline.clone(),
            default_vad_threshold: cfg.pipeline.vad_threshold,
            vad_min_silence_ms: cfg.pipeline.vad_min_silence_ms,
            temp_dir: cfg.server.temp_dir.clone(),
            instance_temp,
            max_upload_bytes: cfg.server.max_upload_bytes,
            upload_timeout: Duration::from_secs(cfg.server.upload_timeout_sec),
            ffmpeg_bin: cfg.server.ffmpeg_bin.clone(),
            limiter: FifoLimiter::new(1, cfg.server.max_queue_size),
            shutdown_flag: Arc::new(AtomicBool::new(false)),
            engine,
        })
    }
}

pub fn build_router(state: Arc<AppState>) -> Router {
    let max_body = usize::try_from(state.max_upload_bytes).unwrap_or(usize::MAX);
    Router::new()
        .route("/healthz", get(handle_healthz))
        .route("/v1/audio/transcriptions", post(handle_transcriptions))
        .route("/v1/audio/vad", post(handle_vad))
        .route(
            "/v1/audio/speaker-embeddings",
            post(handle_speaker_embeddings),
        )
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

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct HealthRuntimeSnapshot {
    pub backend: String,
    pub threads: i32,
    pub preload: bool,
    pub idle_unload_sec: u64,
    pub max_upload_bytes: u64,
    pub upload_timeout_sec: u64,
    pub auto_download: bool,
}

impl HealthRuntimeSnapshot {
    pub fn from_config(cfg: &Config) -> Self {
        Self {
            backend: cfg.models.backend.as_str().to_owned(),
            threads: cfg.models.threads,
            preload: cfg.server.preload,
            idle_unload_sec: cfg.server.idle_unload_sec,
            max_upload_bytes: cfg.server.max_upload_bytes,
            upload_timeout_sec: cfg.server.upload_timeout_sec,
            auto_download: cfg.models.auto_download,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct HealthPipelineSnapshot {
    pub vad_threshold: f64,
    pub vad_min_speech_ms: i32,
    pub vad_min_silence_ms: i32,
    pub vad_speech_pad_ms: i32,
    pub max_chunk_sec: f64,
    pub merge_gap_sec: f64,
    pub overlap_sec: f64,
    pub turn_min_overlap_sec: f64,
    pub turn_min_slice_sec: f64,
    pub merge_pause_sec: f64,
    pub max_merged_sec: f64,
}

impl HealthPipelineSnapshot {
    pub fn from_config(p: &crate::config::PipelineConfig) -> Self {
        Self {
            vad_threshold: p.vad_threshold,
            vad_min_speech_ms: p.vad_min_speech_ms,
            vad_min_silence_ms: p.vad_min_silence_ms,
            vad_speech_pad_ms: p.vad_speech_pad_ms,
            max_chunk_sec: p.max_chunk_sec,
            merge_gap_sec: p.merge_gap_sec,
            overlap_sec: p.overlap_sec,
            turn_min_overlap_sec: p.turn_min_overlap_sec,
            turn_min_slice_sec: p.turn_min_slice_sec,
            merge_pause_sec: p.merge_pause_sec,
            max_merged_sec: p.max_merged_sec,
        }
    }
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
    #[serde(skip_serializing_if = "Option::is_none")]
    pub voiceprint_dim: Option<usize>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub runtime: Option<HealthRuntimeSnapshot>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pipeline: Option<HealthPipelineSnapshot>,
}

async fn handle_healthz(State(state): State<Arc<AppState>>) -> impl IntoResponse {
    let snap = state.engine.health_snapshot();
    let (active_jobs, queued_jobs) = state.limiter.counts();
    let voiceprint_model_id = state.voiceprint_model_id.clone();
    let voiceprint_dim = voiceprint_model_id.as_ref().and(snap.voiceprint_dim);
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
        voiceprint_dim,
        runtime: Some(state.runtime_snapshot.clone()),
        pipeline: Some(state.pipeline_snapshot.clone()),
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

fn shutting_down_503_response() -> Response {
    let mut resp = error_response(
        StatusCode::SERVICE_UNAVAILABLE,
        "server_shutting_down",
        "server is shutting down; retry after backoff",
    );
    resp.headers_mut().insert(
        header::RETRY_AFTER,
        HeaderValue::from_static(RETRY_AFTER_SECONDS),
    );
    resp.headers_mut()
        .insert(header::CONNECTION, HeaderValue::from_static("close"));
    resp
}

fn client_closed_499_response() -> Response {
    let status = StatusCode::from_u16(499).unwrap_or(StatusCode::BAD_REQUEST);
    error_response(status, "client_closed_request", "client disconnected")
}

fn interrupt_response(reason: InterruptReason) -> Response {
    match reason {
        InterruptReason::ServerShutdown => shutting_down_503_response(),
        InterruptReason::ClientDisconnected => client_closed_499_response(),
    }
}

fn acquire_error_response(err: AcquireError) -> Response {
    match err {
        AcquireError::QueueFull => busy_503_response(),
        AcquireError::ServerShutdown => shutting_down_503_response(),
        AcquireError::ClientDisconnected => client_closed_499_response(),
    }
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

struct PreflightContext {
    probe: DisconnectProbe,
    peer: Option<SocketAddr>,
    admission: AdmissionPermit,
    req_temp_dir: RequestTempDir,
    multipart: Multipart,
}

async fn preflight_multipart_request(
    state: &Arc<AppState>,
    req: Request<axum::body::Body>,
) -> Result<PreflightContext, Response> {
    let probe = req
        .extensions()
        .get::<DisconnectProbe>()
        .cloned()
        .unwrap_or_default();
    let peer = req.extensions().get::<SocketAddr>().copied();

    // 1. Constant-time Bearer token check BEFORE touching disk, body, or queue.
    if !(state.allow_unauthenticated_loopback && state.api_key.is_empty())
        && !verify_bearer_token(req.headers(), &state.api_key)
    {
        return Err(error_response(
            StatusCode::UNAUTHORIZED,
            "authentication_error",
            "missing or invalid Authorization Bearer token",
        ));
    }

    // 2. Reject immediately with retryable 503 if server is shutting down.
    if state.shutdown_flag.load(Ordering::Acquire) {
        return Err(shutting_down_503_response());
    }

    // 3. Early Content-Length check against max_upload_bytes.
    if let Some(cl_val) = req.headers().get(header::CONTENT_LENGTH) {
        match cl_val
            .to_str()
            .ok()
            .and_then(|s| s.trim().parse::<u64>().ok())
        {
            Some(cl) if cl > state.max_upload_bytes => {
                return Err(error_response(
                    StatusCode::PAYLOAD_TOO_LARGE,
                    "invalid_request_error",
                    format!(
                        "upload Content-Length {cl} exceeds max_upload_bytes ({})",
                        state.max_upload_bytes
                    ),
                ));
            }
            None => {
                return Err(error_response(
                    StatusCode::BAD_REQUEST,
                    "invalid_request_error",
                    "malformed Content-Length header",
                ));
            }
            _ => {}
        }
    }

    // 4. Validate Content-Type is multipart/form-data before extracting Multipart.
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
        return Err(error_response(
            StatusCode::UNSUPPORTED_MEDIA_TYPE,
            "invalid_request_error",
            "Content-Type must be multipart/form-data",
        ));
    }

    // 5. Reserve bounded server admission capacity (`1 + max_queue_size`).
    let admission = state
        .limiter
        .try_admit()
        .map_err(acquire_error_response)?;

    // 6. Create isolated per-request directory under instance temp root.
    let req_temp_dir = RequestTempDir::create(state.instance_temp.path()).map_err(|err| {
        tracing::error!("failed to create request temp dir: {err}");
        error_response(
            StatusCode::INTERNAL_SERVER_ERROR,
            "server_error",
            "failed to initialize temporary upload storage",
        )
    })?;

    let multipart = Multipart::from_request(req, state).await.map_err(|rej| {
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
        error_response(
            StatusCode::BAD_REQUEST,
            "invalid_request_error",
            format!("invalid multipart request: {}", rej.body_text()),
        )
    })?;

    Ok(PreflightContext {
        probe,
        peer,
        admission,
        req_temp_dir,
        multipart,
    })
}

fn audio_error_response(err: AudioError, shutdown: &AtomicBool) -> Response {
    match err {
        AudioError::Cancelled => {
            if shutdown.load(Ordering::Acquire) {
                shutting_down_503_response()
            } else {
                client_closed_499_response()
            }
        }
        AudioError::UnsupportedMediaType(msg) => error_response(
            StatusCode::UNSUPPORTED_MEDIA_TYPE,
            "invalid_request_error",
            msg,
        ),
        AudioError::PayloadTooLarge(msg) => {
            error_response(StatusCode::PAYLOAD_TOO_LARGE, "invalid_request_error", msg)
        }
        AudioError::InvalidAudio(msg) => {
            error_response(StatusCode::BAD_REQUEST, "invalid_request_error", msg)
        }
        AudioError::DecodeTimeout(msg)
        | AudioError::DecoderUnavailable(msg)
        | AudioError::StorageIo(msg) => {
            tracing::error!("{msg}");
            error_response(StatusCode::INTERNAL_SERVER_ERROR, "server_error", msg)
        }
    }
}

fn embeddings_audio_error_response(err: AudioError, shutdown: &AtomicBool) -> Response {
    match err {
        AudioError::Cancelled => {
            if shutdown.load(Ordering::Acquire) {
                shutting_down_503_response()
            } else {
                client_closed_499_response()
            }
        }
        AudioError::UnsupportedMediaType(msg) => error_response(
            StatusCode::UNSUPPORTED_MEDIA_TYPE,
            "invalid_request_error",
            msg,
        ),
        AudioError::InvalidAudio(msg) | AudioError::PayloadTooLarge(msg) => error_response(
            StatusCode::UNPROCESSABLE_ENTITY,
            "unprocessable_audio",
            msg,
        ),
        AudioError::DecodeTimeout(msg)
        | AudioError::DecoderUnavailable(msg)
        | AudioError::StorageIo(msg) => {
            tracing::error!("{msg}");
            error_response(StatusCode::INTERNAL_SERVER_ERROR, "server_error", msg)
        }
    }
}

async fn next_multipart_field_interruptible<'a>(
    multipart: &'a mut Multipart,
    max_upload_bytes: u64,
    probe: &DisconnectProbe,
    shutdown: &AtomicBool,
) -> Result<Option<axum::extract::multipart::Field<'a>>, Response> {
    tokio::select! {
        biased;
        reason = wait_for_disconnect_or_shutdown(probe, shutdown) => {
            Err(interrupt_response(reason))
        }
        res = multipart.next_field() => match res {
            Ok(opt) => Ok(opt),
            Err(err) => Err(classify_multipart_err(&err, max_upload_bytes, probe, shutdown)),
        }
    }
}

async fn next_field_chunk_interruptible(
    field: &mut axum::extract::multipart::Field<'_>,
    max_upload_bytes: u64,
    probe: &DisconnectProbe,
    shutdown: &AtomicBool,
) -> Result<Option<axum::body::Bytes>, Response> {
    tokio::select! {
        biased;
        reason = wait_for_disconnect_or_shutdown(probe, shutdown) => {
            Err(interrupt_response(reason))
        }
        res = field.chunk() => match res {
            Ok(opt) => Ok(opt),
            Err(err) => Err(classify_multipart_err(&err, max_upload_bytes, probe, shutdown)),
        }
    }
}

struct ParsedUpload {
    file_path: PathBuf,
    media_format: MediaFormat,
    response_format: ResponseFormat,
    language: Option<String>,
    prompt: Option<String>,
    nearfield_filter: Option<bool>,
}

async fn handle_transcriptions(
    State(state): State<Arc<AppState>>,
    req: Request<axum::body::Body>,
) -> Response {
    let t_req = Instant::now();
    let PreflightContext {
        probe,
        peer,
        admission,
        mut req_temp_dir,
        multipart,
    } = match preflight_multipart_request(&state, req).await {
        Ok(ctx) => ctx,
        Err(resp) => return resp,
    };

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

    if let Some(reason) = check_interrupt_now(&probe, &state.shutdown_flag) {
        tracing::info!(?peer, ?reason, "aborted transcription immediately after upload");
        return interrupt_response(reason);
    }

    let permit = match state
        .limiter
        .acquire_active(admission, &probe, &state.shutdown_flag)
        .await
    {
        Ok(permit) => permit,
        Err(err) => {
            tracing::info!(?peer, ?err, "failed to acquire active slot for transcription");
            return acquire_error_response(err);
        }
    };

    let cancel_flag = Arc::new(AtomicBool::new(false));
    let mut cancel_guard = CancelOnDrop::new(Arc::clone(&cancel_flag));

    // Decode directly to private PCM `.f32` file so parent holds ~64 KiB RAM instead of a full Vec<f32>.
    let pcm_path = req_temp_dir.path().join("pcm.f32");
    let decode_res = {
        let decode_fut = audio::decode_audio_16k_mono_to_file_async(
            &parsed.file_path,
            parsed.media_format,
            &pcm_path,
            &state.ffmpeg_bin,
            &cancel_flag,
            state.upload_timeout,
        );
        tokio::pin!(decode_fut);
        tokio::select! {
            biased;
            reason = wait_for_disconnect_or_shutdown(&probe, &state.shutdown_flag) => {
                cancel_flag.store(true, Ordering::Release);
                let _ = (&mut decode_fut).await;
                req_temp_dir.cleanup_now();
                cancel_guard.disarm();
                tracing::info!(?peer, ?reason, "aborted in-flight audio decode");
                return interrupt_response(reason);
            }
            r = &mut decode_fut => r,
        }
    };

    // Zero retention: remove uploaded compressed file immediately once decoded.
    let _ = fs::remove_file(&parsed.file_path);

    let decoded_file = match decode_res {
        Err(err) => {
            req_temp_dir.cleanup_now();
            cancel_guard.disarm();
            return audio_error_response(err, &state.shutdown_flag);
        }
        Ok(d) => d,
    };

    if let Some(reason) = check_interrupt_now(&probe, &state.shutdown_flag) {
        req_temp_dir.cleanup_now();
        cancel_guard.disarm();
        tracing::info!(?peer, ?reason, "aborted transcription before inference dispatch");
        return interrupt_response(reason);
    }

    let hotwords = parse_hotwords(parsed.prompt.as_deref());
    let nearfield_filter = state
        .pipeline_cfg
        .nearfield_filter_mode
        .resolve(parsed.nearfield_filter);
    let audio_dur = decoded_file.duration_sec;
    let resp_fmt = parsed.response_format;
    let pcm_file_opt = (!decoded_file.is_silent).then_some(decoded_file.path);
    let sample_count = decoded_file.sample_count;
    let decoded_audio = DecodedAudio {
        samples: Vec::new(),
        duration_sec: decoded_file.duration_sec,
        peak: decoded_file.peak,
        is_silent: decoded_file.is_silent,
    };

    // Move `permit` and `req_temp_dir` into `TranscribeJob` so both stay alive until the worker
    // finishes (or finishes unwinding/killing) and are unconditionally released/deleted on drop.
    let mut gpu_rx = state.engine.transcribe(TranscribeJob {
        audio: decoded_audio,
        pcm_file: pcm_file_opt,
        sample_count,
        format: resp_fmt,
        language: parsed.language,
        hotwords,
        nearfield_filter,
        cancel: Arc::clone(&cancel_flag),
        permit: Some(permit),
        temp_guard: Some(Box::new(req_temp_dir)),
    });

    let infer_result = tokio::select! {
        biased;
        reason = wait_for_disconnect_or_shutdown(&probe, &state.shutdown_flag) => {
            cancel_flag.store(true, Ordering::Release);
            let _ = (&mut gpu_rx).await;
            cancel_guard.disarm();
            tracing::info!(?peer, ?reason, "aborted in-flight transcription");
            return interrupt_response(reason);
        }
        res = &mut gpu_rx => res,
    };
    cancel_guard.disarm();

    match infer_result {
        Err(_) => {
            if state.shutdown_flag.load(Ordering::Acquire) {
                shutting_down_503_response()
            } else {
                error_response(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    "server_error",
                    "inference worker dropped response channel",
                )
            }
        }
        Ok(Err(EngineError::Cancelled)) => {
            if state.shutdown_flag.load(Ordering::Acquire) {
                shutting_down_503_response()
            } else {
                client_closed_499_response()
            }
        }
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

struct ParsedVadUpload {
    file_path: PathBuf,
    media_format: MediaFormat,
    threshold: Option<f64>,
    nearfield_filter: Option<bool>,
}

async fn handle_vad(
    State(state): State<Arc<AppState>>,
    req: Request<axum::body::Body>,
) -> Response {
    let t_req = Instant::now();
    let PreflightContext {
        probe,
        peer,
        admission,
        mut req_temp_dir,
        multipart,
    } = match preflight_multipart_request(&state, req).await {
        Ok(ctx) => ctx,
        Err(resp) => return resp,
    };

    let upload_outcome = tokio::time::timeout(
        state.upload_timeout,
        stream_vad_multipart_to_disk(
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
            tracing::warn!(?peer, "VAD multipart upload timed out");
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

    if let Some(reason) = check_interrupt_now(&probe, &state.shutdown_flag) {
        return interrupt_response(reason);
    }

    let _permit = match state
        .limiter
        .acquire_active(admission, &probe, &state.shutdown_flag)
        .await
    {
        Ok(permit) => permit,
        Err(err) => return acquire_error_response(err),
    };

    let cancel_flag = Arc::new(AtomicBool::new(false));
    let mut cancel_guard = CancelOnDrop::new(Arc::clone(&cancel_flag));

    let chunk_pcm_path = req_temp_dir.path().join("vad_chunk.f32");
    let raw_spans_ms: Arc<Mutex<Vec<(i64, i64, f64, i64)>>> = Arc::new(Mutex::new(Vec::new()));
    let threshold = parsed.threshold;
    let nearfield_filter = state
        .pipeline_cfg
        .nearfield_filter_mode
        .resolve(parsed.nearfield_filter);
    let nearfield_anchor_db = state.pipeline_cfg.nearfield_anchor_db;
    let engine = Arc::clone(&state.engine);
    let probe_ref = &probe;
    let shutdown_ref = &state.shutdown_flag;
    let cancel_ref = &cancel_flag;

    let stream_res = {
        let spans_sink = Arc::clone(&raw_spans_ms);
        let vad_fut = audio::stream_audio_16k_chunks_async(
            &parsed.file_path,
            parsed.media_format,
            &state.ffmpeg_bin,
            VAD_CHUNK_SAMPLES,
            VAD_CHUNK_OVERLAP_SAMPLES,
            cancel_ref,
            state.upload_timeout,
            move |chunk_start_sample, chunk_samples, is_silent| {
                let engine = Arc::clone(&engine);
                let spans_sink = Arc::clone(&spans_sink);
                let chunk_pcm_path = chunk_pcm_path.clone();
                let cancel_clone = Arc::clone(cancel_ref);
                let sample_count = chunk_samples.len();
                let write_res = if is_silent {
                    Ok(())
                } else {
                    audio::write_pcm_f32_file(&chunk_pcm_path, chunk_samples).map_err(|e| {
                        AudioError::StorageIo(format!("failed writing VAD chunk PCM: {e}"))
                    })
                };
                async move {
                    if is_silent {
                        return Ok(());
                    }
                    write_res?;
                    let mut rx = engine.run_vad_chunk(VadChunkJob {
                        pcm_file: chunk_pcm_path.clone(),
                        sample_count,
                        threshold,
                        cancel: Arc::clone(&cancel_clone),
                    });
                    let chunk_res = tokio::select! {
                        biased;
                        _ = wait_for_disconnect_or_shutdown(probe_ref, shutdown_ref) => {
                            cancel_clone.store(true, Ordering::Release);
                            let _ = (&mut rx).await;
                            return Err(AudioError::Cancelled);
                        }
                        r = &mut rx => r,
                    };
                    let spans = match chunk_res {
                        Ok(Ok(spans)) => spans,
                        Ok(Err(EngineError::Cancelled)) => return Err(AudioError::Cancelled),
                        Ok(Err(EngineError::Internal(msg))) => {
                            return Err(AudioError::DecoderUnavailable(msg));
                        }
                        Ok(Err(EngineError::UnsupportedLanguage(l))) => {
                            return Err(AudioError::InvalidAudio(l));
                        }
                        Err(_) => {
                            return Err(if shutdown_ref.load(Ordering::Acquire) {
                                AudioError::Cancelled
                            } else {
                                AudioError::DecoderUnavailable(
                                    "inference worker dropped VAD response channel".to_owned(),
                                )
                            });
                        }
                    };
                    let mut chunk_entries = Vec::with_capacity(spans.len());
                    for sp in spans {
                        let s_local = sp.start_sample.min(sample_count);
                        let e_local = sp.end_sample.min(sample_count);
                        if e_local <= s_local {
                            continue;
                        }
                        let s_global = chunk_start_sample.saturating_add(s_local as u64);
                        let e_global = chunk_start_sample.saturating_add(e_local as u64);
                        let start_ms =
                            ((s_global * 1000) / u64::from(TARGET_SAMPLE_RATE)) as i64;
                        let end_ms = ((e_global * 1000).div_ceil(u64::from(TARGET_SAMPLE_RATE)))
                            as i64;
                        if end_ms > start_ms {
                            let (p90_db, loud_ms) = if nearfield_filter {
                                let span_pcm =
                                    audio::read_pcm_f32_range(&chunk_pcm_path, s_local, e_local)
                                        .map_err(|e| {
                                            AudioError::StorageIo(format!(
                                                "failed reading VAD span PCM: {e}"
                                            ))
                                        })?;
                                compute_span_loudness(&span_pcm, nearfield_anchor_db)
                            } else {
                                (0.0, 0)
                            };
                            chunk_entries.push((start_ms, end_ms, p90_db, loud_ms));
                        }
                    }
                    if !chunk_entries.is_empty()
                        && let Ok(mut sink) = spans_sink.lock()
                    {
                        sink.extend(chunk_entries);
                    }
                    Ok(())
                }
            },
        );
        tokio::pin!(vad_fut);
        tokio::select! {
            biased;
            reason = wait_for_disconnect_or_shutdown(&probe, &state.shutdown_flag) => {
                cancel_flag.store(true, Ordering::Release);
                let _ = (&mut vad_fut).await;
                req_temp_dir.cleanup_now();
                cancel_guard.disarm();
                tracing::info!(?peer, ?reason, "aborted in-flight VAD");
                return interrupt_response(reason);
            }
            r = &mut vad_fut => r,
        }
    };

    req_temp_dir.cleanup_now();
    cancel_guard.disarm();

    let total_samples = match stream_res {
        Ok(n) => n,
        Err(err) => return audio_error_response(err, &state.shutdown_flag),
    };

    let collected = raw_spans_ms
        .lock()
        .map(|mut g| std::mem::take(&mut *g))
        .unwrap_or_default();
    let spans_for_stitch = if nearfield_filter {
        filter_nearfield_spans_ms(&collected, &state.pipeline_cfg)
    } else {
        collected.into_iter().map(|(s, e, _, _)| (s, e)).collect()
    };
    let segments = stitch_vad_segments(spans_for_stitch, i64::from(state.vad_min_silence_ms));

    tracing::info!(
        audio_sec = format!("{:.2}", total_samples as f64 / f64::from(TARGET_SAMPLE_RATE)),
        total_sec = format!("{:.3}", t_req.elapsed().as_secs_f64()),
        segments = segments.len(),
        "completed chunked VAD"
    );

    (StatusCode::OK, axum::Json(VadResponse { segments })).into_response()
}

struct ParsedEmbeddingsUpload {
    slices: Vec<(String, PathBuf, MediaFormat)>,
    vad_threshold: f64,
}

async fn handle_speaker_embeddings(
    State(state): State<Arc<AppState>>,
    req: Request<axum::body::Body>,
) -> Response {
    let t_req = Instant::now();
    let PreflightContext {
        probe,
        peer,
        admission,
        mut req_temp_dir,
        multipart,
    } = match preflight_multipart_request(&state, req).await {
        Ok(ctx) => ctx,
        Err(resp) => return resp,
    };

    let upload_outcome = tokio::time::timeout(
        state.upload_timeout,
        stream_embeddings_multipart_to_disk(
            multipart,
            req_temp_dir.path(),
            state.max_upload_bytes,
            state.default_vad_threshold,
            &probe,
            &state.shutdown_flag,
        ),
    )
    .await;

    let parsed = match upload_outcome {
        Err(_) => {
            tracing::warn!(?peer, "speaker-embeddings multipart upload timed out");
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

    if let Some(reason) = check_interrupt_now(&probe, &state.shutdown_flag) {
        return interrupt_response(reason);
    }

    let permit = match state
        .limiter
        .acquire_active(admission, &probe, &state.shutdown_flag)
        .await
    {
        Ok(permit) => permit,
        Err(err) => return acquire_error_response(err),
    };

    let cancel_flag = Arc::new(AtomicBool::new(false));
    let mut cancel_guard = CancelOnDrop::new(Arc::clone(&cancel_flag));

    // Decode each audio slice sequentially into its own private `.f32` PCM file and immediately
    // delete the compressed upload part to keep disk and RAM footprint bounded.
    let mut decoded_slices = Vec::with_capacity(parsed.slices.len());
    for (idx, (speaker_label, part_path, media_format)) in parsed.slices.into_iter().enumerate() {
        if let Some(reason) = check_interrupt_now(&probe, &state.shutdown_flag) {
            req_temp_dir.cleanup_now();
            cancel_guard.disarm();
            return interrupt_response(reason);
        }
        let pcm_path = req_temp_dir.path().join(format!("slice_{idx}.f32"));
        let decode_res = {
            let decode_fut = audio::decode_audio_16k_mono_to_file_bounded_async(
                &part_path,
                media_format,
                &pcm_path,
                &state.ffmpeg_bin,
                MAX_VOICEPRINT_SLICE_SAMPLES,
                &cancel_flag,
                state.upload_timeout,
            );
            tokio::pin!(decode_fut);
            tokio::select! {
                biased;
                reason = wait_for_disconnect_or_shutdown(&probe, &state.shutdown_flag) => {
                    cancel_flag.store(true, Ordering::Release);
                    let _ = (&mut decode_fut).await;
                    req_temp_dir.cleanup_now();
                    cancel_guard.disarm();
                    return interrupt_response(reason);
                }
                r = &mut decode_fut => r,
            }
        };
        let _ = fs::remove_file(&part_path);
        let decoded = match decode_res {
            Ok(d) => d,
            Err(err) => {
                req_temp_dir.cleanup_now();
                cancel_guard.disarm();
                return embeddings_audio_error_response(err, &state.shutdown_flag);
            }
        };
        decoded_slices.push(SpeakerSlicePcm {
            speaker_label,
            pcm_file: decoded.path,
            sample_count: decoded.sample_count,
            is_silent: decoded.is_silent,
        });
    }

    if let Some(reason) = check_interrupt_now(&probe, &state.shutdown_flag) {
        req_temp_dir.cleanup_now();
        cancel_guard.disarm();
        return interrupt_response(reason);
    }

    let slice_count = decoded_slices.len();
    let mut gpu_rx = state
        .engine
        .extract_speaker_embeddings(SpeakerEmbeddingsJob {
            slices: decoded_slices,
            vad_threshold: parsed.vad_threshold,
            cancel: Arc::clone(&cancel_flag),
            permit: Some(permit),
            temp_guard: Some(Box::new(req_temp_dir)),
        });

    let infer_result = tokio::select! {
        biased;
        reason = wait_for_disconnect_or_shutdown(&probe, &state.shutdown_flag) => {
            cancel_flag.store(true, Ordering::Release);
            let _ = (&mut gpu_rx).await;
            cancel_guard.disarm();
            tracing::info!(?peer, ?reason, "aborted in-flight speaker-embeddings extraction");
            return interrupt_response(reason);
        }
        res = &mut gpu_rx => res,
    };
    cancel_guard.disarm();

    match infer_result {
        Err(_) => {
            if state.shutdown_flag.load(Ordering::Acquire) {
                shutting_down_503_response()
            } else {
                error_response(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    "server_error",
                    "inference worker dropped speaker-embeddings response channel",
                )
            }
        }
        Ok(Err(EngineError::Cancelled)) => {
            if state.shutdown_flag.load(Ordering::Acquire) {
                shutting_down_503_response()
            } else {
                client_closed_499_response()
            }
        }
        Ok(Err(EngineError::UnsupportedLanguage(msg))) => {
            error_response(StatusCode::BAD_REQUEST, "invalid_request_error", msg)
        }
        Ok(Err(EngineError::Internal(msg))) => {
            tracing::error!("speaker-embeddings extraction failed: {msg}");
            error_response(StatusCode::INTERNAL_SERVER_ERROR, "server_error", msg)
        }
        Ok(Ok(resp)) => {
            tracing::info!(
                model_id = %resp.model_id,
                dim = resp.dim,
                slices = slice_count,
                total_sec = format!("{:.3}", t_req.elapsed().as_secs_f64()),
                "completed speaker-embeddings extraction"
            );
            (StatusCode::OK, axum::Json(resp)).into_response()
        }
    }
}

async fn await_disk_io_interruptible<T, Fut>(
    op: Fut,
    probe: &DisconnectProbe,
    shutdown: &AtomicBool,
    log_label: &str,
    client_msg: &str,
) -> Result<T, Response>
where
    Fut: std::future::Future<Output = std::io::Result<T>>,
{
    tokio::select! {
        biased;
        reason = wait_for_disconnect_or_shutdown(probe, shutdown) => {
            Err(interrupt_response(reason))
        }
        res = op => res.map_err(|e| {
            if shutdown.load(Ordering::Acquire) {
                shutting_down_503_response()
            } else if probe.is_disconnected_now() {
                client_closed_499_response()
            } else {
                tracing::error!("{log_label}: {e}");
                error_response(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    "server_error",
                    client_msg,
                )
            }
        }),
    }
}

async fn stream_file_field_to_disk(
    field: &mut axum::extract::multipart::Field<'_>,
    dest_path: &Path,
    max_upload_bytes: u64,
    total_streamed_bytes: &mut u64,
    probe: &DisconnectProbe,
    shutdown: &AtomicBool,
) -> Result<u64, Response> {
    let out_file = await_disk_io_interruptible(
        tokio::fs::File::create(dest_path),
        probe,
        shutdown,
        "failed to create temp upload file",
        "failed to write temporary upload file",
    )
    .await?;
    let mut writer = BufWriter::with_capacity(128 * 1024, out_file);
    let mut file_bytes = 0u64;

    loop {
        let Some(chunk) = next_field_chunk_interruptible(
            field,
            max_upload_bytes,
            probe,
            shutdown,
        )
        .await?
        else {
            break;
        };
        let len = chunk.len() as u64;
        *total_streamed_bytes = total_streamed_bytes.saturating_add(len);
        file_bytes = file_bytes.saturating_add(len);
        if *total_streamed_bytes > max_upload_bytes {
            return Err(error_response(
                StatusCode::PAYLOAD_TOO_LARGE,
                "invalid_request_error",
                format!("upload exceeds max_upload_bytes ({max_upload_bytes} bytes)"),
            ));
        }
        await_disk_io_interruptible(
            writer.write_all(&chunk),
            probe,
            shutdown,
            "disk write failed during upload",
            "disk write error during upload",
        )
        .await?;
    }

    await_disk_io_interruptible(
        writer.flush(),
        probe,
        shutdown,
        "disk flush failed during upload",
        "disk flush error during upload",
    )
    .await?;

    Ok(file_bytes)
}

async fn read_text_field(
    field: &mut axum::extract::multipart::Field<'_>,
    field_name: &str,
    max_field_bytes: usize,
    max_upload_bytes: u64,
    total_streamed_bytes: &mut u64,
    probe: &DisconnectProbe,
    shutdown: &AtomicBool,
) -> Result<String, Response> {
    let mut field_buf = Vec::new();
    loop {
        let Some(chunk) = next_field_chunk_interruptible(
            field,
            max_upload_bytes,
            probe,
            shutdown,
        )
        .await?
        else {
            break;
        };
        *total_streamed_bytes = total_streamed_bytes.saturating_add(chunk.len() as u64);
        if *total_streamed_bytes > max_upload_bytes {
            return Err(error_response(
                StatusCode::PAYLOAD_TOO_LARGE,
                "invalid_request_error",
                format!("upload exceeds max_upload_bytes ({max_upload_bytes} bytes)"),
            ));
        }
        if field_buf.len() + chunk.len() > max_field_bytes {
            return Err(error_response(
                StatusCode::BAD_REQUEST,
                "invalid_request_error",
                format!("form field {field_name:?} exceeds {max_field_bytes}-byte limit"),
            ));
        }
        field_buf.extend_from_slice(&chunk);
    }
    Ok(String::from_utf8_lossy(&field_buf).into_owned())
}

fn parse_optional_bool_field(field_name: &str, raw: Option<&str>) -> Result<Option<bool>, Response> {
    let Some(text) = raw.map(str::trim).filter(|s| !s.is_empty()) else {
        return Ok(None);
    };
    match text.to_ascii_lowercase().as_str() {
        "true" | "1" | "yes" | "on" => Ok(Some(true)),
        "false" | "0" | "no" | "off" => Ok(Some(false)),
        _ => Err(error_response(
            StatusCode::BAD_REQUEST,
            "invalid_request_error",
            format!(
                "invalid {field_name} {text:?}: expected boolean (true/false/1/0/yes/no/on/off)"
            ),
        )),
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
    let mut nearfield_filter: Option<bool> = None;

    loop {
        let Some(mut field) = next_multipart_field_interruptible(
            &mut multipart,
            max_upload_bytes,
            probe,
            shutdown,
        )
        .await?
        else {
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
            let file_bytes = stream_file_field_to_disk(
                &mut field,
                &dest_path,
                max_upload_bytes,
                &mut total_streamed_bytes,
                probe,
                shutdown,
            )
            .await?;

            if file_bytes == 0 {
                return Err(error_response(
                    StatusCode::BAD_REQUEST,
                    "invalid_request_error",
                    "uploaded audio file is empty (0 bytes)",
                ));
            }
            saved_file = Some((dest_path, media_fmt, file_bytes));
        } else {
            let val = read_text_field(
                &mut field,
                &field_name,
                MAX_TEXT_FIELD_BYTES,
                max_upload_bytes,
                &mut total_streamed_bytes,
                probe,
                shutdown,
            )
            .await?;
            match field_name.as_str() {
                "model" => model = Some(val),
                "response_format" => response_format_raw = Some(val),
                "language" => language = Some(val),
                "prompt" => prompt = Some(val),
                "nearfield_filter" => {
                    if let Some(b) = parse_optional_bool_field("nearfield_filter", Some(&val))? {
                        nearfield_filter = Some(b);
                    }
                }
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
        nearfield_filter,
    })
}

fn parse_optional_threshold(raw: Option<&str>) -> Result<Option<f64>, Response> {
    let Some(text) = raw.map(str::trim).filter(|s| !s.is_empty()) else {
        return Ok(None);
    };
    let val = text.parse::<f64>().map_err(|_| {
        error_response(
            StatusCode::BAD_REQUEST,
            "invalid_request_error",
            format!("invalid threshold {text:?}: expected float in (0, 1)"),
        )
    })?;
    if !val.is_finite() || val <= 0.0 || val >= 1.0 {
        return Err(error_response(
            StatusCode::BAD_REQUEST,
            "invalid_request_error",
            format!("threshold {val} out of range: must be strictly within (0, 1)"),
        ));
    }
    Ok(Some(val))
}

async fn stream_vad_multipart_to_disk(
    mut multipart: Multipart,
    temp_dir: &Path,
    max_upload_bytes: u64,
    probe: &DisconnectProbe,
    shutdown: &AtomicBool,
) -> Result<ParsedVadUpload, Response> {
    let mut total_streamed_bytes = 0u64;
    let mut saved_file: Option<(PathBuf, MediaFormat)> = None;
    let mut threshold_raw: Option<String> = None;
    let mut nearfield_filter: Option<bool> = None;

    loop {
        let Some(mut field) = next_multipart_field_interruptible(
            &mut multipart,
            max_upload_bytes,
            probe,
            shutdown,
        )
        .await?
        else {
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

            let dest_path = temp_dir.join(format!("vad_upload.{}", media_fmt.extension()));
            let file_bytes = stream_file_field_to_disk(
                &mut field,
                &dest_path,
                max_upload_bytes,
                &mut total_streamed_bytes,
                probe,
                shutdown,
            )
            .await?;

            if file_bytes == 0 {
                return Err(error_response(
                    StatusCode::BAD_REQUEST,
                    "invalid_request_error",
                    "uploaded audio file is empty (0 bytes)",
                ));
            }
            saved_file = Some((dest_path, media_fmt));
        } else {
            let val = read_text_field(
                &mut field,
                &field_name,
                MAX_TEXT_FIELD_BYTES,
                max_upload_bytes,
                &mut total_streamed_bytes,
                probe,
                shutdown,
            )
            .await?;
            match field_name.as_str() {
                "threshold" => threshold_raw = Some(val),
                "nearfield_filter" => {
                    if let Some(b) = parse_optional_bool_field("nearfield_filter", Some(&val))? {
                        nearfield_filter = Some(b);
                    }
                }
                _ => {}
            }
        }
    }

    let Some((file_path, media_format)) = saved_file else {
        return Err(error_response(
            StatusCode::BAD_REQUEST,
            "invalid_request_error",
            "missing required 'file' field in multipart form",
        ));
    };

    let threshold = parse_optional_threshold(threshold_raw.as_deref())?;

    Ok(ParsedVadUpload {
        file_path,
        media_format,
        threshold,
        nearfield_filter,
    })
}

fn is_valid_slice_part_name(name: &str) -> bool {
    name.strip_prefix("file_")
        .is_some_and(|digits| !digits.is_empty() && digits.bytes().all(|b| b.is_ascii_digit()))
}

async fn stream_embeddings_multipart_to_disk(
    mut multipart: Multipart,
    temp_dir: &Path,
    max_upload_bytes: u64,
    default_vad_threshold: f64,
    probe: &DisconnectProbe,
    shutdown: &AtomicBool,
) -> Result<ParsedEmbeddingsUpload, Response> {
    let mut total_streamed_bytes = 0u64;
    let mut meta_raw: Option<String> = None;
    let mut threshold_raw: Option<String> = None;
    let mut parts: HashMap<String, (PathBuf, MediaFormat)> = HashMap::new();
    let mut part_idx = 0usize;

    loop {
        let Some(mut field) = next_multipart_field_interruptible(
            &mut multipart,
            max_upload_bytes,
            probe,
            shutdown,
        )
        .await?
        else {
            break;
        };

        let field_name = field.name().unwrap_or("").to_owned();
        if field_name == "meta" {
            if meta_raw.is_some() {
                return Err(error_response(
                    StatusCode::BAD_REQUEST,
                    "invalid_request_error",
                    "duplicate 'meta' field in multipart form",
                ));
            }
            meta_raw = Some(
                read_text_field(
                    &mut field,
                    "meta",
                    MAX_META_FIELD_BYTES,
                    max_upload_bytes,
                    &mut total_streamed_bytes,
                    probe,
                    shutdown,
                )
                .await?,
            );
        } else if field_name == "threshold" || field_name == "vad_threshold" {
            threshold_raw = Some(
                read_text_field(
                    &mut field,
                    &field_name,
                    MAX_TEXT_FIELD_BYTES,
                    max_upload_bytes,
                    &mut total_streamed_bytes,
                    probe,
                    shutdown,
                )
                .await?,
            );
        } else {
            if !is_valid_slice_part_name(&field_name) {
                return Err(error_response(
                    StatusCode::BAD_REQUEST,
                    "invalid_request_error",
                    format!(
                        "unexpected multipart field {field_name:?}; expected 'meta', 'threshold', or 'file_<index>'"
                    ),
                ));
            }
            if parts.len() >= MAX_SPEAKER_SLICES {
                return Err(error_response(
                    StatusCode::BAD_REQUEST,
                    "invalid_request_error",
                    format!("too many audio slice parts: maximum is {MAX_SPEAKER_SLICES}"),
                ));
            }
            if parts.contains_key(&field_name) {
                return Err(error_response(
                    StatusCode::BAD_REQUEST,
                    "invalid_request_error",
                    format!("duplicate slice part field {field_name:?}"),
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

            let dest_path = temp_dir.join(format!("part_{part_idx}.{}", media_fmt.extension()));
            part_idx += 1;
            let file_bytes = stream_file_field_to_disk(
                &mut field,
                &dest_path,
                max_upload_bytes,
                &mut total_streamed_bytes,
                probe,
                shutdown,
            )
            .await?;

            if file_bytes == 0 {
                return Err(error_response(
                    StatusCode::UNPROCESSABLE_ENTITY,
                    "unprocessable_audio",
                    format!("uploaded audio slice {field_name:?} is empty (0 bytes)"),
                ));
            }
            parts.insert(field_name, (dest_path, media_fmt));
        }
    }

    let Some(meta_text) = meta_raw else {
        return Err(error_response(
            StatusCode::BAD_REQUEST,
            "invalid_request_error",
            "missing required 'meta' JSON field in multipart form",
        ));
    };

    let meta: SpeakerSlicesMeta = serde_json::from_str(&meta_text).map_err(|e| {
        error_response(
            StatusCode::BAD_REQUEST,
            "invalid_request_error",
            format!("invalid 'meta' JSON: {e}"),
        )
    })?;

    if meta.slices.is_empty() {
        return Err(error_response(
            StatusCode::BAD_REQUEST,
            "invalid_request_error",
            "'meta.slices' must not be empty",
        ));
    }
    if meta.slices.len() > MAX_SPEAKER_SLICES {
        return Err(error_response(
            StatusCode::BAD_REQUEST,
            "invalid_request_error",
            format!(
                "'meta.slices' count {} exceeds maximum of {MAX_SPEAKER_SLICES}",
                meta.slices.len()
            ),
        ));
    }

    let vad_threshold = if let Some(t) = parse_optional_threshold(threshold_raw.as_deref())? {
        t
    } else if let Some(t) = meta.vad_threshold {
        if !t.is_finite() || t <= 0.0 || t >= 1.0 {
            return Err(error_response(
                StatusCode::BAD_REQUEST,
                "invalid_request_error",
                format!("meta.vad_threshold {t} out of range: must be strictly within (0, 1)"),
            ));
        }
        t
    } else {
        default_vad_threshold
    };

    let mut ordered_slices = Vec::with_capacity(meta.slices.len());
    let mut seen_labels: HashSet<String> = HashSet::with_capacity(meta.slices.len());
    let mut seen_fields: HashSet<String> = HashSet::with_capacity(meta.slices.len());
    for item in meta.slices {
        let label = item.speaker_label.trim().to_owned();
        let field = item.field.trim().to_owned();
        if label.is_empty() || field.is_empty() {
            return Err(error_response(
                StatusCode::BAD_REQUEST,
                "invalid_request_error",
                "each slice in 'meta.slices' requires non-empty 'speaker_label' and 'field'",
            ));
        }
        if !is_valid_slice_part_name(&field) {
            return Err(error_response(
                StatusCode::BAD_REQUEST,
                "invalid_request_error",
                format!("slice field {field:?} must match 'file_<index>'"),
            ));
        }
        if !seen_labels.insert(label.clone()) {
            return Err(error_response(
                StatusCode::BAD_REQUEST,
                "invalid_request_error",
                format!("duplicate speaker_label {label:?} in 'meta.slices'"),
            ));
        }
        if !seen_fields.insert(field.clone()) {
            return Err(error_response(
                StatusCode::BAD_REQUEST,
                "invalid_request_error",
                format!("duplicate slice field {field:?} in 'meta.slices'"),
            ));
        }
        let Some((path, fmt)) = parts.remove(&field) else {
            return Err(error_response(
                StatusCode::BAD_REQUEST,
                "invalid_request_error",
                format!("referenced slice part {field:?} not found in multipart form"),
            ));
        };
        ordered_slices.push((label, path, fmt));
    }

    if !parts.is_empty() {
        let mut extra: Vec<String> = parts.into_keys().collect();
        extra.sort();
        return Err(error_response(
            StatusCode::BAD_REQUEST,
            "invalid_request_error",
            format!(
                "unreferenced audio slice part(s) in multipart form: {}",
                extra.join(", ")
            ),
        ));
    }

    Ok(ParsedEmbeddingsUpload {
        slices: ordered_slices,
        vad_threshold,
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
    if shutdown.load(Ordering::Acquire) {
        return shutting_down_503_response();
    }
    if probe.is_disconnected_now() || is_transport_disconnect_err(err) {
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

    #[tokio::test]
    async fn fifo_limiter_returns_server_shutdown_separately_from_client_disconnect() {
        let limiter = FifoLimiter::new(1, 1);
        let adm = limiter.try_admit().unwrap();
        let probe = DisconnectProbe::default();
        let shutdown = AtomicBool::new(true);

        let err = limiter
            .acquire_active(adm, &probe, &shutdown)
            .await
            .err()
            .expect("must fail when shutting down");
        assert_eq!(err, AcquireError::ServerShutdown);
    }

    #[tokio::test]
    async fn disk_io_interruptible_returns_503_with_retry_after_on_shutdown() {
        let probe = DisconnectProbe::default();
        let shutdown = AtomicBool::new(true);

        // 1. Stalled disk I/O (e.g. create/write/flush) immediately yields 503 + Retry-After on shutdown.
        let stalled_resp = await_disk_io_interruptible(
            std::future::pending::<std::io::Result<()>>(),
            &probe,
            &shutdown,
            "stalled write",
            "disk write error",
        )
        .await
        .expect_err("stalled write must abort with 503 on shutdown");
        assert_eq!(stalled_resp.status(), StatusCode::SERVICE_UNAVAILABLE);
        assert!(stalled_resp.headers().contains_key(header::RETRY_AFTER));

        // 2. Ready I/O error while shutting down also yields 503 + Retry-After rather than 500.
        let err_during_shutdown = await_disk_io_interruptible(
            async { Err::<(), _>(std::io::Error::other("simulated disk failure")) },
            &probe,
            &shutdown,
            "failed write",
            "disk write error",
        )
        .await
        .expect_err("error during shutdown must return 503");
        assert_eq!(err_during_shutdown.status(), StatusCode::SERVICE_UNAVAILABLE);
        assert!(err_during_shutdown.headers().contains_key(header::RETRY_AFTER));

        // 3. Normal I/O error without shutdown returns 500 Internal Server Error.
        shutdown.store(false, Ordering::Release);
        let normal_err = await_disk_io_interruptible(
            async { Err::<(), _>(std::io::Error::other("simulated disk failure")) },
            &probe,
            &shutdown,
            "failed write",
            "disk write error",
        )
        .await
        .expect_err("normal disk error must return 500");
        assert_eq!(normal_err.status(), StatusCode::INTERNAL_SERVER_ERROR);
    }

    struct HealthTestEngine;

    impl InferenceService for HealthTestEngine {
        fn health_snapshot(&self) -> crate::engine::HealthEngineSnapshot {
            crate::engine::HealthEngineSnapshot {
                device: "metal".to_owned(),
                asr_backend: "transcribe.cpp/Qwen3-ASR-1.7B-Q8_0.gguf".to_owned(),
                diarizer_backend: "transcribe.cpp/Nemotron-3-Diarization-BF16.gguf".to_owned(),
                vad_backend: "transcribe.cpp/silero-vad-v6.2-F32.gguf".to_owned(),
                models_loaded: false,
                voiceprint_dim: Some(256),
            }
        }

        fn transcribe(
            &self,
            _job: TranscribeJob,
        ) -> oneshot::Receiver<
            Result<(crate::pipeline::TranscriptionResponse, crate::pipeline::PipelineMetrics), EngineError>,
        > {
            let (tx, rx) = oneshot::channel();
            let _ = tx.send(Err(EngineError::Internal("unused".to_owned())));
            rx
        }
    }

    #[tokio::test]
    async fn healthz_exposes_readonly_runtime_and_pipeline_snapshots_without_secrets_or_paths() {
        let secret_api_key = "sk-top-secret-local-infer-9912";
        let secret_hf_token = "hf_SuperSecretTokenValue12345";
        let temp_base = std::env::temp_dir().join(format!(
            "heard-local-infer-healthz-test-{}",
            Uuid::new_v4()
        ));
        let yaml = format!(
            r#"
server:
  listen_addr: "0.0.0.0:8090"
  temp_dir: "{}"
  max_upload_bytes: 268435456
  upload_timeout_sec: 90
  max_queue_size: 2
  preload: false
  idle_unload_sec: 240
auth:
  api_key: "{}"
models:
  cache_dir: "/Users/secret_user/.cache/private_models"
  native_lib_dir: "/Users/secret_user/opt/private_libs"
  auto_download: false
  backend: "metal"
  threads: 4
  vad_path: "/Users/secret_user/models/silero-vad-v6.2-F32.gguf"
  asr_path: "/Users/secret_user/models/Qwen3-ASR-1.7B-Q8_0.gguf"
  diar_path: "/Users/secret_user/models/Nemotron-3-Diarization-BF16.gguf"
  voiceprint_model_id: ""
  voiceprint_path: "/Users/secret_user/models/cnceleb_resnet34_LM.onnx"
pipeline:
  vad_threshold: 0.55
  vad_min_speech_ms: 180
  vad_min_silence_ms: 750
  vad_speech_pad_ms: 220
  max_chunk_sec: 24.0
  merge_gap_sec: 2.5
  overlap_sec: 1.25
  turn_min_overlap_sec: 0.12
  turn_min_slice_sec: 0.09
  merge_pause_sec: 0.7
  max_merged_sec: 25.0
"#,
            temp_base.display(),
            secret_api_key
        );
        let mut env_map = HashMap::new();
        env_map.insert("HF_TOKEN".to_owned(), secret_hf_token.to_owned());

        let cfg = Config::from_sources(&crate::config::CliArgs::default(), Some(&yaml), &env_map)
            .expect("valid test config");
        let state = AppState::new(&cfg, Arc::new(HealthTestEngine)).expect("AppState");
        let router = build_router(state);

        let resp = router
            .oneshot(
                Request::builder()
                    .method("GET")
                    .uri("/healthz")
                    .body(axum::body::Body::empty())
                    .unwrap(),
            )
            .await
            .expect("healthz response");
        assert_eq!(resp.status(), StatusCode::OK);

        let bytes = axum::body::to_bytes(resp.into_body(), 64 * 1024)
            .await
            .expect("healthz body");
        let raw_json = String::from_utf8(bytes.to_vec()).expect("utf8 json");

        // Strictly zero secrets or local directory paths in /healthz output.
        for forbidden in [
            secret_api_key,
            secret_hf_token,
            "secret_user",
            "private_models",
            "private_libs",
            &temp_base.to_string_lossy(),
        ] {
            assert!(
                !raw_json.contains(forbidden),
                "healthz leaked sensitive substring {forbidden:?} in {raw_json}"
            );
        }

        let parsed: HealthResponse = serde_json::from_str(&raw_json).expect("HealthResponse");
        assert_eq!(parsed.service, SERVICE_IDENTITY);
        assert_eq!(parsed.status, "ok");
        assert_eq!(parsed.device, "metal");
        assert_eq!(parsed.max_queue_size, 2);
        assert_eq!(
            parsed.voiceprint_model_id.as_deref(),
            Some("cnceleb_resnet34_LM")
        );
        assert_eq!(
            parsed.runtime,
            Some(HealthRuntimeSnapshot {
                backend: "metal".to_owned(),
                threads: 4,
                preload: false,
                idle_unload_sec: 240,
                max_upload_bytes: 268_435_456,
                upload_timeout_sec: 90,
                auto_download: false,
            })
        );
        assert_eq!(
            parsed.pipeline,
            Some(HealthPipelineSnapshot {
                vad_threshold: 0.55,
                vad_min_speech_ms: 180,
                vad_min_silence_ms: 750,
                vad_speech_pad_ms: 220,
                max_chunk_sec: 24.0,
                merge_gap_sec: 2.5,
                overlap_sec: 1.25,
                turn_min_overlap_sec: 0.12,
                turn_min_slice_sec: 0.09,
                merge_pause_sec: 0.7,
                max_merged_sec: 25.0,
            })
        );

        let _ = fs::remove_dir_all(&temp_base);
    }
}
