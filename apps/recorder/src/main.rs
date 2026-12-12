use anyhow::{Context, Result};
use clap::Parser;
use heard_recorder::capture::mic;
use heard_recorder::capture::watchdog::WatchdogConfig;
#[cfg(target_os = "macos")]
use heard_recorder::capture::{self, create_ring_buffer};
use heard_recorder::chunker::{self, DEFAULT_CHUNK_SECS};
#[cfg(target_os = "macos")]
use heard_recorder::chunker::{
    ChunkedSessionConfig, RiffCapacityLimitError, StagedSessionForSeal, recover_incomplete_sessions,
};
use heard_recorder::cli::{
    self, AudioCodec, Cli, Commands, DaemonCliOverrides, DaemonRuntimeConfig, RecorderConfig,
    ResolvedRuntimeArgs,
};
#[cfg(target_os = "macos")]
use heard_recorder::cli::{ConfigDirLock, ControlRequest, ControlResponse, RecorderStatus};
#[cfg(target_os = "macos")]
use heard_recorder::current_rss_mb;
use heard_recorder::detect;
#[cfg(target_os = "macos")]
use heard_recorder::detect::DEFAULT_HAL_DEBOUNCE;
use heard_recorder::detect::rules::{BlacklistConfig, DetectorConfig};
use heard_recorder::meta;
#[cfg(target_os = "macos")]
use heard_recorder::mixer::{self, AudioMixerHandle, MixerConfig};
use heard_recorder::outbox::Outbox;
use heard_recorder::state::RecorderState;
#[cfg(target_os = "macos")]
use heard_recorder::state::StateMachine;
use heard_recorder::uploader::{self, Uploader, UploaderConfig};
use std::path::PathBuf;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
#[cfg(target_os = "macos")]
use std::sync::atomic::AtomicUsize;
use std::sync::mpsc;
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
#[cfg(any(target_os = "macos", target_os = "windows"))]
const DAEMON_UPLOAD_POLL_INTERVAL: Duration = Duration::from_secs(5);

struct DetectOptions {
    watch: bool,
    debounce: Duration,
    blacklist: BlacklistConfig,
    detector_config: DetectorConfig,
}

enum RecordMode {
    SingleFile(PathBuf),
    Chunked {
        data_dir: PathBuf,
        chunk_secs: u32,
        audio_codec: AudioCodec,
        title_hint: Option<String>,
        tags: Vec<String>,
        server_url: Option<String>,
        auth_token: Option<String>,
        retain_uploaded: bool,
    },
}

struct RecordOptions {
    mode: RecordMode,
    duration: Option<Duration>,
    sample_rate: u32,
    #[cfg_attr(target_os = "windows", allow(dead_code))]
    drift_compensation: bool,
    watchdog_config: WatchdogConfig,
    blacklist: BlacklistConfig,
    auto_detect: bool,
    preroll_secs: u32,
    detector_config: DetectorConfig,
}

