mod capture;
mod detect;
mod mixer;
mod preroll;
mod state;

use anyhow::{Context, Result};
use capture::watchdog::{
    DEFAULT_DEBOUNCE_DURATION, DEFAULT_STALL_TIMEOUT, DEFAULT_ZERO_TIMEOUT, WatchdogConfig,
};
use capture::{create_ring_buffer, mic};
use clap::{ArgAction, Parser, Subcommand};
use detect::DEFAULT_HAL_DEBOUNCE;
use detect::rules::{BlacklistConfig, DEFAULT_END_GRACE_PERIOD, DetectorConfig};
use mixer::{AudioMixerHandle, MixerConfig};
use preroll::DEFAULT_PREROLL_SECS;
use state::{RecorderState, StateMachine};
use std::path::PathBuf;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::thread;
use std::time::{Duration, Instant};

const RING_BUFFER_CAPACITY: usize = 192_000;
const MIN_SAMPLE_RATE_HZ: u32 = 8_000;
const MAX_SAMPLE_RATE_HZ: u32 = 384_000;
#[cfg(target_os = "macos")]
const NOMINAL_RATE_POLL_INTERVAL: Duration = Duration::from_millis(250);
#[cfg(target_os = "macos")]
const REBUILD_RETRY_INTERVAL: Duration = Duration::from_millis(1_500);
#[cfg(target_os = "macos")]
const EMPIRICAL_NOMINAL_SNAP_REL: f64 = 0.001;
#[cfg(target_os = "macos")]
const EFFECTIVE_RATE_UPDATE_THRESHOLD_HZ: f64 = 0.5;
#[cfg(target_os = "macos")]
const HFP_NOMINAL_RATE_THRESHOLD_HZ: f64 = 24_000.0;
#[cfg(target_os = "macos")]
const EXCLUSION_RETRY_BASE: Duration = Duration::from_millis(500);
#[cfg(target_os = "macos")]
const EXCLUSION_RETRY_MAX: Duration = Duration::from_secs(4);

#[derive(Debug, Parser)]
#[command(
    name = "heard-recorder",
    version,
    about = "Minimal dual-track desktop meeting audio recorder for heard"
)]
struct Cli {
    #[command(subcommand)]
    command: Commands,
}

