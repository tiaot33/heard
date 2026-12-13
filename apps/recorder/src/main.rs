#[cfg(target_os = "macos")]
use anyhow::Context;
use anyhow::Result;
use clap::Parser;
use heard_recorder::capture::mic;
use heard_recorder::capture::watchdog::WatchdogConfig;
#[cfg(target_os = "macos")]
use heard_recorder::capture::{self, create_ring_buffer};
use heard_recorder::chunker::{self, DEFAULT_CHUNK_SECS};
#[cfg(target_os = "macos")]
use heard_recorder::chunker::{
    ChunkedSessionConfig, RiffCapacityLimitError, recover_incomplete_sessions,
};
use heard_recorder::cli::{
    self, AudioCodec, Cli, Commands, DaemonCliOverrides, ResolvedRuntimeArgs,
};
#[cfg(target_os = "macos")]
use heard_recorder::current_rss_mb;
use heard_recorder::detect;
#[cfg(target_os = "macos")]
use heard_recorder::detect::DEFAULT_HAL_DEBOUNCE;
use heard_recorder::detect::rules::{BlacklistConfig, DetectorConfig};
use heard_recorder::meta;
#[cfg(target_os = "macos")]
use heard_recorder::mixer::{AudioMixerHandle, MixerConfig};
#[cfg(target_os = "macos")]
use heard_recorder::outbox::Outbox;
#[cfg(target_os = "macos")]
use heard_recorder::runtime::{
    EFFECTIVE_RATE_UPDATE_THRESHOLD_HZ, ExclusionSyncState, HFP_NOMINAL_RATE_THRESHOLD_HZ,
    NOMINAL_RATE_POLL_INTERVAL, PendingRebuild, REBUILD_RETRY_INTERVAL, RING_BUFFER_CAPACITY,
    choose_effective_rate, default_output_is_hfp, log_recovery_report, update_stream_fallback_rate,
};
use heard_recorder::runtime::{RecorderRuntime, RuntimeStartupArgs, validate_positive_duration};
#[cfg(target_os = "macos")]
use heard_recorder::state::{RecorderState, StateMachine};
use heard_recorder::uploader;
#[cfg(target_os = "macos")]
use heard_recorder::uploader::{Uploader, UploaderConfig};
use std::path::PathBuf;
#[cfg(target_os = "macos")]
use std::sync::Arc;
#[cfg(target_os = "macos")]
use std::sync::atomic::{AtomicBool, Ordering};
#[cfg(target_os = "macos")]
use std::thread;
use std::time::Duration;
#[cfg(target_os = "macos")]
use std::time::Instant;

