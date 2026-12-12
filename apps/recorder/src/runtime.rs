use crate::capture::watchdog::WatchdogConfig;
#[cfg(any(target_os = "macos", target_os = "windows"))]
use crate::chunker;
#[cfg(target_os = "macos")]
use crate::chunker::recover_incomplete_sessions;
#[cfg(target_os = "macos")]
use crate::cli::{
    self, ConfigDirLock, ConfigPatch, ConfigReloadEffects, ControlRequest, ControlResponse,
    PreparedConfigReload, RecorderStatus, ResolvedRuntimeArgs,
};
use crate::cli::{
    AudioCodec, ConfigSnapshot, DaemonCliOverrides, DaemonRuntimeConfig, RecorderConfig,
    control_endpoint_display,
};
#[cfg(target_os = "macos")]
use crate::detect::rules::BlacklistConfig;
#[cfg(any(target_os = "macos", target_os = "windows"))]
use crate::detect::rules::DetectorConfig;
use crate::outbox::Outbox;
use crate::state::RecorderState;
use crate::uploader::{Uploader, UploaderConfig};
use anyhow::{Context, Result, bail};
use serde::{Deserialize, Serialize};
use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex, RwLock, mpsc};
use std::thread;
use std::time::{Duration, Instant};

#[cfg(target_os = "macos")]
use crate::capture::{self, TrackMetrics, create_ring_buffer, mic};
#[cfg(target_os = "macos")]
use crate::chunker::{ChunkedSessionConfig, RiffCapacityLimitError, StagedSessionForSeal};
#[cfg(target_os = "macos")]
use crate::detect::DEFAULT_HAL_DEBOUNCE;
#[cfg(target_os = "macos")]
use crate::mixer::{self, AudioMixerHandle, MixerConfig};
#[cfg(target_os = "macos")]
use crate::state::StateMachine;
#[cfg(target_os = "macos")]
use std::sync::atomic::AtomicUsize;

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
const OUTBOX_REFRESH_INTERVAL: Duration = Duration::from_secs(2);
#[cfg(any(target_os = "macos", target_os = "windows"))]
const SNAPSHOT_RECORDING_REFRESH_INTERVAL: Duration = Duration::from_millis(250);
#[cfg(any(target_os = "macos", target_os = "windows"))]
const SNAPSHOT_IDLE_REFRESH_INTERVAL: Duration = Duration::from_secs(1);
#[cfg(any(target_os = "macos", target_os = "windows"))]
const INTERNAL_CMD_TIMEOUT: Duration = Duration::from_secs(10);

