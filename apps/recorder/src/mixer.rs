use crate::capture::SampleConsumer;
use crate::capture::resampler::{MonoResampler, sanitize_sample};
use anyhow::{Context, Result};
use hound::{SampleFormat, WavSpec, WavWriter};
use ringbuf::traits::Consumer;
use std::collections::VecDeque;
use std::fs::File;
use std::io::BufWriter;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

const READ_CHUNK_LEN: usize = 2048;
const POLL_INTERVAL: Duration = Duration::from_millis(5);
const DEFAULT_MAX_SKEW_MS: u32 = 100;
const DEFAULT_WALL_CLOCK_LAG_THRESHOLD: Duration = Duration::from_millis(500);
const DEFAULT_SLEEP_JUMP_THRESHOLD: Duration = Duration::from_secs(5);
const MAX_RIFF_PCM_FRAMES: u64 = (u32::MAX as u64 - 36) / 4;

#[derive(Debug, Clone, Copy)]
pub struct MixerConfig {
    pub target_sample_rate: u32,
    pub mic_sample_rate: u32,
    pub sys_sample_rate: u32,
    pub max_skew_frames: usize,
    pub wall_clock_lag_threshold: Duration,
    pub sleep_jump_threshold: Duration,
}

impl MixerConfig {
    pub fn new(target_sample_rate: u32, mic_sample_rate: u32, sys_sample_rate: u32) -> Self {
        let max_skew_frames = ((target_sample_rate as u64 * u64::from(DEFAULT_MAX_SKEW_MS)) / 1000)
            .max(1) as usize;
        Self {
            target_sample_rate,
            mic_sample_rate,
            sys_sample_rate,
            max_skew_frames,
            wall_clock_lag_threshold: DEFAULT_WALL_CLOCK_LAG_THRESHOLD,
            sleep_jump_threshold: DEFAULT_SLEEP_JUMP_THRESHOLD,
        }
    }
}

#[derive(Debug, Clone, Copy)]
pub struct MixerStats {
    pub frames_written: u64,
    pub mic_rms_db: f64,
    pub sys_rms_db: f64,
    pub mic_zero_filled_frames: u64,
    pub sys_zero_filled_frames: u64,
    pub wall_clock_zero_filled_frames: u64,
    pub wall_clock_reanchors: u64,
}

#[derive(Debug, Clone, Copy, PartialEq)]
pub enum WallClockAction {
    Aligned,
    PadSilence { frames: usize, lag_ms: u64 },
    Reanchored { gap_secs: f64 },
}

pub struct WallClockAligner {
    target_sample_rate: u32,
    lag_threshold: Duration,
    sleep_jump_threshold: Duration,
    anchor_time: Option<Instant>,
    anchor_frames: u64,
    last_tick: Option<Instant>,
    zero_filled_frames: u64,
    reanchor_count: u64,
}

impl WallClockAligner {
    pub fn new(
        target_sample_rate: u32,
        lag_threshold: Duration,
        sleep_jump_threshold: Duration,
    ) -> Self {
        Self {
            target_sample_rate: target_sample_rate.max(1),
            lag_threshold,
            sleep_jump_threshold,
            anchor_time: None,
            anchor_frames: 0,
            last_tick: None,
            zero_filled_frames: 0,
            reanchor_count: 0,
        }
    }

    pub fn is_anchored(&self) -> bool {
        self.anchor_time.is_some()
    }

    pub fn anchor(&mut self, now: Instant, frames_written: u64) {
        self.anchor_time = Some(now);
        self.anchor_frames = frames_written;
        self.last_tick = Some(now);
    }

    pub fn zero_filled_frames(&self) -> u64 {
        self.zero_filled_frames
    }

    pub fn reanchor_count(&self) -> u64 {
        self.reanchor_count
    }

    pub fn evaluate(&mut self, now: Instant, frames_written: u64) -> WallClockAction {
        let Some(anchor) = self.anchor_time else {
            return WallClockAction::Aligned;
        };

        if let Some(prev_tick) = self.last_tick {
            let tick_gap = now.saturating_duration_since(prev_tick);
            if tick_gap > self.sleep_jump_threshold {
                self.reanchor_internal(now, frames_written);
                return WallClockAction::Reanchored {
                    gap_secs: tick_gap.as_secs_f64(),
                };
            }
        }
        self.last_tick = Some(now);

        let elapsed = now.saturating_duration_since(anchor);
        let rate = f64::from(self.target_sample_rate);
        let expected_since_anchor = (elapsed.as_secs_f64() * rate).round() as u64;
        let expected_total = self.anchor_frames.saturating_add(expected_since_anchor);
        let lag_frames = expected_total.saturating_sub(frames_written);

        let sleep_threshold_frames =
            ((self.sleep_jump_threshold.as_secs_f64() * rate).round() as u64).max(1);
        if lag_frames > sleep_threshold_frames {
            let gap_secs = lag_frames as f64 / rate;
            self.reanchor_internal(now, frames_written);
            return WallClockAction::Reanchored { gap_secs };
        }

        let lag_threshold_frames =
            ((self.lag_threshold.as_secs_f64() * rate).round() as u64).max(1);
        if lag_frames > lag_threshold_frames {
            let frames = usize::try_from(lag_frames).unwrap_or(usize::MAX);
            let lag_ms = ((lag_frames as f64 / rate) * 1000.0).round() as u64;
            self.zero_filled_frames = self.zero_filled_frames.saturating_add(frames as u64);
            return WallClockAction::PadSilence { frames, lag_ms };
        }

        WallClockAction::Aligned
    }

