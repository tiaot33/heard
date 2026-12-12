use anyhow::{Context, Result};
use rubato::{
    Adjustable, Async, FixedAsync, Indexing, Resampler, SincInterpolationParameters,
    SincInterpolationType, WindowFunction,
    audioadapter_buffers::direct::InterleavedSlice,
};
use std::collections::VecDeque;

pub const MIN_RESAMPLE_RATE_HZ: f64 = 4_000.0;
pub const MAX_RESAMPLE_RATE_HZ: f64 = 384_000.0;

const SINC_CHUNK_FRAMES: usize = 256;
const SINC_LEN: usize = 128;
const SINC_LEN_DECIMATE: usize = 256;
const SINC_OVERSAMPLING_FACTOR: usize = 128;
const MAX_STAGE_DECIMATION: f64 = 4.0;
const MAX_RELATIVE_RATIO: f64 = 1.25;
const IN_PLACE_RATIO_MIN: f64 = 0.90;
const IN_PLACE_RATIO_MAX: f64 = 1.10;
const IN_PLACE_DOWNSAMPLE_DRIFT_MAX: f64 = 1.01;
const PASSTHROUGH_TOLERANCE_HZ: f64 = 0.5;
const RATE_CHANGE_EPSILON_HZ: f64 = 0.05;
const MAX_FLUSH_ZERO_PUMPS: usize = 64;

#[inline]
pub fn sanitize_sample(sample: f32) -> f32 {
    if sample.is_finite() {
        sample.clamp(-1.0, 1.0)
    } else {
        0.0
    }
}

struct SincEngine {
    resampler: Async<f32>,
    base_ratio: f64,
    current_ratio: f64,
    input_buf: Vec<f32>,
    output_buf: Vec<f32>,
    zero_buf: Vec<f32>,
    startup_delay_remaining: usize,
    input_frames_pushed: u64,
    expected_output_frames: f64,
    output_frames_emitted: u64,
}

impl SincEngine {
    fn new(in_rate: f64, out_rate: f64) -> Result<Self> {
        let ratio = out_rate / in_rate;
        let sinc_len = if ratio < 0.5 {
            SINC_LEN_DECIMATE
        } else {
            SINC_LEN
        };
        let params = SincInterpolationParameters::new(sinc_len, WindowFunction::BlackmanHarris2)
            .oversampling_factor(SINC_OVERSAMPLING_FACTOR)
            .interpolation(SincInterpolationType::Cubic);
        let resampler = Async::<f32>::new_sinc(
            ratio,
            MAX_RELATIVE_RATIO,
            &params,
            SINC_CHUNK_FRAMES,
            1,
            FixedAsync::Input,
        )
        .context("failed to construct rubato Async sinc resampler")?;

        let max_in = resampler.input_frames_max().max(SINC_CHUNK_FRAMES);
        let max_out = resampler.output_frames_max().max(1);
        let startup_delay_remaining = resampler.output_delay();

        Ok(Self {
            resampler,
            base_ratio: ratio,
            current_ratio: ratio,
            input_buf: Vec::with_capacity(max_in * 2),
            output_buf: vec![0.0; max_out],
            zero_buf: vec![0.0; max_in],
            startup_delay_remaining,
            input_frames_pushed: 0,
            expected_output_frames: 0.0,
            output_frames_emitted: 0,
        })
    }

    fn can_adjust_in_place(&self, new_ratio: f64) -> bool {
        let rel = new_ratio / self.base_ratio;
        if new_ratio >= 1.0 && self.base_ratio >= 1.0 {
            (IN_PLACE_RATIO_MIN..=IN_PLACE_RATIO_MAX).contains(&rel)
        } else if new_ratio >= self.base_ratio {
            (1.0..=IN_PLACE_DOWNSAMPLE_DRIFT_MAX).contains(&rel)
        } else {
            false
        }
    }

    fn has_buffered_frames(&self) -> bool {
        self.input_frames_pushed > 0
    }

    fn set_ratio_in_place(&mut self, new_ratio: f64) -> Result<()> {
        self.resampler
            .set_resample_ratio(new_ratio, true)
            .context("failed to update rubato resample ratio")?;
        self.current_ratio = new_ratio;
        let needed_out = self.resampler.output_frames_max();
        if self.output_buf.len() < needed_out {
            self.output_buf.resize(needed_out, 0.0);
        }
        Ok(())
    }

