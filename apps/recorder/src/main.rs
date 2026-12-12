mod capture;
mod mixer;
mod state;

use anyhow::{Context, Result};
use capture::watchdog::{
    DEFAULT_DEBOUNCE_DURATION, DEFAULT_STALL_TIMEOUT, DEFAULT_ZERO_TIMEOUT, WatchdogConfig,
};
use capture::{create_ring_buffer, mic};
use clap::{ArgAction, Parser, Subcommand};
use mixer::{AudioMixerHandle, MixerConfig};
use state::StateMachine;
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
    /// Record dual-track stereo WAV (left = local mic, right = remote system audio).
    Record {
        /// Output WAV file path.
        #[arg(short, long)]
        output: PathBuf,
        /// Optional recording duration in seconds (omit to record until SIGINT/SIGTERM).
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
    },
}

struct RecordOptions {
    output: PathBuf,
    duration: Option<Duration>,
    sample_rate: u32,
    drift_compensation: bool,
    watchdog_config: WatchdogConfig,
}

fn main() -> Result<()> {
    let cli = Cli::parse();
    match cli.command {
        Commands::Devices => cmd_devices(),
        Commands::Record {
            output,
            duration,
            sample_rate,
            drift_compensation,
            stall_timeout_secs,
            zero_timeout_secs,
            debounce_secs,
        } => {
            let duration = validate_record_args(sample_rate, duration)?;
            let watchdog_config = WatchdogConfig {
                stall_timeout: validate_positive_duration("stall_timeout_secs", stall_timeout_secs)?,
                zero_timeout: validate_positive_duration("zero_timeout_secs", zero_timeout_secs)?,
                debounce_duration: validate_positive_duration("debounce_secs", debounce_secs)?,
                ..WatchdogConfig::default()
            };
            cmd_record_platform(RecordOptions {
                output,
                duration,
                sample_rate,
                drift_compensation,
                watchdog_config,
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
fn choose_effective_rate(nominal_hz: u32, empirical_hz: Option<f64>) -> f64 {
    let nominal = f64::from(nominal_hz.max(1));
    match empirical_hz {
        Some(emp) if emp.is_finite() && emp > 0.0 => {
            if (emp - nominal).abs() / nominal <= EMPIRICAL_NOMINAL_SNAP_REL {
                nominal
            } else {
                emp
            }
        }
        _ => nominal,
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

    let stop_requested = Arc::new(AtomicBool::new(false));
    let stop_signal = Arc::clone(&stop_requested);
    ctrlc::set_handler(move || {
        stop_signal.store(true, Ordering::SeqCst);
    })
    .context("failed to register SIGINT/SIGTERM handler")?;

    let mut state_machine = StateMachine::new();
    state_machine.start_recording()?;

    let (mic_tx, mic_rx) = create_ring_buffer(RING_BUFFER_CAPACITY);
    let (sys_tx, sys_rx) = create_ring_buffer(RING_BUFFER_CAPACITY);
    let capture_armed = Arc::new(AtomicBool::new(false));

    // Start local mic FIRST so Bluetooth headphones settle into HFP before
    // creating the CoreAudio Process Tap and our PID is registered in coreaudiod.
    let mic_capture = mic::MicCapture::start(mic_tx, Arc::clone(&capture_armed))
        .context("failed to start local microphone capture")?;
    if stop_requested.load(Ordering::Acquire) {
        drop(mic_capture);
        return Ok(());
    }

    let tap_config = TapConfig {
        drift_compensation: opts.drift_compensation,
    };
    let tap_metrics = Arc::new(TrackMetrics::new());
    let tap_telemetry = Arc::new(TapTelemetry::new());
    let mut tap_generation = 1u64;

    let initial_tap = MacosTapCapture::start_with_shared(
        sys_tx,
        Arc::clone(&capture_armed),
        tap_config,
        Arc::clone(&tap_metrics),
        Arc::clone(&tap_telemetry),
        tap_generation,
    )
    .map_err(|(_producer, err)| err)
    .context("failed to start macOS CoreAudio Process Tap")?;

    if stop_requested.load(Ordering::Acquire) {
        drop(initial_tap);
        drop(mic_capture);
        return Ok(());
    }

    let mic_sample_rate = mic_capture.sample_rate;
    let initial_sys_sample_rate = initial_tap.sample_rate;
    let mut latest_nominal_rate_hz = initial_tap.sample_rate;
    let mut effective_sys_rate_hz = f64::from(initial_tap.sample_rate);
    let mut active_tap_uid = initial_tap.tap_uid.clone();
    let mic_metrics = Arc::clone(&mic_capture.metrics);

    let mixer_config = MixerConfig::new(opts.sample_rate, mic_sample_rate, initial_sys_sample_rate);
    let mixer_handle = AudioMixerHandle::spawn(
        opts.output.clone(),
        mixer_config,
        mic_rx,
        sys_rx,
        Arc::clone(&capture_armed),
    )?;

    capture_armed.store(true, Ordering::Release);
    let started_at = Instant::now();
    let deadline = opts
        .duration
        .map(|dur| {
            started_at
                .checked_add(dur)
                .context("duration exceeds representable timer range")
        })
        .transpose()?;

    let mut watchdog =
        TapWatchdog::new(opts.watchdog_config, started_at, initial_sys_sample_rate);
    let mut rate_estimator = EmpiricalSampleRateEstimator::new();
    let mut last_nominal_poll = started_at;
    let mut tap_capture: Option<MacosTapCapture> = Some(initial_tap);
    let mut pending_rebuild: Option<PendingRebuild> = None;

    eprintln!(
        "recording started: state={} output={} target_rate={}Hz mic={:?} ({}Hz, {}ch) tap_output_uid={:?} tap_uid={} ({}Hz, {}ch) drift_compensation={}",
        state_machine.state(),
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
        initial_sys_sample_rate,
        tap_capture.as_ref().map(|t| t.channels).unwrap_or(0),
        opts.drift_compensation,
    );

    while !stop_requested.load(Ordering::Acquire) && !mixer_handle.is_finished() {
        let now = Instant::now();
        if let Some(limit) = deadline
            && now >= limit
        {
            break;
        }

        if let Some(ref tap) = tap_capture {
            if let Some(ts_snap) = tap_telemetry.latest_timestamp() {
                let _ = rate_estimator.observe(ts_snap);
                let empirical = rate_estimator.current_rate_hz();
                let candidate = choose_effective_rate(latest_nominal_rate_hz, empirical);
                if (candidate - effective_sys_rate_hz).abs() >= EFFECTIVE_RATE_UPDATE_THRESHOLD_HZ {
                    let sample_offset = tap.stream_samples_pushed();
                    eprintln!(
                        "rate-tracker: sys effective rate changed {:.2}Hz -> {:.2}Hz (nominal={}Hz, empirical={:?}, offset={})",
                        effective_sys_rate_hz, candidate, latest_nominal_rate_hz, empirical, sample_offset
                    );
                    effective_sys_rate_hz = candidate;
                    mixer_handle.set_sys_input_rate_hz_at(sample_offset, effective_sys_rate_hz);
                }
            }

            let mut polled_nominal = None;
            let prop_changed = tap.take_nominal_rate_changed();
            if prop_changed || now.saturating_duration_since(last_nominal_poll) >= NOMINAL_RATE_POLL_INTERVAL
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
                        let candidate =
                            choose_effective_rate(latest_nominal_rate_hz, rate_estimator.current_rate_hz());
                        if (candidate - effective_sys_rate_hz).abs()
                            >= EFFECTIVE_RATE_UPDATE_THRESHOLD_HZ
                        {
                            let sample_offset = tap.stream_samples_pushed();
                            effective_sys_rate_hz = candidate;
                            mixer_handle.set_sys_input_rate_hz_at(sample_offset, effective_sys_rate_hz);
                        }
                    }
                }
            }

            let (mic_peak, mic_rms) = mic_metrics.take_activity_levels();
            let tap_snap = tap_metrics.snapshot();
            let event = watchdog.poll(WatchdogSample {
                now,
                tap_callbacks: tap_snap.callbacks,
                tap_nonzero_samples: tap_snap.nonzero_samples,
                mic_peak,
                mic_rms,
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
                    state_machine.begin_tap_recovery()?;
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
                    match MacosTapCapture::start_with_shared(
                        new_tx,
                        Arc::clone(&capture_armed),
                        tap_config,
                        Arc::clone(&tap_metrics),
                        Arc::clone(&tap_telemetry),
                        tap_generation,
                    ) {
                        Ok(new_tap) => {
                            rate_estimator.reset();
                            last_nominal_poll = Instant::now();
                            active_tap_uid = new_tap.tap_uid.clone();
                            latest_nominal_rate_hz = new_tap.sample_rate;
                            effective_sys_rate_hz = f64::from(new_tap.sample_rate);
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
                            state_machine.finish_tap_recovery()?;
                            eprintln!(
                                "watchdog: Tap rebuild succeeded (generation={tap_generation}, new_tap_uid={active_tap_uid}, nominal_rate={}Hz, rebuilds={}, cooldown_secs={})",
                                latest_nominal_rate_hz,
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
                match MacosTapCapture::start_with_shared(
                    new_tx,
                    Arc::clone(&capture_armed),
                    tap_config,
                    Arc::clone(&tap_metrics),
                    Arc::clone(&tap_telemetry),
                    tap_generation,
                ) {
                    Ok(new_tap) => {
                        rate_estimator.reset();
                        last_nominal_poll = Instant::now();
                        active_tap_uid = new_tap.tap_uid.clone();
                        latest_nominal_rate_hz = new_tap.sample_rate;
                        effective_sys_rate_hz = f64::from(new_tap.sample_rate);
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
                        state_machine.finish_tap_recovery()?;
                        eprintln!(
                            "watchdog: Tap rebuild retry succeeded (generation={tap_generation}, new_tap_uid={active_tap_uid}, nominal_rate={}Hz, rebuilds={}, cooldown_secs={})",
                            latest_nominal_rate_hz,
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
    state_machine.begin_sealing()?;

    drop(tap_capture);
    drop(pending_rebuild);
    drop(mic_capture);

    let mixer_stats = mixer_handle.stop_and_join()?;
    state_machine.finish_sealing()?;

    let mic_snap = mic_metrics.snapshot();
    let tap_snap = tap_metrics.snapshot();
    let rss_mb = current_rss_mb();

    let wav_duration_sec = mixer_stats.frames_written as f64 / f64::from(opts.sample_rate);

    println!("state: {}", state_machine.state());
    println!("output: {}", opts.output.display());
    println!("target_sample_rate_hz: {}", opts.sample_rate);
    println!("mic_sample_rate_hz: {mic_sample_rate}");
    println!("sys_sample_rate_hz: {initial_sys_sample_rate}");
    println!("sys_nominal_sample_rate_hz: {latest_nominal_rate_hz}");
    println!("sys_effective_sample_rate_hz: {effective_sys_rate_hz:.2}");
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
    println!("mic_zero_filled_frames: {}", mixer_stats.mic_zero_filled_frames);
    println!("sys_zero_filled_frames: {}", mixer_stats.sys_zero_filled_frames);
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
    fn cli_parses_drift_compensation_default_and_explicit_booleans() {
        let default_cli = Cli::try_parse_from(["heard-recorder", "record", "-o", "out.wav"])
            .expect("default args should parse");
        match default_cli.command {
            Commands::Record {
                drift_compensation, ..
            } => assert!(!drift_compensation),
            Commands::Devices => panic!("expected Record subcommand"),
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
            Commands::Devices => panic!("expected Record subcommand"),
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
            Commands::Devices => panic!("expected Record subcommand"),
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
        assert_eq!(choose_effective_rate(48_000, est.current_rate_hz()).round() as u32, 24_000);

        // `mSampleTime` resets to 0 -> `observe()` returns `None`, but `current_rate_hz()` holds 24 kHz.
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
}
