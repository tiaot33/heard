mod capture;
mod mixer;
mod state;

use anyhow::{Context, Result};
use capture::{create_ring_buffer, mic};
use clap::{Parser, Subcommand};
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
    },
}

fn main() -> Result<()> {
    let cli = Cli::parse();
    match cli.command {
        Commands::Devices => cmd_devices(),
        Commands::Record {
            output,
            duration,
            sample_rate,
        } => cmd_record(output, duration, sample_rate),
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

fn validate_record_args(sample_rate: u32, duration: Option<f64>) -> Result<Option<Duration>> {
    if !(MIN_SAMPLE_RATE_HZ..=MAX_SAMPLE_RATE_HZ).contains(&sample_rate) {
        anyhow::bail!(
            "sample_rate must be between {MIN_SAMPLE_RATE_HZ} and {MAX_SAMPLE_RATE_HZ} Hz (got {sample_rate})"
        );
    }
    match duration {
        None => Ok(None),
        Some(secs) => {
            if !secs.is_finite() || secs <= 0.0 {
                anyhow::bail!("duration must be a positive finite number of seconds");
            }
            let dur = Duration::try_from_secs_f64(secs)
                .context("duration is out of supported range")?;
            if Instant::now().checked_add(dur).is_none() {
                anyhow::bail!("duration exceeds representable timer range");
            }
            Ok(Some(dur))
        }
    }
}

fn cmd_record(output: PathBuf, duration: Option<f64>, sample_rate: u32) -> Result<()> {
    let duration = validate_record_args(sample_rate, duration)?;
    cmd_record_platform(output, duration, sample_rate)
}

#[cfg(not(target_os = "macos"))]
fn cmd_record_platform(_output: PathBuf, _duration: Option<Duration>, _sample_rate: u32) -> Result<()> {
    anyhow::bail!("PR-1 dual-track capture currently supports macOS >= 14.4 only")
}

#[cfg(target_os = "macos")]
fn cmd_record_platform(output: PathBuf, duration: Option<Duration>, sample_rate: u32) -> Result<()> {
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
    let tap_capture =
        capture::macos_tap::MacosTapCapture::start(sys_tx, Arc::clone(&capture_armed))
            .context("failed to start macOS CoreAudio Process Tap")?;
    if stop_requested.load(Ordering::Acquire) {
        drop(tap_capture);
        drop(mic_capture);
        return Ok(());
    }

    let mic_sample_rate = mic_capture.sample_rate;
    let sys_sample_rate = tap_capture.sample_rate;
    let mic_metrics = Arc::clone(&mic_capture.metrics);
    let tap_metrics = Arc::clone(&tap_capture.metrics);

    let mixer_config = MixerConfig::new(sample_rate, mic_sample_rate, sys_sample_rate);
    let mixer_handle = AudioMixerHandle::spawn(output.clone(), mixer_config, mic_rx, sys_rx)?;

    capture_armed.store(true, Ordering::Release);
    let started_at = Instant::now();
    let deadline = duration
        .map(|dur| {
            started_at
                .checked_add(dur)
                .context("duration exceeds representable timer range")
        })
        .transpose()?;

    eprintln!(
        "recording started: state={} output={} target_rate={}Hz mic={:?} ({}Hz, {}ch) tap_output_uid={:?} ({}Hz, {}ch)",
        state_machine.state(),
        output.display(),
        sample_rate,
        mic_capture.device_name,
        mic_sample_rate,
        mic_capture.channels,
        tap_capture.output_device_uid,
        sys_sample_rate,
        tap_capture.channels,
    );

    while !stop_requested.load(Ordering::Acquire) && !mixer_handle.is_finished() {
        if let Some(limit) = deadline
            && Instant::now() >= limit
        {
            break;
        }
        thread::sleep(Duration::from_millis(25));
    }

    capture_armed.store(false, Ordering::Release);
    state_machine.begin_sealing()?;

    drop(tap_capture);
    drop(mic_capture);

    let mixer_stats = mixer_handle.stop_and_join()?;
    state_machine.finish_sealing()?;

    let wall_secs = started_at.elapsed().as_secs_f64();
    let mic_snap = mic_metrics.snapshot();
    let tap_snap = tap_metrics.snapshot();
    let rss_mb = current_rss_mb();

    let wav_duration_sec = mixer_stats.frames_written as f64 / f64::from(sample_rate);

    println!("state: {}", state_machine.state());
    println!("output: {}", output.display());
    println!("target_sample_rate_hz: {sample_rate}");
    println!("mic_sample_rate_hz: {mic_sample_rate}");
    println!("sys_sample_rate_hz: {sys_sample_rate}");
    println!("wall_duration_sec: {wall_secs:.3}");
    println!("wav_duration_sec: {wav_duration_sec:.3}");
    println!("frames_written: {}", mixer_stats.frames_written);
    println!("mic_zero_filled_frames: {}", mixer_stats.mic_zero_filled_frames);
    println!("sys_zero_filled_frames: {}", mixer_stats.sys_zero_filled_frames);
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

    // Fallback to rusage max RSS (bytes on macOS).
    let mut usage = std::mem::MaybeUninit::<libc::rusage>::zeroed();
    let rc = unsafe { libc::getrusage(libc::RUSAGE_SELF, usage.as_mut_ptr()) };
    if rc == 0 {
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
}
