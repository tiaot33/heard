use crate::capture::SampleConsumer;
use crate::capture::resampler::{MonoResampler, sanitize_sample};
use crate::chunker::{
    ChunkedSessionConfig, ChunkedSessionWriter, RiffCapacityLimitError, SealedSession,
    StagedSessionForSeal,
};
use crate::cli::AudioCodec;
use crate::meta::now_utc;
use crate::preroll::PreRollBuffer;
use anyhow::{Context, Result};
use hound::{SampleFormat, WavSpec, WavWriter};
use ringbuf::traits::{Consumer, Observer};
use std::collections::VecDeque;
use std::fs::File;
use std::io::BufWriter;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::mpsc::{self, Receiver, SyncSender};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

const READ_CHUNK_LEN: usize = 2048;
const POLL_INTERVAL: Duration = Duration::from_millis(5);
const CONTROL_CHANNEL_CAPACITY: usize = 256;
pub(crate) const DEFAULT_MAX_SKEW_MS: u32 = 100;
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

#[derive(Debug)]
pub struct MixerStats {
    pub frames_written: u64,
    pub preroll_frames_flushed: u64,
    pub wav_created: bool,
    pub mic_rms_db: f64,
    pub sys_rms_db: f64,
    pub mic_zero_filled_frames: u64,
    pub sys_zero_filled_frames: u64,
    pub wall_clock_zero_filled_frames: u64,
    pub wall_clock_reanchors: u64,
    pub sealed_session: Option<SealedSession>,
    pub pending_seal: Option<StagedSessionForSeal>,
}

#[derive(Debug, Clone)]
pub enum RecordingTarget {
    SingleFile(PathBuf),
    Chunked(ChunkedSessionConfig),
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
    in_silence_gap: bool,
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
            in_silence_gap: false,
            zero_filled_frames: 0,
            reanchor_count: 0,
        }
    }

    pub fn is_anchored(&self) -> bool {
        self.anchor_time.is_some()
    }

    pub fn in_silence_gap(&self) -> bool {
        self.in_silence_gap
    }

    pub fn anchor(&mut self, now: Instant, frames_written: u64) {
        self.anchor_time = Some(now);
        self.anchor_frames = frames_written;
        self.last_tick = Some(now);
        self.in_silence_gap = false;
    }

    pub fn reset_for_recording(&mut self, now: Instant, timeline_frames: u64) {
        self.zero_filled_frames = 0;
        self.reanchor_count = 0;
        self.in_silence_gap = false;
        if self.anchor_time.is_some() {
            self.anchor_time = Some(now);
            self.anchor_frames = timeline_frames;
            self.last_tick = Some(now);
        } else {
            self.anchor_frames = timeline_frames;
            self.last_tick = None;
        }
    }

    pub fn zero_filled_frames(&self) -> u64 {
        self.zero_filled_frames
    }

    pub fn reanchor_count(&self) -> u64 {
        self.reanchor_count
    }

    pub fn would_pad(&self, now: Instant, frames_written: u64) -> bool {
        let Some(anchor) = self.anchor_time else {
            return false;
        };
        if let Some(prev_tick) = self.last_tick
            && now.saturating_duration_since(prev_tick) > self.sleep_jump_threshold
        {
            return false;
        }
        let elapsed = now.saturating_duration_since(anchor);
        let rate = f64::from(self.target_sample_rate);
        let expected_total = self
            .anchor_frames
            .saturating_add((elapsed.as_secs_f64() * rate).round() as u64);
        let lag_frames = expected_total.saturating_sub(frames_written);
        let sleep_threshold_frames =
            ((self.sleep_jump_threshold.as_secs_f64() * rate).round() as u64).max(1);
        let lag_threshold_frames =
            ((self.lag_threshold.as_secs_f64() * rate).round() as u64).max(1);
        lag_frames > lag_threshold_frames && lag_frames <= sleep_threshold_frames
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
            self.in_silence_gap = true;
            return WallClockAction::PadSilence { frames, lag_ms };
        }

        WallClockAction::Aligned
    }

    pub fn align_on_resume(&mut self, now: Instant, frames_written: u64) -> WallClockAction {
        self.in_silence_gap = false;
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
        let expected_total = self
            .anchor_frames
            .saturating_add((elapsed.as_secs_f64() * rate).round() as u64);
        let lag_frames = expected_total.saturating_sub(frames_written);

        let sleep_threshold_frames =
            ((self.sleep_jump_threshold.as_secs_f64() * rate).round() as u64).max(1);
        if lag_frames > sleep_threshold_frames {
            let gap_secs = lag_frames as f64 / rate;
            self.reanchor_internal(now, frames_written);
            return WallClockAction::Reanchored { gap_secs };
        }
        if lag_frames == 0 {
            return WallClockAction::Aligned;
        }
        let frames = usize::try_from(lag_frames).unwrap_or(usize::MAX);
        let lag_ms = ((lag_frames as f64 / rate) * 1000.0).round() as u64;
        self.zero_filled_frames = self.zero_filled_frames.saturating_add(frames as u64);
        WallClockAction::PadSilence { frames, lag_ms }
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
        self.in_silence_gap = false;
        self.reanchor_count = self.reanchor_count.saturating_add(1);
    }
}

enum MixerControlMsg {
    SetSysRateAt {
        sample_offset: u64,
        rate_hz: f64,
    },
    TapRecoveryStarted,
    SwitchSysStream {
        consumer: SampleConsumer,
        input_rate_hz: f64,
    },
    SwitchMicStream {
        consumer: SampleConsumer,
        input_rate_hz: f64,
    },
    PromoteToRecording {
        target: RecordingTarget,
        cancel_flag: Option<Arc<AtomicBool>>,
        ack: SyncSender<Result<Option<u64>>>,
    },
}

