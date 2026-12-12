use crate::chunker::{DEFAULT_CHUNK_SECS, recover_incomplete_sessions};
use crate::detect::rules::{
    BlacklistConfig, DEFAULT_END_GRACE_PERIOD, DEFAULT_ENTERTAINMENT_BLACKLIST, normalize_bundle_id,
};
use crate::meta::{default_data_dir, write_atomic_file};
use crate::outbox::Outbox;
use crate::preroll::DEFAULT_PREROLL_SECS;
use crate::uploader::{FlushReport, Uploader, UploaderConfig};
use anyhow::{Context, Result, bail};
use clap::{ArgAction, Parser, Subcommand};
use serde::{Deserialize, Serialize};
use std::collections::BTreeSet;
use std::fs;
use std::io::{self, BufRead, BufReader, Read, Write};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::mpsc;
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

#[cfg(unix)]
use std::os::unix::fs::PermissionsExt;
#[cfg(unix)]
use std::os::unix::net::{UnixListener, UnixStream};

const CONFIG_FILE_NAME: &str = "config.json";
const CONTROL_SOCKET_NAME: &str = "control.sock";
pub const MAX_IPC_MESSAGE_BYTES: usize = 1024 * 1024;
const IPC_IO_TIMEOUT: Duration = Duration::from_secs(5);
#[cfg(unix)]
const MAX_CONCURRENT_IPC_CLIENTS: usize = 32;
#[cfg(unix)]
const IPC_QUEUE_CAPACITY: usize = 64;

