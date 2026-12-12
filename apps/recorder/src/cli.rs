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
use std::io::{BufRead, BufReader, Read, Write};
use std::path::{Path, PathBuf};
use std::time::Duration;

#[cfg(unix)]
use std::os::unix::fs::PermissionsExt;
#[cfg(unix)]
use std::os::unix::net::{UnixListener, UnixStream};

const CONFIG_FILE_NAME: &str = "config.json";
const CONTROL_SOCKET_NAME: &str = "control.sock";
const MAX_IPC_LINE_BYTES: u64 = 64 * 1024;
const IPC_IO_TIMEOUT: Duration = Duration::from_secs(5);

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
        if !path.exists() {
            return Ok(Self::default());
        }
        let bytes =
            fs::read(&path).with_context(|| format!("failed to read {}", path.display()))?;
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
        let default_apps: Vec<String> = DEFAULT_ENTERTAINMENT_BLACKLIST
            .iter()
            .map(|s| (*s).to_owned())
            .collect();
        let mut effective: BTreeSet<String> = BTreeSet::new();
        if self.use_default_blacklist {
            effective.extend(default_apps.iter().cloned());
        }
        effective.extend(self.custom_blacklist.iter().cloned());
        BlacklistSnapshot {
            use_default_blacklist: self.use_default_blacklist,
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
pub struct ControlServer {
    socket_path: PathBuf,
    listener: UnixListener,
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

        Ok(Self {
            socket_path,
            listener,
        })
    }

    pub fn poll_once<F>(&self, mut handler: F)
    where
        F: FnMut(ControlRequest) -> ControlResponse,
    {
        loop {
            match self.listener.accept() {
                Ok((stream, _addr)) => {
                    handle_ipc_client(stream, &mut handler);
                }
                Err(err) if err.kind() == std::io::ErrorKind::WouldBlock => break,
                Err(err) => {
                    eprintln!("ipc: warning: accept error on control socket: {err}");
                    break;
                }
            }
        }
    }

    pub fn socket_path(&self) -> &Path {
        &self.socket_path
    }
}

#[cfg(unix)]
impl Drop for ControlServer {
    fn drop(&mut self) {
        let _ = fs::remove_file(&self.socket_path);
    }
}

#[cfg(unix)]
fn handle_ipc_client<F>(mut stream: UnixStream, handler: &mut F)
where
    F: FnMut(ControlRequest) -> ControlResponse,
{
    let _ = stream.set_nonblocking(false);
    let _ = stream.set_read_timeout(Some(IPC_IO_TIMEOUT));
    let _ = stream.set_write_timeout(Some(IPC_IO_TIMEOUT));

    let response = match read_ipc_request(&stream) {
        Ok(req) => handler(req),
        Err(err) => ControlResponse::err(format!("invalid IPC request: {err:#}")),
    };

    if let Ok(mut bytes) = serde_json::to_vec(&response) {
        bytes.push(b'\n');
        let _ = stream.write_all(&bytes);
        let _ = stream.flush();
    }
}

#[cfg(unix)]
fn read_ipc_request(stream: &UnixStream) -> Result<ControlRequest> {
    let mut reader = BufReader::new(stream.take(MAX_IPC_LINE_BYTES));
    let mut line = String::new();
    let n = reader
        .read_line(&mut line)
        .context("failed to read request line")?;
    if n == 0 {
        bail!("empty request");
    }
    serde_json::from_str(line.trim()).context("failed to parse JSON request")
}

#[cfg(unix)]
pub fn try_send_control_request(
    data_dir: &Path,
    req: &ControlRequest,
) -> Result<Option<ControlResponse>> {
    let socket_path = control_socket_path(data_dir);
    if !socket_path.exists() {
        return Ok(None);
    }
    let mut stream = match UnixStream::connect(&socket_path) {
        Ok(s) => s,
        Err(err)
            if matches!(
                err.kind(),
                std::io::ErrorKind::NotFound | std::io::ErrorKind::ConnectionRefused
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

    let mut payload = serde_json::to_vec(req).context("failed to serialize IPC request")?;
    payload.push(b'\n');
    stream
        .write_all(&payload)
        .context("failed to write IPC request")?;
    stream.flush()?;

    let mut reader = BufReader::new(stream.take(MAX_IPC_LINE_BYTES));
    let mut line = String::new();
    let n = reader
        .read_line(&mut line)
        .context("failed to read IPC response")?;
    if n == 0 {
        bail!("daemon closed control socket without sending a response");
    }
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
        #[arg(short, long)]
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
    pub json: bool,
}

impl ResolvedRuntimeArgs {
    pub fn from_cli(
        data_dir: Option<PathBuf>,
        server_url: Option<String>,
        auth_token: Option<String>,
        json: bool,
    ) -> Result<Self> {
        let data_dir = data_dir.unwrap_or_else(default_data_dir);
        let persisted = RecorderConfig::load(&data_dir).unwrap_or_default();

        let server_url = server_url
            .or_else(|| std::env::var("HEARD_SERVER_URL").ok())
            .or(persisted.server_url)
            .map(|s| s.trim().to_owned())
            .filter(|s| !s.is_empty());
        let auth_token = auth_token
            .or_else(|| std::env::var("HEARD_AUTH_TOKEN").ok())
            .or(persisted.auth_token)
            .map(|s| s.trim().to_owned())
            .filter(|s| !s.is_empty());

        Ok(Self {
            data_dir,
            server_url,
            auth_token,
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

pub fn apply_blacklist_action(
    data_dir: &Path,
    action: BlacklistAction,
) -> Result<BlacklistSnapshot> {
    match action {
        BlacklistAction::Get => {
            if let Some(resp) = try_send_control_request(data_dir, &ControlRequest::BlacklistGet)?
                && resp.ok
                && let Some(snapshot) = resp.blacklist
            {
                return Ok(snapshot);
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
            cfg.save(data_dir)?;

            if let Some(resp) = try_send_control_request(
                data_dir,
                &ControlRequest::BlacklistSet {
                    apps: cfg.custom_blacklist.clone(),
                    use_default_blacklist: use_defaults_opt,
                },
            )? && resp.ok
                && let Some(snapshot) = resp.blacklist
            {
                return Ok(snapshot);
            }
            Ok(cfg.blacklist_snapshot())
        }
        BlacklistAction::Add { apps } => {
            let mut cfg = RecorderConfig::load(data_dir)?;
            cfg.custom_blacklist.extend(apps);
            cfg.normalize();
            cfg.save(data_dir)?;

            if let Some(resp) = try_send_control_request(
                data_dir,
                &ControlRequest::BlacklistSet {
                    apps: cfg.custom_blacklist.clone(),
                    use_default_blacklist: None,
                },
            )? && resp.ok
                && let Some(snapshot) = resp.blacklist
            {
                return Ok(snapshot);
            }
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
            cfg.save(data_dir)?;

            if let Some(resp) = try_send_control_request(
                data_dir,
                &ControlRequest::BlacklistSet {
                    apps: cfg.custom_blacklist.clone(),
                    use_default_blacklist: None,
                },
            )? && resp.ok
                && let Some(snapshot) = resp.blacklist
            {
                return Ok(snapshot);
            }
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
            let persisted = RecorderConfig::load(&runtime.data_dir).unwrap_or_default();

            let recovery = recover_incomplete_sessions(&runtime.data_dir)?;
            let mut cfg = UploaderConfig::new(server_url, auth_token);
            cfg.retain_uploaded = retain_uploaded || persisted.retain_uploaded;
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
}