struct DaemonStartupArgs {
    data_dir: PathBuf,
    server_url: Option<String>,
    auth_token: Option<String>,
    sample_rate: u32,
    drift_compensation: bool,
    watchdog_config: WatchdogConfig,
    extra_exclude_apps: Vec<String>,
    no_default_blacklist: bool,
    overrides: DaemonCliOverrides,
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

fn format_sealed_session_output(
    sealed: &chunker::SealedSession,
    post_flush_report: Option<&uploader::FlushReport>,
) -> Vec<String> {
    let upload_dest = post_flush_report
        .and_then(|r| r.uploaded_destinations.get(&sealed.session_client_id));
    let audio_file_name = sealed
        .audio_path
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or("audio.wav");
    let mut lines = match upload_dest {
        Some(Some(uploaded_dir)) => vec![
            format!("output: {}", uploaded_dir.join(audio_file_name).display()),
            format!("meta_path: {}", uploaded_dir.join("meta.json").display()),
            format!("uploaded_dir: {}", uploaded_dir.display()),
            "upload_disposition: retained".to_owned(),
        ],
        Some(None) => vec![
            "output: cleaned_up".to_owned(),
            "meta_path: cleaned_up".to_owned(),
            "upload_disposition: cleaned_up".to_owned(),
        ],
        None => vec![
            format!("output: {}", sealed.audio_path.display()),
            format!("meta_path: {}", sealed.meta_path.display()),
            format!("outbox_dir: {}", sealed.outbox_dir.display()),
        ],
    };
    lines.push(format!("session_client_id: {}", sealed.session_client_id));
    lines.push(format!("sha256: {}", sealed.meta.sha256));
    lines.push(format!("chunks_merged: {}", sealed.chunks_merged));
    lines.push(format!("sealed_frames: {}", sealed.frames_written));
    lines
}

fn validate_single_file_record_output(
    path: &std::path::Path,
    audio_codec: Option<AudioCodec>,
) -> Result<()> {
    if audio_codec == Some(AudioCodec::OggOpus) {
        anyhow::bail!(
            "cannot combine -o/--output (single-file WAV mode) with --audio-codec ogg_opus; omit -o to record Ogg Opus in chunked outbox mode"
        );
    }
    if let Some(ext) = path.extension().and_then(|e| e.to_str())
        && !ext.eq_ignore_ascii_case("wav")
    {
        anyhow::bail!(
            "-o/--output writes WAV only (got extension '.{ext}'); use a .wav path or omit -o with --audio-codec ogg_opus for chunked Ogg Opus recording"
        );
    }
    Ok(())
}

fn resolve_effective_data_dir_override(
    global_data_dir: Option<PathBuf>,
    command: &Commands,
) -> Option<PathBuf> {
    if let Commands::Record {
        outbox_dir: Some(dir),
        ..
    } = command
    {
        return Some(dir.clone());
    }
    global_data_dir
}

fn main() -> Result<()> {
    let cli = Cli::parse();
    if matches!(cli.command, Commands::Devices) {
        return cmd_devices();
    }
    if let Commands::Config { action } = cli.command {
        let data_dir = cli.data_dir.unwrap_or_else(meta::default_data_dir);
        return cli::cmd_config(&data_dir, action, cli.server_url, cli.auth_token, cli.json);
    }
    if let Commands::Daemon {
        chunk_secs,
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
        retain_uploaded,
        audio_codec,
    } = cli.command
    {
        let _ = validate_record_args(sample_rate, None)?;
        let watchdog_config = WatchdogConfig {
            stall_timeout: validate_positive_duration("stall_timeout_secs", stall_timeout_secs)?,
            zero_timeout: validate_positive_duration("zero_timeout_secs", zero_timeout_secs)?,
            debounce_duration: validate_positive_duration("debounce_secs", debounce_secs)?,
            ..WatchdogConfig::default()
        };
        let data_dir = cli.data_dir.unwrap_or_else(meta::default_data_dir);
        return cmd_daemon_platform(DaemonStartupArgs {
            data_dir,
            server_url: cli.server_url,
            auth_token: cli.auth_token,
            sample_rate,
            drift_compensation,
            watchdog_config,
            extra_exclude_apps: exclude_apps,
            no_default_blacklist,
            overrides: DaemonCliOverrides {
                chunk_secs,
                auto_detect,
                preroll_secs,
                end_grace_secs,
                retain_uploaded,
                audio_codec,
            },
        });
    }

    let effective_data_dir = resolve_effective_data_dir_override(cli.data_dir, &cli.command);
    let runtime = ResolvedRuntimeArgs::from_cli(
        effective_data_dir,
        cli.server_url,
        cli.auth_token,
        cli.json,
    )?;

    match cli.command {
        Commands::Devices | Commands::Config { .. } | Commands::Daemon { .. } => {
            unreachable!("handled before runtime config load")
        }
        Commands::Detect {
            watch,
            debounce_ms,
            exclude_apps,
            no_default_blacklist,
            end_grace_secs,
        } => {
            let end_grace_period = validate_positive_duration("end_grace_secs", end_grace_secs)?;
            let blacklist = runtime
                .persisted_config
                .to_blacklist_config(&exclude_apps, no_default_blacklist);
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
            chunk_secs,
            outbox_dir,
            title_hint,
            tags,
            retain_uploaded,
            audio_codec,
        } => {
            if output.is_some() && (chunk_secs.is_some() || outbox_dir.is_some()) {
                anyhow::bail!(
                    "cannot combine -o/--output (single-file mode) with --chunk-secs or --outbox-dir (chunked outbox mode)"
                );
            }
            if let Some(ref path) = output {
                validate_single_file_record_output(path, audio_codec)?;
            }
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
            let blacklist = runtime
                .persisted_config
                .to_blacklist_config(&exclude_apps, no_default_blacklist);
            let detector_config = DetectorConfig {
                end_grace_period,
                ..DetectorConfig::default()
            };

            let mode = match output {
                Some(path) => RecordMode::SingleFile(path),
                None => {
                    let secs = chunk_secs.unwrap_or(DEFAULT_CHUNK_SECS);
                    if secs == 0 {
                        anyhow::bail!("chunk_secs must be >= 1");
                    }
                    RecordMode::Chunked {
                        data_dir: runtime.data_dir,
                        chunk_secs: secs,
                        audio_codec: audio_codec.unwrap_or(runtime.persisted_config.audio_codec),
                        title_hint,
                        tags,
                        server_url: runtime.server_url,
                        auth_token: runtime.auth_token,
                        retain_uploaded: retain_uploaded
                            || runtime.persisted_config.retain_uploaded,
                    }
                }
            };

            cmd_record_platform(RecordOptions {
                mode,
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
        Commands::Status => cli::cmd_status(&runtime),
        Commands::Start { title_hint, tags } => cli::cmd_start(&runtime, title_hint, tags),
        Commands::Stop => cli::cmd_stop(&runtime),
        Commands::Blacklist { action } => cli::cmd_blacklist(&runtime, action),
        Commands::Outbox { action } => cli::cmd_outbox(&runtime, action),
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

#[cfg(not(any(target_os = "macos", target_os = "windows")))]
fn cmd_detect_platform(_opts: DetectOptions) -> Result<()> {
    anyhow::bail!("process detection currently supports macOS >= 14.4 and Windows 10 22H2+ / 11 only")
}

#[cfg(not(any(target_os = "macos", target_os = "windows")))]
fn cmd_daemon_platform(_startup: DaemonStartupArgs) -> Result<()> {
    anyhow::bail!("daemon capture currently supports macOS >= 14.4 and Windows 10 22H2+ / 11 only")
}

#[cfg(target_os = "macos")]
fn default_output_is_hfp() -> bool {
    capture::macos_tap::default_output_device_info()
        .map(|info| info.sample_rate > 0.0 && info.sample_rate <= HFP_NOMINAL_RATE_THRESHOLD_HZ)
        .unwrap_or(false)
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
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

#[cfg(not(any(target_os = "macos", target_os = "windows")))]
fn cmd_record_platform(_opts: RecordOptions) -> Result<()> {
    anyhow::bail!("dual-track capture currently supports macOS >= 14.4 and Windows 10 22H2+ / 11 only")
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

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn log_recovery_report(report: &chunker::RecoveryReport) {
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
fn cmd_record_platform(opts: RecordOptions) -> Result<()> {
    use capture::TrackMetrics;
    use capture::macos_tap::{
        EmpiricalSampleRateEstimator, MacosTapCapture, TapConfig, TapTelemetry,
    };
    use capture::watchdog::{TapWatchdog, WatchdogEvent, WatchdogSample};
    use detect::macos_procs::MacosAudioProcessWatcher;
    use detect::rules::{MeetingDetector, MeetingEvent};

    if let RecordMode::Chunked { ref data_dir, .. } = opts.mode {
        let recovery = recover_incomplete_sessions(data_dir)?;
        log_recovery_report(&recovery);
    }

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
        match &opts.mode {
            RecordMode::SingleFile(path) => AudioMixerHandle::spawn(
                path.clone(),
                mixer_config,
                mic_rx,
                sys_rx,
                Arc::clone(&capture_armed),
            )?,
            RecordMode::Chunked {
                data_dir,
                chunk_secs,
                audio_codec,
                title_hint,
                tags,
                ..
            } => {
                let mut cfg = ChunkedSessionConfig::new(
                    data_dir.clone(),
                    "unknown",
                    opts.sample_rate,
                    *chunk_secs,
                );
                cfg.audio_codec = *audio_codec;
                cfg.title_hint = title_hint.clone();
                cfg.tags = tags.clone();
                AudioMixerHandle::spawn_chunked(
                    cfg,
                    mixer_config,
                    mic_rx,
                    sys_rx,
                    Arc::clone(&capture_armed),
                )?
            }
        }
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

    let output_label = match &opts.mode {
        RecordMode::SingleFile(p) => p.display().to_string(),
        RecordMode::Chunked {
            data_dir,
            chunk_secs,
            ..
        } => format!("chunked({}s -> {})", chunk_secs, data_dir.display()),
    };

    eprintln!(
        "recorder started: state={} auto_detect={} output={} target_rate={}Hz mic={:?} ({}Hz, {}ch) tap_output_uid={:?} tap_uid={} (nominal={}Hz, stream_init={}Hz, {}ch) excluded_objs={:?} drift_compensation={}",
        state_machine.state(),
        opts.auto_detect,
        output_label,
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
                        let promoted = match &opts.mode {
                            RecordMode::SingleFile(path) => mixer_handle
                                .promote_to_recording_cancellable(
                                    path.clone(),
                                    Arc::clone(&stop_requested),
                                )?,
                            RecordMode::Chunked {
                                data_dir,
                                chunk_secs,
                                audio_codec,
                                title_hint,
                                tags,
                                ..
                            } => {
                                let mut cfg = ChunkedSessionConfig::new(
                                    data_dir.clone(),
                                    app_id.as_str(),
                                    opts.sample_rate,
                                    *chunk_secs,
                                );
                                cfg.audio_codec = *audio_codec;
                                cfg.title_hint = title_hint.clone();
                                cfg.tags = tags.clone();
                                mixer_handle.promote_to_chunked_cancellable(
                                    cfg,
                                    Arc::clone(&stop_requested),
                                )?
                            }
                        };
                        match promoted {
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

    let mixer_stats = match mixer_handle.stop_and_join() {
        Ok(stats) => stats,
        Err(err) => {
            if stopped_in_standby {
                let _ = state_machine.exit_standby();
            } else {
                let _ = state_machine.finish_sealing();
            }
            if err.downcast_ref::<RiffCapacityLimitError>().is_some()
                && let RecordMode::Chunked {
                    ref data_dir,
                    server_url: Some(ref server_url),
                    ref auth_token,
                    retain_uploaded,
                    ..
                } = opts.mode
            {
                eprintln!(
                    "recorder: WAV 4 GiB RIFF size limit reached; accumulated chunks were sealed to outbox"
                );
                let mut up_cfg =
                    UploaderConfig::new(server_url.clone(), auth_token.clone().unwrap_or_default());
                up_cfg.retain_uploaded = retain_uploaded;
                if let Ok(uploader) = Uploader::new(up_cfg) {
                    let outbox = Outbox::new(data_dir.clone());
                    let _ = uploader.flush_outbox(&outbox, false);
                }
            }
            return Err(err);
        }
    };
    if stopped_in_standby {
        state_machine.exit_standby()?;
    } else {
        state_machine.finish_sealing()?;
    }

    let mut post_flush_report: Option<uploader::FlushReport> = None;
    if let RecordMode::Chunked {
        ref data_dir,
        server_url: Some(ref server_url),
        ref auth_token,
        retain_uploaded,
        ..
    } = opts.mode
    {
        let mut up_cfg = UploaderConfig::new(server_url.clone(), auth_token.clone().unwrap_or_default());
        up_cfg.retain_uploaded = retain_uploaded;
        match Uploader::new(up_cfg) {
            Ok(uploader) => {
                let outbox = Outbox::new(data_dir.clone());
                match uploader.flush_outbox(&outbox, false) {
                    Ok(flush) => {
                        println!("outbox_uploaded: {}", flush.uploaded);
                        println!("outbox_remaining_pending: {}", flush.remaining_pending);
                        post_flush_report = Some(flush);
                    }
                    Err(err) => {
                        eprintln!("uploader: warning: post-record outbox flush failed: {err:#}");
                    }
                }
            }
            Err(err) => {
                eprintln!("uploader: warning: invalid uploader config: {err:#}");
            }
        }
    }

    let mic_snap = mic_metrics.snapshot();
    let tap_snap = tap_metrics.snapshot();
    let rss_mb = current_rss_mb();

    let wav_duration_sec = mixer_stats.frames_written as f64 / f64::from(opts.sample_rate);

    println!("state: {}", state_machine.state());
    println!("wav_created: {}", mixer_stats.wav_created);
    if let Some(ref sealed) = mixer_stats.sealed_session {
        for line in format_sealed_session_output(sealed, post_flush_report.as_ref()) {
            println!("{line}");
        }
    } else {
        println!("output: {output_label}");
    }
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

#[cfg(target_os = "macos")]
struct ActiveDaemonCapture {
    mic_capture: mic::MicCapture,
    tap_capture: Option<capture::macos_tap::MacosTapCapture>,
    pending_rebuild: Option<PendingRebuild>,
    mixer_handle: AudioMixerHandle,
    capture_armed: Arc<AtomicBool>,
    tap_config: capture::macos_tap::TapConfig,
    tap_metrics: Arc<capture::TrackMetrics>,
    tap_telemetry: Arc<capture::macos_tap::TapTelemetry>,
    mic_metrics: Arc<capture::TrackMetrics>,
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
        use capture::TrackMetrics;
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
            let event = self.watchdog.poll(WatchdogSample {
                now,
                tap_callbacks: tap_snap.callbacks,
                tap_nonzero_samples: tap_snap.nonzero_samples,
                mic_peak: mic_levels.peak,
                mic_rms: mic_levels.rms,
                nominal_rate_hz: polled_nominal,
            });

            if let Some(WatchdogEvent::RebuildRequested { reason }) = event {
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
struct SealingHandle {
    tx: Option<mpsc::Sender<StagedSessionForSeal>>,
    pending_count: Arc<AtomicUsize>,
    handle: Option<thread::JoinHandle<()>>,
}

#[cfg(target_os = "macos")]
impl SealingHandle {
    fn spawn(uploader_tx: mpsc::Sender<UploaderCommand>) -> Result<Self> {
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

    fn enqueue(&self, staged: StagedSessionForSeal) -> Result<bool> {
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

    #[cfg(test)]
    fn pending_count(&self) -> usize {
        self.pending_count.load(Ordering::Acquire)
    }

    fn shutdown_and_join(mut self) {
        self.tx.take();
        if let Some(handle) = self.handle.take() {
            let _ = handle.join();
        }
    }
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
enum UploaderCommand {
    Reconfigure {
        uploader: Option<Uploader>,
        generation: u64,
    },
    Trigger,
    Shutdown,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
struct UploaderHandle {
    tx: mpsc::Sender<UploaderCommand>,
    generation: Arc<AtomicU64>,
    reconfig_abort: Arc<AtomicBool>,
    shutdown: Arc<AtomicBool>,
    active: bool,
    handle: Option<thread::JoinHandle<()>>,
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
impl UploaderHandle {
    fn spawn(data_dir: PathBuf, initial_uploader: Option<Uploader>) -> Result<Self> {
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

    fn is_active(&self) -> bool {
        self.active
    }

    fn trigger(&self) {
        if self.active {
            let _ = self.tx.send(UploaderCommand::Trigger);
        }
    }

    #[cfg(target_os = "macos")]
    fn trigger_sender(&self) -> mpsc::Sender<UploaderCommand> {
        self.tx.clone()
    }

    fn reconfigure(&mut self, uploader: Option<Uploader>) -> Result<()> {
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

    fn shutdown_and_join(mut self) {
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
fn should_evaluate_meeting_detector(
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
fn maybe_start_standby_capture(
    opts: &DaemonOptions,
    blacklist: &BlacklistConfig,
    snapshots: &[detect::AudioProcessSnapshot],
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
struct DaemonControlState<'a> {
    opts: &'a mut DaemonOptions,
    outbox: &'a Outbox,
    blacklist: &'a mut BlacklistConfig,
    uploader: &'a mut UploaderHandle,
    sealer: &'a SealingHandle,
    process_watcher: &'a detect::macos_procs::MacosAudioProcessWatcher,
    meeting_detector: &'a mut detect::rules::MeetingDetector,
    state_machine: &'a mut StateMachine,
    active_capture: &'a mut Option<ActiveDaemonCapture>,
    stop_requested: &'a Arc<AtomicBool>,
}

#[cfg(target_os = "macos")]
fn handle_daemon_control_request(
    req: ControlRequest,
    ctx: &mut DaemonControlState<'_>,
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
                Err(err) => ControlResponse::err(format!("failed to start capture: {err:#}")),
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

            let should_reconfigure_uploader = prepared.effects.uploader_changed
                || (!ctx.uploader.is_active() && prepared.next_effective.server_url.is_some());
            let next_uploader = if should_reconfigure_uploader {
                match build_uploader_for_config(&prepared.next_effective) {
                    Ok(up) => Some(up),
                    Err(err) => {
                        return ControlResponse::err(format!(
                            "failed to initialize uploader for updated config: {err:#}"
                        ));
                    }
                }
            } else {
                None
            };

            let effects = match ctx
                .opts
                .runtime_cfg
                .commit_live_patch(&ctx.opts.data_dir, prepared)
            {
                Ok(effects) => effects,
                Err(err) => {
                    return ControlResponse::err(format!("failed to persist config.json: {err:#}"));
                }
            };

            if let Some(up) = next_uploader
                && let Err(err) = ctx.uploader.reconfigure(up)
            {
                return ControlResponse::err(format!(
                    "config saved, but failed to reconfigure background uploader: {err:#}"
                ));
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
                        if let Err(err) = maybe_start_standby_capture(
                            ctx.opts,
                            ctx.blacklist,
                            ctx.process_watcher.latest_snapshots(),
                            ctx.state_machine,
                            ctx.active_capture,
                        ) {
                            return ControlResponse {
                                ok: false,
                                error: Some(format!(
                                    "config saved, but failed to restart standby pre-roll capture: {err:#}"
                                )),
                                status: None,
                                blacklist: None,
                                config: Some(snapshot),
                                session_client_id: None,
                                message: None,
                            };
                        }
                    }
                    RecorderState::Idle => {
                        if let Err(err) = maybe_start_standby_capture(
                            ctx.opts,
                            ctx.blacklist,
                            ctx.process_watcher.latest_snapshots(),
                            ctx.state_machine,
                            ctx.active_capture,
                        ) {
                            return ControlResponse {
                                ok: false,
                                error: Some(format!(
                                    "config saved, but failed to start standby pre-roll capture: {err:#}"
                                )),
                                status: None,
                                blacklist: None,
                                config: Some(snapshot),
                                session_client_id: None,
                                message: None,
                            };
                        }
                    }
                    RecorderState::Recording
                    | RecorderState::RecoveringTap
                    | RecorderState::Sealing => {}
                }
            }

            ControlResponse {
                ok: true,
                error: None,
                status: None,
                blacklist: None,
                config: Some(snapshot),
                session_client_id: None,
                message: Some("config updated".to_owned()),
            }
        }
    }
}

#[cfg(target_os = "macos")]
fn cmd_daemon_platform(startup: DaemonStartupArgs) -> Result<()> {
    use cli::ControlServer;
    use detect::macos_procs::MacosAudioProcessWatcher;
    use detect::rules::{MeetingDetector, MeetingEvent};

    let recovery = recover_incomplete_sessions(&startup.data_dir)?;
    log_recovery_report(&recovery);

    let stop_requested = Arc::new(AtomicBool::new(false));
    let stop_signal = Arc::clone(&stop_requested);
    ctrlc::set_handler(move || {
        stop_signal.store(true, Ordering::SeqCst);
    })
    .context("failed to register SIGINT/SIGTERM handler")?;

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
    let mut opts = DaemonOptions {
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
    let mut blacklist = opts
        .runtime_cfg
        .persisted
        .to_blacklist_config(&opts.extra_exclude_apps, opts.no_default_blacklist);

    let initial_uploader = build_uploader_for_config(&opts.runtime_cfg.effective)?;
    let mut uploader = UploaderHandle::spawn(opts.data_dir.clone(), initial_uploader)?;
    let sealer = SealingHandle::spawn(uploader.trigger_sender())?;
    if !recovery.recovered.is_empty() {
        uploader.trigger();
    }

    let mut process_watcher = MacosAudioProcessWatcher::start(DEFAULT_HAL_DEBOUNCE)
        .context("failed to start CoreAudio process watcher")?;
    let mut meeting_detector = MeetingDetector::new(opts.detector_config);
    let mut state_machine = StateMachine::new();
    let mut active_capture: Option<ActiveDaemonCapture> = None;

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

        match process_watcher.poll_changes(now) {
            Ok(Some(snapshots)) => {
                if let Some(ref mut cap) = active_capture {
                    let next_excluded = blacklist.excluded_audio_object_ids(snapshots);
                    cap.set_desired_exclusions(next_excluded, now);
                }
            }
            Ok(None) => {}
            Err(err) => {
                eprintln!("daemon: warning: failed to refresh audio processes: {err:#}");
            }
        }

        control_server.poll_once(|req| {
            let mut ctx = DaemonControlState {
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
            };
            handle_daemon_control_request(req, &mut ctx)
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
                                eprintln!(
                                    "daemon: auto-detect started recording (app={app_id}, session={sid})"
                                );
                            }
                            Err(err) => {
                                eprintln!(
                                    "daemon: failed to start auto-detected recording: {err:#}"
                                );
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
                }
            } else if let Err(err) = cap.tick(now, &mut state_machine, &stop_requested) {
                eprintln!("daemon: capture tick warning: {err:#}");
            }
        }

        let tick_deadline = Instant::now() + Duration::from_millis(25);
        while !stop_requested.load(Ordering::Acquire) {
            let remaining = tick_deadline.saturating_duration_since(Instant::now());
            if remaining.is_zero() {
                break;
            }
            let _ = control_server.poll_wait_cancellable(remaining, &stop_requested, |req| {
                let mut ctx = DaemonControlState {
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
                };
                handle_daemon_control_request(req, &mut ctx)
            });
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

    eprintln!("daemon stopped cleanly");
    Ok(())
}

#[cfg(target_os = "windows")]
mod windows_platform {
    use super::{
        DaemonOptions, DaemonStartupArgs, DetectOptions, RecordMode, RecordOptions,
        RING_BUFFER_CAPACITY, UploaderHandle, build_uploader_for_config, format_db,
        format_detection_snapshot, format_sealed_session_output, log_recovery_report,
        should_evaluate_meeting_detector, validate_positive_duration,
    };
    use anyhow::{Context, Result};
    use heard_recorder::capture::windows_fallback::{
        EXTREME_CONFLICT_WARNING_GUIDANCE, FallbackConfig, FallbackDecision, FallbackObservation,
        WindowsLoopbackFallbackMachine, WindowsLoopbackMode, select_process_loopback_excluded_pid,
    };
    use heard_recorder::capture::windows_wasapi::{
        WindowsLoopbackCapture, WindowsLoopbackConfig, WindowsMicCapture,
    };
    use heard_recorder::capture::{TrackMetrics, create_ring_buffer};
    use heard_recorder::chunker::{
        ChunkedSessionConfig, RiffCapacityLimitError, recover_incomplete_sessions,
    };
    use heard_recorder::cli::{
        self, ConfigDirLock, ControlRequest, ControlResponse, ControlServer, DaemonRuntimeConfig,
        RecorderConfig, RecorderStatus, ResolvedRuntimeArgs,
    };
    use heard_recorder::current_rss_mb;
    use heard_recorder::detect::DEFAULT_HAL_DEBOUNCE;
    use heard_recorder::detect::rules::{BlacklistConfig, DetectorConfig, MeetingDetector, MeetingEvent};
    use heard_recorder::detect::windows_procs::{
        WindowsAudioProcessWatcher, WindowsAudioSessionSummary, enumerate_windows_audio_sessions,
    };
    use heard_recorder::mixer::{self, AudioMixerHandle, MixerConfig};
    use heard_recorder::outbox::Outbox;
    use heard_recorder::state::{RecorderState, StateMachine};
    use heard_recorder::uploader::{self, Uploader, UploaderConfig};
    use std::path::PathBuf;
    use std::sync::Arc;
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::thread;
    use std::time::{Duration, Instant};

    pub(super) fn cmd_detect_platform(opts: DetectOptions) -> Result<()> {
        let mut detector = MeetingDetector::new(opts.detector_config);
        if !opts.watch {
            let summary = enumerate_windows_audio_sessions()?;
            let eval = detector.evaluate(
                Instant::now(),
                &summary.snapshots,
                summary.bluetooth_hfp_active,
            );
            println!(
                "windows_communications_app_active: {}",
                summary.communications_app_active
            );
            println!(
                "windows_recommended_loopback_mode: {}",
                if summary.communications_app_active {
                    WindowsLoopbackMode::DeviceLoopback
                } else {
                    WindowsLoopbackMode::ProcessLoopback
                }
            );
            println!(
                "windows_render_endpoint_peak: {:.4}",
                summary.render_endpoint_peak
            );
            print!(
                "{}",
                format_detection_snapshot(
                    &summary.snapshots,
                    &opts.blacklist,
                    &eval,
                    summary.bluetooth_hfp_active,
                )
            );
            return Ok(());
        }

        let stop_requested = Arc::new(AtomicBool::new(false));
        let stop_signal = Arc::clone(&stop_requested);
        ctrlc::set_handler(move || {
            stop_signal.store(true, Ordering::SeqCst);
        })
        .context("failed to register Ctrl-C/termination handler")?;

        let mut watcher = WindowsAudioProcessWatcher::start(opts.debounce)?;
        let initial = watcher.latest_summary().clone();
        let initial_eval = detector.evaluate(
            Instant::now(),
            &initial.snapshots,
            initial.bluetooth_hfp_active,
        );
        let mut last_rendered = format_detection_snapshot(
            &initial.snapshots,
            &opts.blacklist,
            &initial_eval,
            initial.bluetooth_hfp_active,
        );
        print!("{last_rendered}");

        while !stop_requested.load(Ordering::Acquire) {
            let now = Instant::now();
            if let Err(err) = watcher.poll_changes(now) {
                eprintln!("detect: warning: failed to refresh Windows audio sessions: {err:#}");
            }
            let summary = watcher.latest_summary();
            let eval = detector.evaluate(now, &summary.snapshots, summary.bluetooth_hfp_active);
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
            let rendered = format_detection_snapshot(
                &summary.snapshots,
                &opts.blacklist,
                &eval,
                summary.bluetooth_hfp_active,
            );
            if rendered != last_rendered {
                print!("{rendered}");
                last_rendered = rendered;
            }
            thread::sleep(Duration::from_millis(50));
        }

        Ok(())
    }

    enum WindowsMixerStart {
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

    struct ActiveWindowsCapture {
        mic_capture: Option<WindowsMicCapture>,
        loopback_capture: Option<WindowsLoopbackCapture>,
        mixer_handle: AudioMixerHandle,
        capture_armed: Arc<AtomicBool>,
        loopback_metrics: Arc<TrackMetrics>,
        mic_metrics: Arc<TrackMetrics>,
        fallback_machine: WindowsLoopbackFallbackMachine,
        applied_excluded_pid: u32,
        applied_mic_endpoint_id: Option<String>,
        applied_render_endpoint_id: Option<String>,
        next_loopback_retry_at: Option<Instant>,
        next_mic_retry_at: Option<Instant>,
        session_client_id: Option<String>,
        active_meeting_app: Option<String>,
        manual_recording: bool,
        target_sample_rate: u32,
    }

    impl ActiveWindowsCapture {
        fn start(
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

        fn recording_duration_sec(&self) -> f64 {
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

        fn on_promote_to_recording(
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

        fn tick(
            &mut self,
            now: Instant,
            summary: &WindowsAudioSessionSummary,
            blacklist: &BlacklistConfig,
            state_machine: &mut StateMachine,
            stop_requested: &Arc<AtomicBool>,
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
                FallbackDecision::Stay => {}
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

    pub(super) fn cmd_record_platform(opts: RecordOptions) -> Result<()> {
        if let RecordMode::Chunked { ref data_dir, .. } = opts.mode {
            let recovery = recover_incomplete_sessions(data_dir)?;
            log_recovery_report(&recovery);
        }

        let stop_requested = Arc::new(AtomicBool::new(false));
        let stop_signal = Arc::clone(&stop_requested);
        ctrlc::set_handler(move || {
            stop_signal.store(true, Ordering::SeqCst);
        })
        .context("failed to register Ctrl-C/termination handler")?;

        let mut state_machine = StateMachine::new();
        if opts.auto_detect {
            state_machine.enter_standby()?;
        } else {
            state_machine.start_recording()?;
        }

        let mut process_watcher = WindowsAudioProcessWatcher::start(DEFAULT_HAL_DEBOUNCE)
            .context("failed to start Windows IAudioSessionManager2 process watcher")?;
        let mut meeting_detector = MeetingDetector::new(opts.detector_config);

        let mixer_start = if opts.auto_detect {
            WindowsMixerStart::Standby {
                preroll_secs: opts.preroll_secs,
            }
        } else {
            match &opts.mode {
                RecordMode::SingleFile(path) => WindowsMixerStart::SingleFile(path.clone()),
                RecordMode::Chunked {
                    data_dir,
                    chunk_secs,
                    audio_codec,
                    title_hint,
                    tags,
                    ..
                } => {
                    let mut cfg = ChunkedSessionConfig::new(
                        data_dir.clone(),
                        "unknown",
                        opts.sample_rate,
                        *chunk_secs,
                    );
                    cfg.audio_codec = *audio_codec;
                    cfg.title_hint = title_hint.clone();
                    cfg.tags = tags.clone();
                    WindowsMixerStart::Chunked(cfg)
                }
            }
        };

        let fallback_cfg = FallbackConfig {
            process_silence_threshold: opts.watchdog_config.zero_timeout,
            ..FallbackConfig::default()
        };

        let mut active = ActiveWindowsCapture::start(
            opts.sample_rate,
            mixer_start,
            process_watcher.latest_summary(),
            &opts.blacklist,
            fallback_cfg,
            None,
            !opts.auto_detect,
        )?;

        let started_at = Instant::now();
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

        let output_label = match &opts.mode {
            RecordMode::SingleFile(p) => p.display().to_string(),
            RecordMode::Chunked {
                data_dir,
                chunk_secs,
                ..
            } => format!("chunked({}s -> {})", chunk_secs, data_dir.display()),
        };

        let initial_mode = active.fallback_machine.mode();
        let mic_sample_rate = active
            .mic_capture
            .as_ref()
            .map(|m| m.sample_rate)
            .unwrap_or(48_000);
        let initial_sys_rate = active
            .loopback_capture
            .as_ref()
            .map(|c| c.sample_rate)
            .unwrap_or(48_000);

        let initial_blacklisted_pids = opts
            .blacklist
            .excluded_pids(process_watcher.latest_snapshots());
        eprintln!(
            "recorder started (windows): state={} auto_detect={} output={} target_rate={}Hz mic={:?} ({}Hz, {}ch) loopback_mode={} endpoint={:?} ({}Hz) excluded_target_pid={} blacklisted_pids={:?}",
            state_machine.state(),
            opts.auto_detect,
            output_label,
            opts.sample_rate,
            active
                .mic_capture
                .as_ref()
                .map(|m| m.device_name.as_str())
                .unwrap_or("<none>"),
            mic_sample_rate,
            active.mic_capture.as_ref().map(|m| m.channels).unwrap_or(0),
            initial_mode,
            active
                .loopback_capture
                .as_ref()
                .map(|c| c.endpoint_name.as_str())
                .unwrap_or("<none>"),
            initial_sys_rate,
            active.applied_excluded_pid,
            initial_blacklisted_pids,
        );

        while !stop_requested.load(Ordering::Acquire) && !active.mixer_handle.is_finished() {
            let now = Instant::now();
            if let Some(limit) = deadline
                && now >= limit
            {
                break;
            }

            if let Err(err) = process_watcher.poll_changes(now) {
                eprintln!("detect: warning: failed to refresh Windows audio sessions: {err:#}");
            }
            if stop_requested.load(Ordering::Acquire) {
                break;
            }

            let summary = process_watcher.latest_summary().clone();
            let defer_standby_eval = state_machine.state() == RecorderState::StandbyPreRoll
                && process_watcher.has_pending_change();
            if opts.auto_detect && !defer_standby_eval {
                let eval = meeting_detector.evaluate(
                    now,
                    &summary.snapshots,
                    summary.bluetooth_hfp_active,
                );
                match eval.event {
                    Some(MeetingEvent::MeetingStarted { app_id, .. }) => {
                        if state_machine.state() == RecorderState::StandbyPreRoll {
                            let promoted = match &opts.mode {
                                RecordMode::SingleFile(path) => active
                                    .mixer_handle
                                    .promote_to_recording_cancellable(
                                        path.clone(),
                                        Arc::clone(&stop_requested),
                                    )?,
                                RecordMode::Chunked {
                                    data_dir,
                                    chunk_secs,
                                    audio_codec,
                                    title_hint,
                                    tags,
                                    ..
                                } => {
                                    let mut cfg = ChunkedSessionConfig::new(
                                        data_dir.clone(),
                                        app_id.as_str(),
                                        opts.sample_rate,
                                        *chunk_secs,
                                    );
                                    cfg.audio_codec = *audio_codec;
                                    cfg.title_hint = title_hint.clone();
                                    cfg.tags = tags.clone();
                                    active.mixer_handle.promote_to_chunked_cancellable(
                                        cfg,
                                        Arc::clone(&stop_requested),
                                    )?
                                }
                            };
                            if let Some(flushed) = promoted {
                                state_machine.promote_to_recording()?;
                                active.active_meeting_app = Some(app_id.as_str().to_owned());
                                active.on_promote_to_recording(
                                    now,
                                    &summary,
                                    &opts.blacklist,
                                    &mut state_machine,
                                    &stop_requested,
                                )?;
                                eprintln!(
                                    "auto-detect: promoted standby -> recording (app={app_id}, preroll_frames={flushed})"
                                );
                                if let Some(dur) = opts.duration {
                                    deadline = Some(
                                        now.checked_add(dur)
                                            .context("duration exceeds representable timer range")?,
                                    );
                                }
                            }
                        }
                    }
                    Some(MeetingEvent::MeetingEnded { app_id, .. }) => {
                        if matches!(
                            state_machine.state(),
                            RecorderState::Recording | RecorderState::RecoveringTap
                        ) {
                            eprintln!("auto-detect: meeting ended (app={app_id}); sealing");
                            break;
                        }
                    }
                    None => {}
                }
            }

            if let Err(err) = active.tick(
                now,
                &summary,
                &opts.blacklist,
                &mut state_machine,
                &stop_requested,
            ) {
                eprintln!("wasapi: warning: loopback fallback tick error: {err:#}");
            }

            thread::sleep(Duration::from_millis(25));
        }

        let wall_secs = started_at.elapsed().as_secs_f64();
        let final_mode = active.fallback_machine.mode();
        let fallback_count = active.fallback_machine.fallback_count();
        let conflict_count = active.fallback_machine.extreme_conflict_count();
        let mic_metrics = Arc::clone(&active.mic_metrics);
        let loopback_metrics = Arc::clone(&active.loopback_metrics);

        drop(process_watcher);
        let mixer_stats = active.stop_and_seal(&mut state_machine)?;

        let mut post_flush_report: Option<uploader::FlushReport> = None;
        if let RecordMode::Chunked {
            ref data_dir,
            server_url: Some(ref server_url),
            ref auth_token,
            retain_uploaded,
            ..
        } = opts.mode
        {
            let mut up_cfg =
                UploaderConfig::new(server_url.clone(), auth_token.clone().unwrap_or_default());
            up_cfg.retain_uploaded = retain_uploaded;
            if let Ok(uploader) = Uploader::new(up_cfg) {
                let outbox = Outbox::new(data_dir.clone());
                match uploader.flush_outbox(&outbox, false) {
                    Ok(flush) => {
                        println!("outbox_uploaded: {}", flush.uploaded);
                        println!("outbox_remaining_pending: {}", flush.remaining_pending);
                        post_flush_report = Some(flush);
                    }
                    Err(err) => {
                        eprintln!("uploader: warning: post-record outbox flush failed: {err:#}");
                    }
                }
            }
        }

        let mic_snap = mic_metrics.snapshot();
        let sys_snap = loopback_metrics.snapshot();
        let rss_mb = current_rss_mb();
        let wav_duration_sec = mixer_stats.frames_written as f64 / f64::from(opts.sample_rate);

        println!("state: {}", state_machine.state());
        println!("wav_created: {}", mixer_stats.wav_created);
        if let Some(ref sealed) = mixer_stats.sealed_session {
            for line in format_sealed_session_output(sealed, post_flush_report.as_ref()) {
                println!("{line}");
            }
        } else {
            println!("output: {output_label}");
        }
        println!("target_sample_rate_hz: {}", opts.sample_rate);
        println!("mic_sample_rate_hz: {mic_sample_rate}");
        println!("sys_sample_rate_hz: {initial_sys_rate}");
        println!("windows_loopback_mode: {final_mode}");
        println!("windows_fallback_count: {fallback_count}");
        println!("windows_extreme_conflict_count: {conflict_count}");
        println!("wall_duration_sec: {wall_secs:.3}");
        println!("wav_duration_sec: {wav_duration_sec:.3}");
        println!("frames_written: {}", mixer_stats.frames_written);
        println!(
            "preroll_frames_flushed: {}",
            mixer_stats.preroll_frames_flushed
        );
        println!("mic_rms_db: {}", format_db(mixer_stats.mic_rms_db));
        println!("sys_rms_db: {}", format_db(mixer_stats.sys_rms_db));
        println!("mic_callbacks: {}", mic_snap.callbacks);
        println!("mic_dropped: {}", mic_snap.samples_dropped);
        println!("mic_nonzero_samples: {}", mic_snap.nonzero_samples);
        println!("loopback_callbacks: {}", sys_snap.callbacks);
        println!("sys_dropped: {}", sys_snap.samples_dropped);
        println!("sys_nonzero_samples: {}", sys_snap.nonzero_samples);
        println!("rss_mb: {rss_mb:.2}");

        Ok(())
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
                    Err(err) => ControlResponse::err(format!("failed to start capture: {err:#}")),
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

                let should_reconfigure_uploader = prepared.effects.uploader_changed
                    || (!ctx.uploader.is_active() && prepared.next_effective.server_url.is_some());
                let next_uploader = if should_reconfigure_uploader {
                    match build_uploader_for_config(&prepared.next_effective) {
                        Ok(up) => Some(up),
                        Err(err) => {
                            return ControlResponse::err(format!(
                                "failed to initialize uploader for updated config: {err:#}"
                            ));
                        }
                    }
                } else {
                    None
                };

                let effects = match ctx
                    .opts
                    .runtime_cfg
                    .commit_live_patch(&ctx.opts.data_dir, prepared)
                {
                    Ok(effects) => effects,
                    Err(err) => {
                        return ControlResponse::err(format!(
                            "failed to persist config.json: {err:#}"
                        ));
                    }
                };

                if let Some(up) = next_uploader
                    && let Err(err) = ctx.uploader.reconfigure(up)
                {
                    return ControlResponse::err(format!(
                        "config saved, but failed to reconfigure background uploader: {err:#}"
                    ));
                }

                if effects.blacklist_changed {
                    *ctx.blacklist = ctx.opts.runtime_cfg.persisted.to_blacklist_config(
                        &ctx.opts.extra_exclude_apps,
                        ctx.opts.no_default_blacklist,
                    );
                }

                if effects.detector_changed {
                    let dur =
                        Duration::from_secs_f64(ctx.opts.runtime_cfg.effective.end_grace_secs);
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

                ControlResponse {
                    ok: true,
                    error: None,
                    status: None,
                    blacklist: None,
                    config: Some(snapshot),
                    session_client_id: None,
                    message: Some("config updated".to_owned()),
                }
            }
        }
    }

    pub(super) fn cmd_daemon_platform(startup: DaemonStartupArgs) -> Result<()> {
        let recovery = recover_incomplete_sessions(&startup.data_dir)?;
        log_recovery_report(&recovery);

        let stop_requested = Arc::new(AtomicBool::new(false));
        let stop_signal = Arc::clone(&stop_requested);
        ctrlc::set_handler(move || {
            stop_signal.store(true, Ordering::SeqCst);
        })
        .context("failed to register Ctrl-C/termination handler")?;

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
        let mut opts = DaemonOptions {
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
        let mut blacklist = opts
            .runtime_cfg
            .persisted
            .to_blacklist_config(&opts.extra_exclude_apps, opts.no_default_blacklist);

        let initial_uploader = build_uploader_for_config(&opts.runtime_cfg.effective)?;
        let mut uploader = UploaderHandle::spawn(opts.data_dir.clone(), initial_uploader)?;
        if !recovery.recovered.is_empty() {
            uploader.trigger();
        }

        let mut process_watcher = WindowsAudioProcessWatcher::start(DEFAULT_HAL_DEBOUNCE)
            .context("failed to start Windows IAudioSessionManager2 process watcher")?;
        let mut meeting_detector = MeetingDetector::new(opts.detector_config);
        let mut state_machine = StateMachine::new();
        let mut active_capture: Option<ActiveWindowsCapture> = None;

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
            if let Err(err) = process_watcher.poll_changes(now) {
                eprintln!("daemon: warning: failed to refresh Windows audio sessions: {err:#}");
            }

            control_server.poll_once(|req| {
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
                                let _ = cap.on_promote_to_recording(
                                    now,
                                    &summary,
                                    &blacklist,
                                    &mut state_machine,
                                    &stop_requested,
                                );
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
                                    eprintln!(
                                        "daemon: auto-detect started recording (app={app_id}, session={sid})"
                                    );
                                }
                                Err(err) => {
                                    eprintln!(
                                        "daemon: failed to start auto-detected recording: {err:#}"
                                    );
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
                    }
                } else if let Err(err) = cap.tick(
                    now,
                    &summary,
                    &blacklist,
                    &mut state_machine,
                    &stop_requested,
                ) {
                    eprintln!("daemon: Windows capture tick warning: {err:#}");
                }
            }

            let tick_deadline = Instant::now() + Duration::from_millis(25);
            while !stop_requested.load(Ordering::Acquire) {
                let remaining = tick_deadline.saturating_duration_since(Instant::now());
                if remaining.is_zero() {
                    break;
                }
                let _ = control_server.poll_wait_cancellable(remaining, &stop_requested, |req| {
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

        eprintln!("daemon stopped cleanly");
        Ok(())
    }
}

#[cfg(target_os = "windows")]
fn cmd_detect_platform(opts: DetectOptions) -> Result<()> {
    windows_platform::cmd_detect_platform(opts)
}

#[cfg(target_os = "windows")]
fn cmd_record_platform(opts: RecordOptions) -> Result<()> {
    windows_platform::cmd_record_platform(opts)
}

#[cfg(target_os = "windows")]
fn cmd_daemon_platform(startup: DaemonStartupArgs) -> Result<()> {
    windows_platform::cmd_daemon_platform(startup)
}

fn format_db(val: f64) -> String {
    if val.is_finite() {
        format!("{val:.2}")
    } else {
        "-inf".to_owned()
    }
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
                output,
                auto_detect,
                preroll_secs,
                exclude_apps,
                no_default_blacklist,
                ..
            } => {
                assert_eq!(output, Some(PathBuf::from("out.wav")));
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

    #[test]
    fn record_audio_codec_flag_parses_and_rejects_non_wav_single_file_outputs() {
        let opus_cli = Cli::try_parse_from([
            "heard-recorder",
            "record",
            "--audio-codec",
            "ogg_opus",
        ])
        .expect("record --audio-codec ogg_opus should parse");
        match opus_cli.command {
            Commands::Record { audio_codec, .. } => {
                assert_eq!(audio_codec, Some(AudioCodec::OggOpus));
            }
            _ => panic!("expected Record subcommand"),
        }

        assert!(validate_single_file_record_output(std::path::Path::new("out.wav"), None).is_ok());
        assert!(
            validate_single_file_record_output(
                std::path::Path::new("out.wav"),
                Some(AudioCodec::Wav)
            )
            .is_ok()
        );
        assert!(
            validate_single_file_record_output(std::path::Path::new("meeting.ogg"), None).is_err()
        );
        assert!(
            validate_single_file_record_output(
                std::path::Path::new("out.wav"),
                Some(AudioCodec::OggOpus)
            )
            .is_err()
        );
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

    #[test]
    fn record_outbox_dir_resolves_server_token_and_config_from_target_dir_b() {
        use std::sync::atomic::AtomicU64;

        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let root = std::env::temp_dir().join(format!(
            "heard-main-outbox-dir-test-{}-{id}",
            std::process::id()
        ));
        let dir_a = root.join("dir_a");
        let dir_b = root.join("dir_b");
        std::fs::create_dir_all(&dir_a).unwrap();
        std::fs::create_dir_all(&dir_b).unwrap();

        RecorderConfig {
            server_url: Some("http://127.0.0.1:8001".to_owned()),
            auth_token: Some("tok-A".to_owned()),
            retain_uploaded: false,
            ..RecorderConfig::default()
        }
        .save(&dir_a)
        .unwrap();

        RecorderConfig {
            server_url: Some("http://127.0.0.1:8002".to_owned()),
            auth_token: Some("tok-B".to_owned()),
            retain_uploaded: true,
            ..RecorderConfig::default()
        }
        .save(&dir_b)
        .unwrap();

        let cli = Cli::try_parse_from([
            "heard-recorder",
            "--data-dir",
            dir_a.to_str().unwrap(),
            "record",
            "--outbox-dir",
            dir_b.to_str().unwrap(),
        ])
        .unwrap();

        let effective = resolve_effective_data_dir_override(cli.data_dir, &cli.command);
        let runtime =
            ResolvedRuntimeArgs::from_cli(effective, cli.server_url, cli.auth_token, cli.json)
                .unwrap();

        assert_eq!(runtime.data_dir, dir_b);
        assert_eq!(
            runtime.server_url.as_deref(),
            Some("http://127.0.0.1:8002")
        );
        assert_eq!(runtime.auth_token.as_deref(), Some("tok-B"));
        assert!(runtime.persisted_config.retain_uploaded);

        let _ = std::fs::remove_dir_all(&root);
    }

    #[test]
    fn format_sealed_session_output_reports_retained_path_or_cleaned_up_after_upload() {
        let now = meta::now_utc();
        let sid = "550e8400-e29b-41d4-a716-446655440123".to_owned();
        let meta = meta::IngestMeta::for_sealed_desktop_session(meta::SealedSessionMetaParams {
            session_client_id: sid.clone(),
            source_app: "zoom".to_owned(),
            sample_rate_hz: 48_000,
            codec: AudioCodec::Wav,
            started_at: now - time::Duration::seconds(5),
            ended_at: now,
            duration_ms: 5_000,
            sha256: "b".repeat(64),
            title_hint: None,
            tags: Vec::new(),
        })
        .unwrap();
        let sealed = chunker::SealedSession {
            session_client_id: sid.clone(),
            outbox_dir: PathBuf::from(format!("/tmp/data/outbox/{sid}")),
            audio_path: PathBuf::from(format!("/tmp/data/outbox/{sid}/audio.wav")),
            meta_path: PathBuf::from(format!("/tmp/data/outbox/{sid}/meta.json")),
            meta,
            frames_written: 240_000,
            chunks_merged: 1,
        };

        let mut flush_retained = uploader::FlushReport::default();
        flush_retained.uploaded_destinations.insert(
            sid.clone(),
            Some(PathBuf::from(format!("/tmp/data/uploaded/{sid}"))),
        );
        let retained_lines = format_sealed_session_output(&sealed, Some(&flush_retained));
        assert!(
            retained_lines
                .iter()
                .any(|l| l == &format!("output: /tmp/data/uploaded/{sid}/audio.wav"))
        );
        assert!(
            retained_lines
                .iter()
                .any(|l| l == &format!("meta_path: /tmp/data/uploaded/{sid}/meta.json"))
        );
        assert!(retained_lines.iter().any(|l| l == "upload_disposition: retained"));

        let mut flush_cleaned = uploader::FlushReport::default();
        flush_cleaned.uploaded_destinations.insert(sid.clone(), None);
        let cleaned_lines = format_sealed_session_output(&sealed, Some(&flush_cleaned));
        assert!(cleaned_lines.iter().any(|l| l == "output: cleaned_up"));
        assert!(cleaned_lines.iter().any(|l| l == "meta_path: cleaned_up"));
        assert!(cleaned_lines.iter().any(|l| l == "upload_disposition: cleaned_up"));

        let pending_lines = format_sealed_session_output(&sealed, None);
        assert!(
            pending_lines
                .iter()
                .any(|l| l == &format!("output: /tmp/data/outbox/{sid}/audio.wav"))
        );

        let mut sealed_ogg = sealed;
        sealed_ogg.audio_path = PathBuf::from(format!("/tmp/data/outbox/{sid}/audio.ogg"));
        let retained_ogg_lines = format_sealed_session_output(&sealed_ogg, Some(&flush_retained));
        assert!(
            retained_ogg_lines
                .iter()
                .any(|l| l == &format!("output: /tmp/data/uploaded/{sid}/audio.ogg"))
        );
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn uploader_handle_reconfigure_is_non_blocking_under_stalled_http_server() {
        use heard_recorder::chunker::ChunkedSessionWriter;
        use std::net::TcpListener;

        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "heard-uploader-nonblock-test-{}-{id}",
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
            "heard-main-bg-sealer-test-{}",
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
            .expect("deferred stop must return StagedSessionForSeal");
        assert!(sealer.enqueue(staged1).unwrap());
        let stop_elapsed = t_stop.elapsed();
        assert!(
            stop_elapsed < Duration::from_millis(500),
            "deferred stop + enqueue must return quickly without blocking on Opus encode (took {:?})",
            stop_elapsed
        );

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
            heard_recorder::encoder::validate_ogg_opus_file(&entry.audio_path).unwrap();
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