    fn push(&mut self, input: &[f32], out: &mut VecDeque<f32>) {
        if input.is_empty() {
            return;
        }
        self.input_buf.extend(input.iter().copied().map(sanitize_sample));
        self.input_frames_pushed += input.len() as u64;
        self.expected_output_frames += (input.len() as f64) * self.current_ratio;

        let mut consumed = 0usize;
        loop {
            let needed = self.resampler.input_frames_next();
            if self.input_buf.len() - consumed < needed {
                break;
            }
            if let Some(nbr_out) =
                self.process_chunk_from_internal_buf(consumed, needed, None)
            {
                self.emit_trimmed_output(nbr_out, None, out);
            }
            consumed += needed;
        }

        if consumed > 0 {
            self.input_buf.drain(..consumed);
        }
    }

    fn flush(&mut self, out: &mut VecDeque<f32>) {
        if self.input_frames_pushed == 0 {
            self.reset_segment();
            return;
        }

        let target_frames = self.expected_output_frames.round().max(1.0) as u64;

        if !self.input_buf.is_empty() {
            let needed = self.resampler.input_frames_next();
            let valid = self.input_buf.len().min(needed);
            if self.input_buf.len() < needed {
                self.input_buf.resize(needed, 0.0);
            }
            let indexing = Indexing::new().partial_len(valid);
            let nbr_out = self.process_chunk_from_internal_buf(0, needed, Some(&indexing));
            if let Some(nbr_out) = nbr_out {
                let remaining_cap = target_frames.saturating_sub(self.output_frames_emitted);
                self.emit_trimmed_output(nbr_out, Some(remaining_cap as usize), out);
            }
            self.input_buf.clear();
        }

        let zero_indexing = Indexing::new().partial_len(0);
        for _ in 0..MAX_FLUSH_ZERO_PUMPS {
            if self.output_frames_emitted >= target_frames {
                break;
            }
            let needed = self.resampler.input_frames_next();
            if self.zero_buf.len() < needed {
                self.zero_buf.resize(needed, 0.0);
            }
            let nbr_out = self.process_zero_chunk(needed, &zero_indexing);
            let Some(nbr_out) = nbr_out else {
                break;
            };
            let remaining_cap = target_frames.saturating_sub(self.output_frames_emitted);
            let before = self.output_frames_emitted;
            self.emit_trimmed_output(nbr_out, Some(remaining_cap as usize), out);
            if nbr_out == 0 && self.output_frames_emitted == before {
                break;
            }
        }

        self.reset_segment();
    }

    fn reset_segment(&mut self) {
        self.resampler.reset();
        if (self.current_ratio - self.base_ratio).abs() > f64::EPSILON {
            let _ = self.resampler.set_resample_ratio(self.current_ratio, false);
        }
        let needed_out = self.resampler.output_frames_max();
        if self.output_buf.len() < needed_out {
            self.output_buf.resize(needed_out, 0.0);
        }
        self.input_buf.clear();
        self.startup_delay_remaining = self.resampler.output_delay();
        self.input_frames_pushed = 0;
        self.expected_output_frames = 0.0;
        self.output_frames_emitted = 0;
    }

    fn process_chunk_from_internal_buf(
        &mut self,
        start: usize,
        needed: usize,
        indexing: Option<&Indexing>,
    ) -> Option<usize> {
        let needed_out = self.resampler.output_frames_next();
        if self.output_buf.len() < needed_out {
            self.output_buf.resize(needed_out, 0.0);
        }
        let in_adapter =
            InterleavedSlice::new(&self.input_buf[start..start + needed], 1, needed).ok()?;
        let mut out_adapter =
            InterleavedSlice::new_mut(&mut self.output_buf[..needed_out], 1, needed_out).ok()?;
        let (_nbr_in, nbr_out) = self
            .resampler
            .process_into_buffer(&in_adapter, &mut out_adapter, indexing)
            .ok()?;
        Some(nbr_out)
    }

    fn process_zero_chunk(&mut self, needed: usize, indexing: &Indexing) -> Option<usize> {
        let needed_out = self.resampler.output_frames_next();
        if self.output_buf.len() < needed_out {
            self.output_buf.resize(needed_out, 0.0);
        }
        let in_adapter = InterleavedSlice::new(&self.zero_buf[..needed], 1, needed).ok()?;
        let mut out_adapter =
            InterleavedSlice::new_mut(&mut self.output_buf[..needed_out], 1, needed_out).ok()?;
        let (_nbr_in, nbr_out) = self
            .resampler
            .process_into_buffer(&in_adapter, &mut out_adapter, Some(indexing))
            .ok()?;
        Some(nbr_out)
    }