    pub fn evaluate_final(&mut self, now: Instant, frames_written: u64) -> WallClockAction {
        let action = self.evaluate(now, frames_written);
        if action != WallClockAction::Aligned || self.zero_filled_frames == 0 {
            return action;
        }
        let Some(anchor) = self.anchor_time else {
            return WallClockAction::Aligned;
        };
        let elapsed = now.saturating_duration_since(anchor);
        let rate = f64::from(self.target_sample_rate);
        let expected_total = self
            .anchor_frames
            .saturating_add((elapsed.as_secs_f64() * rate).round() as u64);
        let lag_frames = expected_total.saturating_sub(frames_written);
        if lag_frames == 0 {
            return WallClockAction::Aligned;
        }
        let frames = usize::try_from(lag_frames).unwrap_or(usize::MAX);
        let lag_ms = ((lag_frames as f64 / rate) * 1000.0).round() as u64;
        self.zero_filled_frames = self.zero_filled_frames.saturating_add(frames as u64);
        WallClockAction::PadSilence { frames, lag_ms }
    }

    fn reanchor_internal(&mut self, now: Instant, frames_written: u64) {
        self.anchor_time = Some(now);
        self.anchor_frames = frames_written;
        self.last_tick = Some(now);
        self.reanchor_count = self.reanchor_count.saturating_add(1);
    }
}

pub struct AudioMixerHandle {
    stop_flag: Arc<AtomicBool>,
    sys_input_rate_bits: Arc<AtomicU64>,
    join_handle: Option<JoinHandle<Result<MixerStats>>>,
}

impl AudioMixerHandle {
    pub fn spawn(
        output_path: PathBuf,
        config: MixerConfig,
        mic_rx: SampleConsumer,
        sys_rx: SampleConsumer,
        capture_armed: Arc<AtomicBool>,
    ) -> Result<Self> {
        let writer = create_wav_writer(&output_path, config.target_sample_rate)?;
        let stop_flag = Arc::new(AtomicBool::new(false));
        let stop_flag_thread = Arc::clone(&stop_flag);
        let sys_input_rate_bits = Arc::new(AtomicU64::new(f64::from(config.sys_sample_rate).to_bits()));
        let sys_rate_thread = Arc::clone(&sys_input_rate_bits);

        let join_handle = thread::Builder::new()
            .name("heard-mixer-writer".to_owned())
            .spawn(move || {
                run_mixer_loop(
                    writer,
                    config,
                    mic_rx,
                    sys_rx,
                    &capture_armed,
                    &sys_rate_thread,
                    &stop_flag_thread,
                )
            })
            .context("failed to spawn AudioMixerWriter thread")?;

        Ok(Self {
            stop_flag,
            sys_input_rate_bits,
            join_handle: Some(join_handle),
        })
    }

    pub fn set_sys_input_rate_hz(&self, rate_hz: f64) {
        if rate_hz.is_finite() && rate_hz > 0.0 {
            self.sys_input_rate_bits
                .store(rate_hz.to_bits(), Ordering::Release);
        }
    }

    pub fn is_finished(&self) -> bool {
        self.join_handle
            .as_ref()
            .is_none_or(JoinHandle::is_finished)
    }

    pub fn stop_and_join(mut self) -> Result<MixerStats> {
        self.stop_flag.store(true, Ordering::Release);
        let handle = self
            .join_handle
            .take()
            .context("AudioMixerWriter thread already joined")?;
        handle
            .join()
            .map_err(|_| anyhow::anyhow!("AudioMixerWriter thread panicked"))?
    }
}

impl Drop for AudioMixerHandle {
    fn drop(&mut self) {
        self.stop_flag.store(true, Ordering::Release);
        if let Some(handle) = self.join_handle.take() {
            let _ = handle.join();
        }
    }
}

