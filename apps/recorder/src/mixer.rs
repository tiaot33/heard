use crate::capture::SampleConsumer;
use anyhow::{Context, Result};
use hound::{SampleFormat, WavSpec, WavWriter};
use ringbuf::traits::Consumer;
use std::collections::VecDeque;
use std::fs::File;
use std::io::BufWriter;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::thread::{self, JoinHandle};
use std::time::Duration;

const READ_CHUNK_LEN: usize = 2048;
const POLL_INTERVAL: Duration = Duration::from_millis(5);
const DEFAULT_MAX_SKEW_MS: u32 = 100;
const MAX_RIFF_PCM_FRAMES: u64 = (u32::MAX as u64 - 36) / 4;

#[inline]
fn sanitize_sample(sample: f32) -> f32 {
    if sample.is_finite() {
        sample.clamp(-1.0, 1.0)
    } else {
        0.0
    }
}

#[derive(Debug, Clone, Copy)]
pub struct MixerConfig {
    pub target_sample_rate: u32,
    pub mic_sample_rate: u32,
    pub sys_sample_rate: u32,
    pub max_skew_frames: usize,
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
}

struct LinearResampler {
    in_rate: u32,
    out_rate: u32,
    step: f64,
    phase: f64,
    prev: Option<f32>,
}

impl LinearResampler {
    fn new(in_rate: u32, out_rate: u32) -> Self {
        let safe_in = in_rate.max(1);
        let safe_out = out_rate.max(1);
        Self {
            in_rate: safe_in,
            out_rate: safe_out,
            step: f64::from(safe_in) / f64::from(safe_out),
            phase: 0.0,
            prev: None,
        }
    }

    fn push(&mut self, input: &[f32], out: &mut VecDeque<f32>) {
        if input.is_empty() {
            return;
        }
        if self.in_rate == self.out_rate {
            out.extend(input.iter().copied().map(sanitize_sample));
            return;
        }

        let (prev, tail) = match self.prev {
            Some(prev) => (prev, input),
            None => {
                let first = sanitize_sample(input[0]);
                self.prev = Some(first);
                (first, &input[1..])
            }
        };

        let max_pos = tail.len() as f64;
        while self.phase < max_pos {
            let idx = self.phase.floor() as usize;
            let frac = (self.phase - idx as f64) as f32;
            let (s0, s1) = sample_pair(prev, tail, idx);
            out.push_back(s0 + (s1 - s0) * frac);
            self.phase += self.step;
        }

        if let Some(&last) = tail.last() {
            self.prev = Some(sanitize_sample(last));
            self.phase -= tail.len() as f64;
        }
    }

    fn flush(&mut self, out: &mut VecDeque<f32>) {
        if self.in_rate == self.out_rate {
            return;
        }
        let Some(prev) = self.prev.take() else {
            return;
        };
        while self.phase < 1.0 {
            out.push_back(prev);
            self.phase += self.step;
        }
    }
}

#[inline]
fn sample_pair(prev: f32, tail: &[f32], idx: usize) -> (f32, f32) {
    let s0 = if idx == 0 {
        prev
    } else {
        sanitize_sample(tail[idx - 1])
    };
    (s0, sanitize_sample(tail[idx]))
}

pub struct AudioMixerHandle {
    stop_flag: Arc<AtomicBool>,
    join_handle: Option<JoinHandle<Result<MixerStats>>>,
}