    fn emit_trimmed_output(
        &mut self,
        nbr_out: usize,
        max_emit: Option<usize>,
        out: &mut VecDeque<f32>,
    ) {
        let skip = self.startup_delay_remaining.min(nbr_out);
        self.startup_delay_remaining -= skip;

        let available = nbr_out - skip;
        let to_emit = match max_emit {
            Some(cap) => available.min(cap),
            None => available,
        };

        for &sample in &self.output_buf[skip..skip + to_emit] {
            out.push_back(sanitize_sample(sample));
        }
        self.output_frames_emitted += to_emit as u64;
    }
}

struct CascadeSincEngine {
    stages: Vec<SincEngine>,
    stage_queues: Vec<VecDeque<f32>>,
    scratch: Vec<f32>,
}

impl CascadeSincEngine {
    fn new(in_rate: f64, out_rate: f64) -> Result<Self> {
        let decimation = in_rate / out_rate;
        let stage_count = (decimation.ln() / MAX_STAGE_DECIMATION.ln()).ceil().max(2.0) as usize;
        let step = decimation.powf(1.0 / stage_count as f64);

        let mut stages = Vec::with_capacity(stage_count);
        let mut cur_in = in_rate;
        for idx in 0..stage_count {
            let cur_out = if idx + 1 == stage_count {
                out_rate
            } else {
                cur_in / step
            };
            stages.push(SincEngine::new(cur_in, cur_out)?);
            cur_in = cur_out;
        }

        let stage_queues = (0..stage_count.saturating_sub(1))
            .map(|_| VecDeque::new())
            .collect();

        Ok(Self {
            stages,
            stage_queues,
            scratch: Vec::new(),
        })
    }

    fn has_buffered_frames(&self) -> bool {
        self.stages.iter().any(SincEngine::has_buffered_frames)
            || self.stage_queues.iter().any(|q| !q.is_empty())
    }

    fn push(&mut self, input: &[f32], out: &mut VecDeque<f32>) {
        if input.is_empty() {
            return;
        }
        let last_idx = self.stages.len() - 1;
        self.stages[0].push(input, &mut self.stage_queues[0]);

        for idx in 1..self.stages.len() {
            let prev_queue = &mut self.stage_queues[idx - 1];
            if prev_queue.is_empty() {
                continue;
            }
            self.scratch.clear();
            self.scratch.extend(prev_queue.drain(..));
            if idx == last_idx {
                self.stages[idx].push(&self.scratch, out);
            } else {
                self.stages[idx].push(&self.scratch, &mut self.stage_queues[idx]);
            }
        }
    }

    fn flush(&mut self, out: &mut VecDeque<f32>) {
        let last_idx = self.stages.len() - 1;
        self.stages[0].flush(&mut self.stage_queues[0]);

        for idx in 1..self.stages.len() {
            let prev_queue = &mut self.stage_queues[idx - 1];
            self.scratch.clear();
            self.scratch.extend(prev_queue.drain(..));
            if idx == last_idx {
                if !self.scratch.is_empty() {
                    self.stages[idx].push(&self.scratch, out);
                }
                self.stages[idx].flush(out);
            } else {
                if !self.scratch.is_empty() {
                    self.stages[idx].push(&self.scratch, &mut self.stage_queues[idx]);
                }
                self.stages[idx].flush(&mut self.stage_queues[idx]);
            }
        }
        self.scratch.clear();
    }
}

enum ResamplerMode {
    Passthrough,
    Sinc(Box<SincEngine>),
    Cascade(Box<CascadeSincEngine>),
}

pub struct MonoResampler {
    in_rate: f64,
    out_rate: f64,
    mode: ResamplerMode,
}

impl MonoResampler {
    pub fn new(in_rate: f64, out_rate: f64) -> Result<Self> {
        let in_rate = validate_rate(in_rate, "input")?;
        let out_rate = validate_rate(out_rate, "output")?;
        let mode = build_mode(in_rate, out_rate)?;
        Ok(Self {
            in_rate,
            out_rate,
            mode,
        })
    }

    pub fn input_rate(&self) -> f64 {
        self.in_rate
    }

    pub fn has_buffered_frames(&self) -> bool {
        match &self.mode {
            ResamplerMode::Passthrough => false,
            ResamplerMode::Sinc(engine) => engine.has_buffered_frames(),
            ResamplerMode::Cascade(engine) => engine.has_buffered_frames(),
        }
    }