fn create_wav_writer(path: &Path, sample_rate: u32) -> Result<WavWriter<BufWriter<File>>> {
    if let Some(parent) = path.parent()
        && !parent.as_os_str().is_empty()
    {
        std::fs::create_dir_all(parent)
            .with_context(|| format!("failed to create output directory {}", parent.display()))?;
    }
    let spec = WavSpec {
        channels: 2,
        sample_rate,
        bits_per_sample: 16,
        sample_format: SampleFormat::Int,
    };
    WavWriter::create(path, spec)
        .with_context(|| format!("failed to create WAV file {}", path.display()))
}

struct MixerState {
    writer: WavWriter<BufWriter<File>>,
    mic_pending: VecDeque<f32>,
    sys_pending: VecDeque<f32>,
    frames_written: u64,
    max_frames: u64,
    mic_sum_sq: f64,
    sys_sum_sq: f64,
    mic_zero_filled_frames: u64,
    sys_zero_filled_frames: u64,
}

impl MixerState {
    fn new(writer: WavWriter<BufWriter<File>>, max_skew_frames: usize, max_frames: u64) -> Self {
        Self {
            writer,
            mic_pending: VecDeque::with_capacity(max_skew_frames * 2),
            sys_pending: VecDeque::with_capacity(max_skew_frames * 2),
            frames_written: 0,
            max_frames,
            mic_sum_sq: 0.0,
            sys_sum_sq: 0.0,
            mic_zero_filled_frames: 0,
            sys_zero_filled_frames: 0,
        }
    }

    fn emit_frames(&mut self, count: usize) -> Result<()> {
        for _ in 0..count {
            if self.frames_written >= self.max_frames {
                anyhow::bail!("WAV 4 GiB RIFF size limit reached");
            }

            let left = match self.mic_pending.pop_front() {
                Some(s) => s,
                None => {
                    self.mic_zero_filled_frames += 1;
                    0.0
                }
            };
            let right = match self.sys_pending.pop_front() {
                Some(s) => s,
                None => {
                    self.sys_zero_filled_frames += 1;
                    0.0
                }
            };

            let left_clamped = sanitize_sample(left);
            let right_clamped = sanitize_sample(right);
            self.mic_sum_sq += f64::from(left_clamped) * f64::from(left_clamped);
            self.sys_sum_sq += f64::from(right_clamped) * f64::from(right_clamped);

            self.writer
                .write_sample(f32_to_i16(left_clamped))
                .context("failed to write left (mic) sample")?;
            self.writer
                .write_sample(f32_to_i16(right_clamped))
                .context("failed to write right (sys) sample")?;
            self.frames_written += 1;
        }
        Ok(())
    }

    fn finalize(
        self,
        wall_clock_zero_filled_frames: u64,
        wall_clock_reanchors: u64,
    ) -> Result<MixerStats> {
        self.writer
            .finalize()
            .context("failed to finalize stereo WAV header")?;
        Ok(MixerStats {
            frames_written: self.frames_written,
            mic_rms_db: compute_rms_db(self.mic_sum_sq, self.frames_written),
            sys_rms_db: compute_rms_db(self.sys_sum_sq, self.frames_written),
            mic_zero_filled_frames: self.mic_zero_filled_frames,
            sys_zero_filled_frames: self.sys_zero_filled_frames,
            wall_clock_zero_filled_frames,
            wall_clock_reanchors,
        })
    }
}

fn drain_consumer(
    rx: &mut SampleConsumer,
    buf: &mut [f32; READ_CHUNK_LEN],
    resampler: &mut MonoResampler,
    pending: &mut VecDeque<f32>,
) -> bool {
    let mut read_any = false;
    loop {
        let n = rx.pop_slice(buf);
        if n == 0 {
            break;
        }
        read_any = true;
        resampler.push(&buf[..n], pending);
    }
    read_any
}

struct MixerLoopContext<'a> {
    config: MixerConfig,
    capture_armed: &'a AtomicBool,
    sys_input_rate_bits: &'a AtomicU64,
    stop_flag: &'a AtomicBool,
    max_frames: u64,
}

fn run_mixer_loop(
    writer: WavWriter<BufWriter<File>>,
    config: MixerConfig,
    mic_rx: SampleConsumer,
    sys_rx: SampleConsumer,
    capture_armed: &AtomicBool,
    sys_input_rate_bits: &AtomicU64,
    stop_flag: &AtomicBool,
) -> Result<MixerStats> {
    let ctx = MixerLoopContext {
        config,
        capture_armed,
        sys_input_rate_bits,
        stop_flag,
        max_frames: MAX_RIFF_PCM_FRAMES,
    };
    run_mixer_loop_with_context(writer, mic_rx, sys_rx, ctx)
}