fn default_true() -> bool {
    true
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RecorderConfig {
    #[serde(default = "default_true")]
    pub use_default_blacklist: bool,
    #[serde(default)]
    pub custom_blacklist: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub server_url: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub auth_token: Option<String>,
    #[serde(default)]
    pub retain_uploaded: bool,
}

impl Default for RecorderConfig {
    fn default() -> Self {
        Self {
            use_default_blacklist: true,
            custom_blacklist: Vec::new(),
            server_url: None,
            auth_token: None,
            retain_uploaded: false,
        }
    }
}

impl RecorderConfig {
    pub fn load(data_dir: &Path) -> Result<Self> {
        let path = config_file_path(data_dir);
        let bytes = match fs::read(&path) {
            Ok(b) => b,
            Err(err) if err.kind() == io::ErrorKind::NotFound => return Ok(Self::default()),
            Err(err) => {
                return Err(err).with_context(|| format!("failed to read {}", path.display()));
            }
        };
        let mut cfg: Self = serde_json::from_slice(&bytes)
            .with_context(|| format!("failed to parse {}", path.display()))?;
        cfg.normalize();
        Ok(cfg)
    }

    pub fn save(&self, data_dir: &Path) -> Result<()> {
        let mut normalized = self.clone();
        normalized.normalize();
        let bytes = serde_json::to_vec_pretty(&normalized)
            .context("failed to serialize recorder config")?;
        let path = config_file_path(data_dir);
        write_atomic_file(&path, &bytes)?;
        #[cfg(unix)]
        {
            let _ = fs::set_permissions(&path, fs::Permissions::from_mode(0o600));
        }
        Ok(())
    }

    pub fn normalize(&mut self) {
        let cleaned: BTreeSet<String> = self
            .custom_blacklist
            .iter()
            .map(|id| normalize_bundle_id(id))
            .filter(|id| !id.is_empty())
            .collect();
        self.custom_blacklist = cleaned.into_iter().collect();
        if let Some(ref url) = self.server_url
            && url.trim().is_empty()
        {
            self.server_url = None;
        }
        if let Some(ref token) = self.auth_token
            && token.trim().is_empty()
        {
            self.auth_token = None;
        }
    }

    pub fn to_blacklist_config(
        &self,
        extra_apps: &[String],
        no_default_blacklist: bool,
    ) -> BlacklistConfig {
        let include_defaults = self.use_default_blacklist && !no_default_blacklist;
        let combined = self
            .custom_blacklist
            .iter()
            .chain(extra_apps.iter())
            .cloned();
        BlacklistConfig::new(include_defaults, combined)
    }

    pub fn blacklist_snapshot(&self) -> BlacklistSnapshot {
        self.blacklist_snapshot_with_overrides(&[], false)
    }

    pub fn blacklist_snapshot_with_overrides(
        &self,
        extra_apps: &[String],
        no_default_blacklist: bool,
    ) -> BlacklistSnapshot {
        let default_apps: Vec<String> = DEFAULT_ENTERTAINMENT_BLACKLIST
            .iter()
            .map(|s| (*s).to_owned())
            .collect();
        let effective_use_defaults = self.use_default_blacklist && !no_default_blacklist;
        let mut effective: BTreeSet<String> = BTreeSet::new();
        if effective_use_defaults {
            effective.extend(default_apps.iter().cloned());
        }
        effective.extend(self.custom_blacklist.iter().cloned());
        for app in extra_apps {
            let norm = normalize_bundle_id(app);
            if !norm.is_empty() {
                effective.insert(norm);
            }
        }
        BlacklistSnapshot {
            use_default_blacklist: effective_use_defaults,
            custom_apps: self.custom_blacklist.clone(),
            default_apps,
            effective_apps: effective.into_iter().collect(),
        }
    }
}

pub fn config_file_path(data_dir: &Path) -> PathBuf {
    data_dir.join(CONFIG_FILE_NAME)
}

pub fn control_socket_path(data_dir: &Path) -> PathBuf {
    data_dir.join(CONTROL_SOCKET_NAME)
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct BlacklistSnapshot {
    pub use_default_blacklist: bool,
    pub custom_apps: Vec<String>,
    pub default_apps: Vec<String>,
    pub effective_apps: Vec<String>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct RecorderStatus {
    pub state: String,
    pub active_meeting_app: Option<String>,
    pub recording_duration_sec: f64,
    pub outbox_pending: usize,
    pub outbox_failed: usize,
    pub server_configured: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "cmd", rename_all = "snake_case")]
pub enum ControlRequest {
    Status,
    Start {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        title_hint: Option<String>,
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        tags: Vec<String>,
    },
    Stop,
    BlacklistGet,
    BlacklistSet {
        apps: Vec<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        use_default_blacklist: Option<bool>,
    },
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ControlResponse {
    pub ok: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub error: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub status: Option<RecorderStatus>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub blacklist: Option<BlacklistSnapshot>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub session_client_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub message: Option<String>,
}

impl ControlResponse {
    pub fn err(message: impl Into<String>) -> Self {
        Self {
            ok: false,
            error: Some(message.into()),
            status: None,
            blacklist: None,
            session_client_id: None,
            message: None,
        }
    }
}

#[cfg(unix)]
struct PendingControlRequest {
    request: ControlRequest,
    resp_tx: mpsc::SyncSender<ControlResponse>,
    deadline: Instant,
    cancelled: Arc<AtomicBool>,
    peer_stream: Option<UnixStream>,
}

#[cfg(unix)]
impl PendingControlRequest {
    fn is_expired_or_disconnected(&self) -> bool {
        if self.cancelled.load(Ordering::Acquire) || Instant::now() >= self.deadline {
            return true;
        }
        self.peer_stream
            .as_ref()
            .is_some_and(is_unix_peer_disconnected)
    }
}

#[cfg(unix)]
struct ActiveClientGuard {
    counter: Arc<AtomicUsize>,
}

#[cfg(unix)]
impl Drop for ActiveClientGuard {
    fn drop(&mut self) {
        self.counter.fetch_sub(1, Ordering::AcqRel);
    }
}

#[cfg(unix)]
pub struct ControlServer {
    socket_path: PathBuf,
    req_rx: mpsc::Receiver<PendingControlRequest>,
    shutdown: Arc<AtomicBool>,
    accept_handle: Option<JoinHandle<()>>,
}

#[cfg(unix)]
impl ControlServer {
    pub fn bind(data_dir: &Path) -> Result<Self> {
        fs::create_dir_all(data_dir)
            .with_context(|| format!("failed to create data dir {}", data_dir.display()))?;
        let _ = fs::set_permissions(data_dir, fs::Permissions::from_mode(0o700));

        let socket_path = control_socket_path(data_dir);
        if socket_path.exists() {
            match UnixStream::connect(&socket_path) {
                Ok(_) => {
                    bail!(
                        "another heard-recorder daemon is already listening on {}",
                        socket_path.display()
                    );
                }
                Err(_) => {
                    let _ = fs::remove_file(&socket_path);
                }
            }
        }

        let listener = UnixListener::bind(&socket_path).with_context(|| {
            format!(
                "failed to bind control Unix socket at {}",
                socket_path.display()
            )
        })?;
        fs::set_permissions(&socket_path, fs::Permissions::from_mode(0o600)).with_context(|| {
            format!(
                "failed to set 0600 permissions on {}",
                socket_path.display()
            )
        })?;
        listener
            .set_nonblocking(true)
            .context("failed to set control socket non-blocking")?;

        let (req_tx, req_rx) = mpsc::sync_channel::<PendingControlRequest>(IPC_QUEUE_CAPACITY);
        let shutdown = Arc::new(AtomicBool::new(false));
        let shutdown_bg = Arc::clone(&shutdown);
        let active_clients = Arc::new(AtomicUsize::new(0));

        let accept_handle = thread::Builder::new()
            .name("heard-ipc-accept".to_owned())
            .spawn(move || {
                use std::os::unix::io::AsRawFd;

                while !shutdown_bg.load(Ordering::Acquire) {
                    let mut pfd = libc::pollfd {
                        fd: listener.as_raw_fd(),
                        events: libc::POLLIN,
                        revents: 0,
                    };
                    // SAFETY: `pfd` points to a single valid `libc::pollfd` holding `listener`'s open fd.
                    let rc = unsafe { libc::poll(&mut pfd, 1, 50) };
                    if rc <= 0 {
                        continue;
                    }
                    loop {
                        match listener.accept() {
                            Ok((stream, _addr)) => {
                                let prev = active_clients.fetch_add(1, Ordering::AcqRel);
                                if prev >= MAX_CONCURRENT_IPC_CLIENTS {
                                    active_clients.fetch_sub(1, Ordering::AcqRel);
                                    write_ipc_response_best_effort(
                                        stream,
                                        &ControlResponse::err("too many concurrent IPC clients"),
                                    );
                                    continue;
                                }
                                let guard = ActiveClientGuard {
                                    counter: Arc::clone(&active_clients),
                                };
                                let tx = req_tx.clone();
                                let spawn_res = thread::Builder::new()
                                    .name("heard-ipc-client".to_owned())
                                    .spawn(move || {
                                        let _guard = guard;
                                        serve_ipc_client_thread(stream, tx);
                                    });
                                if let Err(err) = spawn_res {
                                    eprintln!("ipc: warning: failed to spawn client thread: {err}");
                                }
                            }
                            Err(err) if err.kind() == io::ErrorKind::WouldBlock => break,
                            Err(err) => {
                                eprintln!("ipc: warning: accept error on control socket: {err}");
                                break;
                            }
                        }
                    }
                }
            })
            .context("failed to spawn IPC accept thread")?;

        Ok(Self {
            socket_path,
            req_rx,
            shutdown,
            accept_handle: Some(accept_handle),
        })
    }

    pub fn poll_once<F>(&self, mut handler: F)
    where
        F: FnMut(ControlRequest) -> ControlResponse,
    {
        while let Ok(pending) = self.req_rx.try_recv() {
            if pending.is_expired_or_disconnected() {
                continue;
            }
            let response = handler(pending.request);
            let _ = pending.resp_tx.send(response);
        }
    }

    pub fn socket_path(&self) -> &Path {
        &self.socket_path
    }
}

#[cfg(unix)]
impl Drop for ControlServer {
    fn drop(&mut self) {
        self.shutdown.store(true, Ordering::Release);
        if let Some(handle) = self.accept_handle.take() {
            let _ = handle.join();
        }
        let _ = fs::remove_file(&self.socket_path);
    }
}

#[cfg(unix)]
fn is_unix_peer_disconnected(stream: &UnixStream) -> bool {
    use std::os::unix::io::AsRawFd;

    let mut pfd = libc::pollfd {
        fd: stream.as_raw_fd(),
        events: libc::POLLHUP | libc::POLLERR,
        revents: 0,
    };
    // SAFETY: `pfd` points to a single valid `libc::pollfd` holding `stream`'s open socket fd.
    let rc = unsafe { libc::poll(&mut pfd, 1, 0) };
    if rc <= 0 {
        return false;
    }
    (pfd.revents & (libc::POLLHUP | libc::POLLERR | libc::POLLNVAL)) != 0
}

#[cfg(unix)]
fn write_ipc_response_best_effort(mut stream: UnixStream, response: &ControlResponse) {
    let _ = stream.set_nonblocking(false);
    let _ = stream.set_write_timeout(Some(IPC_IO_TIMEOUT));
    let mut bytes = match serde_json::to_vec(response) {
        Ok(b) if b.len() < MAX_IPC_MESSAGE_BYTES => b,
        Ok(_) => serde_json::to_vec(&ControlResponse::err(format!(
            "IPC response exceeded maximum allowed size ({MAX_IPC_MESSAGE_BYTES} bytes)"
        )))
        .unwrap_or_default(),
        Err(_) => return,
    };
    if bytes.is_empty() {
        return;
    }
    bytes.push(b'\n');
    let _ = stream.write_all(&bytes);
    let _ = stream.flush();
}

#[cfg(unix)]
fn serve_ipc_client_thread(stream: UnixStream, req_tx: mpsc::SyncSender<PendingControlRequest>) {
    let deadline = Instant::now() + IPC_IO_TIMEOUT;
    let _ = stream.set_nonblocking(false);
    let _ = stream.set_read_timeout(Some(IPC_IO_TIMEOUT));
    let _ = stream.set_write_timeout(Some(IPC_IO_TIMEOUT));

    let request = match read_ipc_request(&stream) {
        Ok(req) => req,
        Err(err) => {
            write_ipc_response_best_effort(
                stream,
                &ControlResponse::err(format!("invalid IPC request: {err:#}")),
            );
            return;
        }
    };

    if Instant::now() >= deadline || is_unix_peer_disconnected(&stream) {
        return;
    }

    let (resp_tx, resp_rx) = mpsc::sync_channel(1);
    let cancelled = Arc::new(AtomicBool::new(false));
    let pending = PendingControlRequest {
        request,
        resp_tx,
        deadline,
        cancelled: Arc::clone(&cancelled),
        peer_stream: stream.try_clone().ok(),
    };

    if req_tx.try_send(pending).is_err() {
        write_ipc_response_best_effort(
            stream,
            &ControlResponse::err("daemon IPC queue is busy; retry shortly"),
        );
        return;
    }

    let remaining = deadline.saturating_duration_since(Instant::now());
    match resp_rx.recv_timeout(remaining) {
        Ok(resp) => {
            write_ipc_response_best_effort(stream, &resp);
        }
        Err(_) => {
            cancelled.store(true, Ordering::Release);
        }
    }
}

#[cfg(unix)]
fn read_ipc_line_bounded(stream: &UnixStream, max_bytes: usize) -> Result<String> {
    let mut reader = BufReader::new(stream.take((max_bytes as u64) + 1));
    let mut line = String::new();
    let n = reader
        .read_line(&mut line)
        .context("failed to read IPC line")?;
    if n == 0 {
        bail!("empty IPC message");
    }
    if line.len() > max_bytes || (line.len() == max_bytes && !line.ends_with('\n')) {
        bail!("IPC message exceeded maximum allowed size ({max_bytes} bytes)");
    }
    Ok(line)
}

#[cfg(unix)]
fn read_ipc_request(stream: &UnixStream) -> Result<ControlRequest> {
    let line = read_ipc_line_bounded(stream, MAX_IPC_MESSAGE_BYTES)
        .context("failed to read request line")?;
    serde_json::from_str(line.trim()).context("failed to parse JSON request")
}

#[cfg(unix)]
pub fn try_send_control_request(
    data_dir: &Path,
    req: &ControlRequest,
) -> Result<Option<ControlResponse>> {
    let mut payload = serde_json::to_vec(req).context("failed to serialize IPC request")?;
    payload.push(b'\n');
    if payload.len() > MAX_IPC_MESSAGE_BYTES {
        bail!(
            "IPC request size ({} bytes) exceeds maximum allowed size ({MAX_IPC_MESSAGE_BYTES} bytes)",
            payload.len()
        );
    }

    let socket_path = control_socket_path(data_dir);
    if !socket_path.exists() {
        return Ok(None);
    }
    let mut stream = match UnixStream::connect(&socket_path) {
        Ok(s) => s,
        Err(err)
            if matches!(
                err.kind(),
                io::ErrorKind::NotFound | io::ErrorKind::ConnectionRefused
            ) =>
        {
            return Ok(None);
        }
        Err(err) => {
            return Err(err).with_context(|| {
                format!(
                    "failed to connect to daemon control socket {}",
                    socket_path.display()
                )
            });
        }
    };

    stream.set_read_timeout(Some(IPC_IO_TIMEOUT))?;
    stream.set_write_timeout(Some(IPC_IO_TIMEOUT))?;

    stream
        .write_all(&payload)
        .context("failed to write IPC request")?;
    stream.flush()?;

    let line = match read_ipc_line_bounded(&stream, MAX_IPC_MESSAGE_BYTES) {
        Ok(line) => line,
        Err(err) => {
            if let Some(io_err) = err.chain().find_map(|e| e.downcast_ref::<io::Error>())
                && matches!(
                    io_err.kind(),
                    io::ErrorKind::WouldBlock | io::ErrorKind::TimedOut
                )
            {
                return Err(err).context(
                    "failed to read IPC response (timed out; run 'heard-recorder status' to verify daemon state)",
                );
            }
            return Err(err).context("failed to read IPC response");
        }
    };
    let resp: ControlResponse =
        serde_json::from_str(line.trim()).context("failed to parse daemon IPC response")?;
    Ok(Some(resp))
}

#[cfg(not(unix))]
pub fn try_send_control_request(
    _data_dir: &Path,
    _req: &ControlRequest,
) -> Result<Option<ControlResponse>> {
    Ok(None)
}

pub fn send_control_request(data_dir: &Path, req: &ControlRequest) -> Result<ControlResponse> {
    let Some(resp) = try_send_control_request(data_dir, req)? else {
        bail!(
            "heard-recorder daemon is not running (no active socket at {})",
            control_socket_path(data_dir).display()
        );
    };
    if !resp.ok {
        bail!(
            "{}",
            resp.error
                .unwrap_or_else(|| "daemon returned unspecified error".to_owned())
        );
    }
    Ok(resp)
}

#[derive(Debug, Parser)]
#[command(
    name = "heard-recorder",
    version,
    about = "Minimal dual-track desktop meeting audio recorder for heard"
)]
pub struct Cli {
    /// Output machine-readable JSON where supported.
    #[arg(long, global = true, default_value_t = false)]
    pub json: bool,

    /// Recorder state directory (staging/, outbox/, config.json, control.sock).
    #[arg(long, global = true)]
    pub data_dir: Option<PathBuf>,

    /// Target heard server base URL (e.g. http://127.0.0.1:8080).
    #[arg(long, global = true)]
    pub server_url: Option<String>,

    /// Bearer authentication token for heard server ingest API.
    #[arg(long, global = true)]
    pub auth_token: Option<String>,

    #[command(subcommand)]
    pub command: Commands,
}

#[derive(Debug, Subcommand)]
pub enum Commands {
    /// List default and available input/output audio devices.
    Devices,
    /// Inspect attributed CoreAudio processes, blacklist matches, and meeting detector scores (zero TCC).
    Detect {
        /// Continuously watch CoreAudio HAL process events until SIGINT/SIGTERM.
        #[arg(long, default_value_t = false)]
        watch: bool,
        /// HAL callback storm debounce window in milliseconds (clamped to 50..=300 ms).
        #[arg(long, default_value_t = crate::detect::DEFAULT_HAL_DEBOUNCE.as_millis() as u64)]
        debounce_ms: u64,
        /// Additional bundle IDs to exclude via entertainment blacklist (repeatable).
        #[arg(long = "exclude-app")]
        exclude_apps: Vec<String>,
        /// Disable the built-in entertainment app blacklist.
        #[arg(long, default_value_t = false)]
        no_default_blacklist: bool,
        /// Seconds of silence after meeting audio stops before emitting MeetingEnded.
        #[arg(long, default_value_t = DEFAULT_END_GRACE_PERIOD.as_secs_f64())]
        end_grace_secs: f64,
    },
    /// Record dual-track stereo WAV (single-file via -o/--output or crash-safe 60s chunks into outbox).
    Record {
        /// Output WAV file path (omit to record crash-safe 60s chunks into <data_dir>/outbox).
        #[arg(short, long, conflicts_with_all = ["chunk_secs", "outbox_dir"])]
        output: Option<PathBuf>,
        /// Optional recording duration in seconds (omit to record until SIGINT/SIGTERM or meeting end).
        #[arg(short, long)]
        duration: Option<f64>,
        /// Target WAV output sample rate in Hz.
        #[arg(long, default_value_t = 48_000)]
        sample_rate: u32,
        /// Enable or disable CoreAudio kAudioSubTapDriftCompensationKey (default: false).
        #[arg(long, default_value_t = false, action = ArgAction::Set)]
        drift_compensation: bool,
        /// Seconds without Tap callbacks before triggering Watchdog debounce.
        #[arg(long, default_value_t = crate::capture::watchdog::DEFAULT_STALL_TIMEOUT.as_secs_f64())]
        stall_timeout_secs: f64,
        /// Seconds of all-zero Tap audio while mic is active before triggering Watchdog debounce.
        #[arg(long, default_value_t = crate::capture::watchdog::DEFAULT_ZERO_TIMEOUT.as_secs_f64())]
        zero_timeout_secs: f64,
        /// Watchdog debounce window in seconds before tearing down and rebuilding Tap.
        #[arg(long, default_value_t = crate::capture::watchdog::DEFAULT_DEBOUNCE_DURATION.as_secs_f64())]
        debounce_secs: f64,
        /// Additional bundle IDs to exclude from system capture (repeatable).
        #[arg(long = "exclude-app")]
        exclude_apps: Vec<String>,
        /// Disable the built-in entertainment app blacklist.
        #[arg(long, default_value_t = false)]
        no_default_blacklist: bool,
        /// Start in StandbyPreRoll mode, flushing in-memory pre-roll to WAV only when a meeting is detected.
        #[arg(long, default_value_t = false)]
        auto_detect: bool,
        /// In-memory pre-roll ring duration in seconds for --auto-detect (capped at 4 MB).
        #[arg(long, default_value_t = DEFAULT_PREROLL_SECS)]
        preroll_secs: u32,
        /// Seconds of silence after meeting audio stops before ending --auto-detect recording.
        #[arg(long, default_value_t = DEFAULT_END_GRACE_PERIOD.as_secs_f64())]
        end_grace_secs: f64,
        /// Chunk rotation duration in seconds for crash-safe staging -> outbox mode.
        #[arg(long)]
        chunk_secs: Option<u32>,
        /// Override data directory for staging/outbox (alias for --data-dir).
        #[arg(long)]
        outbox_dir: Option<PathBuf>,
        /// Optional meeting title hint written to meta.json.
        #[arg(long)]
        title_hint: Option<String>,
        /// Optional tags written to meta.json (repeatable).
        #[arg(long = "tag")]
        tags: Vec<String>,
        /// Retain uploaded sessions under <data_dir>/uploaded instead of deleting after upload.
        #[arg(long, default_value_t = false)]
        retain_uploaded: bool,
    },
    /// Query recorder status from running daemon or offline outbox state on disk.
    Status,
    /// Trigger manual recording on the running daemon.
    Start {
        /// Optional meeting title hint for this recording session.
        #[arg(long)]
        title_hint: Option<String>,
        /// Optional tags for this recording session (repeatable).
        #[arg(long = "tag")]
        tags: Vec<String>,
    },
    /// Stop active recording on the running daemon, seal to outbox, and trigger upload.
    Stop,
    /// View or modify persisted entertainment-app exclusion blacklist.
    Blacklist {
        #[command(subcommand)]
        action: BlacklistAction,
    },
    /// Inspect or manually flush pending outbox recordings to the heard server.
    Outbox {
        #[command(subcommand)]
        action: OutboxAction,
    },
    /// Run background recorder controller serving control.sock, auto-detect, chunk staging, and outbox uploads.
    Daemon {
        /// Chunk rotation duration in seconds (default: 60).
        #[arg(long, default_value_t = DEFAULT_CHUNK_SECS)]
        chunk_secs: u32,
        /// Target WAV output sample rate in Hz.
        #[arg(long, default_value_t = 48_000)]
        sample_rate: u32,
        /// Enable or disable CoreAudio kAudioSubTapDriftCompensationKey (default: false).
        #[arg(long, default_value_t = false, action = ArgAction::Set)]
        drift_compensation: bool,
        /// Seconds without Tap callbacks before triggering Watchdog debounce.
        #[arg(long, default_value_t = crate::capture::watchdog::DEFAULT_STALL_TIMEOUT.as_secs_f64())]
        stall_timeout_secs: f64,
        /// Seconds of all-zero Tap audio while mic is active before triggering Watchdog debounce.
        #[arg(long, default_value_t = crate::capture::watchdog::DEFAULT_ZERO_TIMEOUT.as_secs_f64())]
        zero_timeout_secs: f64,
        /// Watchdog debounce window in seconds before tearing down and rebuilding Tap.
        #[arg(long, default_value_t = crate::capture::watchdog::DEFAULT_DEBOUNCE_DURATION.as_secs_f64())]
        debounce_secs: f64,
        /// Additional bundle IDs to exclude from system capture (repeatable).
        #[arg(long = "exclude-app")]
        exclude_apps: Vec<String>,
        /// Disable the built-in entertainment app blacklist.
        #[arg(long, default_value_t = false)]
        no_default_blacklist: bool,
        /// Automatically detect meetings and record with pre-roll.
        #[arg(long, default_value_t = false)]
        auto_detect: bool,
        /// In-memory pre-roll ring duration in seconds when --auto-detect is enabled (capped at 4 MB).
        #[arg(long, default_value_t = DEFAULT_PREROLL_SECS)]
        preroll_secs: u32,
        /// Seconds of silence after meeting audio stops before sealing an auto-detected recording.
        #[arg(long, default_value_t = DEFAULT_END_GRACE_PERIOD.as_secs_f64())]
        end_grace_secs: f64,
        /// Retain uploaded sessions under <data_dir>/uploaded instead of deleting after upload.
        #[arg(long, default_value_t = false)]
        retain_uploaded: bool,
    },
}

#[derive(Debug, Subcommand)]
pub enum BlacklistAction {
    /// Print current persisted (or live daemon) blacklist configuration.
    Get,
    /// Replace custom excluded bundle IDs with the provided list.
    Set {
        /// Bundle IDs to exclude (pass none to clear custom list).
        apps: Vec<String>,
        /// Disable built-in default entertainment blacklist.
        #[arg(long, default_value_t = false)]
        no_default_blacklist: bool,
        /// Re-enable built-in default entertainment blacklist.
        #[arg(long, default_value_t = false)]
        use_default_blacklist: bool,
    },
    /// Add one or more bundle IDs to the custom exclusion blacklist.
    Add {
        /// Bundle IDs to add.
        #[arg(required = true)]
        apps: Vec<String>,
    },
    /// Remove one or more bundle IDs from the custom exclusion blacklist.
    Remove {
        /// Bundle IDs to remove.
        #[arg(required = true)]
        apps: Vec<String>,
    },
}

#[derive(Debug, Subcommand)]
pub enum OutboxAction {
    /// List queued and permanently failed sessions in the outbox.
    List,
    /// Recover any unsealed crashed staging sessions and upload pending outbox entries.
    Flush {
        /// Retain uploaded sessions under <data_dir>/uploaded instead of deleting them.
        #[arg(long, default_value_t = false)]
        retain_uploaded: bool,
        /// Respect next_retry_at backoff timestamps instead of retrying immediately.
        #[arg(long, default_value_t = false)]
        respect_backoff: bool,
    },
}

#[derive(Debug, Clone)]
pub struct ResolvedRuntimeArgs {
    pub data_dir: PathBuf,
    pub server_url: Option<String>,
    pub auth_token: Option<String>,
    pub persisted_config: RecorderConfig,
    pub json: bool,
}

fn normalized_server_url_key(raw: &str) -> String {
    let trimmed = raw.trim().trim_end_matches('/');
    if let Some((scheme, rest)) = trimmed.split_once("://") {
        let (authority, path) = match rest.find('/') {
            Some(idx) => (&rest[..idx], &rest[idx..]),
            None => (rest, ""),
        };
        format!(
            "{}://{}{}",
            scheme.to_ascii_lowercase(),
            authority.to_ascii_lowercase(),
            path
        )
    } else {
        trimmed.to_owned()
    }
}

impl ResolvedRuntimeArgs {
    pub fn from_cli(
        data_dir: Option<PathBuf>,
        server_url: Option<String>,
        auth_token: Option<String>,
        json: bool,
    ) -> Result<Self> {
        let data_dir = data_dir.unwrap_or_else(default_data_dir);
        let persisted = RecorderConfig::load(&data_dir)?;

        let explicit_server_url = server_url
            .or_else(|| std::env::var("HEARD_SERVER_URL").ok())
            .map(|s| s.trim().to_owned())
            .filter(|s| !s.is_empty());
        let explicit_auth_token = auth_token
            .or_else(|| std::env::var("HEARD_AUTH_TOKEN").ok())
            .map(|s| s.trim().to_owned())
            .filter(|s| !s.is_empty());

        let persisted_server_url = persisted
            .server_url
            .clone()
            .map(|s| s.trim().to_owned())
            .filter(|s| !s.is_empty());
        let persisted_auth_token = persisted
            .auth_token
            .clone()
            .map(|s| s.trim().to_owned())
            .filter(|s| !s.is_empty());

        let resolved_server_url = explicit_server_url
            .clone()
            .or_else(|| persisted_server_url.clone());

        let resolved_auth_token = match (explicit_auth_token, persisted_auth_token) {
            (Some(tok), _) => Some(tok),
            (None, None) => None,
            (None, Some(pers_tok)) => match (&explicit_server_url, &persisted_server_url) {
                (None, _) => Some(pers_tok),
                (Some(exp_url), Some(pers_url))
                    if normalized_server_url_key(exp_url)
                        == normalized_server_url_key(pers_url) =>
                {
                    Some(pers_tok)
                }
                (Some(exp_url), other_pers_url) => {
                    bail!(
                        "refusing to reuse persisted auth_token bound to {:?} for overridden server_url {:?}; pass --auth-token or HEARD_AUTH_TOKEN explicitly",
                        other_pers_url,
                        exp_url
                    );
                }
            },
        };

        Ok(Self {
            data_dir,
            server_url: resolved_server_url,
            auth_token: resolved_auth_token,
            persisted_config: persisted,
            json,
        })
    }
}

pub fn cmd_status(runtime: &ResolvedRuntimeArgs) -> Result<()> {
    let status = resolve_status(runtime)?;
    if runtime.json {
        println!("{}", serde_json::to_string_pretty(&status)?);
    } else {
        println!("state: {}", status.state);
        println!(
            "active_meeting_app: {}",
            status.active_meeting_app.as_deref().unwrap_or("-")
        );
        println!(
            "recording_duration_sec: {:.2}",
            status.recording_duration_sec
        );
        println!("outbox_pending: {}", status.outbox_pending);
        println!("outbox_failed: {}", status.outbox_failed);
        println!("server_configured: {}", status.server_configured);
    }
    Ok(())
}

pub fn resolve_status(runtime: &ResolvedRuntimeArgs) -> Result<RecorderStatus> {
    if let Some(resp) = try_send_control_request(&runtime.data_dir, &ControlRequest::Status)? {
        if !resp.ok {
            bail!(
                "{}",
                resp.error
                    .unwrap_or_else(|| "daemon status request failed".to_owned())
            );
        }
        if let Some(status) = resp.status {
            return Ok(status);
        }
    }

    let outbox = Outbox::new(runtime.data_dir.clone());
    let summary = outbox.summary()?;
    Ok(RecorderStatus {
        state: "stopped".to_owned(),
        active_meeting_app: None,
        recording_duration_sec: 0.0,
        outbox_pending: summary.pending,
        outbox_failed: summary.failed_permanent,
        server_configured: runtime.server_url.is_some(),
    })
}

pub fn cmd_start(
    runtime: &ResolvedRuntimeArgs,
    title_hint: Option<String>,
    tags: Vec<String>,
) -> Result<()> {
    let resp = send_control_request(
        &runtime.data_dir,
        &ControlRequest::Start { title_hint, tags },
    )?;
    if runtime.json {
        println!("{}", serde_json::to_string_pretty(&resp)?);
    } else {
        println!(
            "started: {}",
            resp.message.as_deref().unwrap_or("recording started")
        );
        if let Some(ref sid) = resp.session_client_id {
            println!("session_client_id: {sid}");
        }
    }
    Ok(())
}

pub fn cmd_stop(runtime: &ResolvedRuntimeArgs) -> Result<()> {
    let resp = send_control_request(&runtime.data_dir, &ControlRequest::Stop)?;
    if runtime.json {
        println!("{}", serde_json::to_string_pretty(&resp)?);
    } else {
        println!(
            "stopped: {}",
            resp.message.as_deref().unwrap_or("recording stopped")
        );
        if let Some(ref sid) = resp.session_client_id {
            println!("session_client_id: {sid}");
        }
    }
    Ok(())
}

fn validate_blacklist_ipc_bounds(cfg: &RecorderConfig, req: &ControlRequest) -> Result<()> {
    let req_bytes = serde_json::to_vec(req).context("failed to serialize blacklist IPC request")?;
    if req_bytes.len() >= MAX_IPC_MESSAGE_BYTES {
        bail!(
            "blacklist IPC request size ({} bytes) exceeds maximum allowed size ({MAX_IPC_MESSAGE_BYTES} bytes); configuration unchanged",
            req_bytes.len() + 1
        );
    }
    let snapshot_resp = ControlResponse {
        ok: true,
        error: None,
        status: None,
        blacklist: Some(cfg.blacklist_snapshot()),
        session_client_id: None,
        message: Some("blacklist updated".to_owned()),
    };
    let resp_bytes = serde_json::to_vec(&snapshot_resp)
        .context("failed to serialize blacklist snapshot size check")?;
    if resp_bytes.len() >= MAX_IPC_MESSAGE_BYTES {
        bail!(
            "blacklist IPC response size ({} bytes) exceeds maximum allowed size ({MAX_IPC_MESSAGE_BYTES} bytes); configuration unchanged",
            resp_bytes.len() + 1
        );
    }
    Ok(())
}

pub fn apply_blacklist_action(
    data_dir: &Path,
    action: BlacklistAction,
) -> Result<BlacklistSnapshot> {
    match action {
        BlacklistAction::Get => {
            if let Some(resp) = try_send_control_request(data_dir, &ControlRequest::BlacklistGet)? {
                if !resp.ok {
                    bail!(
                        "{}",
                        resp.error
                            .unwrap_or_else(|| "daemon blacklist get failed".to_owned())
                    );
                }
                if let Some(snapshot) = resp.blacklist {
                    return Ok(snapshot);
                }
            }
            let cfg = RecorderConfig::load(data_dir)?;
            Ok(cfg.blacklist_snapshot())
        }
        BlacklistAction::Set {
            apps,
            no_default_blacklist,
            use_default_blacklist,
        } => {
            if no_default_blacklist && use_default_blacklist {
                bail!("cannot pass both --no-default-blacklist and --use-default-blacklist");
            }
            let mut cfg = RecorderConfig::load(data_dir)?;
            cfg.custom_blacklist = apps;
            let use_defaults_opt = if no_default_blacklist {
                cfg.use_default_blacklist = false;
                Some(false)
            } else if use_default_blacklist {
                cfg.use_default_blacklist = true;
                Some(true)
            } else {
                None
            };
            cfg.normalize();
            let req = ControlRequest::BlacklistSet {
                apps: cfg.custom_blacklist.clone(),
                use_default_blacklist: use_defaults_opt,
            };
            validate_blacklist_ipc_bounds(&cfg, &req)?;

            if let Some(resp) = try_send_control_request(data_dir, &req)? {
                if !resp.ok {
                    bail!(
                        "{}",
                        resp.error
                            .unwrap_or_else(|| "daemon blacklist set failed".to_owned())
                    );
                }
                if let Some(snapshot) = resp.blacklist {
                    return Ok(snapshot);
                }
            }
            cfg.save(data_dir)?;
            Ok(cfg.blacklist_snapshot())
        }
        BlacklistAction::Add { apps } => {
            let mut cfg = RecorderConfig::load(data_dir)?;
            cfg.custom_blacklist.extend(apps);
            cfg.normalize();
            let req = ControlRequest::BlacklistSet {
                apps: cfg.custom_blacklist.clone(),
                use_default_blacklist: None,
            };
            validate_blacklist_ipc_bounds(&cfg, &req)?;

            if let Some(resp) = try_send_control_request(data_dir, &req)? {
                if !resp.ok {
                    bail!(
                        "{}",
                        resp.error
                            .unwrap_or_else(|| "daemon blacklist add failed".to_owned())
                    );
                }
                if let Some(snapshot) = resp.blacklist {
                    return Ok(snapshot);
                }
            }
            cfg.save(data_dir)?;
            Ok(cfg.blacklist_snapshot())
        }
        BlacklistAction::Remove { apps } => {
            let remove_set: BTreeSet<String> = apps
                .into_iter()
                .map(|a| normalize_bundle_id(&a))
                .filter(|a| !a.is_empty())
                .collect();
            let mut cfg = RecorderConfig::load(data_dir)?;
            cfg.custom_blacklist
                .retain(|existing| !remove_set.contains(&normalize_bundle_id(existing)));
            cfg.normalize();
            let req = ControlRequest::BlacklistSet {
                apps: cfg.custom_blacklist.clone(),
                use_default_blacklist: None,
            };
            validate_blacklist_ipc_bounds(&cfg, &req)?;

            if let Some(resp) = try_send_control_request(data_dir, &req)? {
                if !resp.ok {
                    bail!(
                        "{}",
                        resp.error
                            .unwrap_or_else(|| "daemon blacklist remove failed".to_owned())
                    );
                }
                if let Some(snapshot) = resp.blacklist {
                    return Ok(snapshot);
                }
            }
            cfg.save(data_dir)?;
            Ok(cfg.blacklist_snapshot())
        }
    }
}

pub fn cmd_blacklist(runtime: &ResolvedRuntimeArgs, action: BlacklistAction) -> Result<()> {
    let snapshot = apply_blacklist_action(&runtime.data_dir, action)?;
    if runtime.json {
        println!("{}", serde_json::to_string_pretty(&snapshot)?);
    } else {
        println!("use_default_blacklist: {}", snapshot.use_default_blacklist);
        println!("custom_apps ({}):", snapshot.custom_apps.len());
        for app in &snapshot.custom_apps {
            println!("  - {app}");
        }
        println!("effective_apps ({}):", snapshot.effective_apps.len());
        for app in &snapshot.effective_apps {
            println!("  - {app}");
        }
    }
    Ok(())
}

#[derive(Debug, Serialize)]
struct OutboxFlushOutput {
    recovered_from_staging: usize,
    flush: FlushReport,
}

pub fn cmd_outbox(runtime: &ResolvedRuntimeArgs, action: OutboxAction) -> Result<()> {
    let outbox = Outbox::new(runtime.data_dir.clone());
    match action {
        OutboxAction::List => {
            let entries = outbox.list()?;
            let infos: Vec<_> = entries.iter().map(|e| e.info()).collect();
            if runtime.json {
                println!("{}", serde_json::to_string_pretty(&infos)?);
            } else if infos.is_empty() {
                println!("outbox is empty");
            } else {
                println!("outbox ({}):", infos.len());
                for info in infos {
                    println!(
                        "  - id={} app={} status={:?} attempts={} bytes={} duration_ms={} next_retry={}",
                        info.session_client_id,
                        info.source_app,
                        info.status,
                        info.attempts,
                        info.audio_size_bytes,
                        info.duration_ms
                            .map(|d| d.to_string())
                            .unwrap_or_else(|| "-".to_owned()),
                        info.next_retry_at.as_deref().unwrap_or("-"),
                    );
                    if let Some(ref err) = info.last_error {
                        println!("    last_error: {err}");
                    }
                }
            }
            Ok(())
        }
        OutboxAction::Flush {
            retain_uploaded,
            respect_backoff,
        } => {
            let server_url = runtime.server_url.clone().ok_or_else(|| {
                anyhow::anyhow!(
                    "missing --server-url (or HEARD_SERVER_URL / config.json server_url)"
                )
            })?;
            let auth_token = runtime.auth_token.clone().unwrap_or_default();

            let recovery = recover_incomplete_sessions(&runtime.data_dir)?;
            let mut cfg = UploaderConfig::new(server_url, auth_token);
            cfg.retain_uploaded = retain_uploaded || runtime.persisted_config.retain_uploaded;
            let uploader = Uploader::new(cfg)?;
            let flush = uploader.flush_outbox(&outbox, !respect_backoff)?;

            if runtime.json {
                println!(
                    "{}",
                    serde_json::to_string_pretty(&OutboxFlushOutput {
                        recovered_from_staging: recovery.recovered.len(),
                        flush,
                    })?
                );
            } else {
                println!("recovered_from_staging: {}", recovery.recovered.len());
                println!("attempted: {}", flush.attempted);
                println!("uploaded: {}", flush.uploaded);
                println!("deduplicated: {}", flush.deduplicated);
                println!("retryable_failed: {}", flush.retryable_failed);
                println!("permanent_failed: {}", flush.permanent_failed);
                println!("remaining_pending: {}", flush.remaining_pending);
            }
            Ok(())
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::chunker::{ChunkedSessionConfig, ChunkedSessionWriter};
    use std::sync::Arc;
    use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
    use std::thread;

    fn temp_data_dir(label: &str) -> PathBuf {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "heard-cli-test-{}-{}-{id}",
            std::process::id(),
            label
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn blacklist_cli_actions_persist_get_set_add_remove() {
        let data_dir = temp_data_dir("blacklist");

        let initial = apply_blacklist_action(&data_dir, BlacklistAction::Get).unwrap();
        assert!(initial.use_default_blacklist);
        assert!(initial.custom_apps.is_empty());
        assert!(!initial.effective_apps.is_empty());

        let after_add = apply_blacklist_action(
            &data_dir,
            BlacklistAction::Add {
                apps: vec![
                    "com.Example.Player".to_owned(),
                    "com.other.music".to_owned(),
                ],
            },
        )
        .unwrap();
        assert_eq!(
            after_add.custom_apps,
            vec!["com.example.player", "com.other.music"]
        );

        let after_remove = apply_blacklist_action(
            &data_dir,
            BlacklistAction::Remove {
                apps: vec!["COM.EXAMPLE.PLAYER".to_owned()],
            },
        )
        .unwrap();
        assert_eq!(after_remove.custom_apps, vec!["com.other.music"]);

        let after_set = apply_blacklist_action(
            &data_dir,
            BlacklistAction::Set {
                apps: vec!["com.custom.app".to_owned()],
                no_default_blacklist: true,
                use_default_blacklist: false,
            },
        )
        .unwrap();
        assert!(!after_set.use_default_blacklist);
        assert_eq!(after_set.custom_apps, vec!["com.custom.app"]);
        assert_eq!(after_set.effective_apps, vec!["com.custom.app"]);

        let reloaded = RecorderConfig::load(&data_dir).unwrap();
        assert!(!reloaded.use_default_blacklist);
        assert_eq!(reloaded.custom_blacklist, vec!["com.custom.app"]);

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn offline_status_reports_stopped_and_real_disk_outbox_counts() {
        let data_dir = temp_data_dir("offline-status");

        // Seed 2 sessions into outbox, mark 1 permanent failure.
        let cfg1 = ChunkedSessionConfig::new(data_dir.clone(), "zoom", 8_000, 60);
        let mut w1 = ChunkedSessionWriter::create(cfg1).unwrap();
        w1.write_frame(10, -10).unwrap();
        w1.finish_and_seal().unwrap();

        let cfg2 = ChunkedSessionConfig::new(data_dir.clone(), "feishu", 8_000, 60);
        let mut w2 = ChunkedSessionWriter::create(cfg2).unwrap();
        w2.write_frame(20, -20).unwrap();
        w2.finish_and_seal().unwrap();

        let outbox = Outbox::new(data_dir.clone());
        let entries = outbox.list().unwrap();
        assert_eq!(entries.len(), 2);
        let mut failed_state = entries[0].state.clone();
        failed_state.record_permanent_failure("HTTP 400");
        outbox.save_state(&entries[0], &failed_state).unwrap();

        let runtime = ResolvedRuntimeArgs {
            data_dir: data_dir.clone(),
            server_url: Some("http://127.0.0.1:8080".to_owned()),
            auth_token: None,
            persisted_config: RecorderConfig::default(),
            json: true,
        };
        let status = resolve_status(&runtime).unwrap();
        assert_eq!(status.state, "stopped");
        assert_eq!(status.outbox_pending, 1);
        assert_eq!(status.outbox_failed, 1);
        assert!(status.server_configured);
        assert_eq!(status.recording_duration_sec, 0.0);

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[cfg(unix)]
    #[test]
    fn unix_socket_ipc_supports_status_start_stop_blacklist_and_stale_cleanup() {
        let data_dir = temp_data_dir("ipc-socket");
        let sock_path = control_socket_path(&data_dir);

        // Leave a stale file at control.sock to verify stale cleanup on bind.
        fs::write(&sock_path, b"stale").unwrap();

        let server = ControlServer::bind(&data_dir).unwrap();
        let mode = fs::metadata(server.socket_path())
            .unwrap()
            .permissions()
            .mode()
            & 0o777;
        assert_eq!(mode, 0o600, "control.sock must have 0600 permissions");

        let done = Arc::new(AtomicBool::new(false));
        let done_bg = Arc::clone(&done);
        let dir_bg = data_dir.clone();

        let server_thread = thread::spawn(move || {
            let mut recording = false;
            let mut active_session: Option<String> = None;
            let mut cfg = RecorderConfig::load(&dir_bg).unwrap_or_default();

            while !done_bg.load(Ordering::Acquire) {
                server.poll_once(|req| match req {
                    ControlRequest::Status => ControlResponse {
                        ok: true,
                        error: None,
                        status: Some(RecorderStatus {
                            state: if recording { "recording" } else { "idle" }.to_owned(),
                            active_meeting_app: if recording {
                                Some("manual".to_owned())
                            } else {
                                None
                            },
                            recording_duration_sec: if recording { 12.5 } else { 0.0 },
                            outbox_pending: 0,
                            outbox_failed: 0,
                            server_configured: true,
                        }),
                        blacklist: None,
                        session_client_id: None,
                        message: None,
                    },
                    ControlRequest::Start { title_hint, .. } => {
                        recording = true;
                        let sid = "test-session-123".to_owned();
                        active_session = Some(sid.clone());
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: None,
                            session_client_id: Some(sid),
                            message: Some(format!("started ({title_hint:?})")),
                        }
                    }
                    ControlRequest::Stop => {
                        recording = false;
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: None,
                            session_client_id: active_session.take(),
                            message: Some("sealed".to_owned()),
                        }
                    }
                    ControlRequest::BlacklistGet => ControlResponse {
                        ok: true,
                        error: None,
                        status: None,
                        blacklist: Some(cfg.blacklist_snapshot()),
                        session_client_id: None,
                        message: None,
                    },
                    ControlRequest::BlacklistSet {
                        apps,
                        use_default_blacklist,
                    } => {
                        cfg.custom_blacklist = apps;
                        if let Some(use_def) = use_default_blacklist {
                            cfg.use_default_blacklist = use_def;
                        }
                        cfg.normalize();
                        let _ = cfg.save(&dir_bg);
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: Some(cfg.blacklist_snapshot()),
                            session_client_id: None,
                            message: Some("updated".to_owned()),
                        }
                    }
                });
                thread::sleep(Duration::from_millis(5));
            }
        });

        let st1 = send_control_request(&data_dir, &ControlRequest::Status)
            .unwrap()
            .status
            .unwrap();
        assert_eq!(st1.state, "idle");

        let start_resp = send_control_request(
            &data_dir,
            &ControlRequest::Start {
                title_hint: Some("Design Review".to_owned()),
                tags: vec!["eng".to_owned()],
            },
        )
        .unwrap();
        assert_eq!(
            start_resp.session_client_id.as_deref(),
            Some("test-session-123")
        );

        let st2 = send_control_request(&data_dir, &ControlRequest::Status)
            .unwrap()
            .status
            .unwrap();
        assert_eq!(st2.state, "recording");
        assert_eq!(st2.recording_duration_sec, 12.5);

        let bl = apply_blacklist_action(
            &data_dir,
            BlacklistAction::Add {
                apps: vec!["com.live.music".to_owned()],
            },
        )
        .unwrap();
        assert_eq!(bl.custom_apps, vec!["com.live.music"]);

        let stop_resp = send_control_request(&data_dir, &ControlRequest::Stop).unwrap();
        assert_eq!(
            stop_resp.session_client_id.as_deref(),
            Some("test-session-123")
        );

        let st3 = send_control_request(&data_dir, &ControlRequest::Status)
            .unwrap()
            .status
            .unwrap();
        assert_eq!(st3.state, "idle");

        done.store(true, Ordering::Release);
        server_thread.join().unwrap();
        assert!(
            !sock_path.exists(),
            "control.sock must be removed cleanly on ControlServer drop"
        );

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn cli_parses_new_subcommands_and_global_flags() {
        let status_cli =
            Cli::try_parse_from(["heard-recorder", "status", "--json", "--data-dir", "/tmp/d"])
                .unwrap();
        assert!(status_cli.json);
        assert_eq!(status_cli.data_dir, Some(PathBuf::from("/tmp/d")));
        assert!(matches!(status_cli.command, Commands::Status));

        let start_cli = Cli::try_parse_from([
            "heard-recorder",
            "start",
            "--title-hint",
            "Standup",
            "--tag",
            "daily",
            "--tag",
            "eng",
            "--json",
        ])
        .unwrap();
        assert!(start_cli.json);
        match start_cli.command {
            Commands::Start { title_hint, tags } => {
                assert_eq!(title_hint.as_deref(), Some("Standup"));
                assert_eq!(tags, vec!["daily", "eng"]);
            }
            _ => panic!("expected Start"),
        }

        let flush_cli = Cli::try_parse_from([
            "heard-recorder",
            "outbox",
            "flush",
            "--server-url",
            "http://127.0.0.1:8080",
            "--auth-token",
            "tok",
            "--json",
        ])
        .unwrap();
        assert_eq!(
            flush_cli.server_url.as_deref(),
            Some("http://127.0.0.1:8080")
        );
        assert_eq!(flush_cli.auth_token.as_deref(), Some("tok"));
        assert!(matches!(
            flush_cli.command,
            Commands::Outbox {
                action: OutboxAction::Flush { .. }
            }
        ));

        let daemon_cli = Cli::try_parse_from([
            "heard-recorder",
            "daemon",
            "--chunk-secs",
            "60",
            "--auto-detect",
            "--preroll-secs",
            "10",
            "--server-url",
            "http://127.0.0.1:8080",
        ])
        .unwrap();
        match daemon_cli.command {
            Commands::Daemon {
                chunk_secs,
                auto_detect,
                preroll_secs,
                ..
            } => {
                assert_eq!(chunk_secs, 60);
                assert!(auto_detect);
                assert_eq!(preroll_secs, 10);
            }
            _ => panic!("expected Daemon"),
        }
    }

    #[test]
    fn corrupted_config_json_returns_parse_error_instead_of_falling_back_to_defaults() {
        let data_dir = temp_data_dir("corrupt-config");
        fs::write(
            config_file_path(&data_dir),
            br#"{"retain_uploaded": true, "custom_blacklist": ["com.music"],}"#,
        )
        .unwrap();

        let err = RecorderConfig::load(&data_dir).expect_err("malformed JSON must error");
        assert!(err.to_string().contains("failed to parse"));

        let runtime_err = ResolvedRuntimeArgs::from_cli(Some(data_dir.clone()), None, None, false)
            .expect_err("ResolvedRuntimeArgs must not swallow malformed config.json");
        assert!(runtime_err.to_string().contains("failed to parse"));

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn overriding_server_url_does_not_leak_persisted_auth_token_to_different_origin() {
        let data_dir = temp_data_dir("cross-origin-token");
        let cfg = RecorderConfig {
            server_url: Some("http://127.0.0.1:8080".to_owned()),
            auth_token: Some("secret-token-A".to_owned()),
            retain_uploaded: true,
            ..RecorderConfig::default()
        };
        cfg.save(&data_dir).unwrap();

        // No override -> uses persisted server A and token A.
        let r_default =
            ResolvedRuntimeArgs::from_cli(Some(data_dir.clone()), None, None, false).unwrap();
        assert_eq!(r_default.server_url.as_deref(), Some("http://127.0.0.1:8080"));
        assert_eq!(r_default.auth_token.as_deref(), Some("secret-token-A"));

        // Same origin with trailing slash -> safe to reuse token A.
        let r_same = ResolvedRuntimeArgs::from_cli(
            Some(data_dir.clone()),
            Some("http://127.0.0.1:8080/".to_owned()),
            None,
            false,
        )
        .unwrap();
        assert_eq!(r_same.auth_token.as_deref(), Some("secret-token-A"));

        // Different server B without explicit --auth-token -> MUST error clearly (never leak A's token!).
        let err = ResolvedRuntimeArgs::from_cli(
            Some(data_dir.clone()),
            Some("http://127.0.0.1:9090".to_owned()),
            None,
            false,
        )
        .expect_err("cross-origin server override without explicit token must fail");
        assert!(
            err.to_string().contains("refusing to reuse persisted auth_token"),
            "unexpected error: {err}"
        );

        // Different server B WITH explicit --auth-token -> succeeds with B's token.
        let r_b = ResolvedRuntimeArgs::from_cli(
            Some(data_dir.clone()),
            Some("http://127.0.0.1:9090".to_owned()),
            Some("secret-token-B".to_owned()),
            false,
        )
        .unwrap();
        assert_eq!(r_b.server_url.as_deref(), Some("http://127.0.0.1:9090"));
        assert_eq!(r_b.auth_token.as_deref(), Some("secret-token-B"));

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn record_rejects_conflicting_output_with_chunk_secs_or_outbox_dir() {
        assert!(
            Cli::try_parse_from([
                "heard-recorder",
                "record",
                "-o",
                "out.wav",
                "--chunk-secs",
                "60",
            ])
            .is_err()
        );
        assert!(
            Cli::try_parse_from([
                "heard-recorder",
                "record",
                "-o",
                "out.wav",
                "--outbox-dir",
                "/tmp/alt",
            ])
            .is_err()
        );
        // Single-file alone and chunked alone remain valid.
        assert!(Cli::try_parse_from(["heard-recorder", "record", "-o", "out.wav"]).is_ok());
        assert!(
            Cli::try_parse_from([
                "heard-recorder",
                "record",
                "--chunk-secs",
                "60",
                "--outbox-dir",
                "/tmp/alt",
            ])
            .is_ok()
        );
    }

    #[test]
    fn blacklist_snapshot_with_overrides_incorporates_daemon_cli_flags() {
        let cfg = RecorderConfig {
            use_default_blacklist: true,
            custom_blacklist: vec!["com.custom.one".to_owned()],
            ..RecorderConfig::default()
        };

        let snap = cfg.blacklist_snapshot_with_overrides(
            &["com.cli.extra".to_owned()],
            true, // --no-default-blacklist
        );
        assert!(!snap.use_default_blacklist);
        assert!(snap.effective_apps.contains(&"com.custom.one".to_owned()));
        assert!(snap.effective_apps.contains(&"com.cli.extra".to_owned()));
        assert!(
            !snap.effective_apps.contains(&"com.apple.music".to_owned()),
            "default entertainment app must be excluded when --no-default-blacklist is active"
        );
    }

    #[cfg(unix)]
    #[test]
    fn idle_slow_clients_do_not_block_ipc_and_disconnected_start_is_dropped() {
        let data_dir = temp_data_dir("nonblocking-ipc");
        let server = ControlServer::bind(&data_dir).unwrap();
        let sock_path = server.socket_path().to_path_buf();

        let done = Arc::new(AtomicBool::new(false));
        let done_bg = Arc::clone(&done);
        let server_thread = thread::spawn(move || {
            while !done_bg.load(Ordering::Acquire) {
                server.poll_once(|req| match req {
                    ControlRequest::Status => ControlResponse {
                        ok: true,
                        error: None,
                        status: Some(RecorderStatus {
                            state: "idle".to_owned(),
                            active_meeting_app: None,
                            recording_duration_sec: 0.0,
                            outbox_pending: 0,
                            outbox_failed: 0,
                            server_configured: false,
                        }),
                        blacklist: None,
                        session_client_id: None,
                        message: None,
                    },
                    _ => ControlResponse::err("unexpected"),
                });
                thread::sleep(Duration::from_millis(5));
            }
        });

        // Two idle clients connect and send nothing at all.
        let _idle1 = UnixStream::connect(&sock_path).unwrap();
        let _idle2 = UnixStream::connect(&sock_path).unwrap();

        // Third client must receive immediate Status response well under 1s!
        let t0 = Instant::now();
        let resp = send_control_request(&data_dir, &ControlRequest::Status).unwrap();
        assert_eq!(resp.status.unwrap().state, "idle");
        assert!(
            t0.elapsed() < Duration::from_secs(1),
            "slow idle clients must not block Status IPC (took {:?})",
            t0.elapsed()
        );

        done.store(true, Ordering::Release);
        server_thread.join().unwrap();

        // Now test that a disconnected Start request queued before poll_once is NEVER executed!
        let server2 = ControlServer::bind(&data_dir).unwrap();
        let sock_path2 = server2.socket_path().to_path_buf();
        {
            let mut client = UnixStream::connect(&sock_path2).unwrap();
            let payload =
                serde_json::to_vec(&ControlRequest::Start {
                    title_hint: Some("ghost".to_owned()),
                    tags: vec![],
                })
                .unwrap();
            client.write_all(&payload).unwrap();
            client.write_all(b"\n").unwrap();
            client.flush().unwrap();
            // Give the server's client thread a moment to read & enqueue the request,
            // then abruptly close the client socket (simulating client timeout/exit).
            thread::sleep(Duration::from_millis(40));
            drop(client);
        }
        thread::sleep(Duration::from_millis(40));

        let mut executed_starts = 0usize;
        server2.poll_once(|req| {
            if matches!(req, ControlRequest::Start { .. }) {
                executed_starts += 1;
            }
            ControlResponse::err("should not run")
        });
        assert_eq!(
            executed_starts, 0,
            "disconnected/timed-out Start request must be dropped without executing side effects"
        );

        drop(server2);
        let _ = fs::remove_dir_all(&data_dir);
    }

    #[cfg(unix)]
    #[test]
    fn large_blacklist_roundtrips_over_ipc_and_oversized_rejects_without_desyncing_disk() {
        let data_dir = temp_data_dir("big-bl");
        // Pre-populate upload fields on disk to also verify daemon BlacklistSet preserves them!
        let initial_disk = RecorderConfig {
            server_url: Some("https://heard.example.com".to_owned()),
            auth_token: Some("keep-me".to_owned()),
            retain_uploaded: true,
            ..RecorderConfig::default()
        };
        initial_disk.save(&data_dir).unwrap();

        let server = ControlServer::bind(&data_dir).unwrap();
        let done = Arc::new(AtomicBool::new(false));
        let done_bg = Arc::clone(&done);
        let dir_bg = data_dir.clone();

        let server_thread = thread::spawn(move || {
            let mut live_cfg = RecorderConfig::default();
            while !done_bg.load(Ordering::Acquire) {
                server.poll_once(|req| match req {
                    ControlRequest::BlacklistGet => ControlResponse {
                        ok: true,
                        error: None,
                        status: None,
                        blacklist: Some(live_cfg.blacklist_snapshot()),
                        session_client_id: None,
                        message: None,
                    },
                    ControlRequest::BlacklistSet {
                        apps,
                        use_default_blacklist,
                    } => {
                        let mut disk = RecorderConfig::load(&dir_bg).unwrap();
                        disk.custom_blacklist = apps;
                        if let Some(use_def) = use_default_blacklist {
                            disk.use_default_blacklist = use_def;
                        }
                        disk.normalize();
                        disk.save(&dir_bg).unwrap();
                        live_cfg = disk;
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: Some(live_cfg.blacklist_snapshot()),
                            session_client_id: None,
                            message: Some("updated".to_owned()),
                        }
                    }
                    _ => ControlResponse::err("unexpected"),
                });
                thread::sleep(Duration::from_millis(5));
            }
        });

        // 1. 1500 bundle IDs (> 64 KiB response!) must succeed over 1 MiB IPC cleanly!
        let apps_1500: Vec<String> = (0..1500)
            .map(|i| format!("com.example.entertainment.app{i:04}"))
            .collect();
        let snap = apply_blacklist_action(
            &data_dir,
            BlacklistAction::Set {
                apps: apps_1500.clone(),
                no_default_blacklist: false,
                use_default_blacklist: false,
            },
        )
        .unwrap();
        assert_eq!(snap.custom_apps.len(), 1500);

        let snap_get = apply_blacklist_action(&data_dir, BlacklistAction::Get).unwrap();
        assert_eq!(snap_get.custom_apps.len(), 1500);

        // Verify upload fields in config.json were preserved!
        let disk_after_1500 = RecorderConfig::load(&data_dir).unwrap();
        assert_eq!(
            disk_after_1500.server_url.as_deref(),
            Some("https://heard.example.com")
        );
        assert_eq!(disk_after_1500.auth_token.as_deref(), Some("keep-me"));
        assert!(disk_after_1500.retain_uploaded);

        // 2. Intentionally oversized (> 1 MiB) list must fail BEFORE touching disk or live daemon!
        let huge_apps: Vec<String> = (0..25_000)
            .map(|i| format!("com.example.very.long.bundle.identifier.entry{i:06}"))
            .collect();
        let err = apply_blacklist_action(
            &data_dir,
            BlacklistAction::Set {
                apps: huge_apps,
                no_default_blacklist: false,
                use_default_blacklist: false,
            },
        )
        .expect_err("oversized blacklist must be rejected before writing disk");
        assert!(
            err.to_string().contains("exceeds maximum allowed size"),
            "unexpected error: {err}"
        );

        // Disk and live daemon remain 100% in sync at 1500 entries!
        let disk_after_huge = RecorderConfig::load(&data_dir).unwrap();
        assert_eq!(disk_after_huge.custom_blacklist.len(), 1500);
        let live_after_huge = apply_blacklist_action(&data_dir, BlacklistAction::Get).unwrap();
        assert_eq!(live_after_huge.custom_apps.len(), 1500);

        done.store(true, Ordering::Release);
        server_thread.join().unwrap();
        let _ = fs::remove_dir_all(&data_dir);
    }
}