    pub fn set_input_rate(&mut self, new_in_rate: f64, out: &mut VecDeque<f32>) -> Result<bool> {
        if !new_in_rate.is_finite()
            || !(MIN_RESAMPLE_RATE_HZ..=MAX_RESAMPLE_RATE_HZ).contains(&new_in_rate)
        {
            return Ok(false);
        }
        if (new_in_rate - self.in_rate).abs() < RATE_CHANGE_EPSILON_HZ {
            return Ok(false);
        }

        let target_is_passthrough = (new_in_rate - self.out_rate).abs() <= PASSTHROUGH_TOLERANCE_HZ;
        let new_ratio = self.out_rate / new_in_rate;

        if !target_is_passthrough
            && let ResamplerMode::Sinc(engine) = &mut self.mode
            && engine.can_adjust_in_place(new_ratio)
        {
            engine.set_ratio_in_place(new_ratio)?;
            self.in_rate = new_in_rate;
            return Ok(true);
        }

        self.flush(out);
        self.mode = build_mode(new_in_rate, self.out_rate)?;
        self.in_rate = new_in_rate;
        Ok(true)
    }

    pub fn push(&mut self, input: &[f32], out: &mut VecDeque<f32>) {
        if input.is_empty() {
            return;
        }
        match &mut self.mode {
            ResamplerMode::Passthrough => {
                out.extend(input.iter().copied().map(sanitize_sample));
            }
            ResamplerMode::Sinc(engine) => engine.push(input, out),
            ResamplerMode::Cascade(engine) => engine.push(input, out),
        }
    }

    pub fn flush(&mut self, out: &mut VecDeque<f32>) {
        match &mut self.mode {
            ResamplerMode::Passthrough => {}
            ResamplerMode::Sinc(engine) => engine.flush(out),
            ResamplerMode::Cascade(engine) => engine.flush(out),
        }
    }
}

fn validate_rate(rate: f64, label: &str) -> Result<f64> {
    if !rate.is_finite() || !(MIN_RESAMPLE_RATE_HZ..=MAX_RESAMPLE_RATE_HZ).contains(&rate) {
        anyhow::bail!(
            "{label} sample rate must be finite and within {MIN_RESAMPLE_RATE_HZ}..={MAX_RESAMPLE_RATE_HZ} Hz (got {rate})"
        );
    }
    Ok(rate)
}