fn run_mixer_loop_with_context(
    writer: WavWriter<BufWriter<File>>,
    mut mic_rx: SampleConsumer,
    mut sys_rx: SampleConsumer,
    ctx: MixerLoopContext<'_>,
) -> Result<MixerStats> {
    let config = ctx.config;
    let capture_armed = ctx.capture_armed;
    let sys_input_rate_bits = ctx.sys_input_rate_bits;
    let stop_flag = ctx.stop_flag;
    let max_frames = ctx.max_frames;
    let mut mic_resampler =
        MonoResampler::new(f64::from(config.mic_sample_rate), f64::from(config.target_sample_rate))?;
    let mut sys_resampler =
        MonoResampler::new(f64::from(config.sys_sample_rate), f64::from(config.target_sample_rate))?;
    let mut mic_buf = [0.0f32; READ_CHUNK_LEN];
    let mut sys_buf = [0.0f32; READ_CHUNK_LEN];
    let mut state = MixerState::new(writer, config.max_skew_frames, max_frames);
    let mut wall_clock = WallClockAligner::new(
        config.target_sample_rate,
        config.wall_clock_lag_threshold,
        config.sleep_jump_threshold,
    );
    let mut disarmed_at: Option<Instant> = None;

    let loop_result: Result<()> = (|| {
        loop {
            let is_armed = capture_armed.load(Ordering::Acquire);
            if !wall_clock.is_anchored() && is_armed {
                wall_clock.anchor(Instant::now(), state.frames_written);
            } else if wall_clock.is_anchored() && !is_armed && disarmed_at.is_none() {
                disarmed_at = Some(Instant::now());
            }

            let desired_sys_rate = f64::from_bits(sys_input_rate_bits.load(Ordering::Acquire));
            if let Ok(changed) = sys_resampler.set_input_rate(desired_sys_rate, &mut state.sys_pending)
                && changed
            {
                eprintln!(
                    "mixer: updated sys resampler input rate to {:.2}Hz -> {}Hz",
                    sys_resampler.input_rate(),
                    config.target_sample_rate,
                );
            }

            let mic_read = drain_consumer(
                &mut mic_rx,
                &mut mic_buf,
                &mut mic_resampler,
                &mut state.mic_pending,
            );
            let sys_read = drain_consumer(
                &mut sys_rx,
                &mut sys_buf,
                &mut sys_resampler,
                &mut state.sys_pending,
            );

            let paired = state.mic_pending.len().min(state.sys_pending.len());
            if paired > 0 {
                state.emit_frames(paired)?;
            }

            if state.mic_pending.len() > config.max_skew_frames && state.sys_pending.is_empty() {
                state.emit_frames(state.mic_pending.len() - config.max_skew_frames)?;
            } else if state.sys_pending.len() > config.max_skew_frames
                && state.mic_pending.is_empty()
            {
                state.emit_frames(state.sys_pending.len() - config.max_skew_frames)?;
            }

            if wall_clock.is_anchored() && disarmed_at.is_none() {
                apply_wall_clock_action(&mut wall_clock, &mut state, Instant::now(), false)?;
            }

            if stop_flag.load(Ordering::Acquire) {
                drain_consumer(
                    &mut mic_rx,
                    &mut mic_buf,
                    &mut mic_resampler,
                    &mut state.mic_pending,
                );
                drain_consumer(
                    &mut sys_rx,
                    &mut sys_buf,
                    &mut sys_resampler,
                    &mut state.sys_pending,
                );
                mic_resampler.flush(&mut state.mic_pending);
                sys_resampler.flush(&mut state.sys_pending);

                let remaining = state.mic_pending.len().max(state.sys_pending.len());
                if remaining > 0 {
                    state.emit_frames(remaining)?;
                }

                if wall_clock.is_anchored() {
                    let final_now = disarmed_at.unwrap_or_else(Instant::now);
                    apply_wall_clock_action(&mut wall_clock, &mut state, final_now, true)?;
                }
                break;
            }

            if !mic_read && !sys_read {
                thread::sleep(POLL_INTERVAL);
            }
        }
        Ok(())
    })();

    match loop_result {
        Ok(()) => state.finalize(wall_clock.zero_filled_frames(), wall_clock.reanchor_count()),
        Err(err) => {
            let _ = state.writer.finalize();
            Err(err)
        }
    }
}

fn apply_wall_clock_action(
    wall_clock: &mut WallClockAligner,
    state: &mut MixerState,
    now: Instant,
    is_final: bool,
) -> Result<()> {
    let action = if is_final {
        wall_clock.evaluate_final(now, state.frames_written)
    } else {
        wall_clock.evaluate(now, state.frames_written)
    };
    match action {
        WallClockAction::Aligned => Ok(()),
        WallClockAction::PadSilence { frames, lag_ms } => {
            eprintln!(
                "mixer: wall-clock lag {}ms exceeded threshold; zero-filling {} frames",
                lag_ms, frames
            );
            state.emit_frames(frames)
        }
        WallClockAction::Reanchored { gap_secs } => {
            eprintln!(
                "mixer: wall-clock sleep/wake jump detected ({:.2}s); re-anchored wall clock without zero-fill (reanchors={})",
                gap_secs,
                wall_clock.reanchor_count()
            );
            Ok(())
        }
    }
}