const MIN_SAMPLE_RATE_HZ: u32 = 8_000;
const MAX_SAMPLE_RATE_HZ: u32 = 384_000;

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
        return RecorderRuntime::run_blocking(RuntimeStartupArgs {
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
            install_signal_handler: true,
            external_stop_flag: None,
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
            let detector_config = runtime
                .persisted_config
                .to_detector_config(end_grace_period, &blacklist);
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
            let detector_config = runtime
                .persisted_config
                .to_detector_config(end_grace_period, &blacklist);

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
        Commands::Whitelist { action } => cli::cmd_whitelist(&runtime, action),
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
fn cmd_record_platform(_opts: RecordOptions) -> Result<()> {
    anyhow::bail!("dual-track capture currently supports macOS >= 14.4 and Windows 10 22H2+ / 11 only")
}

#[cfg(any(target_os = "macos", target_os = "windows"))]
fn format_detection_snapshot(
    snapshots: &[detect::AudioProcessSnapshot],
    blacklist: &BlacklistConfig,
    detector_config: &DetectorConfig,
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
        let meeting_app = match detector_config.classify_snapshot_match(snap) {
            Some(detect::rules::MeetingMatch::BuiltIn(id)) => id.as_str(),
            Some(detect::rules::MeetingMatch::Custom(_)) => "custom_whitelist",
            None => "-",
        };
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
            format_detection_snapshot(&snapshots, &opts.blacklist, detector.config(), &eval, hfp)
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
    let mut last_rendered = format_detection_snapshot(
        watcher.latest_snapshots(),
        &opts.blacklist,
        detector.config(),
        &initial_eval,
        hfp,
    );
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
        let rendered = format_detection_snapshot(
            watcher.latest_snapshots(),
            &opts.blacklist,
            detector.config(),
            &eval,
            hfp,
        );
        if rendered != last_rendered {
            print!("{rendered}");
            last_rendered = rendered;
        }
        thread::sleep(Duration::from_millis(50));
    }

    Ok(())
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
                Some(
                    ref ev @ MeetingEvent::MeetingStarted {
                        app_id,
                        ref bundle_id,
                        ref app_name,
                        score,
                    },
                ) => {
                    if state_machine.state() == RecorderState::StandbyPreRoll {
                        if stop_requested.load(Ordering::Acquire) {
                            break;
                        }
                        let app_label = ev.source_app_label();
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
                                    &app_label,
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
        let mut up_cfg =
            UploaderConfig::new(server_url.clone(), auth_token.clone().unwrap_or_default());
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

#[cfg(target_os = "windows")]
mod windows_platform {
    use super::{
        DetectOptions, RecordMode, RecordOptions, format_db, format_detection_snapshot,
        format_sealed_session_output,
    };
    use anyhow::{Context, Result};
    use heard_recorder::capture::windows_fallback::{FallbackConfig, WindowsLoopbackMode};
    use heard_recorder::chunker::{ChunkedSessionConfig, recover_incomplete_sessions};
    use heard_recorder::current_rss_mb;
    use heard_recorder::detect::DEFAULT_HAL_DEBOUNCE;
    use heard_recorder::detect::rules::{MeetingDetector, MeetingEvent};
    use heard_recorder::detect::windows_procs::{
        WindowsAudioProcessWatcher, enumerate_windows_audio_sessions,
    };
    use heard_recorder::outbox::Outbox;
    use heard_recorder::runtime::log_recovery_report;
    use heard_recorder::runtime::windows_runtime::{ActiveWindowsCapture, WindowsMixerStart};
    use heard_recorder::state::{RecorderState, StateMachine};
    use heard_recorder::uploader::{self, Uploader, UploaderConfig};
    use std::sync::Arc;
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::thread;
    use std::time::{Duration, Instant};

    pub(super) fn cmd_detect_platform(opts: DetectOptions) -> Result<()> {
        let mut detector = MeetingDetector::new(opts.detector_config);
        if !opts.watch {
            let summary = enumerate_windows_audio_sessions()?
                .resolved_for_detector(detector.config(), None);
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
                    detector.config(),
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
            detector.config(),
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
                detector.config(),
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

        let initial_summary = process_watcher
            .latest_summary()
            .resolved_for_detector(meeting_detector.config(), None);
        let mut active = ActiveWindowsCapture::start(
            opts.sample_rate,
            mixer_start,
            &initial_summary,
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

            let raw_summary = process_watcher.latest_summary();
            let defer_standby_eval = state_machine.state() == RecorderState::StandbyPreRoll
                && process_watcher.has_pending_change();
            let eval_opt = if opts.auto_detect && !defer_standby_eval {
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
                    Some(ref ev @ MeetingEvent::MeetingStarted { .. }) => {
                        if state_machine.state() == RecorderState::StandbyPreRoll {
                            let app_label = ev.source_app_label();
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
                                        &app_label,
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
                                active.active_meeting_app = Some(app_label.clone());
                                active.on_promote_to_recording(
                                    now,
                                    &summary,
                                    &opts.blacklist,
                                    &mut state_machine,
                                    &stop_requested,
                                )?;
                                eprintln!(
                                    "auto-detect: promoted standby -> recording (app={app_label}, preroll_frames={flushed})"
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
                None,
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
}

#[cfg(target_os = "windows")]
fn cmd_detect_platform(opts: DetectOptions) -> Result<()> {
    windows_platform::cmd_detect_platform(opts)
}

#[cfg(target_os = "windows")]
fn cmd_record_platform(opts: RecordOptions) -> Result<()> {
    windows_platform::cmd_record_platform(opts)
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
    use heard_recorder::cli::RecorderConfig;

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

        let detector_cfg = DetectorConfig::default();
        let block_60 = format_detection_snapshot(&[], &blacklist, &detector_cfg, &eval_60ms, false);
        let block_110 =
            format_detection_snapshot(&[], &blacklist, &detector_cfg, &eval_110ms, false);
        let block_160 =
            format_detection_snapshot(&[], &blacklist, &detector_cfg, &eval_160ms, false);

        assert_eq!(
            block_60, block_110,
            "grace ticks rounding to the same 0.1s display must produce identical blocks"
        );
        assert_ne!(block_110, block_160);
    }

    #[test]
    fn record_outbox_dir_resolves_server_token_and_config_from_target_dir_b() {
        use std::sync::atomic::{AtomicU64, Ordering};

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
}