fn build_mode(in_rate: f64, out_rate: f64) -> Result<ResamplerMode> {
    if (in_rate - out_rate).abs() <= PASSTHROUGH_TOLERANCE_HZ {
        Ok(ResamplerMode::Passthrough)
    } else if in_rate / out_rate > MAX_STAGE_DECIMATION {
        Ok(ResamplerMode::Cascade(Box::new(CascadeSincEngine::new(
            in_rate, out_rate,
        )?)))
    } else {
        Ok(ResamplerMode::Sinc(Box::new(SincEngine::new(
            in_rate, out_rate,
        )?)))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::f32::consts::TAU;

    fn sine_wave(freq_hz: f32, sample_rate: f64, frames: usize, amp: f32) -> Vec<f32> {
        (0..frames)
            .map(|i| amp * (TAU * freq_hz * (i as f32) / (sample_rate as f32)).sin())
            .collect()
    }

    fn count_rising_zero_crossings(samples: &[f32]) -> usize {
        samples
            .windows(2)
            .filter(|w| w[0] <= 0.0 && w[1] > 0.0)
            .count()
    }

    #[test]
    fn resamples_24khz_and_44100hz_to_48khz_with_accurate_ratio_and_pitch() {
        for &(in_rate, freq_hz) in &[(24_000.0, 660.0_f32), (44_100.0, 440.0_f32), (16_000.0, 500.0_f32)] {
            let mut resampler = MonoResampler::new(in_rate, 48_000.0).unwrap();
            let mut out = VecDeque::new();
            let input = sine_wave(freq_hz, in_rate, in_rate as usize, 0.5);

            for chunk in input.chunks(512) {
                resampler.push(chunk, &mut out);
            }
            resampler.flush(&mut out);

            assert!(
                (47_990..=48_010).contains(&out.len()),
                "expected ~48000 frames from {in_rate}Hz, got {}",
                out.len()
            );

            let samples: Vec<f32> = out.into_iter().collect();
            assert!(samples.iter().all(|s| s.is_finite() && s.abs() <= 1.0));
            let measured_hz = count_rising_zero_crossings(&samples) as f32;
            assert!(
                (measured_hz - freq_hz).abs() <= 3.0,
                "expected ~{freq_hz} Hz from {in_rate}Hz, measured {measured_hz} Hz"
            );
        }
    }

    #[test]
    fn supports_mid_stream_rate_switch_from_48khz_to_24khz_to_16khz_and_back() {
        let mut resampler = MonoResampler::new(48_000.0, 48_000.0).unwrap();
        let mut out = VecDeque::new();

        // 0.5 s at 48 kHz (passthrough)
        resampler.push(&sine_wave(440.0, 48_000.0, 24_000, 0.5), &mut out);
        assert_eq!(out.len(), 24_000);

        // Switch to 24 kHz (AirPods HFP) for 0.5 s -> should add ~24,000 output frames
        assert!(resampler.set_input_rate(24_000.0, &mut out).unwrap());
        resampler.push(&sine_wave(440.0, 24_000.0, 12_000, 0.5), &mut out);

        // Small empirical drift adjustment around 24 kHz (in-place ratio ramp)
        assert!(resampler.set_input_rate(24_240.0, &mut out).unwrap());
        resampler.push(&sine_wave(440.0, 24_240.0, 12_120, 0.5), &mut out);

        // Switch to 16 kHz for 0.5 s -> should flush previous and add ~24,000 output frames
        assert!(resampler.set_input_rate(16_000.0, &mut out).unwrap());
        resampler.push(&sine_wave(440.0, 16_000.0, 8_000, 0.5), &mut out);

        // Switch back to 48 kHz passthrough for 0.5 s
        assert!(resampler.set_input_rate(48_000.0, &mut out).unwrap());
        resampler.push(&sine_wave(440.0, 48_000.0, 24_000, 0.5), &mut out);
        resampler.flush(&mut out);

        // Total duration = 2.5 s -> 120,000 frames at 48 kHz
        let total = out.len();
        assert!(
            (119_500..=120_500).contains(&total),
            "expected ~120000 output frames for 2.5s multi-rate stream, got {total}"
        );

        let samples: Vec<f32> = out.into_iter().collect();
        assert!(samples.iter().all(|s| s.is_finite() && s.abs() <= 1.0));
        // 440 Hz over 2.5 s = 1100 cycles (no 2x chipmunk speedup)
        let crossings = count_rising_zero_crossings(&samples);
        assert!(
            (1_080..=1_120).contains(&crossings),
            "expected ~1100 cycles (440 Hz * 2.5 s), got {crossings}"
        );
    }

    #[test]
    fn sanitizes_nan_inf_and_out_of_range_inputs_without_corrupting_output() {
        let mut resampler = MonoResampler::new(24_000.0, 48_000.0).unwrap();
        let mut out = VecDeque::new();
        let mut input = sine_wave(440.0, 24_000.0, 4_800, 0.5);
        input[10] = f32::NAN;
        input[20] = f32::INFINITY;
        input[30] = f32::NEG_INFINITY;
        input[40] = 2.0e38;
        input[50] = -2.0e38;

        resampler.push(&input, &mut out);
        resampler.flush(&mut out);

        assert_eq!(out.len(), 9_600);
        assert!(out.iter().all(|s| s.is_finite() && s.abs() <= 1.0));
        // Verify ignoring invalid dynamic rate updates never panics or alters rate
        assert!(!resampler.set_input_rate(f64::NAN, &mut out).unwrap());
        assert!(!resampler.set_input_rate(-100.0, &mut out).unwrap());
        assert!(!resampler.set_input_rate(1_000_000.0, &mut out).unwrap());
        assert_eq!(resampler.input_rate(), 24_000.0);
    }

    #[test]
    fn flush_drains_short_and_constant_streams_accurately() {
        let mut resampler = MonoResampler::new(24_000.0, 48_000.0).unwrap();
        let mut out = VecDeque::new();
        let input = vec![0.25_f32; 2_400];
        resampler.push(&input, &mut out);
        assert!(out.len() < 4_800);
        resampler.flush(&mut out);
        assert_eq!(out.len(), 4_800);

        let middle = &out.make_contiguous()[500..4_300];
        assert!(middle.iter().all(|&s| (s - 0.25).abs() < 1e-2));

        let mut short = MonoResampler::new(24_000.0, 48_000.0).unwrap();
        let mut short_out = VecDeque::new();
        short.push(&[0.5_f32, 0.5, 0.5, 0.5], &mut short_out);
        short.flush(&mut short_out);
        assert_eq!(short_out.len(), 8);
        assert!(short_out.iter().all(|s| s.is_finite() && s.abs() <= 1.0));
    }

    fn measure_tone_amplitude(samples: &[f32], freq_hz: f64, sample_rate: f64) -> f64 {
        let n = samples.len();
        if n == 0 {
            return 0.0;
        }
        let mut re = 0.0f64;
        let mut im = 0.0f64;
        for (i, &s) in samples.iter().enumerate() {
            let phase = std::f64::consts::TAU * freq_hz * (i as f64) / sample_rate;
            re += f64::from(s) * phase.cos();
            im -= f64::from(s) * phase.sin();
        }
        2.0 * (re * re + im * im).sqrt() / (n as f64)
    }

    #[test]
    fn flush_preserves_in_place_adjusted_ratio() {
        let mut resampler = MonoResampler::new(24_000.0, 48_000.0).unwrap();
        let mut out = VecDeque::new();
        assert!(resampler.set_input_rate(22_000.0, &mut out).unwrap());
        resampler.flush(&mut out);
        out.clear();

        let input = sine_wave(440.0, 22_000.0, 22_000, 0.5);
        for chunk in input.chunks(512) {
            resampler.push(chunk, &mut out);
        }
        resampler.flush(&mut out);

        assert_eq!(out.len(), 48_000);
        let samples: Vec<f32> = out.into_iter().collect();
        let measured_hz = count_rising_zero_crossings(&samples) as f32;
        assert!(
            (measured_hz - 440.0).abs() <= 3.0,
            "expected ~440 Hz after flush at 22 kHz, measured {measured_hz} Hz"
        );
        let tail_max = samples[samples.len() - 3_800..]
            .iter()
            .fold(0.0_f32, |acc, &s| acc.max(s.abs()));
        assert!(
            tail_max > 0.35,
            "expected continuous tone through tail after flush, got max amp {tail_max}"
        );
    }

    #[test]
    fn dynamic_downsampling_rebuilds_anti_aliasing_filter() {
        let mut switched = MonoResampler::new(44_100.0, 32_000.0).unwrap();
        let mut fresh = MonoResampler::new(48_000.0, 32_000.0).unwrap();
        let mut switched_out = VecDeque::new();
        let mut fresh_out = VecDeque::new();

        assert!(switched.set_input_rate(48_000.0, &mut switched_out).unwrap());
        switched_out.clear();

        let input = sine_wave(16_200.0, 48_000.0, 48_000, 0.5);
        for chunk in input.chunks(512) {
            switched.push(chunk, &mut switched_out);
            fresh.push(chunk, &mut fresh_out);
        }
        switched.flush(&mut switched_out);
        fresh.flush(&mut fresh_out);

        let sw: Vec<f32> = switched_out.into_iter().collect();
        let fr: Vec<f32> = fresh_out.into_iter().collect();
        let sw_alias = measure_tone_amplitude(&sw[8_000..24_000], 15_800.0, 32_000.0);
        let fr_alias = measure_tone_amplitude(&fr[8_000..24_000], 15_800.0, 32_000.0);
        assert!(
            sw_alias < 0.002 && (sw_alias - fr_alias).abs() < 1e-4,
            "expected switched downsampler alias ({sw_alias}) to match fresh ({fr_alias})"
        );
    }

    #[test]
    fn large_decimation_384khz_to_8khz_suppresses_aliasing() {
        let mut resampler = MonoResampler::new(384_000.0, 8_000.0).unwrap();
        let mut out = VecDeque::new();
        let input = sine_wave(6_000.0, 384_000.0, 384_000, 0.5);
        for chunk in input.chunks(1024) {
            resampler.push(chunk, &mut out);
        }
        resampler.flush(&mut out);

        assert!(
            (7_990..=8_010).contains(&out.len()),
            "expected ~8000 frames for 1s 384k->8k, got {}",
            out.len()
        );
        let samples: Vec<f32> = out.into_iter().collect();
        let alias_amp = measure_tone_amplitude(&samples[2_000..6_000], 2_000.0, 8_000.0);
        assert!(
            alias_amp < 0.005,
            "expected >40 dB stopband attenuation (<0.005 amp) for 6 kHz at 384k->8k, got {alias_amp}"
        );
    }
}