#[inline]
fn f32_to_i16(sample: f32) -> i16 {
    let clamped = sanitize_sample(sample);
    if clamped >= 1.0 {
        i16::MAX
    } else if clamped <= -1.0 {
        i16::MIN
    } else {
        (clamped * 32767.0).round() as i16
    }
}

fn compute_rms_db(sum_sq: f64, frames: u64) -> f64 {
    if frames == 0 || sum_sq <= 0.0 {
        return f64::NEG_INFINITY;
    }
    let rms = (sum_sq / (frames as f64)).sqrt();
    if rms <= 0.0 {
        f64::NEG_INFINITY
    } else {
        20.0 * rms.log10()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::capture::create_ring_buffer;
    use hound::WavReader;
    use ringbuf::traits::Producer;
    use std::f32::consts::TAU;

    fn temp_wav_path(name: &str) -> PathBuf {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        std::env::temp_dir().join(format!(
            "heard-recorder-test-{}-{}-{id}.wav",
            std::process::id(),
            name
        ))
    }

    fn sine_wave(freq_hz: f32, sample_rate: u32, frames: usize, amp: f32) -> Vec<f32> {
        (0..frames)
            .map(|i| amp * (TAU * freq_hz * (i as f32) / (sample_rate as f32)).sin())
            .collect()
    }

    fn read_stereo_wav(path: &Path) -> (WavSpec, Vec<i16>, Vec<i16>) {
        let mut reader = WavReader::open(path).unwrap();
        let spec = reader.spec();
        let samples: Vec<i16> = reader.samples::<i16>().map(|s| s.unwrap()).collect();
        assert_eq!(samples.len() % 2, 0);
        let mut left = Vec::with_capacity(samples.len() / 2);
        let mut right = Vec::with_capacity(samples.len() / 2);
        for &[l, r] in samples.as_chunks::<2>().0 {
            left.push(l);
            right.push(r);
        }
        (spec, left, right)
    }

    #[test]
    fn stereo_channel_separation_keeps_left_and_right_strictly_isolated() {
        let path_left = temp_wav_path("left-only");
        let (mut mic_tx, mic_rx) = create_ring_buffer(16_384);
        let (mut sys_tx, sys_rx) = create_ring_buffer(16_384);

        let frames = 4_800usize;
        let tone = sine_wave(440.0, 48_000, frames, 0.5);
        let silence = vec![0.0f32; frames];
        assert_eq!(mic_tx.push_slice(&tone), frames);
        assert_eq!(sys_tx.push_slice(&silence), frames);

        let armed = Arc::new(AtomicBool::new(true));
        let cfg = MixerConfig::new(48_000, 48_000, 48_000);
        let handle =
            AudioMixerHandle::spawn(path_left.clone(), cfg, mic_rx, sys_rx, Arc::clone(&armed))
                .unwrap();
        let stats = handle.stop_and_join().unwrap();

        let (spec, left, right) = read_stereo_wav(&path_left);
        let _ = std::fs::remove_file(&path_left);

        assert_eq!(spec.channels, 2);
        assert_eq!(spec.sample_rate, 48_000);
        assert_eq!(stats.frames_written, frames as u64);
        assert_eq!(left.len(), frames);
        assert!(left.iter().any(|&s| s.abs() > 10_000));
        assert!(right.iter().all(|&s| s == 0));
        assert!(stats.mic_rms_db > -15.0);
        assert!(stats.sys_rms_db.is_infinite() && stats.sys_rms_db.is_sign_negative());

        let path_right = temp_wav_path("right-only");
        let (mut mic_tx, mic_rx) = create_ring_buffer(16_384);
        let (mut sys_tx, sys_rx) = create_ring_buffer(16_384);
        assert_eq!(mic_tx.push_slice(&silence), frames);
        assert_eq!(sys_tx.push_slice(&tone), frames);

        let handle =
            AudioMixerHandle::spawn(path_right.clone(), cfg, mic_rx, sys_rx, armed).unwrap();
        let stats = handle.stop_and_join().unwrap();
        let (_spec, left, right) = read_stereo_wav(&path_right);
        let _ = std::fs::remove_file(&path_right);

        assert_eq!(stats.frames_written, frames as u64);
        assert!(left.iter().all(|&s| s == 0));
        assert!(right.iter().any(|&s| s.abs() > 10_000));
        assert!(stats.sys_rms_db > -15.0);
    }

    #[test]
    fn silence_zero_fills_missing_channel_when_only_one_side_produces() {
        let path = temp_wav_path("zero-fill");
        let (mut mic_tx, mic_rx) = create_ring_buffer(16_384);
        let (_sys_tx, sys_rx) = create_ring_buffer(16_384);

        let frames = 6_000usize;
        let tone = sine_wave(500.0, 48_000, frames, 0.4);
        assert_eq!(mic_tx.push_slice(&tone), frames);

        let mut cfg = MixerConfig::new(48_000, 48_000, 48_000);
        cfg.max_skew_frames = 1_024;
        let armed = Arc::new(AtomicBool::new(true));
        let handle = AudioMixerHandle::spawn(path.clone(), cfg, mic_rx, sys_rx, armed).unwrap();
        let stats = handle.stop_and_join().unwrap();
        let (_spec, left, right) = read_stereo_wav(&path);
        let _ = std::fs::remove_file(&path);

        assert_eq!(stats.frames_written, frames as u64);
        assert_eq!(stats.sys_zero_filled_frames, frames as u64);
        assert_eq!(stats.mic_zero_filled_frames, 0);
        assert!(left.iter().any(|&s| s.abs() > 8_000));
        assert!(right.iter().all(|&s| s == 0));
    }

    #[test]
    fn sample_rate_mismatch_resamples_24khz_and_44100hz_into_48khz_without_speedup() {
        let path = temp_wav_path("resample-mismatch");
        let (mut mic_tx, mic_rx) = create_ring_buffer(65_536);
        let (mut sys_tx, sys_rx) = create_ring_buffer(65_536);

        let mic_44k = sine_wave(440.0, 44_100, 44_100, 0.5);
        let sys_24k = sine_wave(660.0, 24_000, 24_000, 0.5);
        assert_eq!(mic_tx.push_slice(&mic_44k), 44_100);
        assert_eq!(sys_tx.push_slice(&sys_24k), 24_000);

        let armed = Arc::new(AtomicBool::new(true));
        let cfg = MixerConfig::new(48_000, 44_100, 24_000);
        let handle = AudioMixerHandle::spawn(path.clone(), cfg, mic_rx, sys_rx, armed).unwrap();
        let stats = handle.stop_and_join().unwrap();
        let (spec, left, right) = read_stereo_wav(&path);
        let _ = std::fs::remove_file(&path);

        assert_eq!(spec.sample_rate, 48_000);
        assert!(
            (47_990..=48_010).contains(&stats.frames_written),
            "expected ~48000 output frames for 1.0s audio, got {}",
            stats.frames_written
        );
        assert_eq!(left.len() as u64, stats.frames_written);
        assert_eq!(right.len() as u64, stats.frames_written);
        assert!(stats.mic_rms_db > -12.0, "mic RMS too low: {}", stats.mic_rms_db);
        assert!(stats.sys_rms_db > -12.0, "sys RMS too low: {}", stats.sys_rms_db);

        let left_hz = count_rising_zero_crossings(&left);
        let right_hz = count_rising_zero_crossings(&right);
        assert!(
            (435..=445).contains(&left_hz),
            "expected ~440 Hz on resampled left channel, measured {left_hz} Hz"
        );
        assert!(
            (655..=665).contains(&right_hz),
            "expected ~660 Hz on resampled right channel, measured {right_hz} Hz"
        );
    }

    fn count_rising_zero_crossings(samples: &[i16]) -> usize {
        samples
            .windows(2)
            .filter(|w| w[0] <= 0 && w[1] > 0)
            .count()
    }

    #[test]
    fn sanitizes_extreme_and_nan_samples_during_resampling_and_rms() {
        let path = temp_wav_path("sanitize-extreme-nan");
        let (mut mic_tx, mic_rx) = create_ring_buffer(16_384);
        let (mut sys_tx, sys_rx) = create_ring_buffer(16_384);

        let mut extreme = vec![0.5_f32; 2_400];
        extreme[0] = -2.0e38;
        extreme[1] = 2.0e38;
        extreme[2] = f32::NAN;
        extreme[3] = f32::INFINITY;
        assert_eq!(mic_tx.push_slice(&extreme), extreme.len());

        let mut sine_with_nan = sine_wave(440.0, 48_000, 4_800, 0.5);
        sine_with_nan[100] = f32::NAN;
        sine_with_nan[200] = f32::INFINITY;
        assert_eq!(sys_tx.push_slice(&sine_with_nan), sine_with_nan.len());

        let armed = Arc::new(AtomicBool::new(true));
        let cfg = MixerConfig::new(48_000, 24_000, 48_000);
        let handle = AudioMixerHandle::spawn(path.clone(), cfg, mic_rx, sys_rx, armed).unwrap();
        let stats = handle.stop_and_join().unwrap();
        let (_spec, left, _right) = read_stereo_wav(&path);
        let _ = std::fs::remove_file(&path);

        assert_eq!(left.len(), 4_800);
        assert!(stats.mic_rms_db.is_finite());
        assert!(
            stats.sys_rms_db.is_finite() && (-10.0..=-8.0).contains(&stats.sys_rms_db),
            "expected finite sys RMS near -9 dB despite NaN/Inf input, got {}",
            stats.sys_rms_db
        );
    }

    #[test]
    fn wall_clock_aligner_zero_fills_over_500ms_lag_and_reanchors_over_5s_sleep() {
        let t0 = Instant::now();
        let mut aligner = WallClockAligner::new(
            48_000,
            Duration::from_millis(500),
            Duration::from_secs(5),
        );
        assert!(!aligner.is_anchored());
        assert_eq!(aligner.evaluate(t0, 0), WallClockAction::Aligned);

        aligner.anchor(t0, 0);
        assert!(aligner.is_anchored());

        // 400 ms elapsed, 0 frames written -> under 500 ms threshold, no pad yet
        assert_eq!(
            aligner.evaluate(t0 + Duration::from_millis(400), 0),
            WallClockAction::Aligned
        );

        // 600 ms elapsed, 0 frames written -> exceeds 500 ms threshold -> pads 28,800 frames
        let action = aligner.evaluate(t0 + Duration::from_millis(600), 0);
        match action {
            WallClockAction::PadSilence { frames, lag_ms } => {
                assert_eq!(frames, 28_800);
                assert_eq!(lag_ms, 600);
            }
            other => panic!("expected PadSilence, got {other:?}"),
        }
        assert_eq!(aligner.zero_filled_frames(), 28_800);
        assert_eq!(aligner.reanchor_count(), 0);

        // After writing those 28,800 frames, aligned again at 650 ms with 31,200 frames
        assert_eq!(
            aligner.evaluate(t0 + Duration::from_millis(650), 31_200),
            WallClockAction::Aligned
        );

        // System sleeps for 12 seconds -> must re-anchor instead of dumping zeros!
        let wake_t = t0 + Duration::from_secs(13);
        let wake_action = aligner.evaluate(wake_t, 31_200);
        match wake_action {
            WallClockAction::Reanchored { gap_secs } => {
                assert!(gap_secs > 5.0, "expected >5s sleep gap, got {gap_secs}");
            }
            other => panic!("expected Reanchored, got {other:?}"),
        }
        assert_eq!(aligner.reanchor_count(), 1);
        assert_eq!(aligner.zero_filled_frames(), 28_800);

        // After re-anchor, another 700 ms lag pads only 700 ms (33,600 frames), not 13 s!
        let post_wake = aligner.evaluate(wake_t + Duration::from_millis(700), 31_200);
        match post_wake {
            WallClockAction::PadSilence { frames, lag_ms } => {
                assert_eq!(frames, 33_600);
                assert_eq!(lag_ms, 700);
            }
            other => panic!("expected PadSilence after reanchor, got {other:?}"),
        }
    }

    #[test]
    fn wall_clock_padding_keeps_wav_duration_aligned_during_stream_gap() {
        let path = temp_wav_path("wall-clock-gap");
        let (_mic_tx, mic_rx) = create_ring_buffer(16_384);
        let (_sys_tx, sys_rx) = create_ring_buffer(16_384);

        let armed = Arc::new(AtomicBool::new(false));
        let mut cfg = MixerConfig::new(48_000, 48_000, 48_000);
        cfg.wall_clock_lag_threshold = Duration::from_millis(100);
        let handle =
            AudioMixerHandle::spawn(path.clone(), cfg, mic_rx, sys_rx, Arc::clone(&armed))
                .unwrap();

        // While disarmed, wall clock must not anchor or emit silence.
        thread::sleep(Duration::from_millis(120));
        armed.store(true, Ordering::Release);
        let started = Instant::now();
        thread::sleep(Duration::from_millis(250));
        let stats = handle.stop_and_join().unwrap();
        let wall_secs = started.elapsed().as_secs_f64();
        let _ = std::fs::remove_file(&path);

        let wav_secs = stats.frames_written as f64 / 48_000.0;
        assert!(stats.wall_clock_zero_filled_frames > 0);
        assert!(
            (wav_secs - wall_secs).abs() / wall_secs < 0.10,
            "expected wav_secs ({wav_secs:.3}) close to wall_secs ({wall_secs:.3})"
        );
    }

    #[test]
    fn mixer_handle_drop_joins_writer_and_finalizes_wav_header() {
        let path = temp_wav_path("drop-finalize");
        let (mut mic_tx, mic_rx) = create_ring_buffer(4_096);
        let (mut sys_tx, sys_rx) = create_ring_buffer(4_096);

        let frames = 1_200usize;
        let tone = sine_wave(440.0, 48_000, frames, 0.5);
        assert_eq!(mic_tx.push_slice(&tone), frames);
        assert_eq!(sys_tx.push_slice(&tone), frames);

        let armed = Arc::new(AtomicBool::new(true));
        let cfg = MixerConfig::new(48_000, 48_000, 48_000);
        {
            let handle = AudioMixerHandle::spawn(path.clone(), cfg, mic_rx, sys_rx, armed).unwrap();
            assert!(!handle.is_finished());
        }

        let (spec, left, right) = read_stereo_wav(&path);
        let _ = std::fs::remove_file(&path);
        assert_eq!(spec.channels, 2);
        assert_eq!(spec.sample_rate, 48_000);
        assert_eq!(left.len(), frames);
        assert_eq!(right.len(), frames);
    }

    #[test]
    fn riff_capacity_guard_stops_at_limit_and_leaves_valid_wav() {
        let path = temp_wav_path("riff-limit");
        let (mut mic_tx, mic_rx) = create_ring_buffer(4_096);
        let (mut sys_tx, sys_rx) = create_ring_buffer(4_096);

        let tone = sine_wave(440.0, 48_000, 250, 0.5);
        assert_eq!(mic_tx.push_slice(&tone), 250);
        assert_eq!(sys_tx.push_slice(&tone), 250);

        let cfg = MixerConfig::new(48_000, 48_000, 48_000);
        let writer = create_wav_writer(&path, cfg.target_sample_rate).unwrap();
        let armed = AtomicBool::new(true);
        let sys_rate = AtomicU64::new(48_000.0_f64.to_bits());
        let stop_flag = AtomicBool::new(true);
        let err = run_mixer_loop_with_context(
            writer,
            mic_rx,
            sys_rx,
            MixerLoopContext {
                config: cfg,
                capture_armed: &armed,
                sys_input_rate_bits: &sys_rate,
                stop_flag: &stop_flag,
                max_frames: 100,
            },
        )
        .expect_err("expected RIFF capacity limit error");
        assert!(
            err.to_string().contains("4 GiB RIFF"),
            "unexpected error message: {err}"
        );

        let (spec, left, right) = read_stereo_wav(&path);
        let _ = std::fs::remove_file(&path);
        assert_eq!(spec.channels, 2);
        assert_eq!(left.len(), 100);
        assert_eq!(right.len(), 100);
        assert_eq!(MAX_RIFF_PCM_FRAMES, (u32::MAX as u64 - 36) / 4);
    }

    #[test]
    fn dynamic_sys_rate_update_resamples_mid_stream_on_mixer_thread() {
        let path = temp_wav_path("dynamic-sys-rate");
        let (mut mic_tx, mic_rx) = create_ring_buffer(65_536);
        let (mut sys_tx, sys_rx) = create_ring_buffer(65_536);

        let armed = Arc::new(AtomicBool::new(true));
        let cfg = MixerConfig::new(48_000, 48_000, 48_000);
        let handle = AudioMixerHandle::spawn(path.clone(), cfg, mic_rx, sys_rx, armed).unwrap();

        // First 0.25 s at 48 kHz
        let mic_part1 = sine_wave(440.0, 48_000, 12_000, 0.4);
        let sys_part1 = sine_wave(660.0, 48_000, 12_000, 0.4);
        assert_eq!(mic_tx.push_slice(&mic_part1), 12_000);
        assert_eq!(sys_tx.push_slice(&sys_part1), 12_000);
        thread::sleep(Duration::from_millis(30));

        // Switch sys input rate to 24 kHz (AirPods HFP) for next 0.25 s
        handle.set_sys_input_rate_hz(24_000.0);
        thread::sleep(Duration::from_millis(20));

        let mic_part2 = sine_wave(440.0, 48_000, 12_000, 0.4);
        let sys_part2 = sine_wave(660.0, 24_000, 6_000, 0.4);
        assert_eq!(mic_tx.push_slice(&mic_part2), 12_000);
        assert_eq!(sys_tx.push_slice(&sys_part2), 6_000);

        let stats = handle.stop_and_join().unwrap();
        let (_spec, _left, right) = read_stereo_wav(&path);
        let _ = std::fs::remove_file(&path);

        assert!(
            (23_900..=24_100).contains(&stats.frames_written),
            "expected ~24000 output frames for 0.5s mixed-rate stream, got {}",
            stats.frames_written
        );
        // 660 Hz over 0.5 s = 330 cycles
        let crossings = count_rising_zero_crossings(&right);
        assert!(
            (320..=340).contains(&crossings),
            "expected ~330 cycles (660 Hz * 0.5s), got {crossings}"
        );
    }
}