pub struct AudioMixerHandle {
    stop_flag: Arc<AtomicBool>,
    defer_seal: Arc<AtomicBool>,
    frames_written_live: Arc<AtomicU64>,
    ctrl_tx: SyncSender<MixerControlMsg>,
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
        Self::spawn_with_sink(
            MixerSink::Recording(RecordingSink::SingleFile(writer)),
            config,
            mic_rx,
            sys_rx,
            capture_armed,
        )
    }

    pub fn spawn_chunked(
        session_config: ChunkedSessionConfig,
        config: MixerConfig,
        mic_rx: SampleConsumer,
        sys_rx: SampleConsumer,
        capture_armed: Arc<AtomicBool>,
    ) -> Result<Self> {
        let writer = ChunkedSessionWriter::create(session_config)?;
        Self::spawn_with_sink(
            MixerSink::Recording(RecordingSink::Chunked(Box::new(writer))),
            config,
            mic_rx,
            sys_rx,
            capture_armed,
        )
    }

    pub fn spawn_standby(
        preroll_secs: u32,
        config: MixerConfig,
        mic_rx: SampleConsumer,
        sys_rx: SampleConsumer,
        capture_armed: Arc<AtomicBool>,
    ) -> Result<Self> {
        let preroll = PreRollBuffer::for_duration(config.target_sample_rate, preroll_secs);
        eprintln!(
            "mixer: standby pre-roll initialized (capacity_frames={}, memory_bytes={})",
            preroll.capacity_frames(),
            preroll.memory_bytes(),
        );
        Self::spawn_with_sink(
            MixerSink::Standby(preroll),
            config,
            mic_rx,
            sys_rx,
            capture_armed,
        )
    }

    fn spawn_with_sink(
        sink: MixerSink,
        config: MixerConfig,
        mic_rx: SampleConsumer,
        sys_rx: SampleConsumer,
        capture_armed: Arc<AtomicBool>,
    ) -> Result<Self> {
        let stop_flag = Arc::new(AtomicBool::new(false));
        let stop_flag_thread = Arc::clone(&stop_flag);
        let defer_seal = Arc::new(AtomicBool::new(false));
        let defer_seal_thread = Arc::clone(&defer_seal);
        let frames_written_live = Arc::new(AtomicU64::new(0));
        let frames_written_thread = Arc::clone(&frames_written_live);
        let (ctrl_tx, ctrl_rx) = mpsc::sync_channel(CONTROL_CHANNEL_CAPACITY);

        let join_handle = thread::Builder::new()
            .name("heard-mixer-writer".to_owned())
            .spawn(move || {
                let max_frames = sink.max_frames();
                let ctx = MixerLoopContext {
                    config,
                    capture_armed: &capture_armed,
                    ctrl_rx,
                    stop_flag: &stop_flag_thread,
                    defer_seal: Some(&defer_seal_thread),
                    frames_written_live: Some(&frames_written_thread),
                    max_frames,
                };
                run_mixer_loop_with_context(sink, mic_rx, sys_rx, ctx)
            })
            .context("failed to spawn AudioMixerWriter thread")?;

        Ok(Self {
            stop_flag,
            defer_seal,
            frames_written_live,
            ctrl_tx,
            join_handle: Some(join_handle),
        })
    }

    pub fn frames_written(&self) -> u64 {
        self.frames_written_live.load(Ordering::Relaxed)
    }

    pub fn promote_to_target_cancellable(
        &self,
        target: RecordingTarget,
        cancel_flag: Arc<AtomicBool>,
    ) -> Result<Option<u64>> {
        if cancel_flag.load(Ordering::Acquire) || self.stop_flag.load(Ordering::Acquire) {
            return Ok(None);
        }
        let (ack_tx, ack_rx) = mpsc::sync_channel(1);
        self.ctrl_tx
            .send(MixerControlMsg::PromoteToRecording {
                target,
                cancel_flag: Some(cancel_flag),
                ack: ack_tx,
            })
            .map_err(|_| anyhow::anyhow!("mixer control channel closed before promotion"))?;
        ack_rx
            .recv()
            .map_err(|_| anyhow::anyhow!("mixer thread exited before acknowledging promotion"))?
    }

    pub fn promote_to_recording_cancellable(
        &self,
        output_path: PathBuf,
        cancel_flag: Arc<AtomicBool>,
    ) -> Result<Option<u64>> {
        self.promote_to_target_cancellable(RecordingTarget::SingleFile(output_path), cancel_flag)
    }

    pub fn promote_to_chunked_cancellable(
        &self,
        session_config: ChunkedSessionConfig,
        cancel_flag: Arc<AtomicBool>,
    ) -> Result<Option<u64>> {
        self.promote_to_target_cancellable(RecordingTarget::Chunked(session_config), cancel_flag)
    }

    #[cfg(test)]
    pub fn promote_to_recording(&self, output_path: PathBuf) -> Result<u64> {
        let (ack_tx, ack_rx) = mpsc::sync_channel(1);
        self.ctrl_tx
            .send(MixerControlMsg::PromoteToRecording {
                target: RecordingTarget::SingleFile(output_path),
                cancel_flag: None,
                ack: ack_tx,
            })
            .map_err(|_| anyhow::anyhow!("mixer control channel closed before promotion"))?;
        let res = ack_rx
            .recv()
            .map_err(|_| anyhow::anyhow!("mixer thread exited before acknowledging promotion"))??;
        res.ok_or_else(|| anyhow::anyhow!("promotion was cancelled before WAV creation"))
    }

    pub fn set_sys_input_rate_hz_at(&self, sample_offset: u64, rate_hz: f64) {
        if rate_hz.is_finite() && rate_hz > 0.0 {
            let _ = self.ctrl_tx.send(MixerControlMsg::SetSysRateAt {
                sample_offset,
                rate_hz,
            });
        }
    }

    pub fn notify_tap_recovery_started(&self) {
        let _ = self.ctrl_tx.send(MixerControlMsg::TapRecoveryStarted);
    }

    pub fn switch_sys_stream(&self, consumer: SampleConsumer, input_rate_hz: f64) {
        if input_rate_hz.is_finite() && input_rate_hz > 0.0 {
            let _ = self.ctrl_tx.send(MixerControlMsg::SwitchSysStream {
                consumer,
                input_rate_hz,
            });
        }
    }

    pub fn switch_mic_stream(&self, consumer: SampleConsumer, input_rate_hz: f64) {
        if input_rate_hz.is_finite() && input_rate_hz > 0.0 {
            let _ = self.ctrl_tx.send(MixerControlMsg::SwitchMicStream {
                consumer,
                input_rate_hz,
            });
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

    /// Stops the mixer thread and finalizes only the active staging chunk WAV
    /// and `session.json`, returning [`MixerStats::pending_seal`] so heavy
    /// WAV merge or Ogg Opus compression can run on a background thread without
    /// blocking the daemon control loop or standby pre-roll restart.
    pub fn stop_and_join_deferred(self) -> Result<MixerStats> {
        self.defer_seal.store(true, Ordering::Release);
        self.stop_and_join()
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

enum RecordingSink {
    SingleFile(WavWriter<BufWriter<File>>),
    Chunked(Box<ChunkedSessionWriter>),
}

impl RecordingSink {
    fn from_target(target: RecordingTarget, sample_rate: u32) -> Result<Self> {
        match target {
            RecordingTarget::SingleFile(path) => {
                Ok(Self::SingleFile(create_wav_writer(&path, sample_rate)?))
            }
            RecordingTarget::Chunked(mut cfg) => {
                cfg.sample_rate_hz = sample_rate;
                Ok(Self::Chunked(Box::new(ChunkedSessionWriter::create(cfg)?)))
            }
        }
    }

    fn max_frames(&self) -> u64 {
        match self {
            Self::SingleFile(_) => MAX_RIFF_PCM_FRAMES,
            Self::Chunked(chunker) => match chunker.audio_codec() {
                AudioCodec::Wav => MAX_RIFF_PCM_FRAMES,
                AudioCodec::OggOpus => u64::MAX,
            },
        }
    }

    fn write_stereo_frame(&mut self, left_i16: i16, right_i16: i16) -> Result<()> {
        match self {
            Self::SingleFile(writer) => {
                writer
                    .write_sample(left_i16)
                    .context("failed to write left (mic) sample")?;
                writer
                    .write_sample(right_i16)
                    .context("failed to write right (sys) sample")?;
                Ok(())
            }
            Self::Chunked(chunker) => chunker.write_frame(left_i16, right_i16),
        }
    }
}

enum MixerSink {
    Standby(PreRollBuffer),
    Recording(RecordingSink),
}

impl MixerSink {
    fn max_frames(&self) -> u64 {
        match self {
            Self::Standby(_) => MAX_RIFF_PCM_FRAMES,
            Self::Recording(sink) => sink.max_frames(),
        }
    }
}

struct MixerState<'a> {
    sink: MixerSink,
    mic_pending: VecDeque<f32>,
    sys_pending: VecDeque<f32>,
    timeline_frames: u64,
    frames_written: u64,
    frames_written_live: Option<&'a AtomicU64>,
    preroll_frames_flushed: u64,
    max_frames: u64,
    mic_sum_sq: f64,
    sys_sum_sq: f64,
    mic_zero_filled_frames: u64,
    sys_zero_filled_frames: u64,
}

impl<'a> MixerState<'a> {
    fn new(
        sink: MixerSink,
        max_skew_frames: usize,
        max_frames: u64,
        frames_written_live: Option<&'a AtomicU64>,
    ) -> Self {
        Self {
            sink,
            mic_pending: VecDeque::with_capacity(max_skew_frames * 2),
            sys_pending: VecDeque::with_capacity(max_skew_frames * 2),
            timeline_frames: 0,
            frames_written: 0,
            frames_written_live,
            preroll_frames_flushed: 0,
            max_frames,
            mic_sum_sq: 0.0,
            sys_sum_sq: 0.0,
            mic_zero_filled_frames: 0,
            sys_zero_filled_frames: 0,
        }
    }

    fn publish_live_frames(&self) {
        if let Some(counter) = self.frames_written_live {
            counter.store(self.frames_written, Ordering::Relaxed);
        }
    }

    fn promote_to_recording(
        &mut self,
        mut target: RecordingTarget,
        target_sample_rate: u32,
    ) -> Result<u64> {
        let MixerSink::Standby(ref mut preroll) = self.sink else {
            anyhow::bail!("mixer is already in recording mode");
        };

        let buffered_frames = preroll.frame_count();
        if let RecordingTarget::Chunked(ref mut cfg) = target
            && cfg.started_at_override.is_none()
            && buffered_frames > 0
            && target_sample_rate > 0
        {
            let preroll_nanos =
                ((buffered_frames as u128) * 1_000_000_000u128) / u128::from(target_sample_rate);
            let backdated = now_utc() - time::Duration::nanoseconds(preroll_nanos as i64);
            cfg.started_at_override = Some(backdated);
        }
        let mut writer = RecordingSink::from_target(target, target_sample_rate)?;
        let writer_max_frames = writer.max_frames();
        if writer_max_frames == u64::MAX {
            self.max_frames = u64::MAX;
        } else {
            self.max_frames = self.max_frames.min(writer_max_frames);
        }
        let mut flushed = 0u64;
        let max_frames = self.max_frames;
        let frames_written = &mut self.frames_written;
        let mic_sum_sq = &mut self.mic_sum_sq;
        let sys_sum_sq = &mut self.sys_sum_sq;
        let mic_zero_filled_frames = &mut self.mic_zero_filled_frames;
        let sys_zero_filled_frames = &mut self.sys_zero_filled_frames;

        preroll.drain_into_with_flags(|left_i16, right_i16, mic_zero, sys_zero| -> Result<()> {
            if *frames_written >= max_frames {
                return Err(anyhow::Error::new(RiffCapacityLimitError));
            }
            writer
                .write_stereo_frame(left_i16, right_i16)
                .context("failed to write pre-roll stereo frame")?;
            let lf = f64::from(left_i16) / 32768.0;
            let rf = f64::from(right_i16) / 32768.0;
            *mic_sum_sq += lf * lf;
            *sys_sum_sq += rf * rf;
            if mic_zero {
                *mic_zero_filled_frames += 1;
            }
            if sys_zero {
                *sys_zero_filled_frames += 1;
            }
            *frames_written += 1;
            flushed += 1;
            Ok(())
        })?;
        debug_assert_eq!(flushed as usize, buffered_frames);

        self.preroll_frames_flushed = flushed;
        self.sink = MixerSink::Recording(writer);
        self.publish_live_frames();
        Ok(flushed)
    }

    fn emit_frames(&mut self, count: usize) -> Result<()> {
        for _ in 0..count {
            let (left, mic_zero) = match self.mic_pending.pop_front() {
                Some(s) => (s, false),
                None => (0.0, true),
            };
            let (right, sys_zero) = match self.sys_pending.pop_front() {
                Some(s) => (s, false),
                None => (0.0, true),
            };

            let left_clamped = sanitize_sample(left);
            let right_clamped = sanitize_sample(right);
            let left_i16 = f32_to_i16(left_clamped);
            let right_i16 = f32_to_i16(right_clamped);

            match &mut self.sink {
                MixerSink::Standby(preroll) => {
                    preroll.push_stereo_frame_with_flags(left_i16, right_i16, mic_zero, sys_zero);
                }
                MixerSink::Recording(writer) => {
                    if self.frames_written >= self.max_frames {
                        return Err(anyhow::Error::new(RiffCapacityLimitError));
                    }
                    if mic_zero {
                        self.mic_zero_filled_frames += 1;
                    }
                    if sys_zero {
                        self.sys_zero_filled_frames += 1;
                    }
                    self.mic_sum_sq += f64::from(left_clamped) * f64::from(left_clamped);
                    self.sys_sum_sq += f64::from(right_clamped) * f64::from(right_clamped);
                    writer.write_stereo_frame(left_i16, right_i16)?;
                    self.frames_written += 1;
                }
            }
            self.timeline_frames += 1;
        }
        self.publish_live_frames();
        Ok(())
    }

    fn emit_silence(&mut self, count: usize) -> Result<()> {
        match &mut self.sink {
            MixerSink::Standby(preroll) => {
                preroll.push_silence_frames(count);
                self.timeline_frames += count as u64;
            }
            MixerSink::Recording(writer) => {
                for _ in 0..count {
                    if self.frames_written >= self.max_frames {
                        return Err(anyhow::Error::new(RiffCapacityLimitError));
                    }
                    self.mic_zero_filled_frames += 1;
                    self.sys_zero_filled_frames += 1;
                    writer.write_stereo_frame(0i16, 0i16)?;
                    self.frames_written += 1;
                    self.timeline_frames += 1;
                }
            }
        }
        self.publish_live_frames();
        Ok(())
    }

    fn finalize(
        self,
        wall_clock_zero_filled_frames: u64,
        wall_clock_reanchors: u64,
        defer_seal: bool,
    ) -> Result<MixerStats> {
        match self.sink {
            MixerSink::Recording(RecordingSink::SingleFile(writer)) => {
                writer
                    .finalize()
                    .context("failed to finalize stereo WAV header")?;
                Ok(MixerStats {
                    frames_written: self.frames_written,
                    preroll_frames_flushed: self.preroll_frames_flushed,
                    wav_created: true,
                    mic_rms_db: compute_rms_db(self.mic_sum_sq, self.frames_written),
                    sys_rms_db: compute_rms_db(self.sys_sum_sq, self.frames_written),
                    mic_zero_filled_frames: self.mic_zero_filled_frames,
                    sys_zero_filled_frames: self.sys_zero_filled_frames,
                    wall_clock_zero_filled_frames,
                    wall_clock_reanchors,
                    sealed_session: None,
                    pending_seal: None,
                })
            }
            MixerSink::Recording(RecordingSink::Chunked(chunker)) => {
                if defer_seal {
                    let staged = chunker
                        .finish_staging_for_seal()
                        .context("failed to finalize staged chunked session")?;
                    Ok(MixerStats {
                        frames_written: self.frames_written,
                        preroll_frames_flushed: self.preroll_frames_flushed,
                        wav_created: self.frames_written > 0,
                        mic_rms_db: compute_rms_db(self.mic_sum_sq, self.frames_written),
                        sys_rms_db: compute_rms_db(self.sys_sum_sq, self.frames_written),
                        mic_zero_filled_frames: self.mic_zero_filled_frames,
                        sys_zero_filled_frames: self.sys_zero_filled_frames,
                        wall_clock_zero_filled_frames,
                        wall_clock_reanchors,
                        sealed_session: None,
                        pending_seal: Some(staged),
                    })
                } else {
                    let sealed = chunker
                        .finish_and_seal()
                        .context("failed to seal chunked recording session")?;
                    let wav_created = sealed.is_some();
                    Ok(MixerStats {
                        frames_written: self.frames_written,
                        preroll_frames_flushed: self.preroll_frames_flushed,
                        wav_created,
                        mic_rms_db: compute_rms_db(self.mic_sum_sq, self.frames_written),
                        sys_rms_db: compute_rms_db(self.sys_sum_sq, self.frames_written),
                        mic_zero_filled_frames: self.mic_zero_filled_frames,
                        sys_zero_filled_frames: self.sys_zero_filled_frames,
                        wall_clock_zero_filled_frames,
                        wall_clock_reanchors,
                        sealed_session: sealed,
                        pending_seal: None,
                    })
                }
            }
            MixerSink::Standby(mut preroll) => {
                preroll.clear();
                Ok(MixerStats {
                    frames_written: 0,
                    preroll_frames_flushed: 0,
                    wav_created: false,
                    mic_rms_db: f64::NEG_INFINITY,
                    sys_rms_db: f64::NEG_INFINITY,
                    mic_zero_filled_frames: 0,
                    sys_zero_filled_frames: 0,
                    wall_clock_zero_filled_frames: 0,
                    wall_clock_reanchors,
                    sealed_session: None,
                    pending_seal: None,
                })
            }
        }
    }

    fn finalize_best_effort(self, seal_chunked: bool) {
        match self.sink {
            MixerSink::Recording(RecordingSink::SingleFile(writer)) => {
                let _ = writer.finalize();
            }
            MixerSink::Recording(RecordingSink::Chunked(chunker)) => {
                if seal_chunked {
                    if let Err(err) = chunker.finish_and_seal() {
                        eprintln!(
                            "mixer: warning: failed to seal chunked session at RIFF capacity limit: {err:#}"
                        );
                    }
                } else {
                    chunker.finalize_best_effort();
                }
            }
            MixerSink::Standby(_) => {}
        }
    }
}

fn drain_consumer_bounded(
    rx: &mut SampleConsumer,
    buf: &mut [f32; READ_CHUNK_LEN],
    resampler: &mut MonoResampler,
    pending: &mut VecDeque<f32>,
    max_samples: Option<usize>,
) -> bool {
    let mut read_any = false;
    let mut remaining = max_samples.unwrap_or(usize::MAX);
    while remaining > 0 {
        let to_read = READ_CHUNK_LEN.min(remaining);
        let n = rx.pop_slice(&mut buf[..to_read]);
        if n == 0 {
            break;
        }
        read_any = true;
        remaining = remaining.saturating_sub(n);
        resampler.push(&buf[..n], pending);
    }
    read_any
}

fn drain_consumer(
    rx: &mut SampleConsumer,
    buf: &mut [f32; READ_CHUNK_LEN],
    resampler: &mut MonoResampler,
    pending: &mut VecDeque<f32>,
) -> bool {
    drain_consumer_bounded(rx, buf, resampler, pending, None)
}

fn apply_sys_rate(
    sys_resampler: &mut MonoResampler,
    rate_hz: f64,
    sys_pending: &mut VecDeque<f32>,
    target_sample_rate: u32,
) {
    if let Ok(changed) = sys_resampler.set_input_rate(rate_hz, sys_pending)
        && changed
    {
        eprintln!(
            "mixer: updated sys resampler input rate to {:.2}Hz -> {}Hz",
            sys_resampler.input_rate(),
            target_sample_rate,
        );
    }
}

fn enqueue_rate_updates(
    pending_ctrl: &mut VecDeque<MixerControlMsg>,
    pending_rate_changes: &mut VecDeque<(u64, f64)>,
) {
    while let Some(MixerControlMsg::SetSysRateAt { .. }) = pending_ctrl.front() {
        let Some(MixerControlMsg::SetSysRateAt {
            sample_offset,
            rate_hz,
        }) = pending_ctrl.pop_front()
        else {
            break;
        };
        while pending_rate_changes
            .back()
            .is_some_and(|&(existing_offset, _)| existing_offset >= sample_offset)
        {
            pending_rate_changes.pop_back();
        }
        pending_rate_changes.push_back((sample_offset, rate_hz));
    }
}

struct SysStreamState {
    rx: SampleConsumer,
    resampler: MonoResampler,
    buf: [f32; READ_CHUNK_LEN],
    samples_consumed: u64,
    pending_rate_changes: VecDeque<(u64, f64)>,
    target_sample_rate: u32,
}

impl SysStreamState {
    fn new(rx: SampleConsumer, initial_rate: u32, target_sample_rate: u32) -> Result<Self> {
        Ok(Self {
            rx,
            resampler: MonoResampler::new(f64::from(initial_rate), f64::from(target_sample_rate))?,
            buf: [0.0f32; READ_CHUNK_LEN],
            samples_consumed: 0,
            pending_rate_changes: VecDeque::new(),
            target_sample_rate,
        })
    }

    fn drain(&mut self, pending: &mut VecDeque<f32>, max_samples: Option<usize>) -> bool {
        let mut read_any = false;
        let mut remaining_budget = max_samples.unwrap_or(usize::MAX);
        loop {
            while let Some(&(offset, new_rate)) = self.pending_rate_changes.front() {
                if self.samples_consumed >= offset {
                    self.pending_rate_changes.pop_front();
                    apply_sys_rate(
                        &mut self.resampler,
                        new_rate,
                        pending,
                        self.target_sample_rate,
                    );
                } else {
                    break;
                }
            }

            if remaining_budget == 0 {
                break;
            }

            let boundary_cap = match self.pending_rate_changes.front() {
                Some(&(offset, _)) => offset.saturating_sub(self.samples_consumed) as usize,
                None => READ_CHUNK_LEN,
            };
            let to_read = READ_CHUNK_LEN.min(boundary_cap).min(remaining_budget);
            if to_read == 0 {
                continue;
            }

            let n = self.rx.pop_slice(&mut self.buf[..to_read]);
            if n == 0 {
                break;
            }
            read_any = true;
            self.samples_consumed += n as u64;
            remaining_budget = remaining_budget.saturating_sub(n);
            self.resampler.push(&self.buf[..n], pending);
        }
        read_any
    }

    fn switch_stream(
        &mut self,
        new_consumer: SampleConsumer,
        input_rate_hz: f64,
        pending: &mut VecDeque<f32>,
    ) {
        self.pending_rate_changes.clear();
        self.resampler.flush(pending);
        self.rx = new_consumer;
        self.samples_consumed = 0;
        apply_sys_rate(
            &mut self.resampler,
            input_rate_hz,
            pending,
            self.target_sample_rate,
        );
    }
}

struct MixerLoopContext<'a> {
    config: MixerConfig,
    capture_armed: &'a AtomicBool,
    ctrl_rx: Receiver<MixerControlMsg>,
    stop_flag: &'a AtomicBool,
    defer_seal: Option<&'a AtomicBool>,
    frames_written_live: Option<&'a AtomicU64>,
    max_frames: u64,
}

fn run_mixer_loop_with_context(
    sink: MixerSink,
    mut mic_rx: SampleConsumer,
    sys_rx: SampleConsumer,
    ctx: MixerLoopContext<'_>,
) -> Result<MixerStats> {
    let config = ctx.config;
    let capture_armed = ctx.capture_armed;
    let ctrl_rx = ctx.ctrl_rx;
    let stop_flag = ctx.stop_flag;
    let max_frames = ctx.max_frames;
    let mut mic_resampler =
        MonoResampler::new(f64::from(config.mic_sample_rate), f64::from(config.target_sample_rate))?;
    let mut sys = SysStreamState::new(sys_rx, config.sys_sample_rate, config.target_sample_rate)?;
    let mut mic_buf = [0.0f32; READ_CHUNK_LEN];
    let mut state = MixerState::new(
        sink,
        config.max_skew_frames,
        max_frames,
        ctx.frames_written_live,
    );
    let mut wall_clock = WallClockAligner::new(
        config.target_sample_rate,
        config.wall_clock_lag_threshold,
        config.sleep_jump_threshold,
    );
    let mut disarmed_at: Option<Instant> = None;
    let mut pending_ctrl: VecDeque<MixerControlMsg> = VecDeque::new();
    let mut mic_stalled = false;
    let mut sys_stalled = false;

    let loop_result: Result<()> = (|| {
        loop {
            let is_armed = capture_armed.load(Ordering::Acquire);
            if !wall_clock.is_anchored() && is_armed {
                wall_clock.anchor(Instant::now(), state.timeline_frames);
            } else if wall_clock.is_anchored() && !is_armed && disarmed_at.is_none() {
                disarmed_at = Some(Instant::now());
            }

            while let Ok(msg) = ctrl_rx.try_recv() {
                pending_ctrl.push_back(msg);
            }
            enqueue_rate_updates(&mut pending_ctrl, &mut sys.pending_rate_changes);

            let mic_read = drain_consumer(
                &mut mic_rx,
                &mut mic_buf,
                &mut mic_resampler,
                &mut state.mic_pending,
            );
            let sys_read = sys.drain(&mut state.sys_pending, None);

            if (mic_read || sys_read) && wall_clock.in_silence_gap() && disarmed_at.is_none() {
                apply_wall_clock_resume(&mut wall_clock, &mut state, Instant::now())?;
            }
            if mic_read {
                mic_stalled = false;
            }
            if sys_read {
                sys_stalled = false;
            }

            let paired = state.mic_pending.len().min(state.sys_pending.len());
            if paired > 0 {
                state.emit_frames(paired)?;
            }

            if state.sys_pending.is_empty() && !state.mic_pending.is_empty() {
                if state.mic_pending.len() > config.max_skew_frames {
                    if sys.resampler.has_buffered_frames() {
                        sys.resampler.flush(&mut state.sys_pending);
                        let tail_paired = state.mic_pending.len().min(state.sys_pending.len());
                        if tail_paired > 0 {
                            state.emit_frames(tail_paired)?;
                        }
                    }
                    if state.mic_pending.len() > config.max_skew_frames
                        && state.sys_pending.is_empty()
                    {
                        sys_stalled = true;
                    }
                }
                if sys_stalled && state.sys_pending.is_empty() && !state.mic_pending.is_empty() {
                    state.emit_frames(state.mic_pending.len())?;
                }
            } else if state.mic_pending.is_empty() && !state.sys_pending.is_empty() {
                if state.sys_pending.len() > config.max_skew_frames {
                    if mic_resampler.has_buffered_frames() {
                        mic_resampler.flush(&mut state.mic_pending);
                        let tail_paired = state.mic_pending.len().min(state.sys_pending.len());
                        if tail_paired > 0 {
                            state.emit_frames(tail_paired)?;
                        }
                    }
                    if state.sys_pending.len() > config.max_skew_frames
                        && state.mic_pending.is_empty()
                    {
                        mic_stalled = true;
                    }
                }
                if mic_stalled && state.mic_pending.is_empty() && !state.sys_pending.is_empty() {
                    state.emit_frames(state.sys_pending.len())?;
                }
            }

            let mut handled_stream_ctrl = false;
            while let Some(front) = pending_ctrl.front() {
                match front {
                    MixerControlMsg::SetSysRateAt { .. } => {
                        enqueue_rate_updates(&mut pending_ctrl, &mut sys.pending_rate_changes);
                        break;
                    }
                    MixerControlMsg::TapRecoveryStarted => {
                        pending_ctrl.pop_front();
                        handled_stream_ctrl = true;
                        let max_drain = sys.rx.occupied_len();
                        let _ = sys.drain(&mut state.sys_pending, Some(max_drain));
                        sys.pending_rate_changes.clear();
                        sys.resampler.flush(&mut state.sys_pending);
                        let tail_paired = state.mic_pending.len().min(state.sys_pending.len());
                        if tail_paired > 0 {
                            state.emit_frames(tail_paired)?;
                        }
                        if !state.mic_pending.is_empty() && state.sys_pending.is_empty() {
                            state.emit_frames(state.mic_pending.len())?;
                        }
                        sys_stalled = true;
                    }
                    MixerControlMsg::SwitchSysStream { .. } => {
                        let Some(MixerControlMsg::SwitchSysStream {
                            consumer: new_consumer,
                            input_rate_hz,
                        }) = pending_ctrl.pop_front()
                        else {
                            break;
                        };
                        handled_stream_ctrl = true;
                        let max_drain = sys.rx.occupied_len();
                        let _ = sys.drain(&mut state.sys_pending, Some(max_drain));
                        sys.pending_rate_changes.clear();
                        sys.resampler.flush(&mut state.sys_pending);
                        let rem = state.mic_pending.len().max(state.sys_pending.len());
                        if rem > 0 {
                            state.emit_frames(rem)?;
                        }
                        sys.switch_stream(new_consumer, input_rate_hz, &mut state.sys_pending);
                        sys_stalled = false;
                        enqueue_rate_updates(&mut pending_ctrl, &mut sys.pending_rate_changes);
                    }
                    MixerControlMsg::SwitchMicStream { .. } => {
                        let Some(MixerControlMsg::SwitchMicStream {
                            consumer: new_consumer,
                            input_rate_hz,
                        }) = pending_ctrl.pop_front()
                        else {
                            break;
                        };
                        handled_stream_ctrl = true;
                        let max_drain = mic_rx.occupied_len();
                        let _ = drain_consumer_bounded(
                            &mut mic_rx,
                            &mut mic_buf,
                            &mut mic_resampler,
                            &mut state.mic_pending,
                            Some(max_drain),
                        );
                        mic_resampler.flush(&mut state.mic_pending);
                        let rem = state.mic_pending.len().max(state.sys_pending.len());
                        if rem > 0 {
                            state.emit_frames(rem)?;
                        }
                        mic_rx = new_consumer;
                        apply_sys_rate(
                            &mut mic_resampler,
                            input_rate_hz,
                            &mut state.mic_pending,
                            config.target_sample_rate,
                        );
                        mic_stalled = false;
                    }
                    MixerControlMsg::PromoteToRecording { .. } => {
                        let Some(MixerControlMsg::PromoteToRecording {
                            target,
                            cancel_flag,
                            ack,
                        }) = pending_ctrl.pop_front()
                        else {
                            break;
                        };
                        handled_stream_ctrl = true;
                        let is_cancelled = || {
                            stop_flag.load(Ordering::Acquire)
                                || cancel_flag
                                    .as_ref()
                                    .is_some_and(|flag| flag.load(Ordering::Acquire))
                        };
                        if is_cancelled() {
                            let _ = ack.send(Ok(None));
                            continue;
                        }

                        let max_mic_drain = mic_rx.occupied_len();
                        let _ = drain_consumer_bounded(
                            &mut mic_rx,
                            &mut mic_buf,
                            &mut mic_resampler,
                            &mut state.mic_pending,
                            Some(max_mic_drain),
                        );
                        let max_sys_drain = sys.rx.occupied_len();
                        let _ = sys.drain(&mut state.sys_pending, Some(max_sys_drain));
                        mic_resampler.flush(&mut state.mic_pending);
                        sys.resampler.flush(&mut state.sys_pending);
                        let standby_rem = state.mic_pending.len().max(state.sys_pending.len());
                        if standby_rem > 0 {
                            state.emit_frames(standby_rem)?;
                        }

                        if is_cancelled() {
                            let _ = ack.send(Ok(None));
                            continue;
                        }

                        let res = state.promote_to_recording(target, config.target_sample_rate);
                        match res {
                            Ok(flushed) => {
                                wall_clock.reset_for_recording(Instant::now(), state.timeline_frames);
                                let _ = ack.send(Ok(Some(flushed)));
                            }
                            Err(err) => {
                                let err_msg = format!("{err:#}");
                                let _ = ack.send(Err(anyhow::anyhow!(err_msg)));
                                return Err(err);
                            }
                        }
                    }
                }
            }

            if wall_clock.is_anchored() && disarmed_at.is_none() {
                let now = Instant::now();
                if wall_clock.would_pad(now, state.timeline_frames) {
                    if mic_resampler.has_buffered_frames() {
                        mic_resampler.flush(&mut state.mic_pending);
                    }
                    if sys.resampler.has_buffered_frames() {
                        sys.resampler.flush(&mut state.sys_pending);
                    }
                    let rem = state.mic_pending.len().max(state.sys_pending.len());
                    if rem > 0 {
                        state.emit_frames(rem)?;
                    }
                }
                apply_wall_clock_action(&mut wall_clock, &mut state, now, false)?;
            }

            if stop_flag.load(Ordering::Acquire) {
                while let Ok(msg) = ctrl_rx.try_recv() {
                    pending_ctrl.push_back(msg);
                }
                loop {
                    enqueue_rate_updates(&mut pending_ctrl, &mut sys.pending_rate_changes);
                    let final_mic_read = drain_consumer(
                        &mut mic_rx,
                        &mut mic_buf,
                        &mut mic_resampler,
                        &mut state.mic_pending,
                    );
                    let max_sys_drain = sys.rx.occupied_len();
                    let final_sys_read = sys.drain(&mut state.sys_pending, Some(max_sys_drain));
                    if (final_mic_read || final_sys_read) && wall_clock.in_silence_gap() {
                        let resume_now = disarmed_at.unwrap_or_else(Instant::now);
                        apply_wall_clock_resume(&mut wall_clock, &mut state, resume_now)?;
                    }
                    match pending_ctrl.pop_front() {
                        Some(MixerControlMsg::SwitchSysStream {
                            consumer: new_consumer,
                            input_rate_hz,
                        }) => {
                            sys.pending_rate_changes.clear();
                            sys.resampler.flush(&mut state.sys_pending);
                            let rem = state.mic_pending.len().max(state.sys_pending.len());
                            if rem > 0 {
                                state.emit_frames(rem)?;
                            }
                            sys.switch_stream(new_consumer, input_rate_hz, &mut state.sys_pending);
                        }
                        Some(MixerControlMsg::SwitchMicStream {
                            consumer: new_consumer,
                            input_rate_hz,
                        }) => {
                            mic_resampler.flush(&mut state.mic_pending);
                            let rem = state.mic_pending.len().max(state.sys_pending.len());
                            if rem > 0 {
                                state.emit_frames(rem)?;
                            }
                            mic_rx = new_consumer;
                            apply_sys_rate(
                                &mut mic_resampler,
                                input_rate_hz,
                                &mut state.mic_pending,
                                config.target_sample_rate,
                            );
                        }
                        Some(MixerControlMsg::TapRecoveryStarted) => {
                            sys.pending_rate_changes.clear();
                            sys.resampler.flush(&mut state.sys_pending);
                        }
                        Some(MixerControlMsg::SetSysRateAt {
                            sample_offset,
                            rate_hz,
                        }) => {
                            pending_ctrl.push_front(MixerControlMsg::SetSysRateAt {
                                sample_offset,
                                rate_hz,
                            });
                        }
                        Some(MixerControlMsg::PromoteToRecording { ack, .. }) => {
                            let _ = ack.send(Ok(None));
                        }
                        None => break,
                    }
                }
                mic_resampler.flush(&mut state.mic_pending);
                sys.resampler.flush(&mut state.sys_pending);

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

            if !mic_read && !sys_read && !handled_stream_ctrl {
                thread::sleep(POLL_INTERVAL);
            }
        }
        Ok(())
    })();

    match loop_result {
        Ok(()) => state.finalize(
            wall_clock.zero_filled_frames(),
            wall_clock.reanchor_count(),
            ctx.defer_seal.is_some_and(|f| f.load(Ordering::Acquire)),
        ),
        Err(err) => {
            let seal_chunked = err.downcast_ref::<RiffCapacityLimitError>().is_some();
            state.finalize_best_effort(seal_chunked);
            Err(err)
        }
    }
}

fn apply_wall_clock_resume(
    wall_clock: &mut WallClockAligner,
    state: &mut MixerState,
    now: Instant,
) -> Result<()> {
    match wall_clock.align_on_resume(now, state.timeline_frames) {
        WallClockAction::Aligned => Ok(()),
        WallClockAction::PadSilence { frames, lag_ms } => {
            eprintln!(
                "mixer: wall-clock gap resumed after {}ms residual lag; zero-filling {} frames before resumed audio",
                lag_ms, frames
            );
            state.emit_silence(frames)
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

fn apply_wall_clock_action(
    wall_clock: &mut WallClockAligner,
    state: &mut MixerState,
    now: Instant,
    is_final: bool,
) -> Result<()> {
    let action = if is_final {
        wall_clock.evaluate_final(now, state.timeline_frames)
    } else {
        wall_clock.evaluate(now, state.timeline_frames)
    };
    match action {
        WallClockAction::Aligned => Ok(()),
        WallClockAction::PadSilence { frames, lag_ms } => {
            eprintln!(
                "mixer: wall-clock lag {}ms exceeded threshold; zero-filling {} frames",
                lag_ms, frames
            );
            state.emit_silence(frames)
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

        assert_eq!(
            aligner.evaluate(t0 + Duration::from_millis(400), 0),
            WallClockAction::Aligned
        );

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

        assert_eq!(
            aligner.evaluate(t0 + Duration::from_millis(650), 31_200),
            WallClockAction::Aligned
        );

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
        let (_ctrl_tx, ctrl_rx) = mpsc::sync_channel(CONTROL_CHANNEL_CAPACITY);
        let stop_flag = AtomicBool::new(true);
        let err = run_mixer_loop_with_context(
            MixerSink::Recording(RecordingSink::SingleFile(writer)),
            mic_rx,
            sys_rx,
            MixerLoopContext {
                config: cfg,
                capture_armed: &armed,
                ctrl_rx,
                stop_flag: &stop_flag,
                defer_seal: None,
                frames_written_live: None,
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

        let mic_part1 = sine_wave(440.0, 48_000, 12_000, 0.4);
        let sys_part1 = sine_wave(660.0, 48_000, 12_000, 0.4);
        assert_eq!(mic_tx.push_slice(&mic_part1), 12_000);
        assert_eq!(sys_tx.push_slice(&sys_part1), 12_000);
        thread::sleep(Duration::from_millis(30));

        handle.set_sys_input_rate_hz_at(12_000, 24_000.0);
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
        let crossings = count_rising_zero_crossings(&right);
        assert!(
            (320..=340).contains(&crossings),
            "expected ~330 cycles (660 Hz * 0.5s), got {crossings}"
        );
    }

    #[test]
    fn queued_rate_update_respects_sample_offset_before_mixer_drains() {
        let path = temp_wav_path("queued-rate-boundary");
        let (mut mic_tx, mic_rx) = create_ring_buffer(65_536);
        let (mut sys_tx, sys_rx) = create_ring_buffer(65_536);

        let mic_1s = sine_wave(440.0, 48_000, 48_000, 0.4);
        let sys_first_half = sine_wave(660.0, 48_000, 24_000, 0.4);
        let sys_second_half = sine_wave(660.0, 24_000, 12_000, 0.4);
        assert_eq!(mic_tx.push_slice(&mic_1s), 48_000);
        assert_eq!(sys_tx.push_slice(&sys_first_half), 24_000);
        assert_eq!(sys_tx.push_slice(&sys_second_half), 12_000);

        let cfg = MixerConfig::new(48_000, 48_000, 48_000);
        let writer = create_wav_writer(&path, cfg.target_sample_rate).unwrap();
        let armed = AtomicBool::new(true);
        let (ctrl_tx, ctrl_rx) = mpsc::sync_channel(CONTROL_CHANNEL_CAPACITY);
        ctrl_tx
            .send(MixerControlMsg::SetSysRateAt {
                sample_offset: 24_000,
                rate_hz: 24_000.0,
            })
            .unwrap();
        let stop_flag = AtomicBool::new(true);

        let stats = run_mixer_loop_with_context(
            MixerSink::Recording(RecordingSink::SingleFile(writer)),
            mic_rx,
            sys_rx,
            MixerLoopContext {
                config: cfg,
                capture_armed: &armed,
                ctrl_rx,
                stop_flag: &stop_flag,
                defer_seal: None,
                frames_written_live: None,
                max_frames: MAX_RIFF_PCM_FRAMES,
            },
        )
        .unwrap();
        let (_spec, _left, right) = read_stereo_wav(&path);
        let _ = std::fs::remove_file(&path);

        assert!(
            (47_950..=48_050).contains(&stats.frames_written),
            "expected ~48000 frames, got {}",
            stats.frames_written
        );
        assert_eq!(stats.mic_zero_filled_frames, 0);
        let first_half_hz = count_rising_zero_crossings(&right[..24_000]) * 2;
        let second_half_hz = count_rising_zero_crossings(&right[24_000..]) * 2;
        assert!(
            (645..=675).contains(&first_half_hz),
            "expected ~660 Hz in first half (not overtaken by 24k update), got {first_half_hz} Hz"
        );
        assert!(
            (645..=675).contains(&second_half_hz),
            "expected ~660 Hz in second half, got {second_half_hz} Hz"
        );
    }

    #[test]
    fn switch_sys_stream_drains_old_consumer_and_reads_new_full_capacity_consumer() {
        let path = temp_wav_path("switch-sys-stream");
        let (mut mic_tx, mic_rx) = create_ring_buffer(65_536);
        let (mut sys_tx1, sys_rx1) = create_ring_buffer(65_536);
        let (mut sys_tx2, sys_rx2) = create_ring_buffer(65_536);

        let armed = Arc::new(AtomicBool::new(true));
        let cfg = MixerConfig::new(48_000, 48_000, 48_000);
        let handle = AudioMixerHandle::spawn(path.clone(), cfg, mic_rx, sys_rx1, armed).unwrap();

        let mic_a = sine_wave(440.0, 48_000, 12_000, 0.4);
        let sys_a = sine_wave(660.0, 48_000, 12_000, 0.4);
        assert_eq!(mic_tx.push_slice(&mic_a), 12_000);
        assert_eq!(sys_tx1.push_slice(&sys_a), 12_000);
        thread::sleep(Duration::from_millis(25));

        handle.notify_tap_recovery_started();
        handle.switch_sys_stream(sys_rx2, 24_000.0);
        thread::sleep(Duration::from_millis(25));

        let mic_b = sine_wave(440.0, 48_000, 12_000, 0.4);
        let sys_b = sine_wave(660.0, 24_000, 6_000, 0.4);
        assert_eq!(mic_tx.push_slice(&mic_b), 12_000);
        assert_eq!(sys_tx2.push_slice(&sys_b), 6_000);

        let stats = handle.stop_and_join().unwrap();
        let (_spec, _left, right) = read_stereo_wav(&path);
        let _ = std::fs::remove_file(&path);

        assert!(
            (23_900..=24_100).contains(&stats.frames_written),
            "expected ~24000 frames across stream switch, got {}",
            stats.frames_written
        );
        let first_half_hz = count_rising_zero_crossings(&right[..12_000]) * 4;
        let second_half_hz = count_rising_zero_crossings(&right[12_000..]) * 4;
        assert!((640..=680).contains(&first_half_hz), "got {first_half_hz}");
        assert!((640..=680).contains(&second_half_hz), "got {second_half_hz}");
    }

    #[test]
    fn switch_mic_stream_drains_old_consumer_and_resamples_new_mic_rate() {
        let path = temp_wav_path("switch-mic-stream");
        let (mut mic_tx1, mic_rx1) = create_ring_buffer(65_536);
        let (mut mic_tx2, mic_rx2) = create_ring_buffer(65_536);
        let (mut sys_tx, sys_rx) = create_ring_buffer(65_536);

        let armed = Arc::new(AtomicBool::new(true));
        let cfg = MixerConfig::new(48_000, 48_000, 48_000);
        let handle = AudioMixerHandle::spawn(path.clone(), cfg, mic_rx1, sys_rx, armed).unwrap();

        let mic_a = sine_wave(440.0, 48_000, 12_000, 0.4);
        let sys_a = sine_wave(660.0, 48_000, 12_000, 0.4);
        assert_eq!(mic_tx1.push_slice(&mic_a), 12_000);
        assert_eq!(sys_tx.push_slice(&sys_a), 12_000);
        thread::sleep(Duration::from_millis(25));

        handle.switch_mic_stream(mic_rx2, 16_000.0);
        thread::sleep(Duration::from_millis(25));

        let mic_b = sine_wave(440.0, 16_000, 4_000, 0.4);
        let sys_b = sine_wave(660.0, 48_000, 12_000, 0.4);
        assert_eq!(mic_tx2.push_slice(&mic_b), 4_000);
        assert_eq!(sys_tx.push_slice(&sys_b), 12_000);

        let stats = handle.stop_and_join().unwrap();
        let (_spec, left, _right) = read_stereo_wav(&path);
        let _ = std::fs::remove_file(&path);

        assert!(
            (23_900..=24_100).contains(&stats.frames_written),
            "expected ~24000 frames across mic switch, got {}",
            stats.frames_written
        );
        let first_half_hz = count_rising_zero_crossings(&left[..12_000]) * 4;
        let second_half_hz = count_rising_zero_crossings(&left[12_000..]) * 4;
        assert!((420..=460).contains(&first_half_hz), "got {first_half_hz}");
        assert!((420..=460).contains(&second_half_hz), "got {second_half_hz}");
    }

    #[test]
    fn resampler_pre_gap_tail_flushes_immediately_instead_of_replaying_across_silence() {
        let path_a = temp_wav_path("pre-gap-tail-tap-only");
        let (mut mic_tx, mic_rx) = create_ring_buffer(65_536);
        let (mut sys_tx, sys_rx) = create_ring_buffer(65_536);

        assert_eq!(mic_tx.push_slice(&vec![0.3_f32; 52_800]), 52_800);
        assert_eq!(sys_tx.push_slice(&vec![0.5_f32; 2_400]), 2_400);

        let armed = Arc::new(AtomicBool::new(true));
        let cfg = MixerConfig::new(48_000, 48_000, 24_000);
        let handle =
            AudioMixerHandle::spawn(path_a.clone(), cfg, mic_rx, sys_rx, Arc::clone(&armed))
                .unwrap();
        let stats = handle.stop_and_join().unwrap();
        let (_spec, _left, right) = read_stereo_wav(&path_a);
        let _ = std::fs::remove_file(&path_a);

        assert_eq!(stats.mic_zero_filled_frames, 0);
        let active_first_120ms = right[..5_760].iter().filter(|&&s| s.abs() > 1_000).count();
        let active_beyond_500ms = right[24_000..].iter().filter(|&&s| s.abs() > 1_000).count();
        assert!(active_first_120ms >= 4_600, "got {active_first_120ms}");
        assert_eq!(active_beyond_500ms, 0, "tail leaked after silence");

        let path_b = temp_wav_path("pre-gap-tail-dual-gap");
        let (mut mic_tx, mic_rx) = create_ring_buffer(65_536);
        let (mut sys_tx, sys_rx) = create_ring_buffer(65_536);
        assert_eq!(mic_tx.push_slice(&vec![0.3_f32; 4_800]), 4_800);
        assert_eq!(sys_tx.push_slice(&vec![0.5_f32; 2_400]), 2_400);

        let mut cfg_b = MixerConfig::new(48_000, 48_000, 24_000);
        cfg_b.wall_clock_lag_threshold = Duration::from_millis(150);
        let handle = AudioMixerHandle::spawn(path_b.clone(), cfg_b, mic_rx, sys_rx, armed).unwrap();
        thread::sleep(Duration::from_millis(320));
        let _stats = handle.stop_and_join().unwrap();
        let (_spec, _left, right) = read_stereo_wav(&path_b);
        let _ = std::fs::remove_file(&path_b);

        let active_beyond_150ms = right[7_200..].iter().filter(|&&s| s.abs() > 1_000).count();
        assert_eq!(
            active_beyond_150ms, 0,
            "resampler tail replayed after wall-clock silence gap"
        );
    }

    #[test]
    fn dual_track_gap_silence_is_placed_before_resumed_audio() {
        let path = temp_wav_path("dual-gap-resume-alignment");
        let (mut mic_tx, mic_rx) = create_ring_buffer(65_536);
        let (mut sys_tx, sys_rx) = create_ring_buffer(65_536);

        let armed = Arc::new(AtomicBool::new(true));
        let mut cfg = MixerConfig::new(48_000, 48_000, 48_000);
        cfg.wall_clock_lag_threshold = Duration::from_millis(150);
        let handle = AudioMixerHandle::spawn(path.clone(), cfg, mic_rx, sys_rx, armed).unwrap();

        let started = Instant::now();
        let pos = vec![0.4_f32; 2_400];
        assert_eq!(mic_tx.push_slice(&pos), 2_400);
        assert_eq!(sys_tx.push_slice(&pos), 2_400);

        thread::sleep(Duration::from_millis(320));
        let resumed_ms = started.elapsed().as_secs_f64() * 1000.0;
        let neg = vec![-0.4_f32; 2_400];
        assert_eq!(mic_tx.push_slice(&neg), 2_400);
        assert_eq!(sys_tx.push_slice(&neg), 2_400);
        thread::sleep(Duration::from_millis(25));

        let _stats = handle.stop_and_join().unwrap();
        let (_spec, left, right) = read_stereo_wav(&path);
        let _ = std::fs::remove_file(&path);

        let first_neg_left = left
            .iter()
            .position(|&s| s < -5_000)
            .expect("expected resumed negative audio on left");
        let first_neg_right = right
            .iter()
            .position(|&s| s < -5_000)
            .expect("expected resumed negative audio on right");
        let neg_ms = (first_neg_left as f64) / 48.0;

        assert_eq!(first_neg_left, first_neg_right);
        assert!(
            (neg_ms - resumed_ms).abs() < 45.0,
            "resumed audio landed at {neg_ms:.1}ms instead of ~{resumed_ms:.1}ms"
        );
    }

    #[test]
    fn post_tap_stall_and_rebuild_maintains_zero_inter_track_desync() {
        let path = temp_wav_path("post-stall-zero-desync");
        let (mut mic_tx, mic_rx) = create_ring_buffer(65_536);
        let (mut sys_tx, sys_rx) = create_ring_buffer(65_536);

        let armed = Arc::new(AtomicBool::new(true));
        let cfg = MixerConfig::new(48_000, 48_000, 48_000);
        let handle = AudioMixerHandle::spawn(path.clone(), cfg, mic_rx, sys_rx, armed).unwrap();

        let quiet = vec![0.02_f32; 9_600];
        assert_eq!(mic_tx.push_slice(&quiet), 9_600);
        assert_eq!(sys_tx.push_slice(&quiet), 9_600);
        thread::sleep(Duration::from_millis(20));

        for _ in 0..6 {
            assert_eq!(mic_tx.push_slice(&vec![0.02_f32; 2_400]), 2_400);
            thread::sleep(Duration::from_millis(12));
        }

        let mut post = vec![0.02_f32; 9_600];
        for sample in &mut post[4_800..4_864] {
            *sample = 0.9;
        }
        assert_eq!(mic_tx.push_slice(&post), 9_600);
        assert_eq!(sys_tx.push_slice(&post), 9_600);

        let _stats = handle.stop_and_join().unwrap();
        let (_spec, left, right) = read_stereo_wav(&path);
        let _ = std::fs::remove_file(&path);

        let left_impulse = left
            .iter()
            .position(|&s| s > 20_000)
            .expect("expected left impulse");
        let right_impulse = right
            .iter()
            .position(|&s| s > 20_000)
            .expect("expected right impulse");
        let skew_frames = left_impulse.abs_diff(right_impulse);
        assert!(
            skew_frames < 240,
            "expected ~0 inter-track skew after Tap stall, got {skew_frames} frames (left={left_impulse}, right={right_impulse})"
        );
    }

    #[test]
    fn standby_preroll_seamless_splice_preserves_continuous_sine_wave() {
        let path = temp_wav_path("preroll-seamless-splice");
        let _ = std::fs::remove_file(&path);
        let (mut mic_tx, mic_rx) = create_ring_buffer(65_536);
        let (mut sys_tx, sys_rx) = create_ring_buffer(65_536);

        let sr = 8_000u32;
        let total_frames = 16_000usize;
        let pre_frames = 12_000usize;
        let ring_frames = 8_000usize;
        let left_full = sine_wave(440.0, sr, total_frames, 0.5);
        let right_full = sine_wave(660.0, sr, total_frames, 0.4);

        let armed = Arc::new(AtomicBool::new(true));
        let mut cfg = MixerConfig::new(sr, sr, sr);
        cfg.wall_clock_lag_threshold = Duration::from_secs(60);
        let handle =
            AudioMixerHandle::spawn_standby(1, cfg, mic_rx, sys_rx, Arc::clone(&armed)).unwrap();

        assert_eq!(mic_tx.push_slice(&left_full[..pre_frames]), pre_frames);
        assert_eq!(sys_tx.push_slice(&right_full[..pre_frames]), pre_frames);
        thread::sleep(Duration::from_millis(40));

        assert!(!path.exists(), "WAV file must not exist during StandbyPreRoll");

        let flushed = handle.promote_to_recording(path.clone()).unwrap();
        assert_eq!(flushed, ring_frames as u64);

        assert_eq!(
            mic_tx.push_slice(&left_full[pre_frames..]),
            total_frames - pre_frames
        );
        assert_eq!(
            sys_tx.push_slice(&right_full[pre_frames..]),
            total_frames - pre_frames
        );

        let stats = handle.stop_and_join().unwrap();
        let (spec, left, right) = read_stereo_wav(&path);
        let _ = std::fs::remove_file(&path);

        assert!(stats.wav_created);
        assert_eq!(stats.preroll_frames_flushed, ring_frames as u64);
        let expected_len = ring_frames + (total_frames - pre_frames);
        assert_eq!(spec.sample_rate, sr);
        assert_eq!(stats.frames_written, expected_len as u64);
        assert_eq!(left.len(), expected_len);
        assert_eq!(right.len(), expected_len);

        let expected_start = pre_frames - ring_frames;
        for i in 0..expected_len {
            let exp_l = f32_to_i16(left_full[expected_start + i]);
            let exp_r = f32_to_i16(right_full[expected_start + i]);
            assert_eq!(
                left[i], exp_l,
                "left mismatch at output frame {i} (seam at {ring_frames})"
            );
            assert_eq!(
                right[i], exp_r,
                "right mismatch at output frame {i} (seam at {ring_frames})"
            );
        }
    }

    #[test]
    fn standby_stop_without_promotion_creates_no_wav_file() {
        let path = temp_wav_path("standby-cancelled-no-wav");
        let _ = std::fs::remove_file(&path);
        let (mut mic_tx, mic_rx) = create_ring_buffer(16_384);
        let (mut sys_tx, sys_rx) = create_ring_buffer(16_384);

        let tone = sine_wave(440.0, 48_000, 4_800, 0.5);
        assert_eq!(mic_tx.push_slice(&tone), 4_800);
        assert_eq!(sys_tx.push_slice(&tone), 4_800);

        let armed = Arc::new(AtomicBool::new(true));
        let cfg = MixerConfig::new(48_000, 48_000, 48_000);
        let handle = AudioMixerHandle::spawn_standby(10, cfg, mic_rx, sys_rx, armed).unwrap();
        thread::sleep(Duration::from_millis(30));

        let stats = handle.stop_and_join().unwrap();
        assert!(!stats.wav_created);
        assert_eq!(stats.frames_written, 0);
        assert_eq!(stats.preroll_frames_flushed, 0);
        assert!(!path.exists(), "stopping in StandbyPreRoll must not create any WAV file");
    }

    #[test]
    fn cancelled_promotion_creates_zero_wav_file() {
        let path = temp_wav_path("cancelled-promotion-no-wav");
        let _ = std::fs::remove_file(&path);
        let (mut mic_tx, mic_rx) = create_ring_buffer(16_384);
        let (mut sys_tx, sys_rx) = create_ring_buffer(16_384);

        let tone = sine_wave(440.0, 48_000, 4_800, 0.5);
        assert_eq!(mic_tx.push_slice(&tone), 4_800);
        assert_eq!(sys_tx.push_slice(&tone), 4_800);

        let armed = Arc::new(AtomicBool::new(true));
        let cfg = MixerConfig::new(48_000, 48_000, 48_000);
        let handle =
            AudioMixerHandle::spawn_standby(10, cfg, mic_rx, sys_rx, Arc::clone(&armed)).unwrap();
        thread::sleep(Duration::from_millis(30));

        let cancel_flag = Arc::new(AtomicBool::new(true));
        let promoted = handle
            .promote_to_recording_cancellable(path.clone(), Arc::clone(&cancel_flag))
            .unwrap();
        assert_eq!(promoted, None);
        assert!(
            !path.exists(),
            "cancelled promotion must not create any WAV file"
        );

        let stats = handle.stop_and_join().unwrap();
        assert!(!stats.wav_created);
        assert_eq!(stats.frames_written, 0);
        assert!(!path.exists());

        let path2 = temp_wav_path("cancelled-promotion-in-mixer-loop");
        let _ = std::fs::remove_file(&path2);
        let (_mic_tx2, mic_rx2) = create_ring_buffer(4_096);
        let (_sys_tx2, sys_rx2) = create_ring_buffer(4_096);
        let (ctrl_tx, ctrl_rx) = mpsc::sync_channel(CONTROL_CHANNEL_CAPACITY);
        let (ack_tx, ack_rx) = mpsc::sync_channel(1);
        ctrl_tx
            .send(MixerControlMsg::PromoteToRecording {
                target: RecordingTarget::SingleFile(path2.clone()),
                cancel_flag: Some(Arc::new(AtomicBool::new(true))),
                ack: ack_tx,
            })
            .unwrap();
        let stop_flag = AtomicBool::new(true);
        let stats2 = run_mixer_loop_with_context(
            MixerSink::Standby(PreRollBuffer::for_duration(48_000, 1)),
            mic_rx2,
            sys_rx2,
            MixerLoopContext {
                config: cfg,
                capture_armed: &armed,
                ctrl_rx,
                stop_flag: &stop_flag,
                defer_seal: None,
                frames_written_live: None,
                max_frames: MAX_RIFF_PCM_FRAMES,
            },
        )
        .unwrap();
        assert_eq!(ack_rx.recv().unwrap().unwrap(), None);
        assert!(!stats2.wav_created);
        assert!(!path2.exists());
    }

    #[test]
    fn standby_promotion_caps_24k_mic_48k_sys_resampler_tail_at_zero_and_ring_capacity() {
        for (preroll_secs, expected_frames) in [(0u32, 0u64), (1u32, 48_000u64)] {
            let path = temp_wav_path(&format!("preroll-tail-cap-{preroll_secs}s"));
            let _ = std::fs::remove_file(&path);
            let (mut mic_tx, mic_rx) = create_ring_buffer(131_072);
            let (mut sys_tx, sys_rx) = create_ring_buffer(131_072);

            let mic_chunk = sine_wave(440.0, 24_000, 960, 0.5);
            let sys_chunk = sine_wave(660.0, 48_000, 1_920, 0.5);
            let armed = Arc::new(AtomicBool::new(true));
            let mut cfg = MixerConfig::new(48_000, 24_000, 48_000);
            cfg.wall_clock_lag_threshold = Duration::from_secs(60);
            let handle = AudioMixerHandle::spawn_standby(
                preroll_secs,
                cfg,
                mic_rx,
                sys_rx,
                Arc::clone(&armed),
            )
            .unwrap();

            for _ in 0..38 {
                assert_eq!(mic_tx.push_slice(&mic_chunk), mic_chunk.len());
                assert_eq!(sys_tx.push_slice(&sys_chunk), sys_chunk.len());
            }
            thread::sleep(Duration::from_millis(60));

            let flushed = handle.promote_to_recording(path.clone()).unwrap();
            let stats = handle.stop_and_join().unwrap();
            let (_spec, left, right) = read_stereo_wav(&path);
            let _ = std::fs::remove_file(&path);

            assert_eq!(
                flushed, expected_frames,
                "preroll_secs={preroll_secs}: flushed mismatch"
            );
            assert_eq!(
                stats.frames_written, expected_frames,
                "preroll_secs={preroll_secs}: standby resampler tail bypassed PreRollBuffer cap"
            );
            assert_eq!(left.len() as u64, expected_frames);
            assert_eq!(right.len() as u64, expected_frames);
        }
    }

    #[test]
    fn wall_clock_aligner_resets_on_standby_promotion_preventing_evicted_stall_trailing_silence() {
        let t0 = Instant::now();
        let mut aligner = WallClockAligner::new(
            8_000,
            Duration::from_millis(500),
            Duration::from_secs(5),
        );
        aligner.anchor(t0, 0);
        assert!(matches!(
            aligner.evaluate(t0 + Duration::from_millis(600), 0),
            WallClockAction::PadSilence { .. }
        ));
        assert!(aligner.zero_filled_frames() > 0);

        let t_promote = t0 + Duration::from_secs(3);
        aligner.reset_for_recording(t_promote, 24_000);
        assert_eq!(aligner.zero_filled_frames(), 0);
        assert_eq!(aligner.reanchor_count(), 0);
        assert!(!aligner.in_silence_gap());

        assert_eq!(
            aligner.evaluate_final(t_promote + Duration::from_millis(180), 24_000),
            WallClockAction::Aligned
        );
        assert_eq!(aligner.zero_filled_frames(), 0);

        let path = temp_wav_path("evicted-standby-stall-wallclock");
        let _ = std::fs::remove_file(&path);
        let (mut mic_tx, mic_rx) = create_ring_buffer(65_536);
        let (mut sys_tx, sys_rx) = create_ring_buffer(65_536);

        let sr = 8_000u32;
        let armed = Arc::new(AtomicBool::new(true));
        let mut cfg = MixerConfig::new(sr, sr, sr);
        cfg.wall_clock_lag_threshold = Duration::from_millis(120);
        let handle = AudioMixerHandle::spawn_standby(1, cfg, mic_rx, sys_rx, armed).unwrap();

        thread::sleep(Duration::from_millis(180));

        let clean = sine_wave(440.0, sr, 12_000, 0.4);
        assert_eq!(mic_tx.push_slice(&clean), 12_000);
        assert_eq!(sys_tx.push_slice(&clean), 12_000);
        thread::sleep(Duration::from_millis(40));

        let flushed = handle.promote_to_recording(path.clone()).unwrap();
        assert_eq!(flushed, 8_000);
        thread::sleep(Duration::from_millis(60));
        let stats = handle.stop_and_join().unwrap();
        let _ = std::fs::remove_file(&path);

        assert_eq!(stats.frames_written, 8_000);
        assert_eq!(stats.wall_clock_zero_filled_frames, 0);
        assert_eq!(stats.mic_zero_filled_frames, 0);
        assert_eq!(stats.sys_zero_filled_frames, 0);
    }

    #[test]
    fn preroll_zero_filled_frames_counted_accurately_on_promotion() {
        let path = temp_wav_path("preroll-zero-fill-stats");
        let _ = std::fs::remove_file(&path);
        let (mut mic_tx, mic_rx) = create_ring_buffer(65_536);
        let (_sys_tx, sys_rx) = create_ring_buffer(65_536);

        let sr = 8_000u32;
        let armed = Arc::new(AtomicBool::new(true));
        let mut cfg = MixerConfig::new(sr, sr, sr);
        cfg.max_skew_frames = 512;
        cfg.wall_clock_lag_threshold = Duration::from_secs(60);
        let handle = AudioMixerHandle::spawn_standby(1, cfg, mic_rx, sys_rx, armed).unwrap();

        let mic_tone = sine_wave(440.0, sr, 12_000, 0.5);
        assert_eq!(mic_tx.push_slice(&mic_tone), 12_000);
        thread::sleep(Duration::from_millis(50));

        let flushed = handle.promote_to_recording(path.clone()).unwrap();
        let stats = handle.stop_and_join().unwrap();
        let (_spec, left, right) = read_stereo_wav(&path);
        let _ = std::fs::remove_file(&path);

        assert_eq!(flushed, 8_000);
        assert_eq!(stats.frames_written, 8_000);
        assert_eq!(stats.mic_zero_filled_frames, 0);
        assert_eq!(stats.sys_zero_filled_frames, 8_000);
        assert!(left.iter().any(|&s| s.abs() > 8_000));
        assert!(right.iter().all(|&s| s == 0));
    }

    #[test]
    fn chunked_mixer_rotates_multi_minute_sine_with_zero_boundary_discontinuity() {
        let data_dir = std::env::temp_dir().join(format!(
            "heard-mixer-chunked-test-{}",
            std::process::id()
        ));
        let _ = std::fs::remove_dir_all(&data_dir);
        std::fs::create_dir_all(&data_dir).unwrap();

        let sr = 8_000u32;
        let chunk_secs = 1u32;
        let total_frames = (sr as usize) * 4 + 321;
        let mic_tone = sine_wave(440.0, sr, total_frames, 0.5);
        let sys_tone = sine_wave(880.0, sr, total_frames, 0.4);

        let (mut mic_tx, mic_rx) = create_ring_buffer(65_536);
        let (mut sys_tx, sys_rx) = create_ring_buffer(65_536);
        let armed = Arc::new(AtomicBool::new(true));
        let mut cfg = MixerConfig::new(sr, sr, sr);
        cfg.wall_clock_lag_threshold = Duration::from_secs(60);

        let session_cfg = ChunkedSessionConfig::new(data_dir.clone(), "feishu", sr, chunk_secs);
        let handle =
            AudioMixerHandle::spawn_chunked(session_cfg, cfg, mic_rx, sys_rx, armed).unwrap();

        let mut offset = 0usize;
        while offset < total_frames {
            let end = (offset + 1_024).min(total_frames);
            while mic_tx.push_slice(&mic_tone[offset..end]) < (end - offset) {
                thread::sleep(Duration::from_millis(1));
            }
            while sys_tx.push_slice(&sys_tone[offset..end]) < (end - offset) {
                thread::sleep(Duration::from_millis(1));
            }
            offset = end;
        }

        let stats = handle.stop_and_join().unwrap();
        let sealed = stats.sealed_session.expect("expected sealed session");
        assert_eq!(stats.frames_written, total_frames as u64);
        assert_eq!(sealed.frames_written, total_frames as u64);
        assert_eq!(sealed.chunks_merged, 5);

        let (_spec, left, right) = read_stereo_wav(&sealed.audio_path);
        assert_eq!(left.len(), total_frames);
        assert_eq!(right.len(), total_frames);
        for i in 0..total_frames {
            assert_eq!(left[i], f32_to_i16(mic_tone[i]), "left mismatch at {i}");
            assert_eq!(right[i], f32_to_i16(sys_tone[i]), "right mismatch at {i}");
        }

        let _ = std::fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn standby_preroll_promotion_to_chunked_backdates_started_at_and_never_stamps_future_ended_at() {
        use crate::meta::parse_strict_rfc3339;

        let data_dir = temp_wav_path("preroll-backdate").with_extension("dir");
        let _ = std::fs::remove_dir_all(&data_dir);
        std::fs::create_dir_all(&data_dir).unwrap();

        let sr = 8_000u32;
        let (mut mic_tx, mic_rx) = create_ring_buffer(65_536);
        let (mut sys_tx, sys_rx) = create_ring_buffer(65_536);
        let armed = Arc::new(AtomicBool::new(true));

        let mut cfg = MixerConfig::new(sr, sr, sr);
        cfg.wall_clock_lag_threshold = Duration::from_secs(60);

        let handle =
            AudioMixerHandle::spawn_standby(2, cfg, mic_rx, sys_rx, Arc::clone(&armed)).unwrap();

        let preroll_tone = sine_wave(440.0, sr, 16_000, 0.5);
        assert_eq!(mic_tx.push_slice(&preroll_tone), 16_000);
        assert_eq!(sys_tx.push_slice(&preroll_tone), 16_000);
        thread::sleep(Duration::from_millis(60));

        let promote_time = now_utc();
        let session_cfg = ChunkedSessionConfig::new(data_dir.clone(), "zoom", sr, 60);
        let flushed = handle
            .promote_to_chunked_cancellable(session_cfg, Arc::new(AtomicBool::new(false)))
            .unwrap()
            .expect("promoted");
        assert_eq!(flushed, 16_000);

        let live_tone = sine_wave(880.0, sr, 4_000, 0.5);
        assert_eq!(mic_tx.push_slice(&live_tone), 4_000);
        assert_eq!(sys_tx.push_slice(&live_tone), 4_000);
        thread::sleep(Duration::from_millis(550));

        let stats = handle.stop_and_join().unwrap();
        let stop_done_time = now_utc();
        let sealed = stats.sealed_session.expect("expected sealed session");
        assert_eq!(sealed.frames_written, 20_000);
        assert_eq!(sealed.meta.duration_ms, Some(2_500));

        let started = parse_strict_rfc3339(&sealed.meta.started_at).unwrap();
        let ended = parse_strict_rfc3339(sealed.meta.ended_at.as_deref().unwrap()).unwrap();

        let backdate_ms = (promote_time - started).whole_milliseconds();
        assert!(
            (1_500..=2_500).contains(&backdate_ms),
            "expected started_at backdated by ~2000ms before promote_time, got {backdate_ms}ms (started={started}, promote={promote_time})"
        );
        assert!(
            ended <= stop_done_time + time::Duration::milliseconds(250),
            "ended_at ({ended}) must not be in the future past stop_done_time ({stop_done_time})"
        );

        let _ = std::fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn chunked_riff_capacity_guard_seals_session_into_outbox_instead_of_stranding_staging() {
        use crate::chunker::staging_root;
        use crate::outbox::Outbox;

        let data_dir = temp_wav_path("chunked-riff-limit").with_extension("dir");
        let _ = std::fs::remove_dir_all(&data_dir);
        std::fs::create_dir_all(&data_dir).unwrap();

        let (mut mic_tx, mic_rx) = create_ring_buffer(4_096);
        let (mut sys_tx, sys_rx) = create_ring_buffer(4_096);

        let tone = sine_wave(440.0, 48_000, 250, 0.5);
        assert_eq!(mic_tx.push_slice(&tone), 250);
        assert_eq!(sys_tx.push_slice(&tone), 250);

        let cfg = MixerConfig::new(48_000, 48_000, 48_000);
        let session_cfg = ChunkedSessionConfig::new(data_dir.clone(), "zoom", 48_000, 60);
        let sid = session_cfg.session_client_id.clone();
        let writer = ChunkedSessionWriter::create(session_cfg).unwrap();

        let armed = AtomicBool::new(true);
        let (_ctrl_tx, ctrl_rx) = mpsc::sync_channel(CONTROL_CHANNEL_CAPACITY);
        let stop_flag = AtomicBool::new(true);
        let err = run_mixer_loop_with_context(
            MixerSink::Recording(RecordingSink::Chunked(Box::new(writer))),
            mic_rx,
            sys_rx,
            MixerLoopContext {
                config: cfg,
                capture_armed: &armed,
                ctrl_rx,
                stop_flag: &stop_flag,
                defer_seal: None,
                frames_written_live: None,
                max_frames: 100,
            },
        )
        .expect_err("expected RIFF capacity limit error");
        assert!(err.downcast_ref::<RiffCapacityLimitError>().is_some());

        assert!(
            !staging_root(&data_dir).join(&sid).exists(),
            "staging dir must not remain stranded after RIFF limit seal"
        );
        let outbox = Outbox::new(data_dir.clone());
        let entries = outbox.list().unwrap();
        assert_eq!(entries.len(), 1);
        assert_eq!(entries[0].session_client_id, sid);
        let (spec, left, right) = read_stereo_wav(&entries[0].audio_path);
        assert_eq!(spec.channels, 2);
        assert_eq!(left.len(), 100);
        assert_eq!(right.len(), 100);

        let _ = std::fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn ogg_opus_chunked_recording_and_standby_promotion_are_not_capped_at_wav_riff_limit() {
        let data_dir = temp_wav_path("ogg-opus-no-riff-cap").with_extension("dir");
        let _ = std::fs::remove_dir_all(&data_dir);
        std::fs::create_dir_all(&data_dir).unwrap();
        let mut ogg_cfg = ChunkedSessionConfig::new(data_dir.clone(), "zoom", 48_000, 60);
        ogg_cfg.audio_codec = AudioCodec::OggOpus;
        let ogg_writer = ChunkedSessionWriter::create(ogg_cfg.clone()).unwrap();
        let ogg_sink = MixerSink::Recording(RecordingSink::Chunked(Box::new(ogg_writer)));
        assert_eq!(ogg_sink.max_frames(), u64::MAX);
        drop(ogg_sink);
        let _ = std::fs::remove_dir_all(&data_dir);
        std::fs::create_dir_all(&data_dir).unwrap();

        let wav_cfg = ChunkedSessionConfig::new(data_dir.clone(), "zoom", 48_000, 60);
        let wav_writer = ChunkedSessionWriter::create(wav_cfg).unwrap();
        let wav_sink = MixerSink::Recording(RecordingSink::Chunked(Box::new(wav_writer)));
        assert_eq!(wav_sink.max_frames(), MAX_RIFF_PCM_FRAMES);
        drop(wav_sink);

        let (mut mic_tx, mic_rx) = create_ring_buffer(4_096);
        let (mut sys_tx, sys_rx) = create_ring_buffer(4_096);
        let tone = sine_wave(440.0, 48_000, 250, 0.5);
        assert_eq!(mic_tx.push_slice(&tone), 250);
        assert_eq!(sys_tx.push_slice(&tone), 250);

        let armed = Arc::new(AtomicBool::new(true));
        let armed_bg = Arc::clone(&armed);
        let (ctrl_tx, ctrl_rx) = mpsc::sync_channel(CONTROL_CHANNEL_CAPACITY);
        let stop_flag = Arc::new(AtomicBool::new(false));
        let stop_bg = Arc::clone(&stop_flag);
        let mut promote_cfg = ChunkedSessionConfig::new(data_dir.clone(), "feishu", 48_000, 60);
        promote_cfg.audio_codec = AudioCodec::OggOpus;

        let handle = thread::spawn(move || {
            run_mixer_loop_with_context(
                MixerSink::Standby(PreRollBuffer::for_duration(48_000, 1)),
                mic_rx,
                sys_rx,
                MixerLoopContext {
                    config: MixerConfig::new(48_000, 48_000, 48_000),
                    capture_armed: &armed_bg,
                    ctrl_rx,
                    stop_flag: &stop_bg,
                    defer_seal: None,
                    frames_written_live: None,
                    max_frames: 100,
                },
            )
        });

        let (ack_tx, ack_rx) = mpsc::sync_channel(1);
        ctrl_tx
            .send(MixerControlMsg::PromoteToRecording {
                target: RecordingTarget::Chunked(promote_cfg),
                cancel_flag: None,
                ack: ack_tx,
            })
            .unwrap();
        let _flushed = ack_rx.recv().unwrap().unwrap();
        let more = sine_wave(880.0, 48_000, 150, 0.5);
        assert_eq!(mic_tx.push_slice(&more), 150);
        assert_eq!(sys_tx.push_slice(&more), 150);
        thread::sleep(Duration::from_millis(50));
        stop_flag.store(true, Ordering::Release);

        let stats = handle.join().unwrap().unwrap();
        assert!(
            stats.frames_written >= 400,
            "expected >= 400 frames without hitting WAV max_frames=100, got {}",
            stats.frames_written
        );
        let sealed = stats.sealed_session.expect("sealed ogg");
        assert_eq!(sealed.meta.codec.as_deref(), Some("ogg_opus"));
        assert!(sealed.audio_path.ends_with("audio.ogg"));

        let _ = std::fs::remove_dir_all(&data_dir);
    }
}