#[derive(Debug, Subcommand)]
enum Commands {
    /// List default and available input/output audio devices.
    Devices,
    /// Inspect attributed CoreAudio processes, blacklist matches, and meeting detector scores (zero TCC).
    Detect {
        /// Continuously watch CoreAudio HAL process events until SIGINT/SIGTERM.
        #[arg(long, default_value_t = false)]
        watch: bool,
        /// HAL callback storm debounce window in milliseconds (clamped to 50..=300 ms).
        #[arg(long, default_value_t = DEFAULT_HAL_DEBOUNCE.as_millis() as u64)]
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
    /// Record dual-track stereo WAV (left = local mic, right = remote system audio).
    Record {
        /// Output WAV file path.
        #[arg(short, long)]
        output: PathBuf,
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
        #[arg(long, default_value_t = DEFAULT_STALL_TIMEOUT.as_secs_f64())]
        stall_timeout_secs: f64,
        /// Seconds of all-zero Tap audio while mic is active before triggering Watchdog debounce.
        #[arg(long, default_value_t = DEFAULT_ZERO_TIMEOUT.as_secs_f64())]
        zero_timeout_secs: f64,
        /// Watchdog debounce window in seconds before tearing down and rebuilding Tap.
        #[arg(long, default_value_t = DEFAULT_DEBOUNCE_DURATION.as_secs_f64())]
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
    },
}

struct DetectOptions {
    watch: bool,
    debounce: Duration,
    blacklist: BlacklistConfig,
    detector_config: DetectorConfig,
}

struct RecordOptions {
    output: PathBuf,
    duration: Option<Duration>,
    sample_rate: u32,
    drift_compensation: bool,
    watchdog_config: WatchdogConfig,
    blacklist: BlacklistConfig,
    auto_detect: bool,
    preroll_secs: u32,
    detector_config: DetectorConfig,
}

fn main() -> Result<()> {
    let cli = Cli::parse();
    match cli.command {
        Commands::Devices => cmd_devices(),
        Commands::Detect {
            watch,
            debounce_ms,
            exclude_apps,
            no_default_blacklist,
            end_grace_secs,
        } => {
            let end_grace_period = validate_positive_duration("end_grace_secs", end_grace_secs)?;
            let blacklist = BlacklistConfig::new(!no_default_blacklist, exclude_apps);
            let detector_config = DetectorConfig {
                end_grace_period,
                ..DetectorConfig::default()
            };
            cmd_detect_platform(DetectOptions {
                watch,
                debounce: Duration::from_millis(debounce_ms),
                blacklist,
                detector_config,
            })
        }
        Commands::Record {
            output,
            duration,
            sample_rate,
            drift_compensation,
            stall_timeout_secs,
            zero_timeout_secs,
            debounce_secs,
            exclude_apps,
            no_default_blacklist,
            auto_detect,
            preroll_secs,
            end_grace_secs,
        } => {
            let duration = validate_record_args(sample_rate, duration)?;
            let watchdog_config = WatchdogConfig {
                stall_timeout: validate_positive_duration(
                    "stall_timeout_secs",
                    stall_timeout_secs,
                )?,
                zero_timeout: validate_positive_duration("zero_timeout_secs", zero_timeout_secs)?,
                debounce_duration: validate_positive_duration("debounce_secs", debounce_secs)?,
                ..WatchdogConfig::default()
            };
            let end_grace_period = validate_positive_duration("end_grace_secs", end_grace_secs)?;
            let blacklist = BlacklistConfig::new(!no_default_blacklist, exclude_apps);
            let detector_config = DetectorConfig {
                end_grace_period,
                ..DetectorConfig::default()
            };
            cmd_record_platform(RecordOptions {
                output,
                duration,
                sample_rate,
                drift_compensation,
                watchdog_config,
                blacklist,
                auto_detect,
                preroll_secs,
                detector_config,
            })
        }
    }
}

fn cmd_devices() -> Result<()> {
    #[cfg(target_os = "macos")]
    {
        if let Ok(input) = capture::macos_tap::default_input_device_info() {
            println!(
                "coreaudio_default_input: uid={} sample_rate={:.0}Hz",
                input.uid, input.sample_rate
            );
        }
        if let Ok(output) = capture::macos_tap::default_output_device_info() {
            println!(
                "coreaudio_default_output: uid={} sample_rate={:.0}Hz",
                output.uid, output.sample_rate
            );
        }
    }

    let report = mic::list_host_devices()?;
    println!("input_devices:");
    for dev in &report.inputs {
        println!(
            "  - {} name={:?} sample_rate={} channels={} format={}",
            if dev.is_default { "[default]" } else { "         " },
            dev.name,
            dev.sample_rate
                .map(|r| format!("{r}Hz"))
                .unwrap_or_else(|| "n/a".to_owned()),
            dev.channels
                .map(|c| c.to_string())
                .unwrap_or_else(|| "n/a".to_owned()),
            dev.sample_format.as_deref().unwrap_or("n/a"),
        );
    }

    println!("output_devices:");
    for dev in &report.outputs {
        println!(
            "  - {} name={:?} sample_rate={} channels={} format={}",
            if dev.is_default { "[default]" } else { "         " },
            dev.name,
            dev.sample_rate
                .map(|r| format!("{r}Hz"))
                .unwrap_or_else(|| "n/a".to_owned()),
            dev.channels
                .map(|c| c.to_string())
                .unwrap_or_else(|| "n/a".to_owned()),
            dev.sample_format.as_deref().unwrap_or("n/a"),
        );
    }
    Ok(())
}

#[cfg(not(target_os = "macos"))]
fn cmd_detect_platform(_opts: DetectOptions) -> Result<()> {
    anyhow::bail!("CoreAudio process detection currently supports macOS >= 14.4 only")
}

#[cfg(target_os = "macos")]
fn default_output_is_hfp() -> bool {
    capture::macos_tap::default_output_device_info()
        .map(|info| info.sample_rate > 0.0 && info.sample_rate <= HFP_NOMINAL_RATE_THRESHOLD_HZ)
        .unwrap_or(false)
}

#[cfg(target_os = "macos")]
fn format_detection_snapshot(
    snapshots: &[detect::AudioProcessSnapshot],
    blacklist: &BlacklistConfig,
    eval: &detect::rules::MeetingEvaluation,
    bluetooth_hfp_active: bool,
) -> String {
    use std::fmt::Write as _;

    let mut out = String::new();
    let excluded = blacklist.excluded_audio_object_ids(snapshots);
    let _ = writeln!(out, "bluetooth_hfp_active: {bluetooth_hfp_active}");
    let _ = writeln!(out, "meeting_state: {}", eval.state);
    let _ = writeln!(out, "excluded_audio_object_ids: {:?}", excluded);
    let _ = writeln!(out, "processes ({}):", snapshots.len());
    for snap in snapshots {
        let blacklisted = blacklist.is_snapshot_blacklisted(snap);
        let meeting_app = detect::rules::classify_snapshot(snap)
            .map(|id| id.as_str())
            .unwrap_or("-");
        let _ = writeln!(
            out,
            "  - obj={} pid={} bundle={} name={:?} src={} run={} in={} out={} self={} blacklisted={} meeting_app={}",
            snap.audio_object_id,
            snap.pid,
            snap.attributed.bundle_id,
            snap.attributed.app_name,
            snap.attributed.attribution_source,
            snap.is_running,
            snap.is_running_input,
            snap.is_running_output,
            snap.is_self,
            blacklisted,
            meeting_app,
        );
    }
    if !eval.candidates.is_empty() {
        let _ = writeln!(out, "meeting_scores:");
        for cand in &eval.candidates {
            let _ = writeln!(
                out,
                "  - app={} bundle={} score={} out={} mic={} sustained_ms={} triggers={} pending_hold={}",
                cand.app_id,
                cand.bundle_id,
                cand.score,
                cand.has_output,
                cand.has_mic,
                cand.sustained_mic_ms,
                cand.triggers,
                cand.pending_hold,
            );
        }
    }
    out
}

#[cfg(target_os = "macos")]
fn cmd_detect_platform(opts: DetectOptions) -> Result<()> {
    use detect::macos_procs::{
        MacosAudioProcessWatcher, MacosProcessInspector, enumerate_audio_processes,
    };
    use detect::rules::{MeetingDetector, MeetingEvent};

    let support = capture::macos_tap::probe_tap_bundle_id_support();
    println!("tap_bundle_ids_supported: {}", support.has_bundle_ids_selector);
    println!(
        "tap_process_restore_supported: {}",
        support.has_process_restore_selector
    );

    let mut detector = MeetingDetector::new(opts.detector_config);
    if !opts.watch {
        let inspector = MacosProcessInspector::new();
        let snapshots = enumerate_audio_processes(&inspector)?;
        let hfp = default_output_is_hfp();
        let eval = detector.evaluate(Instant::now(), &snapshots, hfp);
        print!(
            "{}",
            format_detection_snapshot(&snapshots, &opts.blacklist, &eval, hfp)
        );
        return Ok(());
    }

    let stop_requested = Arc::new(AtomicBool::new(false));
    let stop_signal = Arc::clone(&stop_requested);
    ctrlc::set_handler(move || {
        stop_signal.store(true, Ordering::SeqCst);
    })
    .context("failed to register SIGINT/SIGTERM handler")?;

    let mut watcher = MacosAudioProcessWatcher::start(opts.debounce)?;
    let hfp = default_output_is_hfp();
    let initial_eval = detector.evaluate(Instant::now(), watcher.latest_snapshots(), hfp);
    let mut last_rendered =
        format_detection_snapshot(watcher.latest_snapshots(), &opts.blacklist, &initial_eval, hfp);
    print!("{last_rendered}");

    while !stop_requested.load(Ordering::Acquire) {
        let now = Instant::now();
        if let Err(err) = watcher.poll_changes(now) {
            eprintln!("detect: warning: failed to refresh audio processes: {err:#}");
        }
        let hfp = default_output_is_hfp();
        let eval = detector.evaluate(now, watcher.latest_snapshots(), hfp);
        if let Some(ref ev) = eval.event {
            match ev {
                MeetingEvent::MeetingStarted {
                    app_id,
                    bundle_id,
                    app_name,
                    score,
                } => {
                    println!(
                        "event: meeting_started app={app_id} bundle={bundle_id} name={app_name:?} score={score}"
                    );
                }
                MeetingEvent::MeetingEnded {
                    app_id,
                    bundle_id,
                    app_name,
                } => {
                    println!(
                        "event: meeting_ended app={app_id} bundle={bundle_id} name={app_name:?}"
                    );
                }
            }
        }
        let rendered =
            format_detection_snapshot(watcher.latest_snapshots(), &opts.blacklist, &eval, hfp);
        if rendered != last_rendered {
            print!("{rendered}");
            last_rendered = rendered;
        }
        thread::sleep(Duration::from_millis(50));
    }

    Ok(())
}

fn validate_positive_duration(name: &str, secs: f64) -> Result<Duration> {
    if !secs.is_finite() || secs <= 0.0 {
        anyhow::bail!("{name} must be a positive finite number of seconds");
    }
    let dur =
        Duration::try_from_secs_f64(secs).with_context(|| format!("{name} is out of range"))?;
    if Instant::now().checked_add(dur).is_none() {
        anyhow::bail!("{name} exceeds representable timer range");
    }
    Ok(dur)
}

fn validate_record_args(sample_rate: u32, duration: Option<f64>) -> Result<Option<Duration>> {
    if !(MIN_SAMPLE_RATE_HZ..=MAX_SAMPLE_RATE_HZ).contains(&sample_rate) {
        anyhow::bail!(
            "sample_rate must be between {MIN_SAMPLE_RATE_HZ} and {MAX_SAMPLE_RATE_HZ} Hz (got {sample_rate})"
        );
    }
    duration
        .map(|secs| validate_positive_duration("duration", secs))
        .transpose()
}

#[cfg(not(target_os = "macos"))]
fn cmd_record_platform(_opts: RecordOptions) -> Result<()> {
    anyhow::bail!("dual-track capture currently supports macOS >= 14.4 only")
}

#[cfg(target_os = "macos")]
fn choose_effective_rate(fallback_stream_hz: u32, empirical_hz: Option<f64>) -> f64 {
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
fn update_stream_fallback_rate(current_fallback_hz: u32, tap_stream_rate_hz: Option<u32>) -> u32 {
    match tap_stream_rate_hz {
        Some(rate) if rate > 0 => rate,
        _ => current_fallback_hz,
    }
}

#[cfg(target_os = "macos")]
struct ExclusionSyncState {
    desired: Vec<u32>,
    applied: Vec<u32>,
    next_retry_at: Option<Instant>,
    consecutive_failures: u32,
}

#[cfg(target_os = "macos")]
impl ExclusionSyncState {
    fn new_applied(initial: Vec<u32>) -> Self {
        Self {
            applied: initial.clone(),
            desired: initial,
            next_retry_at: None,
            consecutive_failures: 0,
        }
    }

    fn desired(&self) -> &[u32] {
        &self.desired
    }

    fn set_desired(&mut self, next: Vec<u32>, now: Instant) {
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

    fn should_attempt(&self, now: Instant) -> bool {
        self.desired != self.applied && self.next_retry_at.is_none_or(|t| now >= t)
    }

    fn mark_applied(&mut self) {
        self.applied = self.desired.clone();
        self.consecutive_failures = 0;
        self.next_retry_at = None;
    }

    fn mark_failed(&mut self, now: Instant) -> Duration {
        let shift = self.consecutive_failures.min(3);
        let delay = (EXCLUSION_RETRY_BASE.saturating_mul(1u32 << shift)).min(EXCLUSION_RETRY_MAX);
        self.consecutive_failures = self.consecutive_failures.saturating_add(1);
        self.next_retry_at = Some(now + delay);
        delay
    }
}

#[cfg(target_os = "macos")]
struct PendingRebuild {
    spare_ring: Option<(capture::SampleProducer, capture::SampleConsumer)>,
    reason: capture::watchdog::RebuildReason,
    retry_at: Instant,
}

#[cfg(target_os = "macos")]
fn cmd_record_platform(opts: RecordOptions) -> Result<()> {
    use capture::TrackMetrics;
    use capture::macos_tap::{
        EmpiricalSampleRateEstimator, MacosTapCapture, TapConfig, TapTelemetry,
    };
    use capture::watchdog::{TapWatchdog, WatchdogEvent, WatchdogSample};
    use detect::macos_procs::MacosAudioProcessWatcher;
    use detect::rules::{MeetingDetector, MeetingEvent};

    let stop_requested = Arc::new(AtomicBool::new(false));
    let stop_signal = Arc::clone(&stop_requested);
    ctrlc::set_handler(move || {
        stop_signal.store(true, Ordering::SeqCst);
    })
    .context("failed to register SIGINT/SIGTERM handler")?;

    let mut state_machine = StateMachine::new();
    if opts.auto_detect {
        state_machine.enter_standby()?;
    } else {
        state_machine.start_recording()?;
    }

    let mut process_watcher = MacosAudioProcessWatcher::start(DEFAULT_HAL_DEBOUNCE)
        .context("failed to start CoreAudio process watcher")?;
    let mut meeting_detector = MeetingDetector::new(opts.detector_config);

    let (mic_tx, mic_rx) = create_ring_buffer(RING_BUFFER_CAPACITY);
    let (sys_tx, sys_rx) = create_ring_buffer(RING_BUFFER_CAPACITY);
    let capture_armed = Arc::new(AtomicBool::new(false));

    // Start mic first so Bluetooth HFP settles and our PID registers in coreaudiod before creating the Tap.
    let mic_capture = mic::MicCapture::start(mic_tx, Arc::clone(&capture_armed))
        .context("failed to start local microphone capture")?;
    if stop_requested.load(Ordering::Acquire) {
        drop(mic_capture);
        if state_machine.state() == RecorderState::StandbyPreRoll {
            state_machine.exit_standby()?;
        }
        return Ok(());
    }

    let initial_excluded = opts
        .blacklist
        .excluded_audio_object_ids(process_watcher.latest_snapshots());
    let mut tap_config = TapConfig {
        drift_compensation: opts.drift_compensation,
        excluded_audio_object_ids: initial_excluded,
    };
    let tap_metrics = Arc::new(TrackMetrics::new());
    let tap_telemetry = Arc::new(TapTelemetry::new());
    let mut tap_generation = 1u64;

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

    if stop_requested.load(Ordering::Acquire) {
        drop(initial_tap);
        drop(mic_capture);
        if state_machine.state() == RecorderState::StandbyPreRoll {
            state_machine.exit_standby()?;
        }
        return Ok(());
    }

    let mic_sample_rate = mic_capture.sample_rate;
    let initial_nominal_rate_hz = initial_tap.sample_rate;
    let initial_stream_rate_hz = initial_tap.stream_initial_sample_rate_hz();
    let mut latest_nominal_rate_hz = initial_nominal_rate_hz;
    let mut stream_fallback_rate_hz = initial_stream_rate_hz;
    let mut effective_sys_rate_hz = f64::from(initial_stream_rate_hz);
    let mut active_tap_uid = initial_tap.tap_uid.clone();
    let mut active_excluded_ids = initial_tap.excluded_audio_object_ids().to_vec();
    let mut exclusion_sync =
        ExclusionSyncState::new_applied(tap_config.excluded_audio_object_ids.clone());
    let mic_metrics = Arc::clone(&mic_capture.metrics);

    let mixer_config = MixerConfig::new(opts.sample_rate, mic_sample_rate, initial_stream_rate_hz);
    let mixer_handle = if opts.auto_detect {
        AudioMixerHandle::spawn_standby(
            opts.preroll_secs,
            mixer_config,
            mic_rx,
            sys_rx,
            Arc::clone(&capture_armed),
        )?
    } else {
        AudioMixerHandle::spawn(
            opts.output.clone(),
            mixer_config,
            mic_rx,
            sys_rx,
            Arc::clone(&capture_armed),
        )?
    };

    capture_armed.store(true, Ordering::Release);
    let started_at = Instant::now();
    if !stop_requested.load(Ordering::Acquire) {
        match process_watcher.refresh_now(started_at) {
            Ok(_) => {
                let refreshed_excluded = opts
                    .blacklist
                    .excluded_audio_object_ids(process_watcher.latest_snapshots());
                tap_config.excluded_audio_object_ids = refreshed_excluded.clone();
                exclusion_sync.set_desired(refreshed_excluded, started_at);
            }
            Err(err) => {
                eprintln!(
                    "detect: warning: failed to refresh audio processes after capture start: {err:#}"
                );
            }
        }
    }
    let mut deadline = if opts.auto_detect {
        None
    } else {
        opts.duration
            .map(|dur| {
                started_at
                    .checked_add(dur)
                    .context("duration exceeds representable timer range")
            })
            .transpose()?
    };

    let mut watchdog = TapWatchdog::new(opts.watchdog_config, started_at, initial_nominal_rate_hz);
    let mut rate_estimator = EmpiricalSampleRateEstimator::new();
    let mut last_nominal_poll = started_at;
    let mut tap_capture: Option<MacosTapCapture> = Some(initial_tap);
    let mut pending_rebuild: Option<PendingRebuild> = None;

    eprintln!(
        "recorder started: state={} auto_detect={} output={} target_rate={}Hz mic={:?} ({}Hz, {}ch) tap_output_uid={:?} tap_uid={} (nominal={}Hz, stream_init={}Hz, {}ch) excluded_objs={:?} drift_compensation={}",
        state_machine.state(),
        opts.auto_detect,
        opts.output.display(),
        opts.sample_rate,
        mic_capture.device_name,
        mic_sample_rate,
        mic_capture.channels,
        tap_capture
            .as_ref()
            .map(|t| t.output_device_uid.as_str())
            .unwrap_or("<none>"),
        active_tap_uid,
        initial_nominal_rate_hz,
        initial_stream_rate_hz,
        tap_capture.as_ref().map(|t| t.channels).unwrap_or(0),
        active_excluded_ids,
        opts.drift_compensation,
    );

    while !stop_requested.load(Ordering::Acquire) && !mixer_handle.is_finished() {
        let now = Instant::now();
        if let Some(limit) = deadline
            && now >= limit
        {
            break;
        }

        match process_watcher.poll_changes(now) {
            Ok(Some(snapshots)) => {
                let next_excluded = opts.blacklist.excluded_audio_object_ids(snapshots);
                tap_config.excluded_audio_object_ids = next_excluded.clone();
                exclusion_sync.set_desired(next_excluded, now);
            }
            Ok(None) => {}
            Err(err) => {
                eprintln!("detect: warning: failed to refresh audio processes: {err:#}");
            }
        }

        if stop_requested.load(Ordering::Acquire) {
            break;
        }

        if exclusion_sync.should_attempt(now)
            && let Some(ref mut tap) = tap_capture
        {
            match tap.update_excluded_processes(exclusion_sync.desired()) {
                Ok(changed) => {
                    exclusion_sync.mark_applied();
                    active_excluded_ids = tap.excluded_audio_object_ids().to_vec();
                    if changed {
                        eprintln!(
                            "blacklist: hot-updated Tap excluded AudioObjectIDs -> {:?}",
                            active_excluded_ids
                        );
                    }
                }
                Err(err) => {
                    let retry_in = exclusion_sync.mark_failed(now);
                    eprintln!(
                        "blacklist: warning: failed to hot-update Tap exclusions: {err:#}; retrying in {:.1}s",
                        retry_in.as_secs_f64()
                    );
                }
            }
        }

        let defer_standby_eval = state_machine.state() == RecorderState::StandbyPreRoll
            && process_watcher.has_pending_change();
        if opts.auto_detect && !defer_standby_eval {
            let hfp_active = f64::from(latest_nominal_rate_hz) <= HFP_NOMINAL_RATE_THRESHOLD_HZ;
            let eval =
                meeting_detector.evaluate(now, process_watcher.latest_snapshots(), hfp_active);
            match eval.event {
                Some(MeetingEvent::MeetingStarted {
                    app_id,
                    bundle_id,
                    app_name,
                    score,
                }) => {
                    if state_machine.state() == RecorderState::StandbyPreRoll {
                        if stop_requested.load(Ordering::Acquire) {
                            break;
                        }
                        match mixer_handle.promote_to_recording_cancellable(
                            opts.output.clone(),
                            Arc::clone(&stop_requested),
                        )? {
                            Some(flushed) => {
                                state_machine.promote_to_recording()?;
                                deadline = opts
                                    .duration
                                    .map(|dur| {
                                        now.checked_add(dur)
                                            .context("duration exceeds representable timer range")
                                    })
                                    .transpose()?;
                                eprintln!(
                                    "detect: meeting started (app={app_id}, bundle={bundle_id}, name={app_name:?}, score={score}); promoted standby_preroll -> recording (flushed_preroll_frames={flushed})"
                                );
                            }
                            None => {
                                break;
                            }
                        }
                    }
                }
                Some(MeetingEvent::MeetingEnded {
                    app_id,
                    bundle_id,
                    app_name,
                }) => {
                    if matches!(
                        state_machine.state(),
                        RecorderState::Recording | RecorderState::RecoveringTap
                    ) {
                        eprintln!(
                            "detect: meeting ended after grace period (app={app_id}, bundle={bundle_id}, name={app_name:?}); sealing recording"
                        );
                        break;
                    }
                }
                None => {}
            }
        }

        if let Some(ref tap) = tap_capture {
            if let Some(ts_snap) = tap_telemetry.latest_timestamp() {
                let _ = rate_estimator.observe(ts_snap);
                let empirical = rate_estimator.current_rate_hz();
                let candidate = choose_effective_rate(stream_fallback_rate_hz, empirical);
                if (candidate - effective_sys_rate_hz).abs() >= EFFECTIVE_RATE_UPDATE_THRESHOLD_HZ {
                    let sample_offset = tap.stream_samples_pushed();
                    eprintln!(
                        "rate-tracker: sys effective rate changed {:.2}Hz -> {:.2}Hz (nominal={}Hz, stream_fallback={}Hz, empirical={:?}, offset={})",
                        effective_sys_rate_hz,
                        candidate,
                        latest_nominal_rate_hz,
                        stream_fallback_rate_hz,
                        empirical,
                        sample_offset
                    );
                    effective_sys_rate_hz = candidate;
                    mixer_handle.set_sys_input_rate_hz_at(sample_offset, effective_sys_rate_hz);
                }
            }

            let mut polled_nominal = None;
            let prop_changed = tap.take_nominal_rate_changed();
            if prop_changed
                || now.saturating_duration_since(last_nominal_poll) >= NOMINAL_RATE_POLL_INTERVAL
            {
                last_nominal_poll = now;
                polled_nominal = tap.current_nominal_sample_rate();
                if let Some(rate) = polled_nominal {
                    let rounded = rate.round() as u32;
                    if rounded > 0 && rounded != latest_nominal_rate_hz {
                        eprintln!(
                            "rate-tracker: nominal sample rate changed {}Hz -> {}Hz",
                            latest_nominal_rate_hz, rounded
                        );
                        latest_nominal_rate_hz = rounded;
                    }
                }
                let next_stream_fallback = update_stream_fallback_rate(
                    stream_fallback_rate_hz,
                    tap.current_stream_sample_rate_hz(),
                );
                if next_stream_fallback != stream_fallback_rate_hz {
                    eprintln!(
                        "rate-tracker: stream fallback sample rate changed {}Hz -> {}Hz (nominal={}Hz)",
                        stream_fallback_rate_hz, next_stream_fallback, latest_nominal_rate_hz
                    );
                    stream_fallback_rate_hz = next_stream_fallback;
                    let candidate = choose_effective_rate(
                        stream_fallback_rate_hz,
                        rate_estimator.current_rate_hz(),
                    );
                    if (candidate - effective_sys_rate_hz).abs()
                        >= EFFECTIVE_RATE_UPDATE_THRESHOLD_HZ
                    {
                        let sample_offset = tap.stream_samples_pushed();
                        effective_sys_rate_hz = candidate;
                        mixer_handle
                            .set_sys_input_rate_hz_at(sample_offset, effective_sys_rate_hz);
                    }
                }
            }

            let mic_levels = mic_metrics.take_activity_levels();
            let tap_snap = tap_metrics.snapshot();
            let event = watchdog.poll(WatchdogSample {
                now,
                tap_callbacks: tap_snap.callbacks,
                tap_nonzero_samples: tap_snap.nonzero_samples,
                mic_peak: mic_levels.peak,
                mic_rms: mic_levels.rms,
                nominal_rate_hz: polled_nominal,
            });

            match event {
                Some(WatchdogEvent::DebounceStarted { reason }) => {
                    eprintln!(
                        "watchdog: detected {reason}; starting {:.1}s debounce before Tap rebuild",
                        opts.watchdog_config.debounce_duration.as_secs_f64()
                    );
                }
                Some(WatchdogEvent::DebounceCancelled { reason }) => {
                    eprintln!(
                        "watchdog: debounce cancelled for {reason}; healthy Tap stream resumed"
                    );
                }
                Some(WatchdogEvent::ZeroRebuildSuppressedWarning {
                    consecutive_zero_rebuilds,
                }) => {
                    eprintln!(
                        "watchdog: warning: Tap remained all-zero across {consecutive_zero_rebuilds} consecutive rebuilds while mic was active; room may have no remote audio or System Audio Recording permission may be revoked; pausing zero-only rebuilds until audio resumes"
                    );
                }
                Some(WatchdogEvent::RebuildRequested { reason }) => {
                    eprintln!(
                        "watchdog: rebuilding Tap (reason={reason}, old_tap_uid={active_tap_uid}, state={})",
                        state_machine.state()
                    );
                    if state_machine.state() == RecorderState::Recording {
                        state_machine.begin_tap_recovery()?;
                    }
                    if let Some(old_tap) = tap_capture.take() {
                        let reclaimed = old_tap.stop_and_take_producer();
                        if reclaimed.is_none() {
                            eprintln!(
                                "watchdog: warning: CoreAudio teardown failed to confirm clean stop+destroy; retaining old callback context to prevent UB and switching to fresh ring buffer"
                            );
                        }
                        drop(reclaimed);
                    }
                    mixer_handle.notify_tap_recovery_started();
                    if stop_requested.load(Ordering::Acquire) {
                        break;
                    }
                    let (new_tx, new_rx) = create_ring_buffer(RING_BUFFER_CAPACITY);
                    tap_generation += 1;
                    tap_config.excluded_audio_object_ids = exclusion_sync.desired().to_vec();
                    match MacosTapCapture::start_with_shared(
                        new_tx,
                        Arc::clone(&capture_armed),
                        &tap_config,
                        Arc::clone(&tap_metrics),
                        Arc::clone(&tap_telemetry),
                        tap_generation,
                    ) {
                        Ok(new_tap) => {
                            rate_estimator.reset();
                            last_nominal_poll = Instant::now();
                            active_tap_uid = new_tap.tap_uid.clone();
                            exclusion_sync.mark_applied();
                            active_excluded_ids = new_tap.excluded_audio_object_ids().to_vec();
                            latest_nominal_rate_hz = new_tap.sample_rate;
                            stream_fallback_rate_hz = new_tap.stream_initial_sample_rate_hz();
                            effective_sys_rate_hz = f64::from(stream_fallback_rate_hz);
                            mixer_handle.switch_sys_stream(new_rx, effective_sys_rate_hz);
                            let snap_after = tap_metrics.snapshot();
                            let cooldown = watchdog.notify_rebuild_completed(
                                Instant::now(),
                                reason,
                                new_tap.sample_rate,
                                snap_after.callbacks,
                                snap_after.nonzero_samples,
                            );
                            tap_capture = Some(new_tap);
                            if state_machine.state() == RecorderState::RecoveringTap {
                                state_machine.finish_tap_recovery()?;
                            }
                            eprintln!(
                                "watchdog: Tap rebuild succeeded (generation={tap_generation}, new_tap_uid={active_tap_uid}, nominal_rate={}Hz, stream_init={}Hz, rebuilds={}, cooldown_secs={})",
                                latest_nominal_rate_hz,
                                stream_fallback_rate_hz,
                                watchdog.total_rebuilds(),
                                cooldown.map(|d| d.as_secs()).unwrap_or(0),
                            );
                        }
                        Err((returned_producer, err)) => {
                            let spare_ring = returned_producer.map(|tx| (tx, new_rx));
                            eprintln!(
                                "watchdog: Tap rebuild attempt failed (generation={tap_generation}): {err:#}; retrying in {:.1}s while mic continues recording",
                                REBUILD_RETRY_INTERVAL.as_secs_f64()
                            );
                            pending_rebuild = Some(PendingRebuild {
                                spare_ring,
                                reason,
                                retry_at: Instant::now() + REBUILD_RETRY_INTERVAL,
                            });
                        }
                    }
                }
                None => {}
            }
        } else if let Some(mut pending) = pending_rebuild.take() {
            if now >= pending.retry_at {
                let (new_tx, new_rx) = pending
                    .spare_ring
                    .take()
                    .unwrap_or_else(|| create_ring_buffer(RING_BUFFER_CAPACITY));
                tap_generation += 1;
                tap_config.excluded_audio_object_ids = exclusion_sync.desired().to_vec();
                match MacosTapCapture::start_with_shared(
                    new_tx,
                    Arc::clone(&capture_armed),
                    &tap_config,
                    Arc::clone(&tap_metrics),
                    Arc::clone(&tap_telemetry),
                    tap_generation,
                ) {
                    Ok(new_tap) => {
                        rate_estimator.reset();
                        last_nominal_poll = Instant::now();
                        active_tap_uid = new_tap.tap_uid.clone();
                        exclusion_sync.mark_applied();
                        active_excluded_ids = new_tap.excluded_audio_object_ids().to_vec();
                        latest_nominal_rate_hz = new_tap.sample_rate;
                        stream_fallback_rate_hz = new_tap.stream_initial_sample_rate_hz();
                        effective_sys_rate_hz = f64::from(stream_fallback_rate_hz);
                        mixer_handle.switch_sys_stream(new_rx, effective_sys_rate_hz);
                        let snap_after = tap_metrics.snapshot();
                        let cooldown = watchdog.notify_rebuild_completed(
                            Instant::now(),
                            pending.reason,
                            new_tap.sample_rate,
                            snap_after.callbacks,
                            snap_after.nonzero_samples,
                        );
                        tap_capture = Some(new_tap);
                        if state_machine.state() == RecorderState::RecoveringTap {
                            state_machine.finish_tap_recovery()?;
                        }
                        eprintln!(
                            "watchdog: Tap rebuild retry succeeded (generation={tap_generation}, new_tap_uid={active_tap_uid}, nominal_rate={}Hz, stream_init={}Hz, rebuilds={}, cooldown_secs={})",
                            latest_nominal_rate_hz,
                            stream_fallback_rate_hz,
                            watchdog.total_rebuilds(),
                            cooldown.map(|d| d.as_secs()).unwrap_or(0),
                        );
                    }
                    Err((returned_producer, err)) => {
                        let spare_ring = returned_producer.map(|tx| (tx, new_rx));
                        eprintln!(
                            "watchdog: Tap rebuild retry failed (generation={tap_generation}): {err:#}; retrying in {:.1}s",
                            REBUILD_RETRY_INTERVAL.as_secs_f64()
                        );
                        pending_rebuild = Some(PendingRebuild {
                            spare_ring,
                            reason: pending.reason,
                            retry_at: Instant::now() + REBUILD_RETRY_INTERVAL,
                        });
                    }
                }
            } else {
                pending_rebuild = Some(pending);
            }
        }

        thread::sleep(Duration::from_millis(25));
    }

    capture_armed.store(false, Ordering::Release);
    let wall_secs = started_at.elapsed().as_secs_f64();

    let stopped_in_standby = state_machine.state() == RecorderState::StandbyPreRoll;
    if !stopped_in_standby {
        state_machine.begin_sealing()?;
    }

    drop(tap_capture);
    drop(pending_rebuild);
    drop(mic_capture);
    drop(process_watcher);

    let mixer_stats = mixer_handle.stop_and_join()?;
    if stopped_in_standby {
        state_machine.exit_standby()?;
    } else {
        state_machine.finish_sealing()?;
    }

    let mic_snap = mic_metrics.snapshot();
    let tap_snap = tap_metrics.snapshot();
    let rss_mb = current_rss_mb();

    let wav_duration_sec = mixer_stats.frames_written as f64 / f64::from(opts.sample_rate);

    println!("state: {}", state_machine.state());
    println!("wav_created: {}", mixer_stats.wav_created);
    println!("output: {}", opts.output.display());
    println!("target_sample_rate_hz: {}", opts.sample_rate);
    println!("mic_sample_rate_hz: {mic_sample_rate}");
    println!("sys_sample_rate_hz: {initial_nominal_rate_hz}");
    println!("sys_stream_initial_sample_rate_hz: {initial_stream_rate_hz}");
    println!("sys_nominal_sample_rate_hz: {latest_nominal_rate_hz}");
    println!("sys_effective_sample_rate_hz: {effective_sys_rate_hz:.2}");
    println!("excluded_audio_object_ids: {:?}", active_excluded_ids);
    println!("drift_compensation: {}", opts.drift_compensation);
    println!("tap_uid: {active_tap_uid}");
    println!("tap_rebuilds: {}", watchdog.total_rebuilds());
    println!(
        "empirical_discontinuities_rejected: {}",
        rate_estimator.rejected_discontinuities()
    );
    println!("wall_duration_sec: {wall_secs:.3}");
    println!("wav_duration_sec: {wav_duration_sec:.3}");
    println!("frames_written: {}", mixer_stats.frames_written);
    println!(
        "preroll_frames_flushed: {}",
        mixer_stats.preroll_frames_flushed
    );
    println!(
        "mic_zero_filled_frames: {}",
        mixer_stats.mic_zero_filled_frames
    );
    println!(
        "sys_zero_filled_frames: {}",
        mixer_stats.sys_zero_filled_frames
    );
    println!(
        "wall_clock_zero_filled_frames: {}",
        mixer_stats.wall_clock_zero_filled_frames
    );
    println!("wall_clock_reanchors: {}", mixer_stats.wall_clock_reanchors);
    println!("mic_rms_db: {}", format_db(mixer_stats.mic_rms_db));
    println!("sys_rms_db: {}", format_db(mixer_stats.sys_rms_db));
    println!("mic_callbacks: {}", mic_snap.callbacks);
    println!("mic_dropped: {}", mic_snap.samples_dropped);
    println!("mic_nonzero_samples: {}", mic_snap.nonzero_samples);
    println!("tap_callbacks: {}", tap_snap.callbacks);
    println!("tap_callback_max_us: {}", tap_snap.latency.max_us);
    println!("tap_callback_p99_us: {}", tap_snap.latency.p99_us);
    println!("sys_dropped: {}", tap_snap.samples_dropped);
    println!("sys_nonzero_samples: {}", tap_snap.nonzero_samples);
    println!("rss_mb: {rss_mb:.2}");

    if tap_snap.callbacks == 0 {
        eprintln!(
            "warning: tap received 0 callbacks; system audio track was entirely zero-filled"
        );
    } else if tap_snap.nonzero_samples == 0 {
        eprintln!(
            "warning: tap received {} callbacks but 0 non-zero samples (either no system audio played or System Audio Recording permission was denied)",
            tap_snap.callbacks
        );
    }

    Ok(())
}

fn format_db(val: f64) -> String {
    if val.is_finite() {
        format!("{val:.2}")
    } else {
        "-inf".to_owned()
    }
}

#[cfg(target_os = "macos")]
fn current_rss_mb() -> f64 {
    #[repr(C)]
    #[derive(Default)]
    struct TimeValueT {
        seconds: i32,
        microseconds: i32,
    }

    #[repr(C)]
    #[derive(Default)]
    struct MachTaskBasicInfo {
        virtual_size: u64,
        resident_size: u64,
        resident_size_max: u64,
        user_time: TimeValueT,
        system_time: TimeValueT,
        policy: i32,
        suspend_count: i32,
    }

    const MACH_TASK_BASIC_INFO: u32 = 20;
    const KERN_SUCCESS: i32 = 0;

    unsafe extern "C" {
        fn mach_task_self() -> u32;
        fn task_info(
            target_task: u32,
            flavor: u32,
            task_info_out: *mut libc::c_int,
            task_info_out_cnt: *mut u32,
        ) -> i32;
    }

    let mut info = MachTaskBasicInfo::default();
    let mut count = (std::mem::size_of::<MachTaskBasicInfo>() / std::mem::size_of::<u32>()) as u32;
    // SAFETY: `info` and `count` are valid pointers matching `MACH_TASK_BASIC_INFO`.
    let kr = unsafe {
        task_info(
            mach_task_self(),
            MACH_TASK_BASIC_INFO,
            (&mut info as *mut MachTaskBasicInfo).cast::<libc::c_int>(),
            &mut count,
        )
    };
    if kr == KERN_SUCCESS && info.resident_size > 0 {
        return info.resident_size as f64 / (1024.0 * 1024.0);
    }

    let mut usage = std::mem::MaybeUninit::<libc::rusage>::zeroed();
    // SAFETY: `usage` is valid uninitialized storage for `getrusage`.
    let rc = unsafe { libc::getrusage(libc::RUSAGE_SELF, usage.as_mut_ptr()) };
    if rc == 0 {
        // SAFETY: `getrusage` returned 0 and initialized `usage`.
        let usage = unsafe { usage.assume_init() };
        return usage.ru_maxrss as f64 / (1024.0 * 1024.0);
    }
    0.0
}

#[cfg(not(target_os = "macos"))]
fn current_rss_mb() -> f64 {
    0.0
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn validate_record_args_rejects_invalid_sample_rates_and_durations() {
        assert!(validate_record_args(0, None).is_err());
        assert!(validate_record_args(7_999, None).is_err());
        assert!(validate_record_args(384_001, None).is_err());
        assert!(validate_record_args(1_073_741_824, None).is_err());

        assert!(validate_record_args(48_000, Some(f64::NAN)).is_err());
        assert!(validate_record_args(48_000, Some(f64::INFINITY)).is_err());
        assert!(validate_record_args(48_000, Some(0.0)).is_err());
        assert!(validate_record_args(48_000, Some(-1.0)).is_err());
        assert!(validate_record_args(48_000, Some(1e30)).is_err());
        assert!(validate_record_args(48_000, Some(1.5e19)).is_err());
    }

    #[test]
    fn validate_record_args_accepts_valid_inputs() {
        assert_eq!(validate_record_args(48_000, None).unwrap(), None);
        assert_eq!(
            validate_record_args(48_000, Some(30.0)).unwrap(),
            Some(Duration::from_secs(30))
        );
        assert_eq!(validate_record_args(8_000, None).unwrap(), None);
        assert_eq!(validate_record_args(384_000, None).unwrap(), None);
    }

    #[test]
    fn cli_parses_detect_and_record_blacklist_and_auto_detect_flags() {
        let detect_cli = Cli::try_parse_from([
            "heard-recorder",
            "detect",
            "--watch",
            "--exclude-app",
            "com.example.player",
            "--no-default-blacklist",
        ])
        .expect("detect subcommand should parse");
        match detect_cli.command {
            Commands::Detect {
                watch,
                exclude_apps,
                no_default_blacklist,
                ..
            } => {
                assert!(watch);
                assert_eq!(exclude_apps, vec!["com.example.player"]);
                assert!(no_default_blacklist);
            }
            _ => panic!("expected Detect subcommand"),
        }

        let record_cli = Cli::try_parse_from([
            "heard-recorder",
            "record",
            "-o",
            "out.wav",
            "--auto-detect",
            "--preroll-secs",
            "10",
            "--exclude-app",
            "com.spotify.client",
            "--exclude-app",
            "com.apple.Music",
            "--no-default-blacklist",
        ])
        .expect("record auto-detect flags should parse");
        match record_cli.command {
            Commands::Record {
                auto_detect,
                preroll_secs,
                exclude_apps,
                no_default_blacklist,
                ..
            } => {
                assert!(auto_detect);
                assert_eq!(preroll_secs, 10);
                assert_eq!(
                    exclude_apps,
                    vec!["com.spotify.client", "com.apple.Music"]
                );
                assert!(no_default_blacklist);
            }
            _ => panic!("expected Record subcommand"),
        }
    }

    #[test]
    fn cli_parses_drift_compensation_default_and_explicit_booleans() {
        let default_cli = Cli::try_parse_from(["heard-recorder", "record", "-o", "out.wav"])
            .expect("default args should parse");
        match default_cli.command {
            Commands::Record {
                drift_compensation, ..
            } => assert!(!drift_compensation),
            _ => panic!("expected Record subcommand"),
        }

        let true_cli = Cli::try_parse_from([
            "heard-recorder",
            "record",
            "-o",
            "out.wav",
            "--drift-compensation",
            "true",
        ])
        .expect("--drift-compensation true should parse");
        match true_cli.command {
            Commands::Record {
                drift_compensation, ..
            } => assert!(drift_compensation),
            _ => panic!("expected Record subcommand"),
        }

        let false_cli = Cli::try_parse_from([
            "heard-recorder",
            "record",
            "-o",
            "out.wav",
            "--drift-compensation",
            "false",
        ])
        .expect("--drift-compensation false should parse");
        match false_cli.command {
            Commands::Record {
                drift_compensation, ..
            } => assert!(!drift_compensation),
            _ => panic!("expected Record subcommand"),
        }
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn rejected_discontinuity_keeps_empirical_rate_instead_of_lying_nominal() {
        use capture::macos_tap::{EmpiricalSampleRateEstimator, TimestampSnapshot};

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
        // AirPods 4 starts at 48k A2DP (output=48k, agg=48k), then switches to HFP (output=24k, agg=48k)
        // before EmpiricalSampleRateEstimator locks. Stream fallback must stay 48k.
        let mut stream_fallback = 48_000u32;
        stream_fallback = update_stream_fallback_rate(stream_fallback, Some(48_000));
        assert_eq!(stream_fallback, 48_000);
        assert_eq!(choose_effective_rate(stream_fallback, None).round() as u32, 48_000);

        // If aggregate/tap itself actually moves to 24k, stream fallback follows it.
        stream_fallback = update_stream_fallback_rate(stream_fallback, Some(24_000));
        assert_eq!(stream_fallback, 24_000);
        assert_eq!(choose_effective_rate(stream_fallback, None).round() as u32, 24_000);

        // Missing or zero probe retains previous stream fallback cleanly.
        assert_eq!(update_stream_fallback_rate(48_000, None), 48_000);
        assert_eq!(update_stream_fallback_rate(48_000, Some(0)), 48_000);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn exclusion_sync_retries_on_failure_with_backoff_until_applied() {
        let t0 = Instant::now();
        let mut sync = ExclusionSyncState::new_applied(vec![99]);
        assert!(!sync.should_attempt(t0));

        // Spotify (21) arrives -> immediate attempt scheduled.
        sync.set_desired(vec![21, 99], t0);
        assert!(sync.should_attempt(t0));
        assert_eq!(sync.desired(), &[21, 99]);

        // First hot-update attempt fails -> retries after 500 ms backoff.
        let d1 = sync.mark_failed(t0);
        assert_eq!(d1, Duration::from_millis(500));
        assert!(!sync.should_attempt(t0 + Duration::from_millis(499)));
        assert!(sync.should_attempt(t0 + Duration::from_millis(500)));

        // Second failure backs off to 1000 ms.
        let d2 = sync.mark_failed(t0 + Duration::from_millis(500));
        assert_eq!(d2, Duration::from_secs(1));
        assert!(!sync.should_attempt(t0 + Duration::from_millis(1_499)));
        assert!(sync.should_attempt(t0 + Duration::from_millis(1_500)));

        // Succeeds on retry -> stops retrying.
        sync.mark_applied();
        assert!(!sync.should_attempt(t0 + Duration::from_secs(10)));
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn detect_watch_formatted_output_deduplicates_identical_grace_ticks() {
        use detect::rules::{MeetingAppId, MeetingDetectionState, MeetingEvaluation};

        let blacklist = BlacklistConfig::default();
        let eval_60ms = MeetingEvaluation {
            state: MeetingDetectionState::EndingGrace {
                app_id: MeetingAppId::Zoom,
                bundle_id: "us.zoom.xos".to_owned(),
                app_name: "zoom.us".to_owned(),
                silent_for: Duration::from_millis(60),
            },
            event: None,
            candidates: Vec::new(),
        };
        let eval_110ms = MeetingEvaluation {
            state: MeetingDetectionState::EndingGrace {
                app_id: MeetingAppId::Zoom,
                bundle_id: "us.zoom.xos".to_owned(),
                app_name: "zoom.us".to_owned(),
                silent_for: Duration::from_millis(110),
            },
            event: None,
            candidates: Vec::new(),
        };
        let eval_160ms = MeetingEvaluation {
            state: MeetingDetectionState::EndingGrace {
                app_id: MeetingAppId::Zoom,
                bundle_id: "us.zoom.xos".to_owned(),
                app_name: "zoom.us".to_owned(),
                silent_for: Duration::from_millis(160),
            },
            event: None,
            candidates: Vec::new(),
        };

        let block_60 = format_detection_snapshot(&[], &blacklist, &eval_60ms, false);
        let block_110 = format_detection_snapshot(&[], &blacklist, &eval_110ms, false);
        let block_160 = format_detection_snapshot(&[], &blacklist, &eval_160ms, false);

        assert_eq!(
            block_60, block_110,
            "grace ticks rounding to the same 0.1s display must produce identical blocks"
        );
        assert_ne!(block_110, block_160);
    }
}