impl AudioMixerHandle {
    pub fn spawn(
        output_path: PathBuf,
        config: MixerConfig,
        mic_rx: SampleConsumer,
        sys_rx: SampleConsumer,
    ) -> Result<Self> {
        let writer = create_wav_writer(&output_path, config.target_sample_rate)?;
        let stop_flag = Arc::new(AtomicBool::new(false));
        let stop_flag_thread = Arc::clone(&stop_flag);

        let join_handle = thread::Builder::new()
            .name("heard-mixer-writer".to_owned())
            .spawn(move || run_mixer_loop(writer, config, mic_rx, sys_rx, &stop_flag_thread))
            .context("failed to spawn AudioMixerWriter thread")?;

        Ok(Self {
            stop_flag,
            join_handle: Some(join_handle),
        })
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

    fn finalize(self) -> Result<MixerStats> {
        self.writer
            .finalize()
            .context("failed to finalize stereo WAV header")?;
        Ok(MixerStats {
            frames_written: self.frames_written,
            mic_rms_db: compute_rms_db(self.mic_sum_sq, self.frames_written),
            sys_rms_db: compute_rms_db(self.sys_sum_sq, self.frames_written),
            mic_zero_filled_frames: self.mic_zero_filled_frames,
            sys_zero_filled_frames: self.sys_zero_filled_frames,
        })
    }
}

fn drain_consumer(
    rx: &mut SampleConsumer,
    buf: &mut [f32; READ_CHUNK_LEN],
    resampler: &mut LinearResampler,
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

fn run_mixer_loop(
    writer: WavWriter<BufWriter<File>>,
    config: MixerConfig,
    mic_rx: SampleConsumer,
    sys_rx: SampleConsumer,
    stop_flag: &AtomicBool,
) -> Result<MixerStats> {
    run_mixer_loop_with_limit(
        writer,
        config,
        mic_rx,
        sys_rx,
        stop_flag,
        MAX_RIFF_PCM_FRAMES,
    )
}

fn run_mixer_loop_with_limit(
    writer: WavWriter<BufWriter<File>>,
    config: MixerConfig,
    mut mic_rx: SampleConsumer,
    mut sys_rx: SampleConsumer,
    stop_flag: &AtomicBool,
    max_frames: u64,
) -> Result<MixerStats> {
    let mut mic_resampler = LinearResampler::new(config.mic_sample_rate, config.target_sample_rate);
    let mut sys_resampler = LinearResampler::new(config.sys_sample_rate, config.target_sample_rate);
    let mut mic_buf = [0.0f32; READ_CHUNK_LEN];
    let mut sys_buf = [0.0f32; READ_CHUNK_LEN];
    let mut state = MixerState::new(writer, config.max_skew_frames, max_frames);

    let loop_result: Result<()> = (|| {
        loop {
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
                break;
            }

            if !mic_read && !sys_read {
                thread::sleep(POLL_INTERVAL);
            }
        }
        Ok(())
    })();

    match loop_result {
        Ok(()) => state.finalize(),
        Err(err) => {
            let _ = state.writer.finalize();
            Err(err)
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
    use std::sync::atomic::AtomicU64;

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

        let cfg = MixerConfig::new(48_000, 48_000, 48_000);
        let handle = AudioMixerHandle::spawn(path_left.clone(), cfg, mic_rx, sys_rx).unwrap();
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

        let handle = AudioMixerHandle::spawn(path_right.clone(), cfg, mic_rx, sys_rx).unwrap();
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

        let cfg = MixerConfig {
            target_sample_rate: 48_000,
            mic_sample_rate: 48_000,
            sys_sample_rate: 48_000,
            max_skew_frames: 1_024,
        };
        let handle = AudioMixerHandle::spawn(path.clone(), cfg, mic_rx, sys_rx).unwrap();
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

        let cfg = MixerConfig::new(48_000, 44_100, 24_000);
        let handle = AudioMixerHandle::spawn(path.clone(), cfg, mic_rx, sys_rx).unwrap();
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

        let extreme = [-2.0e38_f32, 2.0e38_f32, f32::NAN, -2.0e38_f32];
        assert_eq!(mic_tx.push_slice(&extreme), extreme.len());

        let mut sine_with_nan = sine_wave(440.0, 48_000, 4_800, 0.5);
        sine_with_nan[100] = f32::NAN;
        sine_with_nan[200] = f32::INFINITY;
        assert_eq!(sys_tx.push_slice(&sine_with_nan), sine_with_nan.len());

        let cfg = MixerConfig::new(48_000, 24_000, 48_000);
        let handle = AudioMixerHandle::spawn(path.clone(), cfg, mic_rx, sys_rx).unwrap();
        let stats = handle.stop_and_join().unwrap();
        let (_spec, left, _right) = read_stereo_wav(&path);
        let _ = std::fs::remove_file(&path);

        assert_eq!(left[0], i16::MIN);
        assert_eq!(left[1], 0);
        assert_eq!(left[2], i16::MAX);
        assert_eq!(left[6], i16::MIN);
        assert_eq!(left[7], i16::MIN);

        assert!(stats.mic_rms_db.is_finite());
        assert!(
            stats.sys_rms_db.is_finite() && (-10.0..=-8.0).contains(&stats.sys_rms_db),
            "expected finite sys RMS near -9 dB despite NaN/Inf input, got {}",
            stats.sys_rms_db
        );
    }

    #[test]
    fn resampler_flush_emits_tail_for_constant_and_single_sample_streams() {
        let mut resampler = LinearResampler::new(24_000, 48_000);
        let mut out = VecDeque::new();
        let input = vec![0.25_f32; 24_000];
        resampler.push(&input, &mut out);
        assert_eq!(out.len(), 47_998);
        resampler.flush(&mut out);
        assert_eq!(out.len(), 48_000);
        assert!(out.iter().all(|&s| (s - 0.25).abs() < 1e-6));

        let mut single = LinearResampler::new(24_000, 48_000);
        let mut single_out = VecDeque::new();
        single.push(&[0.75_f32], &mut single_out);
        assert_eq!(single_out.len(), 0);
        single.flush(&mut single_out);
        assert_eq!(single_out.into_iter().collect::<Vec<_>>(), vec![0.75, 0.75]);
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

        let cfg = MixerConfig::new(48_000, 48_000, 48_000);
        {
            let handle = AudioMixerHandle::spawn(path.clone(), cfg, mic_rx, sys_rx).unwrap();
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
        let stop_flag = AtomicBool::new(true);
        let err = run_mixer_loop_with_limit(writer, cfg, mic_rx, sys_rx, &stop_flag, 100)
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
}