pub type StatusListener = Arc<dyn Fn(&RuntimeStatusSnapshot) + Send + Sync>;

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum PlatformAlertKind {
    WindowsExtremeLoopbackConflict,
    MacosTapAllZeroWarning,
    CaptureWarning,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct PlatformAlert {
    pub kind: PlatformAlertKind,
    pub title: String,
    pub message: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub silent_secs: Option<u64>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct MacosTccReadiness {
    pub microphone_status: String,
    pub microphone_authorized: bool,
    pub tap_api_supported: bool,
    pub bundle_id: String,
    pub signing_status: String,
    pub usage_descriptions_present: bool,
    pub audio_process_count: usize,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct RuntimeStatusSnapshot {
    pub state: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub active_meeting_app: Option<String>,
    pub recording_duration_sec: f64,
    pub outbox_pending: usize,
    pub outbox_failed: usize,
    pub server_configured: bool,
    pub auto_detect: bool,
    pub audio_codec: AudioCodec,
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
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub alerts: Vec<PlatformAlert>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub macos_tcc: Option<MacosTccReadiness>,
}

impl RuntimeStatusSnapshot {
    pub fn initial(startup: &RuntimeStartupArgs, cfg: &RecorderConfig, ipc_listening: bool) -> Self {
        Self {
            state: RecorderState::Idle.to_string(),
            active_meeting_app: None,
            recording_duration_sec: 0.0,
            outbox_pending: 0,
            outbox_failed: 0,
            server_configured: cfg.server_url.is_some(),
            auto_detect: cfg.auto_detect,
            audio_codec: cfg.audio_codec,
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
            alerts: Vec::new(),
            macos_tcc: None,
        }
    }
}

#[derive(Debug, Clone)]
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
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
enum RuntimeCommand {
    Start {
        title_hint: Option<String>,
        tags: Vec<String>,
        reply: mpsc::SyncSender<Result<String>>,
    },
    Stop {
        reply: mpsc::SyncSender<Result<Option<String>>>,
    },
    ReloadConfig {
        reply: mpsc::SyncSender<Result<ConfigSnapshot>>,
    },
    SaveAndReloadConfig {
        config: RecorderConfig,
        reply: mpsc::SyncSender<Result<ConfigSnapshot>>,
    },
    SetAutoDetect {
        enabled: bool,
        reply: mpsc::SyncSender<Result<ConfigSnapshot>>,
    },
    FlushOutbox {
        reply: mpsc::SyncSender<Result<()>>,
    },
    RefreshTcc {
        reply: mpsc::SyncSender<Option<MacosTccReadiness>>,
    },
    DismissAlerts,
    Shutdown,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
struct RuntimeShared {
    status: RwLock<RuntimeStatusSnapshot>,
    listeners: Mutex<Vec<StatusListener>>,
    stop_requested: Arc<AtomicBool>,
    running: AtomicBool,
    join_handle: Mutex<Option<thread::JoinHandle<()>>>,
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

    pub fn start(&self, title_hint: Option<String>, tags: Vec<String>) -> Result<String> {
        let (reply, rx) = mpsc::sync_channel(1);
        self.cmd_tx
            .send(RuntimeCommand::Start {
                title_hint,
                tags,
                reply,
            })
            .map_err(|_| anyhow::anyhow!("recorder runtime is not running"))?;
        rx.recv_timeout(INTERNAL_CMD_TIMEOUT)
            .context("timed out waiting for recorder runtime start")?
    }

    pub fn stop(&self) -> Result<Option<String>> {
        let (reply, rx) = mpsc::sync_channel(1);
        self.cmd_tx
            .send(RuntimeCommand::Stop { reply })
            .map_err(|_| anyhow::anyhow!("recorder runtime is not running"))?;
        rx.recv_timeout(INTERNAL_CMD_TIMEOUT)
            .context("timed out waiting for recorder runtime stop")?
    }

    pub fn reload_config(&self) -> Result<ConfigSnapshot> {
        let (reply, rx) = mpsc::sync_channel(1);
        self.cmd_tx
            .send(RuntimeCommand::ReloadConfig { reply })
            .map_err(|_| anyhow::anyhow!("recorder runtime is not running"))?;
        rx.recv_timeout(INTERNAL_CMD_TIMEOUT)
            .context("timed out waiting for recorder runtime reload_config")?
    }

    pub fn save_and_reload_config(&self, config: RecorderConfig) -> Result<ConfigSnapshot> {
        let (reply, rx) = mpsc::sync_channel(1);
        self.cmd_tx
            .send(RuntimeCommand::SaveAndReloadConfig { config, reply })
            .map_err(|_| anyhow::anyhow!("recorder runtime is not running"))?;
        rx.recv_timeout(INTERNAL_CMD_TIMEOUT)
            .context("timed out waiting for recorder runtime save_and_reload_config")?
    }

    pub fn set_auto_detect(&self, enabled: bool) -> Result<ConfigSnapshot> {
        let (reply, rx) = mpsc::sync_channel(1);
        self.cmd_tx
            .send(RuntimeCommand::SetAutoDetect { enabled, reply })
            .map_err(|_| anyhow::anyhow!("recorder runtime is not running"))?;
        rx.recv_timeout(INTERNAL_CMD_TIMEOUT)
            .context("timed out waiting for recorder runtime set_auto_detect")?
    }

    pub fn flush_outbox(&self) -> Result<()> {
        let (reply, rx) = mpsc::sync_channel(1);
        self.cmd_tx
            .send(RuntimeCommand::FlushOutbox { reply })
            .map_err(|_| anyhow::anyhow!("recorder runtime is not running"))?;
        rx.recv_timeout(INTERNAL_CMD_TIMEOUT)
            .context("timed out waiting for recorder runtime flush_outbox")?
    }

    pub fn refresh_tcc(&self) -> Option<MacosTccReadiness> {
        let (reply, rx) = mpsc::sync_channel(1);
        if self
            .cmd_tx
            .send(RuntimeCommand::RefreshTcc { reply })
            .is_err()
        {
            return self.status_snapshot().macos_tcc;
        }
        rx.recv_timeout(INTERNAL_CMD_TIMEOUT)
            .ok()
            .flatten()
            .or_else(|| self.status_snapshot().macos_tcc)
    }

    pub fn dismiss_alerts(&self) {
        let _ = self.cmd_tx.send(RuntimeCommand::DismissAlerts);
    }

    pub fn shutdown(&self) {
        self.shared.stop_requested.store(true, Ordering::SeqCst);
        let _ = self.cmd_tx.send(RuntimeCommand::Shutdown);
    }

    pub fn shutdown_and_join(&self) {
        self.shutdown();
        let handle = self
            .shared
            .join_handle
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .take();
        if let Some(handle) = handle {
            let _ = handle.join();
        }
    }
}

#[cfg(not(any(target_os = "macos", target_os = "windows")))]
#[derive(Clone)]
pub struct RecorderRuntimeHandle;

pub struct RecorderRuntime;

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
            run_macos_daemon_loop(startup, stop_requested, rx, None, None)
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
        let initial_cfg = RecorderConfig::load(&startup.data_dir).unwrap_or_default();
        let initial_snapshot = RuntimeStatusSnapshot::initial(&startup, &initial_cfg, false);
        let stop_requested = Arc::new(AtomicBool::new(false));
        let shared = Arc::new(RuntimeShared {
            status: RwLock::new(initial_snapshot),
            listeners: Mutex::new(Vec::new()),
            stop_requested: Arc::clone(&stop_requested),
            running: AtomicBool::new(true),
            join_handle: Mutex::new(None),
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
                if let Err(err) = res {
                    eprintln!("runtime: background loop exited with error: {err:#}");
                }
            })
            .context("failed to spawn heard-runtime thread")?;

        match ready_rx.recv() {
            Ok(Ok(())) => {
                *shared.join_handle.lock().unwrap_or_else(|e| e.into_inner()) = Some(join_handle);
                Ok(RecorderRuntimeHandle { cmd_tx, shared })
            }
            Ok(Err(err)) => {
                shared.running.store(false, Ordering::Release);
                let _ = join_handle.join();
                Err(err)
            }
            Err(_) => {
                shared.running.store(false, Ordering::Release);
                let _ = join_handle.join();
                bail!("recorder runtime thread exited before completing initialization")
            }
        }
    }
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

    let tap = capture::macos_tap::probe_tap_bundle_id_support();
    Some(MacosTccReadiness {
        microphone_status,
        microphone_authorized,
        tap_api_supported: tap.has_bundle_ids_selector,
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

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn upsert_alert(alerts: &mut Vec<PlatformAlert>, alert: PlatformAlert) {
    if let Some(existing) = alerts.iter_mut().find(|a| a.kind == alert.kind) {
        *existing = alert;
    } else {
        alerts.push(alert);
    }
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn clear_alert(alerts: &mut Vec<PlatformAlert>, kind: PlatformAlertKind) {
    alerts.retain(|a| a.kind != kind);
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
        uploader: Option<Uploader>,
        generation: u64,
    },
    Trigger,
    Shutdown,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
pub(crate) struct UploaderHandle {
    tx: mpsc::Sender<UploaderCommand>,
    generation: Arc<AtomicU64>,
    reconfig_abort: Arc<AtomicBool>,
    shutdown: Arc<AtomicBool>,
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

        let generation_bg = Arc::clone(&generation);
        let reconfig_abort_bg = Arc::clone(&reconfig_abort);
        let shutdown_bg = Arc::clone(&shutdown);

        let handle = thread::Builder::new()
            .name("heard-outbox-uploader".to_owned())
            .spawn(move || {
                let outbox = Outbox::new(data_dir);
                let mut current_uploader = initial_uploader;
                let mut current_gen = 0u64;

                while !shutdown_bg.load(Ordering::Acquire) {
                    loop {
                        match rx.try_recv() {
                            Ok(UploaderCommand::Reconfigure {
                                uploader,
                                generation,
                            }) => {
                                current_uploader = uploader;
                                current_gen = generation;
                            }
                            Ok(UploaderCommand::Trigger) => {}
                            Ok(UploaderCommand::Shutdown) => return,
                            Err(mpsc::TryRecvError::Empty) => break,
                            Err(mpsc::TryRecvError::Disconnected) => return,
                        }
                    }

                    if current_gen == generation_bg.load(Ordering::Acquire) {
                        reconfig_abort_bg.store(false, Ordering::Release);
                    }

                    if let Some(ref uploader) = current_uploader
                        && let Err(err) = uploader.flush_outbox_cancellable(
                            &outbox,
                            false,
                            Some(&reconfig_abort_bg),
                        )
                    {
                        eprintln!("daemon: outbox uploader error: {err:#}");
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
                        Ok(UploaderCommand::Reconfigure {
                            uploader,
                            generation,
                        }) => {
                            current_uploader = uploader;
                            current_gen = generation;
                        }
                        Ok(UploaderCommand::Trigger) => {}
                        Ok(UploaderCommand::Shutdown) => break,
                        Err(mpsc::RecvTimeoutError::Timeout) => {}
                        Err(mpsc::RecvTimeoutError::Disconnected) => break,
                    }
                }
            })
            .context("failed to spawn outbox uploader thread")?;

        Ok(Self {
            tx,
            generation,
            reconfig_abort,
            shutdown,
            active,
            handle: Some(handle),
        })
    }

    pub(crate) fn is_active(&self) -> bool {
        self.active
    }

    pub(crate) fn trigger(&self) {
        if self.active {
            let _ = self.tx.send(UploaderCommand::Trigger);
        }
    }

    #[cfg(target_os = "macos")]
    pub(crate) fn trigger_sender(&self) -> mpsc::Sender<UploaderCommand> {
        self.tx.clone()
    }

    pub(crate) fn reconfigure(&mut self, uploader: Option<Uploader>) -> Result<()> {
        let next_active = uploader.is_some();
        let next_gen = self.generation.fetch_add(1, Ordering::AcqRel) + 1;
        self.reconfig_abort.store(true, Ordering::Release);
        self.tx
            .send(UploaderCommand::Reconfigure {
                uploader,
                generation: next_gen,
            })
            .map_err(|_| anyhow::anyhow!("background uploader thread is not running"))?;
        self.active = next_active;
        Ok(())
    }

    pub(crate) fn shutdown_and_join(mut self) {
        self.shutdown.store(true, Ordering::Release);
        self.reconfig_abort.store(true, Ordering::Release);
        let _ = self.tx.send(UploaderCommand::Shutdown);
        if let Some(handle) = self.handle.take() {
            let _ = handle.join();
        }
    }
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn build_uploader_for_config(cfg: &RecorderConfig) -> Result<Option<Uploader>> {
    let Some(ref url) = cfg.server_url else {
        return Ok(None);
    };
    let mut up_cfg = UploaderConfig::new(url.clone(), cfg.auth_token.clone().unwrap_or_default());
    up_cfg.retain_uploaded = cfg.retain_uploaded;
    Ok(Some(Uploader::new(up_cfg)?))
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

#[cfg(target_os = "macos")]
pub(crate) struct SealingHandle {
    tx: Option<mpsc::Sender<StagedSessionForSeal>>,
    pending_count: Arc<AtomicUsize>,
    handle: Option<thread::JoinHandle<()>>,
}

#[cfg(target_os = "macos")]
impl SealingHandle {
    pub(crate) fn spawn(uploader_tx: mpsc::Sender<UploaderCommand>) -> Result<Self> {
        let (tx, rx) = mpsc::channel::<StagedSessionForSeal>();
        let pending_count = Arc::new(AtomicUsize::new(0));
        let pending_bg = Arc::clone(&pending_count);

        let handle = thread::Builder::new()
            .name("heard-sealer".to_owned())
            .spawn(move || {
                while let Ok(staged) = rx.recv() {
                    let sid = staged.session_client_id().to_owned();
                    let codec = staged.audio_codec();
                    match staged.seal() {
                        Ok(Some(sealed)) => {
                            eprintln!(
                                "daemon: background sealed session_client_id={} codec={} frames={} path={}",
                                sealed.session_client_id,
                                codec,
                                sealed.frames_written,
                                sealed.audio_path.display()
                            );
                            let _ = uploader_tx.send(UploaderCommand::Trigger);
                        }
                        Ok(None) => {
                            eprintln!(
                                "daemon: background seal discarded empty session_client_id={sid}"
                            );
                        }
                        Err(err) => {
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
            handle: Some(handle),
        })
    }

    pub(crate) fn enqueue(&self, staged: StagedSessionForSeal) -> Result<bool> {
        if let Some(ref tx) = self.tx {
            self.pending_count.fetch_add(1, Ordering::AcqRel);
            match tx.send(staged) {
                Ok(()) => return Ok(true),
                Err(send_err) => {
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
            if tap_snap.nonzero_samples > 0 {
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
fn maybe_start_standby_capture(
    opts: &DaemonOptions,
    blacklist: &BlacklistConfig,
    snapshots: &[crate::detect::AudioProcessSnapshot],
    state_machine: &mut StateMachine,
    active_capture: &mut Option<ActiveDaemonCapture>,
) -> Result<()> {
    if !opts.runtime_cfg.effective.auto_detect
        || opts.runtime_cfg.effective.preroll_secs == 0
        || state_machine.state() != RecorderState::Idle
        || active_capture.is_some()
    {
        return Ok(());
    }
    let excluded = blacklist.excluded_audio_object_ids(snapshots);
    let standby = ActiveDaemonCapture::start(opts, excluded, None, None, false)?;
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
}

#[cfg(target_os = "macos")]
fn apply_macos_prepared_reload(
    ctx: &mut MacosDaemonControlState<'_>,
    prepared: PreparedConfigReload,
    persist_to_disk: bool,
) -> Result<ConfigSnapshot> {
    let should_reconfigure_uploader = prepared.effects.uploader_changed
        || (!ctx.uploader.is_active() && prepared.next_effective.server_url.is_some());
    let next_uploader = if should_reconfigure_uploader {
        Some(
            build_uploader_for_config(&prepared.next_effective)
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

    if let Some(up) = next_uploader {
        ctx.uploader
            .reconfigure(up)
            .context("config saved, but failed to reconfigure background uploader")?;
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

    if effects.detector_changed {
        let dur = Duration::from_secs_f64(ctx.opts.runtime_cfg.effective.end_grace_secs);
        ctx.opts.detector_config.end_grace_period = dur;
        ctx.meeting_detector.set_end_grace_period(dur);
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
                maybe_start_standby_capture(
                    ctx.opts,
                    ctx.blacklist,
                    ctx.process_watcher.latest_snapshots(),
                    ctx.state_machine,
                    ctx.active_capture,
                )
                .context("config saved, but failed to restart standby pre-roll capture")?;
            }
            RecorderState::Idle => {
                maybe_start_standby_capture(
                    ctx.opts,
                    ctx.blacklist,
                    ctx.process_watcher.latest_snapshots(),
                    ctx.state_machine,
                    ctx.active_capture,
                )
                .context("config saved, but failed to start standby pre-roll capture")?;
            }
            RecorderState::Recording | RecorderState::RecoveringTap | RecorderState::Sealing => {}
        }
    }

    Ok(snapshot)
}

#[cfg(target_os = "macos")]
fn handle_macos_control_request(
    req: ControlRequest,
    ctx: &mut MacosDaemonControlState<'_>,
) -> ControlResponse {
    if ctx.stop_requested.load(Ordering::Acquire) && cli::is_mutating_control_request(&req) {
        return ControlResponse::err("daemon is shutting down");
    }

    match req {
        ControlRequest::Status => {
            let summary = ctx.outbox.summary().unwrap_or_default();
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
                }),
                blacklist: None,
                config: None,
                session_client_id: None,
                message: None,
            }
        }
        ControlRequest::Start { title_hint, tags } => {
            if matches!(
                ctx.state_machine.state(),
                RecorderState::Recording | RecorderState::RecoveringTap
            ) {
                return ControlResponse::err("recorder is already recording");
            }
            let mut chunk_cfg = ChunkedSessionConfig::new(
                ctx.opts.data_dir.clone(),
                "unknown",
                ctx.opts.sample_rate,
                ctx.opts.runtime_cfg.effective.chunk_secs,
            );
            chunk_cfg.audio_codec = ctx.opts.runtime_cfg.effective.audio_codec;
            chunk_cfg.title_hint = title_hint;
            chunk_cfg.tags = tags;
            let sid = chunk_cfg.session_client_id.clone();

            if ctx.state_machine.state() == RecorderState::StandbyPreRoll
                && let Some(ref mut cap) = *ctx.active_capture
            {
                match cap
                    .mixer_handle
                    .promote_to_chunked_cancellable(chunk_cfg, Arc::clone(ctx.stop_requested))
                {
                    Ok(Some(_flushed)) => {
                        let _ = ctx.state_machine.promote_to_recording();
                        cap.session_client_id = Some(sid.clone());
                        cap.active_meeting_app = Some("manual".to_owned());
                        cap.manual_recording = true;
                        clear_alert(ctx.alerts, PlatformAlertKind::CaptureWarning);
                        clear_alert(ctx.alerts, PlatformAlertKind::MacosTapAllZeroWarning);
                        return ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: None,
                            config: None,
                            session_client_id: Some(sid),
                            message: Some("promoted standby pre-roll to recording".to_owned()),
                        };
                    }
                    Ok(None) => return ControlResponse::err("start cancelled during shutdown"),
                    Err(err) => return ControlResponse::err(format!("failed to promote: {err:#}")),
                }
            }

            let excluded = ctx
                .blacklist
                .excluded_audio_object_ids(ctx.process_watcher.latest_snapshots());
            match ActiveDaemonCapture::start(
                ctx.opts,
                excluded,
                Some(chunk_cfg),
                Some("manual".to_owned()),
                true,
            ) {
                Ok(cap) => {
                    let _ = ctx.state_machine.start_recording();
                    *ctx.active_capture = Some(cap);
                    clear_alert(ctx.alerts, PlatformAlertKind::CaptureWarning);
                    clear_alert(ctx.alerts, PlatformAlertKind::MacosTapAllZeroWarning);
                    ControlResponse {
                        ok: true,
                        error: None,
                        status: None,
                        blacklist: None,
                        config: None,
                        session_client_id: Some(sid),
                        message: Some("manual recording started".to_owned()),
                    }
                }
                Err(err) => {
                    upsert_alert(
                        ctx.alerts,
                        PlatformAlert {
                            kind: PlatformAlertKind::CaptureWarning,
                            title: "Capture Start Failed".to_owned(),
                            message: format!("{err:#}"),
                            silent_secs: None,
                        },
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
                        config: None,
                        session_client_id: sealed_id,
                        message: Some(message),
                    }
                }
                Err(err) => ControlResponse::err(format!("failed to seal recording: {err:#}")),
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
            config: None,
            session_client_id: None,
            message: None,
        },
        ControlRequest::BlacklistSet {
            apps,
            use_default_blacklist,
        } => {
            let _lock = match ConfigDirLock::acquire(&ctx.opts.data_dir) {
                Ok(l) => l,
                Err(err) => {
                    return ControlResponse::err(format!("failed to lock config dir: {err:#}"));
                }
            };
            let mut disk_cfg = match RecorderConfig::load(&ctx.opts.data_dir) {
                Ok(cfg) => cfg,
                Err(err) => {
                    return ControlResponse::err(format!(
                        "failed to reload config.json before blacklist update: {err:#}"
                    ));
                }
            };
            disk_cfg.custom_blacklist = apps;
            if let Some(use_def) = use_default_blacklist {
                disk_cfg.use_default_blacklist = use_def;
            }
            disk_cfg.normalize();
            if let Err(err) = disk_cfg.save(&ctx.opts.data_dir) {
                return ControlResponse::err(format!("failed to persist config.json: {err:#}"));
            }
            ctx.opts.runtime_cfg.sync_blacklist(&disk_cfg);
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
            ControlResponse {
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
                config: None,
                session_client_id: None,
                message: Some("blacklist updated".to_owned()),
            }
        }
        ControlRequest::ConfigGet => ControlResponse {
            ok: true,
            error: None,
            status: None,
            blacklist: None,
            config: Some(ctx.opts.runtime_cfg.snapshot_with_blacklist_overrides(
                &ctx.opts.extra_exclude_apps,
                ctx.opts.no_default_blacklist,
            )),
            session_client_id: None,
            message: None,
        },
        ControlRequest::ConfigSet(patch) => {
            let _lock = match ConfigDirLock::acquire(&ctx.opts.data_dir) {
                Ok(l) => l,
                Err(err) => {
                    return ControlResponse::err(format!("failed to lock config dir: {err:#}"));
                }
            };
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
            match apply_macos_prepared_reload(ctx, prepared, true) {
                Ok(snapshot) => ControlResponse {
                    ok: true,
                    error: None,
                    status: None,
                    blacklist: None,
                    config: Some(snapshot),
                    session_client_id: None,
                    message: Some("config updated".to_owned()),
                },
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
                        config: Some(snapshot),
                        session_client_id: None,
                        message: None,
                    }
                }
            }
        }
    }
}

#[cfg(target_os = "macos")]
#[allow(clippy::too_many_arguments)]
fn build_macos_status_snapshot(
    opts: &DaemonOptions,
    state_machine: &StateMachine,
    active_capture: &Option<ActiveDaemonCapture>,
    outbox_summary: &crate::outbox::OutboxSummary,
    sealer: &SealingHandle,
    audio_process_count: usize,
    ipc_endpoint: &str,
    ipc_listening: bool,
    alerts: &[PlatformAlert],
    macos_tcc: &Option<MacosTccReadiness>,
) -> RuntimeStatusSnapshot {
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
    RuntimeStatusSnapshot {
        state: state_machine.state().to_string(),
        active_meeting_app: active_app,
        recording_duration_sec: dur_sec,
        outbox_pending: outbox_summary.pending,
        outbox_failed: outbox_summary.failed_permanent,
        server_configured: opts.runtime_cfg.effective.server_url.is_some(),
        auto_detect: opts.runtime_cfg.effective.auto_detect,
        audio_codec: opts.runtime_cfg.effective.audio_codec,
        data_dir: opts.data_dir.clone(),
        ipc_endpoint: ipc_endpoint.to_owned(),
        ipc_listening,
        active_session_id,
        background_sealing_count: sealer.pending_count(),
        audio_process_count,
        drift_compensation: opts.drift_compensation,
        watchdog_stall_timeout_secs: opts.watchdog_config.stall_timeout.as_secs_f64(),
        watchdog_zero_timeout_secs: opts.watchdog_config.zero_timeout.as_secs_f64(),
        watchdog_debounce_secs: opts.watchdog_config.debounce_duration.as_secs_f64(),
        alerts: alerts.to_vec(),
        macos_tcc: tcc,
    }
}

#[cfg(target_os = "macos")]
fn run_macos_daemon_loop(
    startup: RuntimeStartupArgs,
    stop_requested: Arc<AtomicBool>,
    cmd_rx: mpsc::Receiver<RuntimeCommand>,
    shared: Option<Arc<RuntimeShared>>,
    ready_tx: Option<mpsc::SyncSender<Result<()>>>,
) -> Result<()> {
    use cli::ControlServer;
    use crate::detect::macos_procs::MacosAudioProcessWatcher;
    use crate::detect::rules::{MeetingDetector, MeetingEvent};

    let mut ready_tx = ready_tx;
    let init_res: Result<_> = (|| {
        let recovery = recover_incomplete_sessions(&startup.data_dir)?;
        log_recovery_report(&recovery);

        let control_server = ControlServer::bind(&startup.data_dir)?;
        let runtime_cfg = {
            let _lock = ConfigDirLock::acquire(&startup.data_dir)?;
            let runtime = ResolvedRuntimeArgs::from_cli(
                Some(startup.data_dir.clone()),
                startup.server_url,
                startup.auth_token,
                false,
            )?;
            DaemonRuntimeConfig::from_runtime(&runtime, startup.overrides)?
        };
        let end_grace_period =
            validate_positive_duration("end_grace_secs", runtime_cfg.effective.end_grace_secs)?;
        let detector_config = DetectorConfig {
            end_grace_period,
            ..DetectorConfig::default()
        };
        let opts = DaemonOptions {
            data_dir: startup.data_dir,
            sample_rate: startup.sample_rate,
            drift_compensation: startup.drift_compensation,
            watchdog_config: startup.watchdog_config,
            extra_exclude_apps: startup.extra_exclude_apps,
            no_default_blacklist: startup.no_default_blacklist,
            detector_config,
            runtime_cfg,
        };

        let outbox = Outbox::new(opts.data_dir.clone());
        let blacklist = opts
            .runtime_cfg
            .persisted
            .to_blacklist_config(&opts.extra_exclude_apps, opts.no_default_blacklist);

        let initial_uploader = build_uploader_for_config(&opts.runtime_cfg.effective)?;
        let uploader = UploaderHandle::spawn(opts.data_dir.clone(), initial_uploader)?;
        let sealer = SealingHandle::spawn(uploader.trigger_sender())?;
        if !recovery.recovered.is_empty() {
            uploader.trigger();
        }

        let process_watcher = MacosAudioProcessWatcher::start(DEFAULT_HAL_DEBOUNCE)
            .context("failed to start CoreAudio process watcher")?;
        let meeting_detector = MeetingDetector::new(opts.detector_config);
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
    let ipc_endpoint = control_server.socket_path().display().to_string();

    if let Err(err) = maybe_start_standby_capture(
        &opts,
        &blacklist,
        process_watcher.latest_snapshots(),
        &mut state_machine,
        &mut active_capture,
    ) {
        eprintln!(
            "daemon: warning: failed to start standby pre-roll capture: {err:#}; continuing in idle state"
        );
        upsert_alert(
            &mut alerts,
            PlatformAlert {
                kind: PlatformAlertKind::CaptureWarning,
                title: "Standby Pre-Roll Unavailable".to_owned(),
                message: format!("{err:#}"),
                silent_secs: None,
            },
        );
    }

    let mut cached_outbox = outbox.summary().unwrap_or_default();
    let mut last_outbox_refresh = Instant::now();
    let mut last_snapshot_publish = Instant::now();
    let mut last_sealing_count = sealer.pending_count();
    let mut cached_tcc = if shared.is_some() {
        probe_macos_tcc_readiness(process_watcher.latest_snapshots().len())
    } else {
        None
    };

    if let Some(ref sh) = shared {
        sh.publish(build_macos_status_snapshot(
            &opts,
            &state_machine,
            &active_capture,
            &cached_outbox,
            &sealer,
            process_watcher.latest_snapshots().len(),
            &ipc_endpoint,
            true,
            &alerts,
            &cached_tcc,
        ));
    }
    if let Some(tx) = ready_tx.take() {
        let _ = tx.send(Ok(()));
    }

    eprintln!(
        "daemon started: data_dir={} socket={} state={} auto_detect={} chunk_secs={} audio_codec={} server_configured={}",
        opts.data_dir.display(),
        control_server.socket_path().display(),
        state_machine.state(),
        opts.runtime_cfg.effective.auto_detect,
        opts.runtime_cfg.effective.chunk_secs,
        opts.runtime_cfg.effective.audio_codec,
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

        // Drain internal handle commands first for crisp UI responsiveness.
        while let Ok(cmd) = cmd_rx.try_recv() {
            force_publish = true;
            match cmd {
                RuntimeCommand::Start {
                    title_hint,
                    tags,
                    reply,
                } => {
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
                    };
                    let resp = handle_macos_control_request(
                        ControlRequest::Start { title_hint, tags },
                        &mut ctx,
                    );
                    let res = if resp.ok {
                        Ok(resp.session_client_id.unwrap_or_default())
                    } else {
                        Err(anyhow::anyhow!(
                            resp.error.unwrap_or_else(|| "start failed".to_owned())
                        ))
                    };
                    let _ = reply.send(res);
                }
                RuntimeCommand::Stop { reply } => {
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
                    };
                    let resp = handle_macos_control_request(ControlRequest::Stop, &mut ctx);
                    cached_outbox = outbox.summary().unwrap_or_default();
                    last_outbox_refresh = Instant::now();
                    let res = if resp.ok {
                        Ok(resp.session_client_id)
                    } else {
                        Err(anyhow::anyhow!(
                            resp.error.unwrap_or_else(|| "stop failed".to_owned())
                        ))
                    };
                    let _ = reply.send(res);
                }
                RuntimeCommand::ReloadConfig { reply } => {
                    let res = (|| {
                        let _lock = ConfigDirLock::acquire(&opts.data_dir)?;
                        let prepared = opts.runtime_cfg.prepare_disk_reload(
                            &opts.data_dir,
                            &opts.extra_exclude_apps,
                            opts.no_default_blacklist,
                        )?;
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
                        };
                        apply_macos_prepared_reload(&mut ctx, prepared, false)
                    })();
                    let _ = reply.send(res);
                }
                RuntimeCommand::SaveAndReloadConfig { config, reply } => {
                    let res = (|| {
                        let _lock = ConfigDirLock::acquire(&opts.data_dir)?;
                        let prepared = opts.runtime_cfg.prepare_full_replacement(
                            config,
                            &opts.extra_exclude_apps,
                            opts.no_default_blacklist,
                        )?;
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
                        };
                        apply_macos_prepared_reload(&mut ctx, prepared, true)
                    })();
                    let _ = reply.send(res);
                }
                RuntimeCommand::SetAutoDetect { enabled, reply } => {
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
                    };
                    let patch = ConfigPatch {
                        auto_detect: Some(enabled),
                        ..ConfigPatch::default()
                    };
                    let resp = handle_macos_control_request(
                        ControlRequest::ConfigSet(patch),
                        &mut ctx,
                    );
                    let res = if resp.ok {
                        Ok(resp.config.unwrap_or_else(|| {
                            opts.runtime_cfg.snapshot_with_blacklist_overrides(
                                &opts.extra_exclude_apps,
                                opts.no_default_blacklist,
                            )
                        }))
                    } else {
                        Err(anyhow::anyhow!(
                            resp.error
                                .unwrap_or_else(|| "set_auto_detect failed".to_owned())
                        ))
                    };
                    let _ = reply.send(res);
                }
                RuntimeCommand::FlushOutbox { reply } => {
                    let res = if uploader.is_active() {
                        uploader.trigger();
                        Ok(())
                    } else {
                        Err(anyhow::anyhow!(
                            "server_url is not configured; configure a server before flushing outbox"
                        ))
                    };
                    cached_outbox = outbox.summary().unwrap_or_default();
                    last_outbox_refresh = Instant::now();
                    let _ = reply.send(res);
                }
                RuntimeCommand::RefreshTcc { reply } => {
                    cached_tcc =
                        probe_macos_tcc_readiness(process_watcher.latest_snapshots().len());
                    let _ = reply.send(cached_tcc.clone());
                }
                RuntimeCommand::DismissAlerts => {
                    alerts.clear();
                }
                RuntimeCommand::Shutdown => {
                    stop_requested.store(true, Ordering::SeqCst);
                    break;
                }
            }
        }

        if stop_requested.load(Ordering::Acquire) {
            break;
        }

        control_server.poll_once(|req| {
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
            };
            handle_macos_control_request(req, &mut ctx)
        });

        let defer_standby_eval = state_machine.state() == RecorderState::StandbyPreRoll
            && process_watcher.has_pending_change();
        let active_is_auto_recording = active_capture
            .as_ref()
            .is_some_and(|cap| !cap.manual_recording);
        if should_evaluate_meeting_detector(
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
                Some(MeetingEvent::MeetingStarted { app_id, .. })
                    if opts.runtime_cfg.effective.auto_detect =>
                {
                    let mut chunk_cfg = ChunkedSessionConfig::new(
                        opts.data_dir.clone(),
                        app_id.as_str(),
                        opts.sample_rate,
                        opts.runtime_cfg.effective.chunk_secs,
                    );
                    chunk_cfg.audio_codec = opts.runtime_cfg.effective.audio_codec;
                    let sid = chunk_cfg.session_client_id.clone();
                    if state_machine.state() == RecorderState::StandbyPreRoll
                        && let Some(ref mut cap) = active_capture
                    {
                        if let Ok(Some(flushed)) = cap
                            .mixer_handle
                            .promote_to_chunked_cancellable(chunk_cfg, Arc::clone(&stop_requested))
                        {
                            let _ = state_machine.promote_to_recording();
                            cap.session_client_id = Some(sid.clone());
                            cap.active_meeting_app = Some(app_id.as_str().to_owned());
                            cap.manual_recording = false;
                            clear_alert(&mut alerts, PlatformAlertKind::CaptureWarning);
                            force_publish = true;
                            eprintln!(
                                "daemon: auto-detect promoted standby -> recording (app={app_id}, session={sid}, preroll_frames={flushed})"
                            );
                        }
                    } else if state_machine.state() == RecorderState::Idle {
                        let excluded =
                            blacklist.excluded_audio_object_ids(process_watcher.latest_snapshots());
                        match ActiveDaemonCapture::start(
                            &opts,
                            excluded,
                            Some(chunk_cfg),
                            Some(app_id.as_str().to_owned()),
                            false,
                        ) {
                            Ok(cap) => {
                                let _ = state_machine.start_recording();
                                active_capture = Some(cap);
                                clear_alert(&mut alerts, PlatformAlertKind::CaptureWarning);
                                force_publish = true;
                                eprintln!(
                                    "daemon: auto-detect started recording (app={app_id}, session={sid})"
                                );
                            }
                            Err(err) => {
                                eprintln!(
                                    "daemon: failed to start auto-detected recording: {err:#}"
                                );
                                upsert_alert(
                                    &mut alerts,
                                    PlatformAlert {
                                        kind: PlatformAlertKind::CaptureWarning,
                                        title: "Auto-Record Failed".to_owned(),
                                        message: format!("{err:#}"),
                                        silent_secs: None,
                                    },
                                );
                                force_publish = true;
                            }
                        }
                    }
                }
                Some(MeetingEvent::MeetingStarted { .. }) => {}
                Some(MeetingEvent::MeetingEnded { app_id, .. }) => {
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
                                ) {
                                    eprintln!(
                                        "daemon: warning: failed to re-enter standby pre-roll: {err:#}"
                                    );
                                }
                                cached_outbox = outbox.summary().unwrap_or_default();
                                last_outbox_refresh = Instant::now();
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
                            Err(err) if err.downcast_ref::<RiffCapacityLimitError>().is_some() => {
                                eprintln!(
                                    "daemon: recording reached 4 GiB RIFF limit and was sealed to outbox"
                                );
                                true
                            }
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
                    ) {
                        eprintln!(
                            "daemon: warning: failed to re-enter standby pre-roll after mixer exit: {err:#}"
                        );
                    }
                    cached_outbox = outbox.summary().unwrap_or_default();
                    last_outbox_refresh = Instant::now();
                    force_publish = true;
                }
            } else {
                let prev_alerts = alerts.len();
                if let Err(err) = cap.tick(now, &mut state_machine, &stop_requested, &mut alerts) {
                    eprintln!("daemon: capture tick warning: {err:#}");
                }
                if alerts.len() != prev_alerts {
                    force_publish = true;
                }
            }
        }

        let sealing_now = sealer.pending_count();
        if sealing_now != last_sealing_count {
            last_sealing_count = sealing_now;
            cached_outbox = outbox.summary().unwrap_or_default();
            last_outbox_refresh = now;
            force_publish = true;
        } else if now.saturating_duration_since(last_outbox_refresh) >= OUTBOX_REFRESH_INTERVAL {
            cached_outbox = outbox.summary().unwrap_or_default();
            last_outbox_refresh = now;
        }

        if let Some(ref sh) = shared {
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
                sh.publish(build_macos_status_snapshot(
                    &opts,
                    &state_machine,
                    &active_capture,
                    &cached_outbox,
                    &sealer,
                    process_watcher.latest_snapshots().len(),
                    &ipc_endpoint,
                    true,
                    &alerts,
                    &cached_tcc,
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
            let _ = control_server.poll_wait_cancellable(slice, &stop_requested, |req| {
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
                };
                handle_macos_control_request(req, &mut ctx)
            });
            // Wake early if the desktop UI queued an internal command.
            if let Ok(cmd) = cmd_rx.try_recv() {
                match cmd {
                    RuntimeCommand::Shutdown => {
                        stop_requested.store(true, Ordering::SeqCst);
                        break;
                    }
                    other => {
                        // Service the command immediately right here.
                        match other {
                            RuntimeCommand::Start {
                                title_hint,
                                tags,
                                reply,
                            } => {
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
                                };
                                let resp = handle_macos_control_request(
                                    ControlRequest::Start { title_hint, tags },
                                    &mut ctx,
                                );
                                let res = if resp.ok {
                                    Ok(resp.session_client_id.unwrap_or_default())
                                } else {
                                    Err(anyhow::anyhow!(
                                        resp.error.unwrap_or_else(|| "start failed".to_owned())
                                    ))
                                };
                                let _ = reply.send(res);
                            }
                            RuntimeCommand::Stop { reply } => {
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
                                };
                                let resp =
                                    handle_macos_control_request(ControlRequest::Stop, &mut ctx);
                                cached_outbox = outbox.summary().unwrap_or_default();
                                let res = if resp.ok {
                                    Ok(resp.session_client_id)
                                } else {
                                    Err(anyhow::anyhow!(
                                        resp.error.unwrap_or_else(|| "stop failed".to_owned())
                                    ))
                                };
                                let _ = reply.send(res);
                            }
                            RuntimeCommand::ReloadConfig { reply } => {
                                let res = (|| {
                                    let _lock = ConfigDirLock::acquire(&opts.data_dir)?;
                                    let prepared = opts.runtime_cfg.prepare_disk_reload(
                                        &opts.data_dir,
                                        &opts.extra_exclude_apps,
                                        opts.no_default_blacklist,
                                    )?;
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
                                    };
                                    apply_macos_prepared_reload(&mut ctx, prepared, false)
                                })();
                                let _ = reply.send(res);
                            }
                            RuntimeCommand::SaveAndReloadConfig { config, reply } => {
                                let res = (|| {
                                    let _lock = ConfigDirLock::acquire(&opts.data_dir)?;
                                    let prepared = opts.runtime_cfg.prepare_full_replacement(
                                        config,
                                        &opts.extra_exclude_apps,
                                        opts.no_default_blacklist,
                                    )?;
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
                                    };
                                    apply_macos_prepared_reload(&mut ctx, prepared, true)
                                })();
                                let _ = reply.send(res);
                            }
                            RuntimeCommand::SetAutoDetect { enabled, reply } => {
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
                                };
                                let patch = ConfigPatch {
                                    auto_detect: Some(enabled),
                                    ..ConfigPatch::default()
                                };
                                let resp = handle_macos_control_request(
                                    ControlRequest::ConfigSet(patch),
                                    &mut ctx,
                                );
                                let res = if resp.ok {
                                    Ok(resp.config.unwrap_or_else(|| {
                                        opts.runtime_cfg.snapshot_with_blacklist_overrides(
                                            &opts.extra_exclude_apps,
                                            opts.no_default_blacklist,
                                        )
                                    }))
                                } else {
                                    Err(anyhow::anyhow!(resp.error.unwrap_or_else(|| {
                                        "set_auto_detect failed".to_owned()
                                    })))
                                };
                                let _ = reply.send(res);
                            }
                            RuntimeCommand::FlushOutbox { reply } => {
                                let res = if uploader.is_active() {
                                    uploader.trigger();
                                    Ok(())
                                } else {
                                    Err(anyhow::anyhow!(
                                        "server_url is not configured; configure a server before flushing outbox"
                                    ))
                                };
                                cached_outbox = outbox.summary().unwrap_or_default();
                                let _ = reply.send(res);
                            }
                            RuntimeCommand::RefreshTcc { reply } => {
                                cached_tcc = probe_macos_tcc_readiness(
                                    process_watcher.latest_snapshots().len(),
                                );
                                let _ = reply.send(cached_tcc.clone());
                            }
                            RuntimeCommand::DismissAlerts => {
                                alerts.clear();
                            }
                            RuntimeCommand::Shutdown => unreachable!(),
                        }
                        if let Some(ref sh) = shared {
                            sh.publish(build_macos_status_snapshot(
                                &opts,
                                &state_machine,
                                &active_capture,
                                &cached_outbox,
                                &sealer,
                                process_watcher.latest_snapshots().len(),
                                &ipc_endpoint,
                                true,
                                &alerts,
                                &cached_tcc,
                            ));
                        }
                        break;
                    }
                }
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
    uploader.shutdown_and_join();

    if let Some(ref sh) = shared {
        let mut final_snap = build_macos_status_snapshot(
            &opts,
            &state_machine,
            &active_capture,
            &outbox.summary().unwrap_or_default(),
            // Sealer already joined, so 0 pending.
            &SealingHandle {
                tx: None,
                pending_count: Arc::new(AtomicUsize::new(0)),
                handle: None,
            },
            0,
            &ipc_endpoint,
            false,
            &alerts,
            &cached_tcc,
        );
        final_snap.ipc_listening = false;
        sh.publish(final_snap);
    }

    eprintln!("daemon stopped cleanly");
    Ok(())
}

#[cfg(target_os = "windows")]
pub mod windows_runtime {
    use super::{
        DaemonOptions, OUTBOX_REFRESH_INTERVAL, PlatformAlert, PlatformAlertKind,
        RING_BUFFER_CAPACITY, RuntimeCommand, RuntimeShared, RuntimeStartupArgs,
        RuntimeStatusSnapshot, SNAPSHOT_IDLE_REFRESH_INTERVAL,
        SNAPSHOT_RECORDING_REFRESH_INTERVAL, UploaderHandle, build_uploader_for_config,
        clear_alert, log_recovery_report, should_evaluate_meeting_detector, upsert_alert,
        validate_positive_duration,
    };
    use crate::capture::windows_fallback::{
        EXTREME_CONFLICT_WARNING_GUIDANCE, FallbackConfig, FallbackDecision, FallbackObservation,
        WindowsLoopbackFallbackMachine, WindowsLoopbackMode, select_process_loopback_excluded_pid,
    };
    use crate::capture::windows_wasapi::{
        WindowsLoopbackCapture, WindowsLoopbackConfig, WindowsMicCapture,
    };
    use crate::capture::{TrackMetrics, create_ring_buffer};
    use crate::chunker::{
        ChunkedSessionConfig, RiffCapacityLimitError, recover_incomplete_sessions,
    };
    use crate::cli::{
        self, ConfigDirLock, ConfigPatch, ConfigReloadEffects, ConfigSnapshot, ControlRequest,
        ControlResponse, ControlServer, DaemonRuntimeConfig, PreparedConfigReload, RecorderConfig,
        RecorderStatus, ResolvedRuntimeArgs,
    };
    use crate::detect::DEFAULT_HAL_DEBOUNCE;
    use crate::detect::rules::{BlacklistConfig, DetectorConfig, MeetingDetector, MeetingEvent};
    use crate::detect::windows_procs::{WindowsAudioProcessWatcher, WindowsAudioSessionSummary};
    use crate::mixer::{self, AudioMixerHandle, MixerConfig};
    use crate::outbox::Outbox;
    use crate::state::{RecorderState, StateMachine};
    use anyhow::{Context, Result};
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

        fn rebuild_mic_stream(
            &mut self,
            now: Instant,
            target_endpoint: Option<String>,
            reason: &str,
        ) {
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
                }
                Err(err) => {
                    eprintln!(
                        "wasapi: warning: mic rebuild failed (reason={reason}): {err:#}; retrying in {:.1}s",
                        STREAM_REBUILD_RETRY_INTERVAL.as_secs_f64()
                    );
                    self.next_mic_retry_at = Some(now + STREAM_REBUILD_RETRY_INTERVAL);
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
            self.fallback_machine.reset_for_recording();
            self.sync_streams(now, summary, blacklist, state_machine, stop_requested)
        }

        fn sync_streams(
            &mut self,
            now: Instant,
            summary: &WindowsAudioSessionSummary,
            blacklist: &BlacklistConfig,
            state_machine: &mut StateMachine,
            stop_requested: &Arc<AtomicBool>,
        ) -> Result<()> {
            let mic_invalidated = self
                .mic_capture
                .as_ref()
                .is_some_and(WindowsMicCapture::is_invalidated);
            let mic_missing_and_due = self.mic_capture.is_none()
                && self.next_mic_retry_at.is_none_or(|t| now >= t);
            let mic_endpoint_changed = summary.active_meeting_capture_device_id.is_some()
                && summary.active_meeting_capture_device_id != self.applied_mic_endpoint_id;
            if mic_invalidated {
                self.rebuild_mic_stream(
                    now,
                    summary.active_meeting_capture_device_id.clone(),
                    "device_invalidated",
                );
            } else if mic_missing_and_due {
                self.rebuild_mic_stream(
                    now,
                    summary.active_meeting_capture_device_id.clone(),
                    "retry",
                );
            } else if mic_endpoint_changed {
                self.rebuild_mic_stream(
                    now,
                    summary.active_meeting_capture_device_id.clone(),
                    "auto_follow_mic",
                );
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
            self.sync_streams(now, summary, blacklist, state_machine, stop_requested)?;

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

            if sys_levels.rms > crate::capture::windows_fallback::DEFAULT_SILENCE_RMS_THRESHOLD
                && let Some(ref alert_list) = alerts
            {
                let _ = alert_list;
            }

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
        process_watcher: &'a WindowsAudioProcessWatcher,
        meeting_detector: &'a mut MeetingDetector,
        state_machine: &'a mut StateMachine,
        active_capture: &'a mut Option<ActiveWindowsCapture>,
        stop_requested: &'a Arc<AtomicBool>,
        alerts: &'a mut Vec<PlatformAlert>,
    }

    fn apply_windows_prepared_reload(
        ctx: &mut WindowsDaemonControlState<'_>,
        prepared: PreparedConfigReload,
        persist_to_disk: bool,
    ) -> Result<ConfigSnapshot> {
        let should_reconfigure_uploader = prepared.effects.uploader_changed
            || (!ctx.uploader.is_active() && prepared.next_effective.server_url.is_some());
        let next_uploader = if should_reconfigure_uploader {
            Some(
                build_uploader_for_config(&prepared.next_effective)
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

        if let Some(up) = next_uploader {
            ctx.uploader
                .reconfigure(up)
                .context("config saved, but failed to reconfigure background uploader")?;
        }

        if effects.blacklist_changed {
            *ctx.blacklist = ctx.opts.runtime_cfg.persisted.to_blacklist_config(
                &ctx.opts.extra_exclude_apps,
                ctx.opts.no_default_blacklist,
            );
        }

        if effects.detector_changed {
            let dur = Duration::from_secs_f64(ctx.opts.runtime_cfg.effective.end_grace_secs);
            ctx.opts.detector_config.end_grace_period = dur;
            ctx.meeting_detector.set_end_grace_period(dur);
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
                    let _ = maybe_start_standby_capture(
                        ctx.opts,
                        ctx.blacklist,
                        ctx.process_watcher.latest_summary(),
                        ctx.state_machine,
                        ctx.active_capture,
                    );
                }
                RecorderState::Idle => {
                    let _ = maybe_start_standby_capture(
                        ctx.opts,
                        ctx.blacklist,
                        ctx.process_watcher.latest_summary(),
                        ctx.state_machine,
                        ctx.active_capture,
                    );
                }
                RecorderState::Recording
                | RecorderState::RecoveringTap
                | RecorderState::Sealing => {}
            }
        }

        Ok(snapshot)
    }

    fn handle_windows_daemon_control_request(
        req: ControlRequest,
        ctx: &mut WindowsDaemonControlState<'_>,
    ) -> ControlResponse {
        if ctx.stop_requested.load(Ordering::Acquire) && cli::is_mutating_control_request(&req) {
            return ControlResponse::err("daemon is shutting down");
        }

        match req {
            ControlRequest::Status => {
                let summary = ctx.outbox.summary().unwrap_or_default();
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
                    }),
                    blacklist: None,
                    config: None,
                    session_client_id: None,
                    message: None,
                }
            }
            ControlRequest::Start { title_hint, tags } => {
                if matches!(
                    ctx.state_machine.state(),
                    RecorderState::Recording | RecorderState::RecoveringTap
                ) {
                    return ControlResponse::err("recorder is already recording");
                }
                let mut chunk_cfg = ChunkedSessionConfig::new(
                    ctx.opts.data_dir.clone(),
                    "unknown",
                    ctx.opts.sample_rate,
                    ctx.opts.runtime_cfg.effective.chunk_secs,
                );
                chunk_cfg.audio_codec = ctx.opts.runtime_cfg.effective.audio_codec;
                chunk_cfg.title_hint = title_hint;
                chunk_cfg.tags = tags;
                let sid = chunk_cfg.session_client_id.clone();

                if ctx.state_machine.state() == RecorderState::StandbyPreRoll
                    && let Some(ref mut cap) = *ctx.active_capture
                {
                    match cap
                        .mixer_handle
                        .promote_to_chunked_cancellable(chunk_cfg, Arc::clone(ctx.stop_requested))
                    {
                        Ok(Some(_flushed)) => {
                            let _ = ctx.state_machine.promote_to_recording();
                            cap.session_client_id = Some(sid.clone());
                            cap.active_meeting_app = Some("manual".to_owned());
                            cap.manual_recording = true;
                            clear_alert(ctx.alerts, PlatformAlertKind::CaptureWarning);
                            clear_alert(
                                ctx.alerts,
                                PlatformAlertKind::WindowsExtremeLoopbackConflict,
                            );
                            let _ = cap.on_promote_to_recording(
                                Instant::now(),
                                ctx.process_watcher.latest_summary(),
                                ctx.blacklist,
                                ctx.state_machine,
                                ctx.stop_requested,
                            );
                            return ControlResponse {
                                ok: true,
                                error: None,
                                status: None,
                                blacklist: None,
                                config: None,
                                session_client_id: Some(sid),
                                message: Some("promoted standby pre-roll to recording".to_owned()),
                            };
                        }
                        Ok(None) => return ControlResponse::err("start cancelled during shutdown"),
                        Err(err) => {
                            return ControlResponse::err(format!("failed to promote: {err:#}"));
                        }
                    }
                }

                let fallback_cfg = FallbackConfig {
                    process_silence_threshold: ctx.opts.watchdog_config.zero_timeout,
                    ..FallbackConfig::default()
                };
                match ActiveWindowsCapture::start(
                    ctx.opts.sample_rate,
                    WindowsMixerStart::Chunked(chunk_cfg),
                    ctx.process_watcher.latest_summary(),
                    ctx.blacklist,
                    fallback_cfg,
                    Some("manual".to_owned()),
                    true,
                ) {
                    Ok(cap) => {
                        let _ = ctx.state_machine.start_recording();
                        *ctx.active_capture = Some(cap);
                        clear_alert(ctx.alerts, PlatformAlertKind::CaptureWarning);
                        clear_alert(
                            ctx.alerts,
                            PlatformAlertKind::WindowsExtremeLoopbackConflict,
                        );
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: None,
                            config: None,
                            session_client_id: Some(sid),
                            message: Some("manual recording started".to_owned()),
                        }
                    }
                    Err(err) => {
                        upsert_alert(
                            ctx.alerts,
                            PlatformAlert {
                                kind: PlatformAlertKind::CaptureWarning,
                                title: "Capture Start Failed".to_owned(),
                                message: format!("{err:#}"),
                                silent_secs: None,
                            },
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
                match cap.stop_and_seal(ctx.state_machine) {
                    Ok(stats) => {
                        if !ctx.opts.runtime_cfg.effective.auto_detect {
                            ctx.meeting_detector.reset();
                        }
                        ctx.uploader.trigger();
                        let _ = maybe_start_standby_capture(
                            ctx.opts,
                            ctx.blacklist,
                            ctx.process_watcher.latest_summary(),
                            ctx.state_machine,
                            ctx.active_capture,
                        );
                        let sealed_id = stats
                            .sealed_session
                            .as_ref()
                            .map(|s| s.session_client_id.clone())
                            .or(sid);
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: None,
                            config: None,
                            session_client_id: sealed_id,
                            message: Some(format!(
                                "sealed recording ({} frames)",
                                stats.frames_written
                            )),
                        }
                    }
                    Err(err) => ControlResponse::err(format!("failed to seal recording: {err:#}")),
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
                config: None,
                session_client_id: None,
                message: None,
            },
            ControlRequest::BlacklistSet {
                apps,
                use_default_blacklist,
            } => {
                let _lock = match ConfigDirLock::acquire(&ctx.opts.data_dir) {
                    Ok(l) => l,
                    Err(err) => {
                        return ControlResponse::err(format!("failed to lock config dir: {err:#}"));
                    }
                };
                let mut disk_cfg = match RecorderConfig::load(&ctx.opts.data_dir) {
                    Ok(cfg) => cfg,
                    Err(err) => {
                        return ControlResponse::err(format!(
                            "failed to reload config.json before blacklist update: {err:#}"
                        ));
                    }
                };
                disk_cfg.custom_blacklist = apps;
                if let Some(use_def) = use_default_blacklist {
                    disk_cfg.use_default_blacklist = use_def;
                }
                disk_cfg.normalize();
                if let Err(err) = disk_cfg.save(&ctx.opts.data_dir) {
                    return ControlResponse::err(format!("failed to persist config.json: {err:#}"));
                }
                ctx.opts.runtime_cfg.sync_blacklist(&disk_cfg);
                *ctx.blacklist = ctx.opts.runtime_cfg.persisted.to_blacklist_config(
                    &ctx.opts.extra_exclude_apps,
                    ctx.opts.no_default_blacklist,
                );
                ControlResponse {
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
                    config: None,
                    session_client_id: None,
                    message: Some("blacklist updated".to_owned()),
                }
            }
            ControlRequest::ConfigGet => ControlResponse {
                ok: true,
                error: None,
                status: None,
                blacklist: None,
                config: Some(ctx.opts.runtime_cfg.snapshot_with_blacklist_overrides(
                    &ctx.opts.extra_exclude_apps,
                    ctx.opts.no_default_blacklist,
                )),
                session_client_id: None,
                message: None,
            },
            ControlRequest::ConfigSet(patch) => {
                let _lock = match ConfigDirLock::acquire(&ctx.opts.data_dir) {
                    Ok(l) => l,
                    Err(err) => {
                        return ControlResponse::err(format!("failed to lock config dir: {err:#}"));
                    }
                };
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
                match apply_windows_prepared_reload(ctx, prepared, true) {
                    Ok(snapshot) => ControlResponse {
                        ok: true,
                        error: None,
                        status: None,
                        blacklist: None,
                        config: Some(snapshot),
                        session_client_id: None,
                        message: Some("config updated".to_owned()),
                    },
                    Err(err) => ControlResponse::err(format!("{err:#}")),
                }
            }
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn build_windows_status_snapshot(
        opts: &DaemonOptions,
        state_machine: &StateMachine,
        active_capture: &Option<ActiveWindowsCapture>,
        outbox_summary: &crate::outbox::OutboxSummary,
        audio_process_count: usize,
        ipc_endpoint: &str,
        ipc_listening: bool,
        alerts: &[PlatformAlert],
    ) -> RuntimeStatusSnapshot {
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
        RuntimeStatusSnapshot {
            state: state_machine.state().to_string(),
            active_meeting_app: active_app,
            recording_duration_sec: dur_sec,
            outbox_pending: outbox_summary.pending,
            outbox_failed: outbox_summary.failed_permanent,
            server_configured: opts.runtime_cfg.effective.server_url.is_some(),
            auto_detect: opts.runtime_cfg.effective.auto_detect,
            audio_codec: opts.runtime_cfg.effective.audio_codec,
            data_dir: opts.data_dir.clone(),
            ipc_endpoint: ipc_endpoint.to_owned(),
            ipc_listening,
            active_session_id,
            background_sealing_count: 0,
            audio_process_count,
            drift_compensation: opts.drift_compensation,
            watchdog_stall_timeout_secs: opts.watchdog_config.stall_timeout.as_secs_f64(),
            watchdog_zero_timeout_secs: opts.watchdog_config.zero_timeout.as_secs_f64(),
            watchdog_debounce_secs: opts.watchdog_config.debounce_duration.as_secs_f64(),
            alerts: alerts.to_vec(),
            macos_tcc: None,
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
            let recovery = recover_incomplete_sessions(&startup.data_dir)?;
            log_recovery_report(&recovery);

            let control_server = ControlServer::bind(&startup.data_dir)?;
            let runtime_cfg = {
                let _lock = ConfigDirLock::acquire(&startup.data_dir)?;
                let runtime = ResolvedRuntimeArgs::from_cli(
                    Some(startup.data_dir.clone()),
                    startup.server_url,
                    startup.auth_token,
                    false,
                )?;
                DaemonRuntimeConfig::from_runtime(&runtime, startup.overrides)?
            };
            let end_grace_period =
                validate_positive_duration("end_grace_secs", runtime_cfg.effective.end_grace_secs)?;
            let detector_config = DetectorConfig {
                end_grace_period,
                ..DetectorConfig::default()
            };
            let opts = DaemonOptions {
                data_dir: startup.data_dir,
                sample_rate: startup.sample_rate,
                drift_compensation: startup.drift_compensation,
                watchdog_config: startup.watchdog_config,
                extra_exclude_apps: startup.extra_exclude_apps,
                no_default_blacklist: startup.no_default_blacklist,
                detector_config,
                runtime_cfg,
            };

            let outbox = Outbox::new(opts.data_dir.clone());
            let blacklist = opts
                .runtime_cfg
                .persisted
                .to_blacklist_config(&opts.extra_exclude_apps, opts.no_default_blacklist);

            let initial_uploader = build_uploader_for_config(&opts.runtime_cfg.effective)?;
            let uploader = UploaderHandle::spawn(opts.data_dir.clone(), initial_uploader)?;
            if !recovery.recovered.is_empty() {
                uploader.trigger();
            }

            let process_watcher = WindowsAudioProcessWatcher::start(DEFAULT_HAL_DEBOUNCE)
                .context("failed to start Windows IAudioSessionManager2 process watcher")?;
            let meeting_detector = MeetingDetector::new(opts.detector_config);
            let state_machine = StateMachine::new();
            Ok((
                control_server,
                opts,
                outbox,
                blacklist,
                uploader,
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
        let ipc_endpoint = control_server.socket_path().display().to_string();

        if let Err(err) = maybe_start_standby_capture(
            &opts,
            &blacklist,
            process_watcher.latest_summary(),
            &mut state_machine,
            &mut active_capture,
        ) {
            eprintln!(
                "daemon: warning: failed to start standby pre-roll capture: {err:#}; continuing in idle state"
            );
            upsert_alert(
                &mut alerts,
                PlatformAlert {
                    kind: PlatformAlertKind::CaptureWarning,
                    title: "Standby Pre-Roll Unavailable".to_owned(),
                    message: format!("{err:#}"),
                    silent_secs: None,
                },
            );
        }

        let mut cached_outbox = outbox.summary().unwrap_or_default();
        let mut last_outbox_refresh = Instant::now();
        let mut last_snapshot_publish = Instant::now();

        if let Some(ref sh) = shared {
            sh.publish(build_windows_status_snapshot(
                &opts,
                &state_machine,
                &active_capture,
                &cached_outbox,
                process_watcher.latest_snapshots().len(),
                &ipc_endpoint,
                true,
                &alerts,
            ));
        }
        if let Some(tx) = ready_tx.take() {
            let _ = tx.send(Ok(()));
        }

        eprintln!(
            "daemon started (windows): data_dir={} pipe={} state={} auto_detect={} chunk_secs={} audio_codec={} server_configured={}",
            opts.data_dir.display(),
            control_server.socket_path().display(),
            state_machine.state(),
            opts.runtime_cfg.effective.auto_detect,
            opts.runtime_cfg.effective.chunk_secs,
            opts.runtime_cfg.effective.audio_codec,
            opts.runtime_cfg.effective.server_url.is_some(),
        );

        while !stop_requested.load(Ordering::Acquire) {
            let now = Instant::now();
            let mut force_publish = false;
            if let Err(err) = process_watcher.poll_changes(now) {
                eprintln!("daemon: warning: failed to refresh Windows audio sessions: {err:#}");
            }

            while let Ok(cmd) = cmd_rx.try_recv() {
                force_publish = true;
                match cmd {
                    RuntimeCommand::Start {
                        title_hint,
                        tags,
                        reply,
                    } => {
                        let mut ctx = WindowsDaemonControlState {
                            opts: &mut opts,
                            outbox: &outbox,
                            blacklist: &mut blacklist,
                            uploader: &mut uploader,
                            process_watcher: &process_watcher,
                            meeting_detector: &mut meeting_detector,
                            state_machine: &mut state_machine,
                            active_capture: &mut active_capture,
                            stop_requested: &stop_requested,
                            alerts: &mut alerts,
                        };
                        let resp = handle_windows_daemon_control_request(
                            ControlRequest::Start { title_hint, tags },
                            &mut ctx,
                        );
                        let res = if resp.ok {
                            Ok(resp.session_client_id.unwrap_or_default())
                        } else {
                            Err(anyhow::anyhow!(
                                resp.error.unwrap_or_else(|| "start failed".to_owned())
                            ))
                        };
                        let _ = reply.send(res);
                    }
                    RuntimeCommand::Stop { reply } => {
                        let mut ctx = WindowsDaemonControlState {
                            opts: &mut opts,
                            outbox: &outbox,
                            blacklist: &mut blacklist,
                            uploader: &mut uploader,
                            process_watcher: &process_watcher,
                            meeting_detector: &mut meeting_detector,
                            state_machine: &mut state_machine,
                            active_capture: &mut active_capture,
                            stop_requested: &stop_requested,
                            alerts: &mut alerts,
                        };
                        let resp =
                            handle_windows_daemon_control_request(ControlRequest::Stop, &mut ctx);
                        cached_outbox = outbox.summary().unwrap_or_default();
                        last_outbox_refresh = Instant::now();
                        let res = if resp.ok {
                            Ok(resp.session_client_id)
                        } else {
                            Err(anyhow::anyhow!(
                                resp.error.unwrap_or_else(|| "stop failed".to_owned())
                            ))
                        };
                        let _ = reply.send(res);
                    }
                    RuntimeCommand::ReloadConfig { reply } => {
                        let res = (|| {
                            let _lock = ConfigDirLock::acquire(&opts.data_dir)?;
                            let prepared = opts.runtime_cfg.prepare_disk_reload(
                                &opts.data_dir,
                                &opts.extra_exclude_apps,
                                opts.no_default_blacklist,
                            )?;
                            let mut ctx = WindowsDaemonControlState {
                                opts: &mut opts,
                                outbox: &outbox,
                                blacklist: &mut blacklist,
                                uploader: &mut uploader,
                                process_watcher: &process_watcher,
                                meeting_detector: &mut meeting_detector,
                                state_machine: &mut state_machine,
                                active_capture: &mut active_capture,
                                stop_requested: &stop_requested,
                                alerts: &mut alerts,
                            };
                            apply_windows_prepared_reload(&mut ctx, prepared, false)
                        })();
                        let _ = reply.send(res);
                    }
                    RuntimeCommand::SaveAndReloadConfig { config, reply } => {
                        let res = (|| {
                            let _lock = ConfigDirLock::acquire(&opts.data_dir)?;
                            let prepared = opts.runtime_cfg.prepare_full_replacement(
                                config,
                                &opts.extra_exclude_apps,
                                opts.no_default_blacklist,
                            )?;
                            let mut ctx = WindowsDaemonControlState {
                                opts: &mut opts,
                                outbox: &outbox,
                                blacklist: &mut blacklist,
                                uploader: &mut uploader,
                                process_watcher: &process_watcher,
                                meeting_detector: &mut meeting_detector,
                                state_machine: &mut state_machine,
                                active_capture: &mut active_capture,
                                stop_requested: &stop_requested,
                                alerts: &mut alerts,
                            };
                            apply_windows_prepared_reload(&mut ctx, prepared, true)
                        })();
                        let _ = reply.send(res);
                    }
                    RuntimeCommand::SetAutoDetect { enabled, reply } => {
                        let mut ctx = WindowsDaemonControlState {
                            opts: &mut opts,
                            outbox: &outbox,
                            blacklist: &mut blacklist,
                            uploader: &mut uploader,
                            process_watcher: &process_watcher,
                            meeting_detector: &mut meeting_detector,
                            state_machine: &mut state_machine,
                            active_capture: &mut active_capture,
                            stop_requested: &stop_requested,
                            alerts: &mut alerts,
                        };
                        let patch = ConfigPatch {
                            auto_detect: Some(enabled),
                            ..ConfigPatch::default()
                        };
                        let resp = handle_windows_daemon_control_request(
                            ControlRequest::ConfigSet(patch),
                            &mut ctx,
                        );
                        let res = if resp.ok {
                            Ok(resp.config.unwrap_or_else(|| {
                                opts.runtime_cfg.snapshot_with_blacklist_overrides(
                                    &opts.extra_exclude_apps,
                                    opts.no_default_blacklist,
                                )
                            }))
                        } else {
                            Err(anyhow::anyhow!(
                                resp.error
                                    .unwrap_or_else(|| "set_auto_detect failed".to_owned())
                            ))
                        };
                        let _ = reply.send(res);
                    }
                    RuntimeCommand::FlushOutbox { reply } => {
                        let res = if uploader.is_active() {
                            uploader.trigger();
                            Ok(())
                        } else {
                            Err(anyhow::anyhow!(
                                "server_url is not configured; configure a server before flushing outbox"
                            ))
                        };
                        cached_outbox = outbox.summary().unwrap_or_default();
                        last_outbox_refresh = Instant::now();
                        let _ = reply.send(res);
                    }
                    RuntimeCommand::RefreshTcc { reply } => {
                        let _ = reply.send(None);
                    }
                    RuntimeCommand::DismissAlerts => {
                        alerts.clear();
                    }
                    RuntimeCommand::Shutdown => {
                        stop_requested.store(true, Ordering::SeqCst);
                        break;
                    }
                }
            }

            if stop_requested.load(Ordering::Acquire) {
                break;
            }

            control_server.poll_once(|req| {
                force_publish = true;
                let mut ctx = WindowsDaemonControlState {
                    opts: &mut opts,
                    outbox: &outbox,
                    blacklist: &mut blacklist,
                    uploader: &mut uploader,
                    process_watcher: &process_watcher,
                    meeting_detector: &mut meeting_detector,
                    state_machine: &mut state_machine,
                    active_capture: &mut active_capture,
                    stop_requested: &stop_requested,
                    alerts: &mut alerts,
                };
                handle_windows_daemon_control_request(req, &mut ctx)
            });

            let summary = process_watcher.latest_summary().clone();
            let defer_standby_eval = state_machine.state() == RecorderState::StandbyPreRoll
                && process_watcher.has_pending_change();
            let active_is_auto_recording = active_capture
                .as_ref()
                .is_some_and(|cap| !cap.manual_recording);
            if should_evaluate_meeting_detector(
                opts.runtime_cfg.effective.auto_detect,
                state_machine.state(),
                active_is_auto_recording,
                defer_standby_eval,
            ) {
                let eval = meeting_detector.evaluate(
                    now,
                    &summary.snapshots,
                    summary.bluetooth_hfp_active,
                );
                match eval.event {
                    Some(MeetingEvent::MeetingStarted { app_id, .. })
                        if opts.runtime_cfg.effective.auto_detect =>
                    {
                        let mut chunk_cfg = ChunkedSessionConfig::new(
                            opts.data_dir.clone(),
                            app_id.as_str(),
                            opts.sample_rate,
                            opts.runtime_cfg.effective.chunk_secs,
                        );
                        chunk_cfg.audio_codec = opts.runtime_cfg.effective.audio_codec;
                        let sid = chunk_cfg.session_client_id.clone();
                        if state_machine.state() == RecorderState::StandbyPreRoll
                            && let Some(ref mut cap) = active_capture
                        {
                            if let Ok(Some(flushed)) = cap
                                .mixer_handle
                                .promote_to_chunked_cancellable(chunk_cfg, Arc::clone(&stop_requested))
                            {
                                let _ = state_machine.promote_to_recording();
                                cap.session_client_id = Some(sid.clone());
                                cap.active_meeting_app = Some(app_id.as_str().to_owned());
                                cap.manual_recording = false;
                                clear_alert(&mut alerts, PlatformAlertKind::CaptureWarning);
                                clear_alert(
                                    &mut alerts,
                                    PlatformAlertKind::WindowsExtremeLoopbackConflict,
                                );
                                let _ = cap.on_promote_to_recording(
                                    now,
                                    &summary,
                                    &blacklist,
                                    &mut state_machine,
                                    &stop_requested,
                                );
                                force_publish = true;
                                eprintln!(
                                    "daemon: auto-detect promoted standby -> recording (app={app_id}, session={sid}, preroll_frames={flushed})"
                                );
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
                                Some(app_id.as_str().to_owned()),
                                false,
                            ) {
                                Ok(cap) => {
                                    let _ = state_machine.start_recording();
                                    active_capture = Some(cap);
                                    clear_alert(&mut alerts, PlatformAlertKind::CaptureWarning);
                                    clear_alert(
                                        &mut alerts,
                                        PlatformAlertKind::WindowsExtremeLoopbackConflict,
                                    );
                                    force_publish = true;
                                    eprintln!(
                                        "daemon: auto-detect started recording (app={app_id}, session={sid})"
                                    );
                                }
                                Err(err) => {
                                    eprintln!(
                                        "daemon: failed to start auto-detected recording: {err:#}"
                                    );
                                    upsert_alert(
                                        &mut alerts,
                                        PlatformAlert {
                                            kind: PlatformAlertKind::CaptureWarning,
                                            title: "Auto-Record Failed".to_owned(),
                                            message: format!("{err:#}"),
                                            silent_secs: None,
                                        },
                                    );
                                    force_publish = true;
                                }
                            }
                        }
                    }
                    Some(MeetingEvent::MeetingStarted { .. }) => {}
                    Some(MeetingEvent::MeetingEnded { app_id, .. }) => {
                        let should_auto_stop = active_capture
                            .as_ref()
                            .is_some_and(|cap| !cap.manual_recording)
                            && matches!(
                                state_machine.state(),
                                RecorderState::Recording | RecorderState::RecoveringTap
                            );
                        if should_auto_stop && let Some(cap) = active_capture.take() {
                            match cap.stop_and_seal(&mut state_machine) {
                                Ok(stats) => {
                                    eprintln!(
                                        "daemon: auto-detect sealed meeting (app={app_id}, frames={})",
                                        stats.frames_written
                                    );
                                    if !opts.runtime_cfg.effective.auto_detect {
                                        meeting_detector.reset();
                                    }
                                    uploader.trigger();
                                    let _ = maybe_start_standby_capture(
                                        &opts,
                                        &blacklist,
                                        &summary,
                                        &mut state_machine,
                                        &mut active_capture,
                                    );
                                    cached_outbox = outbox.summary().unwrap_or_default();
                                    last_outbox_refresh = Instant::now();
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
                        let sealed = match finished_cap.stop_and_seal(&mut state_machine) {
                            Ok(_) => true,
                            Err(err) if err.downcast_ref::<RiffCapacityLimitError>().is_some() => {
                                eprintln!(
                                    "daemon: recording reached 4 GiB RIFF limit and was sealed to outbox"
                                );
                                true
                            }
                            Err(err) => {
                                eprintln!("daemon: mixer exited unexpectedly: {err:#}");
                                false
                            }
                        };
                        if sealed {
                            uploader.trigger();
                        }
                        let _ = maybe_start_standby_capture(
                            &opts,
                            &blacklist,
                            &summary,
                            &mut state_machine,
                            &mut active_capture,
                        );
                        cached_outbox = outbox.summary().unwrap_or_default();
                        last_outbox_refresh = Instant::now();
                        force_publish = true;
                    }
                } else {
                    let prev_alerts = alerts.clone();
                    if let Err(err) = cap.tick(
                        now,
                        &summary,
                        &blacklist,
                        &mut state_machine,
                        &stop_requested,
                        Some(&mut alerts),
                    ) {
                        eprintln!("daemon: Windows capture tick warning: {err:#}");
                    }
                    if alerts != prev_alerts {
                        force_publish = true;
                    }
                }
            }

            if now.saturating_duration_since(last_outbox_refresh) >= OUTBOX_REFRESH_INTERVAL {
                cached_outbox = outbox.summary().unwrap_or_default();
                last_outbox_refresh = now;
            }

            if let Some(ref sh) = shared {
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
                    sh.publish(build_windows_status_snapshot(
                        &opts,
                        &state_machine,
                        &active_capture,
                        &cached_outbox,
                        process_watcher.latest_snapshots().len(),
                        &ipc_endpoint,
                        true,
                        &alerts,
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
                let _ = control_server.poll_wait_cancellable(slice, &stop_requested, |req| {
                    let mut ctx = WindowsDaemonControlState {
                        opts: &mut opts,
                        outbox: &outbox,
                        blacklist: &mut blacklist,
                        uploader: &mut uploader,
                        process_watcher: &process_watcher,
                        meeting_detector: &mut meeting_detector,
                        state_machine: &mut state_machine,
                        active_capture: &mut active_capture,
                        stop_requested: &stop_requested,
                        alerts: &mut alerts,
                    };
                    handle_windows_daemon_control_request(req, &mut ctx)
                });
            }
        }

        if let Some(cap) = active_capture.take() {
            match cap.stop_and_seal(&mut state_machine) {
                Ok(stats) => {
                    eprintln!(
                        "daemon: shutdown sealed active session (frames={})",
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
        uploader.shutdown_and_join();

        if let Some(ref sh) = shared {
            sh.publish(build_windows_status_snapshot(
                &opts,
                &state_machine,
                &active_capture,
                &outbox.summary().unwrap_or_default(),
                0,
                &ipc_endpoint,
                false,
                &alerts,
            ));
        }

        eprintln!("daemon stopped cleanly");
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    #[cfg(target_os = "macos")]
    use super::*;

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
        let sealer = SealingHandle::spawn(upload_tx).unwrap();
        assert_eq!(sealer.pending_count(), 0);

        let sr = 48_000u32;
        let frames = (sr as usize) * 5;
        let (mut mic_tx, mic_rx) = create_ring_buffer(frames + 4_096);
        let (mut sys_tx, sys_rx) = create_ring_buffer(frames + 4_096);
        let left: Vec<f32> = (0..frames).map(|i| ((i as f32) * 0.05).sin() * 0.4).collect();
        let right = vec![0.0f32; frames];
        assert_eq!(mic_tx.push_slice(&left), frames);
        assert_eq!(sys_tx.push_slice(&right), frames);

        let mut cfg1 = ChunkedSessionConfig::new(dir.clone(), "zoom", sr, 60);
        cfg1.audio_codec = AudioCodec::OggOpus;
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

        let mut cfg2 = ChunkedSessionConfig::new(dir.clone(), "feishu", sr, 60);
        cfg2.audio_codec = AudioCodec::OggOpus;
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
            if matches!(cmd, UploaderCommand::Trigger) {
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
    fn recorder_runtime_handle_lifecycle_ipc_and_config_reload() {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "heard-runtime-lifecycle-test-{}-{id}",
            std::process::id()
        ));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let initial_cfg = RecorderConfig {
            auto_detect: false,
            audio_codec: AudioCodec::Wav,
            ..RecorderConfig::default()
        };
        initial_cfg.save(&dir).unwrap();

        let handle = RecorderRuntime::spawn(RuntimeStartupArgs::new(dir.clone())).unwrap();
        assert!(handle.is_running());

        let snap = handle.status_snapshot();
        assert_eq!(snap.state, "idle");
        assert!(!snap.auto_detect);
        assert_eq!(snap.audio_codec, AudioCodec::Wav);
        assert!(snap.ipc_listening);
        assert!(snap.macos_tcc.is_some());

        // Verify CLI IPC compatibility over control.sock while embedded.
        let ipc_resp = cli::try_send_control_request(&dir, &ControlRequest::Status)
            .unwrap()
            .expect("control.sock must respond while RecorderRuntime is running");
        assert!(ipc_resp.ok);
        assert_eq!(ipc_resp.status.unwrap().state, "idle");

        // Flush outbox without server_url returns descriptive error.
        assert!(handle.flush_outbox().is_err());

        // Save and hot-reload config (setting server_url + ogg_opus).
        let updated_cfg = RecorderConfig {
            server_url: Some("http://127.0.0.1:18999".to_owned()),
            auth_token: Some("tok-live-test".to_owned()),
            retain_uploaded: true,
            auto_detect: false,
            audio_codec: AudioCodec::OggOpus,
            custom_blacklist: vec!["com.spotify.client".to_owned()],
            ..RecorderConfig::default()
        };
        let cfg_snap = handle.save_and_reload_config(updated_cfg).unwrap();
        assert_eq!(cfg_snap.audio_codec, AudioCodec::OggOpus);
        assert!(cfg_snap.auth_token_configured);
        assert!(cfg_snap.retain_uploaded);

        let snap_after = handle.status_snapshot();
        assert!(snap_after.server_configured);
        assert_eq!(snap_after.audio_codec, AudioCodec::OggOpus);

        // Flush outbox now succeeds (non-blocking trigger).
        handle.flush_outbox().unwrap();

        // Reload from external disk edit.
        let mut disk_edit = RecorderConfig::load(&dir).unwrap();
        disk_edit.chunk_secs = 90;
        disk_edit.save(&dir).unwrap();
        let reloaded = handle.reload_config().unwrap();
        assert_eq!(reloaded.chunk_secs, 90);

        handle.shutdown_and_join();
        assert!(!handle.is_running());
        assert!(!cli::control_socket_path(&dir).exists());

        let _ = std::fs::remove_dir_all(&dir);
    }
}
