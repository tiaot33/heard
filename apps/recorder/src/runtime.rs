use crate::capture::watchdog::WatchdogConfig;
#[cfg(any(target_os = "macos", target_os = "windows"))]
use crate::chunker::{self, StagedSessionForSeal};
#[cfg(target_os = "macos")]
use crate::chunker::{ChunkedSessionConfig, recover_incomplete_sessions};
#[cfg(any(target_os = "macos", target_os = "windows"))]
use crate::cli::{
    ConfigDirLock, ControlRequestMeta, ControlResponse, validate_combined_config_ipc_bounds,
};
#[cfg(target_os = "macos")]
use crate::cli::{
    self, ConfigPatch, ConfigReloadEffects, ControlRequest, PreparedConfigReload, RecorderStatus,
    ResolvedRuntimeArgs, validate_builtin_blacklist_keys, validate_builtin_meeting_keys,
};
use crate::cli::{
    ConfigSnapshot, DaemonCliOverrides, DaemonRuntimeConfig, RecorderConfig, SettingsSaveDelta,
    control_endpoint_display,
};
#[cfg(any(target_os = "macos", target_os = "windows"))]
use crate::cli::{normalize_server_url, normalized_server_url_key};
pub use crate::detect::rules::{ActiveAudioAppSnapshot, AudioAppClassification};
#[cfg(any(target_os = "macos", target_os = "windows"))]
use crate::detect::rules::{BlacklistConfig, DetectorConfig};
#[cfg(any(target_os = "macos", target_os = "windows", test))]
use crate::detect::rules::MeetingDetector;
#[cfg(target_os = "macos")]
use crate::detect::rules::build_active_audio_apps_snapshot;
use crate::outbox::{Outbox, RecentUploadsStore, UploadedSessionRecord};
#[cfg(any(target_os = "macos", target_os = "windows"))]
use crate::meta::{format_rfc3339_utc, now_utc, parse_strict_rfc3339};
use crate::state::RecorderState;
use crate::uploader::{ActiveUploadProgress, Uploader, UploaderConfig};
#[cfg(any(target_os = "macos", target_os = "windows"))]
use crate::uploader::{
    ConnectionCheckStatus, LocalInferControlOutcome, PollJobOutcome, ServerConnectionReport,
    ServerOpsOutcome, ServerOpsReport, classify_safe_error_summary, fetch_server_ops_status,
    pause_local_infer, probe_server_connection, resume_local_infer, unload_local_infer,
};
use anyhow::{Context, Result, bail};
use serde::{Deserialize, Serialize};
#[cfg(any(target_os = "macos", target_os = "windows"))]
use std::collections::HashMap;
use std::fmt;
use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Condvar, Mutex, RwLock, mpsc};
use std::thread;
use std::time::{Duration, Instant};
#[cfg(any(target_os = "macos", target_os = "windows"))]
use std::time::SystemTime;

#[cfg(target_os = "macos")]
use crate::capture::{self, TrackMetrics, create_ring_buffer, mic};
#[cfg(target_os = "macos")]
use crate::detect::DEFAULT_HAL_DEBOUNCE;
#[cfg(target_os = "macos")]
use crate::mixer::{self, AudioMixerHandle, MixerConfig};
#[cfg(target_os = "macos")]
use crate::state::StateMachine;

pub const RING_BUFFER_CAPACITY: usize = 192_000;
#[cfg(target_os = "macos")]
pub const NOMINAL_RATE_POLL_INTERVAL: Duration = Duration::from_millis(250);
#[cfg(target_os = "macos")]
pub const REBUILD_RETRY_INTERVAL: Duration = Duration::from_millis(1_500);
#[cfg(target_os = "macos")]
const EMPIRICAL_NOMINAL_SNAP_REL: f64 = 0.001;
#[cfg(target_os = "macos")]
pub const EFFECTIVE_RATE_UPDATE_THRESHOLD_HZ: f64 = 0.5;
#[cfg(target_os = "macos")]
pub const HFP_NOMINAL_RATE_THRESHOLD_HZ: f64 = 24_000.0;
#[cfg(target_os = "macos")]
const EXCLUSION_RETRY_BASE: Duration = Duration::from_millis(500);
#[cfg(target_os = "macos")]
const EXCLUSION_RETRY_MAX: Duration = Duration::from_secs(4);
#[cfg(any(target_os = "macos", target_os = "windows"))]
const DAEMON_UPLOAD_POLL_INTERVAL: Duration = Duration::from_secs(5);
#[cfg(any(target_os = "macos", target_os = "windows"))]
const JOB_STATUS_POLL_INTERVAL: Duration = Duration::from_secs(10);
#[cfg(any(target_os = "macos", target_os = "windows"))]
const MAX_ACTIVE_JOB_POLLS_PER_TICK: usize = 3;
#[cfg(any(target_os = "macos", target_os = "windows"))]
const MAX_JOB_POLL_AGE_SECS: i64 = 6 * 3600;
#[cfg(any(target_os = "macos", target_os = "windows"))]
const OUTBOX_REFRESH_INTERVAL: Duration = Duration::from_secs(2);
#[cfg(any(target_os = "macos", target_os = "windows"))]
const SNAPSHOT_RECORDING_REFRESH_INTERVAL: Duration = Duration::from_millis(250);
#[cfg(any(target_os = "macos", target_os = "windows"))]
const SNAPSHOT_IDLE_REFRESH_INTERVAL: Duration = Duration::from_secs(1);
#[cfg(any(target_os = "macos", target_os = "windows"))]
const INTERNAL_CMD_TIMEOUT: Duration = Duration::from_secs(10);
#[cfg(any(target_os = "macos", target_os = "windows"))]
const UPLOADER_SHUTDOWN_GRACE: Duration = Duration::from_secs(3);

pub type StatusListener = Arc<dyn Fn(&RuntimeStatusSnapshot) + Send + Sync>;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ConfigApplyWarningKind {
    UploaderReconfigureFailed,
    StandbyPreRollStartFailed,
    StandbyPreRollRestartFailed,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ConfigApplyWarning {
    pub kind: ConfigApplyWarningKind,
    pub detail: String,
}

impl ConfigApplyWarning {
    pub fn summary(&self) -> String {
        match self.kind {
            ConfigApplyWarningKind::UploaderReconfigureFailed => {
                format!("failed to reconfigure background uploader: {}", self.detail)
            }
            ConfigApplyWarningKind::StandbyPreRollStartFailed => {
                format!("failed to start standby pre-roll capture: {}", self.detail)
            }
            ConfigApplyWarningKind::StandbyPreRollRestartFailed => {
                format!(
                    "failed to restart standby pre-roll capture: {}",
                    self.detail
                )
            }
        }
    }
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ConfigApplyOutcome {
    pub snapshot: ConfigSnapshot,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub warnings: Vec<ConfigApplyWarning>,
}

impl ConfigApplyOutcome {
    pub fn has_warnings(&self) -> bool {
        !self.warnings.is_empty()
    }

    pub fn warnings_summary(&self) -> String {
        self.warnings
            .iter()
            .map(ConfigApplyWarning::summary)
            .collect::<Vec<_>>()
            .join("; ")
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize, Default)]
#[serde(rename_all = "snake_case")]
pub enum CaptureAvailability {
    #[default]
    Ready,
    NoInputDevice,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RetryCaptureOutcome {
    /// A live capture stream (standby pre-roll or active recording) was verified or rebuilt.
    CaptureReady,
    /// Only a default input endpoint probe ran (`auto_detect` off or `pre_roll_secs == 0`);
    /// an input device was detected without starting a full capture stream.
    InputDeviceDetected,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum PlatformAlertKind {
    WindowsExtremeLoopbackConflict,
    MacosTapAllZeroWarning,
    MicrophoneUnavailable,
    CaptureWarning,
    UploadAuthFailed,
    UploadServerOffline,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RecentSessionRef {
    pub session_client_id: String,
    pub source_app: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub title_hint: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub tags: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub server_session_id: Option<String>,
    #[serde(default)]
    pub is_recording: bool,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum SessionMetadataUpdateTarget {
    ActiveRecording,
    PendingSealing,
    LocalOutbox,
    RemoteServer,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct SessionMetadataUpdateOutcome {
    pub target: SessionMetadataUpdateTarget,
    pub session_client_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub server_session_id: Option<String>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
pub struct RetryFailedOutboxOutcome {
    pub reset_count: usize,
    pub trigger_seq: Option<u64>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct PlatformAlert {
    pub kind: PlatformAlertKind,
    pub title: String,
    pub message: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub silent_secs: Option<u64>,
}

/// Classifies a capture-start failure into a structured `PlatformAlert`. Missing-microphone errors
/// (such as Windows WASAPI `0x80070490` / zero active input endpoints or missing default mic) map
/// to `PlatformAlertKind::MicrophoneUnavailable` with actionable guidance instead of an opaque
/// driver HRESULT.
pub fn classify_capture_start_error(err: &anyhow::Error, fallback_title: &str) -> PlatformAlert {
    if crate::capture::mic::is_no_input_device_error(err) {
        PlatformAlert {
            kind: PlatformAlertKind::MicrophoneUnavailable,
            title: "No Microphone Detected".to_owned(),
            message: "Recording can't start because no active microphone or default input device was found. Connect a microphone or choose a default input device in System Settings, then retry.".to_owned(),
            silent_secs: None,
        }
    } else {
        PlatformAlert {
            kind: PlatformAlertKind::CaptureWarning,
            title: fallback_title.to_owned(),
            message: format!("{err:#}"),
            silent_secs: None,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct MacosTccReadiness {
    pub microphone_status: String,
    pub microphone_authorized: bool,
    /// True when base CoreAudio Process Tap (`CATapDescription`, macOS 14.4+) is available.
    pub tap_api_supported: bool,
    /// True when optional bundle-ID Process Tap selector (`bundleIDs`, macOS 26.0+) is available.
    pub tap_bundle_id_filter_supported: bool,
    pub system_audio_permission_note: String,
    pub bundle_id: String,
    pub signing_status: String,
    pub usage_descriptions_present: bool,
    pub audio_process_count: usize,
}

impl MacosTccReadiness {
    /// Returns true when macOS microphone authorization and CoreAudio Process Tap API support
    /// are ready for automatic standby pre-roll and automatic meeting-triggered capture.
    pub fn is_auto_capture_ready(&self) -> bool {
        self.microphone_authorized && self.tap_api_supported
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct OutboxFlushSnapshot {
    pub seq: u64,
    #[serde(default)]
    pub trigger_seq: u64,
    #[serde(default)]
    pub ignore_backoff: bool,
    pub attempted: usize,
    pub uploaded: usize,
    pub deduplicated: usize,
    pub retryable_failed: usize,
    pub permanent_failed: usize,
    pub remaining_pending: usize,
    pub remaining_failed: usize,
    pub completed_at: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_error_kind: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub error: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct RuntimeStatusSnapshot {
    pub state: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub active_meeting_app: Option<String>,
    pub recording_duration_sec: f64,
    pub outbox_pending: usize,
    pub outbox_failed: usize,
    #[serde(default)]
    pub outbox_flushing: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub active_upload: Option<ActiveUploadProgress>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub outbox_last_error: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_outbox_flush: Option<OutboxFlushSnapshot>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub recent_uploads: Vec<UploadedSessionRecord>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub recent_session: Option<RecentSessionRef>,
    #[serde(default)]
    pub config_revision: u64,
    pub server_configured: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub server_url: Option<String>,
    pub server_url_override_active: bool,
    #[serde(default)]
    pub auth_token_configured: bool,
    #[serde(default)]
    pub loopback_token_discovered: bool,
    pub auth_token_override_active: bool,
    #[serde(default)]
    pub auth_token_revision: u64,
    pub auto_detect: bool,
    pub data_dir: PathBuf,
    pub ipc_endpoint: String,
    pub ipc_listening: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub active_session_id: Option<String>,
    pub background_sealing_count: usize,
    pub audio_process_count: usize,
    pub drift_compensation: bool,
    pub watchdog_stall_timeout_secs: f64,
    pub watchdog_zero_timeout_secs: f64,
    pub watchdog_debounce_secs: f64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub windows_loopback_mode: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub windows_excluded_pid: Option<u32>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub alerts: Vec<PlatformAlert>,
    #[serde(default)]
    pub capture_availability: CaptureAvailability,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub macos_tcc: Option<MacosTccReadiness>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub active_audio_apps: Vec<ActiveAudioAppSnapshot>,
}

fn auth_token_is_configured(token: Option<&str>) -> bool {
    token.is_some_and(|t| !t.trim().is_empty())
}

impl RuntimeStatusSnapshot {
    pub fn initial(startup: &RuntimeStartupArgs, cfg: &RecorderConfig, ipc_listening: bool) -> Self {
        let effective_server_url = startup
            .server_url
            .clone()
            .or_else(|| cfg.server_url.clone())
            .map(|u| u.trim().to_owned())
            .filter(|u| !u.is_empty());
        let startup_server_url_configured = startup
            .server_url
            .as_deref()
            .is_some_and(|u| !u.trim().is_empty());
        let startup_auth_token_configured = auth_token_is_configured(startup.auth_token.as_deref());
        let explicit_or_persisted_token =
            startup_auth_token_configured || auth_token_is_configured(cfg.auth_token.as_deref());
        let loopback_token_discovered = !explicit_or_persisted_token
            && effective_server_url.as_deref().is_some_and(|u| {
                crate::cli::discover_loopback_auth_token(u, &startup.data_dir).is_some()
            });
        let effective_auth_token_configured =
            explicit_or_persisted_token || loopback_token_discovered;
        Self {
            state: RecorderState::Idle.to_string(),
            active_meeting_app: None,
            recording_duration_sec: 0.0,
            outbox_pending: 0,
            outbox_failed: 0,
            outbox_flushing: false,
            active_upload: None,
            outbox_last_error: None,
            last_outbox_flush: None,
            recent_uploads: RecentUploadsStore::new(&startup.data_dir)
                .load()
                .into_iter()
                .take(5)
                .collect(),
            recent_session: None,
            config_revision: 1,
            server_configured: effective_server_url.is_some(),
            server_url: effective_server_url,
            server_url_override_active: startup_server_url_configured,
            auth_token_configured: effective_auth_token_configured,
            loopback_token_discovered,
            auth_token_override_active: startup_auth_token_configured,
            auth_token_revision: u64::from(effective_auth_token_configured),
            auto_detect: cfg.auto_detect,
            data_dir: startup.data_dir.clone(),
            ipc_endpoint: control_endpoint_display(&startup.data_dir),
            ipc_listening,
            active_session_id: None,
            background_sealing_count: 0,
            audio_process_count: 0,
            drift_compensation: startup.drift_compensation,
            watchdog_stall_timeout_secs: startup.watchdog_config.stall_timeout.as_secs_f64(),
            watchdog_zero_timeout_secs: startup.watchdog_config.zero_timeout.as_secs_f64(),
            watchdog_debounce_secs: startup.watchdog_config.debounce_duration.as_secs_f64(),
            windows_loopback_mode: None,
            windows_excluded_pid: None,
            alerts: Vec::new(),
            capture_availability: CaptureAvailability::Ready,
            macos_tcc: None,
            active_audio_apps: Vec::new(),
        }
    }

    pub fn is_microphone_unavailable(&self) -> bool {
        self.capture_availability == CaptureAvailability::NoInputDevice
            || self
                .alerts
                .iter()
                .any(|a| a.kind == PlatformAlertKind::MicrophoneUnavailable)
    }
}

#[derive(Clone)]
pub struct RuntimeStartupArgs {
    pub data_dir: PathBuf,
    pub server_url: Option<String>,
    pub auth_token: Option<String>,
    pub sample_rate: u32,
    pub drift_compensation: bool,
    pub watchdog_config: WatchdogConfig,
    pub extra_exclude_apps: Vec<String>,
    pub no_default_blacklist: bool,
    pub overrides: DaemonCliOverrides,
    pub install_signal_handler: bool,
    /// Optional caller-owned stop flag checked from the start of initialization so early
    /// termination signals abort startup before binding or leaving control endpoints behind.
    pub external_stop_flag: Option<Arc<AtomicBool>>,
    /// Optional GUI callback invoked when a duplicate desktop launch sends `FocusSettings`.
    pub focus_window_callback: Option<Arc<dyn Fn() + Send + Sync>>,
}

impl fmt::Debug for RuntimeStartupArgs {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("RuntimeStartupArgs")
            .field("data_dir", &self.data_dir)
            .field("server_url", &self.server_url)
            .field("auth_token", &self.auth_token.as_ref().map(|_| "[REDACTED]"))
            .field("sample_rate", &self.sample_rate)
            .field("drift_compensation", &self.drift_compensation)
            .field("watchdog_config", &self.watchdog_config)
            .field("extra_exclude_apps", &self.extra_exclude_apps)
            .field("no_default_blacklist", &self.no_default_blacklist)
            .field("overrides", &self.overrides)
            .field("install_signal_handler", &self.install_signal_handler)
            .finish()
    }
}

impl RuntimeStartupArgs {
    pub fn new(data_dir: PathBuf) -> Self {
        Self {
            data_dir,
            server_url: None,
            auth_token: None,
            sample_rate: 48_000,
            drift_compensation: false,
            watchdog_config: WatchdogConfig::default(),
            extra_exclude_apps: Vec::new(),
            no_default_blacklist: false,
            overrides: DaemonCliOverrides::default(),
            install_signal_handler: false,
            external_stop_flag: None,
            focus_window_callback: None,
        }
    }
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
struct DaemonOptions {
    data_dir: PathBuf,
    sample_rate: u32,
    #[cfg_attr(target_os = "windows", allow(dead_code))]
    drift_compensation: bool,
    watchdog_config: WatchdogConfig,
    extra_exclude_apps: Vec<String>,
    no_default_blacklist: bool,
    detector_config: DetectorConfig,
    runtime_cfg: DaemonRuntimeConfig,
    config_revision: u64,
    focus_window_callback: Option<Arc<dyn Fn() + Send + Sync>>,
    active_recording_title: Option<String>,
    active_recording_tags: Vec<String>,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
struct CommandMeta {
    deadline: Instant,
    cancelled: Arc<AtomicBool>,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
impl CommandMeta {
    fn new(timeout: Duration) -> (Self, Arc<AtomicBool>) {
        let cancelled = Arc::new(AtomicBool::new(false));
        (
            Self {
                deadline: Instant::now() + timeout,
                cancelled: Arc::clone(&cancelled),
            },
            cancelled,
        )
    }

    fn is_expired_or_cancelled(&self, stop_requested: &AtomicBool) -> bool {
        self.cancelled.load(Ordering::Acquire)
            || stop_requested.load(Ordering::Acquire)
            || Instant::now() >= self.deadline
    }
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
enum RuntimeCommand {
    Start {
        title_hint: Option<String>,
        tags: Vec<String>,
        meta: CommandMeta,
        reply: mpsc::SyncSender<Result<String>>,
    },
    Stop {
        meta: CommandMeta,
        reply: mpsc::SyncSender<Result<Option<String>>>,
    },
    ReloadConfig {
        meta: CommandMeta,
        reply: mpsc::SyncSender<Result<ConfigApplyOutcome>>,
    },
    ApplySettingsDelta {
        delta: Box<SettingsSaveDelta>,
        meta: CommandMeta,
        reply: mpsc::SyncSender<Result<ConfigApplyOutcome>>,
    },
    SetAutoDetect {
        enabled: bool,
        meta: CommandMeta,
        reply: mpsc::SyncSender<Result<ConfigApplyOutcome>>,
    },
    FlushOutbox {
        ignore_backoff: bool,
        meta: CommandMeta,
        reply: mpsc::SyncSender<Result<u64>>,
    },
    RetryFailedOutbox {
        meta: CommandMeta,
        reply: mpsc::SyncSender<Result<RetryFailedOutboxOutcome>>,
    },
    UpdateSessionMetadata {
        session_client_id: Option<String>,
        title_hint: Option<String>,
        tags: Option<Vec<String>>,
        meta: CommandMeta,
        reply: mpsc::SyncSender<Result<SessionMetadataUpdateOutcome>>,
    },
    MarkSummaryNotified {
        session_id: String,
    },
    MarkEchoTipNotified {
        session_id: String,
    },
    RefreshTcc {
        meta: CommandMeta,
        reply: mpsc::SyncSender<Option<MacosTccReadiness>>,
    },
    RetryCapture {
        meta: CommandMeta,
        reply: mpsc::SyncSender<Result<RetryCaptureOutcome>>,
    },
    ResolveProbeToken {
        target_url: String,
        meta: CommandMeta,
        reply: mpsc::SyncSender<Option<String>>,
    },
    DismissAlerts,
    Shutdown,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum ShutdownPhase {
    Running,
    Joining,
    Finished,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
struct ShutdownSync {
    phase: Mutex<ShutdownPhase>,
    cvar: Condvar,
    join_handle: Mutex<Option<thread::JoinHandle<()>>>,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
impl ShutdownSync {
    fn new() -> Self {
        Self {
            phase: Mutex::new(ShutdownPhase::Running),
            cvar: Condvar::new(),
            join_handle: Mutex::new(None),
        }
    }

    fn set_handle(&self, handle: thread::JoinHandle<()>) {
        *self.join_handle.lock().unwrap_or_else(|e| e.into_inner()) = Some(handle);
    }

    fn mark_finished(&self) {
        let mut phase = self.phase.lock().unwrap_or_else(|e| e.into_inner());
        *phase = ShutdownPhase::Finished;
        self.cvar.notify_all();
    }

    fn join_all(&self) {
        let should_join = {
            let mut phase = self.phase.lock().unwrap_or_else(|e| e.into_inner());
            match *phase {
                ShutdownPhase::Finished => return,
                ShutdownPhase::Joining => {
                    while *phase != ShutdownPhase::Finished {
                        phase = self.cvar.wait(phase).unwrap_or_else(|e| e.into_inner());
                    }
                    return;
                }
                ShutdownPhase::Running => {
                    *phase = ShutdownPhase::Joining;
                    true
                }
            }
        };

        if should_join {
            let handle = self
                .join_handle
                .lock()
                .unwrap_or_else(|e| e.into_inner())
                .take();
            if let Some(h) = handle {
                let _ = h.join();
            }
            self.mark_finished();
        }
    }
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
struct RuntimeShared {
    status: RwLock<RuntimeStatusSnapshot>,
    listeners: Mutex<Vec<StatusListener>>,
    stop_requested: Arc<AtomicBool>,
    running: AtomicBool,
    shutdown_sync: ShutdownSync,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
impl RuntimeShared {
    fn publish(&self, next: RuntimeStatusSnapshot) {
        {
            let mut guard = self.status.write().unwrap_or_else(|e| e.into_inner());
            if *guard == next {
                return;
            }
            *guard = next.clone();
        }
        let listeners: Vec<StatusListener> = self
            .listeners
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .clone();
        for listener in listeners {
            listener(&next);
        }
    }
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
#[derive(Clone)]
pub struct RecorderRuntimeHandle {
    cmd_tx: mpsc::Sender<RuntimeCommand>,
    shared: Arc<RuntimeShared>,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
impl RecorderRuntimeHandle {
    pub fn status_snapshot(&self) -> RuntimeStatusSnapshot {
        self.shared
            .status
            .read()
            .unwrap_or_else(|e| e.into_inner())
            .clone()
    }

    pub fn active_audio_apps(&self) -> Vec<ActiveAudioAppSnapshot> {
        self.shared
            .status
            .read()
            .unwrap_or_else(|e| e.into_inner())
            .active_audio_apps
            .clone()
    }

    pub fn is_running(&self) -> bool {
        self.shared.running.load(Ordering::Acquire)
    }

    pub fn subscribe_status(&self, listener: StatusListener) {
        self.shared
            .listeners
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .push(listener);
    }

    fn wait_reply<T>(
        rx: mpsc::Receiver<Result<T>>,
        cancelled: Arc<AtomicBool>,
        timeout: Duration,
        op_name: &str,
    ) -> Result<T> {
        match rx.recv_timeout(timeout) {
            Ok(res) => res,
            Err(mpsc::RecvTimeoutError::Timeout) => {
                cancelled.store(true, Ordering::Release);
                bail!("timed out waiting for recorder runtime {op_name}")
            }
            Err(mpsc::RecvTimeoutError::Disconnected) => {
                cancelled.store(true, Ordering::Release);
                bail!("recorder runtime stopped before completing {op_name}")
            }
        }
    }

    pub fn start(&self, title_hint: Option<String>, tags: Vec<String>) -> Result<String> {
        let (reply, rx) = mpsc::sync_channel(1);
        let (meta, cancelled) = CommandMeta::new(INTERNAL_CMD_TIMEOUT);
        self.cmd_tx
            .send(RuntimeCommand::Start {
                title_hint,
                tags,
                meta,
                reply,
            })
            .map_err(|_| anyhow::anyhow!("recorder runtime is not running"))?;
        Self::wait_reply(rx, cancelled, INTERNAL_CMD_TIMEOUT, "start")
    }

    pub fn stop(&self) -> Result<Option<String>> {
        let (reply, rx) = mpsc::sync_channel(1);
        let (meta, cancelled) = CommandMeta::new(INTERNAL_CMD_TIMEOUT);
        self.cmd_tx
            .send(RuntimeCommand::Stop { meta, reply })
            .map_err(|_| anyhow::anyhow!("recorder runtime is not running"))?;
        Self::wait_reply(rx, cancelled, INTERNAL_CMD_TIMEOUT, "stop")
    }

    pub fn reload_config(&self) -> Result<ConfigApplyOutcome> {
        let (reply, rx) = mpsc::sync_channel(1);
        let (meta, cancelled) = CommandMeta::new(INTERNAL_CMD_TIMEOUT);
        self.cmd_tx
            .send(RuntimeCommand::ReloadConfig { meta, reply })
            .map_err(|_| anyhow::anyhow!("recorder runtime is not running"))?;
        Self::wait_reply(rx, cancelled, INTERNAL_CMD_TIMEOUT, "reload_config")
    }

    pub fn apply_settings_delta(&self, delta: SettingsSaveDelta) -> Result<ConfigApplyOutcome> {
        self.apply_settings_delta_with_timeout(delta, INTERNAL_CMD_TIMEOUT)
    }

    pub fn apply_settings_delta_with_timeout(
        &self,
        delta: SettingsSaveDelta,
        timeout: Duration,
    ) -> Result<ConfigApplyOutcome> {
        let (reply, rx) = mpsc::sync_channel(1);
        let (meta, cancelled) = CommandMeta::new(timeout);
        self.cmd_tx
            .send(RuntimeCommand::ApplySettingsDelta {
                delta: Box::new(delta),
                meta,
                reply,
            })
            .map_err(|_| anyhow::anyhow!("recorder runtime is not running"))?;
        Self::wait_reply(rx, cancelled, timeout, "apply_settings_delta")
    }

    pub fn set_auto_detect(&self, enabled: bool) -> Result<ConfigApplyOutcome> {
        let (reply, rx) = mpsc::sync_channel(1);
        let (meta, cancelled) = CommandMeta::new(INTERNAL_CMD_TIMEOUT);
        self.cmd_tx
            .send(RuntimeCommand::SetAutoDetect {
                enabled,
                meta,
                reply,
            })
            .map_err(|_| anyhow::anyhow!("recorder runtime is not running"))?;
        Self::wait_reply(rx, cancelled, INTERNAL_CMD_TIMEOUT, "set_auto_detect")
    }

    pub fn flush_outbox(&self) -> Result<()> {
        self.flush_outbox_with_options(true)
    }

    pub fn request_outbox_flush(&self) -> Result<u64> {
        self.flush_outbox_with_options_seq(true)
    }

    pub fn flush_outbox_with_options(&self, ignore_backoff: bool) -> Result<()> {
        self.flush_outbox_with_options_seq(ignore_backoff)
            .map(|_| ())
    }

    pub fn flush_outbox_with_options_seq(&self, ignore_backoff: bool) -> Result<u64> {
        let (reply, rx) = mpsc::sync_channel(1);
        let (meta, cancelled) = CommandMeta::new(INTERNAL_CMD_TIMEOUT);
        self.cmd_tx
            .send(RuntimeCommand::FlushOutbox {
                ignore_backoff,
                meta,
                reply,
            })
            .map_err(|_| anyhow::anyhow!("recorder runtime is not running"))?;
        Self::wait_reply(rx, cancelled, INTERNAL_CMD_TIMEOUT, "flush_outbox")
    }

    pub fn retry_failed_outbox(&self) -> Result<RetryFailedOutboxOutcome> {
        let (reply, rx) = mpsc::sync_channel(1);
        let (meta, cancelled) = CommandMeta::new(INTERNAL_CMD_TIMEOUT);
        self.cmd_tx
            .send(RuntimeCommand::RetryFailedOutbox { meta, reply })
            .map_err(|_| anyhow::anyhow!("recorder runtime is not running"))?;
        Self::wait_reply(rx, cancelled, INTERNAL_CMD_TIMEOUT, "retry_failed_outbox")
    }

    pub fn update_session_metadata(
        &self,
        session_client_id: Option<String>,
        title_hint: Option<String>,
        tags: Option<Vec<String>>,
    ) -> Result<SessionMetadataUpdateOutcome> {
        let (reply, rx) = mpsc::sync_channel(1);
        let (meta, cancelled) = CommandMeta::new(INTERNAL_CMD_TIMEOUT);
        self.cmd_tx
            .send(RuntimeCommand::UpdateSessionMetadata {
                session_client_id,
                title_hint,
                tags,
                meta,
                reply,
            })
            .map_err(|_| anyhow::anyhow!("recorder runtime is not running"))?;
        Self::wait_reply(
            rx,
            cancelled,
            INTERNAL_CMD_TIMEOUT,
            "update_session_metadata",
        )
    }

    pub fn mark_summary_notified(&self, session_id: String) {
        let _ = self
            .cmd_tx
            .send(RuntimeCommand::MarkSummaryNotified { session_id });
    }

    pub fn mark_echo_tip_notified(&self, session_id: String) {
        let _ = self
            .cmd_tx
            .send(RuntimeCommand::MarkEchoTipNotified { session_id });
    }

    pub fn refresh_tcc(&self) -> Result<Option<MacosTccReadiness>> {
        let (reply, rx) = mpsc::sync_channel(1);
        let (meta, cancelled) = CommandMeta::new(INTERNAL_CMD_TIMEOUT);
        self.cmd_tx
            .send(RuntimeCommand::RefreshTcc { meta, reply })
            .map_err(|_| anyhow::anyhow!("recorder runtime is not running"))?;
        match rx.recv_timeout(INTERNAL_CMD_TIMEOUT) {
            Ok(tcc) => Ok(tcc),
            Err(mpsc::RecvTimeoutError::Timeout) => {
                cancelled.store(true, Ordering::Release);
                bail!("timed out refreshing macOS TCC readiness")
            }
            Err(mpsc::RecvTimeoutError::Disconnected) => {
                cancelled.store(true, Ordering::Release);
                bail!("recorder runtime is offline")
            }
        }
    }

    pub fn dismiss_alerts(&self) {
        let _ = self.cmd_tx.send(RuntimeCommand::DismissAlerts);
    }

    /// Re-checks capture readiness (and resumes standby pre-roll when `auto_detect` is on with
    /// non-zero pre-roll) off the UI thread. Full capture recovery clears both
    /// `MicrophoneUnavailable` and `CaptureWarning`; an endpoint-only probe (`auto_detect` off or
    /// `pre_roll_secs == 0`) clears only `NoInputDevice` / `MicrophoneUnavailable`.
    pub fn retry_capture(&self) -> Result<RetryCaptureOutcome> {
        let (reply, rx) = mpsc::sync_channel(1);
        let (meta, cancelled) = CommandMeta::new(INTERNAL_CMD_TIMEOUT);
        self.cmd_tx
            .send(RuntimeCommand::RetryCapture { meta, reply })
            .map_err(|_| anyhow::anyhow!("recorder runtime is not running"))?;
        Self::wait_reply(rx, cancelled, INTERNAL_CMD_TIMEOUT, "retry_capture")
    }

    /// Probes `server_url` reachability and Bearer auth without returning any raw token to callers.
    /// When `auth_token_draft` is `None` or blank, resolves the effective configured token inside
    /// the runtime (only when `server_url` matches the configured server URL).
    pub fn test_server_connection(
        &self,
        server_url: &str,
        auth_token_draft: Option<&str>,
    ) -> ServerConnectionReport {
        self.test_server_connection_with_lookup_timeout(
            server_url,
            auth_token_draft,
            INTERNAL_CMD_TIMEOUT,
        )
    }

    /// Fetches the lightweight `GET /api/v1/ops/status` snapshot (degrading cleanly to
    /// `/api/v1/capabilities` or `LegacyServer` on older Heard servers) without returning any raw
    /// token to callers.
    pub fn fetch_server_ops_status(
        &self,
        server_url: &str,
        auth_token_draft: Option<&str>,
        force_probe: bool,
    ) -> ServerOpsReport {
        self.fetch_server_ops_status_with_lookup_timeout(
            server_url,
            auth_token_draft,
            force_probe,
            INTERNAL_CMD_TIMEOUT,
        )
    }

    pub fn pause_local_infer(
        &self,
        server_url: &str,
        auth_token_draft: Option<&str>,
        abort_in_flight: bool,
    ) -> LocalInferControlOutcome {
        self.control_local_infer_with_lookup_timeout(
            server_url,
            auth_token_draft,
            INTERNAL_CMD_TIMEOUT,
            |cfg| pause_local_infer(cfg, abort_in_flight),
        )
    }

    pub fn resume_local_infer(
        &self,
        server_url: &str,
        auth_token_draft: Option<&str>,
    ) -> LocalInferControlOutcome {
        self.control_local_infer_with_lookup_timeout(
            server_url,
            auth_token_draft,
            INTERNAL_CMD_TIMEOUT,
            resume_local_infer,
        )
    }

    pub fn unload_local_infer(
        &self,
        server_url: &str,
        auth_token_draft: Option<&str>,
    ) -> LocalInferControlOutcome {
        self.control_local_infer_with_lookup_timeout(
            server_url,
            auth_token_draft,
            INTERNAL_CMD_TIMEOUT,
            unload_local_infer,
        )
    }

    fn resolve_saved_probe_token(
        &self,
        normalized_url: &str,
        lookup_timeout: Duration,
    ) -> std::result::Result<Option<String>, String> {
        let (reply, rx) = mpsc::sync_channel(1);
        let (meta, cancelled) = CommandMeta::new(lookup_timeout);
        if self
            .cmd_tx
            .send(RuntimeCommand::ResolveProbeToken {
                target_url: normalized_url.to_owned(),
                meta,
                reply,
            })
            .is_err()
        {
            return Err(
                "recorder runtime is offline; could not resolve saved auth token".to_owned(),
            );
        }

        match rx.recv_timeout(lookup_timeout) {
            Ok(tok) => Ok(tok),
            Err(mpsc::RecvTimeoutError::Timeout) => {
                cancelled.store(true, Ordering::Release);
                Err("timed out resolving saved auth token from recorder runtime".to_owned())
            }
            Err(mpsc::RecvTimeoutError::Disconnected) => {
                cancelled.store(true, Ordering::Release);
                Err("recorder runtime stopped while resolving saved auth token".to_owned())
            }
        }
    }

    fn test_server_connection_with_lookup_timeout(
        &self,
        server_url: &str,
        auth_token_draft: Option<&str>,
        lookup_timeout: Duration,
    ) -> ServerConnectionReport {
        let normalized_url = match normalize_server_url(server_url) {
            Ok(url) => url,
            Err(err) => {
                return ServerConnectionReport {
                    normalized_url: None,
                    status: ConnectionCheckStatus::InvalidConfig {
                        detail: err.to_string(),
                    },
                    capabilities: None,
                };
            }
        };

        if auth_token_draft
            .is_some_and(|raw| !raw.trim().is_empty() || raw.chars().any(char::is_control))
        {
            return probe_server_connection(&normalized_url, auth_token_draft);
        }

        match self.resolve_saved_probe_token(&normalized_url, lookup_timeout) {
            Ok(resolved_token) => {
                probe_server_connection(&normalized_url, resolved_token.as_deref())
            }
            Err(detail) => ServerConnectionReport {
                normalized_url: Some(normalized_url),
                status: ConnectionCheckStatus::Unreachable { detail },
                capabilities: None,
            },
        }
    }

    fn fetch_server_ops_status_with_lookup_timeout(
        &self,
        server_url: &str,
        auth_token_draft: Option<&str>,
        force_probe: bool,
        lookup_timeout: Duration,
    ) -> ServerOpsReport {
        let normalized_url = match normalize_server_url(server_url) {
            Ok(url) => url,
            Err(err) => {
                return ServerOpsReport {
                    normalized_url: None,
                    outcome: ServerOpsOutcome::InvalidConfig {
                        detail: err.to_string(),
                    },
                };
            }
        };

        if auth_token_draft
            .is_some_and(|raw| !raw.trim().is_empty() || raw.chars().any(char::is_control))
        {
            return fetch_server_ops_status(&normalized_url, auth_token_draft, force_probe);
        }

        match self.resolve_saved_probe_token(&normalized_url, lookup_timeout) {
            Ok(resolved_token) => {
                fetch_server_ops_status(&normalized_url, resolved_token.as_deref(), force_probe)
            }
            Err(detail) => ServerOpsReport {
                normalized_url: Some(normalized_url),
                outcome: ServerOpsOutcome::Unreachable { detail },
            },
        }
    }

    fn control_local_infer_with_lookup_timeout(
        &self,
        server_url: &str,
        auth_token_draft: Option<&str>,
        lookup_timeout: Duration,
        op: impl FnOnce(&UploaderConfig) -> LocalInferControlOutcome,
    ) -> LocalInferControlOutcome {
        let normalized_url = match normalize_server_url(server_url) {
            Ok(url) => url,
            Err(err) => {
                return LocalInferControlOutcome::InvalidConfig {
                    detail: err.to_string(),
                };
            }
        };

        if let Some(raw) = auth_token_draft
            && (!raw.trim().is_empty() || raw.chars().any(char::is_control))
        {
            let cfg = UploaderConfig::new(normalized_url, raw);
            return op(&cfg);
        }

        match self.resolve_saved_probe_token(&normalized_url, lookup_timeout) {
            Ok(resolved_token) => {
                let cfg =
                    UploaderConfig::new(normalized_url, resolved_token.unwrap_or_default());
                op(&cfg)
            }
            Err(detail) => LocalInferControlOutcome::Unreachable { detail },
        }
    }

    pub fn shutdown(&self) {
        self.shared.stop_requested.store(true, Ordering::SeqCst);
        let _ = self.cmd_tx.send(RuntimeCommand::Shutdown);
    }

    pub fn shutdown_and_join(&self) {
        self.shutdown();
        self.shared.shutdown_sync.join_all();
    }
}

#[cfg(not(any(target_os = "macos", target_os = "windows")))]
#[derive(Clone)]
pub struct RecorderRuntimeHandle;

pub struct RecorderRuntime;

#[cfg(all(test, target_os = "macos"))]
struct MacosTestHooks {
    tcc_probe: Arc<dyn Fn(usize) -> Option<MacosTccReadiness> + Send + Sync>,
    mic_status_probe: Arc<dyn Fn() -> (String, bool) + Send + Sync>,
    on_capture_start: Arc<dyn Fn() -> anyhow::Error + Send + Sync>,
    input_device_probe: Option<Arc<dyn Fn() -> Result<()> + Send + Sync>>,
}

impl RecorderRuntime {
    pub fn run_blocking(startup: RuntimeStartupArgs) -> Result<()> {
        #[cfg(target_os = "macos")]
        {
            let stop_requested = Arc::new(AtomicBool::new(false));
            if startup.install_signal_handler {
                let stop_signal = Arc::clone(&stop_requested);
                ctrlc::set_handler(move || {
                    stop_signal.store(true, Ordering::SeqCst);
                })
                .context("failed to register SIGINT/SIGTERM handler")?;
            }
            let (_tx, rx) = mpsc::channel();
            run_macos_daemon_loop(
                startup,
                stop_requested,
                rx,
                None,
                None,
                #[cfg(test)]
                None,
            )
        }
        #[cfg(target_os = "windows")]
        {
            let stop_requested = Arc::new(AtomicBool::new(false));
            if startup.install_signal_handler {
                let stop_signal = Arc::clone(&stop_requested);
                ctrlc::set_handler(move || {
                    stop_signal.store(true, Ordering::SeqCst);
                })
                .context("failed to register Ctrl-C/termination handler")?;
            }
            let (_tx, rx) = mpsc::channel();
            windows_runtime::run_windows_daemon_loop(startup, stop_requested, rx, None, None)
        }
        #[cfg(not(any(target_os = "macos", target_os = "windows")))]
        {
            let _ = startup;
            bail!("daemon capture currently supports macOS >= 14.4 and Windows 10 22H2+ / 11 only")
        }
    }

    #[cfg(any(target_os = "macos", target_os = "windows"))]
    pub fn spawn(startup: RuntimeStartupArgs) -> Result<RecorderRuntimeHandle> {
        Self::spawn_inner(
            startup,
            #[cfg(all(test, target_os = "macos"))]
            None,
        )
    }

    #[cfg(all(test, target_os = "macos"))]
    fn spawn_with_macos_test_hooks(
        startup: RuntimeStartupArgs,
        hooks: MacosTestHooks,
    ) -> Result<RecorderRuntimeHandle> {
        Self::spawn_inner(startup, Some(hooks))
    }

    #[cfg(any(target_os = "macos", target_os = "windows"))]
    fn spawn_inner(
        mut startup: RuntimeStartupArgs,
        #[cfg(all(test, target_os = "macos"))] macos_hooks: Option<MacosTestHooks>,
    ) -> Result<RecorderRuntimeHandle> {
        let initial_cfg = RecorderConfig::load(&startup.data_dir).unwrap_or_default();
        let initial_snapshot = RuntimeStatusSnapshot::initial(&startup, &initial_cfg, false);
        let stop_requested = startup
            .external_stop_flag
            .take()
            .unwrap_or_else(|| Arc::new(AtomicBool::new(false)));
        let shared = Arc::new(RuntimeShared {
            status: RwLock::new(initial_snapshot),
            listeners: Mutex::new(Vec::new()),
            stop_requested: Arc::clone(&stop_requested),
            running: AtomicBool::new(true),
            shutdown_sync: ShutdownSync::new(),
        });

        let (cmd_tx, cmd_rx) = mpsc::channel::<RuntimeCommand>();
        let (ready_tx, ready_rx) = mpsc::sync_channel::<Result<()>>(1);
        let shared_bg = Arc::clone(&shared);

        let join_handle = thread::Builder::new()
            .name("heard-runtime".to_owned())
            .spawn(move || {
                #[cfg(target_os = "macos")]
                let res = run_macos_daemon_loop(
                    startup,
                    stop_requested,
                    cmd_rx,
                    Some(Arc::clone(&shared_bg)),
                    Some(ready_tx),
                    #[cfg(test)]
                    macos_hooks,
                );
                #[cfg(target_os = "windows")]
                let res = windows_runtime::run_windows_daemon_loop(
                    startup,
                    stop_requested,
                    cmd_rx,
                    Some(Arc::clone(&shared_bg)),
                    Some(ready_tx),
                );
                shared_bg.running.store(false, Ordering::Release);
                shared_bg.shutdown_sync.mark_finished();
                if let Err(err) = res {
                    eprintln!("runtime: background loop exited with error: {err:#}");
                }
            })
            .context("failed to spawn heard-runtime thread")?;

        match ready_rx.recv() {
            Ok(Ok(())) => {
                shared.shutdown_sync.set_handle(join_handle);
                Ok(RecorderRuntimeHandle { cmd_tx, shared })
            }
            Ok(Err(err)) => {
                shared.running.store(false, Ordering::Release);
                shared.shutdown_sync.mark_finished();
                let _ = join_handle.join();
                Err(err)
            }
            Err(_) => {
                shared.running.store(false, Ordering::Release);
                shared.shutdown_sync.mark_finished();
                let _ = join_handle.join();
                bail!("recorder runtime thread exited before completing initialization")
            }
        }
    }
}

/// Installs an OS termination signal handler (SIGINT / SIGTERM on Unix, console
/// close / Ctrl+C on Windows) that invokes `on_signal` when a termination signal arrives.
pub fn install_termination_handler<F>(on_signal: F) -> Result<()>
where
    F: FnMut() + Send + 'static,
{
    ctrlc::set_handler(on_signal).context("failed to install OS termination signal handler")
}

pub fn validate_positive_duration(name: &str, secs: f64) -> Result<Duration> {
    if !secs.is_finite() || secs <= 0.0 {
        bail!("{name} must be a positive finite number of seconds");
    }
    let dur =
        Duration::try_from_secs_f64(secs).with_context(|| format!("{name} is out of range"))?;
    if Instant::now().checked_add(dur).is_none() {
        bail!("{name} exceeds representable timer range");
    }
    Ok(dur)
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
pub fn log_recovery_report(report: &chunker::RecoveryReport) {
    if !report.recovered.is_empty()
        || report.discarded_empty > 0
        || report.cleaned_duplicates > 0
        || report.quarantined_corrupt_outbox > 0
        || report.cleaned_orphan_tmps > 0
        || !report.errors.is_empty()
    {
        eprintln!(
            "recovery: recovered={} discarded_empty={} skipped_active={} cleaned_duplicates={} quarantined_corrupt_outbox={} cleaned_orphan_tmps={} errors={}",
            report.recovered.len(),
            report.discarded_empty,
            report.skipped_active,
            report.cleaned_duplicates,
            report.quarantined_corrupt_outbox,
            report.cleaned_orphan_tmps,
            report.errors.len()
        );
    }
}

#[cfg(target_os = "macos")]
fn probe_base_tap_api_available() -> bool {
    use std::ffi::{c_char, c_void};
    use std::sync::OnceLock;

    static CACHED: OnceLock<bool> = OnceLock::new();
    *CACHED.get_or_init(|| {
        unsafe extern "C" {
            fn dlopen(filename: *const c_char, flag: i32) -> *mut c_void;
            fn objc_getClass(name: *const c_char) -> *mut c_void;
        }

        const RTLD_LAZY: i32 = 0x1;
        // SAFETY: Passive read-only Objective-C runtime class lookup for `CATapDescription`
        // (introduced in macOS 14.4 CoreAudio). Cached in `OnceLock` so `dlopen` runs at most once.
        unsafe {
            let _ = dlopen(
                c"/System/Library/Frameworks/CoreAudio.framework/CoreAudio".as_ptr(),
                RTLD_LAZY,
            );
            !objc_getClass(c"CATapDescription".as_ptr()).is_null()
        }
    })
}

#[cfg(target_os = "macos")]
pub fn probe_macos_tcc_readiness(audio_process_count: usize) -> Option<MacosTccReadiness> {
    use std::env;
    use std::fs;
    use std::path::Path;
    use std::process::Command;

    let (microphone_status, microphone_authorized) = query_macos_mic_authorization_status();

    let exe = env::current_exe().unwrap_or_default();
    let app_bundle = exe
        .parent()
        .and_then(Path::parent)
        .and_then(Path::parent)
        .filter(|p| p.extension().and_then(|e| e.to_str()) == Some("app"));

    let (bundle_id, usage_descriptions_present) = if let Some(bundle) = app_bundle {
        let plist = bundle.join("Contents/Info.plist");
        let text = fs::read_to_string(&plist).unwrap_or_default();
        let has_audio = text.contains("NSAudioCaptureUsageDescription")
            && text.contains("NSMicrophoneUsageDescription");
        let bid = text
            .split("<key>CFBundleIdentifier</key>")
            .nth(1)
            .and_then(|rest| rest.split("<string>").nth(1))
            .and_then(|rest| rest.split("</string>").next())
            .map(str::trim)
            .unwrap_or("unknown")
            .to_owned();
        (bid, has_audio)
    } else {
        ("unbundled-binary".to_owned(), false)
    };

    let target_for_sign = app_bundle
        .map(Path::to_path_buf)
        .unwrap_or_else(|| exe.clone());
    let signing_status = Command::new("codesign")
        .args(["-dv", "--verbose=1"])
        .arg(&target_for_sign)
        .output()
        .ok()
        .map(|o| {
            let stderr = String::from_utf8_lossy(&o.stderr);
            if stderr.contains("Signature=adhoc") {
                "adhoc-signed".to_owned()
            } else if o.status.success() {
                "signed".to_owned()
            } else {
                "unsigned".to_owned()
            }
        })
        .unwrap_or_else(|| "unknown".to_owned());

    let base_tap_supported = probe_base_tap_api_available();
    let tap = capture::macos_tap::probe_tap_bundle_id_support();
    let permission_note = if base_tap_supported {
        "macOS does not expose a passive System Audio TCC status API; grant permission in System Settings if remote audio is silent".to_owned()
    } else {
        "CoreAudio Process Tap requires macOS 14.4 or newer".to_owned()
    };

    Some(MacosTccReadiness {
        microphone_status,
        microphone_authorized,
        tap_api_supported: base_tap_supported,
        tap_bundle_id_filter_supported: tap.has_bundle_ids_selector,
        system_audio_permission_note: permission_note,
        bundle_id,
        signing_status,
        usage_descriptions_present,
        audio_process_count,
    })
}

#[cfg(not(target_os = "macos"))]
pub fn probe_macos_tcc_readiness(_audio_process_count: usize) -> Option<MacosTccReadiness> {
    None
}

#[cfg(target_os = "macos")]
fn query_macos_mic_authorization_status() -> (String, bool) {
    use std::ffi::{c_char, c_void};

    unsafe extern "C" {
        fn dlopen(filename: *const c_char, flag: i32) -> *mut c_void;
        fn objc_getClass(name: *const c_char) -> *mut c_void;
        fn sel_registerName(name: *const c_char) -> *mut c_void;
        fn objc_msgSend();
    }

    const RTLD_LAZY: i32 = 0x1;
    // SAFETY: Passive read-only Objective-C query against Apple's AVFoundation framework
    // (`[AVCaptureDevice authorizationStatusForMediaType:@"soun"]`). All C-string literals are
    // NUL-terminated static `c""` literals, and null class pointers are checked before messaging.
    unsafe {
        let _ = dlopen(
            c"/System/Library/Frameworks/AVFoundation.framework/AVFoundation".as_ptr(),
            RTLD_LAZY,
        );
        let ns_string_cls = objc_getClass(c"NSString".as_ptr());
        let av_device_cls = objc_getClass(c"AVCaptureDevice".as_ptr());
        if ns_string_cls.is_null() || av_device_cls.is_null() {
            return ("Unavailable".to_owned(), false);
        }
        let sel_str = sel_registerName(c"stringWithUTF8String:".as_ptr());
        let sel_auth = sel_registerName(c"authorizationStatusForMediaType:".as_ptr());

        let msg_str: unsafe extern "C" fn(*mut c_void, *mut c_void, *const c_char) -> *mut c_void =
            std::mem::transmute(objc_msgSend as *const ());
        let msg_auth: unsafe extern "C" fn(*mut c_void, *mut c_void, *mut c_void) -> isize =
            std::mem::transmute(objc_msgSend as *const ());

        let media_type = msg_str(ns_string_cls, sel_str, c"soun".as_ptr());
        let status = msg_auth(av_device_cls, sel_auth, media_type);
        match status {
            0 => ("Not Determined".to_owned(), false),
            1 => ("Restricted".to_owned(), false),
            2 => ("Denied".to_owned(), false),
            3 => ("Authorized".to_owned(), true),
            other => (format!("Unknown({other})"), false),
        }
    }
}

#[cfg(any(target_os = "macos", target_os = "windows", test))]
fn upsert_alert(alerts: &mut Vec<PlatformAlert>, alert: PlatformAlert) {
    if let Some(existing) = alerts.iter_mut().find(|a| a.kind == alert.kind) {
        *existing = alert;
    } else {
        alerts.push(alert);
    }
}

#[cfg(any(target_os = "macos", target_os = "windows", test))]
fn clear_alert(alerts: &mut Vec<PlatformAlert>, kind: PlatformAlertKind) {
    alerts.retain(|a| a.kind != kind);
}

#[cfg(any(target_os = "macos", target_os = "windows", test))]
fn record_capture_start_failure(
    alerts: &mut Vec<PlatformAlert>,
    capture_availability: &mut CaptureAvailability,
    err: &anyhow::Error,
    fallback_title: &str,
) {
    let alert = classify_capture_start_error(err, fallback_title);
    if alert.kind == PlatformAlertKind::MicrophoneUnavailable {
        *capture_availability = CaptureAvailability::NoInputDevice;
        clear_alert(alerts, PlatformAlertKind::CaptureWarning);
    } else {
        *capture_availability = CaptureAvailability::Ready;
        clear_alert(alerts, PlatformAlertKind::MicrophoneUnavailable);
    }
    upsert_alert(alerts, alert);
}

#[cfg(any(target_os = "windows", test))]
fn record_background_capture_failure(
    alerts: &mut Vec<PlatformAlert>,
    capture_availability: &mut CaptureAvailability,
    mic_alert_dismissed: &mut bool,
    err: &anyhow::Error,
    fallback_title: &str,
) {
    let alert = classify_capture_start_error(err, fallback_title);
    if alert.kind == PlatformAlertKind::MicrophoneUnavailable {
        *capture_availability = CaptureAvailability::NoInputDevice;
        clear_alert(alerts, PlatformAlertKind::CaptureWarning);
        if !*mic_alert_dismissed {
            upsert_alert(alerts, alert);
        }
    } else {
        *capture_availability = CaptureAvailability::Ready;
        *mic_alert_dismissed = false;
        clear_alert(alerts, PlatformAlertKind::MicrophoneUnavailable);
        upsert_alert(alerts, alert);
    }
}

#[cfg(any(target_os = "macos", target_os = "windows", test))]
fn record_capture_ready(
    alerts: &mut Vec<PlatformAlert>,
    capture_availability: &mut CaptureAvailability,
) {
    *capture_availability = CaptureAvailability::Ready;
    clear_alert(alerts, PlatformAlertKind::MicrophoneUnavailable);
    clear_alert(alerts, PlatformAlertKind::CaptureWarning);
}

/// Clears only `NoInputDevice` / `MicrophoneUnavailable` after an endpoint-only probe
/// (`auto_detect` off or `pre_roll_secs == 0`), preserving any unrelated `CaptureWarning`
/// (such as device-in-use or loopback failures) because a full capture stream was not verified.
#[cfg(any(target_os = "macos", target_os = "windows", test))]
fn record_input_endpoint_detected(
    alerts: &mut Vec<PlatformAlert>,
    capture_availability: &mut CaptureAvailability,
) {
    *capture_availability = CaptureAvailability::Ready;
    clear_alert(alerts, PlatformAlertKind::MicrophoneUnavailable);
}

/// Compares two `ActiveMeetingTarget`s by the same meeting-group semantics used by
/// `MeetingDetector` (`GroupKey`), so process switches within one meeting (such as Windows
/// `cpthost.exe` <-> `zoom.exe`, browser helper <-> browser main, or custom whitelist children)
/// still match on recovery.
#[cfg(any(target_os = "macos", target_os = "windows", test))]
fn meeting_targets_share_group(
    a: &crate::detect::rules::ActiveMeetingTarget,
    b: &crate::detect::rules::ActiveMeetingTarget,
    detector_config: &crate::detect::rules::DetectorConfig,
) -> bool {
    use crate::detect::rules::{
        MeetingAppId, builtin_meeting_app_spec, normalize_process_identifier,
        strip_helper_suffixes,
    };

    if a.app_id != b.app_id {
        return false;
    }
    match a.app_id {
        MeetingAppId::Browser => {
            let browser_family = |raw: &str| -> String {
                let norm = normalize_process_identifier(raw);
                let stripped = strip_helper_suffixes(&norm);
                if let Some(spec) = builtin_meeting_app_spec("browser") {
                    for &base in spec.identifiers {
                        if norm == base
                            || stripped == base
                            || norm
                                .strip_prefix(base)
                                .is_some_and(|rest| rest.starts_with('.'))
                            || stripped
                                .strip_prefix(base)
                                .is_some_and(|rest| rest.starts_with('.'))
                        {
                            return base.to_owned();
                        }
                    }
                }
                stripped.to_owned()
            };
            browser_family(&a.bundle_id) == browser_family(&b.bundle_id)
        }
        MeetingAppId::Custom => {
            let a_norm = normalize_process_identifier(&a.bundle_id);
            let b_norm = normalize_process_identifier(&b.bundle_id);
            if let (Some(a_rule), Some(b_rule)) = (
                detector_config.match_custom_whitelist_identifier(&a_norm),
                detector_config.match_custom_whitelist_identifier(&b_norm),
            ) {
                a_rule == b_rule
            } else {
                a_norm == b_norm
            }
        }
        // Built-in non-browser apps (Zoom, Teams, Feishu, etc.) share `GroupKey::App(app_id)`.
        _ => true,
    }
}

/// If a meeting auto-start previously failed due to a missing microphone and that exact meeting
/// group is still latched as active in `meeting_detector`, reset the detector so the next loop
/// tick re-emits `MeetingStarted` and begins recording. Manually stopped meetings never populate
/// `failed_auto_start_target`, so manual-stop suppression stays intact.
#[cfg(any(target_os = "macos", target_os = "windows", test))]
fn reconcile_failed_auto_start_on_mic_recovery(
    auto_detect: bool,
    state: RecorderState,
    meeting_detector: &mut MeetingDetector,
    failed_auto_start_target: &mut Option<crate::detect::rules::ActiveMeetingTarget>,
) -> bool {
    let Some(failed_target) = failed_auto_start_target.take() else {
        return false;
    };
    if !auto_detect || !matches!(state, RecorderState::Idle | RecorderState::StandbyPreRoll) {
        return false;
    }
    if meeting_detector
        .active_target()
        .as_ref()
        .is_some_and(|active| {
            meeting_targets_share_group(active, &failed_target, meeting_detector.config())
        })
    {
        meeting_detector.reset();
        return true;
    }
    false
}

/// Unified capture-recovery transition used across explicit `retry_capture`, config save/reload,
/// and standby auto-recovery so `NoInputDevice` clears and any failed auto-start meeting is
/// consistently re-evaluated while preserving manual-stop suppression (`failed_auto_start_target == None`).
#[cfg(any(target_os = "macos", target_os = "windows", test))]
fn record_capture_ready_and_reconcile_auto_start(
    alerts: &mut Vec<PlatformAlert>,
    capture_availability: &mut CaptureAvailability,
    auto_detect: bool,
    state: RecorderState,
    meeting_detector: &mut MeetingDetector,
    failed_auto_start_target: &mut Option<crate::detect::rules::ActiveMeetingTarget>,
) -> bool {
    record_capture_ready(alerts, capture_availability);
    reconcile_failed_auto_start_on_mic_recovery(
        auto_detect,
        state,
        meeting_detector,
        failed_auto_start_target,
    )
}

/// Endpoint-only recovery transition used when `auto_detect` is off or `pre_roll_secs == 0`.
/// Clears only `NoInputDevice` / `MicrophoneUnavailable` (preserving unrelated `CaptureWarning`)
/// and still re-evaluates a failed auto-start meeting if one was waiting on a microphone.
#[cfg(any(target_os = "macos", target_os = "windows", test))]
fn record_input_endpoint_detected_and_reconcile_auto_start(
    alerts: &mut Vec<PlatformAlert>,
    capture_availability: &mut CaptureAvailability,
    auto_detect: bool,
    state: RecorderState,
    meeting_detector: &mut MeetingDetector,
    failed_auto_start_target: &mut Option<crate::detect::rules::ActiveMeetingTarget>,
) -> bool {
    record_input_endpoint_detected(alerts, capture_availability);
    reconcile_failed_auto_start_on_mic_recovery(
        auto_detect,
        state,
        meeting_detector,
        failed_auto_start_target,
    )
}

#[cfg(target_os = "macos")]
fn should_clear_macos_zero_alert(
    alert_baseline_nonzero: &mut Option<u64>,
    current_nonzero_samples: u64,
) -> bool {
    if let Some(baseline) = *alert_baseline_nonzero
        && current_nonzero_samples > baseline
    {
        *alert_baseline_nonzero = None;
        return true;
    }
    false
}

#[cfg(target_os = "macos")]
pub fn default_output_is_hfp() -> bool {
    capture::macos_tap::default_output_device_info()
        .map(|info| info.sample_rate > 0.0 && info.sample_rate <= HFP_NOMINAL_RATE_THRESHOLD_HZ)
        .unwrap_or(false)
}

#[cfg(target_os = "macos")]
pub fn choose_effective_rate(fallback_stream_hz: u32, empirical_hz: Option<f64>) -> f64 {
    let fallback = f64::from(fallback_stream_hz.max(1));
    match empirical_hz {
        Some(emp) if emp.is_finite() && emp > 0.0 => {
            if (emp - fallback).abs() / fallback <= EMPIRICAL_NOMINAL_SNAP_REL {
                fallback
            } else {
                emp
            }
        }
        _ => fallback,
    }
}

#[cfg(target_os = "macos")]
pub fn update_stream_fallback_rate(
    current_fallback_hz: u32,
    tap_stream_rate_hz: Option<u32>,
) -> u32 {
    match tap_stream_rate_hz {
        Some(rate) if rate > 0 => rate,
        _ => current_fallback_hz,
    }
}

#[cfg(target_os = "macos")]
pub struct ExclusionSyncState {
    desired: Vec<u32>,
    applied: Vec<u32>,
    next_retry_at: Option<Instant>,
    consecutive_failures: u32,
}

#[cfg(target_os = "macos")]
impl ExclusionSyncState {
    pub fn new_applied(initial: Vec<u32>) -> Self {
        Self {
            applied: initial.clone(),
            desired: initial,
            next_retry_at: None,
            consecutive_failures: 0,
        }
    }

    pub fn desired(&self) -> &[u32] {
        &self.desired
    }

    pub fn set_desired(&mut self, next: Vec<u32>, now: Instant) {
        if next != self.desired {
            self.desired = next;
            self.consecutive_failures = 0;
            if self.desired != self.applied {
                self.next_retry_at = Some(now);
            } else {
                self.next_retry_at = None;
            }
        }
    }

    pub fn should_attempt(&self, now: Instant) -> bool {
        self.desired != self.applied && self.next_retry_at.is_none_or(|t| now >= t)
    }

    pub fn mark_applied(&mut self) {
        self.applied = self.desired.clone();
        self.consecutive_failures = 0;
        self.next_retry_at = None;
    }

    pub fn mark_failed(&mut self, now: Instant) -> Duration {
        let shift = self.consecutive_failures.min(3);
        let delay = (EXCLUSION_RETRY_BASE.saturating_mul(1u32 << shift)).min(EXCLUSION_RETRY_MAX);
        self.consecutive_failures = self.consecutive_failures.saturating_add(1);
        self.next_retry_at = Some(now + delay);
        delay
    }
}

#[cfg(target_os = "macos")]
pub struct PendingRebuild {
    pub spare_ring: Option<(capture::SampleProducer, capture::SampleConsumer)>,
    pub reason: capture::watchdog::RebuildReason,
    pub retry_at: Instant,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
pub(crate) enum UploaderCommand {
    Reconfigure {
        uploader: Option<Box<Uploader>>,
        generation: u64,
    },
    Trigger {
        ignore_backoff: bool,
        trigger_seq: u64,
    },
    MarkSummaryNotified {
        session_id: String,
    },
    MarkEchoTipNotified {
        session_id: String,
    },
    PatchRemoteSessionMetadata {
        session_id: String,
        title_hint: Option<String>,
        tags: Option<Vec<String>>,
        reply: mpsc::SyncSender<Result<()>>,
    },
    RefreshRecentUploads,
    Shutdown,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
#[derive(Debug, Clone, Default)]
pub(crate) struct UploaderStatusSnapshot {
    pub flushing: bool,
    pub active_upload: Option<ActiveUploadProgress>,
    pub last_flush: Option<OutboxFlushSnapshot>,
    pub recent_uploads: Vec<UploadedSessionRecord>,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn poll_active_recent_jobs(
    uploader: &Uploader,
    recent_store: &RecentUploadsStore,
    stop_flag: &AtomicBool,
) -> Option<Vec<UploadedSessionRecord>> {
    let mut records = recent_store.load();
    if records.is_empty() {
        return None;
    }
    let current_server_key = normalized_server_url_key(uploader.server_url());
    let now = now_utc();
    let mut polled = 0usize;
    let mut changed = false;

    for rec in &mut records {
        if stop_flag.load(Ordering::Acquire) || polled >= MAX_ACTIVE_JOB_POLLS_PER_TICK {
            break;
        }
        if rec.is_terminal_job_status() {
            continue;
        }
        if normalized_server_url_key(&rec.server_url) != current_server_key {
            continue;
        }
        if let Ok(uploaded_dt) = parse_strict_rfc3339(&rec.uploaded_at)
            && (now - uploaded_dt).whole_seconds() > MAX_JOB_POLL_AGE_SECS
        {
            continue;
        }
        polled += 1;
        let job = match uploader.poll_job_status(&rec.job_id) {
            Ok(PollJobOutcome::Found(job)) => job,
            Ok(PollJobOutcome::NotFound) => {
                if rec.job_status != "not_found" {
                    rec.job_status = "not_found".to_owned();
                    rec.job_stage = None;
                    changed = true;
                }
                continue;
            }
            Err(_) => continue,
        };
        let next_status = job.status.trim().to_owned();
        if !next_status.is_empty() && next_status != rec.job_status {
            rec.job_status = next_status;
            changed = true;
        }
        let next_stage = (!job.stage.trim().is_empty()).then(|| job.stage.trim().to_owned());
        if next_stage != rec.job_stage {
            rec.job_stage = next_stage;
            changed = true;
        }
        if job.has_echo_bleed() && !rec.echo_detected {
            rec.echo_detected = true;
            changed = true;
        }
        if let Some(removed) = job.echo_segments_removed
            && removed > 0
            && removed != rec.echo_segments_removed
        {
            rec.echo_segments_removed = removed;
            changed = true;
        }
        if let Some(ratio) = job.sanitized_echo_bleed_ratio()
            && (ratio - rec.echo_bleed_ratio).abs() > f64::EPSILON
        {
            rec.echo_bleed_ratio = ratio;
            changed = true;
        }
        if job.failed_stage != rec.failed_stage {
            rec.failed_stage = job.failed_stage;
            changed = true;
        }
        if rec.job_status == "done"
            && let Ok(detail) = uploader.fetch_session_detail(&rec.session_id)
        {
            if let Some(title) = detail
                .title
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                && rec.summary_title.as_deref() != Some(title)
            {
                rec.summary_title = Some(title.to_owned());
                changed = true;
            }
            if detail.has_echo_bleed() && !rec.echo_detected {
                rec.echo_detected = true;
                changed = true;
            }
            if let Some(removed) = detail.resolved_echo_segments_removed()
                && removed > 0
                && removed != rec.echo_segments_removed
            {
                rec.echo_segments_removed = removed;
                changed = true;
            }
            if let Some(ratio) = detail.resolved_echo_bleed_ratio()
                && (ratio - rec.echo_bleed_ratio).abs() > f64::EPSILON
            {
                rec.echo_bleed_ratio = ratio;
                changed = true;
            }
        }
    }

    if changed {
        if let Err(err) = recent_store.save(&records) {
            eprintln!("daemon: warning: failed to save polled recent_uploads.json: {err:#}");
        }
        Some(records.into_iter().take(5).collect())
    } else {
        None
    }
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
pub(crate) struct UploaderHandle {
    tx: mpsc::Sender<UploaderCommand>,
    generation: Arc<AtomicU64>,
    reconfig_abort: Arc<AtomicBool>,
    shutdown: Arc<AtomicBool>,
    done: Arc<(Mutex<bool>, Condvar)>,
    status: Arc<Mutex<UploaderStatusSnapshot>>,
    state_version: Arc<AtomicU64>,
    next_trigger_seq: AtomicU64,
    active: bool,
    handle: Option<thread::JoinHandle<()>>,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
impl UploaderHandle {
    pub(crate) fn spawn(data_dir: PathBuf, initial_uploader: Option<Uploader>) -> Result<Self> {
        let active = initial_uploader.is_some();
        let (tx, rx) = mpsc::channel::<UploaderCommand>();
        let generation = Arc::new(AtomicU64::new(0));
        let reconfig_abort = Arc::new(AtomicBool::new(false));
        let shutdown = Arc::new(AtomicBool::new(false));
        let done = Arc::new((Mutex::new(false), Condvar::new()));
        let initial_recent: Vec<UploadedSessionRecord> = RecentUploadsStore::new(&data_dir)
            .load()
            .into_iter()
            .take(5)
            .collect();
        let status = Arc::new(Mutex::new(UploaderStatusSnapshot {
            flushing: false,
            active_upload: None,
            last_flush: None,
            recent_uploads: initial_recent,
        }));
        let state_version = Arc::new(AtomicU64::new(0));

        let generation_bg = Arc::clone(&generation);
        let reconfig_abort_bg = Arc::clone(&reconfig_abort);
        let shutdown_bg = Arc::clone(&shutdown);
        let done_bg = Arc::clone(&done);
        let status_bg = Arc::clone(&status);
        let state_version_bg = Arc::clone(&state_version);

        let handle = thread::Builder::new()
            .name("heard-outbox-uploader".to_owned())
            .spawn(move || {
                let outbox = Outbox::new(data_dir.clone());
                let recent_store = RecentUploadsStore::new(&data_dir);
                let mut current_uploader = initial_uploader;
                let mut current_gen = 0u64;
                let mut next_ignore_backoff = false;
                let mut pending_trigger_seq = 0u64;
                let mut flush_seq = 0u64;
                let mut acked_trigger_seq = 0u64;
                let mut last_job_poll = Instant::now()
                    .checked_sub(JOB_STATUS_POLL_INTERVAL)
                    .unwrap_or_else(Instant::now);

                let set_flushing = |flushing: bool| {
                    let mut guard = status_bg.lock().unwrap_or_else(|e| e.into_inner());
                    if guard.flushing != flushing || (!flushing && guard.active_upload.is_some()) {
                        guard.flushing = flushing;
                        if !flushing {
                            guard.active_upload = None;
                        }
                        state_version_bg.fetch_add(1, Ordering::AcqRel);
                    }
                };
                let set_recent = |recent: Vec<UploadedSessionRecord>| {
                    let mut guard = status_bg.lock().unwrap_or_else(|e| e.into_inner());
                    if guard.recent_uploads != recent {
                        guard.recent_uploads = recent;
                        state_version_bg.fetch_add(1, Ordering::AcqRel);
                    }
                };
                let finish_flush =
                    |snapshot: OutboxFlushSnapshot, recent: Option<Vec<UploadedSessionRecord>>| {
                        let mut guard = status_bg.lock().unwrap_or_else(|e| e.into_inner());
                        guard.flushing = false;
                        guard.active_upload = None;
                        guard.last_flush = Some(snapshot);
                        if let Some(rec) = recent {
                            guard.recent_uploads = rec;
                        }
                        state_version_bg.fetch_add(1, Ordering::AcqRel);
                    };

                let handle_side_command = |cmd: UploaderCommand,
                                           current_uploader: &mut Option<Uploader>,
                                           current_gen: &mut u64,
                                           next_ignore_backoff: &mut bool,
                                           pending_trigger_seq: &mut u64|
                 -> bool {
                    match cmd {
                        UploaderCommand::Reconfigure {
                            uploader,
                            generation,
                        } => {
                            *current_uploader = uploader.map(|u| *u);
                            *current_gen = generation;
                            false
                        }
                        UploaderCommand::Trigger {
                            ignore_backoff,
                            trigger_seq,
                        } => {
                            *next_ignore_backoff |= ignore_backoff;
                            *pending_trigger_seq = (*pending_trigger_seq).max(trigger_seq);
                            false
                        }
                        UploaderCommand::MarkSummaryNotified { session_id } => {
                            if let Ok(true) = recent_store.update_by_session_id(&session_id, |r| {
                                r.summary_ready_notified = true;
                            }) {
                                set_recent(recent_store.load().into_iter().take(5).collect());
                            }
                            false
                        }
                        UploaderCommand::MarkEchoTipNotified { session_id } => {
                            if let Ok(true) = recent_store.update_by_session_id(&session_id, |r| {
                                r.echo_tip_notified = true;
                            }) {
                                set_recent(recent_store.load().into_iter().take(5).collect());
                            }
                            false
                        }
                        UploaderCommand::PatchRemoteSessionMetadata {
                            session_id,
                            title_hint,
                            tags,
                            reply,
                        } => {
                            let res = match current_uploader.as_ref() {
                                Some(up) => {
                                    let r = up.patch_session_metadata(
                                        &session_id,
                                        title_hint.as_deref(),
                                        tags.as_deref(),
                                    );
                                    if r.is_ok() {
                                        let _ = recent_store.update_by_session_id(&session_id, |rec| {
                                            if let Some(ref t) = title_hint {
                                                let trimmed = t.trim().to_owned();
                                                if !trimmed.is_empty() {
                                                    rec.title_hint = Some(trimmed.clone());
                                                    rec.summary_title = Some(trimmed);
                                                }
                                            }
                                            if let Some(ref tag_list) = tags {
                                                rec.tags = tag_list
                                                    .iter()
                                                    .map(|s| s.trim().to_owned())
                                                    .filter(|s| !s.is_empty())
                                                    .collect();
                                            }
                                        });
                                        set_recent(recent_store.load().into_iter().take(5).collect());
                                    }
                                    r
                                }
                                None => Err(anyhow::anyhow!(
                                    "server_url is not configured; cannot update remote session metadata"
                                )),
                            };
                            let _ = reply.send(res);
                            false
                        }
                        UploaderCommand::RefreshRecentUploads => {
                            set_recent(recent_store.load().into_iter().take(5).collect());
                            false
                        }
                        UploaderCommand::Shutdown => true,
                    }
                };

                while !shutdown_bg.load(Ordering::Acquire) {
                    loop {
                        match rx.try_recv() {
                            Ok(cmd) => {
                                if handle_side_command(
                                    cmd,
                                    &mut current_uploader,
                                    &mut current_gen,
                                    &mut next_ignore_backoff,
                                    &mut pending_trigger_seq,
                                ) {
                                    set_flushing(false);
                                    let (lock, cvar) = &*done_bg;
                                    *lock.lock().unwrap_or_else(|e| e.into_inner()) = true;
                                    cvar.notify_all();
                                    return;
                                }
                            }
                            Err(mpsc::TryRecvError::Empty) => break,
                            Err(mpsc::TryRecvError::Disconnected) => {
                                set_flushing(false);
                                let (lock, cvar) = &*done_bg;
                                *lock.lock().unwrap_or_else(|e| e.into_inner()) = true;
                                cvar.notify_all();
                                return;
                            }
                        }
                    }

                    if current_gen == generation_bg.load(Ordering::Acquire) {
                        reconfig_abort_bg.store(false, Ordering::Release);
                    }

                    let ignore_backoff = std::mem::take(&mut next_ignore_backoff);
                    let batch_trigger_seq = std::mem::take(&mut pending_trigger_seq);
                    let is_manual_trigger = batch_trigger_seq > 0;

                    if let Some(ref uploader) = current_uploader {
                        let should_run = if is_manual_trigger {
                            true
                        } else {
                            match outbox.due_entries(now_utc(), ignore_backoff) {
                                Ok(due) => !due.is_empty(),
                                Err(err) => {
                                    eprintln!("daemon: outbox uploader error: {err:#}");
                                    false
                                }
                            }
                        };

                        if should_run {
                            set_flushing(true);
                            let status_for_progress = Arc::clone(&status_bg);
                            let version_for_progress = Arc::clone(&state_version_bg);
                            let progress_cb: crate::uploader::UploadProgressCallback =
                                Arc::new(move |prog| {
                                    let mut guard = status_for_progress
                                        .lock()
                                        .unwrap_or_else(|e| e.into_inner());
                                    if guard.active_upload.as_ref() != Some(&prog) {
                                        guard.active_upload = Some(prog);
                                        version_for_progress.fetch_add(1, Ordering::AcqRel);
                                    }
                                });
                            let flush_res = uploader.flush_outbox_with_progress(
                                &outbox,
                                ignore_backoff,
                                Some(&reconfig_abort_bg),
                                Some(progress_cb),
                            );
                            if shutdown_bg.load(Ordering::Acquire) {
                                set_flushing(false);
                                break;
                            }
                            if current_gen != generation_bg.load(Ordering::Acquire) {
                                if is_manual_trigger {
                                    pending_trigger_seq =
                                        pending_trigger_seq.max(batch_trigger_seq);
                                    next_ignore_backoff |= ignore_backoff;
                                } else {
                                    set_flushing(false);
                                }
                                continue;
                            }

                            let summary = outbox.summary().unwrap_or_default();
                            flush_seq = flush_seq.saturating_add(1);
                            acked_trigger_seq = acked_trigger_seq.max(batch_trigger_seq);
                            let completed_at =
                                format_rfc3339_utc(now_utc()).unwrap_or_default();
                            let recent_now = recent_store.load().into_iter().take(5).collect();
                            match flush_res {
                                Ok(report) => {
                                    let uploaded_any = report.uploaded > 0;
                                    finish_flush(
                                        OutboxFlushSnapshot {
                                            seq: flush_seq,
                                            trigger_seq: acked_trigger_seq,
                                            ignore_backoff,
                                            attempted: report.attempted,
                                            uploaded: report.uploaded,
                                            deduplicated: report.deduplicated,
                                            retryable_failed: report.retryable_failed,
                                            permanent_failed: report.permanent_failed,
                                            remaining_pending: summary.pending,
                                            remaining_failed: summary.failed_permanent,
                                            completed_at,
                                            last_error_kind: report.last_error_kind,
                                            error: None,
                                        },
                                        Some(recent_now),
                                    );
                                    if uploaded_any {
                                        // Allow an earlier job-status check right after upload.
                                        last_job_poll = Instant::now()
                                            .checked_sub(JOB_STATUS_POLL_INTERVAL)
                                            .unwrap_or_else(Instant::now);
                                    }
                                }
                                Err(err) => {
                                    eprintln!("daemon: outbox uploader error: {err:#}");
                                    let safe_err =
                                        classify_safe_error_summary(&format!("{err:#}"));
                                    finish_flush(
                                        OutboxFlushSnapshot {
                                            seq: flush_seq,
                                            trigger_seq: acked_trigger_seq,
                                            ignore_backoff,
                                            attempted: 0,
                                            uploaded: 0,
                                            deduplicated: 0,
                                            retryable_failed: 0,
                                            permanent_failed: 0,
                                            remaining_pending: summary.pending,
                                            remaining_failed: summary.failed_permanent,
                                            completed_at,
                                            last_error_kind: Some(safe_err.clone()),
                                            error: Some(safe_err),
                                        },
                                        Some(recent_now),
                                    );
                                }
                            }
                        }

                        if !shutdown_bg.load(Ordering::Acquire)
                            && current_gen == generation_bg.load(Ordering::Acquire)
                            && last_job_poll.elapsed() >= JOB_STATUS_POLL_INTERVAL
                        {
                            last_job_poll = Instant::now();
                            if let Some(updated_recent) =
                                poll_active_recent_jobs(uploader, &recent_store, &reconfig_abort_bg)
                            {
                                set_recent(updated_recent);
                            }
                        }
                    } else if is_manual_trigger {
                        let summary = outbox.summary().unwrap_or_default();
                        flush_seq = flush_seq.saturating_add(1);
                        acked_trigger_seq = acked_trigger_seq.max(batch_trigger_seq);
                        let completed_at = format_rfc3339_utc(now_utc()).unwrap_or_default();
                        finish_flush(
                            OutboxFlushSnapshot {
                                seq: flush_seq,
                                trigger_seq: acked_trigger_seq,
                                ignore_backoff,
                                attempted: 0,
                                uploaded: 0,
                                deduplicated: 0,
                                retryable_failed: 0,
                                permanent_failed: 0,
                                remaining_pending: summary.pending,
                                remaining_failed: summary.failed_permanent,
                                completed_at,
                                last_error_kind: None,
                                error: Some("server_not_configured".to_owned()),
                            },
                            None,
                        );
                    } else {
                        set_flushing(false);
                    }

                    if shutdown_bg.load(Ordering::Acquire) {
                        break;
                    }
                    if current_gen != generation_bg.load(Ordering::Acquire) {
                        continue;
                    }

                    let wait_res = if current_uploader.is_some() {
                        rx.recv_timeout(DAEMON_UPLOAD_POLL_INTERVAL)
                    } else {
                        rx.recv().map_err(|_| mpsc::RecvTimeoutError::Disconnected)
                    };
                    match wait_res {
                        Ok(cmd) => {
                            if handle_side_command(
                                cmd,
                                &mut current_uploader,
                                &mut current_gen,
                                &mut next_ignore_backoff,
                                &mut pending_trigger_seq,
                            ) {
                                break;
                            }
                        }
                        Err(mpsc::RecvTimeoutError::Timeout) => {}
                        Err(mpsc::RecvTimeoutError::Disconnected) => break,
                    }
                }

                set_flushing(false);
                let (lock, cvar) = &*done_bg;
                *lock.lock().unwrap_or_else(|e| e.into_inner()) = true;
                cvar.notify_all();
            })
            .context("failed to spawn outbox uploader thread")?;

        Ok(Self {
            tx,
            generation,
            reconfig_abort,
            shutdown,
            done,
            status,
            state_version,
            next_trigger_seq: AtomicU64::new(0),
            active,
            handle: Some(handle),
        })
    }

    pub(crate) fn mark_summary_notified(&self, session_id: String) {
        let _ = self
            .tx
            .send(UploaderCommand::MarkSummaryNotified { session_id });
    }

    pub(crate) fn mark_echo_tip_notified(&self, session_id: String) {
        let _ = self
            .tx
            .send(UploaderCommand::MarkEchoTipNotified { session_id });
    }

    pub(crate) fn patch_remote_session_metadata(
        &self,
        session_id: String,
        title_hint: Option<String>,
        tags: Option<Vec<String>>,
    ) -> Result<()> {
        let (reply, rx) = mpsc::sync_channel(1);
        self.tx
            .send(UploaderCommand::PatchRemoteSessionMetadata {
                session_id,
                title_hint,
                tags,
                reply,
            })
            .map_err(|_| anyhow::anyhow!("background uploader thread is not running"))?;
        rx.recv_timeout(Duration::from_secs(12))
            .map_err(|_| anyhow::anyhow!("timed out updating remote session metadata"))?
    }

    pub(crate) fn refresh_recent_uploads(&self) {
        let _ = self.tx.send(UploaderCommand::RefreshRecentUploads);
    }

    pub(crate) fn is_active(&self) -> bool {
        self.active
    }

    pub(crate) fn state_version(&self) -> u64 {
        self.state_version.load(Ordering::Acquire)
    }

    pub(crate) fn status_snapshot(&self) -> UploaderStatusSnapshot {
        self.status
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .clone()
    }

    pub(crate) fn trigger(&self) {
        self.trigger_with_options(false);
    }

    pub(crate) fn trigger_with_options(&self, ignore_backoff: bool) {
        if self.active {
            let _ = self.tx.send(UploaderCommand::Trigger {
                ignore_backoff,
                trigger_seq: 0,
            });
        }
    }

    pub(crate) fn try_trigger_with_options(&mut self, ignore_backoff: bool) -> Option<u64> {
        if !self.active {
            return None;
        }
        let trigger_seq = self.next_trigger_seq.fetch_add(1, Ordering::AcqRel) + 1;
        if self
            .tx
            .send(UploaderCommand::Trigger {
                ignore_backoff,
                trigger_seq,
            })
            .is_err()
        {
            self.active = false;
            return None;
        }
        Some(trigger_seq)
    }

    pub(crate) fn trigger_sender(&self) -> mpsc::Sender<UploaderCommand> {
        self.tx.clone()
    }

    pub(crate) fn reconfigure(&mut self, uploader: Option<Uploader>) -> Result<()> {
        let next_active = uploader.is_some();
        let next_gen = self.generation.fetch_add(1, Ordering::AcqRel) + 1;
        self.reconfig_abort.store(true, Ordering::Release);
        if self
            .tx
            .send(UploaderCommand::Reconfigure {
                uploader: uploader.map(Box::new),
                generation: next_gen,
            })
            .is_err()
        {
            self.active = false;
            bail!("background uploader thread is not running");
        }
        self.active = next_active;
        Ok(())
    }

    #[cfg(test)]
    pub(crate) fn shutdown_and_join(self) {
        self.shutdown_and_join_bounded(Duration::from_secs(10));
    }

    pub(crate) fn shutdown_and_join_bounded(mut self, max_wait: Duration) {
        self.shutdown.store(true, Ordering::Release);
        self.reconfig_abort.store(true, Ordering::Release);
        let _ = self.tx.send(UploaderCommand::Shutdown);
        let Some(handle) = self.handle.take() else {
            return;
        };

        let (lock, cvar) = &*self.done;
        let deadline = Instant::now() + max_wait;
        let mut finished = lock.lock().unwrap_or_else(|e| e.into_inner());
        while !*finished {
            let remaining = deadline.saturating_duration_since(Instant::now());
            if remaining.is_zero() {
                break;
            }
            let (guard, timeout_res) = cvar
                .wait_timeout(finished, remaining)
                .unwrap_or_else(|e| e.into_inner());
            finished = guard;
            if timeout_res.timed_out() {
                break;
            }
        }
        let is_done = *finished;
        drop(finished);

        if is_done {
            let _ = handle.join();
        } else {
            eprintln!(
                "daemon: uploader still finishing an in-flight HTTP request after {:.1}s shutdown grace; detaching safely (pending outbox entries remain on disk)",
                max_wait.as_secs_f64()
            );
        }
    }
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn build_uploader_for_config(
    cfg: &RecorderConfig,
    data_dir: &std::path::Path,
) -> Result<Option<Uploader>> {
    let Some(ref url) = cfg.server_url else {
        return Ok(None);
    };
    let mut up_cfg = UploaderConfig::new(url.clone(), cfg.auth_token.clone().unwrap_or_default());
    up_cfg.retain_uploaded = cfg.retain_uploaded;
    up_cfg.loopback_token_data_dir = Some(data_dir.to_path_buf());
    Ok(Some(Uploader::new(up_cfg)?))
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn is_loopback_token_discovered(opts: &DaemonOptions) -> bool {
    if auth_token_is_configured(opts.runtime_cfg.effective.auth_token.as_deref()) {
        return false;
    }
    opts.runtime_cfg
        .effective
        .server_url
        .as_deref()
        .is_some_and(|u| crate::cli::discover_loopback_auth_token(u, &opts.data_dir).is_some())
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
pub(crate) fn should_evaluate_meeting_detector(
    auto_detect: bool,
    state: RecorderState,
    active_is_auto_recording: bool,
    defer_standby_eval: bool,
) -> bool {
    let finishing_active_auto = active_is_auto_recording
        && matches!(state, RecorderState::Recording | RecorderState::RecoveringTap);
    (auto_detect || finishing_active_auto) && !defer_standby_eval
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
type PendingMetadataPatch = (Option<String>, Option<Vec<String>>);

#[cfg(any(target_os = "macos", target_os = "windows"))]
#[derive(Debug, Clone)]
struct InFlightSealingSession {
    info: RecentSessionRef,
    ended_at: String,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
#[derive(Debug, Default)]
struct SealingSharedState {
    in_flight: Vec<InFlightSealingSession>,
    pending_metadata: HashMap<String, PendingMetadataPatch>,
    last_sealed: Option<(RecentSessionRef, String)>,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
pub(crate) struct SealingHandle {
    tx: Option<mpsc::Sender<StagedSessionForSeal>>,
    pending_count: Arc<AtomicUsize>,
    state: Arc<Mutex<SealingSharedState>>,
    handle: Option<thread::JoinHandle<()>>,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
impl SealingHandle {
    pub(crate) fn spawn(
        data_dir: PathBuf,
        uploader_tx: mpsc::Sender<UploaderCommand>,
    ) -> Result<Self> {
        let (tx, rx) = mpsc::channel::<StagedSessionForSeal>();
        let pending_count = Arc::new(AtomicUsize::new(0));
        let state: Arc<Mutex<SealingSharedState>> =
            Arc::new(Mutex::new(SealingSharedState::default()));

        let pending_bg = Arc::clone(&pending_count);
        let state_bg = Arc::clone(&state);

        let handle = thread::Builder::new()
            .name("heard-sealer".to_owned())
            .spawn(move || {
                let outbox = Outbox::new(data_dir);
                while let Ok(staged) = rx.recv() {
                    let sid = staged.session_client_id().to_owned();
                    match staged.seal() {
                        Ok(Some(mut sealed)) => {
                            let sealed_ts = sealed
                                .meta
                                .ended_at
                                .clone()
                                .unwrap_or_else(|| sealed.meta.started_at.clone());
                            // Hold the single state lock while transitioning out of `in_flight`,
                            // draining `pending_metadata`, and applying it to the outbox so a
                            // concurrent `queue_metadata_patch` cannot observe a split-lock gap.
                            {
                                let mut guard = state_bg.lock().unwrap_or_else(|e| e.into_inner());
                                guard
                                    .in_flight
                                    .retain(|item| item.info.session_client_id != sid);
                                if let Some((title_hint, tags)) =
                                    guard.pending_metadata.remove(&sealed.session_client_id)
                                    && outbox
                                        .update_entry_metadata(
                                            &sealed.session_client_id,
                                            title_hint.clone(),
                                            tags.clone(),
                                        )
                                        .unwrap_or(false)
                                {
                                    if let Some(t) = title_hint {
                                        let trimmed = t.trim().to_owned();
                                        sealed.meta.title_hint =
                                            (!trimmed.is_empty()).then_some(trimmed);
                                    }
                                    if let Some(tl) = tags {
                                        let cleaned: Vec<String> = tl
                                            .into_iter()
                                            .map(|s| s.trim().to_owned())
                                            .filter(|s| !s.is_empty())
                                            .collect();
                                        sealed.meta.tags = (!cleaned.is_empty()).then_some(cleaned);
                                    }
                                }
                                guard.last_sealed = Some((
                                    RecentSessionRef {
                                        session_client_id: sealed.session_client_id.clone(),
                                        source_app: sealed
                                            .meta
                                            .source_app
                                            .clone()
                                            .unwrap_or_else(|| "unknown".to_owned()),
                                        title_hint: sealed.meta.title_hint.clone(),
                                        tags: sealed.meta.tags.clone().unwrap_or_default(),
                                        server_session_id: None,
                                        is_recording: false,
                                    },
                                    sealed_ts,
                                ));
                            }
                            eprintln!(
                                "daemon: background sealed session_client_id={} codec=ogg_opus frames={} path={}",
                                sealed.session_client_id,
                                sealed.frames_written,
                                sealed.audio_path.display()
                            );
                            let _ = uploader_tx.send(UploaderCommand::Trigger {
                                ignore_backoff: false,
                                trigger_seq: 0,
                            });
                        }
                        Ok(None) => {
                            {
                                let mut guard = state_bg.lock().unwrap_or_else(|e| e.into_inner());
                                guard
                                    .in_flight
                                    .retain(|item| item.info.session_client_id != sid);
                                guard.pending_metadata.remove(&sid);
                            }
                            eprintln!(
                                "daemon: background seal discarded empty session_client_id={sid}"
                            );
                        }
                        Err(err) => {
                            {
                                let mut guard = state_bg.lock().unwrap_or_else(|e| e.into_inner());
                                guard
                                    .in_flight
                                    .retain(|item| item.info.session_client_id != sid);
                                guard.pending_metadata.remove(&sid);
                            }
                            eprintln!(
                                "daemon: warning: background seal failed for session_client_id={sid} (staging preserved): {err:#}"
                            );
                        }
                    }
                    pending_bg.fetch_sub(1, Ordering::AcqRel);
                }
            })
            .context("failed to spawn background sealing thread")?;

        Ok(Self {
            tx: Some(tx),
            pending_count,
            state,
            handle: Some(handle),
        })
    }

    pub(crate) fn queue_metadata_patch(
        &self,
        session_client_id: &str,
        title_hint: Option<String>,
        tags: Option<Vec<String>>,
    ) -> bool {
        let mut guard = self.state.lock().unwrap_or_else(|e| e.into_inner());
        let Some(item) = guard
            .in_flight
            .iter_mut()
            .find(|item| item.info.session_client_id == session_client_id)
        else {
            return false;
        };
        if let Some(ref t) = title_hint {
            let trimmed = t.trim().to_owned();
            item.info.title_hint = (!trimmed.is_empty()).then_some(trimmed);
        }
        if let Some(ref tl) = tags {
            item.info.tags = tl
                .iter()
                .map(|s| s.trim().to_owned())
                .filter(|s| !s.is_empty())
                .collect();
        }
        let entry = guard
            .pending_metadata
            .entry(session_client_id.to_owned())
            .or_insert((None, None));
        if title_hint.is_some() {
            entry.0 = title_hint;
        }
        if tags.is_some() {
            entry.1 = tags;
        }
        true
    }

    pub(crate) fn latest_in_flight(&self) -> Option<(RecentSessionRef, String)> {
        let guard = self.state.lock().unwrap_or_else(|e| e.into_inner());
        guard
            .in_flight
            .iter()
            .enumerate()
            .max_by_key(|(idx, item)| (parse_rfc3339_sort_key(&item.ended_at), *idx))
            .map(|(_, item)| (item.info.clone(), item.ended_at.clone()))
    }

    pub(crate) fn last_sealed_with_timestamp(&self) -> Option<(RecentSessionRef, String)> {
        self.state
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .last_sealed
            .clone()
    }

    pub(crate) fn update_last_sealed_metadata(
        &self,
        session_client_id: &str,
        title_hint: Option<&str>,
        tags: Option<&[String]>,
    ) {
        let mut guard = self.state.lock().unwrap_or_else(|e| e.into_inner());
        if let Some((ref mut rec, _)) = guard.last_sealed
            && rec.session_client_id == session_client_id
        {
            if let Some(t) = title_hint {
                let trimmed = t.trim().to_owned();
                rec.title_hint = (!trimmed.is_empty()).then_some(trimmed);
            }
            if let Some(tl) = tags {
                rec.tags = tl
                    .iter()
                    .map(|s| s.trim().to_owned())
                    .filter(|s| !s.is_empty())
                    .collect();
            }
        }
    }

    pub(crate) fn enqueue(&self, staged: StagedSessionForSeal) -> Result<bool> {
        if let Some(ref tx) = self.tx {
            let sid = staged.session_client_id().to_owned();
            let in_flight_entry = InFlightSealingSession {
                info: RecentSessionRef {
                    session_client_id: sid.clone(),
                    source_app: staged.source_app().to_owned(),
                    title_hint: staged.title_hint().map(str::to_owned),
                    tags: staged.tags().to_vec(),
                    server_session_id: None,
                    is_recording: false,
                },
                ended_at: staged.ended_at_rfc3339(),
            };
            self.pending_count.fetch_add(1, Ordering::AcqRel);
            self.state
                .lock()
                .unwrap_or_else(|e| e.into_inner())
                .in_flight
                .push(in_flight_entry);
            match tx.send(staged) {
                Ok(()) => return Ok(true),
                Err(send_err) => {
                    {
                        let mut guard = self.state.lock().unwrap_or_else(|e| e.into_inner());
                        guard
                            .in_flight
                            .retain(|item| item.info.session_client_id != sid);
                        guard.pending_metadata.remove(&sid);
                    }
                    self.pending_count.fetch_sub(1, Ordering::AcqRel);
                    let fallback = send_err.0;
                    eprintln!(
                        "daemon: warning: background sealer channel closed; sealing session {} inline",
                        fallback.session_client_id()
                    );
                    let _ = fallback.seal()?;
                    return Ok(false);
                }
            }
        }
        let _ = staged.seal()?;
        Ok(false)
    }

    pub(crate) fn pending_count(&self) -> usize {
        self.pending_count.load(Ordering::Acquire)
    }

    pub(crate) fn shutdown_and_join(mut self) {
        self.tx.take();
        if let Some(handle) = self.handle.take() {
            let _ = handle.join();
        }
    }
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn read_config_file_stamp(data_dir: &std::path::Path) -> Option<(SystemTime, u64)> {
    let meta = std::fs::metadata(crate::cli::config_file_path(data_dir)).ok()?;
    Some((meta.modified().ok()?, meta.len()))
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn sync_upload_alerts(
    alerts: &mut Vec<PlatformAlert>,
    outbox_summary: &crate::outbox::OutboxSummary,
    last_flush: Option<&OutboxFlushSnapshot>,
) {
    let has_unsent = outbox_summary.pending > 0 || outbox_summary.failed_permanent > 0;
    let flush_auth_err = last_flush.is_some_and(|f| {
        matches!(
            f.last_error_kind.as_deref(),
            Some("http_401_unauthorized" | "http_403_forbidden")
        )
    });
    let flush_offline_err = last_flush.is_some_and(|f| {
        matches!(
            f.last_error_kind.as_deref(),
            Some("network_or_io_error" | "http_5xx_server_error" | "http_408_request_timeout")
        )
    });

    if has_unsent && (outbox_summary.auth_failed || flush_auth_err) {
        alerts.retain(|a| {
            a.kind != PlatformAlertKind::UploadAuthFailed
                && a.kind != PlatformAlertKind::UploadServerOffline
        });
        alerts.push(PlatformAlert {
            kind: PlatformAlertKind::UploadAuthFailed,
            title: "Server Authentication Failed (401)".to_owned(),
            message: "The server rejected your auth token. Update the Auth Token in Settings, then click Upload Now or Retry Failed Uploads. Your recordings remain safely stored locally.".to_owned(),
            silent_secs: None,
        });
    } else if has_unsent && (outbox_summary.server_offline || flush_offline_err) {
        alerts.retain(|a| {
            a.kind != PlatformAlertKind::UploadAuthFailed
                && a.kind != PlatformAlertKind::UploadServerOffline
        });
        alerts.push(PlatformAlert {
            kind: PlatformAlertKind::UploadServerOffline,
            title: "Heard Server Offline".to_owned(),
            message: "Unable to reach the configured Heard server. Recordings remain queued in the local outbox and will retry automatically when the server is back online.".to_owned(),
            silent_secs: None,
        });
    } else if !has_unsent
        || last_flush.is_some_and(|f| f.uploaded > 0 && f.retryable_failed == 0 && f.permanent_failed == 0)
    {
        alerts.retain(|a| {
            a.kind != PlatformAlertKind::UploadAuthFailed
                && a.kind != PlatformAlertKind::UploadServerOffline
        });
    }
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn resolve_auto_title_hint(
    opts: &DaemonOptions,
    snapshots: &[crate::detect::AudioProcessSnapshot],
    target_bundle_id: Option<&str>,
    app_name_hint: Option<&str>,
) -> Option<String> {
    if !opts.runtime_cfg.effective.capture_meeting_window_title {
        return None;
    }
    let mut pids = Vec::new();
    for snap in snapshots {
        if snap.is_self || !snap.is_running {
            continue;
        }
        let matches_target = match target_bundle_id {
            Some(bundle) => {
                snap.attributed.bundle_id.eq_ignore_ascii_case(bundle)
                    || snap
                        .raw_bundle_id
                        .as_deref()
                        .is_some_and(|b| b.eq_ignore_ascii_case(bundle))
            }
            None => opts.detector_config.classify_snapshot_match(snap).is_some(),
        };
        if matches_target {
            if snap.pid > 0 && !pids.contains(&snap.pid) {
                pids.push(snap.pid);
            }
            if snap.attributed.pid > 0 && !pids.contains(&snap.attributed.pid) {
                pids.push(snap.attributed.pid);
            }
        }
    }
    crate::detect::window_title::capture_meeting_window_title(&pids, app_name_hint)
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn parse_rfc3339_sort_key(ts: &str) -> i128 {
    parse_strict_rfc3339(ts)
        .map(|dt| dt.unix_timestamp_nanos())
        .unwrap_or(i128::MIN)
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
enum RecentCandidateRank {
    RemoteServer = 1,
    LastSealed = 2,
    LocalOutbox = 3,
    InFlightSealing = 4,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn resolve_non_recording_recent_session_ref(
    outbox: &Outbox,
    sealer: &SealingHandle,
    recent_uploads: &[UploadedSessionRecord],
) -> Option<RecentSessionRef> {
    let mut best: Option<((i128, RecentCandidateRank), RecentSessionRef)> = None;
    let mut consider = |ts: &str, rank: RecentCandidateRank, candidate: RecentSessionRef| {
        let key = (parse_rfc3339_sort_key(ts), rank);
        let replace = match best {
            Some((best_key, _)) => key > best_key,
            None => true,
        };
        if replace {
            best = Some((key, candidate));
        }
    };

    if let Some((in_flight, ended_at)) = sealer.latest_in_flight() {
        consider(&ended_at, RecentCandidateRank::InFlightSealing, in_flight);
    }

    if let Ok(entries) = outbox.list()
        && let Some((ts, latest)) = entries
            .into_iter()
            .enumerate()
            .map(|(idx, entry)| {
                let ts = entry
                    .meta
                    .ended_at
                    .clone()
                    .unwrap_or_else(|| entry.meta.started_at.clone());
                let key = (parse_rfc3339_sort_key(&ts), idx);
                (key, ts, entry)
            })
            .max_by_key(|(key, _, _)| *key)
            .map(|(_, ts, entry)| (ts, entry))
    {
        consider(
            &ts,
            RecentCandidateRank::LocalOutbox,
            RecentSessionRef {
                session_client_id: latest.session_client_id,
                source_app: latest
                    .meta
                    .source_app
                    .unwrap_or_else(|| "unknown".to_owned()),
                title_hint: latest.meta.title_hint,
                tags: latest.meta.tags.unwrap_or_default(),
                server_session_id: None,
                is_recording: false,
            },
        );
    }

    if let Some((sealed, sealed_ts)) = sealer.last_sealed_with_timestamp() {
        if let Some(up) = recent_uploads
            .iter()
            .find(|r| r.session_client_id == sealed.session_client_id)
        {
            consider(
                up.session_timestamp(),
                RecentCandidateRank::RemoteServer,
                RecentSessionRef {
                    session_client_id: up.session_client_id.clone(),
                    source_app: up.source_app.clone(),
                    title_hint: up.summary_title.clone().or_else(|| up.title_hint.clone()),
                    tags: up.tags.clone(),
                    server_session_id: Some(up.session_id.clone()),
                    is_recording: false,
                },
            );
        } else {
            consider(&sealed_ts, RecentCandidateRank::LastSealed, sealed);
        }
    }

    if let Some(up) = recent_uploads
        .iter()
        .enumerate()
        .max_by_key(|(idx, rec)| {
            (
                parse_rfc3339_sort_key(rec.session_timestamp()),
                std::cmp::Reverse(*idx),
            )
        })
        .map(|(_, rec)| rec)
    {
        consider(
            up.session_timestamp(),
            RecentCandidateRank::RemoteServer,
            RecentSessionRef {
                session_client_id: up.session_client_id.clone(),
                source_app: up.source_app.clone(),
                title_hint: up.summary_title.clone().or_else(|| up.title_hint.clone()),
                tags: up.tags.clone(),
                server_session_id: Some(up.session_id.clone()),
                is_recording: false,
            },
        );
    }

    best.map(|(_, r)| r)
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn resolve_recent_session_ref(
    opts: &DaemonOptions,
    active_session_id: Option<&str>,
    active_app: Option<&str>,
    outbox: &Outbox,
    sealer: &SealingHandle,
    recent_uploads: &[UploadedSessionRecord],
) -> Option<RecentSessionRef> {
    if let Some(sid) = active_session_id {
        return Some(RecentSessionRef {
            session_client_id: sid.to_owned(),
            source_app: active_app.unwrap_or("unknown").to_owned(),
            title_hint: opts.active_recording_title.clone(),
            tags: opts.active_recording_tags.clone(),
            server_session_id: None,
            is_recording: true,
        });
    }
    resolve_non_recording_recent_session_ref(outbox, sealer, recent_uploads)
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn apply_non_recording_session_metadata_update(
    target_session_client_id: Option<&str>,
    title_hint: Option<String>,
    tags: Option<Vec<String>>,
    outbox: &Outbox,
    sealer: &SealingHandle,
    uploader: &UploaderHandle,
) -> Result<SessionMetadataUpdateOutcome> {
    // Preserve `Some("")` so callers can explicitly clear an unwanted/auto-captured local
    // `title_hint`, while `None` leaves the existing title unchanged.
    let clean_title = title_hint.map(|s| s.trim().to_owned());
    let clean_tags = tags.map(|list| {
        list.into_iter()
            .map(|t| t.trim().to_owned())
            .filter(|t| !t.is_empty())
            .collect::<Vec<_>>()
    });

    let recent = RecentUploadsStore::new(outbox.data_dir()).load();
    let resolved_sid = match target_session_client_id {
        Some(sid) => sid.to_owned(),
        None => resolve_non_recording_recent_session_ref(outbox, sealer, &recent)
            .map(|r| r.session_client_id)
            .ok_or_else(|| {
                anyhow::anyhow!("no active or recent meeting session available to annotate")
            })?,
    };

    if sealer.queue_metadata_patch(&resolved_sid, clean_title.clone(), clean_tags.clone()) {
        return Ok(SessionMetadataUpdateOutcome {
            target: SessionMetadataUpdateTarget::PendingSealing,
            session_client_id: resolved_sid,
            server_session_id: None,
        });
    }
    if outbox.update_entry_metadata(&resolved_sid, clean_title.clone(), clean_tags.clone())? {
        sealer.update_last_sealed_metadata(
            &resolved_sid,
            clean_title.as_deref(),
            clean_tags.as_deref(),
        );
        return Ok(SessionMetadataUpdateOutcome {
            target: SessionMetadataUpdateTarget::LocalOutbox,
            session_client_id: resolved_sid,
            server_session_id: None,
        });
    }
    // Reload recent uploads once in case the uploader finished uploading the session right
    // after sealing or outbox selection.
    let recent_fresh = RecentUploadsStore::new(outbox.data_dir()).load();
    if let Some(rec) = recent_fresh
        .iter()
        .find(|r| r.session_client_id == resolved_sid)
    {
        uploader.patch_remote_session_metadata(rec.session_id.clone(), clean_title, clean_tags)?;
        return Ok(SessionMetadataUpdateOutcome {
            target: SessionMetadataUpdateTarget::RemoteServer,
            session_client_id: rec.session_client_id.clone(),
            server_session_id: Some(rec.session_id.clone()),
        });
    }
    bail!("session {resolved_sid} not found in active recording, outbox, or recent uploads")
}

#[cfg(target_os = "macos")]
struct ActiveDaemonCapture {
    mic_capture: mic::MicCapture,
    tap_capture: Option<capture::macos_tap::MacosTapCapture>,
    pending_rebuild: Option<PendingRebuild>,
    mixer_handle: AudioMixerHandle,
    capture_armed: Arc<AtomicBool>,
    tap_config: capture::macos_tap::TapConfig,
    tap_metrics: Arc<TrackMetrics>,
    tap_telemetry: Arc<capture::macos_tap::TapTelemetry>,
    mic_metrics: Arc<TrackMetrics>,
    tap_generation: u64,
    active_tap_uid: String,
    latest_nominal_rate_hz: u32,
    stream_fallback_rate_hz: u32,
    effective_sys_rate_hz: f64,
    exclusion_sync: ExclusionSyncState,
    watchdog: capture::watchdog::TapWatchdog,
    rate_estimator: capture::macos_tap::EmpiricalSampleRateEstimator,
    last_nominal_poll: Instant,
    zero_alert_baseline_nonzero: Option<u64>,
    session_client_id: Option<String>,
    active_meeting_app: Option<String>,
    manual_recording: bool,
    target_sample_rate: u32,
}

#[cfg(target_os = "macos")]
impl ActiveDaemonCapture {
    fn start(
        opts: &DaemonOptions,
        initial_excluded: Vec<u32>,
        chunk_cfg: Option<ChunkedSessionConfig>,
        active_meeting_app: Option<String>,
        manual_recording: bool,
    ) -> Result<Self> {
        use capture::macos_tap::{
            EmpiricalSampleRateEstimator, MacosTapCapture, TapConfig, TapTelemetry,
        };
        use capture::watchdog::TapWatchdog;

        let (mic_tx, mic_rx) = create_ring_buffer(RING_BUFFER_CAPACITY);
        let (sys_tx, sys_rx) = create_ring_buffer(RING_BUFFER_CAPACITY);
        let capture_armed = Arc::new(AtomicBool::new(false));

        let mic_capture = mic::MicCapture::start(mic_tx, Arc::clone(&capture_armed))
            .context("failed to start local microphone capture")?;

        let tap_config = TapConfig {
            drift_compensation: opts.drift_compensation,
            excluded_audio_object_ids: initial_excluded,
        };
        let tap_metrics = Arc::new(TrackMetrics::new());
        let tap_telemetry = Arc::new(TapTelemetry::new());
        let tap_generation = 1u64;

        let initial_tap = MacosTapCapture::start_with_shared(
            sys_tx,
            Arc::clone(&capture_armed),
            &tap_config,
            Arc::clone(&tap_metrics),
            Arc::clone(&tap_telemetry),
            tap_generation,
        )
        .map_err(|(_producer, err)| err)
        .context("failed to start macOS CoreAudio Process Tap")?;

        let mic_sample_rate = mic_capture.sample_rate;
        let initial_nominal_rate_hz = initial_tap.sample_rate;
        let initial_stream_rate_hz = initial_tap.stream_initial_sample_rate_hz();
        let active_tap_uid = initial_tap.tap_uid.clone();
        let exclusion_sync =
            ExclusionSyncState::new_applied(tap_config.excluded_audio_object_ids.clone());
        let mic_metrics = Arc::clone(&mic_capture.metrics);

        let mixer_config =
            MixerConfig::new(opts.sample_rate, mic_sample_rate, initial_stream_rate_hz);
        let session_client_id = chunk_cfg.as_ref().map(|c| c.session_client_id.clone());
        let mixer_handle = match chunk_cfg {
            Some(cfg) => AudioMixerHandle::spawn_chunked(
                cfg,
                mixer_config,
                mic_rx,
                sys_rx,
                Arc::clone(&capture_armed),
            )?,
            None => AudioMixerHandle::spawn_standby(
                opts.runtime_cfg.effective.preroll_secs,
                mixer_config,
                mic_rx,
                sys_rx,
                Arc::clone(&capture_armed),
            )?,
        };

        capture_armed.store(true, Ordering::Release);
        let now = Instant::now();

        Ok(Self {
            mic_capture,
            tap_capture: Some(initial_tap),
            pending_rebuild: None,
            mixer_handle,
            capture_armed,
            tap_config,
            tap_metrics,
            tap_telemetry,
            mic_metrics,
            tap_generation,
            active_tap_uid,
            latest_nominal_rate_hz: initial_nominal_rate_hz,
            stream_fallback_rate_hz: initial_stream_rate_hz,
            effective_sys_rate_hz: f64::from(initial_stream_rate_hz),
            exclusion_sync,
            watchdog: TapWatchdog::new(opts.watchdog_config, now, initial_nominal_rate_hz),
            rate_estimator: EmpiricalSampleRateEstimator::new(),
            last_nominal_poll: now,
            zero_alert_baseline_nonzero: None,
            session_client_id,
            active_meeting_app,
            manual_recording,
            target_sample_rate: opts.sample_rate,
        })
    }

    fn recording_duration_sec(&self) -> f64 {
        self.mixer_handle.frames_written() as f64 / f64::from(self.target_sample_rate.max(1))
    }

    fn set_desired_exclusions(&mut self, next: Vec<u32>, now: Instant) {
        self.tap_config.excluded_audio_object_ids = next.clone();
        self.exclusion_sync.set_desired(next, now);
    }

    fn tick(
        &mut self,
        now: Instant,
        state_machine: &mut StateMachine,
        stop_requested: &Arc<AtomicBool>,
        alerts: &mut Vec<PlatformAlert>,
    ) -> Result<()> {
        use capture::macos_tap::MacosTapCapture;
        use capture::watchdog::{WatchdogEvent, WatchdogSample};

        if self.exclusion_sync.should_attempt(now)
            && let Some(ref mut tap) = self.tap_capture
        {
            match tap.update_excluded_processes(self.exclusion_sync.desired()) {
                Ok(changed) => {
                    self.exclusion_sync.mark_applied();
                    if changed {
                        eprintln!(
                            "daemon: hot-updated Tap excluded AudioObjectIDs -> {:?}",
                            tap.excluded_audio_object_ids()
                        );
                    }
                }
                Err(err) => {
                    let retry_in = self.exclusion_sync.mark_failed(now);
                    eprintln!(
                        "daemon: warning: failed to hot-update Tap exclusions: {err:#}; retrying in {:.1}s",
                        retry_in.as_secs_f64()
                    );
                }
            }
        }

        if let Some(ref tap) = self.tap_capture {
            if let Some(ts_snap) = self.tap_telemetry.latest_timestamp() {
                let _ = self.rate_estimator.observe(ts_snap);
                let empirical = self.rate_estimator.current_rate_hz();
                let candidate = choose_effective_rate(self.stream_fallback_rate_hz, empirical);
                if (candidate - self.effective_sys_rate_hz).abs()
                    >= EFFECTIVE_RATE_UPDATE_THRESHOLD_HZ
                {
                    let sample_offset = tap.stream_samples_pushed();
                    self.effective_sys_rate_hz = candidate;
                    self.mixer_handle
                        .set_sys_input_rate_hz_at(sample_offset, self.effective_sys_rate_hz);
                }
            }

            let mut polled_nominal = None;
            let prop_changed = tap.take_nominal_rate_changed();
            if prop_changed
                || now.saturating_duration_since(self.last_nominal_poll)
                    >= NOMINAL_RATE_POLL_INTERVAL
            {
                self.last_nominal_poll = now;
                polled_nominal = tap.current_nominal_sample_rate();
                if let Some(rate) = polled_nominal {
                    let rounded = rate.round() as u32;
                    if rounded > 0 && rounded != self.latest_nominal_rate_hz {
                        self.latest_nominal_rate_hz = rounded;
                    }
                }
                let next_stream_fallback = update_stream_fallback_rate(
                    self.stream_fallback_rate_hz,
                    tap.current_stream_sample_rate_hz(),
                );
                if next_stream_fallback != self.stream_fallback_rate_hz {
                    self.stream_fallback_rate_hz = next_stream_fallback;
                    let candidate = choose_effective_rate(
                        self.stream_fallback_rate_hz,
                        self.rate_estimator.current_rate_hz(),
                    );
                    if (candidate - self.effective_sys_rate_hz).abs()
                        >= EFFECTIVE_RATE_UPDATE_THRESHOLD_HZ
                    {
                        let sample_offset = tap.stream_samples_pushed();
                        self.effective_sys_rate_hz = candidate;
                        self.mixer_handle
                            .set_sys_input_rate_hz_at(sample_offset, self.effective_sys_rate_hz);
                    }
                }
            }

            let mic_levels = self.mic_metrics.take_activity_levels();
            let tap_snap = self.tap_metrics.snapshot();
            if should_clear_macos_zero_alert(
                &mut self.zero_alert_baseline_nonzero,
                tap_snap.nonzero_samples,
            ) {
                clear_alert(alerts, PlatformAlertKind::MacosTapAllZeroWarning);
            }
            let event = self.watchdog.poll(WatchdogSample {
                now,
                tap_callbacks: tap_snap.callbacks,
                tap_nonzero_samples: tap_snap.nonzero_samples,
                mic_peak: mic_levels.peak,
                mic_rms: mic_levels.rms,
                nominal_rate_hz: polled_nominal,
            });

            match event {
                Some(WatchdogEvent::ZeroRebuildSuppressedWarning {
                    consecutive_zero_rebuilds,
                }) => {
                    let msg = format!(
                        "System audio remained silent across {consecutive_zero_rebuilds} Tap rebuilds while your mic was active. Verify macOS System Audio Recording permission or check remote call audio."
                    );
                    eprintln!("daemon: watchdog warning: {msg}");
                    self.zero_alert_baseline_nonzero = Some(tap_snap.nonzero_samples);
                    upsert_alert(
                        alerts,
                        PlatformAlert {
                            kind: PlatformAlertKind::MacosTapAllZeroWarning,
                            title: "System Audio Capture Silent".to_owned(),
                            message: msg,
                            silent_secs: None,
                        },
                    );
                }
                Some(WatchdogEvent::RebuildRequested { reason }) => {
                    eprintln!(
                        "daemon: watchdog rebuilding Tap (reason={reason}, old_tap_uid={})",
                        self.active_tap_uid
                    );
                    if state_machine.state() == RecorderState::Recording {
                        state_machine.begin_tap_recovery()?;
                    }
                    if let Some(old_tap) = self.tap_capture.take() {
                        let _ = old_tap.stop_and_take_producer();
                    }
                    self.mixer_handle.notify_tap_recovery_started();
                    if stop_requested.load(Ordering::Acquire) {
                        return Ok(());
                    }
                    let (new_tx, new_rx) = create_ring_buffer(RING_BUFFER_CAPACITY);
                    self.tap_generation += 1;
                    self.tap_config.excluded_audio_object_ids =
                        self.exclusion_sync.desired().to_vec();
                    match MacosTapCapture::start_with_shared(
                        new_tx,
                        Arc::clone(&self.capture_armed),
                        &self.tap_config,
                        Arc::clone(&self.tap_metrics),
                        Arc::clone(&self.tap_telemetry),
                        self.tap_generation,
                    ) {
                        Ok(new_tap) => {
                            self.rate_estimator.reset();
                            self.last_nominal_poll = Instant::now();
                            self.active_tap_uid = new_tap.tap_uid.clone();
                            self.exclusion_sync.mark_applied();
                            self.latest_nominal_rate_hz = new_tap.sample_rate;
                            self.stream_fallback_rate_hz = new_tap.stream_initial_sample_rate_hz();
                            self.effective_sys_rate_hz = f64::from(self.stream_fallback_rate_hz);
                            self.mixer_handle
                                .switch_sys_stream(new_rx, self.effective_sys_rate_hz);
                            let snap_after = self.tap_metrics.snapshot();
                            let _ = self.watchdog.notify_rebuild_completed(
                                Instant::now(),
                                reason,
                                new_tap.sample_rate,
                                snap_after.callbacks,
                                snap_after.nonzero_samples,
                            );
                            self.tap_capture = Some(new_tap);
                            if state_machine.state() == RecorderState::RecoveringTap {
                                state_machine.finish_tap_recovery()?;
                            }
                        }
                        Err((returned_producer, err)) => {
                            eprintln!("daemon: Tap rebuild failed: {err:#}; scheduling retry");
                            self.pending_rebuild = Some(PendingRebuild {
                                spare_ring: returned_producer.map(|tx| (tx, new_rx)),
                                reason,
                                retry_at: Instant::now() + REBUILD_RETRY_INTERVAL,
                            });
                        }
                    }
                }
                Some(WatchdogEvent::DebounceStarted { .. })
                | Some(WatchdogEvent::DebounceCancelled { .. })
                | None => {}
            }
        } else if let Some(mut pending) = self.pending_rebuild.take() {
            if now >= pending.retry_at {
                let (new_tx, new_rx) = pending
                    .spare_ring
                    .take()
                    .unwrap_or_else(|| create_ring_buffer(RING_BUFFER_CAPACITY));
                self.tap_generation += 1;
                self.tap_config.excluded_audio_object_ids = self.exclusion_sync.desired().to_vec();
                match MacosTapCapture::start_with_shared(
                    new_tx,
                    Arc::clone(&self.capture_armed),
                    &self.tap_config,
                    Arc::clone(&self.tap_metrics),
                    Arc::clone(&self.tap_telemetry),
                    self.tap_generation,
                ) {
                    Ok(new_tap) => {
                        self.rate_estimator.reset();
                        self.last_nominal_poll = Instant::now();
                        self.active_tap_uid = new_tap.tap_uid.clone();
                        self.exclusion_sync.mark_applied();
                        self.latest_nominal_rate_hz = new_tap.sample_rate;
                        self.stream_fallback_rate_hz = new_tap.stream_initial_sample_rate_hz();
                        self.effective_sys_rate_hz = f64::from(self.stream_fallback_rate_hz);
                        self.mixer_handle
                            .switch_sys_stream(new_rx, self.effective_sys_rate_hz);
                        let snap_after = self.tap_metrics.snapshot();
                        let _ = self.watchdog.notify_rebuild_completed(
                            Instant::now(),
                            pending.reason,
                            new_tap.sample_rate,
                            snap_after.callbacks,
                            snap_after.nonzero_samples,
                        );
                        self.tap_capture = Some(new_tap);
                        if state_machine.state() == RecorderState::RecoveringTap {
                            state_machine.finish_tap_recovery()?;
                        }
                    }
                    Err((returned_producer, err)) => {
                        eprintln!("daemon: Tap rebuild retry failed: {err:#}");
                        self.pending_rebuild = Some(PendingRebuild {
                            spare_ring: returned_producer.map(|tx| (tx, new_rx)),
                            reason: pending.reason,
                            retry_at: Instant::now() + REBUILD_RETRY_INTERVAL,
                        });
                    }
                }
            } else {
                self.pending_rebuild = Some(pending);
            }
        }
        Ok(())
    }

    fn stop_and_seal(self, state_machine: &mut StateMachine) -> Result<mixer::MixerStats> {
        self.capture_armed.store(false, Ordering::Release);
        let was_standby = state_machine.state() == RecorderState::StandbyPreRoll;
        if !was_standby {
            state_machine.begin_sealing()?;
        }

        // Destroy Tap & mic before sealing so the menu bar purple indicator turns off immediately.
        drop(self.tap_capture);
        drop(self.pending_rebuild);
        drop(self.mic_capture);

        let stats_res = self.mixer_handle.stop_and_join();
        if was_standby {
            let _ = state_machine.exit_standby();
        } else {
            let _ = state_machine.finish_sealing();
        }
        stats_res
    }

    fn stop_and_queue_seal(
        self,
        state_machine: &mut StateMachine,
        sealer: &SealingHandle,
    ) -> Result<(mixer::MixerStats, bool)> {
        self.capture_armed.store(false, Ordering::Release);
        let was_standby = state_machine.state() == RecorderState::StandbyPreRoll;
        if !was_standby {
            state_machine.begin_sealing()?;
        }

        // Destroy Tap & mic before finalizing staging so the menu bar purple indicator turns off immediately.
        drop(self.tap_capture);
        drop(self.pending_rebuild);
        drop(self.mic_capture);

        let stats_res = self.mixer_handle.stop_and_join_deferred();
        if was_standby {
            let _ = state_machine.exit_standby();
        } else {
            let _ = state_machine.finish_sealing();
        }
        let mut stats = stats_res?;
        let mut enqueued_background = false;
        if let Some(staged) = stats.pending_seal.take() {
            enqueued_background = sealer.enqueue(staged)?;
        }
        Ok((stats, enqueued_background))
    }
}

#[cfg(target_os = "macos")]
fn probe_macos_tcc_with_hooks(
    audio_process_count: usize,
    #[cfg(test)] hooks: Option<&MacosTestHooks>,
) -> Option<MacosTccReadiness> {
    #[cfg(test)]
    if let Some(h) = hooks {
        return (h.tcc_probe)(audio_process_count);
    }
    probe_macos_tcc_readiness(audio_process_count)
}

#[cfg(target_os = "macos")]
fn start_macos_capture_with_hooks(
    opts: &DaemonOptions,
    initial_excluded: Vec<u32>,
    chunk_cfg: Option<ChunkedSessionConfig>,
    active_meeting_app: Option<String>,
    manual_recording: bool,
    #[cfg(test)] hooks: Option<&MacosTestHooks>,
) -> Result<ActiveDaemonCapture> {
    #[cfg(test)]
    if let Some(h) = hooks {
        return Err((h.on_capture_start)());
    }
    ActiveDaemonCapture::start(
        opts,
        initial_excluded,
        chunk_cfg,
        active_meeting_app,
        manual_recording,
    )
}

#[cfg(target_os = "macos")]
fn query_macos_mic_status_with_hooks(#[cfg(test)] hooks: Option<&MacosTestHooks>) -> (String, bool) {
    #[cfg(test)]
    if let Some(h) = hooks {
        return (h.mic_status_probe)();
    }
    query_macos_mic_authorization_status()
}

#[cfg(target_os = "macos")]
fn probe_macos_default_input_with_hooks(#[cfg(test)] hooks: Option<&MacosTestHooks>) -> Result<()> {
    #[cfg(test)]
    if let Some(h) = hooks
        && let Some(ref probe) = h.input_device_probe
    {
        return probe();
    }
    use cpal::traits::HostTrait;
    if cpal::default_host().default_input_device().is_some() {
        Ok(())
    } else {
        Err(anyhow::Error::new(
            crate::capture::mic::NoInputDeviceError::new("no default input audio device found"),
        ))
    }
}

#[cfg(target_os = "macos")]
fn refresh_cached_macos_tcc(
    cached_tcc: &mut Option<MacosTccReadiness>,
    audio_process_count: usize,
    #[cfg(test)] hooks: Option<&MacosTestHooks>,
) {
    if let Some(tcc) = cached_tcc.as_mut() {
        let (microphone_status, microphone_authorized) = query_macos_mic_status_with_hooks(
            #[cfg(test)]
            hooks,
        );
        tcc.microphone_status = microphone_status;
        tcc.microphone_authorized = microphone_authorized;
        tcc.audio_process_count = audio_process_count;
    }
}

#[cfg(target_os = "macos")]
fn macos_auto_capture_ready(
    cached_tcc: &Option<MacosTccReadiness>,
    #[cfg(test)] hooks: Option<&MacosTestHooks>,
) -> bool {
    if let Some(tcc) = cached_tcc {
        tcc.is_auto_capture_ready()
    } else {
        let (_status, mic_authorized) = query_macos_mic_status_with_hooks(
            #[cfg(test)]
            hooks,
        );
        mic_authorized && probe_base_tap_api_available()
    }
}

#[cfg(target_os = "macos")]
#[allow(clippy::too_many_arguments)]
fn handle_macos_tcc_ready_transition(
    opts: &DaemonOptions,
    blacklist: &BlacklistConfig,
    snapshots: &[crate::detect::AudioProcessSnapshot],
    state_machine: &mut StateMachine,
    active_capture: &mut Option<ActiveDaemonCapture>,
    cached_tcc: &mut Option<MacosTccReadiness>,
    meeting_detector: &mut MeetingDetector,
    alerts: &mut Vec<PlatformAlert>,
    capture_availability: &mut CaptureAvailability,
    failed_auto_start_target: &mut Option<crate::detect::rules::ActiveMeetingTarget>,
    #[cfg(test)] hooks: Option<&MacosTestHooks>,
) {
    if !opts.runtime_cfg.effective.auto_detect {
        return;
    }
    if state_machine.state() == RecorderState::Idle {
        meeting_detector.reset();
    }
    if opts.runtime_cfg.effective.preroll_secs > 0
        && state_machine.state() == RecorderState::Idle
        && active_capture.is_none()
    {
        match maybe_start_standby_capture(
            opts,
            blacklist,
            snapshots,
            state_machine,
            active_capture,
            cached_tcc,
            #[cfg(test)]
            hooks,
        ) {
            Ok(()) => {
                if active_capture.is_some() {
                    record_capture_ready_and_reconcile_auto_start(
                        alerts,
                        capture_availability,
                        opts.runtime_cfg.effective.auto_detect,
                        state_machine.state(),
                        meeting_detector,
                        failed_auto_start_target,
                    );
                }
            }
            Err(err) => {
                eprintln!(
                    "daemon: warning: standby pre-roll start after TCC ready failed: {err:#}"
                );
                record_capture_start_failure(
                    alerts,
                    capture_availability,
                    &err,
                    "Standby Pre-Roll Unavailable",
                );
            }
        }
    } else if opts.runtime_cfg.effective.preroll_secs == 0
        && state_machine.state() == RecorderState::Idle
        && active_capture.is_none()
    {
        match probe_macos_default_input_with_hooks(
            #[cfg(test)]
            hooks,
        ) {
            Ok(()) => {
                record_input_endpoint_detected_and_reconcile_auto_start(
                    alerts,
                    capture_availability,
                    opts.runtime_cfg.effective.auto_detect,
                    state_machine.state(),
                    meeting_detector,
                    failed_auto_start_target,
                );
            }
            Err(err) => {
                record_capture_start_failure(
                    alerts,
                    capture_availability,
                    &err,
                    "Standby Pre-Roll Unavailable",
                );
            }
        }
    }
}

#[cfg(target_os = "macos")]
fn maybe_start_standby_capture(
    opts: &DaemonOptions,
    blacklist: &BlacklistConfig,
    snapshots: &[crate::detect::AudioProcessSnapshot],
    state_machine: &mut StateMachine,
    active_capture: &mut Option<ActiveDaemonCapture>,
    cached_tcc: &mut Option<MacosTccReadiness>,
    #[cfg(test)] hooks: Option<&MacosTestHooks>,
) -> Result<()> {
    if !opts.runtime_cfg.effective.auto_detect
        || opts.runtime_cfg.effective.preroll_secs == 0
        || state_machine.state() != RecorderState::Idle
        || active_capture.is_some()
    {
        return Ok(());
    }
    refresh_cached_macos_tcc(
        cached_tcc,
        snapshots.len(),
        #[cfg(test)]
        hooks,
    );
    if !macos_auto_capture_ready(
        cached_tcc,
        #[cfg(test)]
        hooks,
    ) {
        return Ok(());
    }
    let excluded = blacklist.excluded_audio_object_ids(snapshots);
    let start_res = start_macos_capture_with_hooks(
        opts,
        excluded,
        None,
        None,
        false,
        #[cfg(test)]
        hooks,
    );
    refresh_cached_macos_tcc(
        cached_tcc,
        snapshots.len(),
        #[cfg(test)]
        hooks,
    );
    let standby = start_res?;
    if let Err(err) = state_machine.enter_standby() {
        let _ = standby.stop_and_seal(state_machine);
        return Err(err.into());
    }
    *active_capture = Some(standby);
    Ok(())
}

#[cfg(target_os = "macos")]
struct MacosDaemonControlState<'a> {
    opts: &'a mut DaemonOptions,
    outbox: &'a Outbox,
    blacklist: &'a mut BlacklistConfig,
    uploader: &'a mut UploaderHandle,
    sealer: &'a SealingHandle,
    process_watcher: &'a crate::detect::macos_procs::MacosAudioProcessWatcher,
    meeting_detector: &'a mut crate::detect::rules::MeetingDetector,
    state_machine: &'a mut StateMachine,
    active_capture: &'a mut Option<ActiveDaemonCapture>,
    stop_requested: &'a Arc<AtomicBool>,
    alerts: &'a mut Vec<PlatformAlert>,
    capture_availability: &'a mut CaptureAvailability,
    failed_auto_start_target: &'a mut Option<crate::detect::rules::ActiveMeetingTarget>,
    cached_tcc: &'a mut Option<MacosTccReadiness>,
    #[cfg(test)]
    hooks: Option<&'a MacosTestHooks>,
}

#[cfg(target_os = "macos")]
fn apply_macos_prepared_reload(
    ctx: &mut MacosDaemonControlState<'_>,
    prepared: PreparedConfigReload,
    persist_to_disk: bool,
    meta: Option<&CommandMeta>,
) -> Result<ConfigApplyOutcome> {
    apply_macos_prepared_reload_with(ctx, prepared, persist_to_disk, meta, |ctx| {
        maybe_start_standby_capture(
            ctx.opts,
            ctx.blacklist,
            ctx.process_watcher.latest_snapshots(),
            ctx.state_machine,
            ctx.active_capture,
            ctx.cached_tcc,
            #[cfg(test)]
            ctx.hooks,
        )
    })
}

#[cfg(target_os = "macos")]
fn apply_macos_prepared_reload_with<F>(
    ctx: &mut MacosDaemonControlState<'_>,
    prepared: PreparedConfigReload,
    persist_to_disk: bool,
    meta: Option<&CommandMeta>,
    mut start_standby: F,
) -> Result<ConfigApplyOutcome>
where
    F: FnMut(&mut MacosDaemonControlState<'_>) -> Result<()>,
{
    if let Some(m) = meta
        && m.is_expired_or_cancelled(ctx.stop_requested)
    {
        bail!("config update cancelled or expired before commit");
    }

    let should_reconfigure_uploader = prepared.effects.uploader_changed
        || (!ctx.uploader.is_active() && prepared.next_effective.server_url.is_some());
    let next_uploader = if should_reconfigure_uploader {
        Some(
            build_uploader_for_config(&prepared.next_effective, &ctx.opts.data_dir)
                .context("failed to initialize uploader for updated config")?,
        )
    } else {
        None
    };

    let effects: ConfigReloadEffects = if persist_to_disk {
        ctx.opts
            .runtime_cfg
            .commit_live_patch(&ctx.opts.data_dir, prepared)
            .context("failed to persist config.json")?
    } else {
        ctx.opts.runtime_cfg.apply_prepared_in_memory(prepared)
    };
    ctx.opts.config_revision = ctx.opts.config_revision.wrapping_add(1);

    let mut warnings = Vec::new();

    if let Some(up) = next_uploader
        && let Err(err) = ctx.uploader.reconfigure(up)
    {
        let detail = format!("{err:#}");
        eprintln!("daemon: warning: config committed, but failed to reconfigure uploader: {detail}");
        warnings.push(ConfigApplyWarning {
            kind: ConfigApplyWarningKind::UploaderReconfigureFailed,
            detail,
        });
    }

    if effects.blacklist_changed {
        *ctx.blacklist = ctx.opts.runtime_cfg.persisted.to_blacklist_config(
            &ctx.opts.extra_exclude_apps,
            ctx.opts.no_default_blacklist,
        );
        if let Some(ref mut cap) = *ctx.active_capture {
            let next_excluded = ctx
                .blacklist
                .excluded_audio_object_ids(ctx.process_watcher.latest_snapshots());
            cap.set_desired_exclusions(next_excluded, Instant::now());
        }
    }

    if effects.detector_changed || effects.blacklist_changed {
        let dur = Duration::from_secs_f64(ctx.opts.runtime_cfg.effective.end_grace_secs);
        let next_detector_cfg = ctx
            .opts
            .runtime_cfg
            .effective
            .to_detector_config(dur, ctx.blacklist);
        ctx.opts.detector_config = next_detector_cfg.clone();
        ctx.meeting_detector.update_config(next_detector_cfg);
    }

    let in_auto_recording = matches!(
        ctx.state_machine.state(),
        RecorderState::Recording | RecorderState::RecoveringTap
    ) && ctx
        .active_capture
        .as_ref()
        .is_some_and(|cap| !cap.manual_recording);
    if !ctx.opts.runtime_cfg.effective.auto_detect && !in_auto_recording {
        ctx.meeting_detector.reset();
        *ctx.failed_auto_start_target = None;
    }

    let needs_standby_sync = effects.standby_changed
        || (ctx.opts.runtime_cfg.effective.auto_detect
            && ctx.opts.runtime_cfg.effective.preroll_secs > 0
            && ctx.state_machine.state() == RecorderState::Idle
            && ctx.active_capture.is_none());

    let snapshot = ctx.opts.runtime_cfg.snapshot_with_blacklist_overrides(
        &ctx.opts.extra_exclude_apps,
        ctx.opts.no_default_blacklist,
    );

    if needs_standby_sync {
        match ctx.state_machine.state() {
            RecorderState::StandbyPreRoll => {
                if let Some(cap) = ctx.active_capture.take() {
                    let _ = cap.stop_and_seal(ctx.state_machine);
                }
                if let Err(err) = start_standby(ctx) {
                    if crate::capture::mic::is_no_input_device_error(&err)
                        || *ctx.capture_availability == CaptureAvailability::NoInputDevice
                    {
                        record_capture_start_failure(
                            ctx.alerts,
                            ctx.capture_availability,
                            &err,
                            "Standby Pre-Roll Unavailable",
                        );
                    }
                    let detail = format!("{err:#}");
                    eprintln!(
                        "daemon: warning: config committed, but failed to restart standby pre-roll capture: {detail}"
                    );
                    warnings.push(ConfigApplyWarning {
                        kind: ConfigApplyWarningKind::StandbyPreRollRestartFailed,
                        detail,
                    });
                } else if ctx.active_capture.is_some() {
                    record_capture_ready_and_reconcile_auto_start(
                        ctx.alerts,
                        ctx.capture_availability,
                        ctx.opts.runtime_cfg.effective.auto_detect,
                        ctx.state_machine.state(),
                        ctx.meeting_detector,
                        ctx.failed_auto_start_target,
                    );
                }
            }
            RecorderState::Idle => {
                if let Err(err) = start_standby(ctx) {
                    if crate::capture::mic::is_no_input_device_error(&err)
                        || *ctx.capture_availability == CaptureAvailability::NoInputDevice
                    {
                        record_capture_start_failure(
                            ctx.alerts,
                            ctx.capture_availability,
                            &err,
                            "Standby Pre-Roll Unavailable",
                        );
                    }
                    let detail = format!("{err:#}");
                    eprintln!(
                        "daemon: warning: config committed, but failed to start standby pre-roll capture: {detail}"
                    );
                    warnings.push(ConfigApplyWarning {
                        kind: ConfigApplyWarningKind::StandbyPreRollStartFailed,
                        detail,
                    });
                } else if ctx.active_capture.is_some() {
                    record_capture_ready_and_reconcile_auto_start(
                        ctx.alerts,
                        ctx.capture_availability,
                        ctx.opts.runtime_cfg.effective.auto_detect,
                        ctx.state_machine.state(),
                        ctx.meeting_detector,
                        ctx.failed_auto_start_target,
                    );
                }
            }
            RecorderState::Recording | RecorderState::RecoveringTap | RecorderState::Sealing => {}
        }
    }

    if ctx.opts.runtime_cfg.effective.auto_detect
        && ctx.opts.runtime_cfg.effective.preroll_secs == 0
        && ctx.state_machine.state() == RecorderState::Idle
        && ctx.active_capture.is_none()
    {
        refresh_cached_macos_tcc(
            ctx.cached_tcc,
            ctx.process_watcher.latest_snapshots().len(),
            #[cfg(test)]
            ctx.hooks,
        );
        if macos_auto_capture_ready(
            ctx.cached_tcc,
            #[cfg(test)]
            ctx.hooks,
        ) {
            match probe_macos_default_input_with_hooks(
                #[cfg(test)]
                ctx.hooks,
            ) {
                Ok(()) => {
                    record_input_endpoint_detected_and_reconcile_auto_start(
                        ctx.alerts,
                        ctx.capture_availability,
                        ctx.opts.runtime_cfg.effective.auto_detect,
                        ctx.state_machine.state(),
                        ctx.meeting_detector,
                        ctx.failed_auto_start_target,
                    );
                }
                Err(err) => {
                    let detail = format!("{err:#}");
                    record_capture_start_failure(
                        ctx.alerts,
                        ctx.capture_availability,
                        &err,
                        "Standby Pre-Roll Unavailable",
                    );
                    warnings.push(ConfigApplyWarning {
                        kind: ConfigApplyWarningKind::StandbyPreRollStartFailed,
                        detail,
                    });
                }
            }
        }
    }

    Ok(ConfigApplyOutcome { snapshot, warnings })
}

#[cfg(target_os = "macos")]
fn handle_macos_control_request(
    req: ControlRequest,
    ctx: &mut MacosDaemonControlState<'_>,
    ipc_meta: Option<&ControlRequestMeta>,
) -> ControlResponse {
    if ctx.stop_requested.load(Ordering::Acquire) && cli::is_mutating_control_request(&req) {
        return ControlResponse::err("daemon is shutting down");
    }

    match req {
        ControlRequest::Status => {
            let summary = ctx.outbox.summary().unwrap_or_default();
            let uploader_status = ctx.uploader.status_snapshot();
            let latest_upload = uploader_status.recent_uploads.first();
            let (active_app, dur_sec) = match ctx.active_capture.as_ref() {
                Some(cap)
                    if matches!(
                        ctx.state_machine.state(),
                        RecorderState::Recording | RecorderState::RecoveringTap
                    ) =>
                {
                    (cap.active_meeting_app.clone(), cap.recording_duration_sec())
                }
                _ => (None, 0.0),
            };
            ControlResponse {
                ok: true,
                error: None,
                status: Some(RecorderStatus {
                    state: ctx.state_machine.state().to_string(),
                    active_meeting_app: active_app,
                    recording_duration_sec: dur_sec,
                    outbox_pending: summary.pending,
                    outbox_failed: summary.failed_permanent,
                    server_configured: ctx.opts.runtime_cfg.effective.server_url.is_some(),
                    active_upload: uploader_status.active_upload,
                    outbox_last_error: summary.last_error,
                    last_uploaded_session_id: latest_upload.map(|r| r.session_id.clone()),
                    last_uploaded_job_id: latest_upload.map(|r| r.job_id.clone()),
                }),
                blacklist: None,
                whitelist: None,
                config: None,
                session_client_id: None,
                message: None,
                warnings: Vec::new(),
            }
        }
        ControlRequest::Start { title_hint, tags } => {
            if matches!(
                ctx.state_machine.state(),
                RecorderState::Recording | RecorderState::RecoveringTap
            ) {
                return ControlResponse::err("recorder is already recording");
            }
            let effective_title = title_hint
                .map(|s| s.trim().to_owned())
                .filter(|s| !s.is_empty())
                .or_else(|| {
                    resolve_auto_title_hint(
                        ctx.opts,
                        ctx.process_watcher.latest_snapshots(),
                        None,
                        None,
                    )
                });
            let mut chunk_cfg = ChunkedSessionConfig::new(
                ctx.opts.data_dir.clone(),
                "unknown",
                ctx.opts.sample_rate,
                ctx.opts.runtime_cfg.effective.chunk_secs,
            );
            chunk_cfg.title_hint = effective_title.clone();
            chunk_cfg.tags = tags.clone();
            let sid = chunk_cfg.session_client_id.clone();
            ctx.opts.active_recording_title = effective_title;
            ctx.opts.active_recording_tags = tags;

            if ctx.state_machine.state() == RecorderState::StandbyPreRoll
                && let Some(ref mut cap) = *ctx.active_capture
            {
                let promote_res = cap
                    .mixer_handle
                    .promote_to_chunked_cancellable(chunk_cfg, Arc::clone(ctx.stop_requested));
                refresh_cached_macos_tcc(
                    ctx.cached_tcc,
                    ctx.process_watcher.latest_snapshots().len(),
                    #[cfg(test)]
                    ctx.hooks,
                );
                match promote_res {
                    Ok(Some(_flushed)) => {
                        let _ = ctx.state_machine.promote_to_recording();
                        cap.session_client_id = Some(sid.clone());
                        cap.active_meeting_app = Some("manual".to_owned());
                        cap.manual_recording = true;
                        *ctx.failed_auto_start_target = None;
                        record_capture_ready(ctx.alerts, ctx.capture_availability);
                        return ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: None,
                            whitelist: None,
                            config: None,
                            session_client_id: Some(sid),
                            message: Some("promoted standby pre-roll to recording".to_owned()),
                            warnings: Vec::new(),
                        };
                    }
                    Ok(None) => return ControlResponse::err("start cancelled during shutdown"),
                    Err(err) => {
                        record_capture_start_failure(
                            ctx.alerts,
                            ctx.capture_availability,
                            &err,
                            "Recording Start Failed",
                        );
                        return ControlResponse::err(format!("failed to promote: {err:#}"));
                    }
                }
            }

            let excluded = ctx
                .blacklist
                .excluded_audio_object_ids(ctx.process_watcher.latest_snapshots());
            let start_res = start_macos_capture_with_hooks(
                ctx.opts,
                excluded,
                Some(chunk_cfg),
                Some("manual".to_owned()),
                true,
                #[cfg(test)]
                ctx.hooks,
            );
            refresh_cached_macos_tcc(
                ctx.cached_tcc,
                ctx.process_watcher.latest_snapshots().len(),
                #[cfg(test)]
                ctx.hooks,
            );
            match start_res {
                Ok(cap) => {
                    let _ = ctx.state_machine.start_recording();
                    *ctx.active_capture = Some(cap);
                    *ctx.failed_auto_start_target = None;
                    record_capture_ready(ctx.alerts, ctx.capture_availability);
                    clear_alert(ctx.alerts, PlatformAlertKind::MacosTapAllZeroWarning);
                    ControlResponse {
                        ok: true,
                        error: None,
                        status: None,
                        blacklist: None,
                        whitelist: None,
                        config: None,
                        session_client_id: Some(sid),
                        message: Some("manual recording started".to_owned()),
                        warnings: Vec::new(),
                    }
                }
                Err(err) => {
                    record_capture_start_failure(
                        ctx.alerts,
                        ctx.capture_availability,
                        &err,
                        "Capture Start Failed",
                    );
                    ControlResponse::err(format!("failed to start capture: {err:#}"))
                }
            }
        }
        ControlRequest::Stop => {
            if !matches!(
                ctx.state_machine.state(),
                RecorderState::Recording | RecorderState::RecoveringTap
            ) {
                return ControlResponse::err("recorder is not currently recording");
            }
            let Some(cap) = ctx.active_capture.take() else {
                return ControlResponse::err("no active capture handle");
            };
            let sid = cap.session_client_id.clone();
            match cap.stop_and_queue_seal(ctx.state_machine, ctx.sealer) {
                Ok((stats, enqueued_background)) => {
                    *ctx.failed_auto_start_target = None;
                    if !ctx.opts.runtime_cfg.effective.auto_detect {
                        ctx.meeting_detector.reset();
                    }
                    if !enqueued_background {
                        ctx.uploader.trigger();
                    }
                    if let Err(err) = maybe_start_standby_capture(
                        ctx.opts,
                        ctx.blacklist,
                        ctx.process_watcher.latest_snapshots(),
                        ctx.state_machine,
                        ctx.active_capture,
                        ctx.cached_tcc,
                        #[cfg(test)]
                        ctx.hooks,
                    ) {
                        eprintln!(
                            "daemon: warning: failed to re-enter standby pre-roll after stop: {err:#}"
                        );
                    }
                    let sealed_id = stats
                        .sealed_session
                        .as_ref()
                        .map(|s| s.session_client_id.clone())
                        .or(sid);
                    let message = if enqueued_background {
                        format!(
                            "sealing recording in background ({} frames)",
                            stats.frames_written
                        )
                    } else {
                        format!("sealed recording ({} frames)", stats.frames_written)
                    };
                    ControlResponse {
                        ok: true,
                        error: None,
                        status: None,
                        blacklist: None,
                        whitelist: None,
                        config: None,
                        session_client_id: sealed_id,
                        message: Some(message),
                        warnings: Vec::new(),
                    }
                }
                Err(err) => ControlResponse::err(format!("failed to seal recording: {err:#}")),
            }
        }
        ControlRequest::FocusSettings => {
            if let Some(ref cb) = ctx.opts.focus_window_callback {
                cb();
                ControlResponse {
                    ok: true,
                    error: None,
                    status: None,
                    blacklist: None,
                    whitelist: None,
                    config: None,
                    session_client_id: None,
                    message: Some("focused existing heard-desktop window".to_owned()),
                    warnings: Vec::new(),
                }
            } else {
                ControlResponse::err("headless heard-recorder daemon has no GUI window")
            }
        }
        ControlRequest::RetryFailedOutbox => match ctx.outbox.reset_failed_permanent() {
            Ok(reset_count) => {
                if reset_count > 0 {
                    let _ = ctx.uploader.try_trigger_with_options(true);
                }
                ControlResponse {
                    ok: true,
                    error: None,
                    status: None,
                    blacklist: None,
                    whitelist: None,
                    config: None,
                    session_client_id: None,
                    message: Some(format!("requeued {reset_count} failed outbox entries")),
                    warnings: Vec::new(),
                }
            }
            Err(err) => ControlResponse::err(format!("failed to requeue outbox entries: {err:#}")),
        },
        ControlRequest::UpdateSessionMetadata {
            session_client_id,
            title_hint,
            tags,
        } => {
            let res = update_macos_session_metadata(ctx, session_client_id, title_hint, tags);
            match res {
                Ok(outcome) => ControlResponse {
                    ok: true,
                    error: None,
                    status: None,
                    blacklist: None,
                    whitelist: None,
                    config: None,
                    session_client_id: Some(outcome.session_client_id),
                    message: Some("session metadata updated".to_owned()),
                    warnings: Vec::new(),
                },
                Err(err) => ControlResponse::err(format!("{err:#}")),
            }
        }
        ControlRequest::BlacklistGet => ControlResponse {
            ok: true,
            error: None,
            status: None,
            blacklist: Some(
                ctx.opts
                    .runtime_cfg
                    .persisted
                    .blacklist_snapshot_with_overrides(
                        &ctx.opts.extra_exclude_apps,
                        ctx.opts.no_default_blacklist,
                    ),
            ),
            whitelist: None,
            config: None,
            session_client_id: None,
            message: None,
            warnings: Vec::new(),
        },
        ControlRequest::BlacklistSet {
            apps,
            use_default_blacklist,
            disabled_builtin_apps,
        } => {
            let resp = commit_blacklist_control_mutation(
                ctx.opts,
                ctx.blacklist,
                ctx.meeting_detector,
                ctx.stop_requested,
                ipc_meta,
                |disk_cfg| {
                    if let Some(ref disabled) = disabled_builtin_apps {
                        disk_cfg.disabled_builtin_blacklist =
                            validate_builtin_blacklist_keys(disabled)?;
                    }
                    disk_cfg.custom_blacklist = apps.clone();
                    if let Some(use_def) = use_default_blacklist {
                        disk_cfg.use_default_blacklist = use_def;
                    }
                    Ok(())
                },
            );
            if resp.ok
                && let Some(ref mut cap) = *ctx.active_capture
            {
                let next_excluded = ctx
                    .blacklist
                    .excluded_audio_object_ids(ctx.process_watcher.latest_snapshots());
                cap.set_desired_exclusions(next_excluded, Instant::now());
            }
            resp
        }
        ControlRequest::BlacklistPatch(delta) => {
            let resp = commit_blacklist_control_mutation(
                ctx.opts,
                ctx.blacklist,
                ctx.meeting_detector,
                ctx.stop_requested,
                ipc_meta,
                |disk_cfg| disk_cfg.apply_blacklist_delta(&delta),
            );
            if resp.ok
                && let Some(ref mut cap) = *ctx.active_capture
            {
                let next_excluded = ctx
                    .blacklist
                    .excluded_audio_object_ids(ctx.process_watcher.latest_snapshots());
                cap.set_desired_exclusions(next_excluded, Instant::now());
            }
            resp
        }
        ControlRequest::WhitelistGet => ControlResponse {
            ok: true,
            error: None,
            status: None,
            blacklist: None,
            whitelist: Some(ctx.opts.runtime_cfg.persisted.whitelist_snapshot()),
            config: None,
            session_client_id: None,
            message: None,
            warnings: Vec::new(),
        },
        ControlRequest::WhitelistSet {
            apps,
            use_builtin_meeting_apps,
            disabled_builtin_apps,
            whitelist_trigger_hold_secs,
        } => commit_whitelist_control_mutation(
            ctx.opts,
            ctx.blacklist,
            ctx.meeting_detector,
            ctx.stop_requested,
            ipc_meta,
            |disk_cfg| {
                if let Some(ref disabled) = disabled_builtin_apps {
                    disk_cfg.disabled_builtin_meeting_apps =
                        validate_builtin_meeting_keys(disabled)?;
                }
                disk_cfg.meeting_whitelist = apps.clone();
                if let Some(use_builtin) = use_builtin_meeting_apps {
                    disk_cfg.use_builtin_meeting_apps = use_builtin;
                }
                if let Some(hold) = whitelist_trigger_hold_secs {
                    disk_cfg.whitelist_trigger_hold_secs = hold;
                }
                Ok(())
            },
        ),
        ControlRequest::WhitelistPatch(delta) => commit_whitelist_control_mutation(
            ctx.opts,
            ctx.blacklist,
            ctx.meeting_detector,
            ctx.stop_requested,
            ipc_meta,
            |disk_cfg| disk_cfg.apply_whitelist_delta(&delta),
        ),
        ControlRequest::ConfigGet => ControlResponse {
            ok: true,
            error: None,
            status: None,
            blacklist: None,
            whitelist: None,
            config: Some(ctx.opts.runtime_cfg.snapshot_with_blacklist_overrides(
                &ctx.opts.extra_exclude_apps,
                ctx.opts.no_default_blacklist,
            )),
            session_client_id: None,
            message: None,
            warnings: Vec::new(),
        },
        ControlRequest::ConfigSet(patch) => {
            if ipc_meta.is_some_and(ControlRequestMeta::is_expired_or_cancelled) {
                return ControlResponse::err("config update timed out or client disconnected");
            }
            let lock_deadline = ipc_meta
                .map(|m| m.deadline)
                .unwrap_or_else(|| Instant::now() + Duration::from_secs(5));
            let cancelled_flag = ipc_meta.map(|m| m.cancelled.as_ref());
            let _lock = match ConfigDirLock::acquire_cancellable(
                &ctx.opts.data_dir,
                lock_deadline,
                ctx.stop_requested,
                cancelled_flag,
            ) {
                Ok(l) => l,
                Err(err) => {
                    return ControlResponse::err(format!("failed to lock config dir: {err:#}"));
                }
            };
            if ipc_meta.is_some_and(ControlRequestMeta::is_expired_or_cancelled) {
                return ControlResponse::err("config update timed out or client disconnected");
            }
            let prepared = match ctx.opts.runtime_cfg.prepare_live_patch(
                &ctx.opts.data_dir,
                &patch,
                &ctx.opts.extra_exclude_apps,
                ctx.opts.no_default_blacklist,
            ) {
                Ok(prepared) => prepared,
                Err(err) => {
                    return ControlResponse::err(format!("failed to update config: {err:#}"));
                }
            };
            if ipc_meta.is_some_and(ControlRequestMeta::is_expired_or_cancelled) {
                return ControlResponse::err("config update timed out or client disconnected");
            }
            match apply_macos_prepared_reload(ctx, prepared, true, None) {
                Ok(outcome) => {
                    let warnings = outcome
                        .warnings
                        .iter()
                        .map(ConfigApplyWarning::summary)
                        .collect();
                    ControlResponse {
                        ok: true,
                        error: None,
                        status: None,
                        blacklist: None,
                        whitelist: None,
                        config: Some(outcome.snapshot),
                        session_client_id: None,
                        message: Some(cli::CONFIG_UPDATED_MESSAGE.to_owned()),
                        warnings,
                    }
                }
                Err(err) => {
                    let snapshot = ctx.opts.runtime_cfg.snapshot_with_blacklist_overrides(
                        &ctx.opts.extra_exclude_apps,
                        ctx.opts.no_default_blacklist,
                    );
                    ControlResponse {
                        ok: false,
                        error: Some(format!("{err:#}")),
                        status: None,
                        blacklist: None,
                        whitelist: None,
                        config: Some(snapshot),
                        session_client_id: None,
                        message: None,
                        warnings: Vec::new(),
                    }
                }
            }
        }
    }
}

#[cfg(target_os = "macos")]
fn dispatch_macos_runtime_command(
    cmd: RuntimeCommand,
    ctx: &mut MacosDaemonControlState<'_>,
    cached_outbox: &mut crate::outbox::OutboxSummary,
    last_outbox_refresh: &mut Instant,
) -> bool {
    match cmd {
        RuntimeCommand::Start {
            title_hint,
            tags,
            meta,
            reply,
        } => {
            if meta.is_expired_or_cancelled(ctx.stop_requested) {
                let _ = reply.send(Err(anyhow::anyhow!("start request expired or cancelled")));
                return false;
            }
            let resp = handle_macos_control_request(
                ControlRequest::Start { title_hint, tags },
                ctx,
                None,
            );
            let res = if resp.ok {
                Ok(resp.session_client_id.unwrap_or_default())
            } else {
                Err(anyhow::anyhow!(
                    resp.error.unwrap_or_else(|| "start failed".to_owned())
                ))
            };
            let _ = reply.send(res);
            false
        }
        RuntimeCommand::Stop { meta, reply } => {
            if meta.is_expired_or_cancelled(ctx.stop_requested) {
                let _ = reply.send(Err(anyhow::anyhow!("stop request expired or cancelled")));
                return false;
            }
            let resp = handle_macos_control_request(ControlRequest::Stop, ctx, None);
            *cached_outbox = ctx.outbox.summary().unwrap_or_default();
            *last_outbox_refresh = Instant::now();
            let res = if resp.ok {
                Ok(resp.session_client_id)
            } else {
                Err(anyhow::anyhow!(
                    resp.error.unwrap_or_else(|| "stop failed".to_owned())
                ))
            };
            let _ = reply.send(res);
            false
        }
        RuntimeCommand::ReloadConfig { meta, reply } => {
            if meta.is_expired_or_cancelled(ctx.stop_requested) {
                let _ = reply.send(Err(anyhow::anyhow!("reload_config expired or cancelled")));
                return false;
            }
            let res = (|| {
                let _lock = ConfigDirLock::acquire_cancellable(
                    &ctx.opts.data_dir,
                    meta.deadline,
                    ctx.stop_requested,
                    Some(&meta.cancelled),
                )?;
                if meta.is_expired_or_cancelled(ctx.stop_requested) {
                    bail!("reload_config expired or cancelled while waiting for lock");
                }
                let prepared = ctx.opts.runtime_cfg.prepare_disk_reload(
                    &ctx.opts.data_dir,
                    &ctx.opts.extra_exclude_apps,
                    ctx.opts.no_default_blacklist,
                )?;
                apply_macos_prepared_reload(ctx, prepared, false, Some(&meta))
            })();
            let _ = reply.send(res);
            false
        }
        RuntimeCommand::ApplySettingsDelta { delta, meta, reply } => {
            if meta.is_expired_or_cancelled(ctx.stop_requested) {
                let _ = reply.send(Err(anyhow::anyhow!(
                    "settings update expired or cancelled"
                )));
                return false;
            }
            let res = (|| {
                let _lock = ConfigDirLock::acquire_cancellable(
                    &ctx.opts.data_dir,
                    meta.deadline,
                    ctx.stop_requested,
                    Some(&meta.cancelled),
                )?;
                if meta.is_expired_or_cancelled(ctx.stop_requested) {
                    bail!("settings update expired or cancelled while waiting for lock");
                }
                let prepared = ctx.opts.runtime_cfg.prepare_settings_delta(
                    &ctx.opts.data_dir,
                    &delta,
                    &ctx.opts.extra_exclude_apps,
                    ctx.opts.no_default_blacklist,
                )?;
                apply_macos_prepared_reload(ctx, prepared, true, Some(&meta))
            })();
            let _ = reply.send(res);
            false
        }
        RuntimeCommand::SetAutoDetect {
            enabled,
            meta,
            reply,
        } => {
            if meta.is_expired_or_cancelled(ctx.stop_requested) {
                let _ = reply.send(Err(anyhow::anyhow!(
                    "set_auto_detect expired or cancelled"
                )));
                return false;
            }
            let res = (|| {
                let _lock = ConfigDirLock::acquire_cancellable(
                    &ctx.opts.data_dir,
                    meta.deadline,
                    ctx.stop_requested,
                    Some(&meta.cancelled),
                )?;
                if meta.is_expired_or_cancelled(ctx.stop_requested) {
                    bail!("set_auto_detect expired or cancelled while waiting for lock");
                }
                let patch = ConfigPatch {
                    auto_detect: Some(enabled),
                    ..ConfigPatch::default()
                };
                let prepared = ctx.opts.runtime_cfg.prepare_live_patch(
                    &ctx.opts.data_dir,
                    &patch,
                    &ctx.opts.extra_exclude_apps,
                    ctx.opts.no_default_blacklist,
                )?;
                apply_macos_prepared_reload(ctx, prepared, true, Some(&meta))
            })();
            let _ = reply.send(res);
            false
        }
        RuntimeCommand::FlushOutbox {
            ignore_backoff,
            meta,
            reply,
        } => {
            if meta.is_expired_or_cancelled(ctx.stop_requested) {
                let _ = reply.send(Err(anyhow::anyhow!("flush_outbox expired or cancelled")));
                return false;
            }
            let res = if let Some(trigger_seq) =
                ctx.uploader.try_trigger_with_options(ignore_backoff)
            {
                Ok(trigger_seq)
            } else if ctx.opts.runtime_cfg.effective.server_url.is_some() {
                Err(anyhow::anyhow!(
                    "background uploader worker is unavailable; restart recorder or retry saving server settings"
                ))
            } else {
                Err(anyhow::anyhow!(
                    "server_url is not configured; configure a server before flushing outbox"
                ))
            };
            *cached_outbox = ctx.outbox.summary().unwrap_or_default();
            *last_outbox_refresh = Instant::now();
            let _ = reply.send(res);
            false
        }
        RuntimeCommand::RetryFailedOutbox { meta, reply } => {
            if meta.is_expired_or_cancelled(ctx.stop_requested) {
                let _ = reply.send(Err(anyhow::anyhow!(
                    "retry_failed_outbox expired or cancelled"
                )));
                return false;
            }
            let res = (|| {
                let reset_count = ctx.outbox.reset_failed_permanent()?;
                let trigger_seq = if reset_count > 0 {
                    ctx.uploader.try_trigger_with_options(true)
                } else {
                    None
                };
                Ok(RetryFailedOutboxOutcome {
                    reset_count,
                    trigger_seq,
                })
            })();
            *cached_outbox = ctx.outbox.summary().unwrap_or_default();
            *last_outbox_refresh = Instant::now();
            let _ = reply.send(res);
            false
        }
        RuntimeCommand::UpdateSessionMetadata {
            session_client_id,
            title_hint,
            tags,
            meta,
            reply,
        } => {
            if meta.is_expired_or_cancelled(ctx.stop_requested) {
                let _ = reply.send(Err(anyhow::anyhow!(
                    "update_session_metadata expired or cancelled"
                )));
                return false;
            }
            let res = update_macos_session_metadata(ctx, session_client_id, title_hint, tags);
            let _ = reply.send(res);
            false
        }
        RuntimeCommand::MarkSummaryNotified { session_id } => {
            ctx.uploader.mark_summary_notified(session_id);
            false
        }
        RuntimeCommand::MarkEchoTipNotified { session_id } => {
            ctx.uploader.mark_echo_tip_notified(session_id);
            false
        }
        RuntimeCommand::RefreshTcc { meta, reply } => {
            if !meta.is_expired_or_cancelled(ctx.stop_requested) {
                let was_ready = macos_auto_capture_ready(
                    ctx.cached_tcc,
                    #[cfg(test)]
                    ctx.hooks,
                );
                let count = ctx.process_watcher.latest_snapshots().len();
                if ctx.cached_tcc.is_some() {
                    refresh_cached_macos_tcc(
                        ctx.cached_tcc,
                        count,
                        #[cfg(test)]
                        ctx.hooks,
                    );
                } else {
                    *ctx.cached_tcc = probe_macos_tcc_with_hooks(
                        count,
                        #[cfg(test)]
                        ctx.hooks,
                    );
                }
                let now_ready = macos_auto_capture_ready(
                    ctx.cached_tcc,
                    #[cfg(test)]
                    ctx.hooks,
                );
                if !was_ready && now_ready {
                    handle_macos_tcc_ready_transition(
                        ctx.opts,
                        ctx.blacklist,
                        ctx.process_watcher.latest_snapshots(),
                        ctx.state_machine,
                        ctx.active_capture,
                        ctx.cached_tcc,
                        ctx.meeting_detector,
                        ctx.alerts,
                        ctx.capture_availability,
                        ctx.failed_auto_start_target,
                        #[cfg(test)]
                        ctx.hooks,
                    );
                }
                let _ = reply.send(ctx.cached_tcc.clone());
            }
            false
        }
        RuntimeCommand::RetryCapture { meta, reply } => {
            if meta.is_expired_or_cancelled(ctx.stop_requested) {
                let _ = reply.send(Err(anyhow::anyhow!("retry_capture expired or cancelled")));
                return false;
            }
            let was_ready = macos_auto_capture_ready(
                ctx.cached_tcc,
                #[cfg(test)]
                ctx.hooks,
            );
            let count = ctx.process_watcher.latest_snapshots().len();
            if ctx.cached_tcc.is_some() {
                refresh_cached_macos_tcc(
                    ctx.cached_tcc,
                    count,
                    #[cfg(test)]
                    ctx.hooks,
                );
            }
            let now_ready = macos_auto_capture_ready(
                ctx.cached_tcc,
                #[cfg(test)]
                ctx.hooks,
            );
            if !was_ready
                && now_ready
                && ctx.opts.runtime_cfg.effective.auto_detect
                && ctx.state_machine.state() == RecorderState::Idle
            {
                ctx.meeting_detector.reset();
            }
            let res = if let Some(ref cap) = *ctx.active_capture {
                if cap.mixer_handle.is_finished() {
                    Err(anyhow::anyhow!("active capture mixer is no longer running"))
                } else {
                    record_capture_ready_and_reconcile_auto_start(
                        ctx.alerts,
                        ctx.capture_availability,
                        ctx.opts.runtime_cfg.effective.auto_detect,
                        ctx.state_machine.state(),
                        ctx.meeting_detector,
                        ctx.failed_auto_start_target,
                    );
                    Ok(RetryCaptureOutcome::CaptureReady)
                }
            } else if !now_ready {
                Err(anyhow::anyhow!(
                    "macOS recording permission is not ready yet; allow microphone access in System Settings"
                ))
            } else if ctx.opts.runtime_cfg.effective.auto_detect
                && ctx.opts.runtime_cfg.effective.preroll_secs > 0
            {
                match maybe_start_standby_capture(
                    ctx.opts,
                    ctx.blacklist,
                    ctx.process_watcher.latest_snapshots(),
                    ctx.state_machine,
                    ctx.active_capture,
                    ctx.cached_tcc,
                    #[cfg(test)]
                    ctx.hooks,
                ) {
                    Ok(()) => {
                        if ctx
                            .active_capture
                            .as_ref()
                            .is_some_and(|cap| !cap.mixer_handle.is_finished())
                        {
                            record_capture_ready_and_reconcile_auto_start(
                                ctx.alerts,
                                ctx.capture_availability,
                                ctx.opts.runtime_cfg.effective.auto_detect,
                                ctx.state_machine.state(),
                                ctx.meeting_detector,
                                ctx.failed_auto_start_target,
                            );
                            Ok(RetryCaptureOutcome::CaptureReady)
                        } else {
                            Err(anyhow::anyhow!(
                                "standby capture did not establish an active microphone stream"
                            ))
                        }
                    }
                    Err(err) => {
                        record_capture_start_failure(
                            ctx.alerts,
                            ctx.capture_availability,
                            &err,
                            "Standby Pre-Roll Unavailable",
                        );
                        Err(err)
                    }
                }
            } else {
                match probe_macos_default_input_with_hooks(
                    #[cfg(test)]
                    ctx.hooks,
                ) {
                    Ok(()) => {
                        record_input_endpoint_detected_and_reconcile_auto_start(
                            ctx.alerts,
                            ctx.capture_availability,
                            ctx.opts.runtime_cfg.effective.auto_detect,
                            ctx.state_machine.state(),
                            ctx.meeting_detector,
                            ctx.failed_auto_start_target,
                        );
                        Ok(RetryCaptureOutcome::InputDeviceDetected)
                    }
                    Err(err) => {
                        record_capture_start_failure(
                            ctx.alerts,
                            ctx.capture_availability,
                            &err,
                            "Capture Start Failed",
                        );
                        Err(err)
                    }
                }
            };
            let _ = reply.send(res);
            false
        }
        RuntimeCommand::ResolveProbeToken {
            target_url,
            meta,
            reply,
        } => {
            if !meta.is_expired_or_cancelled(ctx.stop_requested) {
                let tok = resolve_probe_token_for_url(ctx.opts, &target_url);
                let _ = reply.send(tok);
            }
            false
        }
        RuntimeCommand::DismissAlerts => {
            ctx.alerts.clear();
            false
        }
        RuntimeCommand::Shutdown => {
            ctx.stop_requested.store(true, Ordering::SeqCst);
            true
        }
    }
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn commit_blacklist_control_mutation<F>(
    opts: &mut DaemonOptions,
    blacklist: &mut BlacklistConfig,
    meeting_detector: &mut MeetingDetector,
    stop_requested: &AtomicBool,
    ipc_meta: Option<&ControlRequestMeta>,
    mutate: F,
) -> ControlResponse
where
    F: FnOnce(&mut RecorderConfig) -> Result<()>,
{
    if ipc_meta.is_some_and(ControlRequestMeta::is_expired_or_cancelled) {
        return ControlResponse::err("blacklist update timed out or client disconnected");
    }
    let lock_deadline = ipc_meta
        .map(|m| m.deadline)
        .unwrap_or_else(|| Instant::now() + Duration::from_secs(5));
    let cancelled_flag = ipc_meta.map(|m| m.cancelled.as_ref());
    let _lock = match ConfigDirLock::acquire_cancellable(
        &opts.data_dir,
        lock_deadline,
        stop_requested,
        cancelled_flag,
    ) {
        Ok(l) => l,
        Err(err) => {
            return ControlResponse::err(format!("failed to lock config dir: {err:#}"));
        }
    };
    if ipc_meta.is_some_and(ControlRequestMeta::is_expired_or_cancelled) {
        return ControlResponse::err("blacklist update timed out or client disconnected");
    }
    let mut disk_cfg = match RecorderConfig::load(&opts.data_dir) {
        Ok(cfg) => cfg,
        Err(err) => {
            return ControlResponse::err(format!(
                "failed to reload config.json before blacklist update: {err:#}"
            ));
        }
    };
    if let Err(err) = mutate(&mut disk_cfg) {
        return ControlResponse::err(format!("invalid blacklist config: {err:#}"));
    }
    disk_cfg.normalize();
    if let Err(err) = disk_cfg.validate() {
        return ControlResponse::err(format!("invalid blacklist config: {err:#}"));
    }
    let mut next_effective = opts.runtime_cfg.effective.clone();
    next_effective.use_default_blacklist = disk_cfg.use_default_blacklist;
    next_effective.disabled_builtin_blacklist = disk_cfg.disabled_builtin_blacklist.clone();
    next_effective.custom_blacklist = disk_cfg.custom_blacklist.clone();
    if let Err(err) = validate_combined_config_ipc_bounds(
        &next_effective,
        &opts.extra_exclude_apps,
        opts.no_default_blacklist,
    ) {
        return ControlResponse::err(format!("{err:#}"));
    }
    if let Err(err) = validate_combined_config_ipc_bounds(
        &disk_cfg,
        &opts.extra_exclude_apps,
        opts.no_default_blacklist,
    ) {
        return ControlResponse::err(format!("{err:#}"));
    }
    let snap = disk_cfg
        .blacklist_snapshot_with_overrides(&opts.extra_exclude_apps, opts.no_default_blacklist);
    if ipc_meta.is_some_and(ControlRequestMeta::is_expired_or_cancelled) {
        return ControlResponse::err("blacklist update timed out or client disconnected");
    }
    if let Err(err) = disk_cfg.save(&opts.data_dir) {
        return ControlResponse::err(format!("failed to persist config.json: {err:#}"));
    }
    opts.runtime_cfg.sync_blacklist(&disk_cfg);
    opts.config_revision = opts.config_revision.wrapping_add(1);
    *blacklist = opts
        .runtime_cfg
        .persisted
        .to_blacklist_config(&opts.extra_exclude_apps, opts.no_default_blacklist);
    let dur = Duration::from_secs_f64(opts.runtime_cfg.effective.end_grace_secs);
    let next_detector_cfg = opts
        .runtime_cfg
        .effective
        .to_detector_config(dur, blacklist);
    opts.detector_config = next_detector_cfg.clone();
    meeting_detector.update_config(next_detector_cfg);
    ControlResponse {
        ok: true,
        error: None,
        status: None,
        blacklist: Some(snap),
        whitelist: None,
        config: None,
        session_client_id: None,
        message: Some("blacklist updated".to_owned()),
        warnings: Vec::new(),
    }
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn commit_whitelist_control_mutation<F>(
    opts: &mut DaemonOptions,
    blacklist: &BlacklistConfig,
    meeting_detector: &mut MeetingDetector,
    stop_requested: &AtomicBool,
    ipc_meta: Option<&ControlRequestMeta>,
    mutate: F,
) -> ControlResponse
where
    F: FnOnce(&mut RecorderConfig) -> Result<()>,
{
    if ipc_meta.is_some_and(ControlRequestMeta::is_expired_or_cancelled) {
        return ControlResponse::err("whitelist update timed out or client disconnected");
    }
    let lock_deadline = ipc_meta
        .map(|m| m.deadline)
        .unwrap_or_else(|| Instant::now() + Duration::from_secs(5));
    let cancelled_flag = ipc_meta.map(|m| m.cancelled.as_ref());
    let _lock = match ConfigDirLock::acquire_cancellable(
        &opts.data_dir,
        lock_deadline,
        stop_requested,
        cancelled_flag,
    ) {
        Ok(l) => l,
        Err(err) => {
            return ControlResponse::err(format!("failed to lock config dir: {err:#}"));
        }
    };
    if ipc_meta.is_some_and(ControlRequestMeta::is_expired_or_cancelled) {
        return ControlResponse::err("whitelist update timed out or client disconnected");
    }
    let mut disk_cfg = match RecorderConfig::load(&opts.data_dir) {
        Ok(cfg) => cfg,
        Err(err) => {
            return ControlResponse::err(format!(
                "failed to reload config.json before whitelist update: {err:#}"
            ));
        }
    };
    if let Err(err) = mutate(&mut disk_cfg) {
        return ControlResponse::err(format!("invalid whitelist config: {err:#}"));
    }
    disk_cfg.normalize();
    if let Err(err) = disk_cfg.validate() {
        return ControlResponse::err(format!("invalid whitelist config: {err:#}"));
    }
    let mut next_effective = opts.runtime_cfg.effective.clone();
    next_effective.use_builtin_meeting_apps = disk_cfg.use_builtin_meeting_apps;
    next_effective.disabled_builtin_meeting_apps = disk_cfg.disabled_builtin_meeting_apps.clone();
    next_effective.meeting_whitelist = disk_cfg.meeting_whitelist.clone();
    next_effective.whitelist_trigger_hold_secs = disk_cfg.whitelist_trigger_hold_secs;
    if let Err(err) = validate_combined_config_ipc_bounds(
        &next_effective,
        &opts.extra_exclude_apps,
        opts.no_default_blacklist,
    ) {
        return ControlResponse::err(format!("{err:#}"));
    }
    if let Err(err) = validate_combined_config_ipc_bounds(
        &disk_cfg,
        &opts.extra_exclude_apps,
        opts.no_default_blacklist,
    ) {
        return ControlResponse::err(format!("{err:#}"));
    }
    let snap = disk_cfg.whitelist_snapshot();
    if ipc_meta.is_some_and(ControlRequestMeta::is_expired_or_cancelled) {
        return ControlResponse::err("whitelist update timed out or client disconnected");
    }
    if let Err(err) = disk_cfg.save(&opts.data_dir) {
        return ControlResponse::err(format!("failed to persist config.json: {err:#}"));
    }
    opts.runtime_cfg.sync_whitelist(&disk_cfg);
    opts.config_revision = opts.config_revision.wrapping_add(1);
    let dur = Duration::from_secs_f64(opts.runtime_cfg.effective.end_grace_secs);
    let next_detector_cfg = opts
        .runtime_cfg
        .effective
        .to_detector_config(dur, blacklist);
    opts.detector_config = next_detector_cfg.clone();
    meeting_detector.update_config(next_detector_cfg);
    ControlResponse {
        ok: true,
        error: None,
        status: None,
        blacklist: None,
        whitelist: Some(snap),
        config: None,
        session_client_id: None,
        message: Some("whitelist updated".to_owned()),
        warnings: Vec::new(),
    }
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn resolve_probe_token_for_url(opts: &DaemonOptions, target_url: &str) -> Option<String> {
    let target_key = normalized_server_url_key(target_url);
    let matches_key = |url: Option<&str>| {
        url.map(normalized_server_url_key)
            .is_some_and(|k| k == target_key)
    };
    let clean_tok = |tok: &Option<String>| {
        tok.as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
    };

    if matches_key(opts.runtime_cfg.effective.server_url.as_deref())
        && let Some(tok) = clean_tok(&opts.runtime_cfg.effective.auth_token)
    {
        return Some(tok);
    }
    if matches_key(opts.runtime_cfg.persisted.server_url.as_deref())
        && let Some(tok) = clean_tok(&opts.runtime_cfg.persisted.auth_token)
    {
        return Some(tok);
    }
    if let Ok(disk_cfg) = RecorderConfig::load(&opts.data_dir)
        && matches_key(disk_cfg.server_url.as_deref())
        && let Some(tok) = clean_tok(&disk_cfg.auth_token)
    {
        return Some(tok);
    }
    crate::cli::discover_loopback_auth_token(target_url, &opts.data_dir)
}

#[cfg(target_os = "macos")]
fn update_macos_session_metadata(
    ctx: &mut MacosDaemonControlState<'_>,
    session_client_id: Option<String>,
    title_hint: Option<String>,
    tags: Option<Vec<String>>,
) -> Result<SessionMetadataUpdateOutcome> {
    let is_recording = matches!(
        ctx.state_machine.state(),
        RecorderState::Recording | RecorderState::RecoveringTap
    );
    if is_recording
        && let Some(ref cap) = *ctx.active_capture
        && let Some(ref active_sid) = cap.session_client_id
        && session_client_id
            .as_deref()
            .is_none_or(|target| target == active_sid)
        && cap
            .mixer_handle
            .update_session_metadata(title_hint.clone(), tags.clone())?
    {
        if let Some(ref t) = title_hint {
            let trimmed = t.trim().to_owned();
            ctx.opts.active_recording_title = (!trimmed.is_empty()).then_some(trimmed);
        }
        if let Some(ref tl) = tags {
            ctx.opts.active_recording_tags = tl
                .iter()
                .map(|s| s.trim().to_owned())
                .filter(|s| !s.is_empty())
                .collect();
        }
        return Ok(SessionMetadataUpdateOutcome {
            target: SessionMetadataUpdateTarget::ActiveRecording,
            session_client_id: active_sid.clone(),
            server_session_id: None,
        });
    }
    let outcome = apply_non_recording_session_metadata_update(
        session_client_id.as_deref(),
        title_hint,
        tags,
        ctx.outbox,
        ctx.sealer,
        ctx.uploader,
    )?;
    ctx.uploader.refresh_recent_uploads();
    Ok(outcome)
}

#[cfg(target_os = "macos")]
#[allow(clippy::too_many_arguments)]
fn build_macos_status_snapshot(
    opts: &DaemonOptions,
    state_machine: &StateMachine,
    active_capture: &Option<ActiveDaemonCapture>,
    outbox: &Outbox,
    outbox_summary: &crate::outbox::OutboxSummary,
    uploader_status: &UploaderStatusSnapshot,
    sealer_pending: usize,
    sealer: Option<&SealingHandle>,
    audio_snapshots: &[crate::detect::AudioProcessSnapshot],
    blacklist: &BlacklistConfig,
    ipc_endpoint: &str,
    ipc_listening: bool,
    alerts: &[PlatformAlert],
    capture_availability: CaptureAvailability,
    macos_tcc: &Option<MacosTccReadiness>,
    loopback_token_discovered: bool,
) -> RuntimeStatusSnapshot {
    let audio_process_count = audio_snapshots.len();
    let active_audio_apps =
        build_active_audio_apps_snapshot(audio_snapshots, &opts.detector_config, blacklist);
    let (active_app, dur_sec, active_session_id) = match active_capture.as_ref() {
        Some(cap)
            if matches!(
                state_machine.state(),
                RecorderState::Recording | RecorderState::RecoveringTap
            ) =>
        {
            (
                cap.active_meeting_app.clone(),
                cap.recording_duration_sec(),
                cap.session_client_id.clone(),
            )
        }
        _ => (None, 0.0, None),
    };
    let mut tcc = macos_tcc.clone();
    if let Some(ref mut info) = tcc {
        info.audio_process_count = audio_process_count;
    }
    let explicit_or_persisted_token =
        auth_token_is_configured(opts.runtime_cfg.effective.auth_token.as_deref());
    let effective_loopback_discovered = !explicit_or_persisted_token && loopback_token_discovered;
    let recent_session = sealer.and_then(|s| {
        resolve_recent_session_ref(
            opts,
            active_session_id.as_deref(),
            active_app.as_deref(),
            outbox,
            s,
            &uploader_status.recent_uploads,
        )
    });
    let outbox_last_error = outbox_summary.last_error.clone().or_else(|| {
        if outbox_summary.pending > 0 || outbox_summary.failed_permanent > 0 {
            uploader_status
                .last_flush
                .as_ref()
                .and_then(|f| f.last_error_kind.clone())
        } else {
            None
        }
    });
    RuntimeStatusSnapshot {
        state: state_machine.state().to_string(),
        active_meeting_app: active_app,
        recording_duration_sec: dur_sec,
        outbox_pending: outbox_summary.pending,
        outbox_failed: outbox_summary.failed_permanent,
        outbox_flushing: uploader_status.flushing,
        active_upload: uploader_status.active_upload.clone(),
        outbox_last_error,
        last_outbox_flush: uploader_status.last_flush.clone(),
        recent_uploads: uploader_status.recent_uploads.clone(),
        recent_session,
        config_revision: opts.config_revision,
        server_configured: opts.runtime_cfg.effective.server_url.is_some(),
        server_url: opts.runtime_cfg.effective.server_url.clone(),
        server_url_override_active: opts.runtime_cfg.server_url_override_active,
        auth_token_configured: explicit_or_persisted_token || effective_loopback_discovered,
        loopback_token_discovered: effective_loopback_discovered,
        auth_token_override_active: opts.runtime_cfg.auth_token_override_active,
        auth_token_revision: opts.runtime_cfg.auth_token_revision,
        auto_detect: opts.runtime_cfg.effective.auto_detect,
        data_dir: opts.data_dir.clone(),
        ipc_endpoint: ipc_endpoint.to_owned(),
        ipc_listening,
        active_session_id,
        background_sealing_count: sealer_pending,
        audio_process_count,
        drift_compensation: opts.drift_compensation,
        watchdog_stall_timeout_secs: opts.watchdog_config.stall_timeout.as_secs_f64(),
        watchdog_zero_timeout_secs: opts.watchdog_config.zero_timeout.as_secs_f64(),
        watchdog_debounce_secs: opts.watchdog_config.debounce_duration.as_secs_f64(),
        windows_loopback_mode: None,
        windows_excluded_pid: None,
        alerts: alerts.to_vec(),
        capture_availability,
        macos_tcc: tcc,
        active_audio_apps,
    }
}

#[cfg(target_os = "macos")]
fn run_macos_daemon_loop(
    startup: RuntimeStartupArgs,
    stop_requested: Arc<AtomicBool>,
    cmd_rx: mpsc::Receiver<RuntimeCommand>,
    shared: Option<Arc<RuntimeShared>>,
    ready_tx: Option<mpsc::SyncSender<Result<()>>>,
    #[cfg(test)] hooks: Option<MacosTestHooks>,
) -> Result<()> {
    use crate::detect::macos_procs::MacosAudioProcessWatcher;
    use crate::detect::rules::{MeetingDetector, MeetingEvent};
    use cli::ControlServer;

    let mut ready_tx = ready_tx;
    let init_res: Result<_> = (|| {
        if stop_requested.load(Ordering::Acquire) {
            bail!("startup cancelled by termination signal");
        }
        // Acquire exclusive control lock and bind ControlServer BEFORE running crash recovery
        // so duplicate daemon launches fail fast without racing on staging/outbox files.
        let control_server = ControlServer::bind(&startup.data_dir)?;
        let recovery = recover_incomplete_sessions(&startup.data_dir)?;
        log_recovery_report(&recovery);

        let runtime_cfg = {
            let _lock = ConfigDirLock::acquire_cancellable(
                &startup.data_dir,
                Instant::now() + Duration::from_secs(3600),
                &stop_requested,
                None,
            )?;
            let runtime = ResolvedRuntimeArgs::from_cli(
                Some(startup.data_dir.clone()),
                startup.server_url,
                startup.auth_token,
                false,
            )?;
            DaemonRuntimeConfig::from_runtime(&runtime, startup.overrides)?
        };
        if stop_requested.load(Ordering::Acquire) {
            bail!("startup cancelled by termination signal");
        }
        let end_grace_period =
            validate_positive_duration("end_grace_secs", runtime_cfg.effective.end_grace_secs)?;
        let blacklist = runtime_cfg
            .persisted
            .to_blacklist_config(&startup.extra_exclude_apps, startup.no_default_blacklist);
        let detector_config = runtime_cfg
            .effective
            .to_detector_config(end_grace_period, &blacklist);
        let opts = DaemonOptions {
            data_dir: startup.data_dir,
            sample_rate: startup.sample_rate,
            drift_compensation: startup.drift_compensation,
            watchdog_config: startup.watchdog_config,
            extra_exclude_apps: startup.extra_exclude_apps,
            no_default_blacklist: startup.no_default_blacklist,
            detector_config,
            runtime_cfg,
            config_revision: 1,
            focus_window_callback: startup.focus_window_callback,
            active_recording_title: None,
            active_recording_tags: Vec::new(),
        };

        let outbox = Outbox::new(opts.data_dir.clone());

        let initial_uploader =
            build_uploader_for_config(&opts.runtime_cfg.effective, &opts.data_dir)?;
        let uploader = UploaderHandle::spawn(opts.data_dir.clone(), initial_uploader)?;
        let sealer = SealingHandle::spawn(opts.data_dir.clone(), uploader.trigger_sender())?;
        if !recovery.recovered.is_empty() {
            uploader.trigger();
        }

        let process_watcher = MacosAudioProcessWatcher::start(DEFAULT_HAL_DEBOUNCE)
            .context("failed to start CoreAudio process watcher")?;
        let meeting_detector = MeetingDetector::new(opts.detector_config.clone());
        let state_machine = StateMachine::new();
        Ok((
            control_server,
            opts,
            outbox,
            blacklist,
            uploader,
            sealer,
            process_watcher,
            meeting_detector,
            state_machine,
        ))
    })();

    let (
        control_server,
        mut opts,
        outbox,
        mut blacklist,
        mut uploader,
        sealer,
        mut process_watcher,
        mut meeting_detector,
        mut state_machine,
    ) = match init_res {
        Ok(state) => state,
        Err(err) => {
            if let Some(tx) = ready_tx.take() {
                let _ = tx.send(Err(anyhow::anyhow!("{err:#}")));
            }
            return Err(err);
        }
    };

    let mut active_capture: Option<ActiveDaemonCapture> = None;
    let mut alerts: Vec<PlatformAlert> = Vec::new();
    let mut capture_availability = CaptureAvailability::Ready;
    let mut failed_auto_start_target: Option<crate::detect::rules::ActiveMeetingTarget> = None;
    let ipc_endpoint = control_server.socket_path().display().to_string();

    let mut cached_tcc = if shared.is_some() {
        probe_macos_tcc_with_hooks(
            process_watcher.latest_snapshots().len(),
            #[cfg(test)]
            hooks.as_ref(),
        )
    } else {
        None
    };

    if let Err(err) = maybe_start_standby_capture(
        &opts,
        &blacklist,
        process_watcher.latest_snapshots(),
        &mut state_machine,
        &mut active_capture,
        &mut cached_tcc,
        #[cfg(test)]
        hooks.as_ref(),
    ) {
        eprintln!(
            "daemon: warning: failed to start standby pre-roll capture: {err:#}; continuing in idle state"
        );
        record_capture_start_failure(
            &mut alerts,
            &mut capture_availability,
            &err,
            "Standby Pre-Roll Unavailable",
        );
    } else if opts.runtime_cfg.effective.auto_detect
        && opts.runtime_cfg.effective.preroll_secs == 0
        && state_machine.state() == RecorderState::Idle
        && active_capture.is_none()
        && macos_auto_capture_ready(
            &cached_tcc,
            #[cfg(test)]
            hooks.as_ref(),
        )
        && let Err(err) = probe_macos_default_input_with_hooks(
            #[cfg(test)]
            hooks.as_ref(),
        )
    {
        record_capture_start_failure(
            &mut alerts,
            &mut capture_availability,
            &err,
            "Standby Pre-Roll Unavailable",
        );
    }

    let mut cached_outbox = if shared.is_some() {
        outbox.summary().unwrap_or_default()
    } else {
        Default::default()
    };
    let mut cached_loopback_token_discovered = is_loopback_token_discovered(&opts);
    let mut last_tcc_auto_ready = macos_auto_capture_ready(
        &cached_tcc,
        #[cfg(test)]
        hooks.as_ref(),
    );
    let mut last_tcc_poll = Instant::now();
    let mut last_outbox_refresh = Instant::now();
    let mut last_snapshot_publish = Instant::now();
    let mut last_sealing_count = sealer.pending_count();
    let mut last_uploader_state_version = uploader.state_version();
    let mut last_config_stamp = read_config_file_stamp(&opts.data_dir);
    sync_upload_alerts(&mut alerts, &cached_outbox, None);

    if let Some(ref sh) = shared {
        let uploader_status = uploader.status_snapshot();
        sh.publish(build_macos_status_snapshot(
            &opts,
            &state_machine,
            &active_capture,
            &outbox,
            &cached_outbox,
            &uploader_status,
            sealer.pending_count(),
            Some(&sealer),
            process_watcher.latest_snapshots(),
            &blacklist,
            &ipc_endpoint,
            true,
            &alerts,
            capture_availability,
            &cached_tcc,
            cached_loopback_token_discovered,
        ));
    }
    if let Some(tx) = ready_tx.take() {
        let _ = tx.send(Ok(()));
    }

    eprintln!(
        "daemon started: data_dir={} socket={} state={} auto_detect={} chunk_secs={} server_configured={}",
        opts.data_dir.display(),
        control_server.socket_path().display(),
        state_machine.state(),
        opts.runtime_cfg.effective.auto_detect,
        opts.runtime_cfg.effective.chunk_secs,
        opts.runtime_cfg.effective.server_url.is_some(),
    );

    while !stop_requested.load(Ordering::Acquire) {
        let now = Instant::now();
        let mut force_publish = false;

        match process_watcher.poll_changes(now) {
            Ok(Some(snapshots)) => {
                if let Some(ref mut cap) = active_capture {
                    let next_excluded = blacklist.excluded_audio_object_ids(snapshots);
                    cap.set_desired_exclusions(next_excluded, now);
                }
                force_publish = true;
            }
            Ok(None) => {}
            Err(err) => {
                eprintln!("daemon: warning: failed to refresh audio processes: {err:#}");
            }
        }

        while let Ok(cmd) = cmd_rx.try_recv() {
            force_publish = true;
            let mut ctx = MacosDaemonControlState {
                opts: &mut opts,
                outbox: &outbox,
                blacklist: &mut blacklist,
                uploader: &mut uploader,
                sealer: &sealer,
                process_watcher: &process_watcher,
                meeting_detector: &mut meeting_detector,
                state_machine: &mut state_machine,
                active_capture: &mut active_capture,
                stop_requested: &stop_requested,
                alerts: &mut alerts,
                capture_availability: &mut capture_availability,
                failed_auto_start_target: &mut failed_auto_start_target,
                cached_tcc: &mut cached_tcc,
                #[cfg(test)]
                hooks: hooks.as_ref(),
            };
            if dispatch_macos_runtime_command(
                cmd,
                &mut ctx,
                &mut cached_outbox,
                &mut last_outbox_refresh,
            ) {
                break;
            }
            last_tcc_auto_ready = macos_auto_capture_ready(
                &cached_tcc,
                #[cfg(test)]
                hooks.as_ref(),
            );
        }

        if stop_requested.load(Ordering::Acquire) {
            break;
        }

        let mut handled_poll_once = false;
        control_server.poll_once_with_meta(|req, meta| {
            handled_poll_once = true;
            force_publish = true;
            let mut ctx = MacosDaemonControlState {
                opts: &mut opts,
                outbox: &outbox,
                blacklist: &mut blacklist,
                uploader: &mut uploader,
                sealer: &sealer,
                process_watcher: &process_watcher,
                meeting_detector: &mut meeting_detector,
                state_machine: &mut state_machine,
                active_capture: &mut active_capture,
                stop_requested: &stop_requested,
                alerts: &mut alerts,
                capture_availability: &mut capture_availability,
                failed_auto_start_target: &mut failed_auto_start_target,
                cached_tcc: &mut cached_tcc,
                #[cfg(test)]
                hooks: hooks.as_ref(),
            };
            handle_macos_control_request(req, &mut ctx, Some(&meta))
        });
        if handled_poll_once {
            last_tcc_auto_ready = macos_auto_capture_ready(
                &cached_tcc,
                #[cfg(test)]
                hooks.as_ref(),
            );
        }

        // Passively poll macOS microphone TCC readiness (zero-prompt authorizationStatus read)
        // when not yet ready so granting permission in System Settings auto-recovers both desktop
        // and headless daemon without manual Recheck or restart.
        if !last_tcc_auto_ready && now.saturating_duration_since(last_tcc_poll) >= OUTBOX_REFRESH_INTERVAL
        {
            last_tcc_poll = now;
            let prev_tcc = cached_tcc.clone();
            refresh_cached_macos_tcc(
                &mut cached_tcc,
                process_watcher.latest_snapshots().len(),
                #[cfg(test)]
                hooks.as_ref(),
            );
            let now_ready = macos_auto_capture_ready(
                &cached_tcc,
                #[cfg(test)]
                hooks.as_ref(),
            );
            if now_ready {
                last_tcc_auto_ready = true;
                handle_macos_tcc_ready_transition(
                    &opts,
                    &blacklist,
                    process_watcher.latest_snapshots(),
                    &mut state_machine,
                    &mut active_capture,
                    &mut cached_tcc,
                    &mut meeting_detector,
                    &mut alerts,
                    &mut capture_availability,
                    &mut failed_auto_start_target,
                    #[cfg(test)]
                    hooks.as_ref(),
                );
                force_publish = true;
            } else if cached_tcc != prev_tcc {
                force_publish = true;
            }
        }

        let defer_standby_eval = state_machine.state() == RecorderState::StandbyPreRoll
            && process_watcher.has_pending_change();
        let active_is_auto_recording = active_capture
            .as_ref()
            .is_some_and(|cap| !cap.manual_recording);
        let tcc_blocks_auto_eval =
            state_machine.state() == RecorderState::Idle && !last_tcc_auto_ready;
        if tcc_blocks_auto_eval {
            meeting_detector.reset();
        } else if should_evaluate_meeting_detector(
            opts.runtime_cfg.effective.auto_detect,
            state_machine.state(),
            active_is_auto_recording,
            defer_standby_eval,
        ) {
            let hfp_active = active_capture
                .as_ref()
                .map(|c| f64::from(c.latest_nominal_rate_hz) <= HFP_NOMINAL_RATE_THRESHOLD_HZ)
                .unwrap_or_else(default_output_is_hfp);
            let eval =
                meeting_detector.evaluate(now, process_watcher.latest_snapshots(), hfp_active);
            match eval.event {
                Some(ref ev @ MeetingEvent::MeetingStarted { .. })
                    if opts.runtime_cfg.effective.auto_detect =>
                {
                    let app_label = ev.source_app_label();
                    let (target_bundle, app_name_hint) = match ev {
                        MeetingEvent::MeetingStarted {
                            bundle_id,
                            app_name,
                            ..
                        } => (Some(bundle_id.as_str()), Some(app_name.as_str())),
                        _ => (None, None),
                    };
                    let auto_title = resolve_auto_title_hint(
                        &opts,
                        process_watcher.latest_snapshots(),
                        target_bundle,
                        app_name_hint,
                    );
                    let mut chunk_cfg = ChunkedSessionConfig::new(
                        opts.data_dir.clone(),
                        &app_label,
                        opts.sample_rate,
                        opts.runtime_cfg.effective.chunk_secs,
                    );
                    chunk_cfg.title_hint = auto_title.clone();
                    opts.active_recording_title = auto_title;
                    opts.active_recording_tags.clear();
                    let sid = chunk_cfg.session_client_id.clone();
                    if state_machine.state() == RecorderState::StandbyPreRoll
                        && let Some(ref mut cap) = active_capture
                    {
                        let promote_res = cap
                            .mixer_handle
                            .promote_to_chunked_cancellable(chunk_cfg, Arc::clone(&stop_requested));
                        refresh_cached_macos_tcc(
                            &mut cached_tcc,
                            process_watcher.latest_snapshots().len(),
                            #[cfg(test)]
                            hooks.as_ref(),
                        );
                        match promote_res {
                            Ok(Some(flushed)) => {
                                let _ = state_machine.promote_to_recording();
                                cap.session_client_id = Some(sid.clone());
                                cap.active_meeting_app = Some(app_label.clone());
                                cap.manual_recording = false;
                                failed_auto_start_target = None;
                                record_capture_ready(&mut alerts, &mut capture_availability);
                                force_publish = true;
                                eprintln!(
                                    "daemon: auto-detect promoted standby -> recording (app={app_label}, session={sid}, preroll_frames={flushed})"
                                );
                            }
                            Ok(None) => {}
                            Err(err) => {
                                eprintln!(
                                    "daemon: failed to promote standby pre-roll for {app_label}: {err:#}"
                                );
                                if crate::capture::mic::is_no_input_device_error(&err) {
                                    failed_auto_start_target = ev.active_target();
                                }
                                record_capture_start_failure(
                                    &mut alerts,
                                    &mut capture_availability,
                                    &err,
                                    "Auto-Record Promotion Failed",
                                );
                                force_publish = true;
                            }
                        }
                    } else if state_machine.state() == RecorderState::Idle {
                        refresh_cached_macos_tcc(
                            &mut cached_tcc,
                            process_watcher.latest_snapshots().len(),
                            #[cfg(test)]
                            hooks.as_ref(),
                        );
                        if !macos_auto_capture_ready(
                            &cached_tcc,
                            #[cfg(test)]
                            hooks.as_ref(),
                        ) {
                            // ADR §3.2 rule 6: gate automatic capture trigger on macOS recording
                            // permission readiness and reset the edge-triggered detector so an
                            // active meeting is captured once permission is granted.
                            last_tcc_auto_ready = false;
                            meeting_detector.reset();
                            force_publish = true;
                        } else {
                            let excluded = blacklist
                                .excluded_audio_object_ids(process_watcher.latest_snapshots());
                            let start_res = start_macos_capture_with_hooks(
                                &opts,
                                excluded,
                                Some(chunk_cfg),
                                Some(app_label.clone()),
                                false,
                                #[cfg(test)]
                                hooks.as_ref(),
                            );
                            refresh_cached_macos_tcc(
                                &mut cached_tcc,
                                process_watcher.latest_snapshots().len(),
                                #[cfg(test)]
                                hooks.as_ref(),
                            );
                            match start_res {
                                Ok(cap) => {
                                    let _ = state_machine.start_recording();
                                    active_capture = Some(cap);
                                    failed_auto_start_target = None;
                                    record_capture_ready(&mut alerts, &mut capture_availability);
                                    force_publish = true;
                                    eprintln!(
                                        "daemon: auto-detect started recording (app={app_label}, session={sid})"
                                    );
                                }
                                Err(err) => {
                                    eprintln!(
                                        "daemon: failed to start auto-detected recording: {err:#}"
                                    );
                                    if crate::capture::mic::is_no_input_device_error(&err) {
                                        failed_auto_start_target = ev.active_target();
                                    }
                                    record_capture_start_failure(
                                        &mut alerts,
                                        &mut capture_availability,
                                        &err,
                                        "Auto-Record Failed",
                                    );
                                    force_publish = true;
                                }
                            }
                        }
                    }
                }
                Some(MeetingEvent::MeetingStarted { .. }) => {}
                Some(MeetingEvent::MeetingEnded { app_id, .. }) => {
                    failed_auto_start_target = None;
                    let should_auto_stop = active_capture
                        .as_ref()
                        .is_some_and(|cap| !cap.manual_recording)
                        && matches!(
                            state_machine.state(),
                            RecorderState::Recording | RecorderState::RecoveringTap
                        );
                    if should_auto_stop && let Some(cap) = active_capture.take() {
                        match cap.stop_and_queue_seal(&mut state_machine, &sealer) {
                            Ok((stats, enqueued_background)) => {
                                eprintln!(
                                    "daemon: auto-detect {} meeting (app={app_id}, frames={})",
                                    if enqueued_background {
                                        "queued background seal for"
                                    } else {
                                        "sealed"
                                    },
                                    stats.frames_written
                                );
                                if !opts.runtime_cfg.effective.auto_detect {
                                    meeting_detector.reset();
                                }
                                if !enqueued_background {
                                    uploader.trigger();
                                }
                                if let Err(err) = maybe_start_standby_capture(
                                    &opts,
                                    &blacklist,
                                    process_watcher.latest_snapshots(),
                                    &mut state_machine,
                                    &mut active_capture,
                                    &mut cached_tcc,
                                    #[cfg(test)]
                                    hooks.as_ref(),
                                ) {
                                    eprintln!(
                                        "daemon: warning: failed to re-enter standby pre-roll: {err:#}"
                                    );
                                }
                                if shared.is_some() {
                                    cached_outbox = outbox.summary().unwrap_or_default();
                                    last_outbox_refresh = Instant::now();
                                }
                                force_publish = true;
                            }
                            Err(err) => {
                                eprintln!("daemon: failed to seal auto-detected meeting: {err:#}");
                            }
                        }
                    }
                }
                None => {}
            }
        }

        if let Some(ref mut cap) = active_capture {
            if cap.mixer_handle.is_finished() {
                if let Some(finished_cap) = active_capture.take() {
                    let sealed_for_upload =
                        match finished_cap.stop_and_queue_seal(&mut state_machine, &sealer) {
                            Ok((_, enqueued_background)) => !enqueued_background,
                            Err(err) => {
                                eprintln!("daemon: mixer exited unexpectedly: {err:#}");
                                false
                            }
                        };
                    if !opts.runtime_cfg.effective.auto_detect {
                        meeting_detector.reset();
                    }
                    if sealed_for_upload {
                        uploader.trigger();
                    }
                    if let Err(err) = maybe_start_standby_capture(
                        &opts,
                        &blacklist,
                        process_watcher.latest_snapshots(),
                        &mut state_machine,
                        &mut active_capture,
                        &mut cached_tcc,
                        #[cfg(test)]
                        hooks.as_ref(),
                    ) {
                        eprintln!(
                            "daemon: warning: failed to re-enter standby pre-roll after mixer exit: {err:#}"
                        );
                    }
                    if shared.is_some() {
                        cached_outbox = outbox.summary().unwrap_or_default();
                        last_outbox_refresh = Instant::now();
                    }
                    force_publish = true;
                }
            } else {
                let prev_alerts = alerts.clone();
                if let Err(err) = cap.tick(now, &mut state_machine, &stop_requested, &mut alerts) {
                    eprintln!("daemon: capture tick warning: {err:#}");
                }
                if alerts != prev_alerts {
                    force_publish = true;
                }
            }
        }

        // Only refresh UI outbox summary periodically when a desktop consumer is attached.
        if let Some(ref sh) = shared {
            let sealing_now = sealer.pending_count();
            let uploader_state_version = uploader.state_version();
            if sealing_now != last_sealing_count
                || uploader_state_version != last_uploader_state_version
            {
                last_sealing_count = sealing_now;
                last_uploader_state_version = uploader_state_version;
                cached_outbox = outbox.summary().unwrap_or_default();
                let up_snap = uploader.status_snapshot();
                sync_upload_alerts(&mut alerts, &cached_outbox, up_snap.last_flush.as_ref());
                last_outbox_refresh = now;
                force_publish = true;
            } else if now.saturating_duration_since(last_outbox_refresh) >= OUTBOX_REFRESH_INTERVAL
            {
                cached_outbox = outbox.summary().unwrap_or_default();
                let next_discovered = is_loopback_token_discovered(&opts);
                if next_discovered != cached_loopback_token_discovered {
                    cached_loopback_token_discovered = next_discovered;
                    force_publish = true;
                }
                let next_config_stamp = read_config_file_stamp(&opts.data_dir);
                if next_config_stamp != last_config_stamp
                    && let Ok(_lock) = ConfigDirLock::acquire_cancellable(
                        &opts.data_dir,
                        Instant::now() + Duration::from_millis(250),
                        &stop_requested,
                        None,
                    )
                    && let Ok(prepared) = opts.runtime_cfg.prepare_disk_reload(
                        &opts.data_dir,
                        &opts.extra_exclude_apps,
                        opts.no_default_blacklist,
                    )
                {
                    let loaded_stamp = read_config_file_stamp(&opts.data_dir);
                    let mut ctx = MacosDaemonControlState {
                        opts: &mut opts,
                        outbox: &outbox,
                        blacklist: &mut blacklist,
                        uploader: &mut uploader,
                        sealer: &sealer,
                        process_watcher: &process_watcher,
                        meeting_detector: &mut meeting_detector,
                        state_machine: &mut state_machine,
                        active_capture: &mut active_capture,
                        stop_requested: &stop_requested,
                        alerts: &mut alerts,
                        capture_availability: &mut capture_availability,
                        failed_auto_start_target: &mut failed_auto_start_target,
                        cached_tcc: &mut cached_tcc,
                        #[cfg(test)]
                        hooks: hooks.as_ref(),
                    };
                    if apply_macos_prepared_reload(&mut ctx, prepared, false, None).is_ok() {
                        last_config_stamp = loaded_stamp;
                        force_publish = true;
                    }
                }
                last_outbox_refresh = now;
            }

            let refresh_interval = if matches!(
                state_machine.state(),
                RecorderState::Recording | RecorderState::RecoveringTap
            ) {
                SNAPSHOT_RECORDING_REFRESH_INTERVAL
            } else {
                SNAPSHOT_IDLE_REFRESH_INTERVAL
            };
            if force_publish
                || now.saturating_duration_since(last_snapshot_publish) >= refresh_interval
            {
                let uploader_status = uploader.status_snapshot();
                sh.publish(build_macos_status_snapshot(
                    &opts,
                    &state_machine,
                    &active_capture,
                    &outbox,
                    &cached_outbox,
                    &uploader_status,
                    sealing_now,
                    Some(&sealer),
                    process_watcher.latest_snapshots(),
                    &blacklist,
                    &ipc_endpoint,
                    true,
                    &alerts,
                    capture_availability,
                    &cached_tcc,
                    cached_loopback_token_discovered,
                ));
                last_snapshot_publish = now;
            }
        }

        let tick_deadline = Instant::now() + Duration::from_millis(25);
        while !stop_requested.load(Ordering::Acquire) {
            let remaining = tick_deadline.saturating_duration_since(Instant::now());
            if remaining.is_zero() {
                break;
            }
            let slice = remaining.min(Duration::from_millis(15));
            let handled_ipc = control_server.poll_wait_cancellable_with_meta(
                slice,
                &stop_requested,
                |req, meta| {
                    let mut ctx = MacosDaemonControlState {
                        opts: &mut opts,
                        outbox: &outbox,
                        blacklist: &mut blacklist,
                        uploader: &mut uploader,
                        sealer: &sealer,
                        process_watcher: &process_watcher,
                        meeting_detector: &mut meeting_detector,
                        state_machine: &mut state_machine,
                        active_capture: &mut active_capture,
                        stop_requested: &stop_requested,
                        alerts: &mut alerts,
                        capture_availability: &mut capture_availability,
                        failed_auto_start_target: &mut failed_auto_start_target,
                        cached_tcc: &mut cached_tcc,
                        #[cfg(test)]
                        hooks: hooks.as_ref(),
                    };
                    handle_macos_control_request(req, &mut ctx, Some(&meta))
                },
            );
            if handled_ipc {
                last_tcc_auto_ready = macos_auto_capture_ready(
                    &cached_tcc,
                    #[cfg(test)]
                    hooks.as_ref(),
                );
                last_config_stamp = read_config_file_stamp(&opts.data_dir);
                cached_loopback_token_discovered = is_loopback_token_discovered(&opts);
                if let Some(ref sh) = shared {
                    let uploader_status = uploader.status_snapshot();
                    sh.publish(build_macos_status_snapshot(
                        &opts,
                        &state_machine,
                        &active_capture,
                        &outbox,
                        &cached_outbox,
                        &uploader_status,
                        sealer.pending_count(),
                        Some(&sealer),
                        process_watcher.latest_snapshots(),
                        &blacklist,
                        &ipc_endpoint,
                        true,
                        &alerts,
                        capture_availability,
                        &cached_tcc,
                        cached_loopback_token_discovered,
                    ));
                    last_snapshot_publish = Instant::now();
                }
                break;
            }
            if let Ok(cmd) = cmd_rx.try_recv() {
                let mut ctx = MacosDaemonControlState {
                    opts: &mut opts,
                    outbox: &outbox,
                    blacklist: &mut blacklist,
                    uploader: &mut uploader,
                    sealer: &sealer,
                    process_watcher: &process_watcher,
                    meeting_detector: &mut meeting_detector,
                    state_machine: &mut state_machine,
                    active_capture: &mut active_capture,
                    stop_requested: &stop_requested,
                    alerts: &mut alerts,
                    capture_availability: &mut capture_availability,
                    failed_auto_start_target: &mut failed_auto_start_target,
                    cached_tcc: &mut cached_tcc,
                    #[cfg(test)]
                    hooks: hooks.as_ref(),
                };
                let should_break = dispatch_macos_runtime_command(
                    cmd,
                    &mut ctx,
                    &mut cached_outbox,
                    &mut last_outbox_refresh,
                );
                last_tcc_auto_ready = macos_auto_capture_ready(
                    &cached_tcc,
                    #[cfg(test)]
                    hooks.as_ref(),
                );
                last_config_stamp = read_config_file_stamp(&opts.data_dir);
                cached_loopback_token_discovered = is_loopback_token_discovered(&opts);
                if let Some(ref sh) = shared {
                    let uploader_status = uploader.status_snapshot();
                    sh.publish(build_macos_status_snapshot(
                        &opts,
                        &state_machine,
                        &active_capture,
                        &outbox,
                        &cached_outbox,
                        &uploader_status,
                        sealer.pending_count(),
                        Some(&sealer),
                        process_watcher.latest_snapshots(),
                        &blacklist,
                        &ipc_endpoint,
                        true,
                        &alerts,
                        capture_availability,
                        &cached_tcc,
                        cached_loopback_token_discovered,
                    ));
                }
                if should_break {
                    break;
                }
                break;
            }
        }
    }

    if let Some(cap) = active_capture.take() {
        match cap.stop_and_queue_seal(&mut state_machine, &sealer) {
            Ok((stats, _)) => {
                eprintln!(
                    "daemon: shutdown finalized active session (frames={})",
                    stats.frames_written
                );
            }
            Err(err) => {
                eprintln!("daemon: warning: shutdown seal failed: {err:#}");
            }
        }
    }

    drop(process_watcher);
    drop(control_server);
    sealer.shutdown_and_join();
    let mut final_uploader_status = uploader.status_snapshot();
    uploader.shutdown_and_join_bounded(UPLOADER_SHUTDOWN_GRACE);
    final_uploader_status.flushing = false;

    if let Some(ref sh) = shared {
        sh.publish(build_macos_status_snapshot(
            &opts,
            &state_machine,
            &active_capture,
            &outbox,
            &outbox.summary().unwrap_or_default(),
            &final_uploader_status,
            0,
            None,
            &[],
            &blacklist,
            &ipc_endpoint,
            false,
            &alerts,
            capture_availability,
            &cached_tcc,
            cached_loopback_token_discovered,
        ));
    }

    eprintln!("daemon stopped cleanly");
    Ok(())
}

#[cfg(target_os = "windows")]
pub mod windows_runtime {
    use super::{
        CaptureAvailability, CommandMeta, ConfigApplyOutcome, ConfigApplyWarning,
        ConfigApplyWarningKind, DaemonOptions, OUTBOX_REFRESH_INTERVAL, PlatformAlert,
        PlatformAlertKind, RING_BUFFER_CAPACITY, RetryCaptureOutcome, RetryFailedOutboxOutcome,
        RuntimeCommand, RuntimeShared, RuntimeStartupArgs, RuntimeStatusSnapshot,
        SNAPSHOT_IDLE_REFRESH_INTERVAL, SNAPSHOT_RECORDING_REFRESH_INTERVAL, SealingHandle,
        SessionMetadataUpdateOutcome, SessionMetadataUpdateTarget, UPLOADER_SHUTDOWN_GRACE,
        UploaderHandle, UploaderStatusSnapshot, apply_non_recording_session_metadata_update,
        build_uploader_for_config, classify_capture_start_error, clear_alert,
        is_loopback_token_discovered, log_recovery_report, read_config_file_stamp,
        record_background_capture_failure, record_capture_ready,
        record_capture_ready_and_reconcile_auto_start, record_capture_start_failure,
        record_input_endpoint_detected_and_reconcile_auto_start, resolve_auto_title_hint,
        resolve_probe_token_for_url, resolve_recent_session_ref, should_evaluate_meeting_detector,
        sync_upload_alerts, upsert_alert, validate_positive_duration,
    };
    use crate::capture::mic::is_no_input_device_error;
    use crate::capture::windows_fallback::{
        EXTREME_CONFLICT_WARNING_GUIDANCE, FallbackConfig, FallbackDecision, FallbackObservation,
        WindowsLoopbackFallbackMachine, WindowsLoopbackMode, select_process_loopback_excluded_pid,
    };
    use crate::capture::windows_wasapi::{
        WindowsLoopbackCapture, WindowsLoopbackConfig, WindowsMicCapture,
        probe_default_input_device,
    };
    use crate::capture::{TrackMetrics, create_ring_buffer};
    use crate::chunker::{ChunkedSessionConfig, recover_incomplete_sessions};
    use crate::cli::{
        self, ConfigDirLock, ConfigPatch, ConfigReloadEffects, ControlRequest,
        ControlRequestMeta, ControlResponse, ControlServer, DaemonRuntimeConfig,
        PreparedConfigReload, RecorderStatus, ResolvedRuntimeArgs, validate_builtin_blacklist_keys,
        validate_builtin_meeting_keys,
    };
    use crate::detect::DEFAULT_HAL_DEBOUNCE;
    use crate::detect::rules::{
        BlacklistConfig, MeetingDetector, MeetingEvent, build_active_audio_apps_snapshot,
    };
    use crate::detect::windows_procs::{WindowsAudioProcessWatcher, WindowsAudioSessionSummary};
    use crate::mixer::{self, AudioMixerHandle, MixerConfig};
    use crate::outbox::Outbox;
    use crate::state::{RecorderState, StateMachine};
    use anyhow::{Context, Result, bail};
    use std::path::PathBuf;
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::sync::{Arc, mpsc};
    use std::time::{Duration, Instant};

    pub enum WindowsMixerStart {
        Standby { preroll_secs: u32 },
        SingleFile(PathBuf),
        Chunked(ChunkedSessionConfig),
    }

    const STREAM_REBUILD_RETRY_INTERVAL: Duration = Duration::from_millis(1_500);

    struct LoopbackRebuildSpec<'a> {
        mode: WindowsLoopbackMode,
        target_endpoint: Option<String>,
        excluded_pid: u32,
        reason: &'a str,
    }

    pub struct ActiveWindowsCapture {
        pub mic_capture: Option<WindowsMicCapture>,
        pub loopback_capture: Option<WindowsLoopbackCapture>,
        pub mixer_handle: AudioMixerHandle,
        pub capture_armed: Arc<AtomicBool>,
        pub loopback_metrics: Arc<TrackMetrics>,
        pub mic_metrics: Arc<TrackMetrics>,
        pub fallback_machine: WindowsLoopbackFallbackMachine,
        pub applied_excluded_pid: u32,
        pub applied_mic_endpoint_id: Option<String>,
        pub applied_render_endpoint_id: Option<String>,
        next_loopback_retry_at: Option<Instant>,
        next_mic_retry_at: Option<Instant>,
        pub session_client_id: Option<String>,
        pub active_meeting_app: Option<String>,
        pub manual_recording: bool,
        target_sample_rate: u32,
    }

    impl ActiveWindowsCapture {
        pub fn start(
            target_sample_rate: u32,
            mixer_start: WindowsMixerStart,
            summary: &WindowsAudioSessionSummary,
            blacklist: &BlacklistConfig,
            fallback_cfg: FallbackConfig,
            active_meeting_app: Option<String>,
            manual_recording: bool,
        ) -> Result<Self> {
            let (mic_tx, mic_rx) = create_ring_buffer(RING_BUFFER_CAPACITY);
            let (sys_tx, sys_rx) = create_ring_buffer(RING_BUFFER_CAPACITY);
            let capture_armed = Arc::new(AtomicBool::new(false));
            let mic_metrics = Arc::new(TrackMetrics::new());

            let preferred_mic_endpoint = summary.active_meeting_capture_device_id.clone();
            let mic_capture = WindowsMicCapture::start_with_shared(
                mic_tx,
                Arc::clone(&capture_armed),
                preferred_mic_endpoint.clone(),
                Arc::clone(&mic_metrics),
            )
            .context("failed to start Windows raw WASAPI microphone capture")?;

            let loopback_metrics = Arc::new(TrackMetrics::new());
            let preferred_mode = if summary.communications_app_active {
                WindowsLoopbackMode::DeviceLoopback
            } else {
                WindowsLoopbackMode::ProcessLoopback
            };
            let excluded_pid = select_process_loopback_excluded_pid(
                &summary.snapshots,
                blacklist,
                std::process::id(),
            );
            let preferred_render_endpoint = summary.active_meeting_render_device_id.clone();

            let primary_cfg = WindowsLoopbackConfig {
                mode: preferred_mode,
                target_endpoint_id: preferred_render_endpoint.clone(),
                target_process_id: Some(excluded_pid),
                include_process_tree: false,
            };

            let loopback_capture = match WindowsLoopbackCapture::start_with_shared(
                sys_tx,
                Arc::clone(&capture_armed),
                &primary_cfg,
                Arc::clone(&loopback_metrics),
            ) {
                Ok(cap) => cap,
                Err((returned_producer, err))
                    if preferred_mode == WindowsLoopbackMode::ProcessLoopback =>
                {
                    eprintln!(
                        "wasapi: warning: Process Loopback failed ({err:#}); falling back to Device Loopback"
                    );
                    let fallback_tx = returned_producer
                        .context("Process Loopback failed without returning sample producer")?;
                    let device_cfg = WindowsLoopbackConfig {
                        mode: WindowsLoopbackMode::DeviceLoopback,
                        target_endpoint_id: preferred_render_endpoint.clone(),
                        target_process_id: None,
                        include_process_tree: false,
                    };
                    WindowsLoopbackCapture::start_with_shared(
                        fallback_tx,
                        Arc::clone(&capture_armed),
                        &device_cfg,
                        Arc::clone(&loopback_metrics),
                    )
                    .map_err(|(_prod, e)| e)
                    .context("failed to start Windows Device Loopback fallback")?
                }
                Err((_prod, err)) => {
                    return Err(err).context("failed to start Windows WASAPI loopback capture");
                }
            };

            let actual_mode = loopback_capture.mode;
            let mic_rate = mic_capture.sample_rate;
            let sys_rate = loopback_capture.sample_rate;
            let applied_excluded_pid = loopback_capture.excluded_target_pid;

            let mixer_config = MixerConfig::new(target_sample_rate, mic_rate, sys_rate);
            let session_client_id = match &mixer_start {
                WindowsMixerStart::Chunked(cfg) => Some(cfg.session_client_id.clone()),
                _ => None,
            };
            let mixer_handle = match mixer_start {
                WindowsMixerStart::Standby { preroll_secs } => AudioMixerHandle::spawn_standby(
                    preroll_secs,
                    mixer_config,
                    mic_rx,
                    sys_rx,
                    Arc::clone(&capture_armed),
                )?,
                WindowsMixerStart::SingleFile(path) => AudioMixerHandle::spawn(
                    path,
                    mixer_config,
                    mic_rx,
                    sys_rx,
                    Arc::clone(&capture_armed),
                )?,
                WindowsMixerStart::Chunked(cfg) => AudioMixerHandle::spawn_chunked(
                    cfg,
                    mixer_config,
                    mic_rx,
                    sys_rx,
                    Arc::clone(&capture_armed),
                )?,
            };

            capture_armed.store(true, Ordering::Release);

            Ok(Self {
                mic_capture: Some(mic_capture),
                loopback_capture: Some(loopback_capture),
                mixer_handle,
                capture_armed,
                loopback_metrics,
                mic_metrics,
                fallback_machine: WindowsLoopbackFallbackMachine::new(fallback_cfg, actual_mode),
                applied_excluded_pid,
                applied_mic_endpoint_id: preferred_mic_endpoint,
                applied_render_endpoint_id: preferred_render_endpoint,
                next_loopback_retry_at: None,
                next_mic_retry_at: None,
                session_client_id,
                active_meeting_app,
                manual_recording,
                target_sample_rate,
            })
        }

        pub fn recording_duration_sec(&self) -> f64 {
            self.mixer_handle.frames_written() as f64 / f64::from(self.target_sample_rate.max(1))
        }

        pub fn has_live_mic_stream(&self) -> bool {
            self.mic_capture
                .as_ref()
                .is_some_and(|mic| !mic.is_invalidated())
        }

        fn ensure_live_mic_before_promote(
            &mut self,
            now: Instant,
            summary: &WindowsAudioSessionSummary,
        ) -> Result<()> {
            if self.mixer_handle.is_finished() {
                bail!("standby capture mixer is no longer running");
            }
            if self.has_live_mic_stream() {
                return Ok(());
            }
            self.rebuild_mic_stream(
                now,
                summary.active_meeting_capture_device_id.clone(),
                "pre_promote_check",
            )?;
            if !self.has_live_mic_stream() {
                bail!("microphone stream was invalidated immediately after rebuild");
            }
            Ok(())
        }

        fn rebuild_mic_stream(
            &mut self,
            now: Instant,
            target_endpoint: Option<String>,
            reason: &str,
        ) -> Result<()> {
            drop(self.mic_capture.take());
            let (new_tx, new_rx) = create_ring_buffer(RING_BUFFER_CAPACITY);
            match WindowsMicCapture::start_with_shared(
                new_tx,
                Arc::clone(&self.capture_armed),
                target_endpoint.clone(),
                Arc::clone(&self.mic_metrics),
            ) {
                Ok(new_mic) => {
                    let rate = f64::from(new_mic.sample_rate);
                    self.mixer_handle.switch_mic_stream(new_rx, rate);
                    eprintln!(
                        "wasapi: mic stream active on {:?} ({}Hz, {}ch, reason={reason})",
                        new_mic.device_name, new_mic.sample_rate, new_mic.channels
                    );
                    self.applied_mic_endpoint_id = target_endpoint;
                    self.next_mic_retry_at = None;
                    self.mic_capture = Some(new_mic);
                    Ok(())
                }
                Err(err) => {
                    eprintln!(
                        "wasapi: warning: mic rebuild failed (reason={reason}): {err:#}; retrying in {:.1}s",
                        STREAM_REBUILD_RETRY_INTERVAL.as_secs_f64()
                    );
                    self.next_mic_retry_at = Some(now + STREAM_REBUILD_RETRY_INTERVAL);
                    Err(err)
                }
            }
        }

        fn rebuild_loopback_stream(
            &mut self,
            now: Instant,
            spec: LoopbackRebuildSpec<'_>,
            state_machine: &mut StateMachine,
            stop_requested: &Arc<AtomicBool>,
        ) -> Result<bool> {
            let LoopbackRebuildSpec {
                mode,
                target_endpoint,
                excluded_pid,
                reason,
            } = spec;
            if state_machine.state() == RecorderState::Recording {
                state_machine.begin_tap_recovery()?;
            }
            if let Some(old) = self.loopback_capture.take() {
                let _ = old.stop_and_take_producer();
            }
            self.mixer_handle.notify_tap_recovery_started();
            if stop_requested.load(Ordering::Acquire) {
                return Ok(false);
            }

            let (new_tx, new_rx) = create_ring_buffer(RING_BUFFER_CAPACITY);
            let cfg = WindowsLoopbackConfig {
                mode,
                target_endpoint_id: target_endpoint.clone(),
                target_process_id: Some(excluded_pid),
                include_process_tree: false,
            };
            match WindowsLoopbackCapture::start_with_shared(
                new_tx,
                Arc::clone(&self.capture_armed),
                &cfg,
                Arc::clone(&self.loopback_metrics),
            ) {
                Ok(new_cap) => {
                    let new_rate = f64::from(new_cap.sample_rate);
                    self.mixer_handle.switch_sys_stream(new_rx, new_rate);
                    self.applied_excluded_pid = new_cap.excluded_target_pid;
                    self.applied_render_endpoint_id = target_endpoint;
                    self.next_loopback_retry_at = None;
                    eprintln!(
                        "wasapi: loopback ({mode}) active on {:?} ({}Hz, {}ch, excluded_target_pid={}, reason={reason})",
                        new_cap.endpoint_name,
                        new_cap.sample_rate,
                        new_cap.channels,
                        new_cap.excluded_target_pid
                    );
                    self.loopback_capture = Some(new_cap);
                    if state_machine.state() == RecorderState::RecoveringTap {
                        state_machine.finish_tap_recovery()?;
                    }
                    Ok(true)
                }
                Err((_prod, err)) => {
                    eprintln!(
                        "wasapi: warning: loopback ({mode}) rebuild failed (reason={reason}): {err:#}; retrying in {:.1}s",
                        STREAM_REBUILD_RETRY_INTERVAL.as_secs_f64()
                    );
                    self.next_loopback_retry_at = Some(now + STREAM_REBUILD_RETRY_INTERVAL);
                    Ok(false)
                }
            }
        }

        pub fn on_promote_to_recording(
            &mut self,
            now: Instant,
            summary: &WindowsAudioSessionSummary,
            blacklist: &BlacklistConfig,
            state_machine: &mut StateMachine,
            stop_requested: &Arc<AtomicBool>,
        ) -> Result<()> {
            self.on_promote_to_recording_with_status(
                now,
                summary,
                blacklist,
                state_machine,
                stop_requested,
                None,
                None,
                None,
            )
        }

        #[allow(clippy::too_many_arguments)]
        fn on_promote_to_recording_with_status(
            &mut self,
            now: Instant,
            summary: &WindowsAudioSessionSummary,
            blacklist: &BlacklistConfig,
            state_machine: &mut StateMachine,
            stop_requested: &Arc<AtomicBool>,
            alerts: Option<&mut Vec<PlatformAlert>>,
            capture_availability: Option<&mut CaptureAvailability>,
            mic_alert_dismissed: Option<&mut bool>,
        ) -> Result<()> {
            self.fallback_machine.reset_for_recording();
            self.sync_streams(
                now,
                summary,
                blacklist,
                state_machine,
                stop_requested,
                alerts,
                capture_availability,
                mic_alert_dismissed,
            )
        }

        #[allow(clippy::too_many_arguments)]
        fn sync_streams(
            &mut self,
            now: Instant,
            summary: &WindowsAudioSessionSummary,
            blacklist: &BlacklistConfig,
            state_machine: &mut StateMachine,
            stop_requested: &Arc<AtomicBool>,
            alerts: Option<&mut Vec<PlatformAlert>>,
            capture_availability: Option<&mut CaptureAvailability>,
            mic_alert_dismissed: Option<&mut bool>,
        ) -> Result<()> {
            let mic_invalidated = self
                .mic_capture
                .as_ref()
                .is_some_and(WindowsMicCapture::is_invalidated);
            let mic_missing_and_due = self.mic_capture.is_none()
                && self.next_mic_retry_at.is_none_or(|t| now >= t);
            let mic_endpoint_changed = summary.active_meeting_capture_device_id.is_some()
                && summary.active_meeting_capture_device_id != self.applied_mic_endpoint_id;
            let mic_rebuild_res = if mic_invalidated {
                Some(self.rebuild_mic_stream(
                    now,
                    summary.active_meeting_capture_device_id.clone(),
                    "device_invalidated",
                ))
            } else if mic_missing_and_due {
                Some(self.rebuild_mic_stream(
                    now,
                    summary.active_meeting_capture_device_id.clone(),
                    "retry",
                ))
            } else if mic_endpoint_changed {
                Some(self.rebuild_mic_stream(
                    now,
                    summary.active_meeting_capture_device_id.clone(),
                    "auto_follow_mic",
                ))
            } else {
                None
            };
            if let Some(res) = mic_rebuild_res
                && let (Some(alert_list), Some(avail)) = (alerts, capture_availability)
            {
                match res {
                    Ok(()) => {
                        record_capture_ready(alert_list, avail);
                        if let Some(dismissed) = mic_alert_dismissed {
                            *dismissed = false;
                        }
                    }
                    Err(err) => {
                        if let Some(dismissed) = mic_alert_dismissed {
                            record_background_capture_failure(
                                alert_list,
                                avail,
                                dismissed,
                                &err,
                                "Microphone Interrupted",
                            );
                        } else {
                            record_capture_start_failure(
                                alert_list,
                                avail,
                                &err,
                                "Microphone Interrupted",
                            );
                        }
                    }
                }
            }

            let desired_excluded_pid = select_process_loopback_excluded_pid(
                &summary.snapshots,
                blacklist,
                std::process::id(),
            );
            let current_mode = self.fallback_machine.mode();
            let lb_invalidated = self
                .loopback_capture
                .as_ref()
                .is_some_and(WindowsLoopbackCapture::is_invalidated);
            let lb_missing_and_due = self.loopback_capture.is_none()
                && self.next_loopback_retry_at.is_none_or(|t| now >= t);

            if lb_invalidated {
                let _ = self.rebuild_loopback_stream(
                    now,
                    LoopbackRebuildSpec {
                        mode: current_mode,
                        target_endpoint: summary.active_meeting_render_device_id.clone(),
                        excluded_pid: desired_excluded_pid,
                        reason: "device_invalidated",
                    },
                    state_machine,
                    stop_requested,
                )?;
            } else if lb_missing_and_due {
                let _ = self.rebuild_loopback_stream(
                    now,
                    LoopbackRebuildSpec {
                        mode: current_mode,
                        target_endpoint: summary.active_meeting_render_device_id.clone(),
                        excluded_pid: desired_excluded_pid,
                        reason: "retry",
                    },
                    state_machine,
                    stop_requested,
                )?;
            } else if current_mode == WindowsLoopbackMode::ProcessLoopback
                && desired_excluded_pid != self.applied_excluded_pid
            {
                let _ = self.rebuild_loopback_stream(
                    now,
                    LoopbackRebuildSpec {
                        mode: WindowsLoopbackMode::ProcessLoopback,
                        target_endpoint: summary.active_meeting_render_device_id.clone(),
                        excluded_pid: desired_excluded_pid,
                        reason: "blacklist_excluded_pid_changed",
                    },
                    state_machine,
                    stop_requested,
                )?;
            } else if current_mode == WindowsLoopbackMode::DeviceLoopback
                && summary.active_meeting_render_device_id.is_some()
                && summary.active_meeting_render_device_id != self.applied_render_endpoint_id
            {
                let _ = self.rebuild_loopback_stream(
                    now,
                    LoopbackRebuildSpec {
                        mode: WindowsLoopbackMode::DeviceLoopback,
                        target_endpoint: summary.active_meeting_render_device_id.clone(),
                        excluded_pid: desired_excluded_pid,
                        reason: "meeting_render_endpoint_changed",
                    },
                    state_machine,
                    stop_requested,
                )?;
            }

            Ok(())
        }

        pub fn tick(
            &mut self,
            now: Instant,
            summary: &WindowsAudioSessionSummary,
            blacklist: &BlacklistConfig,
            state_machine: &mut StateMachine,
            stop_requested: &Arc<AtomicBool>,
            alerts: Option<&mut Vec<PlatformAlert>>,
        ) -> Result<()> {
            self.tick_with_status(
                now,
                summary,
                blacklist,
                state_machine,
                stop_requested,
                alerts,
                None,
                None,
            )
        }

        #[allow(clippy::too_many_arguments)]
        fn tick_with_status(
            &mut self,
            now: Instant,
            summary: &WindowsAudioSessionSummary,
            blacklist: &BlacklistConfig,
            state_machine: &mut StateMachine,
            stop_requested: &Arc<AtomicBool>,
            mut alerts: Option<&mut Vec<PlatformAlert>>,
            capture_availability: Option<&mut CaptureAvailability>,
            mic_alert_dismissed: Option<&mut bool>,
        ) -> Result<()> {
            self.sync_streams(
                now,
                summary,
                blacklist,
                state_machine,
                stop_requested,
                alerts.as_deref_mut(),
                capture_availability,
                mic_alert_dismissed,
            )?;

            if state_machine.state() == RecorderState::StandbyPreRoll {
                let _ = self.mic_metrics.take_activity_levels();
                let _ = self.loopback_metrics.take_activity_levels();
                return Ok(());
            }

            let mic_levels = self.mic_metrics.take_activity_levels();
            let sys_levels = self.loopback_metrics.take_activity_levels();
            let blacklisted_output_active = summary.snapshots.iter().any(|snap| {
                !snap.is_self && snap.is_running_output && blacklist.is_snapshot_blacklisted(snap)
            });

            let decision = self.fallback_machine.observe(FallbackObservation {
                now,
                loopback_rms: sys_levels.rms,
                mic_peak: mic_levels.peak,
                mic_rms: mic_levels.rms,
                meeting_render_session_active: summary.active_meeting_render_session,
                communications_app_active: summary.communications_app_active,
                blacklisted_output_active,
                render_endpoint_peak: summary.render_endpoint_peak,
            });

            match decision {
                FallbackDecision::Stay => {
                    if sys_levels.rms
                        > crate::capture::windows_fallback::DEFAULT_SILENCE_RMS_THRESHOLD
                        && let Some(alert_list) = alerts
                    {
                        clear_alert(
                            alert_list,
                            PlatformAlertKind::WindowsExtremeLoopbackConflict,
                        );
                    }
                }
                FallbackDecision::SwitchToDeviceLoopback { reason } => {
                    eprintln!(
                        "wasapi: switching loopback ProcessLoopback -> DeviceLoopback (reason={reason}, endpoint={:?})",
                        summary.active_meeting_render_device_id
                    );
                    let switched = self.rebuild_loopback_stream(
                        now,
                        LoopbackRebuildSpec {
                            mode: WindowsLoopbackMode::DeviceLoopback,
                            target_endpoint: summary.active_meeting_render_device_id.clone(),
                            excluded_pid: self.applied_excluded_pid,
                            reason: "fallback_to_device_loopback",
                        },
                        state_machine,
                        stop_requested,
                    )?;
                    if switched {
                        self.fallback_machine
                            .notify_mode_switched(WindowsLoopbackMode::DeviceLoopback);
                    } else {
                        self.fallback_machine.notify_switch_failed();
                    }
                }
                FallbackDecision::ExtremeConflictAlert { silent_duration } => {
                    eprintln!(
                        "warning: windows_extreme_loopback_conflict silent_secs={:.1} mode={} guidance={}",
                        silent_duration.as_secs_f64(),
                        self.fallback_machine.mode(),
                        EXTREME_CONFLICT_WARNING_GUIDANCE,
                    );
                    if let Some(alert_list) = alerts {
                        upsert_alert(
                            alert_list,
                            PlatformAlert {
                                kind: PlatformAlertKind::WindowsExtremeLoopbackConflict,
                                title: "Windows Audio Loopback Conflict".to_owned(),
                                message: EXTREME_CONFLICT_WARNING_GUIDANCE.to_owned(),
                                silent_secs: Some(silent_duration.as_secs()),
                            },
                        );
                    }
                }
            }

            Ok(())
        }

        pub fn stop_and_seal(self, state_machine: &mut StateMachine) -> Result<mixer::MixerStats> {
            self.capture_armed.store(false, Ordering::Release);
            let was_standby = state_machine.state() == RecorderState::StandbyPreRoll;
            if !was_standby {
                state_machine.begin_sealing()?;
            }
            drop(self.loopback_capture);
            drop(self.mic_capture);

            let stats_res = self.mixer_handle.stop_and_join();
            if was_standby {
                let _ = state_machine.exit_standby();
            } else {
                let _ = state_machine.finish_sealing();
            }
            stats_res
        }

        pub(super) fn stop_and_queue_seal(
            self,
            state_machine: &mut StateMachine,
            sealer: &SealingHandle,
        ) -> Result<(mixer::MixerStats, bool)> {
            self.capture_armed.store(false, Ordering::Release);
            let was_standby = state_machine.state() == RecorderState::StandbyPreRoll;
            if !was_standby {
                state_machine.begin_sealing()?;
            }
            drop(self.loopback_capture);
            drop(self.mic_capture);

            let stats_res = self.mixer_handle.stop_and_join_deferred();
            if was_standby {
                let _ = state_machine.exit_standby();
            } else {
                let _ = state_machine.finish_sealing();
            }
            let mut stats = stats_res?;
            let mut enqueued_background = false;
            if let Some(staged) = stats.pending_seal.take() {
                enqueued_background = sealer.enqueue(staged)?;
            }
            Ok((stats, enqueued_background))
        }
    }

    fn maybe_start_standby_capture(
        opts: &DaemonOptions,
        blacklist: &BlacklistConfig,
        summary: &WindowsAudioSessionSummary,
        state_machine: &mut StateMachine,
        active_capture: &mut Option<ActiveWindowsCapture>,
    ) -> Result<()> {
        if !opts.runtime_cfg.effective.auto_detect
            || opts.runtime_cfg.effective.preroll_secs == 0
            || state_machine.state() != RecorderState::Idle
            || active_capture.is_some()
        {
            return Ok(());
        }
        let fallback_cfg = FallbackConfig {
            process_silence_threshold: opts.watchdog_config.zero_timeout,
            ..FallbackConfig::default()
        };
        let standby = ActiveWindowsCapture::start(
            opts.sample_rate,
            WindowsMixerStart::Standby {
                preroll_secs: opts.runtime_cfg.effective.preroll_secs,
            },
            summary,
            blacklist,
            fallback_cfg,
            None,
            false,
        )?;
        if let Err(err) = state_machine.enter_standby() {
            let _ = standby.stop_and_seal(state_machine);
            return Err(err.into());
        }
        *active_capture = Some(standby);
        Ok(())
    }

    struct WindowsDaemonControlState<'a> {
        opts: &'a mut DaemonOptions,
        outbox: &'a Outbox,
        blacklist: &'a mut BlacklistConfig,
        uploader: &'a mut UploaderHandle,
        sealer: &'a SealingHandle,
        process_watcher: &'a WindowsAudioProcessWatcher,
        meeting_detector: &'a mut MeetingDetector,
        state_machine: &'a mut StateMachine,
        active_capture: &'a mut Option<ActiveWindowsCapture>,
        stop_requested: &'a Arc<AtomicBool>,
        alerts: &'a mut Vec<PlatformAlert>,
        capture_availability: &'a mut CaptureAvailability,
        mic_alert_dismissed: &'a mut bool,
        failed_auto_start_target: &'a mut Option<crate::detect::rules::ActiveMeetingTarget>,
    }

    fn apply_windows_prepared_reload(
        ctx: &mut WindowsDaemonControlState<'_>,
        prepared: PreparedConfigReload,
        persist_to_disk: bool,
        meta: Option<&CommandMeta>,
    ) -> Result<ConfigApplyOutcome> {
        apply_windows_prepared_reload_with(
            ctx,
            prepared,
            persist_to_disk,
            meta,
            maybe_start_standby_capture,
        )
    }

    fn apply_windows_prepared_reload_with<F>(
        ctx: &mut WindowsDaemonControlState<'_>,
        prepared: PreparedConfigReload,
        persist_to_disk: bool,
        meta: Option<&CommandMeta>,
        mut start_standby: F,
    ) -> Result<ConfigApplyOutcome>
    where
        F: FnMut(
            &DaemonOptions,
            &BlacklistConfig,
            &WindowsAudioSessionSummary,
            &mut StateMachine,
            &mut Option<ActiveWindowsCapture>,
        ) -> Result<()>,
    {
        if let Some(m) = meta
            && m.is_expired_or_cancelled(ctx.stop_requested)
        {
            bail!("config update cancelled or expired before commit");
        }

        let should_reconfigure_uploader = prepared.effects.uploader_changed
            || (!ctx.uploader.is_active() && prepared.next_effective.server_url.is_some());
        let next_uploader = if should_reconfigure_uploader {
            Some(
                build_uploader_for_config(&prepared.next_effective, &ctx.opts.data_dir)
                    .context("failed to initialize uploader for updated config")?,
            )
        } else {
            None
        };

        let effects: ConfigReloadEffects = if persist_to_disk {
            ctx.opts
                .runtime_cfg
                .commit_live_patch(&ctx.opts.data_dir, prepared)
                .context("failed to persist config.json")?
        } else {
            ctx.opts.runtime_cfg.apply_prepared_in_memory(prepared)
        };
        ctx.opts.config_revision = ctx.opts.config_revision.wrapping_add(1);

        let mut warnings = Vec::new();

        if let Some(up) = next_uploader
            && let Err(err) = ctx.uploader.reconfigure(up)
        {
            let detail = format!("{err:#}");
            eprintln!(
                "daemon: warning: config committed, but failed to reconfigure uploader: {detail}"
            );
            warnings.push(ConfigApplyWarning {
                kind: ConfigApplyWarningKind::UploaderReconfigureFailed,
                detail,
            });
        }

        if effects.blacklist_changed {
            *ctx.blacklist = ctx.opts.runtime_cfg.persisted.to_blacklist_config(
                &ctx.opts.extra_exclude_apps,
                ctx.opts.no_default_blacklist,
            );
        }

        if effects.detector_changed || effects.blacklist_changed {
            let dur = Duration::from_secs_f64(ctx.opts.runtime_cfg.effective.end_grace_secs);
            let next_detector_cfg = ctx
                .opts
                .runtime_cfg
                .effective
                .to_detector_config(dur, ctx.blacklist);
            ctx.opts.detector_config = next_detector_cfg.clone();
            ctx.meeting_detector.update_config(next_detector_cfg);
        }

        // Clear sustained timer when auto-detect is disabled unless an auto-detected recording is finishing.
        let in_auto_recording = matches!(
            ctx.state_machine.state(),
            RecorderState::Recording | RecorderState::RecoveringTap
        ) && ctx
            .active_capture
            .as_ref()
            .is_some_and(|cap| !cap.manual_recording);
        if !ctx.opts.runtime_cfg.effective.auto_detect && !in_auto_recording {
            ctx.meeting_detector.reset();
            *ctx.failed_auto_start_target = None;
        }

        let snapshot = ctx.opts.runtime_cfg.snapshot_with_blacklist_overrides(
            &ctx.opts.extra_exclude_apps,
            ctx.opts.no_default_blacklist,
        );

        let needs_standby_sync = effects.standby_changed
            || (ctx.opts.runtime_cfg.effective.auto_detect
                && ctx.opts.runtime_cfg.effective.preroll_secs > 0
                && ctx.state_machine.state() == RecorderState::Idle
                && ctx.active_capture.is_none());
        if needs_standby_sync {
            match ctx.state_machine.state() {
                RecorderState::StandbyPreRoll => {
                    if let Some(cap) = ctx.active_capture.take() {
                        let _ = cap.stop_and_seal(ctx.state_machine);
                    }
                    let summary = ctx
                        .process_watcher
                        .latest_summary()
                        .resolved_for_detector(
                            ctx.meeting_detector.config(),
                            ctx.meeting_detector.active_target().as_ref(),
                        );
                    if let Err(err) = start_standby(
                        ctx.opts,
                        ctx.blacklist,
                        &summary,
                        ctx.state_machine,
                        ctx.active_capture,
                    ) {
                        if is_no_input_device_error(&err)
                            || *ctx.capture_availability == CaptureAvailability::NoInputDevice
                        {
                            record_capture_start_failure(
                                ctx.alerts,
                                ctx.capture_availability,
                                &err,
                                "Standby Pre-Roll Unavailable",
                            );
                        }
                        let detail = format!("{err:#}");
                        eprintln!(
                            "daemon: warning: config committed, but failed to restart standby pre-roll capture: {detail}"
                        );
                        warnings.push(ConfigApplyWarning {
                            kind: ConfigApplyWarningKind::StandbyPreRollRestartFailed,
                            detail,
                        });
                    } else if ctx
                        .active_capture
                        .as_ref()
                        .is_some_and(ActiveWindowsCapture::has_live_mic_stream)
                    {
                        record_capture_ready_and_reconcile_auto_start(
                            ctx.alerts,
                            ctx.capture_availability,
                            ctx.opts.runtime_cfg.effective.auto_detect,
                            ctx.state_machine.state(),
                            ctx.meeting_detector,
                            ctx.failed_auto_start_target,
                        );
                    }
                }
                RecorderState::Idle => {
                    let summary = ctx
                        .process_watcher
                        .latest_summary()
                        .resolved_for_detector(
                            ctx.meeting_detector.config(),
                            ctx.meeting_detector.active_target().as_ref(),
                        );
                    if let Err(err) = start_standby(
                        ctx.opts,
                        ctx.blacklist,
                        &summary,
                        ctx.state_machine,
                        ctx.active_capture,
                    ) {
                        if is_no_input_device_error(&err)
                            || *ctx.capture_availability == CaptureAvailability::NoInputDevice
                        {
                            record_capture_start_failure(
                                ctx.alerts,
                                ctx.capture_availability,
                                &err,
                                "Standby Pre-Roll Unavailable",
                            );
                        }
                        let detail = format!("{err:#}");
                        eprintln!(
                            "daemon: warning: config committed, but failed to start standby pre-roll capture: {detail}"
                        );
                        warnings.push(ConfigApplyWarning {
                            kind: ConfigApplyWarningKind::StandbyPreRollStartFailed,
                            detail,
                        });
                    } else if ctx
                        .active_capture
                        .as_ref()
                        .is_some_and(ActiveWindowsCapture::has_live_mic_stream)
                    {
                        record_capture_ready_and_reconcile_auto_start(
                            ctx.alerts,
                            ctx.capture_availability,
                            ctx.opts.runtime_cfg.effective.auto_detect,
                            ctx.state_machine.state(),
                            ctx.meeting_detector,
                            ctx.failed_auto_start_target,
                        );
                    }
                }
                RecorderState::Recording
                | RecorderState::RecoveringTap
                | RecorderState::Sealing => {}
            }
        }

        if ctx.opts.runtime_cfg.effective.auto_detect
            && ctx.opts.runtime_cfg.effective.preroll_secs == 0
            && ctx.state_machine.state() == RecorderState::Idle
            && ctx.active_capture.is_none()
        {
            match probe_default_input_device() {
                Ok(()) => {
                    record_input_endpoint_detected_and_reconcile_auto_start(
                        ctx.alerts,
                        ctx.capture_availability,
                        ctx.opts.runtime_cfg.effective.auto_detect,
                        ctx.state_machine.state(),
                        ctx.meeting_detector,
                        ctx.failed_auto_start_target,
                    );
                    *ctx.mic_alert_dismissed = false;
                }
                Err(err) => {
                    let detail = format!("{err:#}");
                    record_capture_start_failure(
                        ctx.alerts,
                        ctx.capture_availability,
                        &err,
                        "Standby Pre-Roll Unavailable",
                    );
                    warnings.push(ConfigApplyWarning {
                        kind: ConfigApplyWarningKind::StandbyPreRollStartFailed,
                        detail,
                    });
                }
            }
        }
        if *ctx.capture_availability == CaptureAvailability::Ready {
            *ctx.mic_alert_dismissed = false;
        }

        Ok(ConfigApplyOutcome { snapshot, warnings })
    }

    fn handle_windows_daemon_control_request(
        req: ControlRequest,
        ctx: &mut WindowsDaemonControlState<'_>,
        ipc_meta: Option<&ControlRequestMeta>,
    ) -> ControlResponse {
        if ctx.stop_requested.load(Ordering::Acquire) && cli::is_mutating_control_request(&req) {
            return ControlResponse::err("daemon is shutting down");
        }

        match req {
            ControlRequest::Status => {
                let summary = ctx.outbox.summary().unwrap_or_default();
                let uploader_status = ctx.uploader.status_snapshot();
                let latest_upload = uploader_status.recent_uploads.first();
                let (active_app, dur_sec) = match ctx.active_capture.as_ref() {
                    Some(cap)
                        if matches!(
                            ctx.state_machine.state(),
                            RecorderState::Recording | RecorderState::RecoveringTap
                        ) =>
                    {
                        (cap.active_meeting_app.clone(), cap.recording_duration_sec())
                    }
                    _ => (None, 0.0),
                };
                ControlResponse {
                    ok: true,
                    error: None,
                    status: Some(RecorderStatus {
                        state: ctx.state_machine.state().to_string(),
                        active_meeting_app: active_app,
                        recording_duration_sec: dur_sec,
                        outbox_pending: summary.pending,
                        outbox_failed: summary.failed_permanent,
                        server_configured: ctx.opts.runtime_cfg.effective.server_url.is_some(),
                        active_upload: uploader_status.active_upload,
                        outbox_last_error: summary.last_error,
                        last_uploaded_session_id: latest_upload.map(|r| r.session_id.clone()),
                        last_uploaded_job_id: latest_upload.map(|r| r.job_id.clone()),
                    }),
                    blacklist: None,
                    whitelist: None,
                    config: None,
                    session_client_id: None,
                    message: None,
                    warnings: Vec::new(),
                }
            }
            ControlRequest::Start { title_hint, tags } => {
                if matches!(
                    ctx.state_machine.state(),
                    RecorderState::Recording | RecorderState::RecoveringTap
                ) {
                    return ControlResponse::err("recorder is already recording");
                }
                let effective_title = title_hint
                    .map(|s| s.trim().to_owned())
                    .filter(|s| !s.is_empty())
                    .or_else(|| {
                        resolve_auto_title_hint(
                            ctx.opts,
                            ctx.process_watcher.latest_snapshots(),
                            None,
                            None,
                        )
                    });
                let mut chunk_cfg = ChunkedSessionConfig::new(
                    ctx.opts.data_dir.clone(),
                    "unknown",
                    ctx.opts.sample_rate,
                    ctx.opts.runtime_cfg.effective.chunk_secs,
                );
                chunk_cfg.title_hint = effective_title.clone();
                chunk_cfg.tags = tags.clone();
                let sid = chunk_cfg.session_client_id.clone();
                ctx.opts.active_recording_title = effective_title;
                ctx.opts.active_recording_tags = tags;

                if ctx.state_machine.state() == RecorderState::StandbyPreRoll
                    && let Some(ref mut cap) = *ctx.active_capture
                {
                    let summary = ctx
                        .process_watcher
                        .latest_summary()
                        .resolved_for_detector(
                            ctx.meeting_detector.config(),
                            ctx.meeting_detector.active_target().as_ref(),
                        );
                    if let Err(err) = cap.ensure_live_mic_before_promote(Instant::now(), &summary) {
                        record_capture_start_failure(
                            ctx.alerts,
                            ctx.capture_availability,
                            &err,
                            "Recording Start Failed",
                        );
                        return ControlResponse::err(format!("failed to start capture: {err:#}"));
                    }
                    match cap
                        .mixer_handle
                        .promote_to_chunked_cancellable(chunk_cfg, Arc::clone(ctx.stop_requested))
                    {
                        Ok(Some(_flushed)) => {
                            let _ = ctx.state_machine.promote_to_recording();
                            cap.session_client_id = Some(sid.clone());
                            cap.active_meeting_app = Some("manual".to_owned());
                            cap.manual_recording = true;
                            *ctx.failed_auto_start_target = None;
                            record_capture_ready(ctx.alerts, ctx.capture_availability);
                            *ctx.mic_alert_dismissed = false;
                            clear_alert(
                                ctx.alerts,
                                PlatformAlertKind::WindowsExtremeLoopbackConflict,
                            );
                            let _ = cap.on_promote_to_recording_with_status(
                                Instant::now(),
                                &summary,
                                ctx.blacklist,
                                ctx.state_machine,
                                ctx.stop_requested,
                                Some(ctx.alerts),
                                Some(ctx.capture_availability),
                                Some(ctx.mic_alert_dismissed),
                            );
                            return ControlResponse {
                                ok: true,
                                error: None,
                                status: None,
                                blacklist: None,
                                whitelist: None,
                                config: None,
                                session_client_id: Some(sid),
                                message: Some("promoted standby pre-roll to recording".to_owned()),
                                warnings: Vec::new(),
                            };
                        }
                        Ok(None) => return ControlResponse::err("start cancelled during shutdown"),
                        Err(err) => {
                            record_capture_start_failure(
                                ctx.alerts,
                                ctx.capture_availability,
                                &err,
                                "Recording Start Failed",
                            );
                            return ControlResponse::err(format!("failed to promote: {err:#}"));
                        }
                    }
                }

                let fallback_cfg = FallbackConfig {
                    process_silence_threshold: ctx.opts.watchdog_config.zero_timeout,
                    ..FallbackConfig::default()
                };
                let summary = ctx
                    .process_watcher
                    .latest_summary()
                    .resolved_for_detector(
                        ctx.meeting_detector.config(),
                        ctx.meeting_detector.active_target().as_ref(),
                    );
                match ActiveWindowsCapture::start(
                    ctx.opts.sample_rate,
                    WindowsMixerStart::Chunked(chunk_cfg),
                    &summary,
                    ctx.blacklist,
                    fallback_cfg,
                    Some("manual".to_owned()),
                    true,
                ) {
                    Ok(cap) => {
                        let _ = ctx.state_machine.start_recording();
                        *ctx.active_capture = Some(cap);
                        *ctx.failed_auto_start_target = None;
                        record_capture_ready(ctx.alerts, ctx.capture_availability);
                        *ctx.mic_alert_dismissed = false;
                        clear_alert(
                            ctx.alerts,
                            PlatformAlertKind::WindowsExtremeLoopbackConflict,
                        );
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: None,
                            whitelist: None,
                            config: None,
                            session_client_id: Some(sid),
                            message: Some("manual recording started".to_owned()),
                            warnings: Vec::new(),
                        }
                    }
                    Err(err) => {
                        record_capture_start_failure(
                            ctx.alerts,
                            ctx.capture_availability,
                            &err,
                            "Capture Start Failed",
                        );
                        ControlResponse::err(format!("failed to start capture: {err:#}"))
                    }
                }
            }
            ControlRequest::Stop => {
                if !matches!(
                    ctx.state_machine.state(),
                    RecorderState::Recording | RecorderState::RecoveringTap
                ) {
                    return ControlResponse::err("recorder is not currently recording");
                }
                let Some(cap) = ctx.active_capture.take() else {
                    return ControlResponse::err("no active capture handle");
                };
                let sid = cap.session_client_id.clone();
                match cap.stop_and_queue_seal(ctx.state_machine, ctx.sealer) {
                    Ok((stats, enqueued_background)) => {
                        *ctx.failed_auto_start_target = None;
                        if !ctx.opts.runtime_cfg.effective.auto_detect {
                            ctx.meeting_detector.reset();
                        }
                        if !enqueued_background {
                            ctx.uploader.trigger();
                        }
                        let summary = ctx
                            .process_watcher
                            .latest_summary()
                            .resolved_for_detector(
                                ctx.meeting_detector.config(),
                                ctx.meeting_detector.active_target().as_ref(),
                            );
                        if let Err(err) = maybe_start_standby_capture(
                            ctx.opts,
                            ctx.blacklist,
                            &summary,
                            ctx.state_machine,
                            ctx.active_capture,
                        ) {
                            eprintln!(
                                "daemon: warning: failed to re-enter standby pre-roll after stop: {err:#}"
                            );
                            if is_no_input_device_error(&err)
                                || *ctx.capture_availability == CaptureAvailability::NoInputDevice
                            {
                                record_capture_start_failure(
                                    ctx.alerts,
                                    ctx.capture_availability,
                                    &err,
                                    "Standby Pre-Roll Unavailable",
                                );
                            }
                        } else if ctx
                            .active_capture
                            .as_ref()
                            .is_some_and(ActiveWindowsCapture::has_live_mic_stream)
                        {
                            record_capture_ready_and_reconcile_auto_start(
                                ctx.alerts,
                                ctx.capture_availability,
                                ctx.opts.runtime_cfg.effective.auto_detect,
                                ctx.state_machine.state(),
                                ctx.meeting_detector,
                                ctx.failed_auto_start_target,
                            );
                        }
                        if *ctx.capture_availability == CaptureAvailability::Ready {
                            *ctx.mic_alert_dismissed = false;
                        }
                        let sealed_id = stats
                            .sealed_session
                            .as_ref()
                            .map(|s| s.session_client_id.clone())
                            .or(sid);
                        let message = if enqueued_background {
                            format!(
                                "sealing recording in background ({} frames)",
                                stats.frames_written
                            )
                        } else {
                            format!("sealed recording ({} frames)", stats.frames_written)
                        };
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: None,
                            whitelist: None,
                            config: None,
                            session_client_id: sealed_id,
                            message: Some(message),
                            warnings: Vec::new(),
                        }
                    }
                    Err(err) => ControlResponse::err(format!("failed to seal recording: {err:#}")),
                }
            }
            ControlRequest::FocusSettings => {
                if let Some(ref cb) = ctx.opts.focus_window_callback {
                    cb();
                    ControlResponse {
                        ok: true,
                        error: None,
                        status: None,
                        blacklist: None,
                        whitelist: None,
                        config: None,
                        session_client_id: None,
                        message: Some("focused existing heard-desktop window".to_owned()),
                        warnings: Vec::new(),
                    }
                } else {
                    ControlResponse::err("headless heard-recorder daemon has no GUI window")
                }
            }
            ControlRequest::RetryFailedOutbox => match ctx.outbox.reset_failed_permanent() {
                Ok(reset_count) => {
                    if reset_count > 0 {
                        let _ = ctx.uploader.try_trigger_with_options(true);
                    }
                    ControlResponse {
                        ok: true,
                        error: None,
                        status: None,
                        blacklist: None,
                        whitelist: None,
                        config: None,
                        session_client_id: None,
                        message: Some(format!("requeued {reset_count} failed outbox entries")),
                        warnings: Vec::new(),
                    }
                }
                Err(err) => {
                    ControlResponse::err(format!("failed to requeue outbox entries: {err:#}"))
                }
            },
            ControlRequest::UpdateSessionMetadata {
                session_client_id,
                title_hint,
                tags,
            } => {
                let res =
                    update_windows_session_metadata(ctx, session_client_id, title_hint, tags);
                match res {
                    Ok(outcome) => ControlResponse {
                        ok: true,
                        error: None,
                        status: None,
                        blacklist: None,
                        whitelist: None,
                        config: None,
                        session_client_id: Some(outcome.session_client_id),
                        message: Some("session metadata updated".to_owned()),
                        warnings: Vec::new(),
                    },
                    Err(err) => ControlResponse::err(format!("{err:#}")),
                }
            }
            ControlRequest::BlacklistGet => ControlResponse {
                ok: true,
                error: None,
                status: None,
                blacklist: Some(
                    ctx.opts
                        .runtime_cfg
                        .persisted
                        .blacklist_snapshot_with_overrides(
                            &ctx.opts.extra_exclude_apps,
                            ctx.opts.no_default_blacklist,
                        ),
                ),
                whitelist: None,
                config: None,
                session_client_id: None,
                message: None,
                warnings: Vec::new(),
            },
            ControlRequest::BlacklistSet {
                apps,
                use_default_blacklist,
                disabled_builtin_apps,
            } => super::commit_blacklist_control_mutation(
                ctx.opts,
                ctx.blacklist,
                ctx.meeting_detector,
                ctx.stop_requested,
                ipc_meta,
                |disk_cfg| {
                    if let Some(ref disabled) = disabled_builtin_apps {
                        disk_cfg.disabled_builtin_blacklist =
                            validate_builtin_blacklist_keys(disabled)?;
                    }
                    disk_cfg.custom_blacklist = apps.clone();
                    if let Some(use_def) = use_default_blacklist {
                        disk_cfg.use_default_blacklist = use_def;
                    }
                    Ok(())
                },
            ),
            ControlRequest::BlacklistPatch(delta) => super::commit_blacklist_control_mutation(
                ctx.opts,
                ctx.blacklist,
                ctx.meeting_detector,
                ctx.stop_requested,
                ipc_meta,
                |disk_cfg| disk_cfg.apply_blacklist_delta(&delta),
            ),
            ControlRequest::WhitelistGet => ControlResponse {
                ok: true,
                error: None,
                status: None,
                blacklist: None,
                whitelist: Some(ctx.opts.runtime_cfg.persisted.whitelist_snapshot()),
                config: None,
                session_client_id: None,
                message: None,
                warnings: Vec::new(),
            },
            ControlRequest::WhitelistSet {
                apps,
                use_builtin_meeting_apps,
                disabled_builtin_apps,
                whitelist_trigger_hold_secs,
            } => super::commit_whitelist_control_mutation(
                ctx.opts,
                ctx.blacklist,
                ctx.meeting_detector,
                ctx.stop_requested,
                ipc_meta,
                |disk_cfg| {
                    if let Some(ref disabled) = disabled_builtin_apps {
                        disk_cfg.disabled_builtin_meeting_apps =
                            validate_builtin_meeting_keys(disabled)?;
                    }
                    disk_cfg.meeting_whitelist = apps.clone();
                    if let Some(use_builtin) = use_builtin_meeting_apps {
                        disk_cfg.use_builtin_meeting_apps = use_builtin;
                    }
                    if let Some(hold) = whitelist_trigger_hold_secs {
                        disk_cfg.whitelist_trigger_hold_secs = hold;
                    }
                    Ok(())
                },
            ),
            ControlRequest::WhitelistPatch(delta) => super::commit_whitelist_control_mutation(
                ctx.opts,
                ctx.blacklist,
                ctx.meeting_detector,
                ctx.stop_requested,
                ipc_meta,
                |disk_cfg| disk_cfg.apply_whitelist_delta(&delta),
            ),
            ControlRequest::ConfigGet => ControlResponse {
                ok: true,
                error: None,
                status: None,
                blacklist: None,
                whitelist: None,
                config: Some(ctx.opts.runtime_cfg.snapshot_with_blacklist_overrides(
                    &ctx.opts.extra_exclude_apps,
                    ctx.opts.no_default_blacklist,
                )),
                session_client_id: None,
                message: None,
                warnings: Vec::new(),
            },
            ControlRequest::ConfigSet(patch) => {
                if ipc_meta.is_some_and(ControlRequestMeta::is_expired_or_cancelled) {
                    return ControlResponse::err("config update timed out or client disconnected");
                }
                let lock_deadline = ipc_meta
                    .map(|m| m.deadline)
                    .unwrap_or_else(|| Instant::now() + Duration::from_secs(5));
                let cancelled_flag = ipc_meta.map(|m| m.cancelled.as_ref());
                let _lock = match ConfigDirLock::acquire_cancellable(
                    &ctx.opts.data_dir,
                    lock_deadline,
                    ctx.stop_requested,
                    cancelled_flag,
                ) {
                    Ok(l) => l,
                    Err(err) => {
                        return ControlResponse::err(format!("failed to lock config dir: {err:#}"));
                    }
                };
                if ipc_meta.is_some_and(ControlRequestMeta::is_expired_or_cancelled) {
                    return ControlResponse::err("config update timed out or client disconnected");
                }
                let prepared = match ctx.opts.runtime_cfg.prepare_live_patch(
                    &ctx.opts.data_dir,
                    &patch,
                    &ctx.opts.extra_exclude_apps,
                    ctx.opts.no_default_blacklist,
                ) {
                    Ok(prepared) => prepared,
                    Err(err) => {
                        return ControlResponse::err(format!("failed to update config: {err:#}"));
                    }
                };
                if ipc_meta.is_some_and(ControlRequestMeta::is_expired_or_cancelled) {
                    return ControlResponse::err("config update timed out or client disconnected");
                }
                match apply_windows_prepared_reload(ctx, prepared, true, None) {
                    Ok(outcome) => {
                        let warnings = outcome
                            .warnings
                            .iter()
                            .map(ConfigApplyWarning::summary)
                            .collect();
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: None,
                            whitelist: None,
                            config: Some(outcome.snapshot),
                            session_client_id: None,
                            message: Some(cli::CONFIG_UPDATED_MESSAGE.to_owned()),
                            warnings,
                        }
                    }
                    Err(err) => ControlResponse::err(format!("{err:#}")),
                }
            }
        }
    }

    fn dispatch_windows_runtime_command(
        cmd: RuntimeCommand,
        ctx: &mut WindowsDaemonControlState<'_>,
        cached_outbox: &mut crate::outbox::OutboxSummary,
        last_outbox_refresh: &mut Instant,
    ) -> bool {
        match cmd {
            RuntimeCommand::Start {
                title_hint,
                tags,
                meta,
                reply,
            } => {
                if meta.is_expired_or_cancelled(ctx.stop_requested) {
                    let _ = reply.send(Err(anyhow::anyhow!("start request expired or cancelled")));
                    return false;
                }
                let resp = handle_windows_daemon_control_request(
                    ControlRequest::Start { title_hint, tags },
                    ctx,
                    None,
                );
                let res = if resp.ok {
                    Ok(resp.session_client_id.unwrap_or_default())
                } else {
                    Err(anyhow::anyhow!(
                        resp.error.unwrap_or_else(|| "start failed".to_owned())
                    ))
                };
                let _ = reply.send(res);
                false
            }
            RuntimeCommand::Stop { meta, reply } => {
                if meta.is_expired_or_cancelled(ctx.stop_requested) {
                    let _ = reply.send(Err(anyhow::anyhow!("stop request expired or cancelled")));
                    return false;
                }
                let resp = handle_windows_daemon_control_request(ControlRequest::Stop, ctx, None);
                *cached_outbox = ctx.outbox.summary().unwrap_or_default();
                *last_outbox_refresh = Instant::now();
                let res = if resp.ok {
                    Ok(resp.session_client_id)
                } else {
                    Err(anyhow::anyhow!(
                        resp.error.unwrap_or_else(|| "stop failed".to_owned())
                    ))
                };
                let _ = reply.send(res);
                false
            }
            RuntimeCommand::ReloadConfig { meta, reply } => {
                if meta.is_expired_or_cancelled(ctx.stop_requested) {
                    let _ = reply.send(Err(anyhow::anyhow!("reload_config expired or cancelled")));
                    return false;
                }
                let res = (|| {
                    let _lock = ConfigDirLock::acquire_cancellable(
                        &ctx.opts.data_dir,
                        meta.deadline,
                        ctx.stop_requested,
                        Some(&meta.cancelled),
                    )?;
                    if meta.is_expired_or_cancelled(ctx.stop_requested) {
                        bail!("reload_config expired or cancelled while waiting for lock");
                    }
                    let prepared = ctx.opts.runtime_cfg.prepare_disk_reload(
                        &ctx.opts.data_dir,
                        &ctx.opts.extra_exclude_apps,
                        ctx.opts.no_default_blacklist,
                    )?;
                    apply_windows_prepared_reload(ctx, prepared, false, Some(&meta))
                })();
                let _ = reply.send(res);
                false
            }
            RuntimeCommand::ApplySettingsDelta { delta, meta, reply } => {
                if meta.is_expired_or_cancelled(ctx.stop_requested) {
                    let _ = reply.send(Err(anyhow::anyhow!(
                        "settings update expired or cancelled"
                    )));
                    return false;
                }
                let res = (|| {
                    let _lock = ConfigDirLock::acquire_cancellable(
                        &ctx.opts.data_dir,
                        meta.deadline,
                        ctx.stop_requested,
                        Some(&meta.cancelled),
                    )?;
                    if meta.is_expired_or_cancelled(ctx.stop_requested) {
                        bail!("settings update expired or cancelled while waiting for lock");
                    }
                    let prepared = ctx.opts.runtime_cfg.prepare_settings_delta(
                        &ctx.opts.data_dir,
                        &delta,
                        &ctx.opts.extra_exclude_apps,
                        ctx.opts.no_default_blacklist,
                    )?;
                    apply_windows_prepared_reload(ctx, prepared, true, Some(&meta))
                })();
                let _ = reply.send(res);
                false
            }
            RuntimeCommand::SetAutoDetect {
                enabled,
                meta,
                reply,
            } => {
                if meta.is_expired_or_cancelled(ctx.stop_requested) {
                    let _ = reply.send(Err(anyhow::anyhow!(
                        "set_auto_detect expired or cancelled"
                    )));
                    return false;
                }
                let res = (|| {
                    let _lock = ConfigDirLock::acquire_cancellable(
                        &ctx.opts.data_dir,
                        meta.deadline,
                        ctx.stop_requested,
                        Some(&meta.cancelled),
                    )?;
                    if meta.is_expired_or_cancelled(ctx.stop_requested) {
                        bail!("set_auto_detect expired or cancelled while waiting for lock");
                    }
                    let patch = ConfigPatch {
                        auto_detect: Some(enabled),
                        ..ConfigPatch::default()
                    };
                    let prepared = ctx.opts.runtime_cfg.prepare_live_patch(
                        &ctx.opts.data_dir,
                        &patch,
                        &ctx.opts.extra_exclude_apps,
                        ctx.opts.no_default_blacklist,
                    )?;
                    apply_windows_prepared_reload(ctx, prepared, true, Some(&meta))
                })();
                let _ = reply.send(res);
                false
            }
            RuntimeCommand::FlushOutbox {
                ignore_backoff,
                meta,
                reply,
            } => {
                if meta.is_expired_or_cancelled(ctx.stop_requested) {
                    let _ = reply.send(Err(anyhow::anyhow!("flush_outbox expired or cancelled")));
                    return false;
                }
                let res = if let Some(trigger_seq) =
                    ctx.uploader.try_trigger_with_options(ignore_backoff)
                {
                    Ok(trigger_seq)
                } else if ctx.opts.runtime_cfg.effective.server_url.is_some() {
                    Err(anyhow::anyhow!(
                        "background uploader worker is unavailable; restart recorder or retry saving server settings"
                    ))
                } else {
                    Err(anyhow::anyhow!(
                        "server_url is not configured; configure a server before flushing outbox"
                    ))
                };
                *cached_outbox = ctx.outbox.summary().unwrap_or_default();
                *last_outbox_refresh = Instant::now();
                let _ = reply.send(res);
                false
            }
            RuntimeCommand::RetryFailedOutbox { meta, reply } => {
                if meta.is_expired_or_cancelled(ctx.stop_requested) {
                    let _ = reply.send(Err(anyhow::anyhow!(
                        "retry_failed_outbox expired or cancelled"
                    )));
                    return false;
                }
                let res = (|| {
                    let reset_count = ctx.outbox.reset_failed_permanent()?;
                    let trigger_seq = if reset_count > 0 {
                        ctx.uploader.try_trigger_with_options(true)
                    } else {
                        None
                    };
                    Ok(RetryFailedOutboxOutcome {
                        reset_count,
                        trigger_seq,
                    })
                })();
                *cached_outbox = ctx.outbox.summary().unwrap_or_default();
                *last_outbox_refresh = Instant::now();
                let _ = reply.send(res);
                false
            }
            RuntimeCommand::UpdateSessionMetadata {
                session_client_id,
                title_hint,
                tags,
                meta,
                reply,
            } => {
                if meta.is_expired_or_cancelled(ctx.stop_requested) {
                    let _ = reply.send(Err(anyhow::anyhow!(
                        "update_session_metadata expired or cancelled"
                    )));
                    return false;
                }
                let res =
                    update_windows_session_metadata(ctx, session_client_id, title_hint, tags);
                let _ = reply.send(res);
                false
            }
            RuntimeCommand::MarkSummaryNotified { session_id } => {
                ctx.uploader.mark_summary_notified(session_id);
                false
            }
            RuntimeCommand::MarkEchoTipNotified { session_id } => {
                ctx.uploader.mark_echo_tip_notified(session_id);
                false
            }
            RuntimeCommand::RefreshTcc { meta, reply } => {
                if !meta.is_expired_or_cancelled(ctx.stop_requested) {
                    let _ = reply.send(None);
                }
                false
            }
            RuntimeCommand::RetryCapture { meta, reply } => {
                if meta.is_expired_or_cancelled(ctx.stop_requested) {
                    let _ = reply.send(Err(anyhow::anyhow!("retry_capture expired or cancelled")));
                    return false;
                }
                let res = if let Some(ref mut cap) = *ctx.active_capture {
                    if cap.mixer_handle.is_finished() {
                        Err(anyhow::anyhow!("active capture mixer is no longer running"))
                    } else if !cap.has_live_mic_stream() {
                        let summary = ctx
                            .process_watcher
                            .latest_summary()
                            .resolved_for_detector(
                                ctx.meeting_detector.config(),
                                ctx.meeting_detector.active_target().as_ref(),
                            );
                        match cap.rebuild_mic_stream(
                            Instant::now(),
                            summary.active_meeting_capture_device_id.clone(),
                            "manual_retry",
                        ) {
                            Ok(()) if cap.has_live_mic_stream() => {
                                record_capture_ready_and_reconcile_auto_start(
                                    ctx.alerts,
                                    ctx.capture_availability,
                                    ctx.opts.runtime_cfg.effective.auto_detect,
                                    ctx.state_machine.state(),
                                    ctx.meeting_detector,
                                    ctx.failed_auto_start_target,
                                );
                                *ctx.mic_alert_dismissed = false;
                                Ok(RetryCaptureOutcome::CaptureReady)
                            }
                            Ok(()) => {
                                let err = anyhow::anyhow!(
                                    "microphone stream was invalidated immediately after rebuild"
                                );
                                record_capture_start_failure(
                                    ctx.alerts,
                                    ctx.capture_availability,
                                    &err,
                                    "Capture Start Failed",
                                );
                                Err(err)
                            }
                            Err(err) => {
                                record_capture_start_failure(
                                    ctx.alerts,
                                    ctx.capture_availability,
                                    &err,
                                    "Capture Start Failed",
                                );
                                Err(err)
                            }
                        }
                    } else {
                        record_capture_ready_and_reconcile_auto_start(
                            ctx.alerts,
                            ctx.capture_availability,
                            ctx.opts.runtime_cfg.effective.auto_detect,
                            ctx.state_machine.state(),
                            ctx.meeting_detector,
                            ctx.failed_auto_start_target,
                        );
                        *ctx.mic_alert_dismissed = false;
                        Ok(RetryCaptureOutcome::CaptureReady)
                    }
                } else if ctx.opts.runtime_cfg.effective.auto_detect
                    && ctx.opts.runtime_cfg.effective.preroll_secs > 0
                {
                    let summary = ctx
                        .process_watcher
                        .latest_summary()
                        .resolved_for_detector(
                            ctx.meeting_detector.config(),
                            ctx.meeting_detector.active_target().as_ref(),
                        );
                    match maybe_start_standby_capture(
                        ctx.opts,
                        ctx.blacklist,
                        &summary,
                        ctx.state_machine,
                        ctx.active_capture,
                    ) {
                        Ok(()) => {
                            if ctx.active_capture.as_ref().is_some_and(|cap| {
                                cap.has_live_mic_stream() && !cap.mixer_handle.is_finished()
                            }) {
                                record_capture_ready_and_reconcile_auto_start(
                                    ctx.alerts,
                                    ctx.capture_availability,
                                    ctx.opts.runtime_cfg.effective.auto_detect,
                                    ctx.state_machine.state(),
                                    ctx.meeting_detector,
                                    ctx.failed_auto_start_target,
                                );
                                *ctx.mic_alert_dismissed = false;
                                Ok(RetryCaptureOutcome::CaptureReady)
                            } else {
                                Err(anyhow::anyhow!(
                                    "standby capture did not establish a live microphone stream"
                                ))
                            }
                        }
                        Err(err) => {
                            record_capture_start_failure(
                                ctx.alerts,
                                ctx.capture_availability,
                                &err,
                                "Standby Pre-Roll Unavailable",
                            );
                            Err(err)
                        }
                    }
                } else {
                    match probe_default_input_device() {
                        Ok(()) => {
                            record_input_endpoint_detected_and_reconcile_auto_start(
                                ctx.alerts,
                                ctx.capture_availability,
                                ctx.opts.runtime_cfg.effective.auto_detect,
                                ctx.state_machine.state(),
                                ctx.meeting_detector,
                                ctx.failed_auto_start_target,
                            );
                            *ctx.mic_alert_dismissed = false;
                            Ok(RetryCaptureOutcome::InputDeviceDetected)
                        }
                        Err(err) => {
                            record_capture_start_failure(
                                ctx.alerts,
                                ctx.capture_availability,
                                &err,
                                "Capture Start Failed",
                            );
                            Err(err)
                        }
                    }
                };
                if *ctx.capture_availability == CaptureAvailability::Ready {
                    *ctx.mic_alert_dismissed = false;
                }
                let _ = reply.send(res);
                false
            }
            RuntimeCommand::ResolveProbeToken {
                target_url,
                meta,
                reply,
            } => {
                if !meta.is_expired_or_cancelled(ctx.stop_requested) {
                    let tok = resolve_probe_token_for_url(ctx.opts, &target_url);
                    let _ = reply.send(tok);
                }
                false
            }
            RuntimeCommand::DismissAlerts => {
                ctx.alerts.clear();
                if *ctx.capture_availability == CaptureAvailability::NoInputDevice {
                    *ctx.mic_alert_dismissed = true;
                }
                false
            }
            RuntimeCommand::Shutdown => {
                ctx.stop_requested.store(true, Ordering::SeqCst);
                true
            }
        }
    }

    fn update_windows_session_metadata(
        ctx: &mut WindowsDaemonControlState<'_>,
        session_client_id: Option<String>,
        title_hint: Option<String>,
        tags: Option<Vec<String>>,
    ) -> Result<SessionMetadataUpdateOutcome> {
        let is_recording = matches!(
            ctx.state_machine.state(),
            RecorderState::Recording | RecorderState::RecoveringTap
        );
        if is_recording
            && let Some(ref cap) = *ctx.active_capture
            && let Some(ref active_sid) = cap.session_client_id
            && session_client_id
                .as_deref()
                .is_none_or(|target| target == active_sid)
            && cap
                .mixer_handle
                .update_session_metadata(title_hint.clone(), tags.clone())?
        {
            if let Some(ref t) = title_hint {
                let trimmed = t.trim().to_owned();
                ctx.opts.active_recording_title = (!trimmed.is_empty()).then_some(trimmed);
            }
            if let Some(ref tl) = tags {
                ctx.opts.active_recording_tags = tl
                    .iter()
                    .map(|s| s.trim().to_owned())
                    .filter(|s| !s.is_empty())
                    .collect();
            }
            return Ok(SessionMetadataUpdateOutcome {
                target: SessionMetadataUpdateTarget::ActiveRecording,
                session_client_id: active_sid.clone(),
                server_session_id: None,
            });
        }
        let outcome = apply_non_recording_session_metadata_update(
            session_client_id.as_deref(),
            title_hint,
            tags,
            ctx.outbox,
            ctx.sealer,
            ctx.uploader,
        )?;
        ctx.uploader.refresh_recent_uploads();
        Ok(outcome)
    }

    #[allow(clippy::too_many_arguments)]
    fn build_windows_status_snapshot(
        opts: &DaemonOptions,
        state_machine: &StateMachine,
        active_capture: &Option<ActiveWindowsCapture>,
        outbox: &Outbox,
        outbox_summary: &crate::outbox::OutboxSummary,
        uploader_status: &UploaderStatusSnapshot,
        sealer_pending: usize,
        sealer: Option<&SealingHandle>,
        audio_snapshots: &[crate::detect::AudioProcessSnapshot],
        blacklist: &BlacklistConfig,
        ipc_endpoint: &str,
        ipc_listening: bool,
        alerts: &[PlatformAlert],
        capture_availability: CaptureAvailability,
        loopback_token_discovered: bool,
    ) -> RuntimeStatusSnapshot {
        let audio_process_count = audio_snapshots.len();
        let active_audio_apps =
            build_active_audio_apps_snapshot(audio_snapshots, &opts.detector_config, blacklist);
        let (active_app, dur_sec, active_session_id, loopback_mode, excluded_pid) =
            match active_capture.as_ref() {
                Some(cap)
                    if matches!(
                        state_machine.state(),
                        RecorderState::Recording | RecorderState::RecoveringTap
                    ) =>
                {
                    let mode = cap.fallback_machine.mode();
                    let active_excluded = (mode == WindowsLoopbackMode::ProcessLoopback)
                        .then_some(cap.applied_excluded_pid);
                    (
                        cap.active_meeting_app.clone(),
                        cap.recording_duration_sec(),
                        cap.session_client_id.clone(),
                        Some(mode.to_string()),
                        active_excluded,
                    )
                }
                Some(cap) => {
                    let mode = cap.fallback_machine.mode();
                    let active_excluded = (mode == WindowsLoopbackMode::ProcessLoopback)
                        .then_some(cap.applied_excluded_pid);
                    (None, 0.0, None, Some(mode.to_string()), active_excluded)
                }
                None => (None, 0.0, None, None, None),
            };
        let explicit_or_persisted_token =
            super::auth_token_is_configured(opts.runtime_cfg.effective.auth_token.as_deref());
        let effective_loopback_discovered =
            !explicit_or_persisted_token && loopback_token_discovered;
        let recent_session = sealer.and_then(|s| {
            resolve_recent_session_ref(
                opts,
                active_session_id.as_deref(),
                active_app.as_deref(),
                outbox,
                s,
                &uploader_status.recent_uploads,
            )
        });
        let outbox_last_error = outbox_summary.last_error.clone().or_else(|| {
            if outbox_summary.pending > 0 || outbox_summary.failed_permanent > 0 {
                uploader_status
                    .last_flush
                    .as_ref()
                    .and_then(|f| f.last_error_kind.clone())
            } else {
                None
            }
        });
        RuntimeStatusSnapshot {
            state: state_machine.state().to_string(),
            active_meeting_app: active_app,
            recording_duration_sec: dur_sec,
            outbox_pending: outbox_summary.pending,
            outbox_failed: outbox_summary.failed_permanent,
            outbox_flushing: uploader_status.flushing,
            active_upload: uploader_status.active_upload.clone(),
            outbox_last_error,
            last_outbox_flush: uploader_status.last_flush.clone(),
            recent_uploads: uploader_status.recent_uploads.clone(),
            recent_session,
            config_revision: opts.config_revision,
            server_configured: opts.runtime_cfg.effective.server_url.is_some(),
            server_url: opts.runtime_cfg.effective.server_url.clone(),
            server_url_override_active: opts.runtime_cfg.server_url_override_active,
            auth_token_configured: explicit_or_persisted_token || effective_loopback_discovered,
            loopback_token_discovered: effective_loopback_discovered,
            auth_token_override_active: opts.runtime_cfg.auth_token_override_active,
            auth_token_revision: opts.runtime_cfg.auth_token_revision,
            auto_detect: opts.runtime_cfg.effective.auto_detect,
            data_dir: opts.data_dir.clone(),
            ipc_endpoint: ipc_endpoint.to_owned(),
            ipc_listening,
            active_session_id,
            background_sealing_count: sealer_pending,
            audio_process_count,
            drift_compensation: opts.drift_compensation,
            watchdog_stall_timeout_secs: opts.watchdog_config.stall_timeout.as_secs_f64(),
            watchdog_zero_timeout_secs: opts.watchdog_config.zero_timeout.as_secs_f64(),
            watchdog_debounce_secs: opts.watchdog_config.debounce_duration.as_secs_f64(),
            windows_loopback_mode: loopback_mode,
            windows_excluded_pid: excluded_pid,
            alerts: alerts.to_vec(),
            capture_availability,
            macos_tcc: None,
            active_audio_apps,
        }
    }

    pub(super) fn run_windows_daemon_loop(
        startup: RuntimeStartupArgs,
        stop_requested: Arc<AtomicBool>,
        cmd_rx: mpsc::Receiver<RuntimeCommand>,
        shared: Option<Arc<RuntimeShared>>,
        ready_tx: Option<mpsc::SyncSender<Result<()>>>,
    ) -> Result<()> {
        let mut ready_tx = ready_tx;
        let init_res: Result<_> = (|| {
            if stop_requested.load(Ordering::Acquire) {
                bail!("startup cancelled by termination signal");
            }
            // Acquire exclusive control pipe BEFORE running crash recovery so duplicate
            // daemon launches fail fast without racing on staging/outbox files.
            let control_server = ControlServer::bind(&startup.data_dir)?;
            let recovery = recover_incomplete_sessions(&startup.data_dir)?;
            log_recovery_report(&recovery);

            let runtime_cfg = {
                let _lock = ConfigDirLock::acquire_cancellable(
                    &startup.data_dir,
                    Instant::now() + Duration::from_secs(3600),
                    &stop_requested,
                    None,
                )?;
                let runtime = ResolvedRuntimeArgs::from_cli(
                    Some(startup.data_dir.clone()),
                    startup.server_url,
                    startup.auth_token,
                    false,
                )?;
                DaemonRuntimeConfig::from_runtime(&runtime, startup.overrides)?
            };
            if stop_requested.load(Ordering::Acquire) {
                bail!("startup cancelled by termination signal");
            }
            let end_grace_period =
                validate_positive_duration("end_grace_secs", runtime_cfg.effective.end_grace_secs)?;
            let blacklist = runtime_cfg
                .persisted
                .to_blacklist_config(&startup.extra_exclude_apps, startup.no_default_blacklist);
            let detector_config = runtime_cfg
                .effective
                .to_detector_config(end_grace_period, &blacklist);
            let opts = DaemonOptions {
                data_dir: startup.data_dir,
                sample_rate: startup.sample_rate,
                drift_compensation: startup.drift_compensation,
                watchdog_config: startup.watchdog_config,
                extra_exclude_apps: startup.extra_exclude_apps,
                no_default_blacklist: startup.no_default_blacklist,
                detector_config,
                runtime_cfg,
                config_revision: 1,
                focus_window_callback: startup.focus_window_callback,
                active_recording_title: None,
                active_recording_tags: Vec::new(),
            };

            let outbox = Outbox::new(opts.data_dir.clone());

            let initial_uploader =
                build_uploader_for_config(&opts.runtime_cfg.effective, &opts.data_dir)?;
            let uploader = UploaderHandle::spawn(opts.data_dir.clone(), initial_uploader)?;
            let sealer = SealingHandle::spawn(opts.data_dir.clone(), uploader.trigger_sender())?;
            if !recovery.recovered.is_empty() {
                uploader.trigger();
            }

            let process_watcher = WindowsAudioProcessWatcher::start(DEFAULT_HAL_DEBOUNCE)
                .context("failed to start Windows IAudioSessionManager2 process watcher")?;
            let meeting_detector = MeetingDetector::new(opts.detector_config.clone());
            let state_machine = StateMachine::new();
            Ok((
                control_server,
                opts,
                outbox,
                blacklist,
                uploader,
                sealer,
                process_watcher,
                meeting_detector,
                state_machine,
            ))
        })();

        let (
            control_server,
            mut opts,
            outbox,
            mut blacklist,
            mut uploader,
            sealer,
            mut process_watcher,
            mut meeting_detector,
            mut state_machine,
        ) = match init_res {
            Ok(state) => state,
            Err(err) => {
                if let Some(tx) = ready_tx.take() {
                    let _ = tx.send(Err(anyhow::anyhow!("{err:#}")));
                }
                return Err(err);
            }
        };

        let mut active_capture: Option<ActiveWindowsCapture> = None;
        let mut alerts: Vec<PlatformAlert> = Vec::new();
        let mut capture_availability = CaptureAvailability::Ready;
        let mut mic_alert_dismissed = false;
        let mut failed_auto_start_target: Option<crate::detect::rules::ActiveMeetingTarget> = None;
        let ipc_endpoint = control_server.socket_path().display().to_string();

        let initial_summary = process_watcher
            .latest_summary()
            .resolved_for_detector(meeting_detector.config(), None);
        if opts.runtime_cfg.effective.auto_detect && opts.runtime_cfg.effective.preroll_secs > 0 {
            if let Err(err) = maybe_start_standby_capture(
                &opts,
                &blacklist,
                &initial_summary,
                &mut state_machine,
                &mut active_capture,
            ) {
                eprintln!(
                    "daemon: warning: failed to start standby pre-roll capture: {err:#}; continuing in idle state"
                );
                record_capture_start_failure(
                    &mut alerts,
                    &mut capture_availability,
                    &err,
                    "Standby Pre-Roll Unavailable",
                );
            } else {
                record_capture_ready(&mut alerts, &mut capture_availability);
            }
        } else {
            match probe_default_input_device() {
                Ok(()) => capture_availability = CaptureAvailability::Ready,
                Err(err) if is_no_input_device_error(&err) => {
                    capture_availability = CaptureAvailability::NoInputDevice;
                    if opts.runtime_cfg.effective.auto_detect {
                        upsert_alert(
                            &mut alerts,
                            classify_capture_start_error(&err, "Standby Pre-Roll Unavailable"),
                        );
                    }
                }
                Err(_) => {}
            }
        }

        let mut cached_outbox = if shared.is_some() {
            outbox.summary().unwrap_or_default()
        } else {
            Default::default()
        };
        let mut cached_loopback_token_discovered = is_loopback_token_discovered(&opts);
        let mut last_outbox_refresh = Instant::now();
        let mut last_snapshot_publish = Instant::now();
        let mut last_sealing_count = sealer.pending_count();
        let mut last_uploader_state_version = uploader.state_version();
        let mut last_config_stamp = read_config_file_stamp(&opts.data_dir);
        sync_upload_alerts(&mut alerts, &cached_outbox, None);

        if let Some(ref sh) = shared {
            let uploader_status = uploader.status_snapshot();
            sh.publish(build_windows_status_snapshot(
                &opts,
                &state_machine,
                &active_capture,
                &outbox,
                &cached_outbox,
                &uploader_status,
                sealer.pending_count(),
                Some(&sealer),
                process_watcher.latest_snapshots(),
                &blacklist,
                &ipc_endpoint,
                true,
                &alerts,
                capture_availability,
                cached_loopback_token_discovered,
            ));
        }
        if let Some(tx) = ready_tx.take() {
            let _ = tx.send(Ok(()));
        }

        eprintln!(
            "daemon started (windows): data_dir={} pipe={} state={} auto_detect={} chunk_secs={} server_configured={}",
            opts.data_dir.display(),
            control_server.socket_path().display(),
            state_machine.state(),
            opts.runtime_cfg.effective.auto_detect,
            opts.runtime_cfg.effective.chunk_secs,
            opts.runtime_cfg.effective.server_url.is_some(),
        );

        while !stop_requested.load(Ordering::Acquire) {
            let now = Instant::now();
            let mut force_publish = false;
            match process_watcher.poll_changes(now) {
                Ok(Some(_)) => {
                    force_publish = true;
                }
                Ok(None) => {}
                Err(err) => {
                    eprintln!("daemon: warning: failed to refresh Windows audio sessions: {err:#}");
                }
            }

            while let Ok(cmd) = cmd_rx.try_recv() {
                force_publish = true;
                let mut ctx = WindowsDaemonControlState {
                    opts: &mut opts,
                    outbox: &outbox,
                    blacklist: &mut blacklist,
                    uploader: &mut uploader,
                    sealer: &sealer,
                    process_watcher: &process_watcher,
                    meeting_detector: &mut meeting_detector,
                    state_machine: &mut state_machine,
                    active_capture: &mut active_capture,
                    stop_requested: &stop_requested,
                    alerts: &mut alerts,
                    capture_availability: &mut capture_availability,
                    mic_alert_dismissed: &mut mic_alert_dismissed,
                    failed_auto_start_target: &mut failed_auto_start_target,
                };
                if dispatch_windows_runtime_command(
                    cmd,
                    &mut ctx,
                    &mut cached_outbox,
                    &mut last_outbox_refresh,
                ) {
                    break;
                }
            }

            if stop_requested.load(Ordering::Acquire) {
                break;
            }

            control_server.poll_once_with_meta(|req, meta| {
                force_publish = true;
                let mut ctx = WindowsDaemonControlState {
                    opts: &mut opts,
                    outbox: &outbox,
                    blacklist: &mut blacklist,
                    uploader: &mut uploader,
                    sealer: &sealer,
                    process_watcher: &process_watcher,
                    meeting_detector: &mut meeting_detector,
                    state_machine: &mut state_machine,
                    active_capture: &mut active_capture,
                    stop_requested: &stop_requested,
                    alerts: &mut alerts,
                    capture_availability: &mut capture_availability,
                    mic_alert_dismissed: &mut mic_alert_dismissed,
                    failed_auto_start_target: &mut failed_auto_start_target,
                };
                handle_windows_daemon_control_request(req, &mut ctx, Some(&meta))
            });

            let raw_summary = process_watcher.latest_summary();
            let defer_standby_eval = state_machine.state() == RecorderState::StandbyPreRoll
                && process_watcher.has_pending_change();
            let active_is_auto_recording = active_capture
                .as_ref()
                .is_some_and(|cap| !cap.manual_recording);
            let eval_opt = if should_evaluate_meeting_detector(
                opts.runtime_cfg.effective.auto_detect,
                state_machine.state(),
                active_is_auto_recording,
                defer_standby_eval,
            ) {
                Some(meeting_detector.evaluate(
                    now,
                    &raw_summary.snapshots,
                    raw_summary.bluetooth_hfp_active,
                ))
            } else {
                None
            };
            let preferred_target = eval_opt
                .as_ref()
                .and_then(|ev| {
                    ev.event
                        .as_ref()
                        .and_then(MeetingEvent::active_target)
                        .or_else(|| ev.state.active_target())
                })
                .or_else(|| meeting_detector.active_target());
            let summary = raw_summary
                .resolved_for_detector(meeting_detector.config(), preferred_target.as_ref());
            if let Some(eval) = eval_opt {
                match eval.event {
                    Some(ref ev @ MeetingEvent::MeetingStarted { .. })
                        if opts.runtime_cfg.effective.auto_detect =>
                    {
                        let app_label = ev.source_app_label();
                        let (target_bundle, app_name_hint) = match ev {
                            MeetingEvent::MeetingStarted {
                                bundle_id,
                                app_name,
                                ..
                            } => (Some(bundle_id.as_str()), Some(app_name.as_str())),
                            _ => (None, None),
                        };
                        let auto_title = resolve_auto_title_hint(
                            &opts,
                            process_watcher.latest_snapshots(),
                            target_bundle,
                            app_name_hint,
                        );
                        let mut chunk_cfg = ChunkedSessionConfig::new(
                            opts.data_dir.clone(),
                            &app_label,
                            opts.sample_rate,
                            opts.runtime_cfg.effective.chunk_secs,
                        );
                        chunk_cfg.title_hint = auto_title.clone();
                        opts.active_recording_title = auto_title;
                        opts.active_recording_tags.clear();
                        let sid = chunk_cfg.session_client_id.clone();
                        if state_machine.state() == RecorderState::StandbyPreRoll
                            && let Some(ref mut cap) = active_capture
                        {
                            if let Err(err) = cap.ensure_live_mic_before_promote(now, &summary) {
                                eprintln!(
                                    "daemon: cannot promote standby pre-roll for {app_label} without a live microphone: {err:#}"
                                );
                                if is_no_input_device_error(&err) {
                                    failed_auto_start_target = ev.active_target();
                                }
                                record_capture_start_failure(
                                    &mut alerts,
                                    &mut capture_availability,
                                    &err,
                                    "Auto-Record Promotion Failed",
                                );
                                force_publish = true;
                            } else {
                                match cap.mixer_handle.promote_to_chunked_cancellable(
                                    chunk_cfg,
                                    Arc::clone(&stop_requested),
                                ) {
                                    Ok(Some(flushed)) => {
                                        let _ = state_machine.promote_to_recording();
                                        cap.session_client_id = Some(sid.clone());
                                        cap.active_meeting_app = Some(app_label.clone());
                                        cap.manual_recording = false;
                                        failed_auto_start_target = None;
                                        record_capture_ready(
                                            &mut alerts,
                                            &mut capture_availability,
                                        );
                                        mic_alert_dismissed = false;
                                        clear_alert(
                                            &mut alerts,
                                            PlatformAlertKind::WindowsExtremeLoopbackConflict,
                                        );
                                        let _ = cap.on_promote_to_recording_with_status(
                                            now,
                                            &summary,
                                            &blacklist,
                                            &mut state_machine,
                                            &stop_requested,
                                            Some(&mut alerts),
                                            Some(&mut capture_availability),
                                            Some(&mut mic_alert_dismissed),
                                        );
                                        force_publish = true;
                                        eprintln!(
                                            "daemon: auto-detect promoted standby -> recording (app={app_label}, session={sid}, preroll_frames={flushed})"
                                        );
                                    }
                                    Ok(None) => {}
                                    Err(err) => {
                                        eprintln!(
                                            "daemon: failed to promote standby pre-roll for {app_label}: {err:#}"
                                        );
                                        if is_no_input_device_error(&err) {
                                            failed_auto_start_target = ev.active_target();
                                        }
                                        record_capture_start_failure(
                                            &mut alerts,
                                            &mut capture_availability,
                                            &err,
                                            "Auto-Record Promotion Failed",
                                        );
                                        force_publish = true;
                                    }
                                }
                            }
                        } else if state_machine.state() == RecorderState::Idle {
                            let fallback_cfg = FallbackConfig {
                                process_silence_threshold: opts.watchdog_config.zero_timeout,
                                ..FallbackConfig::default()
                            };
                            match ActiveWindowsCapture::start(
                                opts.sample_rate,
                                WindowsMixerStart::Chunked(chunk_cfg),
                                &summary,
                                &blacklist,
                                fallback_cfg,
                                Some(app_label.clone()),
                                false,
                            ) {
                                Ok(cap) => {
                                    let _ = state_machine.start_recording();
                                    active_capture = Some(cap);
                                    failed_auto_start_target = None;
                                    record_capture_ready(&mut alerts, &mut capture_availability);
                                    mic_alert_dismissed = false;
                                    clear_alert(
                                        &mut alerts,
                                        PlatformAlertKind::WindowsExtremeLoopbackConflict,
                                    );
                                    force_publish = true;
                                    eprintln!(
                                        "daemon: auto-detect started recording (app={app_label}, session={sid})"
                                    );
                                }
                                Err(err) => {
                                    eprintln!(
                                        "daemon: failed to start auto-detected recording: {err:#}"
                                    );
                                    if is_no_input_device_error(&err) {
                                        failed_auto_start_target = ev.active_target();
                                    }
                                    record_capture_start_failure(
                                        &mut alerts,
                                        &mut capture_availability,
                                        &err,
                                        "Auto-Record Failed",
                                    );
                                    force_publish = true;
                                }
                            }
                        }
                    }
                    Some(MeetingEvent::MeetingStarted { .. }) => {}
                    Some(MeetingEvent::MeetingEnded { app_id, .. }) => {
                        failed_auto_start_target = None;
                        let should_auto_stop = active_capture
                            .as_ref()
                            .is_some_and(|cap| !cap.manual_recording)
                            && matches!(
                                state_machine.state(),
                                RecorderState::Recording | RecorderState::RecoveringTap
                            );
                        if should_auto_stop && let Some(cap) = active_capture.take() {
                            match cap.stop_and_queue_seal(&mut state_machine, &sealer) {
                                Ok((stats, enqueued_background)) => {
                                    eprintln!(
                                        "daemon: auto-detect {} meeting (app={app_id}, frames={})",
                                        if enqueued_background {
                                            "queued background seal for"
                                        } else {
                                            "sealed"
                                        },
                                        stats.frames_written
                                    );
                                    if !opts.runtime_cfg.effective.auto_detect {
                                        meeting_detector.reset();
                                    }
                                    if !enqueued_background {
                                        uploader.trigger();
                                    }
                                    if let Err(err) = maybe_start_standby_capture(
                                        &opts,
                                        &blacklist,
                                        &summary,
                                        &mut state_machine,
                                        &mut active_capture,
                                    ) {
                                        eprintln!(
                                            "daemon: warning: failed to re-enter standby pre-roll: {err:#}"
                                        );
                                        if is_no_input_device_error(&err)
                                            || capture_availability
                                                == CaptureAvailability::NoInputDevice
                                        {
                                            record_capture_start_failure(
                                                &mut alerts,
                                                &mut capture_availability,
                                                &err,
                                                "Standby Pre-Roll Unavailable",
                                            );
                                        }
                                    } else if active_capture
                                        .as_ref()
                                        .is_some_and(ActiveWindowsCapture::has_live_mic_stream)
                                    {
                                        record_capture_ready_and_reconcile_auto_start(
                                            &mut alerts,
                                            &mut capture_availability,
                                            opts.runtime_cfg.effective.auto_detect,
                                            state_machine.state(),
                                            &mut meeting_detector,
                                            &mut failed_auto_start_target,
                                        );
                                        mic_alert_dismissed = false;
                                    }
                                    if shared.is_some() {
                                        cached_outbox = outbox.summary().unwrap_or_default();
                                        last_outbox_refresh = Instant::now();
                                    }
                                    force_publish = true;
                                }
                                Err(err) => {
                                    eprintln!(
                                        "daemon: failed to seal auto-detected meeting: {err:#}"
                                    );
                                }
                            }
                        }
                    }
                    None => {}
                }
            }

            if let Some(ref mut cap) = active_capture {
                if cap.mixer_handle.is_finished() {
                    if let Some(finished_cap) = active_capture.take() {
                        let sealed_for_upload =
                            match finished_cap.stop_and_queue_seal(&mut state_machine, &sealer) {
                                Ok((_, enqueued_background)) => !enqueued_background,
                                Err(err) => {
                                    eprintln!("daemon: mixer exited unexpectedly: {err:#}");
                                    false
                                }
                            };
                        if !opts.runtime_cfg.effective.auto_detect {
                            meeting_detector.reset();
                        }
                        if sealed_for_upload {
                            uploader.trigger();
                        }
                        if let Err(err) = maybe_start_standby_capture(
                            &opts,
                            &blacklist,
                            &summary,
                            &mut state_machine,
                            &mut active_capture,
                        ) {
                            eprintln!(
                                "daemon: warning: failed to re-enter standby pre-roll after mixer exit: {err:#}"
                            );
                            if is_no_input_device_error(&err)
                                || capture_availability == CaptureAvailability::NoInputDevice
                            {
                                record_capture_start_failure(
                                    &mut alerts,
                                    &mut capture_availability,
                                    &err,
                                    "Standby Pre-Roll Unavailable",
                                );
                            }
                        } else if active_capture
                            .as_ref()
                            .is_some_and(ActiveWindowsCapture::has_live_mic_stream)
                        {
                            record_capture_ready_and_reconcile_auto_start(
                                &mut alerts,
                                &mut capture_availability,
                                opts.runtime_cfg.effective.auto_detect,
                                state_machine.state(),
                                &mut meeting_detector,
                                &mut failed_auto_start_target,
                            );
                            mic_alert_dismissed = false;
                        }
                        if shared.is_some() {
                            cached_outbox = outbox.summary().unwrap_or_default();
                            last_outbox_refresh = Instant::now();
                        }
                        force_publish = true;
                    }
                } else {
                    let prev_alerts = alerts.clone();
                    let prev_avail = capture_availability;
                    if let Err(err) = cap.tick_with_status(
                        now,
                        &summary,
                        &blacklist,
                        &mut state_machine,
                        &stop_requested,
                        Some(&mut alerts),
                        Some(&mut capture_availability),
                        Some(&mut mic_alert_dismissed),
                    ) {
                        eprintln!("daemon: Windows capture tick warning: {err:#}");
                    }
                    if cap.has_live_mic_stream()
                        && (capture_availability == CaptureAvailability::NoInputDevice
                            || failed_auto_start_target.is_some())
                    {
                        record_capture_ready_and_reconcile_auto_start(
                            &mut alerts,
                            &mut capture_availability,
                            opts.runtime_cfg.effective.auto_detect,
                            state_machine.state(),
                            &mut meeting_detector,
                            &mut failed_auto_start_target,
                        );
                    }
                    if capture_availability == CaptureAvailability::Ready {
                        mic_alert_dismissed = false;
                    }
                    if alerts != prev_alerts || capture_availability != prev_avail {
                        force_publish = true;
                    }
                }
            }

            // Only refresh UI outbox summary periodically when a desktop consumer is attached.
            if let Some(ref sh) = shared {
                let sealing_now = sealer.pending_count();
                let uploader_state_version = uploader.state_version();
                if sealing_now != last_sealing_count
                    || uploader_state_version != last_uploader_state_version
                {
                    last_sealing_count = sealing_now;
                    last_uploader_state_version = uploader_state_version;
                    cached_outbox = outbox.summary().unwrap_or_default();
                    let up_snap = uploader.status_snapshot();
                    sync_upload_alerts(&mut alerts, &cached_outbox, up_snap.last_flush.as_ref());
                    last_outbox_refresh = now;
                    force_publish = true;
                } else if now.saturating_duration_since(last_outbox_refresh)
                    >= OUTBOX_REFRESH_INTERVAL
                {
                    cached_outbox = outbox.summary().unwrap_or_default();
                    let next_discovered = is_loopback_token_discovered(&opts);
                    if next_discovered != cached_loopback_token_discovered {
                        cached_loopback_token_discovered = next_discovered;
                        force_publish = true;
                    }
                    let next_config_stamp = read_config_file_stamp(&opts.data_dir);
                    if next_config_stamp != last_config_stamp
                        && let Ok(_lock) = ConfigDirLock::acquire_cancellable(
                            &opts.data_dir,
                            Instant::now() + Duration::from_millis(250),
                            &stop_requested,
                            None,
                        )
                        && let Ok(prepared) = opts.runtime_cfg.prepare_disk_reload(
                            &opts.data_dir,
                            &opts.extra_exclude_apps,
                            opts.no_default_blacklist,
                        )
                    {
                        let loaded_stamp = read_config_file_stamp(&opts.data_dir);
                        let mut ctx = WindowsDaemonControlState {
                            opts: &mut opts,
                            outbox: &outbox,
                            blacklist: &mut blacklist,
                            uploader: &mut uploader,
                            sealer: &sealer,
                            process_watcher: &process_watcher,
                            meeting_detector: &mut meeting_detector,
                            state_machine: &mut state_machine,
                            active_capture: &mut active_capture,
                            stop_requested: &stop_requested,
                            alerts: &mut alerts,
                            capture_availability: &mut capture_availability,
                            mic_alert_dismissed: &mut mic_alert_dismissed,
                            failed_auto_start_target: &mut failed_auto_start_target,
                        };
                        if apply_windows_prepared_reload(&mut ctx, prepared, false, None).is_ok() {
                            last_config_stamp = loaded_stamp;
                            force_publish = true;
                        }
                    }
                    last_outbox_refresh = now;
                }

                let refresh_interval = if matches!(
                    state_machine.state(),
                    RecorderState::Recording | RecorderState::RecoveringTap
                ) {
                    SNAPSHOT_RECORDING_REFRESH_INTERVAL
                } else {
                    SNAPSHOT_IDLE_REFRESH_INTERVAL
                };
                if force_publish
                    || now.saturating_duration_since(last_snapshot_publish) >= refresh_interval
                {
                    let uploader_status = uploader.status_snapshot();
                    sh.publish(build_windows_status_snapshot(
                        &opts,
                        &state_machine,
                        &active_capture,
                        &outbox,
                        &cached_outbox,
                        &uploader_status,
                        sealing_now,
                        Some(&sealer),
                        process_watcher.latest_snapshots(),
                        &blacklist,
                        &ipc_endpoint,
                        true,
                        &alerts,
                        capture_availability,
                        cached_loopback_token_discovered,
                    ));
                    last_snapshot_publish = now;
                }
            }

            let tick_deadline = Instant::now() + Duration::from_millis(25);
            while !stop_requested.load(Ordering::Acquire) {
                let remaining = tick_deadline.saturating_duration_since(Instant::now());
                if remaining.is_zero() {
                    break;
                }
                let slice = remaining.min(Duration::from_millis(15));
                let handled_ipc = control_server.poll_wait_cancellable_with_meta(
                    slice,
                    &stop_requested,
                    |req, meta| {
                        let mut ctx = WindowsDaemonControlState {
                            opts: &mut opts,
                            outbox: &outbox,
                            blacklist: &mut blacklist,
                            uploader: &mut uploader,
                            sealer: &sealer,
                            process_watcher: &process_watcher,
                            meeting_detector: &mut meeting_detector,
                            state_machine: &mut state_machine,
                            active_capture: &mut active_capture,
                            stop_requested: &stop_requested,
                            alerts: &mut alerts,
                            capture_availability: &mut capture_availability,
                            mic_alert_dismissed: &mut mic_alert_dismissed,
                            failed_auto_start_target: &mut failed_auto_start_target,
                        };
                        handle_windows_daemon_control_request(req, &mut ctx, Some(&meta))
                    },
                );
                if handled_ipc {
                    last_config_stamp = read_config_file_stamp(&opts.data_dir);
                    cached_loopback_token_discovered = is_loopback_token_discovered(&opts);
                    if let Some(ref sh) = shared {
                        let uploader_status = uploader.status_snapshot();
                        sh.publish(build_windows_status_snapshot(
                            &opts,
                            &state_machine,
                            &active_capture,
                            &outbox,
                            &cached_outbox,
                            &uploader_status,
                            sealer.pending_count(),
                            Some(&sealer),
                            process_watcher.latest_snapshots(),
                            &blacklist,
                            &ipc_endpoint,
                            true,
                            &alerts,
                            capture_availability,
                            cached_loopback_token_discovered,
                        ));
                        last_snapshot_publish = Instant::now();
                    }
                    break;
                }
                if let Ok(cmd) = cmd_rx.try_recv() {
                    let mut ctx = WindowsDaemonControlState {
                        opts: &mut opts,
                        outbox: &outbox,
                        blacklist: &mut blacklist,
                        uploader: &mut uploader,
                        sealer: &sealer,
                        process_watcher: &process_watcher,
                        meeting_detector: &mut meeting_detector,
                        state_machine: &mut state_machine,
                        active_capture: &mut active_capture,
                        stop_requested: &stop_requested,
                        alerts: &mut alerts,
                        capture_availability: &mut capture_availability,
                        mic_alert_dismissed: &mut mic_alert_dismissed,
                        failed_auto_start_target: &mut failed_auto_start_target,
                    };
                    let should_break = dispatch_windows_runtime_command(
                        cmd,
                        &mut ctx,
                        &mut cached_outbox,
                        &mut last_outbox_refresh,
                    );
                    last_config_stamp = read_config_file_stamp(&opts.data_dir);
                    cached_loopback_token_discovered = is_loopback_token_discovered(&opts);
                    if let Some(ref sh) = shared {
                        let uploader_status = uploader.status_snapshot();
                        sh.publish(build_windows_status_snapshot(
                            &opts,
                            &state_machine,
                            &active_capture,
                            &outbox,
                            &cached_outbox,
                            &uploader_status,
                            sealer.pending_count(),
                            Some(&sealer),
                            process_watcher.latest_snapshots(),
                            &blacklist,
                            &ipc_endpoint,
                            true,
                            &alerts,
                            capture_availability,
                            cached_loopback_token_discovered,
                        ));
                    }
                    if should_break {
                        break;
                    }
                    break;
                }
            }
        }

        if let Some(cap) = active_capture.take() {
            match cap.stop_and_queue_seal(&mut state_machine, &sealer) {
                Ok((stats, _)) => {
                    eprintln!(
                        "daemon: shutdown finalized active session (frames={})",
                        stats.frames_written
                    );
                }
                Err(err) => {
                    eprintln!("daemon: warning: shutdown seal failed: {err:#}");
                }
            }
        }

        drop(process_watcher);
        drop(control_server);
        sealer.shutdown_and_join();
        let mut final_uploader_status = uploader.status_snapshot();
        uploader.shutdown_and_join_bounded(UPLOADER_SHUTDOWN_GRACE);
        final_uploader_status.flushing = false;

        if let Some(ref sh) = shared {
            sh.publish(build_windows_status_snapshot(
                &opts,
                &state_machine,
                &active_capture,
                &outbox,
                &outbox.summary().unwrap_or_default(),
                &final_uploader_status,
                0,
                None,
                &[],
                &blacklist,
                &ipc_endpoint,
                false,
                &alerts,
                capture_availability,
                cached_loopback_token_discovered,
            ));
        }

        eprintln!("daemon stopped cleanly");
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn runtime_startup_args_debug_redacts_auth_token() {
        let mut args = RuntimeStartupArgs::new(PathBuf::from("/tmp/heard-debug-test"));
        args.auth_token = Some("very-secret-startup-token".to_owned());
        let formatted = format!("{args:?}");
        assert!(!formatted.contains("very-secret-startup-token"));
        assert!(formatted.contains("[REDACTED]"));
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn macos_zero_alert_only_clears_when_new_nonzero_samples_arrive() {
        let mut baseline = Some(100u64);
        assert!(
            !should_clear_macos_zero_alert(&mut baseline, 100),
            "historical nonzero_samples == baseline must not clear active silence alert"
        );
        assert_eq!(baseline, Some(100));
        assert!(
            should_clear_macos_zero_alert(&mut baseline, 101),
            "newly arriving nonzero samples must clear alert"
        );
        assert_eq!(baseline, None);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn rejected_discontinuity_keeps_empirical_rate_instead_of_lying_nominal() {
        use crate::capture::macos_tap::{EmpiricalSampleRateEstimator, TimestampSnapshot};

        let mut est = EmpiricalSampleRateEstimator::new();
        let mut ns = 1_000_000_000u64;
        let mut st = 0.0f64;
        for _ in 0..20 {
            let _ = est.observe(TimestampSnapshot {
                generation: 1,
                sample_time: st,
                host_time: ns,
                host_time_ns: ns,
            });
            ns += 25_000_000;
            st += 600.0;
        }
        assert_eq!(
            choose_effective_rate(48_000, est.current_rate_hz()).round() as u32,
            24_000
        );

        assert_eq!(
            est.observe(TimestampSnapshot {
                generation: 1,
                sample_time: 0.0,
                host_time: ns,
                host_time_ns: ns,
            }),
            None
        );
        assert_eq!(est.rejected_discontinuities(), 1);
        assert_eq!(
            choose_effective_rate(48_000, est.current_rate_hz()).round() as u32,
            24_000
        );
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn airpods_output_48k_to_24k_drop_keeps_stream_fallback_anchored_to_aggregate_48k() {
        let mut stream_fallback = 48_000u32;
        stream_fallback = update_stream_fallback_rate(stream_fallback, Some(48_000));
        assert_eq!(stream_fallback, 48_000);
        assert_eq!(
            choose_effective_rate(stream_fallback, None).round() as u32,
            48_000
        );

        stream_fallback = update_stream_fallback_rate(stream_fallback, Some(24_000));
        assert_eq!(stream_fallback, 24_000);
        assert_eq!(
            choose_effective_rate(stream_fallback, None).round() as u32,
            24_000
        );

        assert_eq!(update_stream_fallback_rate(48_000, None), 48_000);
        assert_eq!(update_stream_fallback_rate(48_000, Some(0)), 48_000);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn exclusion_sync_retries_on_failure_with_backoff_until_applied() {
        let t0 = Instant::now();
        let mut sync = ExclusionSyncState::new_applied(vec![99]);
        assert!(!sync.should_attempt(t0));

        sync.set_desired(vec![21, 99], t0);
        assert!(sync.should_attempt(t0));
        assert_eq!(sync.desired(), &[21, 99]);

        let d1 = sync.mark_failed(t0);
        assert_eq!(d1, Duration::from_millis(500));
        assert!(!sync.should_attempt(t0 + Duration::from_millis(499)));
        assert!(sync.should_attempt(t0 + Duration::from_millis(500)));

        let d2 = sync.mark_failed(t0 + Duration::from_millis(500));
        assert_eq!(d2, Duration::from_secs(1));
        assert!(!sync.should_attempt(t0 + Duration::from_millis(1_499)));
        assert!(sync.should_attempt(t0 + Duration::from_millis(1_500)));

        sync.mark_applied();
        assert!(!sync.should_attempt(t0 + Duration::from_secs(10)));
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn uploader_handle_reconfigure_is_non_blocking_under_stalled_http_server() {
        use crate::chunker::ChunkedSessionWriter;
        use std::net::TcpListener;

        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "heard-runtime-uploader-nonblock-test-{}-{id}",
            std::process::id()
        ));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let cfg = ChunkedSessionConfig::new(dir.clone(), "zoom", 8_000, 60);
        let mut writer = ChunkedSessionWriter::create(cfg).unwrap();
        writer.write_frame(100, -100).unwrap();
        writer.finish_and_seal().unwrap();

        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let accepted = Arc::new(AtomicBool::new(false));
        let release_server = Arc::new(AtomicBool::new(false));
        let accepted_bg = Arc::clone(&accepted);
        let release_bg = Arc::clone(&release_server);

        let mock_server = thread::spawn(move || {
            if let Ok((_stream, _)) = listener.accept() {
                accepted_bg.store(true, Ordering::Release);
                let deadline = Instant::now() + Duration::from_secs(2);
                while !release_bg.load(Ordering::Acquire) && Instant::now() < deadline {
                    thread::sleep(Duration::from_millis(10));
                }
            }
        });

        let mut stalled_cfg = UploaderConfig::new(format!("http://{addr}"), "tok-stalled");
        stalled_cfg.connect_timeout = Duration::from_secs(2);
        stalled_cfg.request_timeout = Duration::from_secs(2);
        stalled_cfg.await_100_timeout = Duration::from_millis(50);
        let stalled_uploader = Uploader::new(stalled_cfg).unwrap();

        let mut handle = UploaderHandle::spawn(dir.clone(), Some(stalled_uploader)).unwrap();
        assert!(handle.is_active());

        let wait_accept = Instant::now() + Duration::from_secs(3);
        while !accepted.load(Ordering::Acquire) && Instant::now() < wait_accept {
            thread::sleep(Duration::from_millis(5));
        }
        assert!(
            accepted.load(Ordering::Acquire),
            "mock server must accept upload connection to verify stalled reconfigure"
        );

        let t0 = Instant::now();
        handle.reconfigure(None).unwrap();
        let elapsed = t0.elapsed();
        assert!(!handle.is_active());
        assert!(
            elapsed < Duration::from_millis(100),
            "reconfigure must be non-blocking even while HTTP upload is stalled (took {:?})",
            elapsed
        );

        release_server.store(true, Ordering::Release);
        let _ = mock_server.join();
        handle.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn auto_detect_disabled_mid_recording_still_evaluates_meeting_ended() {
        assert!(should_evaluate_meeting_detector(
            false,
            RecorderState::Recording,
            true,
            false
        ));
        assert!(should_evaluate_meeting_detector(
            false,
            RecorderState::RecoveringTap,
            true,
            false
        ));
        assert!(!should_evaluate_meeting_detector(
            false,
            RecorderState::Recording,
            false,
            false
        ));
        assert!(!should_evaluate_meeting_detector(
            false,
            RecorderState::Idle,
            false,
            false
        ));
        assert!(!should_evaluate_meeting_detector(
            true,
            RecorderState::StandbyPreRoll,
            false,
            true
        ));
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn background_sealer_unblocks_stop_and_immediate_start_and_triggers_upload() {
        use ringbuf::traits::Producer;

        let dir = std::env::temp_dir().join(format!(
            "heard-runtime-bg-sealer-test-{}",
            std::process::id()
        ));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let (upload_tx, upload_rx) = mpsc::channel::<UploaderCommand>();
        let sealer = SealingHandle::spawn(dir.clone(), upload_tx).unwrap();
        assert_eq!(sealer.pending_count(), 0);

        let sr = 48_000u32;
        let frames = (sr as usize) * 5;
        let (mut mic_tx, mic_rx) = create_ring_buffer(frames + 4_096);
        let (mut sys_tx, sys_rx) = create_ring_buffer(frames + 4_096);
        let left: Vec<f32> = (0..frames).map(|i| ((i as f32) * 0.05).sin() * 0.4).collect();
        let right = vec![0.0f32; frames];
        assert_eq!(mic_tx.push_slice(&left), frames);
        assert_eq!(sys_tx.push_slice(&right), frames);

        let cfg1 = ChunkedSessionConfig::new(dir.clone(), "zoom", sr, 60);
        let sid1 = cfg1.session_client_id.clone();

        let armed1 = Arc::new(AtomicBool::new(true));
        let mut mixer_cfg = MixerConfig::new(sr, sr, sr);
        mixer_cfg.wall_clock_lag_threshold = Duration::from_secs(60);
        let handle1 =
            AudioMixerHandle::spawn_chunked(cfg1, mixer_cfg, mic_rx, sys_rx, armed1).unwrap();
        let wait_drain = Instant::now() + Duration::from_secs(3);
        while handle1.frames_written() < frames as u64 && Instant::now() < wait_drain {
            thread::sleep(Duration::from_millis(5));
        }

        let t_stop = Instant::now();
        let mut stats1 = handle1.stop_and_join_deferred().unwrap();
        let staged1 = stats1
            .pending_seal
            .take()
            .expect("chunked deferred stop must return staged session for background sealing");
        assert!(sealer.enqueue(staged1).unwrap());
        assert!(
            t_stop.elapsed() < Duration::from_millis(500),
            "stop + enqueue should return promptly without blocking on Opus sealing (took {:?})",
            t_stop.elapsed()
        );

        let wait_seal = Instant::now() + Duration::from_secs(10);
        while sealer.pending_count() > 0 && Instant::now() < wait_seal {
            thread::sleep(Duration::from_millis(10));
        }

        let cfg2 = ChunkedSessionConfig::new(dir.clone(), "feishu", sr, 60);
        let sid2 = cfg2.session_client_id.clone();
        let mut w2 = chunker::ChunkedSessionWriter::create(cfg2).unwrap();
        for i in 0..4_800i16 {
            w2.write_frame(i, 0).unwrap();
        }
        let staged2 = w2.finish_staging_for_seal().unwrap();
        assert!(sealer.enqueue(staged2).unwrap());

        sealer.shutdown_and_join();

        let mut triggers = 0usize;
        while let Ok(cmd) = upload_rx.try_recv() {
            if matches!(cmd, UploaderCommand::Trigger { .. }) {
                triggers += 1;
            }
        }
        assert_eq!(triggers, 2, "each background-sealed session must trigger uploader");

        let outbox = Outbox::new(dir.clone());
        let entries = outbox.list().unwrap();
        assert_eq!(entries.len(), 2);
        let sids: Vec<&str> = entries.iter().map(|e| e.session_client_id.as_str()).collect();
        assert!(sids.contains(&sid1.as_str()));
        assert!(sids.contains(&sid2.as_str()));
        for entry in &entries {
            assert_eq!(entry.meta.codec.as_deref(), Some("ogg_opus"));
            crate::encoder::validate_ogg_opus_file(&entry.audio_path).unwrap();
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn recorder_runtime_handle_delta_preserves_cli_revocation_and_startup_overrides() {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("hr-p1d-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let initial_disk = RecorderConfig {
            server_url: Some("http://127.0.0.1:19001".to_owned()),
            auth_token: Some("disk-token-old".to_owned()),
            retain_uploaded: false,
            auto_detect: false,
            ..RecorderConfig::default()
        };
        initial_disk.save(&dir).unwrap();
        let initial_fp = cli::credential_fingerprint(&initial_disk);

        let mut startup = RuntimeStartupArgs::new(dir.clone());
        startup.server_url = Some("http://127.0.0.1:19008".to_owned());
        startup.auth_token = Some("override-token".to_owned());
        let handle = RecorderRuntime::spawn(startup).unwrap();

        let snap0 = handle.status_snapshot();
        assert!(snap0.server_url_override_active);
        assert!(snap0.auth_token_override_active);

        let unrelated_delta = SettingsSaveDelta {
            patch: ConfigPatch {
                chunk_secs: Some(71),
                ..ConfigPatch::default()
            },
            expected_credential_fingerprint: Some(initial_fp.clone()),
            ..SettingsSaveDelta::default()
        };
        let after_unrelated = handle.apply_settings_delta(unrelated_delta).unwrap().snapshot;
        assert_eq!(after_unrelated.chunk_secs, 71);
        assert_eq!(
            after_unrelated.server_url.as_deref(),
            Some("http://127.0.0.1:19008"),
            "startup server_url override must stay active after editing chunk_secs"
        );
        let disk_after_unrelated = RecorderConfig::load(&dir).unwrap();
        assert_eq!(
            disk_after_unrelated.server_url.as_deref(),
            Some("http://127.0.0.1:19001"),
            "startup override must NOT be written back to config.json"
        );
        assert_eq!(
            disk_after_unrelated.auth_token.as_deref(),
            Some("disk-token-old")
        );

        let cli_clear = cli::try_send_control_request(
            &dir,
            &ControlRequest::ConfigSet(ConfigPatch {
                clear_server_url: true,
                retain_uploaded: Some(true),
                ..ConfigPatch::default()
            }),
        )
        .unwrap()
        .unwrap();
        assert!(cli_clear.ok);
        let cli_bl = cli::try_send_control_request(
            &dir,
            &ControlRequest::BlacklistSet {
                apps: vec!["com.example.private".to_owned()],
                use_default_blacklist: None,
                disabled_builtin_apps: None,
            },
        )
        .unwrap()
        .unwrap();
        assert!(cli_bl.ok);

        let stale_non_cred_delta = SettingsSaveDelta {
            patch: ConfigPatch {
                preroll_secs: Some(15),
                ..ConfigPatch::default()
            },
            expected_credential_fingerprint: Some(initial_fp.clone()),
            ..SettingsSaveDelta::default()
        };
        let after_stale = handle
            .apply_settings_delta(stale_non_cred_delta)
            .unwrap()
            .snapshot;
        assert_eq!(after_stale.preroll_secs, 15);
        assert_eq!(after_stale.server_url, None);
        assert!(!after_stale.auth_token_configured);
        assert!(after_stale.retain_uploaded);
        assert_eq!(after_stale.custom_blacklist, vec!["com.example.private"]);

        let disk_final = RecorderConfig::load(&dir).unwrap();
        assert_eq!(disk_final.server_url, None);
        assert_eq!(disk_final.auth_token, None);
        assert!(disk_final.retain_uploaded);
        assert_eq!(disk_final.custom_blacklist, vec!["com.example.private"]);

        let stale_cred_delta = SettingsSaveDelta {
            patch: ConfigPatch {
                server_url: Some("http://127.0.0.1:19002".to_owned()),
                ..ConfigPatch::default()
            },
            expected_credential_fingerprint: Some(initial_fp),
            ..SettingsSaveDelta::default()
        };
        assert!(
            handle.apply_settings_delta(stale_cred_delta).is_err(),
            "stale credential edit must be rejected on conflict"
        );

        // Same-URL token rotation externally must also be caught by credential_fingerprint.
        let cli_set = cli::try_send_control_request(
            &dir,
            &ControlRequest::ConfigSet(ConfigPatch {
                server_url: Some("http://127.0.0.1:19001".to_owned()),
                auth_token: Some("tok-v1".to_owned()),
                ..ConfigPatch::default()
            }),
        )
        .unwrap()
        .unwrap();
        assert!(cli_set.ok);
        let fp_v1 = cli::credential_fingerprint(&RecorderConfig::load(&dir).unwrap());

        let cli_rot = cli::try_send_control_request(
            &dir,
            &ControlRequest::ConfigSet(ConfigPatch {
                auth_token: Some("tok-v2".to_owned()),
                ..ConfigPatch::default()
            }),
        )
        .unwrap()
        .unwrap();
        assert!(cli_rot.ok);
        let stale_rot = SettingsSaveDelta {
            patch: ConfigPatch {
                auth_token: Some("tok-stale".to_owned()),
                ..ConfigPatch::default()
            },
            expected_credential_fingerprint: Some(fp_v1),
            ..SettingsSaveDelta::default()
        };
        assert!(
            handle.apply_settings_delta(stale_rot).is_err(),
            "same-URL token rotation must be detected by credential_fingerprint"
        );
        assert_eq!(
            RecorderConfig::load(&dir).unwrap().auth_token.as_deref(),
            Some("tok-v2")
        );

        handle.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn timed_out_delta_never_commits_after_lock_release_and_concurrent_shutdown_waits() {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("hr-p2t-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        RecorderConfig {
            chunk_secs: 60,
            ..RecorderConfig::default()
        }
        .save(&dir)
        .unwrap();

        let handle = RecorderRuntime::spawn(RuntimeStartupArgs::new(dir.clone())).unwrap();

        // Hold external ConfigDirLock so apply_settings_delta times out.
        let ext_lock = ConfigDirLock::acquire(&dir).unwrap();
        let delta = SettingsSaveDelta {
            patch: ConfigPatch {
                chunk_secs: Some(75),
                ..ConfigPatch::default()
            },
            ..SettingsSaveDelta::default()
        };
        let err = handle
            .apply_settings_delta_with_timeout(delta, Duration::from_millis(120))
            .unwrap_err();
        assert!(
            err.to_string().contains("timed out"),
            "unexpected error: {err:#}"
        );

        // Release lock and confirm timed-out delta did NOT commit after timeout.
        drop(ext_lock);
        thread::sleep(Duration::from_millis(150));
        assert_eq!(
            RecorderConfig::load(&dir).unwrap().chunk_secs,
            60,
            "timed-out settings delta must never commit after lock release"
        );

        // Concurrent shutdown_and_join: BOTH callers must wait until runtime is fully stopped.
        let h1 = handle.clone();
        let h2 = handle.clone();
        let t1 = thread::spawn(move || {
            h1.shutdown_and_join();
            assert!(!h1.is_running());
        });
        let t2 = thread::spawn(move || {
            h2.shutdown_and_join();
            assert!(!h2.is_running());
        });
        t1.join().unwrap();
        t2.join().unwrap();
        assert!(!handle.is_running());
        assert!(!cli::control_socket_path(&dir).exists());

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn manual_flush_outbox_ignores_backoff_immediately() {
        use crate::chunker::ChunkedSessionWriter;
        use std::io::{Read, Write};
        use std::net::TcpListener;

        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("hr-mf-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let cfg = ChunkedSessionConfig::new(dir.clone(), "zoom", 8_000, 60);
        let mut writer = ChunkedSessionWriter::create(cfg).unwrap();
        writer.write_frame(100, -100).unwrap();
        writer.finish_and_seal().unwrap();

        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let hit_count = Arc::new(AtomicUsize::new(0));
        let hit_bg = Arc::clone(&hit_count);
        let server = thread::spawn(move || {
            for _ in 0..2 {
                if let Ok((mut stream, _)) = listener.accept() {
                    let mut buf = [0u8; 4096];
                    let _ = stream.read(&mut buf);
                    hit_bg.fetch_add(1, Ordering::AcqRel);
                    let resp = "HTTP/1.1 401 Unauthorized\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}";
                    let _ = stream.write_all(resp.as_bytes());
                    let _ = stream.flush();
                }
            }
        });

        RecorderConfig {
            server_url: Some(format!("http://{addr}")),
            auth_token: Some("tok-test".to_owned()),
            ..RecorderConfig::default()
        }
        .save(&dir)
        .unwrap();

        let handle = RecorderRuntime::spawn(RuntimeStartupArgs::new(dir.clone())).unwrap();
        let wait1 = Instant::now() + Duration::from_secs(3);
        while hit_count.load(Ordering::Acquire) < 1 && Instant::now() < wait1 {
            thread::sleep(Duration::from_millis(10));
        }
        assert_eq!(hit_count.load(Ordering::Acquire), 1);

        // Entry is now in 5s backoff; manual flush_outbox() must retry immediately.
        handle.flush_outbox().unwrap();
        let wait2 = Instant::now() + Duration::from_secs(3);
        while hit_count.load(Ordering::Acquire) < 2 && Instant::now() < wait2 {
            thread::sleep(Duration::from_millis(10));
        }
        assert_eq!(
            hit_count.load(Ordering::Acquire),
            2,
            "manual flush_outbox must retry backed-off entries immediately"
        );

        handle.shutdown_and_join();
        let _ = server.join();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn reload_config_never_sends_startup_token_to_different_server_url() {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir1 = std::env::temp_dir().join(format!("hr-rl1-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir1);
        std::fs::create_dir_all(&dir1).unwrap();

        // Case 1: startup --server-url A equals disk URL A, with separate startup token.
        RecorderConfig {
            server_url: Some("http://127.0.0.1:19101".to_owned()),
            auth_token: Some("disk-tok-a".to_owned()),
            ..RecorderConfig::default()
        }
        .save(&dir1)
        .unwrap();

        let mut startup1 = RuntimeStartupArgs::new(dir1.clone());
        startup1.server_url = Some("http://127.0.0.1:19101".to_owned());
        startup1.auth_token = Some("startup-tok-a".to_owned());
        let h1 = RecorderRuntime::spawn(startup1).unwrap();
        assert!(h1.status_snapshot().server_url_override_active);
        assert!(h1.status_snapshot().auth_token_override_active);

        // Disk changes to server B without a token; reload_config must keep startup URL A.
        RecorderConfig {
            server_url: Some("http://127.0.0.1:19102".to_owned()),
            auth_token: None,
            ..RecorderConfig::default()
        }
        .save(&dir1)
        .unwrap();
        let reloaded1 = h1.reload_config().unwrap().snapshot;
        assert_eq!(
            reloaded1.server_url.as_deref(),
            Some("http://127.0.0.1:19101"),
            "explicit startup --server-url matching disk must still stay pinned on reload"
        );
        h1.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir1);

        // Case 2: startup passes --auth-token only (no --server-url), bound to disk URL A.
        let dir2 = std::env::temp_dir().join(format!("hr-rl2-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir2);
        std::fs::create_dir_all(&dir2).unwrap();
        RecorderConfig {
            server_url: Some("http://127.0.0.1:19101".to_owned()),
            auth_token: None,
            ..RecorderConfig::default()
        }
        .save(&dir2)
        .unwrap();

        let mut startup2 = RuntimeStartupArgs::new(dir2.clone());
        startup2.auth_token = Some("startup-tok-a".to_owned());
        let h2 = RecorderRuntime::spawn(startup2).unwrap();
        assert!(!h2.status_snapshot().server_url_override_active);
        assert!(h2.status_snapshot().auth_token_override_active);

        RecorderConfig {
            server_url: Some("http://127.0.0.1:19102".to_owned()),
            auth_token: None,
            ..RecorderConfig::default()
        }
        .save(&dir2)
        .unwrap();
        assert!(
            h2.reload_config().is_err(),
            "reload_config must refuse to attach startup auth_token to a different server_url"
        );
        h2.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir2);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn disconnected_queued_ipc_config_and_blacklist_never_commit_after_lock_release() {
        use std::io::Write;
        use std::os::unix::net::UnixStream;

        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("hr-ipc-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        RecorderConfig {
            chunk_secs: 60,
            ..RecorderConfig::default()
        }
        .save(&dir)
        .unwrap();

        let handle = RecorderRuntime::spawn(RuntimeStartupArgs::new(dir.clone())).unwrap();
        let sock_path = cli::control_socket_path(&dir);

        // Hold external ConfigDirLock, queue two IPC mutations, then close both client sockets.
        let ext_lock = ConfigDirLock::acquire(&dir).unwrap();
        let req1 = serde_json::to_vec(&ControlRequest::ConfigSet(ConfigPatch {
            chunk_secs: Some(71),
            ..ConfigPatch::default()
        }))
        .unwrap();
        let req2 = serde_json::to_vec(&ControlRequest::BlacklistSet {
            apps: vec!["com.example.late".to_owned()],
            use_default_blacklist: None,
            disabled_builtin_apps: None,
        })
        .unwrap();

        {
            let mut s1 = UnixStream::connect(&sock_path).unwrap();
            s1.write_all(&req1).unwrap();
            s1.write_all(b"\n").unwrap();
            s1.flush().unwrap();
            let mut s2 = UnixStream::connect(&sock_path).unwrap();
            s2.write_all(&req2).unwrap();
            s2.write_all(b"\n").unwrap();
            s2.flush().unwrap();
            thread::sleep(Duration::from_millis(80));
            // Drop both client sockets simulating timed-out CLI callers.
        }
        thread::sleep(Duration::from_millis(80));
        drop(ext_lock);
        thread::sleep(Duration::from_millis(150));

        let after = RecorderConfig::load(&dir).unwrap();
        assert_eq!(
            after.chunk_secs, 60,
            "disconnected queued IPC ConfigSet must never commit after lock release"
        );
        assert!(
            after.custom_blacklist.is_empty(),
            "disconnected queued IPC BlacklistSet must never commit after lock release"
        );

        handle.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn early_termination_during_startup_lock_exits_cleanly_without_leaving_control_sock() {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("hr-sig-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let ext_lock = ConfigDirLock::acquire(&dir).unwrap();
        let stop_flag = Arc::new(AtomicBool::new(false));
        let stop_trigger = Arc::clone(&stop_flag);
        let trigger_thread = thread::spawn(move || {
            thread::sleep(Duration::from_millis(100));
            stop_trigger.store(true, Ordering::Release);
        });

        let mut startup = RuntimeStartupArgs::new(dir.clone());
        startup.external_stop_flag = Some(stop_flag);
        let res = RecorderRuntime::spawn(startup);
        trigger_thread.join().unwrap();
        drop(ext_lock);

        assert!(res.is_err(), "cancelled startup should return early");
        assert!(
            !cli::control_socket_path(&dir).exists(),
            "cancelled startup must not leave control.sock behind"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn runtime_test_server_connection_falls_back_to_configured_token_without_leaking() {
        use std::io::{BufRead, BufReader, Write};
        use std::net::TcpListener;

        type RecordedRequests = Arc<Mutex<Vec<(String, Option<String>)>>>;

        fn spawn_auth_mock(
            expected_token: &'static str,
            expected_requests: usize,
        ) -> (String, RecordedRequests, thread::JoinHandle<()>) {
            let listener = TcpListener::bind("127.0.0.1:0").unwrap();
            let addr = listener.local_addr().unwrap();
            let seen = Arc::new(Mutex::new(Vec::new()));
            let seen_bg = Arc::clone(&seen);
            let handle = thread::spawn(move || {
                for _ in 0..expected_requests {
                    let (mut stream, _) = listener.accept().unwrap();
                    stream
                        .set_read_timeout(Some(Duration::from_secs(3)))
                        .unwrap();
                    let mut reader = BufReader::new(stream.try_clone().unwrap());
                    let mut req_line = String::new();
                    reader.read_line(&mut req_line).unwrap();
                    let path = req_line
                        .split_whitespace()
                        .nth(1)
                        .unwrap_or("")
                        .to_owned();
                    let mut auth = None;
                    loop {
                        let mut line = String::new();
                        reader.read_line(&mut line).unwrap();
                        if line == "\r\n" || line == "\n" || line.is_empty() {
                            break;
                        }
                        if let Some((k, v)) = line.split_once(':')
                            && k.trim().eq_ignore_ascii_case("authorization")
                        {
                            auth = Some(v.trim().to_owned());
                        }
                    }
                    seen_bg.lock().unwrap().push((path.clone(), auth.clone()));
                    let (status_line, body) = if path == "/healthz" {
                        ("200 OK", r#"{"status":"ok"}"#)
                    } else if auth.as_deref() == Some(format!("Bearer {expected_token}").as_str()) {
                        (
                            "200 OK",
                            r#"{"version":"0.2.0","max_upload_bytes":536870912,"asr_configured":true,"local_infer_active":true,"local_infer_online":true,"voiceprint_enabled":true}"#,
                        )
                    } else {
                        ("401 Unauthorized", r#"{"error":"unauthorized"}"#)
                    };
                    let resp = format!(
                        "HTTP/1.1 {status_line}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                        body.len()
                    );
                    stream.write_all(resp.as_bytes()).unwrap();
                    stream.flush().unwrap();
                }
            });
            (format!("http://{addr}"), seen, handle)
        }

        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("hr-probe-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let disk_secret = "disk-secret-tok-abc";
        let (server_a_url, seen_a, handle_a) = spawn_auth_mock(disk_secret, 6);
        let (server_b_url, seen_b, handle_b) = spawn_auth_mock("other-secret", 4);

        RecorderConfig {
            server_url: Some(server_a_url.clone()),
            auth_token: Some(disk_secret.to_owned()),
            auto_detect: false,
            ..RecorderConfig::default()
        }
        .save(&dir)
        .unwrap();

        let runtime = RecorderRuntime::spawn(RuntimeStartupArgs::new(dir.clone())).unwrap();
        let initial_snap = runtime.status_snapshot();
        assert_eq!(
            initial_snap.server_url.as_deref(),
            Some(server_a_url.as_str())
        );
        let rev0 = initial_snap.auth_token_revision;
        assert!(rev0 >= 1);

        // None draft token resolves configured disk token for server A.
        let r_none = runtime.test_server_connection(&server_a_url, None);
        assert!(r_none.is_connected(), "expected Connected, got {r_none:?}");
        assert!(!format!("{r_none:?}").contains(disk_secret));

        // Blank draft token also resolves configured disk token for server A (even with trailing slash).
        let r_blank = runtime.test_server_connection(&format!("{server_a_url}/"), Some("   "));
        assert!(r_blank.is_connected(), "expected Connected, got {r_blank:?}");
        assert!(!format!("{r_blank:?}").contains(disk_secret));

        // Explicit wrong draft token overrides configured token -> 401.
        let r_override = runtime.test_server_connection(&server_a_url, Some("wrong-draft-tok"));
        assert_eq!(
            r_override.status,
            ConnectionCheckStatus::AuthFailed { status: 401 }
        );
        assert!(!format!("{r_override:?}").contains("wrong-draft-tok"));
        assert!(!format!("{r_override:?}").contains(disk_secret));

        // Probing a DIFFERENT server B with empty draft token MUST NOT leak server A's token!
        let r_other_no_tok = runtime.test_server_connection(&server_b_url, None);
        assert_eq!(
            r_other_no_tok.status,
            ConnectionCheckStatus::AuthFailed { status: 401 }
        );

        // Probing server B with explicit draft token succeeds.
        let r_other_with_tok = runtime.test_server_connection(&server_b_url, Some("other-secret"));
        assert!(
            r_other_with_tok.is_connected(),
            "expected Connected for server B with draft token, got {r_other_with_tok:?}"
        );

        // External IPC ConfigSet rotating auth_token on the SAME server_url bumps auth_token_revision.
        {
            use std::os::unix::net::UnixStream;
            let sock_path = cli::control_socket_path(&dir);
            let req = serde_json::to_vec(&ControlRequest::ConfigSet(ConfigPatch {
                auth_token: Some("rotated-secret-tok".to_owned()),
                ..ConfigPatch::default()
            }))
            .unwrap();
            let mut stream = UnixStream::connect(&sock_path).unwrap();
            stream.write_all(&req).unwrap();
            stream.write_all(b"\n").unwrap();
            stream.flush().unwrap();
            let mut resp_line = String::new();
            BufReader::new(stream).read_line(&mut resp_line).unwrap();
            assert!(
                resp_line.contains("\"ok\":true"),
                "IPC ConfigSet failed: {resp_line}"
            );
        }
        let deadline = Instant::now() + Duration::from_secs(2);
        let rotated_snap = loop {
            let snap = runtime.status_snapshot();
            if snap.auth_token_revision == rev0 + 1 || Instant::now() >= deadline {
                break snap;
            }
            thread::sleep(Duration::from_millis(5));
        };
        assert_eq!(
            rotated_snap.server_url.as_deref(),
            Some(server_a_url.as_str())
        );
        assert_eq!(
            rotated_snap.auth_token_revision,
            rev0 + 1,
            "rotating auth_token on same server_url via IPC must bump auth_token_revision"
        );
        assert!(!format!("{rotated_snap:?}").contains("rotated-secret-tok"));

        runtime.shutdown_and_join();
        handle_a.join().unwrap();
        handle_b.join().unwrap();

        let b_reqs = seen_b.lock().unwrap();
        assert_eq!(b_reqs.len(), 4);
        assert_eq!(
            b_reqs[1].1, None,
            "server A's stored token must NEVER be sent to server B when draft token is empty"
        );
        assert_eq!(
            b_reqs[3].1.as_deref(),
            Some("Bearer other-secret")
        );
        assert_eq!(seen_a.lock().unwrap().len(), 6);

        // Verify startup CLI/env override token is resolved when draft token is empty.
        let override_secret = "cli-override-secret-xyz";
        let (override_url, _, handle_ov) = spawn_auth_mock(override_secret, 2);
        let mut startup_ov = RuntimeStartupArgs::new(dir.clone());
        startup_ov.server_url = Some(override_url.clone());
        startup_ov.auth_token = Some(override_secret.to_owned());
        let runtime_ov = RecorderRuntime::spawn(startup_ov).unwrap();
        let r_ov = runtime_ov.test_server_connection(&override_url, None);
        assert!(
            r_ov.is_connected(),
            "expected Connected via startup override token, got {r_ov:?}"
        );
        assert!(!format!("{r_ov:?}").contains(override_secret));
        runtime_ov.shutdown_and_join();
        handle_ov.join().unwrap();

        // After runtime shuts down, empty draft token lookup must report Unreachable, NOT 401.
        let r_offline = runtime_ov.test_server_connection(&override_url, None);
        assert!(
            matches!(r_offline.status, ConnectionCheckStatus::Unreachable { .. }),
            "offline runtime token lookup must report Unreachable instead of falling back to 401, got {r_offline:?}"
        );

        // Simulated runtime command timeout must also report Unreachable, NOT 401.
        let (stalled_tx, _stalled_rx) = mpsc::channel::<RuntimeCommand>();
        let stalled_startup = RuntimeStartupArgs::new(dir.clone());
        let stalled_shared = Arc::new(RuntimeShared {
            status: RwLock::new(RuntimeStatusSnapshot::initial(
                &stalled_startup,
                &RecorderConfig::default(),
                false,
            )),
            listeners: Mutex::new(Vec::new()),
            stop_requested: Arc::new(AtomicBool::new(false)),
            running: AtomicBool::new(true),
            shutdown_sync: ShutdownSync::new(),
        });
        let stalled_handle = RecorderRuntimeHandle {
            cmd_tx: stalled_tx,
            shared: stalled_shared,
        };
        let r_timeout = stalled_handle.test_server_connection_with_lookup_timeout(
            &override_url,
            None,
            Duration::from_millis(50),
        );
        assert!(
            matches!(
                &r_timeout.status,
                ConnectionCheckStatus::Unreachable { detail } if detail.contains("timed out")
            ),
            "timed-out runtime token lookup must report Unreachable instead of falling back to 401, got {r_timeout:?}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn runtime_hot_reloads_whitelist_and_builtin_overrides_and_bounds_active_audio_apps() {
        use crate::cli::{BlacklistDelta, ConfigPatch, WhitelistDelta};

        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("hr-wl-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let handle = RecorderRuntime::spawn(RuntimeStartupArgs::new(dir.clone())).unwrap();

        let delta = SettingsSaveDelta {
            patch: ConfigPatch {
                whitelist_trigger_hold_secs: Some(2),
                ..ConfigPatch::default()
            },
            blacklist: BlacklistDelta {
                disabled_builtin_added: vec!["com.spotify.client".to_owned()],
                ..BlacklistDelta::default()
            },
            whitelist: WhitelistDelta {
                added_apps: vec!["com.example.customcall".to_owned()],
                disabled_builtin_added: vec!["discord".to_owned()],
                ..WhitelistDelta::default()
            },
            ..SettingsSaveDelta::default()
        };
        let snap = handle.apply_settings_delta(delta).unwrap().snapshot;
        assert_eq!(snap.whitelist_trigger_hold_secs, 2);
        assert_eq!(snap.meeting_whitelist, vec!["com.example.customcall"]);
        assert_eq!(snap.disabled_builtin_meeting_apps, vec!["discord"]);
        assert_eq!(snap.disabled_builtin_blacklist, vec!["com.spotify.client"]);

        let wl_resp = cli::try_send_control_request(&dir, &ControlRequest::WhitelistGet)
            .unwrap()
            .unwrap();
        assert!(wl_resp.ok);
        let wl = wl_resp.whitelist.unwrap();
        assert_eq!(wl.custom_apps, vec!["com.example.customcall"]);
        assert_eq!(wl.disabled_builtin_apps, vec!["discord"]);
        assert_eq!(wl.whitelist_trigger_hold_secs, 2);

        let active = handle.active_audio_apps();
        assert!(active.len() <= crate::detect::rules::MAX_ACTIVE_AUDIO_APPS_SNAPSHOT);

        handle.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn concurrent_ipc_whitelist_and_blacklist_patches_preserve_sibling_updates() {
        use crate::cli::{
            BlacklistAction, WhitelistAction, apply_blacklist_action, apply_whitelist_action,
        };
        use std::sync::Barrier;

        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("hr-conc-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let handle = RecorderRuntime::spawn(RuntimeStartupArgs::new(dir.clone())).unwrap();

        let barrier = Arc::new(Barrier::new(6));
        let mut threads = Vec::new();
        for (kind, arg) in [
            ("wl_add", "com.example.parallel.one"),
            ("wl_add", "com.example.parallel.two"),
            ("wl_dis", "discord"),
            ("wl_dis", "welink"),
            ("bl_add", "com.example.noise.one"),
            ("bl_dis", "com.spotify.client"),
        ] {
            let b = Arc::clone(&barrier);
            let d = dir.clone();
            threads.push(thread::spawn(move || {
                b.wait();
                match kind {
                    "wl_add" => {
                        apply_whitelist_action(
                            &d,
                            WhitelistAction::Add {
                                apps: vec![arg.to_owned()],
                            },
                        )
                        .unwrap();
                    }
                    "wl_dis" => {
                        apply_whitelist_action(
                            &d,
                            WhitelistAction::DisableBuiltin {
                                apps: vec![arg.to_owned()],
                            },
                        )
                        .unwrap();
                    }
                    "bl_add" => {
                        apply_blacklist_action(
                            &d,
                            BlacklistAction::Add {
                                apps: vec![arg.to_owned()],
                            },
                        )
                        .unwrap();
                    }
                    "bl_dis" => {
                        apply_blacklist_action(
                            &d,
                            BlacklistAction::DisableBuiltin {
                                apps: vec![arg.to_owned()],
                            },
                        )
                        .unwrap();
                    }
                    _ => unreachable!(),
                }
            }));
        }
        for t in threads {
            t.join().unwrap();
        }

        let cfg = RecorderConfig::load(&dir).unwrap();
        assert_eq!(
            cfg.meeting_whitelist,
            vec![
                "com.example.parallel.one".to_owned(),
                "com.example.parallel.two".to_owned()
            ]
        );
        assert_eq!(
            cfg.disabled_builtin_meeting_apps,
            vec!["discord".to_owned(), "welink".to_owned()]
        );
        assert_eq!(
            cfg.custom_blacklist,
            vec!["com.example.noise.one".to_owned()]
        );
        assert_eq!(
            cfg.disabled_builtin_blacklist,
            vec!["com.spotify.client".to_owned()]
        );

        // Live ConfigGet must also reflect all 6 sibling updates without error.
        let cfg_resp = cli::try_send_control_request(&dir, &ControlRequest::ConfigGet)
            .unwrap()
            .unwrap();
        assert!(cfg_resp.ok);
        let snap = cfg_resp.config.unwrap();
        assert_eq!(snap.meeting_whitelist, cfg.meeting_whitelist);
        assert_eq!(
            snap.disabled_builtin_meeting_apps,
            cfg.disabled_builtin_meeting_apps
        );

        handle.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn runtime_status_snapshot_initial_computes_auth_token_configured_from_non_empty_token() {
        let mut startup = RuntimeStartupArgs::new(PathBuf::from("/tmp/heard-auth-snap-test"));
        let mut cfg = RecorderConfig::default();

        // Zero-choice defaults prefill http://127.0.0.1:4327 and auto_detect=true.
        let defaults = RuntimeStatusSnapshot::initial(&startup, &cfg, false);
        assert!(defaults.server_configured);
        assert_eq!(
            defaults.server_url.as_deref(),
            Some(crate::cli::DEFAULT_SERVER_URL)
        );
        assert!(defaults.auto_detect);
        assert!(!defaults.auth_token_configured);
        assert!(!defaults.loopback_token_discovered);

        cfg.server_url = None;
        let empty = RuntimeStatusSnapshot::initial(&startup, &cfg, false);
        assert!(!empty.server_configured);
        assert!(!empty.auth_token_configured);

        cfg.server_url = Some("https://heard.example.com".to_owned());
        cfg.auth_token = Some("   ".to_owned());
        let blank_disk = RuntimeStatusSnapshot::initial(&startup, &cfg, false);
        assert!(blank_disk.server_configured);
        assert!(!blank_disk.auth_token_configured);

        cfg.auth_token = Some("disk-token".to_owned());
        let disk_set = RuntimeStatusSnapshot::initial(&startup, &cfg, false);
        assert!(disk_set.auth_token_configured);

        cfg.auth_token = None;
        startup.auth_token = Some("   ".to_owned());
        let blank_override = RuntimeStatusSnapshot::initial(&startup, &cfg, false);
        assert!(!blank_override.auth_token_configured);
        assert!(!blank_override.auth_token_override_active);

        startup.auth_token = Some("override-token".to_owned());
        let override_set = RuntimeStatusSnapshot::initial(&startup, &cfg, false);
        assert!(override_set.auth_token_configured);
        assert!(override_set.auth_token_override_active);

        let mut json = serde_json::to_value(&override_set).unwrap();
        assert_eq!(json["auth_token_configured"], serde_json::json!(true));
        json.as_object_mut().unwrap().remove("auth_token_configured");
        let compat: RuntimeStatusSnapshot = serde_json::from_value(json).unwrap();
        assert!(!compat.auth_token_configured);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn runtime_status_snapshot_tracks_auth_token_configured_across_save_and_ipc_clear() {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("hr-auth-cfg-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        RecorderConfig {
            server_url: Some("http://127.0.0.1:19144".to_owned()),
            auth_token: None,
            ..RecorderConfig::default()
        }
        .save(&dir)
        .unwrap();

        let env_resolved = ResolvedRuntimeArgs::from_cli_with_env(
            Some(dir.clone()),
            None,
            None,
            false,
            |key| match key {
                "HEARD_AUTH_TOKEN" => Some("env-token-44".to_owned()),
                _ => None,
            },
        )
        .unwrap();
        let env_runtime_cfg =
            DaemonRuntimeConfig::from_runtime(&env_resolved, DaemonCliOverrides::default())
                .unwrap();
        assert!(auth_token_is_configured(
            env_runtime_cfg.effective.auth_token.as_deref()
        ));
        assert!(env_runtime_cfg.auth_token_override_active);

        let mut startup = RuntimeStartupArgs::new(dir.clone());
        startup.server_url = Some(String::new());
        startup.auth_token = Some(String::new());
        let handle = RecorderRuntime::spawn(startup).unwrap();
        let (tx, rx) = mpsc::channel::<RuntimeStatusSnapshot>();
        handle.subscribe_status(Arc::new(move |snap| {
            let _ = tx.send(snap.clone());
        }));

        let initial = handle.status_snapshot();
        assert!(initial.server_configured);
        assert!(!initial.auth_token_configured);
        assert!(!initial.auth_token_override_active);

        let wait_for = |pred: &dyn Fn(&RuntimeStatusSnapshot) -> bool| -> RuntimeStatusSnapshot {
            let deadline = Instant::now() + Duration::from_secs(2);
            loop {
                let remaining = deadline.saturating_duration_since(Instant::now());
                assert!(
                    !remaining.is_zero(),
                    "timed out waiting for expected status broadcast; latest={:?}",
                    handle.status_snapshot()
                );
                if let Ok(snap) = rx.recv_timeout(remaining.min(Duration::from_millis(50)))
                    && pred(&snap)
                {
                    return snap;
                }
            }
        };

        handle
            .apply_settings_delta(SettingsSaveDelta {
                patch: ConfigPatch {
                    auth_token: Some("saved-tok-44".to_owned()),
                    ..ConfigPatch::default()
                },
                ..SettingsSaveDelta::default()
            })
            .unwrap();
        let after_save = wait_for(&|s| s.auth_token_configured);
        assert!(after_save.server_configured);
        assert!(after_save.auth_token_configured);

        let cli_clear = cli::try_send_control_request(
            &dir,
            &ControlRequest::ConfigSet(ConfigPatch {
                clear_auth_token: true,
                ..ConfigPatch::default()
            }),
        )
        .unwrap()
        .unwrap();
        assert!(cli_clear.ok);
        let after_ipc_clear = wait_for(&|s| !s.auth_token_configured);
        assert!(after_ipc_clear.server_configured);
        assert!(!after_ipc_clear.auth_token_configured);

        let cli_set = cli::try_send_control_request(
            &dir,
            &ControlRequest::ConfigSet(ConfigPatch {
                auth_token: Some("ipc-tok-44".to_owned()),
                ..ConfigPatch::default()
            }),
        )
        .unwrap()
        .unwrap();
        assert!(cli_set.ok);
        let after_ipc_set = wait_for(&|s| s.auth_token_configured);
        assert!(after_ipc_set.server_configured);
        assert!(after_ipc_set.auth_token_configured);

        handle.shutdown_and_join();

        let mut startup_ov = RuntimeStartupArgs::new(dir.clone());
        startup_ov.server_url = Some(String::new());
        startup_ov.auth_token = Some("startup-override-44".to_owned());
        let handle_ov = RecorderRuntime::spawn(startup_ov).unwrap();
        let snap_ov = handle_ov.status_snapshot();
        assert!(snap_ov.server_configured);
        assert!(snap_ov.auth_token_configured);
        assert!(snap_ov.auth_token_override_active);
        handle_ov.shutdown_and_join();

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn macos_capture_start_refreshes_cached_tcc_and_broadcasts_snapshot() {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("hr-tcc-start-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let mic_granted = Arc::new(AtomicBool::new(false));
        let full_probe_calls = Arc::new(AtomicUsize::new(0));
        let init_flag = Arc::clone(&mic_granted);
        let init_calls = Arc::clone(&full_probe_calls);
        let mic_flag = Arc::clone(&mic_granted);
        let start_flag = Arc::clone(&mic_granted);
        let hooks = MacosTestHooks {
            tcc_probe: Arc::new(move |audio_process_count| {
                init_calls.fetch_add(1, Ordering::AcqRel);
                let authorized = init_flag.load(Ordering::Acquire);
                Some(MacosTccReadiness {
                    microphone_status: if authorized {
                        "Authorized".to_owned()
                    } else {
                        "Not Determined".to_owned()
                    },
                    microphone_authorized: authorized,
                    tap_api_supported: true,
                    tap_bundle_id_filter_supported: false,
                    system_audio_permission_note: String::new(),
                    bundle_id: "app.heard.desktop".to_owned(),
                    signing_status: "signed".to_owned(),
                    usage_descriptions_present: true,
                    audio_process_count,
                })
            }),
            mic_status_probe: Arc::new(move || {
                let authorized = mic_flag.load(Ordering::Acquire);
                let status = if authorized {
                    "Authorized".to_owned()
                } else {
                    "Not Determined".to_owned()
                };
                (status, authorized)
            }),
            on_capture_start: Arc::new(move || {
                start_flag.store(true, Ordering::Release);
                anyhow::anyhow!("simulated capture start after TCC prompt")
            }),
            input_device_probe: None,
        };

        let mut startup = RuntimeStartupArgs::new(dir.clone());
        startup.server_url = Some(String::new());
        startup.auth_token = Some(String::new());
        let handle = RecorderRuntime::spawn_with_macos_test_hooks(startup, hooks).unwrap();
        let (tx, rx) = mpsc::channel::<RuntimeStatusSnapshot>();
        handle.subscribe_status(Arc::new(move |snap| {
            let _ = tx.send(snap.clone());
        }));

        assert!(
            !handle
                .status_snapshot()
                .macos_tcc
                .expect("macos_tcc populated on startup")
                .microphone_authorized
        );
        assert_eq!(full_probe_calls.load(Ordering::Acquire), 1);

        let wait_mic_authorized = |expected: bool, ctx_label: &str| {
            let deadline = Instant::now() + Duration::from_secs(1);
            loop {
                let remaining = deadline.saturating_duration_since(Instant::now());
                assert!(
                    !remaining.is_zero(),
                    "timed out waiting for microphone_authorized={expected} after {ctx_label}; latest={:?}",
                    handle.status_snapshot().macos_tcc
                );
                if let Ok(snap) = rx.recv_timeout(remaining.min(Duration::from_millis(50)))
                    && snap
                        .macos_tcc
                        .as_ref()
                        .is_some_and(|t| t.microphone_authorized == expected)
                {
                    return;
                }
            }
        };

        let _ = handle.start(None, Vec::new());
        wait_mic_authorized(true, "runtime start");
        let after_start_tcc = handle.status_snapshot().macos_tcc.unwrap();
        assert!(after_start_tcc.microphone_authorized);
        assert_eq!(after_start_tcc.microphone_status, "Authorized");
        assert_eq!(after_start_tcc.bundle_id, "app.heard.desktop");
        assert_eq!(after_start_tcc.signing_status, "signed");

        mic_granted.store(false, Ordering::Release);
        let _ = handle.refresh_tcc().unwrap();
        wait_mic_authorized(false, "reset via refresh_tcc");

        let _ = cli::try_send_control_request(
            &dir,
            &ControlRequest::Start {
                title_hint: None,
                tags: Vec::new(),
            },
        )
        .unwrap()
        .unwrap();
        wait_mic_authorized(true, "IPC start");

        // While macOS microphone permission is NOT granted, enabling auto_detect must stay
        // cleanly idle without triggering background capture start or alert spam (ADR §3.2 rule 6).
        handle.dismiss_alerts();
        mic_granted.store(false, Ordering::Release);
        let _ = handle.refresh_tcc().unwrap();
        wait_mic_authorized(false, "reset before auto_detect standby start");

        let outcome_ungranted = handle.set_auto_detect(true).unwrap();
        assert!(outcome_ungranted.snapshot.auto_detect);
        assert!(
            outcome_ungranted.warnings.is_empty(),
            "ungranted macOS TCC must gate standby start cleanly without warning spam: {:?}",
            outcome_ungranted.warnings
        );
        let ungranted_snap = handle.status_snapshot();
        assert_eq!(ungranted_snap.state, "idle");
        assert!(
            ungranted_snap.alerts.is_empty(),
            "ungranted macOS TCC must not emit capture alert spam: {:?}",
            ungranted_snap.alerts
        );

        // Once macOS microphone permission IS granted and refresh_tcc runs, standby capture starts.
        mic_granted.store(true, Ordering::Release);
        let refreshed = handle.refresh_tcc().unwrap().expect("tcc refreshed");
        assert!(refreshed.microphone_authorized);
        wait_mic_authorized(true, "refresh_tcc once authorized");

        assert_eq!(
            full_probe_calls.load(Ordering::Acquire),
            1,
            "capture start and runtime TCC refresh must reuse static startup metadata without re-running full probe/codesign"
        );

        handle.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn macos_first_launch_default_auto_detect_gated_until_tcc_ready_and_discovers_loopback_token() {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("hr-first-launch-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        // Seed a valid 0600 loopback auth_token file in the shared data dir.
        crate::meta::write_atomic_file_with_mode(
            &dir.join("auth_token"),
            b"first-launch-loopback-tok\n",
            Some(0o600),
        )
        .unwrap();

        let capture_starts = Arc::new(AtomicUsize::new(0));
        let capture_starts_hook = Arc::clone(&capture_starts);
        let mic_granted = Arc::new(AtomicBool::new(false));
        let mic_flag = Arc::clone(&mic_granted);

        let hooks = MacosTestHooks {
            tcc_probe: Arc::new(|audio_process_count| {
                Some(MacosTccReadiness {
                    microphone_status: "Not Determined".to_owned(),
                    microphone_authorized: false,
                    tap_api_supported: true,
                    tap_bundle_id_filter_supported: false,
                    system_audio_permission_note: String::new(),
                    bundle_id: "app.heard.desktop".to_owned(),
                    signing_status: "signed".to_owned(),
                    usage_descriptions_present: true,
                    audio_process_count,
                })
            }),
            mic_status_probe: Arc::new(move || {
                if mic_flag.load(Ordering::Acquire) {
                    ("Authorized".to_owned(), true)
                } else {
                    ("Not Determined".to_owned(), false)
                }
            }),
            on_capture_start: Arc::new(move || {
                capture_starts_hook.fetch_add(1, Ordering::AcqRel);
                anyhow::anyhow!("simulated capture start")
            }),
            input_device_probe: None,
        };

        // Zero-config startup: default auto_detect=true, server_url=http://127.0.0.1:4327.
        let startup = RuntimeStartupArgs::new(dir.clone());
        let handle = RecorderRuntime::spawn_with_macos_test_hooks(startup, hooks).unwrap();

        let snap = handle.status_snapshot();
        assert!(snap.auto_detect, "auto_detect must default to true");
        assert_eq!(snap.server_url.as_deref(), Some(cli::DEFAULT_SERVER_URL));
        assert!(snap.server_configured);
        assert!(snap.auth_token_configured);
        assert!(snap.loopback_token_discovered);
        assert_eq!(snap.state, "idle");
        assert!(snap.alerts.is_empty(), "first launch before TCC must emit 0 alerts");
        assert_eq!(
            capture_starts.load(Ordering::Acquire),
            0,
            "first launch before TCC authorization must not invoke capture start"
        );

        // Once macOS TCC is authorized and refresh_tcc is called, default preroll_secs=0 stays
        // idle without opening a persistent microphone stream (so the macOS orange mic indicator
        // does not stay on). Enabling preroll_secs > 0 explicitly starts standby capture.
        mic_granted.store(true, Ordering::Release);
        let tcc = handle.refresh_tcc().unwrap().expect("tcc present");
        assert!(tcc.is_auto_capture_ready());
        assert_eq!(
            capture_starts.load(Ordering::Acquire),
            0,
            "default preroll_secs=0 must stay idle after TCC authorization without holding mic open"
        );
        assert_eq!(handle.status_snapshot().state, "idle");

        let enable_preroll = SettingsSaveDelta {
            patch: ConfigPatch {
                preroll_secs: Some(10),
                ..ConfigPatch::default()
            },
            ..SettingsSaveDelta::default()
        };
        let _ = handle.apply_settings_delta(enable_preroll).unwrap();
        assert_eq!(
            capture_starts.load(Ordering::Acquire),
            1,
            "explicit preroll_secs > 0 must trigger standby capture once TCC is ready"
        );

        handle.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn macos_passive_tcc_poll_recovers_standby_without_manual_refresh() {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir =
            std::env::temp_dir().join(format!("hr-passive-tcc-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let capture_starts = Arc::new(AtomicUsize::new(0));
        let capture_starts_hook = Arc::clone(&capture_starts);
        let mic_granted = Arc::new(AtomicBool::new(false));
        let mic_flag = Arc::clone(&mic_granted);

        let hooks = MacosTestHooks {
            tcc_probe: Arc::new(|audio_process_count| {
                Some(MacosTccReadiness {
                    microphone_status: "Not Determined".to_owned(),
                    microphone_authorized: false,
                    tap_api_supported: true,
                    tap_bundle_id_filter_supported: false,
                    system_audio_permission_note: String::new(),
                    bundle_id: "app.heard.desktop".to_owned(),
                    signing_status: "signed".to_owned(),
                    usage_descriptions_present: true,
                    audio_process_count,
                })
            }),
            mic_status_probe: Arc::new(move || {
                if mic_flag.load(Ordering::Acquire) {
                    ("Authorized".to_owned(), true)
                } else {
                    ("Not Determined".to_owned(), false)
                }
            }),
            on_capture_start: Arc::new(move || {
                capture_starts_hook.fetch_add(1, Ordering::AcqRel);
                anyhow::anyhow!("simulated capture start")
            }),
            input_device_probe: None,
        };

        let mut startup = RuntimeStartupArgs::new(dir.clone());
        startup.server_url = Some(String::new());
        startup.auth_token = Some(String::new());
        startup.overrides.preroll_secs = Some(10);
        let handle = RecorderRuntime::spawn_with_macos_test_hooks(startup, hooks).unwrap();

        let initial = handle.status_snapshot();
        assert!(initial.auto_detect);
        assert!(
            !initial
                .macos_tcc
                .as_ref()
                .expect("tcc present")
                .is_auto_capture_ready()
        );
        assert_eq!(capture_starts.load(Ordering::Acquire), 0);

        // Simulate user granting microphone permission in System Settings without clicking Recheck.
        mic_granted.store(true, Ordering::Release);

        let deadline = Instant::now() + Duration::from_secs(4);
        loop {
            let snap = handle.status_snapshot();
            let tcc_ready = snap
                .macos_tcc
                .as_ref()
                .is_some_and(MacosTccReadiness::is_auto_capture_ready);
            if tcc_ready && capture_starts.load(Ordering::Acquire) >= 1 {
                break;
            }
            assert!(
                Instant::now() < deadline,
                "passive TCC poll did not recover within 4s: tcc={:?}, capture_starts={}",
                snap.macos_tcc,
                capture_starts.load(Ordering::Acquire)
            );
            std::thread::sleep(Duration::from_millis(25));
        }

        handle.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn macos_tcc_ready_transition_and_retry_capture_reset_meeting_detector() {
        use crate::detect::rules::MeetingEvent;
        use crate::detect::{AttributedApp, AttributionSource, AudioProcessSnapshot};
        use crate::outbox::OutboxSummary;

        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("hr-tcc-reset-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let resolved =
            ResolvedRuntimeArgs::from_cli(Some(dir.clone()), None, None, false).unwrap();
        let runtime_cfg =
            DaemonRuntimeConfig::from_runtime(&resolved, DaemonCliOverrides::default()).unwrap();
        let mut blacklist = runtime_cfg.persisted.to_blacklist_config(&[], false);
        let detector_config = runtime_cfg.effective.to_detector_config(
            Duration::from_secs_f64(runtime_cfg.effective.end_grace_secs),
            &blacklist,
        );
        let mut opts = DaemonOptions {
            data_dir: dir.clone(),
            sample_rate: 48_000,
            drift_compensation: false,
            watchdog_config: WatchdogConfig::default(),
            extra_exclude_apps: Vec::new(),
            no_default_blacklist: false,
            detector_config: detector_config.clone(),
            runtime_cfg,
            config_revision: 1,
            focus_window_callback: None,
            active_recording_title: None,
            active_recording_tags: Vec::new(),
        };
        let outbox = Outbox::new(dir.clone());
        let mut uploader = UploaderHandle::spawn(dir.clone(), None).unwrap();
        let sealer = SealingHandle::spawn(dir.clone(), uploader.trigger_sender()).unwrap();
        let process_watcher =
            crate::detect::macos_procs::MacosAudioProcessWatcher::start(DEFAULT_HAL_DEBOUNCE)
                .unwrap();
        let mut meeting_detector = MeetingDetector::new(detector_config);
        let mut state_machine = StateMachine::new();
        let mut active_capture = None;
        let stop_requested = Arc::new(AtomicBool::new(false));
        let mut alerts = Vec::new();
        let mut capture_availability = CaptureAvailability::Ready;
        let mut failed_auto_start_target = None;
        let mut cached_tcc = Some(MacosTccReadiness {
            microphone_status: "Not Determined".to_owned(),
            microphone_authorized: false,
            tap_api_supported: true,
            tap_bundle_id_filter_supported: false,
            system_audio_permission_note: String::new(),
            bundle_id: "app.heard.desktop".to_owned(),
            signing_status: "signed".to_owned(),
            usage_descriptions_present: true,
            audio_process_count: 1,
        });

        let zoom_snap = AudioProcessSnapshot {
            audio_object_id: 9,
            pid: 9999,
            raw_bundle_id: Some("us.zoom.xos".to_owned()),
            attributed: AttributedApp {
                bundle_id: "us.zoom.xos".to_owned(),
                app_name: "Zoom".to_owned(),
                pid: 9999,
                audio_object_id: 9,
                attribution_source: AttributionSource::OutermostAppBundle,
            },
            is_running: true,
            is_running_input: true,
            is_running_output: true,
            is_self: false,
        };

        // Latch MeetingDetector on an ongoing Zoom meeting.
        let t0 = Instant::now();
        let ev0 = meeting_detector.evaluate(t0, std::slice::from_ref(&zoom_snap), false);
        assert!(matches!(ev0.event, Some(MeetingEvent::MeetingStarted { .. })));
        let ev_latched =
            meeting_detector.evaluate(t0 + Duration::from_secs(1), std::slice::from_ref(&zoom_snap), false);
        assert!(ev_latched.event.is_none());

        let hooks = MacosTestHooks {
            tcc_probe: Arc::new(|_| None),
            mic_status_probe: Arc::new(|| ("Authorized".to_owned(), true)),
            on_capture_start: Arc::new(|| anyhow::anyhow!("simulated capture start")),
            input_device_probe: Some(Arc::new(|| Ok(()))),
        };

        // 1) handle_macos_tcc_ready_transition resets meeting_detector while idle so active
        //    meetings re-emit MeetingStarted instead of being dropped.
        cached_tcc.as_mut().unwrap().microphone_authorized = true;
        cached_tcc.as_mut().unwrap().microphone_status = "Authorized".to_owned();
        handle_macos_tcc_ready_transition(
            &opts,
            &blacklist,
            std::slice::from_ref(&zoom_snap),
            &mut state_machine,
            &mut active_capture,
            &mut cached_tcc,
            &mut meeting_detector,
            &mut alerts,
            &mut capture_availability,
            &mut failed_auto_start_target,
            Some(&hooks),
        );
        let ev_after_transition =
            meeting_detector.evaluate(t0 + Duration::from_secs(2), std::slice::from_ref(&zoom_snap), false);
        assert!(
            matches!(ev_after_transition.event, Some(MeetingEvent::MeetingStarted { .. })),
            "TCC ready transition must reset MeetingDetector so active meeting re-triggers"
        );

        // 2) RetryCapture also resets meeting_detector on !was_ready -> now_ready transition.
        cached_tcc.as_mut().unwrap().microphone_authorized = false;
        cached_tcc.as_mut().unwrap().microphone_status = "Denied".to_owned();
        let (reply_tx, reply_rx) = mpsc::sync_channel(1);
        let mut cached_outbox = OutboxSummary::default();
        let mut last_outbox_refresh = Instant::now();
        let mut ctx = MacosDaemonControlState {
            opts: &mut opts,
            outbox: &outbox,
            blacklist: &mut blacklist,
            uploader: &mut uploader,
            sealer: &sealer,
            process_watcher: &process_watcher,
            meeting_detector: &mut meeting_detector,
            state_machine: &mut state_machine,
            active_capture: &mut active_capture,
            stop_requested: &stop_requested,
            alerts: &mut alerts,
            capture_availability: &mut capture_availability,
            failed_auto_start_target: &mut failed_auto_start_target,
            cached_tcc: &mut cached_tcc,
            hooks: Some(&hooks),
        };
        dispatch_macos_runtime_command(
            RuntimeCommand::RetryCapture {
                meta: CommandMeta::new(Duration::from_secs(5)).0,
                reply: reply_tx,
            },
            &mut ctx,
            &mut cached_outbox,
            &mut last_outbox_refresh,
        );
        let _ = reply_rx.recv().unwrap();
        let ev_after_retry =
            ctx.meeting_detector
                .evaluate(t0 + Duration::from_secs(3), std::slice::from_ref(&zoom_snap), false);
        assert!(
            matches!(ev_after_retry.event, Some(MeetingEvent::MeetingStarted { .. })),
            "RetryCapture !was_ready -> now_ready must reset MeetingDetector"
        );

        sealer.shutdown_and_join();
        uploader.shutdown_and_join_bounded(Duration::from_secs(2));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn post_commit_runtime_side_effect_failure_still_commits_config_and_avoids_fingerprint_conflict() {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("hr-commit-warn-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let initial_disk = RecorderConfig {
            server_url: Some("http://127.0.0.1:19001".to_owned()),
            auth_token: Some("tok-v1".to_owned()),
            auto_detect: false,
            ..RecorderConfig::default()
        };
        initial_disk.save(&dir).unwrap();
        let fp_v1 = cli::credential_fingerprint(&initial_disk);

        let resolved =
            ResolvedRuntimeArgs::from_cli(Some(dir.clone()), None, None, false).unwrap();
        let runtime_cfg =
            DaemonRuntimeConfig::from_runtime(&resolved, DaemonCliOverrides::default()).unwrap();
        let mut blacklist = runtime_cfg.persisted.to_blacklist_config(&[], false);
        let detector_config = runtime_cfg.effective.to_detector_config(
            Duration::from_secs_f64(runtime_cfg.effective.end_grace_secs),
            &blacklist,
        );
        let mut opts = DaemonOptions {
            data_dir: dir.clone(),
            sample_rate: 48_000,
            drift_compensation: false,
            watchdog_config: WatchdogConfig::default(),
            extra_exclude_apps: Vec::new(),
            no_default_blacklist: false,
            detector_config: detector_config.clone(),
            runtime_cfg,
            config_revision: 1,
            focus_window_callback: None,
            active_recording_title: None,
            active_recording_tags: Vec::new(),
        };
        let outbox = Outbox::new(dir.clone());
        let mut uploader = UploaderHandle::spawn(dir.clone(), None).unwrap();
        let sealer = SealingHandle::spawn(dir.clone(), uploader.trigger_sender()).unwrap();
        let _ = uploader.tx.send(UploaderCommand::Shutdown);
        if let Some(handle) = uploader.handle.take() {
            let _ = handle.join();
        }
        let process_watcher =
            crate::detect::macos_procs::MacosAudioProcessWatcher::start(DEFAULT_HAL_DEBOUNCE)
                .unwrap();
        let mut meeting_detector = MeetingDetector::new(detector_config);
        let mut state_machine = StateMachine::new();
        let mut active_capture = None;
        let stop_requested = Arc::new(AtomicBool::new(false));
        let mut alerts = Vec::new();
        let mut capture_availability = CaptureAvailability::Ready;
        let mut failed_auto_start_target = None;
        let mut cached_tcc = None;

        let mut ctx = MacosDaemonControlState {
            opts: &mut opts,
            outbox: &outbox,
            blacklist: &mut blacklist,
            uploader: &mut uploader,
            sealer: &sealer,
            process_watcher: &process_watcher,
            meeting_detector: &mut meeting_detector,
            state_machine: &mut state_machine,
            active_capture: &mut active_capture,
            stop_requested: &stop_requested,
            alerts: &mut alerts,
            capture_availability: &mut capture_availability,
            failed_auto_start_target: &mut failed_auto_start_target,
            cached_tcc: &mut cached_tcc,
            hooks: None,
        };

        let delta1 = SettingsSaveDelta {
            patch: ConfigPatch {
                server_url: Some("http://127.0.0.1:19002".to_owned()),
                auth_token: Some("tok-v2".to_owned()),
                auto_detect: Some(true),
                preroll_secs: Some(10),
                ..ConfigPatch::default()
            },
            blacklist: crate::cli::BlacklistDelta {
                added_apps: vec!["com.example.noise".to_owned()],
                ..crate::cli::BlacklistDelta::default()
            },
            expected_credential_fingerprint: Some(fp_v1.clone()),
            ..SettingsSaveDelta::default()
        };
        let prepared1 = ctx
            .opts
            .runtime_cfg
            .prepare_settings_delta(&dir, &delta1, &[], false)
            .unwrap();
        let outcome1 = apply_macos_prepared_reload_with(
            &mut ctx,
            prepared1,
            true,
            None,
            |_| bail!("microphone permission denied"),
        )
        .expect("post-commit runtime side-effect failure must still report committed outcome");

        assert_eq!(
            outcome1.snapshot.server_url.as_deref(),
            Some("http://127.0.0.1:19002")
        );
        assert!(outcome1.snapshot.auth_token_configured);
        assert_eq!(
            outcome1.snapshot.custom_blacklist,
            vec!["com.example.noise".to_owned()]
        );
        assert_eq!(
            outcome1
                .warnings
                .iter()
                .map(|w| w.kind)
                .collect::<Vec<_>>(),
            vec![
                ConfigApplyWarningKind::UploaderReconfigureFailed,
                ConfigApplyWarningKind::StandbyPreRollStartFailed,
            ]
        );
        assert!(
            ctx.blacklist
                .matching_rule_for_identifier("com.example.noise")
                .is_some(),
            "blacklist reload must still run even when uploader reconfigure fails"
        );

        let disk_after_1 = RecorderConfig::load(&dir).unwrap();
        assert_eq!(
            disk_after_1.server_url.as_deref(),
            Some("http://127.0.0.1:19002")
        );
        assert_eq!(disk_after_1.auth_token.as_deref(), Some("tok-v2"));
        let fp_v2 = cli::credential_fingerprint(&disk_after_1);
        assert_ne!(fp_v1, fp_v2);

        let stale_retry = SettingsSaveDelta {
            patch: ConfigPatch {
                server_url: Some("http://127.0.0.1:19003".to_owned()),
                auth_token: Some("tok-v3".to_owned()),
                ..ConfigPatch::default()
            },
            expected_credential_fingerprint: Some(fp_v1),
            ..SettingsSaveDelta::default()
        };
        assert!(
            ctx.opts
                .runtime_cfg
                .prepare_settings_delta(&dir, &stale_retry, &[], false)
                .is_err(),
            "stale fingerprint must still be rejected before commit"
        );

        ctx.state_machine.enter_standby().unwrap();
        let delta2 = SettingsSaveDelta {
            patch: ConfigPatch {
                server_url: Some("http://127.0.0.1:19003".to_owned()),
                auth_token: Some("tok-v3".to_owned()),
                preroll_secs: Some(15),
                ..ConfigPatch::default()
            },
            expected_credential_fingerprint: Some(fp_v2),
            ..SettingsSaveDelta::default()
        };
        let prepared2 = ctx
            .opts
            .runtime_cfg
            .prepare_settings_delta(&dir, &delta2, &[], false)
            .unwrap();
        let outcome2 = apply_macos_prepared_reload_with(
            &mut ctx,
            prepared2,
            true,
            None,
            |_| bail!("microphone still denied"),
        )
        .expect("follow-up credential edit with refreshed fingerprint must commit");
        assert_eq!(
            outcome2.snapshot.server_url.as_deref(),
            Some("http://127.0.0.1:19003")
        );
        assert_eq!(outcome2.snapshot.preroll_secs, 15);
        assert_eq!(
            outcome2
                .warnings
                .iter()
                .map(|w| w.kind)
                .collect::<Vec<_>>(),
            vec![
                ConfigApplyWarningKind::UploaderReconfigureFailed,
                ConfigApplyWarningKind::StandbyPreRollRestartFailed,
            ]
        );
        let disk_after_2 = RecorderConfig::load(&dir).unwrap();
        assert_eq!(
            disk_after_2.server_url.as_deref(),
            Some("http://127.0.0.1:19003")
        );
        assert_eq!(disk_after_2.auth_token.as_deref(), Some("tok-v3"));

        let mut cached_outbox = crate::outbox::OutboxSummary::default();
        let mut last_outbox_refresh = Instant::now();
        let (reply_tx, reply_rx) = mpsc::sync_channel(1);
        let (meta, _cancelled) = CommandMeta::new(Duration::from_secs(5));
        dispatch_macos_runtime_command(
            RuntimeCommand::FlushOutbox {
                ignore_backoff: true,
                meta,
                reply: reply_tx,
            },
            &mut ctx,
            &mut cached_outbox,
            &mut last_outbox_refresh,
        );
        let flush_err = reply_rx.recv().unwrap().unwrap_err().to_string();
        assert!(
            flush_err.contains("background uploader worker is unavailable"),
            "configured server with dead uploader must not report missing server_url: {flush_err}"
        );

        ctx.opts.runtime_cfg.effective.server_url = None;
        let (reply_tx2, reply_rx2) = mpsc::sync_channel(1);
        let (meta2, _cancelled2) = CommandMeta::new(Duration::from_secs(5));
        dispatch_macos_runtime_command(
            RuntimeCommand::FlushOutbox {
                ignore_backoff: true,
                meta: meta2,
                reply: reply_tx2,
            },
            &mut ctx,
            &mut cached_outbox,
            &mut last_outbox_refresh,
        );
        let flush_err2 = reply_rx2.recv().unwrap().unwrap_err().to_string();
        assert!(
            flush_err2.contains("server_url is not configured"),
            "missing server_url should still report unconfigured: {flush_err2}"
        );

        sealer.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn classify_capture_start_error_requires_typed_no_mic_and_never_misclassifies_render_hresult() {
        let typed_err = anyhow::Error::new(crate::capture::mic::NoInputDeviceError::new(
            "active_inputs=Some(0), cause=Windows returned an error: 找不到元素。 (0x80070490)",
        ))
        .context("failed to start Windows raw WASAPI microphone capture");
        let typed_alert = classify_capture_start_error(&typed_err, "Standby Pre-Roll Unavailable");
        assert_eq!(typed_alert.kind, PlatformAlertKind::MicrophoneUnavailable);
        assert_eq!(typed_alert.title, "No Microphone Detected");
        assert!(
            !typed_alert.message.contains("0x80070490"),
            "structured alert message should give user guidance instead of raw HRESULT: {}",
            typed_alert.message
        );

        // A Render / Device Loopback 0x80070490 error must NOT be misclassified as missing mic.
        let render_hresult_err = anyhow::anyhow!(
            "failed to start Windows Device Loopback fallback: failed to open default Windows audio endpoint: Windows returned an error: 找不到元素。 (0x80070490)"
        );
        let render_alert =
            classify_capture_start_error(&render_hresult_err, "Capture Start Failed");
        assert_eq!(render_alert.kind, PlatformAlertKind::CaptureWarning);
        assert_eq!(render_alert.title, "Capture Start Failed");
        assert!(render_alert.message.contains("0x80070490"));

        let other_err = anyhow::anyhow!("CoreAudio error -10851");
        let other_alert = classify_capture_start_error(&other_err, "Capture Start Failed");
        assert_eq!(other_alert.kind, PlatformAlertKind::CaptureWarning);
        assert_eq!(other_alert.title, "Capture Start Failed");
        assert!(other_alert.message.contains("-10851"));
    }

    #[test]
    fn record_capture_start_failure_clears_stale_no_input_device_when_different_error_occurs() {
        let mut alerts = Vec::new();
        let mut avail = CaptureAvailability::Ready;

        // First failure: missing microphone sets NoInputDevice + MicrophoneUnavailable.
        let no_mic = anyhow::Error::new(crate::capture::mic::NoInputDeviceError::new(
            "active_inputs=Some(0)",
        ));
        record_capture_start_failure(&mut alerts, &mut avail, &no_mic, "Capture Start Failed");
        assert_eq!(avail, CaptureAvailability::NoInputDevice);
        assert_eq!(alerts.len(), 1);
        assert_eq!(alerts[0].kind, PlatformAlertKind::MicrophoneUnavailable);

        // User plugs in a mic, then hits a different failure (device-in-use / loopback failure):
        // stale NoInputDevice / MicrophoneUnavailable MUST clear so the new error is surfaced.
        let device_in_use = anyhow::anyhow!("AUDCLNT_E_DEVICE_IN_USE (0x8889000A)");
        record_capture_start_failure(
            &mut alerts,
            &mut avail,
            &device_in_use,
            "Capture Start Failed",
        );
        assert_eq!(avail, CaptureAvailability::Ready);
        assert_eq!(alerts.len(), 1);
        assert_eq!(alerts[0].kind, PlatformAlertKind::CaptureWarning);
        assert!(alerts[0].message.contains("AUDCLNT_E_DEVICE_IN_USE"));
    }

    #[test]
    fn failed_auto_start_re_triggers_after_mic_recovery_while_manual_stop_stays_suppressed() {
        use crate::detect::rules::{ActiveMeetingTarget, DetectorConfig, MeetingAppId, MeetingEvent};
        use crate::detect::{AttributedApp, AttributionSource, AudioProcessSnapshot};

        let make_snap = |pid: i32, obj_id: u32, bundle: &str, name: &str| AudioProcessSnapshot {
            audio_object_id: obj_id,
            pid,
            raw_bundle_id: Some(bundle.to_owned()),
            attributed: AttributedApp {
                bundle_id: bundle.to_owned(),
                app_name: name.to_owned(),
                pid,
                audio_object_id: obj_id,
                attribution_source: AttributionSource::OutermostAppBundle,
            },
            is_running: true,
            is_running_input: true,
            is_running_output: true,
            is_self: false,
        };
        let cpthost_snap = || make_snap(4242, 1, "cpthost.exe", "cpthost");
        let zoom_exe_snap = || make_snap(4243, 2, "zoom.exe", "Zoom");

        let mut detector = MeetingDetector::new(DetectorConfig::default());
        let t0 = Instant::now();
        // Start on Zoom screen-share/audio host `cpthost.exe`.
        let ev1 = detector.evaluate(t0, &[cpthost_snap()], false);
        let started_target = match ev1.event {
            Some(ref ev @ MeetingEvent::MeetingStarted { .. }) => ev.active_target(),
            other => panic!("expected initial MeetingStarted for cpthost.exe, got {other:?}"),
        };
        assert_eq!(
            started_target.as_ref().map(|t| (t.app_id, t.bundle_id.as_str())),
            Some((MeetingAppId::Zoom, "cpthost.exe"))
        );

        // Process switches within the same Zoom meeting (`cpthost.exe` -> `zoom.exe`) while latched:
        // no duplicate MeetingStarted is emitted, and `active_target` now reports `zoom.exe`.
        let ev_switched = detector.evaluate(t0 + Duration::from_secs(1), &[zoom_exe_snap()], false);
        assert!(ev_switched.event.is_none());
        assert_eq!(
            detector.active_target().as_ref().map(|t| t.bundle_id.as_str()),
            Some("zoom.exe")
        );

        // Case 1: Auto-start failed on `cpthost.exe`, process switched to `zoom.exe`, then mic
        // recovers via unified recovery helper -> group match succeeds and detector re-emits
        // MeetingStarted for the ongoing Zoom meeting.
        let mut alerts = vec![PlatformAlert {
            kind: PlatformAlertKind::MicrophoneUnavailable,
            title: "No Microphone Detected".to_owned(),
            message: "connect mic".to_owned(),
            silent_secs: None,
        }];
        let mut avail = CaptureAvailability::NoInputDevice;
        let mut failed_target = started_target;
        assert!(record_capture_ready_and_reconcile_auto_start(
            &mut alerts,
            &mut avail,
            true,
            RecorderState::StandbyPreRoll,
            &mut detector,
            &mut failed_target,
        ));
        assert_eq!(avail, CaptureAvailability::Ready);
        assert!(alerts.is_empty());
        assert!(failed_target.is_none());
        let ev_recovered =
            detector.evaluate(t0 + Duration::from_secs(2), &[zoom_exe_snap()], false);
        assert!(
            matches!(ev_recovered.event, Some(MeetingEvent::MeetingStarted { .. })),
            "active Zoom meeting must re-trigger after cpthost.exe -> zoom.exe process switch on recovery, got {:?}",
            ev_recovered.event
        );

        // Browser helper <-> main matches within the same browser family, while distinct browsers
        // or distinct apps do NOT match.
        let cfg = DetectorConfig::default();
        assert!(meeting_targets_share_group(
            &ActiveMeetingTarget {
                app_id: MeetingAppId::Browser,
                bundle_id: "com.google.chrome.helper".to_owned(),
            },
            &ActiveMeetingTarget {
                app_id: MeetingAppId::Browser,
                bundle_id: "com.google.chrome".to_owned(),
            },
            &cfg,
        ));
        assert!(!meeting_targets_share_group(
            &ActiveMeetingTarget {
                app_id: MeetingAppId::Browser,
                bundle_id: "com.google.chrome".to_owned(),
            },
            &ActiveMeetingTarget {
                app_id: MeetingAppId::Browser,
                bundle_id: "com.apple.safari".to_owned(),
            },
            &cfg,
        ));
        assert!(!meeting_targets_share_group(
            &ActiveMeetingTarget {
                app_id: MeetingAppId::Zoom,
                bundle_id: "zoom.exe".to_owned(),
            },
            &ActiveMeetingTarget {
                app_id: MeetingAppId::Teams,
                bundle_id: "ms-teams.exe".to_owned(),
            },
            &cfg,
        ));

        // Case 2: Meeting was manually stopped (failed_target == None) -> recovery runs ->
        // detector MUST stay latched so manually stopped meeting does NOT restart.
        let mut manual_stop_failed_target = None;
        assert!(!record_capture_ready_and_reconcile_auto_start(
            &mut alerts,
            &mut avail,
            true,
            RecorderState::StandbyPreRoll,
            &mut detector,
            &mut manual_stop_failed_target,
        ));
        let ev_after_manual_stop =
            detector.evaluate(t0 + Duration::from_secs(3), &[zoom_exe_snap()], false);
        assert!(
            ev_after_manual_stop.event.is_none(),
            "manually stopped meeting must stay stopped after recovery, got {:?}",
            ev_after_manual_stop.event
        );
    }

    #[test]
    fn status_snapshot_capture_availability_defaults_ready_and_tracks_missing_mic() {
        let startup = RuntimeStartupArgs::new(PathBuf::from("/tmp/heard-avail-test"));
        let cfg = RecorderConfig::default();
        let mut snap = RuntimeStatusSnapshot::initial(&startup, &cfg, true);
        assert_eq!(snap.capture_availability, CaptureAvailability::Ready);
        assert!(!snap.is_microphone_unavailable());

        // Legacy snapshot JSON without capture_availability deserializes as Ready.
        let mut val = serde_json::to_value(&snap).unwrap();
        val.as_object_mut().unwrap().remove("capture_availability");
        let parsed: RuntimeStatusSnapshot = serde_json::from_value(val).unwrap();
        assert_eq!(parsed.capture_availability, CaptureAvailability::Ready);
        assert!(!parsed.is_microphone_unavailable());

        // Setting CaptureAvailability::NoInputDevice marks microphone unavailable even without alerts.
        snap.capture_availability = CaptureAvailability::NoInputDevice;
        assert!(snap.is_microphone_unavailable());

        // Recovery clears both capture_availability and MicrophoneUnavailable alert.
        let mut alerts = vec![PlatformAlert {
            kind: PlatformAlertKind::MicrophoneUnavailable,
            title: "No Microphone Detected".to_owned(),
            message: "connect mic".to_owned(),
            silent_secs: None,
        }];
        let mut avail = CaptureAvailability::NoInputDevice;
        record_capture_ready(&mut alerts, &mut avail);
        assert_eq!(avail, CaptureAvailability::Ready);
        assert!(alerts.is_empty());
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn missing_mic_preserves_auto_detect_preference_persists_across_restart_and_clears_on_recovery() {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("hr-no-mic-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let mic_present = Arc::new(AtomicBool::new(false));
        let make_hooks = |mic_flag: Arc<AtomicBool>| {
            let probe_flag = Arc::clone(&mic_flag);
            MacosTestHooks {
                tcc_probe: Arc::new(|audio_process_count| {
                    Some(MacosTccReadiness {
                        microphone_status: "Authorized".to_owned(),
                        microphone_authorized: true,
                        tap_api_supported: true,
                        tap_bundle_id_filter_supported: false,
                        system_audio_permission_note: String::new(),
                        bundle_id: "app.heard.desktop".to_owned(),
                        signing_status: "signed".to_owned(),
                        usage_descriptions_present: true,
                        audio_process_count,
                    })
                }),
                mic_status_probe: Arc::new(|| ("Authorized".to_owned(), true)),
                on_capture_start: Arc::new(|| {
                    anyhow::Error::new(crate::capture::mic::NoInputDeviceError::new(
                        "Windows returned an error: 找不到元素。 (0x80070490)",
                    ))
                    .context("failed to start Windows raw WASAPI microphone capture")
                }),
                input_device_probe: Some(Arc::new(move || {
                    if probe_flag.load(Ordering::Acquire) {
                        Ok(())
                    } else {
                        Err(anyhow::Error::new(
                            crate::capture::mic::NoInputDeviceError::new(
                                "Windows returned an error: 找不到元素。 (0x80070490)",
                            ),
                        ))
                    }
                })),
            }
        };

        let mut startup = RuntimeStartupArgs::new(dir.clone());
        startup.server_url = Some(String::new());
        startup.auth_token = Some(String::new());
        let handle = RecorderRuntime::spawn_with_macos_test_hooks(
            startup.clone(),
            make_hooks(Arc::clone(&mic_present)),
        )
        .unwrap();

        // Enable auto_detect while no input device is present: preference MUST stay saved,
        // and structured missing-mic state + alert MUST be populated immediately.
        let outcome = handle.set_auto_detect(true).unwrap();
        assert!(outcome.snapshot.auto_detect);
        assert!(
            outcome
                .warnings
                .iter()
                .any(|w| w.kind == ConfigApplyWarningKind::StandbyPreRollStartFailed)
        );
        let persisted = RecorderConfig::load(&dir).unwrap();
        assert!(persisted.auto_detect, "auto_detect preference must stay persisted");

        let wait_snapshot =
            |h: &RecorderRuntimeHandle, pred: &dyn Fn(&RuntimeStatusSnapshot) -> bool, label: &str| {
                let deadline = Instant::now() + Duration::from_secs(1);
                loop {
                    let snap = h.status_snapshot();
                    if pred(&snap) {
                        return snap;
                    }
                    assert!(
                        Instant::now() < deadline,
                        "timed out waiting for snapshot condition ({label}); latest={snap:?}"
                    );
                    std::thread::sleep(Duration::from_millis(10));
                }
            };

        let snap = wait_snapshot(
            &handle,
            &|s| {
                s.auto_detect
                    && s.capture_availability == CaptureAvailability::NoInputDevice
                    && s.alerts
                        .iter()
                        .any(|a| a.kind == PlatformAlertKind::MicrophoneUnavailable)
            },
            "MicrophoneUnavailable alert after enabling auto_detect",
        );
        assert!(snap.is_microphone_unavailable());

        // Dismissing alerts clears transient banner but keeps capture_availability honest.
        handle.dismiss_alerts();
        let after_dismiss = wait_snapshot(
            &handle,
            &|s| s.alerts.is_empty(),
            "alerts cleared after dismiss",
        );
        assert_eq!(
            after_dismiss.capture_availability,
            CaptureAvailability::NoInputDevice
        );
        assert!(after_dismiss.is_microphone_unavailable());

        handle.shutdown_and_join();

        // Restarting with persisted auto_detect=true MUST consistently re-populate the alert.
        let restarted = RecorderRuntime::spawn_with_macos_test_hooks(
            startup.clone(),
            make_hooks(Arc::clone(&mic_present)),
        )
        .unwrap();
        let restart_snap = restarted.status_snapshot();
        assert!(restart_snap.auto_detect);
        assert_eq!(
            restart_snap.capture_availability,
            CaptureAvailability::NoInputDevice
        );
        assert!(
            restart_snap
                .alerts
                .iter()
                .any(|a| a.kind == PlatformAlertKind::MicrophoneUnavailable),
            "expected MicrophoneUnavailable alert after restart, got: {:?}",
            restart_snap.alerts
        );

        // Retrying while still missing returns Err and preserves the alert cleanly.
        assert!(restarted.retry_capture().is_err());
        assert!(restarted.status_snapshot().is_microphone_unavailable());

        // Switching to preroll_secs == 0 and toggling auto_detect off/on still probes input
        // availability independently of standby_changed, populating NoInputDevice immediately.
        let disable_preroll = SettingsSaveDelta {
            patch: ConfigPatch {
                preroll_secs: Some(0),
                auto_detect: Some(false),
                ..ConfigPatch::default()
            },
            ..SettingsSaveDelta::default()
        };
        restarted.apply_settings_delta(disable_preroll).unwrap();
        restarted.dismiss_alerts();
        let _ = wait_snapshot(
            &restarted,
            &|s| !s.auto_detect && s.alerts.is_empty(),
            "alerts dismissed with auto_detect=false",
        );
        let reenable = restarted.set_auto_detect(true).unwrap();
        assert!(reenable.snapshot.auto_detect);
        assert!(
            reenable.has_warnings()
                && reenable
                    .warnings
                    .iter()
                    .any(|w| w.kind == ConfigApplyWarningKind::StandbyPreRollStartFailed),
            "zero-preroll auto_detect toggle with missing mic must return a warning so desktop does not report plain enabled: {:?}",
            reenable.warnings
        );
        let zero_preroll_snap = wait_snapshot(
            &restarted,
            &|s| {
                s.auto_detect
                    && s.capture_availability == CaptureAvailability::NoInputDevice
                    && s.alerts
                        .iter()
                        .any(|a| a.kind == PlatformAlertKind::MicrophoneUnavailable)
            },
            "auto_detect toggle with preroll_secs=0 must still probe input availability",
        );
        assert!(zero_preroll_snap.is_microphone_unavailable());

        // Connecting a microphone and calling retry_capture (with preroll_secs == 0, endpoint-only
        // probe) returns InputDeviceDetected and clears stale missing-mic state!
        mic_present.store(true, Ordering::Release);
        let retry_outcome = restarted
            .retry_capture()
            .expect("retry_capture must succeed once input device is available");
        assert_eq!(retry_outcome, RetryCaptureOutcome::InputDeviceDetected);
        let recovered_snap = wait_snapshot(
            &restarted,
            &|s| s.capture_availability == CaptureAvailability::Ready && s.alerts.is_empty(),
            "stale missing-mic alert must clear immediately after successful retry_capture",
        );
        assert!(recovered_snap.auto_detect);
        assert!(!recovered_snap.is_microphone_unavailable());

        restarted.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn config_save_recovery_re_evaluates_failed_auto_start_while_preserving_manual_stop() {
        use crate::detect::rules::MeetingEvent;
        use crate::detect::{AttributedApp, AttributionSource, AudioProcessSnapshot};

        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir =
            std::env::temp_dir().join(format!("hr-cfg-save-rec-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let initial_disk = RecorderConfig {
            auto_detect: true,
            preroll_secs: 0,
            ..RecorderConfig::default()
        };
        initial_disk.save(&dir).unwrap();

        let resolved =
            ResolvedRuntimeArgs::from_cli(Some(dir.clone()), None, None, false).unwrap();
        let runtime_cfg =
            DaemonRuntimeConfig::from_runtime(&resolved, DaemonCliOverrides::default()).unwrap();
        let mut blacklist = runtime_cfg.persisted.to_blacklist_config(&[], false);
        let detector_config = runtime_cfg.effective.to_detector_config(
            Duration::from_secs_f64(runtime_cfg.effective.end_grace_secs),
            &blacklist,
        );
        let mut opts = DaemonOptions {
            data_dir: dir.clone(),
            sample_rate: 48_000,
            drift_compensation: false,
            watchdog_config: WatchdogConfig::default(),
            extra_exclude_apps: Vec::new(),
            no_default_blacklist: false,
            detector_config: detector_config.clone(),
            runtime_cfg,
            config_revision: 1,
            focus_window_callback: None,
            active_recording_title: None,
            active_recording_tags: Vec::new(),
        };
        let outbox = Outbox::new(dir.clone());
        let mut uploader = UploaderHandle::spawn(dir.clone(), None).unwrap();
        let sealer = SealingHandle::spawn(dir.clone(), uploader.trigger_sender()).unwrap();
        let process_watcher =
            crate::detect::macos_procs::MacosAudioProcessWatcher::start(DEFAULT_HAL_DEBOUNCE)
                .unwrap();
        let mut meeting_detector = MeetingDetector::new(detector_config);
        let mut state_machine = StateMachine::new();
        let mut active_capture = None;
        let stop_requested = Arc::new(AtomicBool::new(false));
        let mut alerts = vec![PlatformAlert {
            kind: PlatformAlertKind::MicrophoneUnavailable,
            title: "No Microphone Detected".to_owned(),
            message: "connect mic".to_owned(),
            silent_secs: None,
        }];
        let mut capture_availability = CaptureAvailability::NoInputDevice;
        let mut cached_tcc = None;

        let zoom_snap = AudioProcessSnapshot {
            audio_object_id: 7,
            pid: 7777,
            raw_bundle_id: Some("zoom.exe".to_owned()),
            attributed: AttributedApp {
                bundle_id: "zoom.exe".to_owned(),
                app_name: "Zoom".to_owned(),
                pid: 7777,
                audio_object_id: 7,
                attribution_source: AttributionSource::OutermostAppBundle,
            },
            is_running: true,
            is_running_input: true,
            is_running_output: true,
            is_self: false,
        };
        let t0 = Instant::now();
        let ev1 = meeting_detector.evaluate(t0, std::slice::from_ref(&zoom_snap), false);
        let mut failed_auto_start_target = match ev1.event {
            Some(ref ev @ MeetingEvent::MeetingStarted { .. }) => ev.active_target(),
            other => panic!("expected MeetingStarted, got {other:?}"),
        };
        assert!(failed_auto_start_target.is_some());

        let hooks = MacosTestHooks {
            tcc_probe: Arc::new(|_| None),
            mic_status_probe: Arc::new(|| ("Authorized".to_owned(), true)),
            on_capture_start: Arc::new(|| anyhow::anyhow!("unused")),
            input_device_probe: Some(Arc::new(|| Ok(()))),
        };
        let mut ctx = MacosDaemonControlState {
            opts: &mut opts,
            outbox: &outbox,
            blacklist: &mut blacklist,
            uploader: &mut uploader,
            sealer: &sealer,
            process_watcher: &process_watcher,
            meeting_detector: &mut meeting_detector,
            state_machine: &mut state_machine,
            active_capture: &mut active_capture,
            stop_requested: &stop_requested,
            alerts: &mut alerts,
            capture_availability: &mut capture_availability,
            failed_auto_start_target: &mut failed_auto_start_target,
            cached_tcc: &mut cached_tcc,
            hooks: Some(&hooks),
        };

        // Saving config after plugging in a mic recovers Ready AND resets meeting_detector so the
        // ongoing Zoom meeting immediately re-emits MeetingStarted.
        let save_delta = SettingsSaveDelta {
            patch: ConfigPatch {
                retain_uploaded: Some(true),
                ..ConfigPatch::default()
            },
            ..SettingsSaveDelta::default()
        };
        let prepared = ctx
            .opts
            .runtime_cfg
            .prepare_settings_delta(&dir, &save_delta, &[], false)
            .unwrap();
        let outcome =
            apply_macos_prepared_reload_with(&mut ctx, prepared, true, None, |_| Ok(())).unwrap();
        assert!(!outcome.has_warnings());
        assert_eq!(*ctx.capture_availability, CaptureAvailability::Ready);
        assert!(ctx.alerts.is_empty());
        assert!(ctx.failed_auto_start_target.is_none());

        let ev_after_save =
            ctx.meeting_detector
                .evaluate(t0 + Duration::from_secs(1), std::slice::from_ref(&zoom_snap), false);
        assert!(
            matches!(ev_after_save.event, Some(MeetingEvent::MeetingStarted { .. })),
            "config-save recovery must re-trigger failed auto-start meeting: {:?}",
            ev_after_save.event
        );

        // Now simulate manual stop (failed_auto_start_target remains None) and save config again:
        // meeting_detector MUST stay latched so the manually stopped meeting does not restart.
        let save_delta2 = SettingsSaveDelta {
            patch: ConfigPatch {
                retain_uploaded: Some(false),
                ..ConfigPatch::default()
            },
            ..SettingsSaveDelta::default()
        };
        let prepared2 = ctx
            .opts
            .runtime_cfg
            .prepare_settings_delta(&dir, &save_delta2, &[], false)
            .unwrap();
        apply_macos_prepared_reload_with(&mut ctx, prepared2, true, None, |_| Ok(())).unwrap();
        let ev_manual_stop =
            ctx.meeting_detector
                .evaluate(t0 + Duration::from_secs(2), std::slice::from_ref(&zoom_snap), false);
        assert!(
            ev_manual_stop.event.is_none(),
            "config save after manual stop must keep meeting suppressed: {:?}",
            ev_manual_stop.event
        );

        sealer.shutdown_and_join();
        uploader.shutdown_and_join_bounded(Duration::from_secs(2));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn endpoint_only_probe_clears_only_missing_mic_and_preserves_capture_warning() {
        let mut alerts = vec![
            PlatformAlert {
                kind: PlatformAlertKind::MicrophoneUnavailable,
                title: "No Microphone Detected".to_owned(),
                message: "no mic".to_owned(),
                silent_secs: None,
            },
            PlatformAlert {
                kind: PlatformAlertKind::CaptureWarning,
                title: "Capture Start Failed".to_owned(),
                message: "AUDCLNT_E_DEVICE_IN_USE".to_owned(),
                silent_secs: None,
            },
        ];
        let mut avail = CaptureAvailability::NoInputDevice;

        record_input_endpoint_detected(&mut alerts, &mut avail);

        assert_eq!(avail, CaptureAvailability::Ready);
        assert!(
            !alerts
                .iter()
                .any(|a| a.kind == PlatformAlertKind::MicrophoneUnavailable),
            "endpoint-only probe must clear MicrophoneUnavailable"
        );
        assert!(
            alerts.iter().any(|a| {
                a.kind == PlatformAlertKind::CaptureWarning
                    && a.message.contains("AUDCLNT_E_DEVICE_IN_USE")
            }),
            "endpoint-only probe must NOT clear an unrelated CaptureWarning: {alerts:?}"
        );

        // Full capture recovery still clears CaptureWarning once a stream is actually verified.
        record_capture_ready(&mut alerts, &mut avail);
        assert!(alerts.is_empty());
    }

    #[test]
    fn background_capture_failure_suppresses_re_alert_while_dismissed_and_resets_on_recovery() {
        let mut alerts = Vec::new();
        let mut avail = CaptureAvailability::Ready;
        let mut dismissed = false;

        let no_mic_err: anyhow::Error =
            crate::capture::mic::NoInputDeviceError::new("0x80070490").into();

        // Initial background disconnect populates alert and NoInputDevice.
        record_background_capture_failure(
            &mut alerts,
            &mut avail,
            &mut dismissed,
            &no_mic_err,
            "Microphone Interrupted",
        );
        assert_eq!(avail, CaptureAvailability::NoInputDevice);
        assert_eq!(alerts.len(), 1);
        assert_eq!(alerts[0].kind, PlatformAlertKind::MicrophoneUnavailable);

        // User dismisses alert during the disconnect episode.
        alerts.clear();
        dismissed = true;

        // Repeated background rebuild retries fail with the same missing-mic error:
        // capture_availability stays NoInputDevice, but banner is NOT re-added.
        record_background_capture_failure(
            &mut alerts,
            &mut avail,
            &mut dismissed,
            &no_mic_err,
            "Microphone Interrupted",
        );
        assert_eq!(avail, CaptureAvailability::NoInputDevice);
        assert!(
            alerts.is_empty(),
            "background retry must not re-populate dismissed MicrophoneUnavailable during same episode"
        );

        // If a different error (e.g. device-in-use) occurs, it clears dismissal latch and surfaces.
        let busy_err = anyhow::anyhow!("AUDCLNT_E_DEVICE_IN_USE");
        record_background_capture_failure(
            &mut alerts,
            &mut avail,
            &mut dismissed,
            &busy_err,
            "Microphone Interrupted",
        );
        assert_eq!(avail, CaptureAvailability::Ready);
        assert!(!dismissed);
        assert_eq!(alerts.len(), 1);
        assert_eq!(alerts[0].kind, PlatformAlertKind::CaptureWarning);

        // Recovering capture resets dismissal latch so a future disconnect episode alerts again.
        record_capture_ready(&mut alerts, &mut avail);
        dismissed = false;
        record_background_capture_failure(
            &mut alerts,
            &mut avail,
            &mut dismissed,
            &no_mic_err,
            "Microphone Interrupted",
        );
        assert_eq!(avail, CaptureAvailability::NoInputDevice);
        assert_eq!(alerts.len(), 1);
        assert_eq!(alerts[0].kind, PlatformAlertKind::MicrophoneUnavailable);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn request_outbox_flush_broadcasts_completion_for_empty_partial_and_offline() {
        use crate::chunker::ChunkedSessionWriter;
        use std::io::{Read, Write};
        use std::net::TcpListener;

        fn seed_outbox_ogg(dir: &std::path::Path, app: &str) -> String {
            let cfg = ChunkedSessionConfig::new(dir.to_path_buf(), app, 8_000, 60);
            let mut writer = ChunkedSessionWriter::create(cfg).unwrap();
            writer.write_frame(120, -120).unwrap();
            let sealed = writer.finish_and_seal().unwrap().expect("sealed");
            sealed.session_client_id
        }

        fn read_http_request_and_reply(stream: &mut std::net::TcpStream, status_line: &str, body: &str) {
            let _ = stream.set_read_timeout(Some(Duration::from_secs(2)));
            let mut header_buf = Vec::new();
            let mut tmp = [0u8; 4096];
            let mut content_len: usize = 0;
            let mut body_start = None;
            while body_start.is_none() {
                let n = stream.read(&mut tmp).unwrap_or(0);
                if n == 0 {
                    break;
                }
                header_buf.extend_from_slice(&tmp[..n]);
                if let Some(pos) = header_buf.windows(4).position(|w| w == b"\r\n\r\n") {
                    let hdr = String::from_utf8_lossy(&header_buf[..pos]);
                    for line in hdr.lines() {
                        if let Some(v) = line.strip_prefix("Content-Length:").or_else(|| line.strip_prefix("content-length:")) {
                            content_len = v.trim().parse().unwrap_or(0);
                        }
                    }
                    if hdr.to_ascii_lowercase().contains("expect: 100-continue") {
                        let _ = stream.write_all(b"HTTP/1.1 100 Continue\r\n\r\n");
                        let _ = stream.flush();
                    }
                    body_start = Some(pos + 4);
                }
            }
            if let Some(start) = body_start {
                let mut already = header_buf.len().saturating_sub(start);
                while already < content_len {
                    let n = stream.read(&mut tmp).unwrap_or(0);
                    if n == 0 {
                        break;
                    }
                    already += n;
                }
            }
            let resp = format!(
                "HTTP/1.1 {status_line}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            );
            let _ = stream.write_all(resp.as_bytes());
            let _ = stream.flush();
        }

        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("hr-flush-snap-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        // Reserve an ephemeral port and close the listener so initial upload fails offline.
        let offline_port = {
            let l = TcpListener::bind("127.0.0.1:0").unwrap();
            l.local_addr().unwrap().port()
        };
        let sid1 = seed_outbox_ogg(&dir, "zoom");
        let sid2 = seed_outbox_ogg(&dir, "feishu");

        RecorderConfig {
            server_url: Some(format!("http://127.0.0.1:{offline_port}")),
            auth_token: Some("tok-live".to_owned()),
            retain_uploaded: true,
            ..RecorderConfig::default()
        }
        .save(&dir)
        .unwrap();

        let handle = RecorderRuntime::spawn(RuntimeStartupArgs::new(dir.clone())).unwrap();
        let (tx, rx) = mpsc::channel::<RuntimeStatusSnapshot>();
        handle.subscribe_status(Arc::new(move |snap| {
            let _ = tx.send(snap.clone());
        }));

        let wait_snapshot =
            |pred: &dyn Fn(&RuntimeStatusSnapshot) -> bool, label: &str| -> RuntimeStatusSnapshot {
                let latest = handle.status_snapshot();
                if pred(&latest) {
                    return latest;
                }
                let deadline = Instant::now() + Duration::from_secs(2);
                while Instant::now() < deadline {
                    let rem = deadline.saturating_duration_since(Instant::now());
                    if let Ok(snap) = rx.recv_timeout(rem.min(Duration::from_millis(50)))
                        && pred(&snap)
                    {
                        return snap;
                    }
                    let cur = handle.status_snapshot();
                    if pred(&cur) {
                        return cur;
                    }
                }
                panic!(
                    "timed out (<2s) waiting for {label}; latest={:?}",
                    handle.status_snapshot()
                );
            };

        // 1. Offline manual flush: completes quickly with retryable_failed == 2, outbox_flushing == false.
        let seq_offline = handle.request_outbox_flush().unwrap();
        let snap_offline = wait_snapshot(
            &|s| {
                !s.outbox_flushing
                    && s.last_outbox_flush
                        .as_ref()
                        .is_some_and(|f| f.trigger_seq >= seq_offline)
            },
            "offline flush completion",
        );
        let f_off = snap_offline.last_outbox_flush.as_ref().unwrap();
        assert_eq!(f_off.uploaded, 0);
        assert_eq!(f_off.retryable_failed, 2);
        assert_eq!(f_off.permanent_failed, 0);
        assert_eq!(f_off.remaining_pending, 2);
        assert_eq!(f_off.last_error_kind.as_deref(), Some("network_or_io_error"));
        assert_eq!(snap_offline.outbox_pending, 2);

        // 2. Bring mock HTTP server online on the same port and return 201 for both queued sessions.
        let listener = TcpListener::bind(("127.0.0.1", offline_port)).unwrap();
        let server_ok = thread::spawn(move || {
            for idx in 0..2 {
                if let Ok((mut stream, _)) = listener.accept() {
                    let body = format!(
                        r#"{{"session_id":"srv-s-{idx}","job_id":"srv-j-{idx}","deduplicated":false,"status":"queued"}}"#
                    );
                    read_http_request_and_reply(&mut stream, "201 Created", &body);
                }
            }
        });

        let seq_ok = handle.request_outbox_flush().unwrap();
        assert!(seq_ok > seq_offline);
        let snap_ok = wait_snapshot(
            &|s| {
                !s.outbox_flushing
                    && s.outbox_pending == 0
                    && s.last_outbox_flush
                        .as_ref()
                        .is_some_and(|f| f.trigger_seq >= seq_ok)
            },
            "online flush-to-empty completion",
        );
        let f_ok = snap_ok.last_outbox_flush.as_ref().unwrap();
        assert_eq!(f_ok.uploaded, 2);
        assert_eq!(f_ok.retryable_failed, 0);
        assert_eq!(f_ok.permanent_failed, 0);
        assert_eq!(f_ok.remaining_pending, 0);
        assert_eq!(snap_ok.outbox_pending, 0);
        assert_eq!(snap_ok.outbox_failed, 0);
        server_ok.join().unwrap();

        // Retained uploaded copies must not contain stale pending upload_state.json.
        for sid in [&sid1, &sid2] {
            let retained = dir.join("uploaded").join(sid);
            assert!(retained.join("audio.ogg").is_file());
            assert!(retained.join("meta.json").is_file());
            assert!(
                !retained.join("upload_state.json").exists(),
                "retained session {sid} must not retain stale upload_state.json"
            );
        }

        // 3. Partial failure: 1 succeeds (201) and 1 fails permanently (413).
        let _sid3 = seed_outbox_ogg(&dir, "zoom");
        let _sid4 = seed_outbox_ogg(&dir, "teams");
        let listener_partial = TcpListener::bind(("127.0.0.1", offline_port)).unwrap();
        let server_partial = thread::spawn(move || {
            for idx in 0..2 {
                if let Ok((mut stream, _)) = listener_partial.accept() {
                    if idx == 0 {
                        let body = r#"{"session_id":"srv-p-0","job_id":"srv-jp-0","deduplicated":false,"status":"queued"}"#;
                        read_http_request_and_reply(&mut stream, "201 Created", body);
                    } else {
                        read_http_request_and_reply(
                            &mut stream,
                            "413 Payload Too Large",
                            r#"{"error":"too large"}"#,
                        );
                    }
                }
            }
        });

        let seq_partial = handle.request_outbox_flush().unwrap();
        let snap_partial = wait_snapshot(
            &|s| {
                !s.outbox_flushing
                    && s.last_outbox_flush
                        .as_ref()
                        .is_some_and(|f| f.trigger_seq >= seq_partial)
            },
            "partial failure flush completion",
        );
        let f_part = snap_partial.last_outbox_flush.as_ref().unwrap();
        assert_eq!(f_part.uploaded, 1);
        assert_eq!(f_part.permanent_failed, 1);
        assert_eq!(f_part.retryable_failed, 0);
        assert_eq!(f_part.remaining_pending, 0);
        assert_eq!(f_part.remaining_failed, 1);
        assert_eq!(snap_partial.outbox_pending, 0);
        assert_eq!(snap_partial.outbox_failed, 1);
        server_partial.join().unwrap();

        handle.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(any(target_os = "macos", target_os = "windows"))]
    #[test]
    fn quick_note_prioritizes_in_flight_sealing_and_timestamps_and_clears_title() {
        use crate::meta::{IngestMeta, SealedSessionMetaParams};
        use crate::outbox::UploadState;
        use sha2::{Digest, Sha256};

        let dir = std::env::temp_dir().join(format!(
            "heard-runtime-quick-note-priority-{}",
            std::process::id()
        ));
        let _ = std::fs::remove_dir_all(&dir);
        let outbox = Outbox::new(dir.clone());

        // Seed an OLD FailedPermanent entry in outbox (2026-12-01).
        let old_sid = "550e8400-e29b-41d4-a716-446655440701".to_owned();
        let old_dir = outbox.root().join(&old_sid);
        std::fs::create_dir_all(&old_dir).unwrap();
        let old_bytes = b"old-failed-ogg";
        let old_sha: String = Sha256::digest(old_bytes)
            .iter()
            .map(|b| format!("{b:02x}"))
            .collect();
        let old_started = parse_strict_rfc3339("2026-12-01T10:00:00Z").unwrap();
        let old_ended = parse_strict_rfc3339("2026-12-01T10:30:00Z").unwrap();
        let old_meta = IngestMeta::for_sealed_desktop_session(SealedSessionMetaParams {
            session_client_id: old_sid.clone(),
            source_app: "zoom".to_owned(),
            sample_rate_hz: 48_000,
            started_at: old_started,
            ended_at: old_ended,
            duration_ms: 1_800_000,
            sha256: old_sha,
            title_hint: Some("Stale Failed Meeting".to_owned()),
            tags: vec!["old".to_owned()],
        })
        .unwrap();
        std::fs::write(old_dir.join("audio.ogg"), old_bytes).unwrap();
        std::fs::write(
            old_dir.join("meta.json"),
            old_meta.to_validated_json_bytes().unwrap(),
        )
        .unwrap();
        let old_entry = outbox.reload_entry(&old_dir).unwrap().unwrap();
        let mut perm = UploadState::new_pending();
        perm.record_permanent_failure("HTTP 401");
        outbox.save_state(&old_entry, &perm).unwrap();

        // A NEWER uploaded meeting on the server (2026-12-20T10:30:00Z).
        let uploaded = vec![UploadedSessionRecord {
            session_client_id: "550e8400-e29b-41d4-a716-446655440702".to_owned(),
            server_url: "https://heard.example.com".to_owned(),
            session_id: "srv_newer".to_owned(),
            job_id: "job_newer".to_owned(),
            source_app: "teams".to_owned(),
            title_hint: Some("Newer Uploaded Meeting".to_owned()),
            tags: vec!["weekly".to_owned()],
            ended_at: Some("2026-12-20T10:30:00Z".to_owned()),
            uploaded_at: "2026-12-20T10:31:00Z".to_owned(),
            deduplicated: false,
            job_status: "done".to_owned(),
            job_stage: Some("done".to_owned()),
            failed_stage: None,
            summary_title: Some("Newer Uploaded Meeting".to_owned()),
            summary_ready_notified: false,
            echo_detected: false,
            echo_segments_removed: 0,
            echo_bleed_ratio: 0.0,
            echo_tip_notified: false,
        }];

        let (up_tx, _up_rx) = mpsc::channel();
        let sealer = SealingHandle::spawn(dir.clone(), up_tx).unwrap();

        // 1. Without any in-flight sealing session, the NEWER uploaded session must win over the
        //    older FailedPermanent outbox entry (P2 #1 timestamp priority).
        let picked = resolve_non_recording_recent_session_ref(&outbox, &sealer, &uploaded)
            .expect("must resolve recent session");
        assert_eq!(
            picked.session_client_id,
            "550e8400-e29b-41d4-a716-446655440702"
        );
        assert_eq!(picked.server_session_id.as_deref(), Some("srv_newer"));

        // 2. When a JUST-ENDED session is in-flight sealing (2026-12-20T11:00:00Z), it must win
        //    immediately in Quick Note, and queuing a patch with `Some("")` must clear its title
        //    atomically under the single SealingHandle lock (P2 #1 + P2 #2).
        let sealing_sid = "550e8400-e29b-41d4-a716-446655440703".to_owned();
        {
            let mut guard = sealer.state.lock().unwrap();
            guard.in_flight.push(InFlightSealingSession {
                info: RecentSessionRef {
                    session_client_id: sealing_sid.clone(),
                    source_app: "zoom".to_owned(),
                    title_hint: Some("Auto Window Title".to_owned()),
                    tags: vec!["auto".to_owned()],
                    server_session_id: None,
                    is_recording: false,
                },
                ended_at: "2026-12-20T11:00:00Z".to_owned(),
            });
        }
        let picked_sealing = resolve_non_recording_recent_session_ref(&outbox, &sealer, &uploaded)
            .expect("must resolve in-flight sealing session");
        assert_eq!(picked_sealing.session_client_id, sealing_sid);
        assert_eq!(
            picked_sealing.title_hint.as_deref(),
            Some("Auto Window Title")
        );

        let dummy_uploader = UploaderHandle::spawn(dir.clone(), None).unwrap();
        let outcome = apply_non_recording_session_metadata_update(
            None,
            Some("".to_owned()),
            Some(vec!["cleaned".to_owned()]),
            &outbox,
            &sealer,
            &dummy_uploader,
        )
        .expect("must target in-flight sealing session");
        assert_eq!(outcome.target, SessionMetadataUpdateTarget::PendingSealing);
        assert_eq!(outcome.session_client_id, sealing_sid);

        let updated_in_flight =
            resolve_non_recording_recent_session_ref(&outbox, &sealer, &uploaded)
                .expect("still in-flight");
        assert_eq!(updated_in_flight.title_hint, None);
        assert_eq!(updated_in_flight.tags, vec!["cleaned".to_owned()]);

        // 3. Clearing title_hint on a local outbox entry explicitly via `Some("")` must clear it.
        let outbox_outcome = apply_non_recording_session_metadata_update(
            Some(&old_sid),
            Some("".to_owned()),
            None,
            &outbox,
            &sealer,
            &dummy_uploader,
        )
        .expect("must update outbox entry");
        assert_eq!(
            outbox_outcome.target,
            SessionMetadataUpdateTarget::LocalOutbox
        );
        let reloaded_old = outbox.reload_entry(&old_dir).unwrap().unwrap();
        assert_eq!(reloaded_old.meta.title_hint, None);

        sealer.shutdown_and_join();
        dummy_uploader.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(any(target_os = "macos", target_os = "windows"))]
    #[test]
    fn poll_active_recent_jobs_marks_404_terminal_and_stops_polling() {
        use std::io::{Read, Write};
        use std::net::TcpListener;

        let dir = std::env::temp_dir().join(format!(
            "heard-runtime-poll-404-{}",
            std::process::id()
        ));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let hits = Arc::new(AtomicUsize::new(0));
        let hits_bg = Arc::clone(&hits);
        let server_done = Arc::new(AtomicBool::new(false));
        let server_done_bg = Arc::clone(&server_done);
        listener.set_nonblocking(true).unwrap();

        let server = thread::spawn(move || {
            let deadline = Instant::now() + Duration::from_secs(5);
            while !server_done_bg.load(Ordering::Acquire) && Instant::now() < deadline {
                match listener.accept() {
                    Ok((mut stream, _)) => {
                        hits_bg.fetch_add(1, Ordering::AcqRel);
                        let _ = stream.set_read_timeout(Some(Duration::from_secs(1)));
                        let mut buf = [0u8; 2048];
                        let _ = stream.read(&mut buf);
                        let body = r#"{"error":"not found"}"#;
                        let resp = format!(
                            "HTTP/1.1 404 Not Found\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                            body.len(),
                            body
                        );
                        let _ = stream.write_all(resp.as_bytes());
                        let _ = stream.flush();
                    }
                    Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => {
                        thread::sleep(Duration::from_millis(10));
                    }
                    Err(_) => break,
                }
            }
        });

        let server_url = format!("http://{addr}");
        let recent_store = RecentUploadsStore::new(&dir);
        recent_store
            .record_upload(UploadedSessionRecord {
                session_client_id: "client-404".to_owned(),
                server_url: server_url.clone(),
                session_id: "sess_deleted".to_owned(),
                job_id: "job_deleted".to_owned(),
                source_app: "zoom".to_owned(),
                title_hint: Some("Deleted Meeting".to_owned()),
                tags: Vec::new(),
                ended_at: Some(format_rfc3339_utc(now_utc()).unwrap()),
                uploaded_at: format_rfc3339_utc(now_utc()).unwrap(),
                deduplicated: false,
                job_status: "processing".to_owned(),
                job_stage: Some("transcribing".to_owned()),
                failed_stage: None,
                summary_title: None,
                summary_ready_notified: false,
                echo_detected: false,
                echo_segments_removed: 0,
                echo_bleed_ratio: 0.0,
                echo_tip_notified: false,
            })
            .unwrap();

        let uploader = Uploader::new(UploaderConfig::new(server_url, "tok")).unwrap();
        let stop = AtomicBool::new(false);

        let updated = poll_active_recent_jobs(&uploader, &recent_store, &stop)
            .expect("first poll should record not_found");
        assert_eq!(updated[0].job_status, "not_found");
        assert!(updated[0].is_terminal_job_status());
        assert_eq!(hits.load(Ordering::Acquire), 1);

        // Second poll must skip the job completely without contacting the server.
        assert!(poll_active_recent_jobs(&uploader, &recent_store, &stop).is_none());
        assert_eq!(hits.load(Ordering::Acquire), 1);

        server_done.store(true, Ordering::Release);
        let _ = server.join();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(any(target_os = "macos", target_os = "windows"))]
    #[test]
    fn poll_active_recent_jobs_captures_echo_telemetry_with_zero_extra_requests() {
        use std::io::{BufRead, BufReader, Write};
        use std::net::TcpListener;

        let dir = std::env::temp_dir().join(format!("hr-poll-echo-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();

        let requested_paths = Arc::new(Mutex::new(Vec::<String>::new()));
        let requested_paths_bg = Arc::clone(&requested_paths);
        let job_poll_count = Arc::new(AtomicUsize::new(0));
        let job_poll_count_bg = Arc::clone(&job_poll_count);

        let srv = thread::spawn(move || {
            for _ in 0..5 {
                let (mut s, _) = listener.accept().unwrap();
                let mut reader = BufReader::new(s.try_clone().unwrap());
                let mut req_line = String::new();
                reader.read_line(&mut req_line).unwrap();
                let path = req_line
                    .split_whitespace()
                    .nth(1)
                    .unwrap_or("")
                    .to_owned();
                loop {
                    let mut h = String::new();
                    reader.read_line(&mut h).unwrap();
                    if h.trim().is_empty() {
                        break;
                    }
                }
                requested_paths_bg.lock().unwrap().push(path.clone());

                let (status_line, body) = if path == "/api/v1/jobs/job_echo_1" {
                    let n = job_poll_count_bg.fetch_add(1, Ordering::SeqCst);
                    if n == 0 {
                        (
                            "HTTP/1.1 200 OK",
                            r#"{"job_id":"job_echo_1","session_id":"sess_echo_1","status":"running","stage":"asr"}"#,
                        )
                    } else {
                        (
                            "HTTP/1.1 200 OK",
                            r#"{"job_id":"job_echo_1","session_id":"sess_echo_1","status":"done","stage":"done","echo_detected":true,"echo_segments_removed":7,"echo_bleed_ratio":0.58}"#,
                        )
                    }
                } else if path == "/api/v1/sessions/sess_echo_1" {
                    (
                        "HTTP/1.1 200 OK",
                        r#"{"session_id":"sess_echo_1","title":"Speakerphone Sync","status":"done","echo_detected":true,"echo_segments_removed":7,"echo_bleed_ratio":0.58}"#,
                    )
                } else if path == "/api/v1/jobs/job_echo_2" {
                    (
                        "HTTP/1.1 200 OK",
                        r#"{"job_id":"job_echo_2","session_id":"sess_echo_2","status":"done","stage":"done","echo_detected":true,"echo_segments_removed":4,"echo_bleed_ratio":0.33}"#,
                    )
                } else {
                    ("HTTP/1.1 503 Service Unavailable", r#"{"error":"busy"}"#)
                };

                let resp = format!(
                    "{status_line}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                    body.len()
                );
                let _ = s.write_all(resp.as_bytes());
                let _ = s.flush();
            }
        });

        let server_url = format!("http://{addr}");
        let recent_store = RecentUploadsStore::new(&dir);
        let uploaded_at = format_rfc3339_utc(now_utc()).unwrap();
        recent_store
            .record_upload(UploadedSessionRecord {
                session_client_id: "client-echo-1".to_owned(),
                server_url: server_url.clone(),
                session_id: "sess_echo_1".to_owned(),
                job_id: "job_echo_1".to_owned(),
                source_app: "zoom".to_owned(),
                title_hint: Some("Daily Sync".to_owned()),
                tags: Vec::new(),
                ended_at: None,
                uploaded_at: uploaded_at.clone(),
                deduplicated: false,
                job_status: "queued".to_owned(),
                job_stage: None,
                failed_stage: None,
                summary_title: None,
                summary_ready_notified: false,
                echo_detected: false,
                echo_segments_removed: 0,
                echo_bleed_ratio: 0.0,
                echo_tip_notified: false,
            })
            .unwrap();

        let uploader = Uploader::new(UploaderConfig::new(server_url.clone(), "tok-echo")).unwrap();
        let stop_flag = AtomicBool::new(false);

        let tick1 = poll_active_recent_jobs(&uploader, &recent_store, &stop_flag).unwrap();
        assert_eq!(tick1[0].job_status, "running");
        assert!(!tick1[0].echo_detected);
        assert_eq!(requested_paths.lock().unwrap().len(), 1);

        let tick2 = poll_active_recent_jobs(&uploader, &recent_store, &stop_flag).unwrap();
        assert_eq!(tick2[0].job_status, "done");
        assert_eq!(tick2[0].summary_title.as_deref(), Some("Speakerphone Sync"));
        assert!(tick2[0].echo_detected);
        assert_eq!(tick2[0].echo_segments_removed, 7);
        assert!((tick2[0].echo_bleed_ratio - 0.58).abs() < 1e-6);
        assert!(!tick2[0].echo_tip_notified);
        assert_eq!(
            *requested_paths.lock().unwrap(),
            vec![
                "/api/v1/jobs/job_echo_1",
                "/api/v1/jobs/job_echo_1",
                "/api/v1/sessions/sess_echo_1",
            ]
        );

        assert!(poll_active_recent_jobs(&uploader, &recent_store, &stop_flag).is_none());
        assert!(poll_active_recent_jobs(&uploader, &recent_store, &stop_flag).is_none());
        assert_eq!(requested_paths.lock().unwrap().len(), 3);

        recent_store
            .record_upload(UploadedSessionRecord {
                session_client_id: "client-echo-2".to_owned(),
                server_url,
                session_id: "sess_echo_2".to_owned(),
                job_id: "job_echo_2".to_owned(),
                source_app: "teams".to_owned(),
                title_hint: Some("Design Review".to_owned()),
                tags: Vec::new(),
                ended_at: None,
                uploaded_at,
                deduplicated: false,
                job_status: "queued".to_owned(),
                job_stage: None,
                failed_stage: None,
                summary_title: None,
                summary_ready_notified: false,
                echo_detected: false,
                echo_segments_removed: 0,
                echo_bleed_ratio: 0.0,
                echo_tip_notified: false,
            })
            .unwrap();

        let tick5 = poll_active_recent_jobs(&uploader, &recent_store, &stop_flag).unwrap();
        assert_eq!(tick5[0].session_id, "sess_echo_2");
        assert_eq!(tick5[0].job_status, "done");
        assert!(tick5[0].echo_detected);
        assert_eq!(tick5[0].echo_segments_removed, 4);
        assert!((tick5[0].echo_bleed_ratio - 0.33).abs() < 1e-6);

        srv.join().unwrap();
        let _ = std::fs::remove_dir_all(&dir);
    }
}
