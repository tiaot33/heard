use std::collections::HashMap;
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::Instant;

use serde::{Deserialize, Serialize};
use thiserror::Error;

use crate::audio::{DecodedAudio, TARGET_SAMPLE_RATE};
use crate::config::PipelineConfig;

const SAMPLE_RATE_F64: f64 = TARGET_SAMPLE_RATE as f64;
const MAX_OVERLAP_UNITS: usize = 32;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Default, Serialize, Deserialize)]
pub enum ResponseFormat {
    #[default]
    VerboseJson,
    DiarizedJson,
}

impl ResponseFormat {
    pub fn parse_opt(raw: Option<&str>) -> Result<Self, String> {
        match raw.map(str::trim).filter(|s| !s.is_empty()) {
            None | Some("verbose_json") => Ok(Self::VerboseJson),
            Some("diarized_json") => Ok(Self::DiarizedJson),
            Some(other) => Err(format!(
                "unsupported response_format {other:?}; expected verbose_json or diarized_json"
            )),
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
pub struct SampleSpan {
    pub start_sample: usize,
    pub end_sample: usize,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct PackedChunk {
    pub start_sample: usize,
    pub end_sample: usize,
    pub overlaps_prev: bool,
}

#[derive(Debug, Clone)]
pub struct VadParams {
    pub threshold: f64,
    pub min_speech_ms: i32,
    pub min_silence_ms: i32,
    pub speech_pad_ms: i32,
    pub max_speech_ms: i32,
}

#[derive(Debug, Clone)]
pub struct AsrChunkOutput {
    pub text: String,
    pub confidence: Option<f64>,
}

#[derive(Debug, Clone, Copy)]
pub struct RawSpeakerTurn {
    pub start_ms: i64,
    pub end_ms: i64,
    pub speaker_id: i32,
    pub confidence: f32,
}

#[derive(Debug, Clone, Copy, PartialEq)]
pub struct ResolvedSpeakerTurn {
    pub start_sec: f64,
    pub end_sec: f64,
    pub speaker_id: i32,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct TranscriptSegment {
    pub start: f64,
    pub end: f64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub speaker: Option<String>,
    pub text: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub confidence: Option<f64>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct TranscriptionResponse {
    pub text: String,
    pub duration: f64,
    pub segments: Vec<TranscriptSegment>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct PipelineMetrics {
    pub vad_ms: f64,
    pub asr_ms: f64,
    pub diar_ms: f64,
    pub align_ms: f64,
    pub vad_chunks: usize,
    pub retranscribed_slices: usize,
}

#[derive(Debug, Error)]
pub enum EngineError {
    #[error("request cancelled by client disconnect")]
    Cancelled,
    #[error("unsupported language {0:?}")]
    UnsupportedLanguage(String),
    #[error("inference failure: {0}")]
    Internal(String),
}

pub trait BackendRuntime {
    fn run_vad(
        &mut self,
        pcm: &[f32],
        params: &VadParams,
        cancel: &AtomicBool,
    ) -> Result<Vec<SampleSpan>, EngineError>;

    fn run_asr(
        &mut self,
        pcm: &[f32],
        language: Option<&str>,
        hotwords: &[String],
        cancel: &AtomicBool,
    ) -> Result<AsrChunkOutput, EngineError>;

    fn run_diarize(
        &mut self,
        pcm: &[f32],
        cancel: &AtomicBool,
    ) -> Result<Vec<RawSpeakerTurn>, EngineError>;
}

#[derive(Debug, Clone)]
struct WorkingSegment {
    start: f64,
    end: f64,
    raw_speaker: Option<i32>,
    text: String,
    confidence: Option<f64>,
}

#[allow(clippy::too_many_arguments)]
pub fn run_transcription_pipeline(
    runtime: &mut dyn BackendRuntime,
    audio: &DecodedAudio,
    cfg: &PipelineConfig,
    format: ResponseFormat,
    language: Option<&str>,
    hotwords: &[String],
    nearfield_filter: bool,
    cancel: &AtomicBool,
) -> Result<(TranscriptionResponse, PipelineMetrics), EngineError> {
    check_cancel(cancel)?;

    let duration = sanitize_non_negative_finite(audio.duration_sec);
    let mut metrics = PipelineMetrics::default();

    // 1. Short-circuit pure zero / non-finite silence immediately without touching VAD/ASR/diarizer.
    if audio.is_silent || audio.samples.is_empty() || duration <= 0.0 {
        return Ok((
            TranscriptionResponse {
                text: String::new(),
                duration,
                segments: Vec::new(),
            },
            metrics,
        ));
    }

    // 2. Run Silero VAD v6.2 over full 16 kHz PCM.
    let vad_params = VadParams {
        threshold: cfg.vad_threshold,
        min_speech_ms: cfg.vad_min_speech_ms,
        min_silence_ms: cfg.vad_min_silence_ms,
        speech_pad_ms: cfg.vad_speech_pad_ms,
        max_speech_ms: (cfg.max_chunk_sec * 1000.0).round() as i32,
    };
    let t_vad = Instant::now();
    let raw_vad_spans = runtime.run_vad(&audio.samples, &vad_params, cancel)?;
    metrics.vad_ms = t_vad.elapsed().as_secs_f64() * 1000.0;
    check_cancel(cancel)?;

    let (effective_vad_spans, rejected_vad_spans) = if nearfield_filter {
        filter_nearfield_sample_spans(&raw_vad_spans, &audio.samples, cfg)
    } else {
        (raw_vad_spans, Vec::new())
    };

    let chunks = pack_vad_intervals_with_barriers(
        &effective_vad_spans,
        &rejected_vad_spans,
        audio.samples.len(),
        cfg,
    );
    metrics.vad_chunks = chunks.len();

    if chunks.is_empty() {
        return Ok((
            TranscriptionResponse {
                text: String::new(),
                duration,
                segments: Vec::new(),
            },
            metrics,
        ));
    }

    // 3. Initial ASR pass across bounded VAD chunks with exact sample-index timestamps.
    let t_asr = Instant::now();
    let mut initial_segments: Vec<WorkingSegment> = Vec::with_capacity(chunks.len());

    for chunk in &chunks {
        check_cancel(cancel)?;
        let slice = &audio.samples[chunk.start_sample..chunk.end_sample];
        if slice.is_empty() {
            continue;
        }
        let out = runtime.run_asr(slice, language, hotwords, cancel)?;
        let mut text = out.text.trim().to_owned();
        if text.is_empty() {
            continue;
        }
        let mut start_sec = chunk.start_sample as f64 / SAMPLE_RATE_F64;
        let end_sec = chunk.end_sample as f64 / SAMPLE_RATE_F64;

        if chunk.overlaps_prev
            && let Some(prev) = initial_segments.last()
            && start_sec < prev.end
        {
            text = dedupe_overlap_text(&prev.text, &text);
            start_sec = start_sec.max(prev.end).min(end_sec);
        }

        if text.is_empty() {
            continue;
        }

        initial_segments.push(WorkingSegment {
            start: start_sec,
            end: end_sec,
            raw_speaker: None,
            text,
            confidence: sanitize_confidence(out.confidence),
        });
    }
    metrics.asr_ms = t_asr.elapsed().as_secs_f64() * 1000.0;

    if initial_segments.is_empty() {
        return Ok((
            TranscriptionResponse {
                text: String::new(),
                duration,
                segments: Vec::new(),
            },
            metrics,
        ));
    }

    // 4. Optional within-session speaker diarization + turn-aligned re-transcription.
    let working_segments = match format {
        ResponseFormat::VerboseJson => initial_segments,
        ResponseFormat::DiarizedJson => {
            check_cancel(cancel)?;
            let t_diar = Instant::now();
            let diar_res = runtime.run_diarize(&audio.samples, cancel);
            metrics.diar_ms = t_diar.elapsed().as_secs_f64() * 1000.0;

            match diar_res {
                Err(EngineError::Cancelled) => return Err(EngineError::Cancelled),
                Err(err) => {
                    tracing::warn!(
                        "diarizer failed ({err}); falling back to single speaker spk_0 without discarding ASR text"
                    );
                    initial_segments
                        .into_iter()
                        .map(|mut seg| {
                            seg.raw_speaker = Some(1);
                            seg
                        })
                        .collect()
                }
                Ok(raw_turns) => {
                    let t_align = Instant::now();
                    let duration_ms = ((audio.samples.len() as u64 * 1000)
                        / u64::from(TARGET_SAMPLE_RATE))
                        as i64;
                    let turns = resolve_speaker_turns(&raw_turns, duration_ms.max(10));
                    let aligned = align_and_retranscribe_turns(
                        runtime,
                        &audio.samples,
                        initial_segments,
                        &turns,
                        cfg,
                        language,
                        hotwords,
                        cancel,
                        &mut metrics.retranscribed_slices,
                    )?;
                    metrics.align_ms = t_align.elapsed().as_secs_f64() * 1000.0;
                    aligned
                }
            }
        }
    };

    // 5. Strict JSON invariants, pause merging, and first-appearance speaker normalization.
    let response = finalize_response(working_segments, duration, cfg, format);
    Ok((response, metrics))
}

fn check_cancel(cancel: &AtomicBool) -> Result<(), EngineError> {
    if cancel.load(Ordering::Relaxed) {
        Err(EngineError::Cancelled)
    } else {
        Ok(())
    }
}

const NEARFIELD_FRAME_SAMPLES: usize = 800; // 50 ms @ 16 kHz
const NEARFIELD_MIN_TAIL_SAMPLES: usize = 200; // 12.5 ms @ 16 kHz

fn compute_frame_dbfs(frame: &[f32]) -> f64 {
    if frame.is_empty() {
        return -100.0;
    }
    let sum_sq: f64 = frame
        .iter()
        .map(|&x| {
            let v = f64::from(x);
            if v.is_finite() { v * v } else { 0.0 }
        })
        .sum();
    let rms = (sum_sq / (frame.len() as f64)).sqrt();
    20.0 * rms.max(1e-10).log10()
}

/// Computes both the 90th-percentile 50 ms frame RMS loudness (`p90_db` in dBFS) and the
/// cumulative duration (`loud_ms` in milliseconds) of evaluated frames reaching `>= anchor_db`
/// across a 16 kHz mono PCM span.
///
/// - Frames are 800 samples (50 ms @ 16 kHz); a trailing tail with `>= 200` samples also counts as
///   a frame; if the entire slice has `< 200` samples (and is non-empty), it counts as one frame.
/// - Silence padding frames (e.g. Silero VAD's 200 ms pre/post pad) and weak background frames do
///   not contribute to `loud_ms`, preventing padded short bursts from masquerading as `>= 400 ms`
///   near-field anchors.
/// - Empty slices return `(-100.0, 0)`.
/// - Non-finite sample values are treated as `0.0`.
pub fn compute_span_loudness(pcm: &[f32], anchor_db: f64) -> (f64, i64) {
    if pcm.is_empty() {
        return (-100.0, 0);
    }
    if pcm.len() < NEARFIELD_MIN_TAIL_SAMPLES {
        let db = compute_frame_dbfs(pcm);
        let loud_ms = if anchor_db.is_finite() && db.is_finite() && db >= anchor_db {
            ((pcm.len() as f64 * 1000.0) / SAMPLE_RATE_F64).round() as i64
        } else {
            0
        };
        return (db, loud_ms);
    }

    let mut frame_dbs = Vec::with_capacity(pcm.len().div_ceil(NEARFIELD_FRAME_SAMPLES));
    let mut loud_samples: usize = 0;
    for chunk in pcm.chunks(NEARFIELD_FRAME_SAMPLES) {
        if chunk.len() == NEARFIELD_FRAME_SAMPLES || chunk.len() >= NEARFIELD_MIN_TAIL_SAMPLES {
            let db = compute_frame_dbfs(chunk);
            if anchor_db.is_finite() && db.is_finite() && db >= anchor_db {
                loud_samples += chunk.len();
            }
            frame_dbs.push(db);
        }
    }
    if frame_dbs.is_empty() {
        return (-100.0, 0);
    }

    frame_dbs.sort_by(f64::total_cmp);
    let n = frame_dbs.len();
    let p90_db = if n == 1 {
        frame_dbs[0]
    } else {
        let idx = (n - 1) as f64 * 0.90;
        let lo = idx.floor() as usize;
        let hi = (lo + 1).min(n - 1);
        let frac = idx - (lo as f64);
        frame_dbs[lo] + frac * (frame_dbs[hi] - frame_dbs[lo])
    };
    let loud_ms = ((loud_samples as f64 * 1000.0) / SAMPLE_RATE_F64).round() as i64;
    (p90_db, loud_ms)
}

/// Computes the 90th-percentile 50 ms frame RMS loudness (in dBFS) across a 16 kHz mono PCM span.
pub fn compute_span_p90_dbfs(pcm: &[f32]) -> f64 {
    compute_span_loudness(pcm, f64::INFINITY).0
}

fn compute_nearfield_retention_mask(
    spans: &[(i64, i64, f64, i64)],
    cfg: &PipelineConfig,
) -> Vec<bool> {
    let anchor_min_ms = i64::from(cfg.nearfield_anchor_min_ms.max(0));
    let window_ms = (cfg.nearfield_window_sec.max(0.0) * 1000.0).round() as i64;

    let mut raw_windows: Vec<(i64, i64)> = Vec::new();
    for &(s, e, db, loud_ms) in spans {
        if e > s && db.is_finite() && db >= cfg.nearfield_anchor_db && loud_ms >= anchor_min_ms {
            let w_start = s.saturating_sub(window_ms).max(0);
            let w_end = e.saturating_add(window_ms);
            raw_windows.push((w_start, w_end));
        }
    }

    raw_windows.sort_by_key(|&(ws, we)| (ws, we));
    let mut windows: Vec<(i64, i64)> = Vec::with_capacity(raw_windows.len());
    for (ws, we) in raw_windows {
        if let Some(last) = windows.last_mut()
            && ws <= last.1
        {
            last.1 = last.1.max(we);
        } else {
            windows.push((ws, we));
        }
    }

    spans
        .iter()
        .map(|&(s, e, db, _)| {
            if e <= s || !db.is_finite() {
                return false;
            }
            if db >= cfg.nearfield_anchor_db {
                return true;
            }
            db >= cfg.nearfield_keep_db && windows.iter().any(|&(ws, we)| s <= we && e >= ws)
        })
        .collect()
}

/// Dual-threshold near-field anchor filter over millisecond VAD spans
/// `(start_ms, end_ms, p90_db, loud_ms)`.
///
/// - Each span is evaluated independently without pre-merging adjacent/overlapping spans so a
///   short loud transient can never borrow duration from neighboring or overlapping weak background
///   speech (2 s chunk overlap in `/v1/audio/vad` already preserves complete `<= 2 s` utterances).
/// - Non-finite `p90_db` (`NaN` / `+Inf` / `-Inf`) is treated as invalid and never opens a window
///   or survives filtering.
/// - Spans with `p90_db >= nearfield_anchor_db` AND `loud_ms >= nearfield_anchor_min_ms` open a
///   bidirectional `[start_ms - window, end_ms + window]` conversation activation window.
/// - A span is retained iff `p90_db >= nearfield_anchor_db` (preserving short near-field
///   backchannels without opening a window) OR (`p90_db >= nearfield_keep_db` AND it overlaps any
///   merged activation window).
pub fn filter_nearfield_spans_ms(
    spans: &[(i64, i64, f64, i64)],
    cfg: &PipelineConfig,
) -> Vec<(i64, i64)> {
    let mut cleaned: Vec<(i64, i64, f64, i64)> = spans
        .iter()
        .filter_map(|&(s, e, db, loud_ms)| {
            let start = s.max(0);
            if e <= start || !db.is_finite() {
                return None;
            }
            Some((start, e, db, loud_ms.max(0)))
        })
        .collect();

    if cleaned.is_empty() {
        return Vec::new();
    }

    cleaned.sort_by(|a, b| a.0.cmp(&b.0).then(a.1.cmp(&b.1)));
    let mask = compute_nearfield_retention_mask(&cleaned, cfg);

    cleaned
        .into_iter()
        .zip(mask)
        .filter_map(|((s, e, _, _), keep)| keep.then_some((s, e)))
        .collect()
}

/// Sample-accurate near-field partitioner for full-clip 16 kHz PCM VAD spans, returning
/// `(kept_spans, rejected_spans)` so downstream chunk packing never merges across rejected spans.
pub fn filter_nearfield_sample_spans(
    raw_spans: &[SampleSpan],
    pcm: &[f32],
    cfg: &PipelineConfig,
) -> (Vec<SampleSpan>, Vec<SampleSpan>) {
    if raw_spans.is_empty() || pcm.is_empty() {
        return (Vec::new(), Vec::new());
    }

    let total_samples = pcm.len();
    let mut cleaned: Vec<SampleSpan> = raw_spans
        .iter()
        .filter_map(|s| {
            let start = s.start_sample.min(total_samples);
            let end = s.end_sample.min(total_samples);
            (end > start).then_some(SampleSpan {
                start_sample: start,
                end_sample: end,
            })
        })
        .collect();

    if cleaned.is_empty() {
        return (Vec::new(), Vec::new());
    }

    cleaned.sort_by_key(|s| (s.start_sample, s.end_sample));

    let mut ms_entries: Vec<(i64, i64, f64, i64)> = Vec::with_capacity(cleaned.len());
    for sp in &cleaned {
        let (p90_db, loud_ms) =
            compute_span_loudness(&pcm[sp.start_sample..sp.end_sample], cfg.nearfield_anchor_db);
        let start_ms = ((sp.start_sample as u64 * 1000) / u64::from(TARGET_SAMPLE_RATE)) as i64;
        let dur_ms =
            (((sp.end_sample - sp.start_sample) as u64 * 1000) / u64::from(TARGET_SAMPLE_RATE))
                as i64;
        let end_ms = start_ms.saturating_add(dur_ms.max(1));
        ms_entries.push((start_ms, end_ms, p90_db, loud_ms));
    }

    let mask = compute_nearfield_retention_mask(&ms_entries, cfg);
    let mut kept = Vec::with_capacity(cleaned.len());
    let mut rejected = Vec::new();
    for (sp, keep) in cleaned.into_iter().zip(mask) {
        if keep {
            kept.push(sp);
        } else {
            rejected.push(sp);
        }
    }
    (kept, rejected)
}

/// Packs discrete Silero VAD intervals into bounded chunks (`max_chunk_sec`, `merge_gap_sec`,
/// `overlap_sec`) using exact sample indices.
pub fn pack_vad_intervals(
    raw_spans: &[SampleSpan],
    total_samples: usize,
    cfg: &PipelineConfig,
) -> Vec<PackedChunk> {
    pack_vad_intervals_with_barriers(raw_spans, &[], total_samples, cfg)
}

/// Packs discrete VAD intervals into bounded chunks while refusing to greedily bridge any pause
/// `[cur.end_sample, next.start_sample]` that overlaps a rejected VAD span in `rejected_spans`.
pub fn pack_vad_intervals_with_barriers(
    raw_spans: &[SampleSpan],
    rejected_spans: &[SampleSpan],
    total_samples: usize,
    cfg: &PipelineConfig,
) -> Vec<PackedChunk> {
    if raw_spans.is_empty() || total_samples == 0 {
        return Vec::new();
    }

    let mut cleaned: Vec<SampleSpan> = raw_spans
        .iter()
        .filter_map(|s| {
            let start = s.start_sample.min(total_samples);
            let end = s.end_sample.min(total_samples);
            (end > start).then_some(SampleSpan {
                start_sample: start,
                end_sample: end,
            })
        })
        .collect();

    if cleaned.is_empty() {
        return Vec::new();
    }

    let barriers: Vec<SampleSpan> = rejected_spans
        .iter()
        .filter_map(|s| {
            let start = s.start_sample.min(total_samples);
            let end = s.end_sample.min(total_samples);
            (end > start).then_some(SampleSpan {
                start_sample: start,
                end_sample: end,
            })
        })
        .collect();

    cleaned.sort_by_key(|s| (s.start_sample, s.end_sample));

    // Merge overlapping or directly adjacent kept VAD spans first.
    let mut coalesced: Vec<SampleSpan> = Vec::with_capacity(cleaned.len());
    for span in cleaned {
        if let Some(last) = coalesced.last_mut()
            && span.start_sample <= last.end_sample
        {
            last.end_sample = last.end_sample.max(span.end_sample);
        } else {
            coalesced.push(span);
        }
    }

    let max_samples = ((cfg.max_chunk_sec * SAMPLE_RATE_F64).round() as usize).max(1600);
    let merge_gap_samples = (cfg.merge_gap_sec.max(0.0) * SAMPLE_RATE_F64).round() as usize;
    let overlap_samples = ((cfg.overlap_sec.max(0.0) * SAMPLE_RATE_F64).round() as usize)
        .min(max_samples.saturating_sub(160));
    let stride_samples = max_samples.saturating_sub(overlap_samples).max(160);

    // Pack across pauses <= merge_gap_samples as long as total chunk <= max_samples AND no
    // rejected background VAD span falls inside the gap [cur.end_sample, span.start_sample].
    let mut grouped: Vec<SampleSpan> = Vec::with_capacity(coalesced.len());
    for span in coalesced {
        if let Some(cur) = grouped.last_mut() {
            let cur_len = cur.end_sample - cur.start_sample;
            let gap = span.start_sample.saturating_sub(cur.end_sample);
            let combined_len = span.end_sample - cur.start_sample;
            let crosses_rejected = barriers
                .iter()
                .any(|rej| rej.start_sample < span.start_sample && rej.end_sample > cur.end_sample);
            if !crosses_rejected
                && cur_len < max_samples
                && gap <= merge_gap_samples
                && combined_len <= max_samples
            {
                cur.end_sample = span.end_sample;
                continue;
            }
        }
        grouped.push(span);
    }

    // Slice any span exceeding max_samples into overlapping sliding windows.
    let mut packed = Vec::with_capacity(grouped.len());
    for group in grouped {
        let len = group.end_sample - group.start_sample;
        if len <= max_samples {
            packed.push(PackedChunk {
                start_sample: group.start_sample,
                end_sample: group.end_sample,
                overlaps_prev: false,
            });
            continue;
        }

        let mut start = group.start_sample;
        let mut first = true;
        loop {
            let end = (start + max_samples).min(group.end_sample);
            packed.push(PackedChunk {
                start_sample: start,
                end_sample: end,
                overlaps_prev: !first && overlap_samples > 0,
            });
            if end >= group.end_sample {
                break;
            }
            first = false;
            start += stride_samples;
        }
    }

    packed
}

#[derive(Debug, Clone)]
struct MatchUnit {
    norm: String,
    is_ascii_word: bool,
    start_byte: usize,
    end_byte: usize,
}

fn tokenize_match_units(text: &str) -> Vec<MatchUnit> {
    let mut units = Vec::new();
    let mut chars = text.char_indices().peekable();

    while let Some(&(idx, ch)) = chars.peek() {
        if ch.is_ascii_alphanumeric() {
            let start_byte = idx;
            let mut end_byte = idx;
            let mut word = String::new();
            while let Some(&(i, c)) = chars.peek() {
                if c.is_ascii_alphanumeric() {
                    word.push(c.to_ascii_lowercase());
                    end_byte = i + c.len_utf8();
                    chars.next();
                } else {
                    break;
                }
            }
            units.push(MatchUnit {
                norm: word,
                is_ascii_word: true,
                start_byte,
                end_byte,
            });
        } else if !ch.is_ascii() && ch.is_alphanumeric() {
            let end_byte = idx + ch.len_utf8();
            units.push(MatchUnit {
                norm: ch.to_string(),
                is_ascii_word: false,
                start_byte: idx,
                end_byte,
            });
            chars.next();
        } else {
            chars.next();
        }
    }
    units
}

/// Deduplicates repeated suffix of `prev` against prefix of `curr`, respecting whole ASCII word
/// boundaries (so ASCII words are never cut mid-word) while supporting CJK character overlaps.
pub fn dedupe_overlap_text(prev: &str, curr: &str) -> String {
    let curr_trimmed = curr.trim();
    let prev_units = tokenize_match_units(prev);
    let curr_units = tokenize_match_units(curr_trimmed);
    if prev_units.is_empty() || curr_units.is_empty() {
        return curr_trimmed.to_owned();
    }

    let max_k = prev_units
        .len()
        .min(curr_units.len())
        .min(MAX_OVERLAP_UNITS);

    // Allow `skip = 0` (exact prefix match), or `skip = 1` ONLY when a hard window boundary
    // clipped an ASCII word in half (so `curr_units[0]` sits at byte 0 and is a strict ASCII suffix
    // fragment of the preceding ASCII word in `prev`, e.g. "... MLX Whisper" + "X Whisper ...").
    // This prevents deleting leading negation tokens like "同意" + "不同意修改" or "do it" + "never do it".
    let mut best_end_unit: Option<usize> = None;
    'search: for k in (1..=max_k).rev() {
        let p_slice = &prev_units[prev_units.len() - k..];
        for skip in 0..=1usize {
            if skip + k > curr_units.len() {
                continue;
            }
            if skip == 1 {
                if k < 2 || prev_units.len() <= k || curr_units[0].start_byte != 0 {
                    continue;
                }
                let prev_before = &prev_units[prev_units.len() - k - 1];
                let first_curr = &curr_units[0];
                if !prev_before.is_ascii_word
                    || !first_curr.is_ascii_word
                    || prev_before.norm.len() <= first_curr.norm.len()
                    || !prev_before.norm.ends_with(&first_curr.norm)
                {
                    continue;
                }
            }
            let c_slice = &curr_units[skip..skip + k];
            if p_slice
                .iter()
                .zip(c_slice.iter())
                .all(|(a, b)| a.is_ascii_word == b.is_ascii_word && a.norm == b.norm)
            {
                if skip == 0 && k == 1 && c_slice[0].is_ascii_word && c_slice[0].norm.len() < 3 {
                    continue;
                }
                best_end_unit = Some(skip + k - 1);
                break 'search;
            }
        }
    }

    let Some(end_unit_idx) = best_end_unit else {
        return curr_trimmed.to_owned();
    };

    let cut_byte = curr_units[end_unit_idx].end_byte;
    let rest = &curr_trimmed[cut_byte..];
    trim_leading_join_punct(rest).to_owned()
}

fn trim_leading_join_punct(s: &str) -> &str {
    s.trim_start_matches(|c: char| {
        c.is_whitespace()
            || matches!(
                c,
                ',' | '，' | '.' | '。' | '、' | ';' | '；' | ':' | '：' | '?' | '？' | '!' | '！'
            )
    })
}

/// Resolves raw speaker-grouped (and potentially overlapping) Nemotron segments onto a 10 ms
/// timeline, carving out shorter interjections cleanly and returning chronological non-overlapping
/// speaker turns.
pub fn resolve_speaker_turns(
    raw_turns: &[RawSpeakerTurn],
    total_duration_ms: i64,
) -> Vec<ResolvedSpeakerTurn> {
    if raw_turns.is_empty() || total_duration_ms <= 0 {
        return Vec::new();
    }

    let n_frames = ((total_duration_ms + 9) / 10) as usize;
    if n_frames == 0 {
        return Vec::new();
    }

    #[derive(Clone, Copy)]
    struct FrameOwner {
        speaker_id: i32,
        turn_dur_ms: i64,
        confidence: f32,
    }

    let mut grid: Vec<Option<FrameOwner>> = vec![None; n_frames];

    for raw in raw_turns {
        if raw.speaker_id <= 0 {
            continue;
        }
        let t0 = raw.start_ms.clamp(0, total_duration_ms);
        let t1 = raw.end_ms.clamp(0, total_duration_ms);
        if t1 <= t0 {
            continue;
        }
        let dur = t1 - t0;
        let conf = if raw.confidence.is_finite() {
            raw.confidence
        } else {
            0.5
        };
        let f0 = (t0 / 10) as usize;
        let f1 = (((t1 + 9) / 10) as usize).min(n_frames);

        for slot in &mut grid[f0..f1] {
            let replace = match *slot {
                None => true,
                Some(cur) => {
                    // Prefer the shorter turn (interjection carving), tie-break on higher confidence.
                    dur < cur.turn_dur_ms || (dur == cur.turn_dur_ms && conf > cur.confidence)
                }
            };
            if replace {
                *slot = Some(FrameOwner {
                    speaker_id: raw.speaker_id,
                    turn_dur_ms: dur,
                    confidence: conf,
                });
            }
        }
    }

    let mut resolved = Vec::new();
    let mut idx = 0usize;
    while idx < n_frames {
        let Some(owner) = grid[idx] else {
            idx += 1;
            continue;
        };
        let start_frame = idx;
        idx += 1;
        while idx < n_frames && grid[idx].is_some_and(|o| o.speaker_id == owner.speaker_id) {
            idx += 1;
        }
        let start_sec = (start_frame as f64) * 0.01;
        let end_sec = ((idx as f64) * 0.01).min(total_duration_ms as f64 / 1000.0);
        if end_sec > start_sec {
            resolved.push(ResolvedSpeakerTurn {
                start_sec,
                end_sec,
                speaker_id: owner.speaker_id,
            });
        }
    }

    resolved
}

#[allow(clippy::too_many_arguments)]
fn align_and_retranscribe_turns(
    runtime: &mut dyn BackendRuntime,
    pcm: &[f32],
    initial_segments: Vec<WorkingSegment>,
    turns: &[ResolvedSpeakerTurn],
    cfg: &PipelineConfig,
    language: Option<&str>,
    hotwords: &[String],
    cancel: &AtomicBool,
    retranscribed_slices: &mut usize,
) -> Result<Vec<WorkingSegment>, EngineError> {
    if turns.is_empty() {
        tracing::warn!(
            "diarizer returned 0 speaker turns for speech clip; falling back to single speaker spk_0"
        );
        return Ok(initial_segments
            .into_iter()
            .map(|mut seg| {
                seg.raw_speaker = Some(1);
                seg
            })
            .collect());
    }

    let min_overlap_samples = (cfg.turn_min_overlap_sec * SAMPLE_RATE_F64).round() as usize;
    let min_slice_samples = (cfg.turn_min_slice_sec * SAMPLE_RATE_F64).round() as usize;
    let mut output = Vec::with_capacity(initial_segments.len() * 2);

    for seg in initial_segments {
        check_cancel(cancel)?;

        // Clip turns to [seg.start, seg.end], filter >= turn_min_overlap_sec using integer sample
        // counts (eliminating float subtraction jitter on exact 100ms turns), and coalesce same-speaker turns.
        let mut clipped: Vec<ResolvedSpeakerTurn> = Vec::new();
        for t in turns {
            if t.end_sec <= seg.start {
                continue;
            }
            if t.start_sec >= seg.end {
                break;
            }
            let ov_start = t.start_sec.max(seg.start);
            let ov_end = t.end_sec.min(seg.end);
            let ov_s0 = (ov_start * SAMPLE_RATE_F64).round() as usize;
            let ov_s1 = (ov_end * SAMPLE_RATE_F64).round() as usize;
            if ov_s1.saturating_sub(ov_s0) < min_overlap_samples {
                continue;
            }
            if let Some(last) = clipped.last_mut()
                && last.speaker_id == t.speaker_id
            {
                last.end_sec = ov_end;
            } else {
                clipped.push(ResolvedSpeakerTurn {
                    start_sec: ov_start,
                    end_sec: ov_end,
                    speaker_id: t.speaker_id,
                });
            }
        }

        if clipped.is_empty() {
            let fallback_spk = nearest_speaker(turns, seg.start, seg.end).unwrap_or(1);
            output.push(WorkingSegment {
                raw_speaker: Some(fallback_spk),
                ..seg
            });
            continue;
        }

        // Count distinct speakers (since consecutive identical speakers were merged, len == 1 => single speaker).
        if clipped.len() == 1 {
            output.push(WorkingSegment {
                raw_speaker: Some(clipped[0].speaker_id),
                ..seg
            });
            continue;
        }

        // >= 2 distinct speaker turns overlap this ASR segment!
        // Partition [seg.start, seg.end] along turn midpoints and re-transcribe directly WITHOUT VAD re-gating.
        // Skip individual micro-short turns (<= 300ms, e.g. a 0.15s breath/pause detected by Nemotron)
        // that decode to empty text so they never collapse an entire 28s multi-speaker chunk onto
        // `dominant_speaker`. For longer turns (> 300ms) that decode empty or any ASR error, fall
        // back to the intact initial segment so real speech is never silently dropped.
        const MAX_EMPTY_MICRO_TURN_SAMPLES: usize = 4_800; // 300 ms @ 16 kHz
        let mut sub_segments = Vec::with_capacity(clipped.len());
        let mut retranscribe_incomplete = false;
        for i in 0..clipped.len() {
            check_cancel(cancel)?;
            let slice_start = if i == 0 {
                seg.start
            } else {
                0.5 * (clipped[i - 1].end_sec + clipped[i].start_sec)
            };
            let slice_end = if i + 1 == clipped.len() {
                seg.end
            } else {
                0.5 * (clipped[i].end_sec + clipped[i + 1].start_sec)
            };

            let s0 = ((slice_start * SAMPLE_RATE_F64).round() as usize).min(pcm.len());
            let s1 = ((slice_end * SAMPLE_RATE_F64).round() as usize).min(pcm.len());
            let slice_samples = s1.saturating_sub(s0);
            if slice_samples < min_slice_samples {
                continue;
            }
            let exact_start = s0 as f64 / SAMPLE_RATE_F64;
            let exact_end = s1 as f64 / SAMPLE_RATE_F64;

            // CRITICAL: Call run_asr directly on the Nemotron turn slice — NEVER re-run Silero VAD!
            *retranscribed_slices += 1;
            match runtime.run_asr(&pcm[s0..s1], language, hotwords, cancel) {
                Ok(sub_out) => {
                    let trimmed = sub_out.text.trim().to_owned();
                    if trimmed.is_empty() {
                        if slice_samples <= MAX_EMPTY_MICRO_TURN_SAMPLES {
                            tracing::debug!(
                                "skipping empty micro-short turn slice on [{exact_start:.2}s..{exact_end:.2}s] (speaker={})",
                                clipped[i].speaker_id
                            );
                            continue;
                        }
                        tracing::warn!(
                            "turn-slice re-transcription produced empty text on [{exact_start:.2}s..{exact_end:.2}s]; falling back to intact initial segment"
                        );
                        retranscribe_incomplete = true;
                        break;
                    }
                    sub_segments.push(WorkingSegment {
                        start: exact_start,
                        end: exact_end,
                        raw_speaker: Some(clipped[i].speaker_id),
                        text: trimmed,
                        confidence: sanitize_confidence(sub_out.confidence),
                    });
                }
                Err(EngineError::Cancelled) => return Err(EngineError::Cancelled),
                Err(EngineError::UnsupportedLanguage(lang)) => {
                    return Err(EngineError::UnsupportedLanguage(lang));
                }
                Err(err) => {
                    tracing::warn!(
                        "turn-slice re-transcription failed on [{exact_start:.2}s..{exact_end:.2}s] ({err}); falling back to intact initial segment"
                    );
                    retranscribe_incomplete = true;
                    break;
                }
            }
        }

        if retranscribe_incomplete || sub_segments.is_empty() {
            let dom_spk = dominant_speaker(&clipped);
            output.push(WorkingSegment {
                raw_speaker: Some(dom_spk),
                ..seg
            });
        } else {
            output.extend(sub_segments);
        }
    }

    Ok(output)
}

fn nearest_speaker(turns: &[ResolvedSpeakerTurn], start: f64, end: f64) -> Option<i32> {
    turns
        .iter()
        .min_by(|a, b| {
            let da = interval_distance(a.start_sec, a.end_sec, start, end);
            let db = interval_distance(b.start_sec, b.end_sec, start, end);
            da.total_cmp(&db)
        })
        .map(|t| t.speaker_id)
}

fn dominant_speaker(clipped: &[ResolvedSpeakerTurn]) -> i32 {
    let mut totals: HashMap<i32, f64> = HashMap::new();
    for t in clipped {
        *totals.entry(t.speaker_id).or_insert(0.0) += (t.end_sec - t.start_sec).max(0.0);
    }
    clipped
        .iter()
        .map(|t| t.speaker_id)
        .max_by(|a, b| totals[a].total_cmp(&totals[b]))
        .unwrap_or(1)
}

fn interval_distance(a0: f64, a1: f64, b0: f64, b1: f64) -> f64 {
    if a1 < b0 {
        b0 - a1
    } else if b1 < a0 {
        a0 - b1
    } else {
        0.0
    }
}

fn finalize_response(
    raw_segments: Vec<WorkingSegment>,
    duration: f64,
    cfg: &PipelineConfig,
    format: ResponseFormat,
) -> TranscriptionResponse {
    let safe_duration = sanitize_non_negative_finite(duration);

    // 1. Filter empty text & sanitize/clamp timestamps and confidences.
    let mut sanitized: Vec<WorkingSegment> = raw_segments
        .into_iter()
        .filter_map(|mut seg| {
            let trimmed = seg.text.trim().to_owned();
            if trimmed.is_empty() {
                return None;
            }
            let s = sanitize_non_negative_finite(seg.start).min(safe_duration);
            let e = sanitize_non_negative_finite(seg.end).clamp(s, safe_duration);
            seg.start = s;
            seg.end = e;
            seg.text = trimmed;
            seg.confidence = sanitize_confidence(seg.confidence);
            Some(seg)
        })
        .collect();

    // 2. Sort chronologically (`0.0 <= s <= e <= safe_duration` is already enforced above).
    sanitized.sort_by(|a, b| a.start.total_cmp(&b.start).then(a.end.total_cmp(&b.end)));

    // 3. Merge adjacent same-speaker segments across short pauses (`gap <= 0.8s`, max `30.0s`)
    //    using integer milliseconds to avoid floating-point boundary jitter.
    let merge_pause_ms = (cfg.merge_pause_sec * 1000.0).round() as i64;
    let max_merged_ms = (cfg.max_merged_sec * 1000.0).round() as i64;
    let mut merged: Vec<WorkingSegment> = Vec::with_capacity(sanitized.len());
    for seg in sanitized {
        if let Some(prev) = merged.last_mut()
            && prev.raw_speaker == seg.raw_speaker
        {
            let gap_ms = ((seg.start - prev.end).max(0.0) * 1000.0).round() as i64;
            let combined_ms = ((seg.end.max(prev.end) - prev.start) * 1000.0).round() as i64;
            if gap_ms <= merge_pause_ms && combined_ms <= max_merged_ms {
                let prev_dur = (prev.end - prev.start).max(0.01);
                let seg_dur = (seg.end - seg.start).max(0.01);
                prev.confidence =
                    merge_confidences(prev.confidence, prev_dur, seg.confidence, seg_dur);
                prev.end = prev.end.max(seg.end);
                append_transcript_text(&mut prev.text, &seg.text);
                continue;
            }
        }
        merged.push(seg);
    }

    // 4. Normalize speaker labels strictly by first appearance order: spk_0, spk_1, ...
    let mut speaker_map: HashMap<i32, String> = HashMap::new();
    let mut next_spk_idx = 0usize;
    let mut full_text = String::new();
    let mut final_segments = Vec::with_capacity(merged.len());

    for seg in merged {
        append_transcript_text(&mut full_text, &seg.text);

        let speaker = match format {
            ResponseFormat::VerboseJson => None,
            ResponseFormat::DiarizedJson => {
                let raw_id = seg.raw_speaker.unwrap_or(1);
                let label = speaker_map
                    .entry(raw_id)
                    .or_insert_with(|| {
                        let lbl = format!("spk_{next_spk_idx}");
                        next_spk_idx += 1;
                        lbl
                    })
                    .clone();
                Some(label)
            }
        };

        final_segments.push(TranscriptSegment {
            start: round_millis(seg.start),
            end: round_millis(seg.end).max(round_millis(seg.start)),
            speaker,
            text: seg.text,
            confidence: seg.confidence.map(round_prob),
        });
    }

    // Final post-round monotonicity check.
    let mut last_start = 0.0_f64;
    for s in &mut final_segments {
        s.start = s.start.clamp(last_start, safe_duration);
        s.end = s.end.clamp(s.start, safe_duration);
        last_start = s.start;
    }

    TranscriptionResponse {
        text: full_text,
        duration: round_millis(safe_duration),
        segments: final_segments,
    }
}

/// Joins two transcript fragments with ASCII-aware spacing:
/// - Inserts `' '` between ASCII words or after ASCII sentence/clause punctuation followed by an ASCII word.
/// - Never inserts spurious spaces between CJK characters or before punctuation.
pub fn join_transcript_text(a: &str, b: &str) -> String {
    let mut out = a.trim().to_owned();
    append_transcript_text(&mut out, b);
    out
}

fn append_transcript_text(dst: &mut String, addition: &str) {
    let addition = addition.trim();
    if addition.is_empty() {
        return;
    }
    if dst.is_empty() {
        dst.push_str(addition);
        return;
    }
    let last = dst.chars().next_back().unwrap();
    let first = addition.chars().next().unwrap();
    let needs_space = (last.is_ascii_alphanumeric() && first.is_ascii_alphanumeric())
        || (matches!(last, ',' | '.' | '?' | '!' | ':' | ';') && first.is_ascii_alphanumeric())
        || (last.is_ascii_alphanumeric() && matches!(first, '(' | '[' | '"'));
    if needs_space {
        dst.push(' ');
    }
    dst.push_str(addition);
}

fn sanitize_non_negative_finite(v: f64) -> f64 {
    if v.is_finite() && v > 0.0 { v } else { 0.0 }
}

fn sanitize_confidence(c: Option<f64>) -> Option<f64> {
    let val = c?;
    if !val.is_finite() {
        return None;
    }
    Some(val.clamp(0.0, 1.0))
}

fn merge_confidences(c1: Option<f64>, w1: f64, c2: Option<f64>, w2: f64) -> Option<f64> {
    match (c1, c2) {
        (Some(a), Some(b)) => sanitize_confidence(Some((a * w1 + b * w2) / (w1 + w2))),
        (Some(a), None) => Some(a),
        (None, Some(b)) => Some(b),
        (None, None) => None,
    }
}

fn round_millis(sec: f64) -> f64 {
    (sec * 1000.0).round() / 1000.0
}

fn round_prob(p: f64) -> f64 {
    (p * 10_000.0).round() / 10_000.0
}

#[cfg(test)]
mod tests {
    use super::*;

    struct FakeRuntime {
        vad_calls: usize,
        asr_calls: Vec<(usize, usize, Vec<String>)>,
        diar_calls: usize,
        vad_spans: Vec<SampleSpan>,
        diar_result: Result<Vec<RawSpeakerTurn>, String>,
        asr_fn: Box<dyn Fn(usize, usize) -> AsrChunkOutput + Send>,
    }

    impl BackendRuntime for FakeRuntime {
        fn run_vad(
            &mut self,
            _pcm: &[f32],
            _params: &VadParams,
            _cancel: &AtomicBool,
        ) -> Result<Vec<SampleSpan>, EngineError> {
            self.vad_calls += 1;
            Ok(self.vad_spans.clone())
        }

        fn run_asr(
            &mut self,
            pcm: &[f32],
            _language: Option<&str>,
            hotwords: &[String],
            _cancel: &AtomicBool,
        ) -> Result<AsrChunkOutput, EngineError> {
            // Encode slice sample start via pcm[0] marker and length via pcm.len()
            let start_marker = (pcm[0].abs() * 1_000_000.0).round() as usize;
            self.asr_calls
                .push((start_marker, pcm.len(), hotwords.to_vec()));
            Ok((self.asr_fn)(start_marker, pcm.len()))
        }

        fn run_diarize(
            &mut self,
            _pcm: &[f32],
            _cancel: &AtomicBool,
        ) -> Result<Vec<RawSpeakerTurn>, EngineError> {
            self.diar_calls += 1;
            self.diar_result.clone().map_err(EngineError::Internal)
        }
    }

    fn tagged_audio(seconds: usize) -> DecodedAudio {
        let n = seconds * 16_000;
        let samples: Vec<f32> = (0..n).map(|i| (i as f64 / 1_000_000.0) as f32).collect();
        DecodedAudio {
            samples,
            duration_sec: seconds as f64,
            peak: 0.2,
            is_silent: false,
        }
    }

    #[test]
    fn packs_vad_intervals_with_merge_gap_and_splits_long_monologues_with_overlap() {
        let cfg = PipelineConfig::default(); // max=28s, gap=3s, overlap=1.5s
        let sr = 16_000usize;
        let spans = vec![
            // Two short utterances 2.0s apart (<= 3.0s merge gap) -> merge into [1s..10s]
            SampleSpan {
                start_sample: sr,
                end_sample: 4 * sr,
            },
            SampleSpan {
                start_sample: 6 * sr,
                end_sample: 10 * sr,
            },
            // Utterance 5.0s later (> 3.0s gap) lasting 60s [15s..75s] -> split into 28s windows with 1.5s overlap!
            SampleSpan {
                start_sample: 15 * sr,
                end_sample: 75 * sr,
            },
        ];

        let packed = pack_vad_intervals(&spans, 80 * sr, &cfg);
        assert_eq!(packed.len(), 4);
        assert_eq!(
            packed[0],
            PackedChunk {
                start_sample: sr,
                end_sample: 10 * sr,
                overlaps_prev: false
            }
        );
        // 60s span [15..75]: win0=[15..43], win1=[41.5..69.5], win2=[68..75]
        assert_eq!(
            packed[1],
            PackedChunk {
                start_sample: 15 * sr,
                end_sample: 43 * sr,
                overlaps_prev: false
            }
        );
        assert_eq!(
            packed[2],
            PackedChunk {
                start_sample: (41.5 * 16_000.0) as usize,
                end_sample: (69.5 * 16_000.0) as usize,
                overlaps_prev: true
            }
        );
        assert_eq!(
            packed[3],
            PackedChunk {
                start_sample: 68 * sr,
                end_sample: 75 * sr,
                overlaps_prev: true
            }
        );
    }

    #[test]
    fn dedupes_overlap_text_for_cjk_and_whole_ascii_words_without_cutting_mid_word() {
        // Bilingual CJK + ASCII overlap with punctuation variance at seam:
        let prev = "今天我们需要对比 MLX Whisper，";
        let curr = "对比 MLX Whisper 和 Paraformer 的延迟。";
        assert_eq!(dedupe_overlap_text(prev, curr), "和 Paraformer 的延迟。");

        // Must NEVER cut ASCII word mid-word ("test" vs "testing"):
        assert_eq!(
            dedupe_overlap_text("We ran a test", "testing the pipeline"),
            "testing the pipeline"
        );

        // Whole ASCII multi-word overlap:
        assert_eq!(
            dedupe_overlap_text("connect over Tailscale VPN.", "Tailscale VPN works great"),
            "works great"
        );

        // Mid-syllable clipped first token ("MLX" clipped to "X") followed by >=2 matching units:
        assert_eq!(
            dedupe_overlap_text(
                "我们需要重点对比 MLX Whisper 和",
                "X Whisper 和 Paraformer 的中英混说效果"
            ),
            "Paraformer 的中英混说效果"
        );

        // Must NEVER strip CJK or English negation tokens before repeated words!
        assert_eq!(dedupe_overlap_text("同意", "不同意修改"), "不同意修改");
        assert_eq!(
            dedupe_overlap_text("do it", "never do it again"),
            "never do it again"
        );
        assert_eq!(
            dedupe_overlap_text("please do it", "never do it again"),
            "never do it again"
        );
    }

    #[test]
    fn partial_retranscription_failure_and_exact_100ms_turns_preserve_all_speech() {
        let cfg = PipelineConfig::default();
        let audio = tagged_audio(4);
        let cancel = AtomicBool::new(false);

        // 1) Exact 100ms interjection at 1100..1200ms (where f64 `1.2 - 1.1 < 0.10` would otherwise fail!)
        for &(t0_ms, t1_ms) in &[(1000, 1100), (1100, 1200), (1400, 1500)] {
            let mut rt_ok = FakeRuntime {
                vad_calls: 0,
                asr_calls: Vec::new(),
                diar_calls: 0,
                vad_spans: vec![SampleSpan {
                    start_sample: 0,
                    end_sample: 3 * 16_000,
                }],
                diar_result: Ok(vec![
                    RawSpeakerTurn {
                        start_ms: 0,
                        end_ms: t0_ms,
                        speaker_id: 1,
                        confidence: 0.9,
                    },
                    RawSpeakerTurn {
                        start_ms: t0_ms,
                        end_ms: t1_ms,
                        speaker_id: 2,
                        confidence: 0.95,
                    },
                    RawSpeakerTurn {
                        start_ms: t1_ms,
                        end_ms: 3000,
                        speaker_id: 1,
                        confidence: 0.9,
                    },
                ]),
                asr_fn: Box::new(move |start_sample, len| {
                    let text = if start_sample == 0 && len == 3 * 16_000 {
                        "alpha beta gamma"
                    } else if start_sample == 0 {
                        "alpha"
                    } else if start_sample < (t1_ms as usize) * 16 {
                        "beta"
                    } else {
                        "gamma"
                    };
                    AsrChunkOutput {
                        text: text.into(),
                        confidence: Some(0.9),
                    }
                }),
            };
            let (resp, metrics) = run_transcription_pipeline(
                &mut rt_ok,
                &audio,
                &cfg,
                ResponseFormat::DiarizedJson,
                Some("en"),
                &[],
                false,
                &cancel,
            )
            .unwrap();
            assert_eq!(metrics.retranscribed_slices, 3, "t0={t0_ms}..{t1_ms}");
            assert_eq!(resp.segments.len(), 3, "t0={t0_ms}..{t1_ms}");
            assert_eq!(resp.text, "alpha beta gamma");
        }

        // 2) An empty short turn (e.g. 0.15s breath/pause inside a 28s multi-speaker chunk)
        //    is skipped instead of collapsing the entire chunk onto `dominant_speaker`!
        let audio_28s = tagged_audio(28);
        let mut rt_empty_short_turn = FakeRuntime {
            vad_calls: 0,
            asr_calls: Vec::new(),
            diar_calls: 0,
            vad_spans: vec![SampleSpan {
                start_sample: 0,
                end_sample: 28 * 16_000,
            }],
            diar_result: Ok(vec![
                RawSpeakerTurn {
                    start_ms: 0,
                    end_ms: 12_000,
                    speaker_id: 1,
                    confidence: 0.92,
                },
                RawSpeakerTurn {
                    start_ms: 12_000,
                    end_ms: 12_150, // 0.15s short breath/pause
                    speaker_id: 2,
                    confidence: 0.65,
                },
                RawSpeakerTurn {
                    start_ms: 12_150,
                    end_ms: 28_000,
                    speaker_id: 3,
                    confidence: 0.93,
                },
            ]),
            asr_fn: Box::new(|start_sample, len| {
                let text = if start_sample == 0 && len == 28 * 16_000 {
                    "first speaker talk second speaker reply"
                } else if start_sample == 0 {
                    "first speaker talk"
                } else if start_sample < 12_150 * 16 {
                    "" // 0.15s turn decodes empty
                } else {
                    "second speaker reply"
                };
                AsrChunkOutput {
                    text: text.into(),
                    confidence: Some(0.9),
                }
            }),
        };
        let (multi_resp, _) = run_transcription_pipeline(
            &mut rt_empty_short_turn,
            &audio_28s,
            &cfg,
            ResponseFormat::DiarizedJson,
            Some("en"),
            &[],
            false,
            &cancel,
        )
        .unwrap();
        assert_eq!(multi_resp.segments.len(), 2);
        assert_eq!(multi_resp.segments[0].speaker.as_deref(), Some("spk_0"));
        assert_eq!(multi_resp.segments[0].text, "first speaker talk");
        assert_eq!(multi_resp.segments[1].speaker.as_deref(), Some("spk_1"));
        assert_eq!(multi_resp.segments[1].text, "second speaker reply");

        // 3) For a longer turn (> 300ms, e.g. 0.5s middle turn B) that decodes empty, fall back
        //    to the intact initial segment so real speech ("beta") is NEVER silently dropped!
        let mut rt_long_empty = FakeRuntime {
            vad_calls: 0,
            asr_calls: Vec::new(),
            diar_calls: 0,
            vad_spans: vec![SampleSpan {
                start_sample: 0,
                end_sample: 3 * 16_000,
            }],
            diar_result: Ok(vec![
                RawSpeakerTurn {
                    start_ms: 0,
                    end_ms: 1000,
                    speaker_id: 1,
                    confidence: 0.9,
                },
                RawSpeakerTurn {
                    start_ms: 1000,
                    end_ms: 1500, // 0.5s > 300ms
                    speaker_id: 2,
                    confidence: 0.9,
                },
                RawSpeakerTurn {
                    start_ms: 1500,
                    end_ms: 3000,
                    speaker_id: 1,
                    confidence: 0.9,
                },
            ]),
            asr_fn: Box::new(|start_sample, len| {
                let text = if start_sample == 0 && len == 3 * 16_000 {
                    "alpha beta gamma"
                } else if start_sample == 0 {
                    "alpha"
                } else if start_sample < 1500 * 16 {
                    "" // simulated lost speech on 0.5s slice
                } else {
                    "gamma"
                };
                AsrChunkOutput {
                    text: text.into(),
                    confidence: Some(0.9),
                }
            }),
        };
        let (fallback_resp, _) = run_transcription_pipeline(
            &mut rt_long_empty,
            &audio,
            &cfg,
            ResponseFormat::DiarizedJson,
            Some("en"),
            &[],
            false,
            &cancel,
        )
        .unwrap();
        assert_eq!(fallback_resp.segments.len(), 1);
        assert_eq!(fallback_resp.text, "alpha beta gamma");
        assert_eq!(fallback_resp.segments[0].speaker.as_deref(), Some("spk_0"));
    }

    #[test]
    fn turn_aligned_retranscription_skips_vad_regating_and_normalizes_speaker_order() {
        let cfg = PipelineConfig::default();
        let audio = tagged_audio(10);
        let cancel = AtomicBool::new(false);
        let hotwords = vec!["CoreAudio".to_owned(), "Tailscale".to_owned()];

        // 1 VAD speech chunk [0.0s .. 6.0s], inside which Speaker 5 speaks [0.0..2.2s],
        // Speaker 2 interjects [2.2..2.62s] (0.42s short interjection!), and Speaker 5 resumes [2.62..6.0s].
        let mut rt = FakeRuntime {
            vad_calls: 0,
            asr_calls: Vec::new(),
            diar_calls: 0,
            vad_spans: vec![SampleSpan {
                start_sample: 0,
                end_sample: 6 * 16_000,
            }],
            // Grouped by speaker (out of chronological order, like transcribe_diarize_run!):
            diar_result: Ok(vec![
                RawSpeakerTurn {
                    start_ms: 2200,
                    end_ms: 2620,
                    speaker_id: 2,
                    confidence: 0.95,
                },
                RawSpeakerTurn {
                    start_ms: 0,
                    end_ms: 2200,
                    speaker_id: 5,
                    confidence: 0.92,
                },
                RawSpeakerTurn {
                    start_ms: 2620,
                    end_ms: 6000,
                    speaker_id: 5,
                    confidence: 0.94,
                },
            ]),
            asr_fn: Box::new(|start_sample, len| {
                if start_sample == 0 && len == 6 * 16_000 {
                    AsrChunkOutput {
                        text: "我们先看 CoreAudio。同意。然后再测 Tailscale。".into(),
                        confidence: Some(0.9),
                    }
                } else if start_sample == 0 {
                    AsrChunkOutput {
                        text: "我们先看 CoreAudio。".into(),
                        confidence: Some(0.93),
                    }
                } else if start_sample < 2400 * 16 {
                    AsrChunkOutput {
                        text: "同意。".into(),
                        confidence: Some(0.96),
                    }
                } else {
                    AsrChunkOutput {
                        text: "然后再测 Tailscale。".into(),
                        confidence: Some(0.91),
                    }
                }
            }),
        };

        let (resp, metrics) = run_transcription_pipeline(
            &mut rt,
            &audio,
            &cfg,
            ResponseFormat::DiarizedJson,
            Some("zh"),
            &hotwords,
            false,
            &cancel,
        )
        .unwrap();

        // CRITICAL: Silero VAD ran ONCE on full clip — NEVER re-run on the 3 Nemotron turn slices!
        assert_eq!(rt.vad_calls, 1);
        assert_eq!(rt.diar_calls, 1);
        assert_eq!(metrics.retranscribed_slices, 3);
        // Hotwords passed to BOTH initial ASR and turn-aligned re-transcription!
        assert_eq!(rt.asr_calls.len(), 4);
        assert!(rt.asr_calls.iter().all(|(_, _, hw)| hw == &hotwords));

        // Speaker 5 appeared first -> normalized to spk_0; Speaker 2 -> spk_1!
        assert_eq!(resp.segments.len(), 3);
        assert_eq!(resp.segments[0].speaker.as_deref(), Some("spk_0"));
        assert_eq!(resp.segments[0].text, "我们先看 CoreAudio。");
        assert_eq!(resp.segments[1].speaker.as_deref(), Some("spk_1"));
        assert_eq!(resp.segments[1].text, "同意。");
        assert_eq!(resp.segments[2].speaker.as_deref(), Some("spk_0"));
        assert_eq!(resp.segments[2].text, "然后再测 Tailscale。");
    }

    #[test]
    fn verbose_json_skips_diarizer_and_diarizer_failure_falls_back_to_spk_0() {
        let cfg = PipelineConfig::default();
        let audio = tagged_audio(4);
        let cancel = AtomicBool::new(false);

        let mut rt_verbose = FakeRuntime {
            vad_calls: 0,
            asr_calls: Vec::new(),
            diar_calls: 0,
            vad_spans: vec![SampleSpan {
                start_sample: 0,
                end_sample: 3 * 16_000,
            }],
            diar_result: Err("should not be called".into()),
            asr_fn: Box::new(|_, _| AsrChunkOutput {
                text: "左声道本人发言。".into(),
                confidence: Some(0.95),
            }),
        };

        let (v_resp, _) = run_transcription_pipeline(
            &mut rt_verbose,
            &audio,
            &cfg,
            ResponseFormat::VerboseJson,
            Some("zh"),
            &[],
            false,
            &cancel,
        )
        .unwrap();
        assert_eq!(rt_verbose.diar_calls, 0);
        assert_eq!(v_resp.segments.len(), 1);
        assert_eq!(v_resp.segments[0].speaker, None);
        let json = serde_json::to_string(&v_resp).unwrap();
        assert!(
            !json.contains("\"speaker\""),
            "verbose_json must omit speaker: {json}"
        );

        // DiarizedJson when diarizer errors -> warns and falls back to spk_0 preserving ASR text!
        let (d_resp, _) = run_transcription_pipeline(
            &mut rt_verbose,
            &audio,
            &cfg,
            ResponseFormat::DiarizedJson,
            Some("zh"),
            &[],
            false,
            &cancel,
        )
        .unwrap();
        assert_eq!(rt_verbose.diar_calls, 1);
        assert_eq!(d_resp.segments.len(), 1);
        assert_eq!(d_resp.segments[0].speaker.as_deref(), Some("spk_0"));
        assert_eq!(d_resp.segments[0].text, "左声道本人发言。");
    }

    #[test]
    fn merges_short_same_speaker_pauses_with_ascii_aware_joining_and_sanitizes_nan() {
        let cfg = PipelineConfig {
            merge_pause_sec: 0.8,
            max_merged_sec: 30.0,
            ..PipelineConfig::default()
        };

        let raw = vec![
            WorkingSegment {
                start: f64::NAN,
                end: 1.5,
                raw_speaker: Some(9),
                text: "Hello,".into(),
                confidence: Some(f64::INFINITY),
            },
            WorkingSegment {
                start: 2.0, // gap = 0.5s <= 0.8s -> merge with ASCII space!
                end: 3.5,
                raw_speaker: Some(9),
                text: "world!".into(),
                confidence: Some(0.88),
            },
            WorkingSegment {
                start: 3.9, // gap = 0.4s <= 0.8s -> merge without CJK space!
                end: 99.0,  // exceeds duration=10.0 -> clamped to 10.0!
                raw_speaker: Some(9),
                text: "中文不加多余空格。".into(),
                confidence: Some(0.92),
            },
        ];

        let resp = finalize_response(raw, 10.0, &cfg, ResponseFormat::DiarizedJson);
        assert_eq!(resp.segments.len(), 1);
        assert_eq!(resp.segments[0].start, 0.0);
        assert_eq!(resp.segments[0].end, 10.0);
        assert_eq!(resp.segments[0].speaker.as_deref(), Some("spk_0"));
        assert_eq!(resp.segments[0].text, "Hello, world!中文不加多余空格。");
        assert!(resp.segments[0].confidence.unwrap().is_finite());
    }

    fn const_dbfs_samples(dbfs: f64, count: usize) -> Vec<f32> {
        let amp = (10.0_f64.powf(dbfs / 20.0)) as f32;
        (0..count)
            .map(|i| if i % 2 == 0 { amp } else { -amp })
            .collect()
    }

    #[test]
    fn compute_span_p90_dbfs_precision_and_edge_cases() {
        // 1. Empty slice returns -100.0
        assert_eq!(compute_span_p90_dbfs(&[]), -100.0);

        // 2. Pure zero silence clamps RMS at 1e-10 (-200 dBFS)
        assert!((compute_span_p90_dbfs(&[0.0_f32; 1600]) - (-200.0)).abs() < 1e-6);

        // 3. Short slice (< 200 samples, non-empty) is evaluated as a single frame
        let short_pcm = const_dbfs_samples(-20.0, 120);
        assert!(
            (compute_span_p90_dbfs(&short_pcm) - (-20.0)).abs() < 1e-3,
            "got {}",
            compute_span_p90_dbfs(&short_pcm)
        );

        // 4. Tail framing boundary: < 200 tail ignored vs >= 200 tail counted
        let mut tail_199 = const_dbfs_samples(-30.0, 800);
        tail_199.extend(const_dbfs_samples(-10.0, 199)); // < 200 samples -> ignored
        assert!((compute_span_p90_dbfs(&tail_199) - (-30.0)).abs() < 1e-3);

        let mut tail_200 = const_dbfs_samples(-30.0, 800);
        tail_200.extend(const_dbfs_samples(-10.0, 200)); // >= 200 samples -> 2nd frame!
        // Linear interpolation for [-30.0, -10.0] at idx = 1 * 0.90 = 0.9 -> -12.0 dB
        assert!((compute_span_p90_dbfs(&tail_200) - (-12.0)).abs() < 1e-2);

        // 5. Non-finite samples treated as 0.0 without NaN propagation
        let mut with_nan = const_dbfs_samples(-20.0, 800);
        with_nan[0] = f32::NAN;
        with_nan[1] = f32::INFINITY;
        with_nan[2] = f32::NEG_INFINITY;
        let db_nan = compute_span_p90_dbfs(&with_nan);
        assert!(db_nan.is_finite() && (db_nan - (-20.0)).abs() < 0.1);

        // 6. Speech with internal pause: 10 frames @ -19 dB + 5 frames @ -55 dB -> P90 remains -19 dB
        let mut with_pause = const_dbfs_samples(-19.0, 800 * 10);
        with_pause.extend(const_dbfs_samples(-55.0, 800 * 5));
        assert!((compute_span_p90_dbfs(&with_pause) - (-19.0)).abs() < 1e-2);

        // 7. Far-field murmur with a single 50ms transient click: 19 frames @ -38 dB + 1 frame @ -12 dB
        //    idx = 19 * 0.90 = 17.1 (frames 17 and 18 are both -38 dB) -> transient spike ignored!
        let mut with_click = const_dbfs_samples(-38.0, 800 * 19);
        with_click.extend(const_dbfs_samples(-12.0, 800));
        assert!((compute_span_p90_dbfs(&with_click) - (-38.0)).abs() < 1e-2);
    }

    #[test]
    fn filter_nearfield_spans_ms_hysteresis_loud_ms_no_borrowing_and_non_finite_guard() {
        let cfg = PipelineConfig::default(); // anchor=-24dB (loud_ms >= 400ms), keep=-34dB, window=±45s

        // Case 1: Bidirectional ±45s window around a valid anchor [60_000..61_000] (-19 dB, loud_ms=800 >= 400)
        let spans = vec![
            (10_000, 12_000, -29.0, 0),    // 48s before anchor (> 45s) -> DROPPED
            (20_000, 22_000, -30.5, 0),    // 38s before anchor (inside ±45s, >= -34 dB) -> KEPT
            (60_000, 61_000, -19.0, 800),  // Valid anchor (>= -24 dB, loud_ms=800 >= 400ms) -> KEPT & opens [15s..106s]
            (70_000, 72_000, -36.5, 0),    // Inside window, but < -34 dB keep threshold -> DROPPED
            (100_000, 103_000, -33.2, 0),  // 39s after anchor (inside ±45s, >= -34 dB) -> KEPT
            (120_000, 125_000, -28.0, 0),  // 59s after anchor (outside ±45s, < -24 dB) -> DROPPED
            // Padded short burst: span is 550ms [200_000..200_550] due to ±200ms VAD silence pad,
            // p90_db = -18 dB >= -24 dB, but loud_ms = 150ms < 400ms -> KEPT itself, NO window opened!
            (200_000, 200_550, -18.0, 150),
            (210_000, 212_000, -30.0, 0),  // 10s after padded short burst -> MUST BE DROPPED!
        ];
        let kept = filter_nearfield_spans_ms(&spans, &cfg);
        assert_eq!(
            kept,
            vec![
                (20_000, 22_000),
                (60_000, 61_000),
                (100_000, 103_000),
                (200_000, 200_550),
            ]
        );

        // Case 2a: Adjacent short loud transient + long weak background MUST NEVER merge/borrow duration!
        let adjacent_borrow = vec![
            (1_000, 1_250, -20.0, 250),
            (1_250, 12_000, -40.0, 0),
            (20_000, 21_000, -30.0, 0),
        ];
        assert_eq!(
            filter_nearfield_spans_ms(&adjacent_borrow, &cfg),
            vec![(1_000, 1_250)]
        );

        // Case 2b: Overlapping short loud transient + long weak background MUST NEVER merge/borrow duration!
        let overlapping_borrow = vec![
            (1_000, 1_250, -20.0, 250),
            (1_100, 12_000, -40.0, 0),
            (20_000, 21_000, -30.0, 0),
        ];
        assert_eq!(
            filter_nearfield_spans_ms(&overlapping_borrow, &cfg),
            vec![(1_000, 1_250)]
        );

        // Case 3: Non-finite p90_db (+Inf, -Inf, NaN) rejected even if loud_ms >= 400ms
        let non_finite = vec![
            (1_000, 3_000, f64::INFINITY, 2_000),
            (4_000, 6_000, f64::NEG_INFINITY, 2_000),
            (7_000, 9_000, f64::NAN, 2_000),
            (10_000, 12_000, -30.0, 0), // would be kept if +Inf opened a window!
        ];
        assert!(filter_nearfield_spans_ms(&non_finite, &cfg).is_empty());

        // Case 4: Entire 30-minute background discussion without wearers (-39 .. -32.5 dB) -> empty Vec!
        let background_only = vec![
            (5_000, 12_000, -35.2, 0),
            (40_000, 55_000, -32.8, 0),
            (600_000, 625_000, -38.4, 0),
        ];
        assert!(filter_nearfield_spans_ms(&background_only, &cfg).is_empty());
    }

    #[test]
    fn padded_short_150ms_burst_keeps_itself_without_opening_window_in_pcm() {
        let cfg = PipelineConfig::default(); // anchor=-24dB, anchor_min_ms=400, keep=-34dB, window=45s
        let sr = 16_000usize;
        let mut pcm = vec![0.0_f32; 15 * sr];

        // Span 0: [1.00s..1.55s] (550ms total = 200ms silence + 150ms @ -18 dBFS + 200ms silence)
        let burst_start = sr + (sr * 200) / 1000; // 1.20s
        let burst_len = (sr * 150) / 1000; // 150ms = 2400 samples
        pcm[burst_start..burst_start + burst_len]
            .copy_from_slice(&const_dbfs_samples(-18.0, burst_len));

        // Span 1: [10.0s..11.0s] (1000ms @ -30 dBFS background colleague)
        pcm[10 * sr..11 * sr].copy_from_slice(&const_dbfs_samples(-30.0, sr));

        let span0 = SampleSpan {
            start_sample: sr,
            end_sample: sr + (sr * 550) / 1000,
        };
        let span1 = SampleSpan {
            start_sample: 10 * sr,
            end_sample: 11 * sr,
        };

        let (p90_0, loud_ms_0) =
            compute_span_loudness(&pcm[span0.start_sample..span0.end_sample], cfg.nearfield_anchor_db);
        assert!(
            (p90_0 - (-18.0)).abs() < 0.1,
            "expected p90 ~ -18 dB on padded 150ms burst, got {p90_0}"
        );
        assert_eq!(
            loud_ms_0, 150,
            "silence padding frames must contribute 0ms to loud_ms"
        );

        let (kept, rejected) = filter_nearfield_sample_spans(&[span0, span1], &pcm, &cfg);
        assert_eq!(kept, vec![span0]);
        assert_eq!(rejected, vec![span1]);
    }

    #[test]
    fn pack_barriers_prevent_rejected_background_span_from_reflowing_into_asr() {
        let cfg = PipelineConfig::default(); // merge_gap_sec = 3.0s, anchor = -24dB, keep = -34dB
        let cancel = AtomicBool::new(false);
        let sr = 16_000usize;

        // 5s audio:
        // - [0.0..1.0s]: near-field anchor A (-18 dBFS)
        // - [1.5..2.5s]: rejected far-field background (-40 dBFS < -34 dBFS keep_db, even inside window!)
        // - [3.0..4.0s]: near-field anchor B (-18 dBFS)
        // Note: gap between A.end (1.0s) and B.start (3.0s) is 2.0s <= merge_gap_sec (3.0s)!
        // Without rejected-span barriers, pack_vad_intervals would merge [0..4s] and feed [1.5..2.5s] into ASR!
        let mut samples = vec![0.0_f32; 5 * sr];
        samples[0..sr].copy_from_slice(&const_dbfs_samples(-18.0, sr));
        samples[(sr * 3) / 2..(sr * 5) / 2].copy_from_slice(&const_dbfs_samples(-40.0, sr));
        samples[3 * sr..4 * sr].copy_from_slice(&const_dbfs_samples(-18.0, sr));

        // Put distinct markers at sample 0 and sample 3*sr so FakeRuntime records exact slice ranges!
        samples[0] = 0.000_001; // marker = 1
        samples[3 * sr] = (3 * sr) as f32 / 1_000_000.0; // marker = 48_000

        let audio = DecodedAudio {
            samples,
            duration_sec: 5.0,
            peak: 0.2,
            is_silent: false,
        };

        let span_a = SampleSpan {
            start_sample: 0,
            end_sample: sr,
        };
        let span_bg = SampleSpan {
            start_sample: (sr * 3) / 2,
            end_sample: (sr * 5) / 2,
        };
        let span_b = SampleSpan {
            start_sample: 3 * sr,
            end_sample: 4 * sr,
        };

        let mut rt = FakeRuntime {
            vad_calls: 0,
            asr_calls: Vec::new(),
            diar_calls: 0,
            vad_spans: vec![span_a, span_bg, span_b],
            diar_result: Ok(vec![
                RawSpeakerTurn {
                    start_ms: 0,
                    end_ms: 1000,
                    speaker_id: 1,
                    confidence: 0.95,
                },
                RawSpeakerTurn {
                    start_ms: 1500,
                    end_ms: 2500,
                    speaker_id: 9, // Distant speaker in rejected gap!
                    confidence: 0.95,
                },
                RawSpeakerTurn {
                    start_ms: 3000,
                    end_ms: 4000,
                    speaker_id: 1,
                    confidence: 0.95,
                },
            ]),
            asr_fn: Box::new(|start_marker, len| {
                // Assert ASR NEVER receives a slice overlapping [24_000..40_000] ([1.5..2.5s])!
                let slice_start = if start_marker <= 1 { 0 } else { start_marker };
                let slice_end = slice_start + len;
                assert!(
                    slice_end <= 24_000 || slice_start >= 40_000,
                    "ASR received slice [{slice_start}..{slice_end}] overlapping rejected background [24000..40000]!"
                );
                AsrChunkOutput {
                    text: format!("near_{slice_start}_{len}"),
                    confidence: Some(0.95),
                }
            }),
        };

        let (resp, metrics) = run_transcription_pipeline(
            &mut rt,
            &audio,
            &cfg,
            ResponseFormat::DiarizedJson,
            Some("zh"),
            &[],
            true,
            &cancel,
        )
        .unwrap();

        assert_eq!(
            metrics.vad_chunks, 2,
            "pack must split into 2 chunks across rejected middle span"
        );
        assert_eq!(rt.asr_calls.len(), 2);
        assert_eq!(rt.asr_calls[0].1, sr);
        assert_eq!(rt.asr_calls[1].0, 3 * sr);
        assert_eq!(rt.asr_calls[1].1, sr);
        assert_eq!(resp.segments.len(), 2);
        assert!(resp.segments.iter().all(|s| s.speaker.as_deref() == Some("spk_0")));
    }

    #[test]
    fn transcription_pipeline_nearfield_filter_excludes_distant_speech_from_asr_and_speakers() {
        let cfg = PipelineConfig {
            nearfield_window_sec: 10.0,
            ..PipelineConfig::default()
        };
        let cancel = AtomicBool::new(false);

        // Build a 30s 16 kHz buffer:
        // - [1s..3s]: anchor speech at -18 dBFS (wearer)
        // - [5s..7s]: reply speech at -30 dBFS (within 10s window -> kept)
        // - [20s..24s]: distant office speech at -30 dBFS (outside 10s window -> filtered out!)
        let sr = 16_000usize;
        let mut samples = vec![0.0_f32; 30 * sr];
        samples[sr..3 * sr].copy_from_slice(&const_dbfs_samples(-18.0, 2 * sr));
        samples[5 * sr..7 * sr].copy_from_slice(&const_dbfs_samples(-30.0, 2 * sr));
        samples[20 * sr..24 * sr].copy_from_slice(&const_dbfs_samples(-30.0, 4 * sr));

        let audio = DecodedAudio {
            samples,
            duration_sec: 30.0,
            peak: 0.2,
            is_silent: false,
        };

        let make_rt = || FakeRuntime {
            vad_calls: 0,
            asr_calls: Vec::new(),
            diar_calls: 0,
            vad_spans: vec![
                SampleSpan {
                    start_sample: sr,
                    end_sample: 3 * sr,
                },
                SampleSpan {
                    start_sample: 5 * sr,
                    end_sample: 7 * sr,
                },
                SampleSpan {
                    start_sample: 20 * sr,
                    end_sample: 24 * sr,
                },
            ],
            diar_result: Ok(vec![
                RawSpeakerTurn {
                    start_ms: 1000,
                    end_ms: 3000,
                    speaker_id: 1,
                    confidence: 0.95,
                },
                RawSpeakerTurn {
                    start_ms: 5000,
                    end_ms: 7000,
                    speaker_id: 2,
                    confidence: 0.93,
                },
                RawSpeakerTurn {
                    start_ms: 20_000,
                    end_ms: 24_000,
                    speaker_id: 9, // Distant background speaker!
                    confidence: 0.91,
                },
            ]),
            asr_fn: Box::new(|_, len| AsrChunkOutput {
                text: format!("len={len}"),
                confidence: Some(0.9),
            }),
        };

        // Without nearfield_filter: [1..7s] (packed together since gap=2s <= 3s) AND [20..24s] both run ASR, yielding 3 speakers!
        let mut rt_off = make_rt();
        let (resp_off, _) = run_transcription_pipeline(
            &mut rt_off,
            &audio,
            &cfg,
            ResponseFormat::DiarizedJson,
            Some("zh"),
            &[],
            false,
            &cancel,
        )
        .unwrap();
        assert_eq!(resp_off.segments.len(), 3);
        assert_eq!(resp_off.segments[2].speaker.as_deref(), Some("spk_2"));

        // With nearfield_filter: [20..24s] is dropped before pack_vad_intervals -> never enters ASR, spk_2 never appears!
        let mut rt_on = make_rt();
        let (resp_on, metrics_on) = run_transcription_pipeline(
            &mut rt_on,
            &audio,
            &cfg,
            ResponseFormat::DiarizedJson,
            Some("zh"),
            &[],
            true,
            &cancel,
        )
        .unwrap();
        assert_eq!(metrics_on.vad_chunks, 1);
        assert_eq!(resp_on.segments.len(), 2);
        assert_eq!(resp_on.segments[0].speaker.as_deref(), Some("spk_0"));
        assert_eq!(resp_on.segments[1].speaker.as_deref(), Some("spk_1"));

        // When all speech is far-field (-36 dBFS), nearfield_filter short-circuits before ASR & Diarizer!
        let mut bg_samples = vec![0.0_f32; 10 * sr];
        bg_samples[sr..5 * sr].copy_from_slice(&const_dbfs_samples(-36.0, 4 * sr));
        let bg_audio = DecodedAudio {
            samples: bg_samples,
            duration_sec: 10.0,
            peak: 0.05,
            is_silent: false,
        };
        let mut rt_bg = FakeRuntime {
            vad_calls: 0,
            asr_calls: Vec::new(),
            diar_calls: 0,
            vad_spans: vec![SampleSpan {
                start_sample: sr,
                end_sample: 5 * sr,
            }],
            diar_result: Err("diarizer must not be called when all VAD spans filtered".into()),
            asr_fn: Box::new(|_, _| panic!("ASR must not be called when all VAD spans filtered")),
        };
        let (resp_bg, metrics_bg) = run_transcription_pipeline(
            &mut rt_bg,
            &bg_audio,
            &cfg,
            ResponseFormat::DiarizedJson,
            Some("zh"),
            &[],
            true,
            &cancel,
        )
        .unwrap();
        assert_eq!(rt_bg.vad_calls, 1);
        assert_eq!(rt_bg.asr_calls.len(), 0);
        assert_eq!(rt_bg.diar_calls, 0);
        assert_eq!(metrics_bg.vad_chunks, 0);
        assert!(resp_bg.segments.is_empty());
        assert_eq!(resp_bg.text, "");
    }
}
