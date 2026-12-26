use std::collections::HashMap;

use serde::{Deserialize, Serialize};
use thiserror::Error;

use crate::audio::TARGET_SAMPLE_RATE;
use crate::config::PipelineConfig;

const SAMPLE_RATE_F64: f64 = TARGET_SAMPLE_RATE as f64;
/// Maximum audio window fed into `Qwen3-ForcedAligner-0.6B` (`crispasr` caps at 120 s; leave margin).
pub const MAX_ALIGN_WINDOW_SEC: f64 = 110.0;
pub const MAX_ALIGN_WINDOW_SEGMENTS: usize = 20;
const ALIGN_WINDOW_MAX_GAP_SEC: f64 = 10.0;
const ALIGN_WINDOW_PAD_SEC: f64 = 0.16;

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

#[derive(Debug, Clone)]
pub struct VadParams {
    pub threshold: f64,
    pub min_speech_ms: i32,
    pub min_silence_ms: i32,
    pub speech_pad_ms: i32,
    pub max_speech_ms: i32,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct TranscriptWord {
    pub word: String,
    pub start: f64,
    pub end: f64,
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
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub words: Vec<TranscriptWord>,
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
    pub aligned_segments: usize,
    pub fallback_segments: usize,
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

/// Raw segment decoded from CrispASR CLI `-oj` or `--server` JSON before normalization.
#[derive(Debug, Clone, PartialEq)]
pub struct RawCrispAsrSegment {
    pub start: f64,
    pub end: f64,
    pub speaker: Option<String>,
    pub text: String,
    pub confidence: Option<f64>,
    pub words: Vec<TranscriptWord>,
}

/// A bounded audio window (`<= 110 s`) covering contiguous clean non-placeholder segments for
/// `crispasr --align-only`.
#[derive(Debug, Clone, PartialEq)]
pub struct AlignmentWindow {
    pub segment_indices: Vec<usize>,
    pub window_start_sec: f64,
    pub window_end_sec: f64,
}

const KNOWN_PLACEHOLDER_TAGS: &[&str] = &[
    "hard speech",
    "environmental sounds",
    "environmental sound",
    "music",
    "laughter",
    "silence",
    "blank_audio",
    "blank audio",
    "no speech",
    "inaudible",
    "applause",
    "noise",
    "background noise",
    "singing",
    "cough",
    "sigh",
    "crosstalk",
    "unintelligible",
];

/// Returns `true` when the entire trimmed segment text is a non-speech / placeholder marker
/// such as `[Hard Speech]`, `[Environmental Sounds]`, `[Music]`, `[Laughter]`, `[Silence]`.
pub fn is_placeholder_segment(text: &str) -> bool {
    let trimmed = text.trim();
    if trimmed.is_empty() {
        return true;
    }
    let stripped = trimmed.trim_end_matches(['.', '。', '!', '！', ' ']);
    if stripped.len() >= 3 && stripped.starts_with('[') && stripped.ends_with(']') {
        let inner = stripped[1..stripped.len() - 1].trim();
        if !inner.is_empty() && !inner.contains('[') && !inner.contains(']') {
            return true;
        }
    }
    false
}

/// Returns `true` when `text` is either a standalone placeholder segment OR contains an embedded
/// known VibeVoice non-speech placeholder tag (e.g. `[Hard Speech]`, `[Environmental Sounds]`).
///
/// Such segments MUST be skipped by `--align-only` (falling back losslessly to segment-level
/// timestamps) without mutating the raw transcript text, because Qwen3-ForcedAligner strips `[`
/// and `]` and attempts to align literal English words `"Hard" "Speech"` / `"Environmental"
/// "Sounds"`, causing zero-duration collapse (`RC=10`) that discards the entire window.
pub fn contains_alignment_placeholder(text: &str) -> bool {
    if is_placeholder_segment(text) {
        return true;
    }
    let lower = text.to_ascii_lowercase();
    for tag in KNOWN_PLACEHOLDER_TAGS {
        let bracketed = format!("[{tag}]");
        if lower.contains(&bracketed) {
            return true;
        }
    }
    false
}

/// Normalizes heterogeneous CrispASR speaker labels (`"(Speaker 0) "`, `"Speaker 0"`,
/// `"(speaker 1)"`, `"SPEAKER_02"`, `"spk_0"`, `"A"`, `"B"`, `"AA"`, `"0"`) into a canonical
/// deduplication key so first-appearance assignment yields `"spk_0"`, `"spk_1"`, ...
pub fn normalize_speaker_key(raw: &str) -> Option<String> {
    let trimmed = raw
        .trim()
        .trim_start_matches('(')
        .trim_end_matches(')')
        .trim();
    if trimmed.is_empty() {
        return None;
    }

    // 1. Numeric speaker suffixes: "Speaker 0", "SPEAKER_02", "spk_1", "0".
    let lower = trimmed.to_ascii_lowercase();
    for prefix in ["speaker", "spk"] {
        if let Some(rest) = lower.strip_prefix(prefix) {
            let digits = rest.trim_start_matches([' ', '_', '-', ':']).trim();
            if !digits.is_empty()
                && digits.bytes().all(|b| b.is_ascii_digit())
                && let Ok(num) = digits.parse::<u32>()
            {
                return Some(format!("num:{num}"));
            }
        }
    }
    if lower.bytes().all(|b| b.is_ascii_digit())
        && let Ok(num) = lower.parse::<u32>()
    {
        return Some(format!("num:{num}"));
    }

    // 2. OpenAI / CrispASR `diarized_json` letter labels: "A".."Z", "AA".."ZZ".
    if trimmed.len() <= 3 && trimmed.bytes().all(|b| b.is_ascii_alphabetic()) {
        return Some(format!("alpha:{}", trimmed.to_ascii_uppercase()));
    }

    // 3. Fallback: normalized lowercase label.
    Some(format!("raw:{lower}"))
}

/// Validates and sanitizes a sequence of word timestamps, enforcing finiteness, positive/zero
/// non-inverted spans, and monotonic ordering across the segment. Returns `None` if invalid so
/// callers can fall back losslessly to segment-level timestamps.
pub fn validate_monotonic_words(
    words: Vec<TranscriptWord>,
    duration_sec: f64,
) -> Option<Vec<TranscriptWord>> {
    if words.is_empty() {
        return None;
    }
    let dur = sanitize_non_negative_finite(duration_sec);
    let mut out = Vec::with_capacity(words.len());
    let mut prev_end = 0.0_f64;

    for w in words {
        let text = w.word.trim();
        if text.is_empty() || !w.start.is_finite() || !w.end.is_finite() {
            return None;
        }
        if w.start < -0.05 || w.end < w.start - 0.01 {
            return None;
        }
        // Reject large backward inversions (> 50ms); clamp tiny rounding jitter monotonically.
        if w.start + 0.05 < prev_end {
            return None;
        }
        if dur > 0.0 && w.end > dur + 0.25 {
            return None;
        }
        let start = w.start.max(prev_end).max(0.0);
        let clamped_start = if dur > 0.0 { start.min(dur) } else { start };
        let end = w.end.max(clamped_start);
        let clamped_end = if dur > 0.0 { end.min(dur) } else { end };

        out.push(TranscriptWord {
            word: text.to_owned(),
            start: round3(clamped_start),
            end: round3(clamped_end),
        });
        prev_end = clamped_end;
    }

    if out.is_empty() {
        return None;
    }
    Some(out)
}

/// Normalizes raw CrispASR segments into the OpenAI-compatible `TranscriptionResponse`:
/// - Drops empty segments
/// - Enforces finite, clamped `[start, end]` timestamps (`0 <= start <= end <= duration`)
/// - Maps speaker labels in first-appearance order to `spk_0`, `spk_1`, ... for `DiarizedJson`
///   and omits `speaker` (`None`) for `VerboseJson`
/// - Validates any inline `words` for monotonicity (dropping corrupted words losslessly)
pub fn finalize_crispasr_segments(
    raw_segments: Vec<RawCrispAsrSegment>,
    duration_sec: f64,
    format: ResponseFormat,
) -> TranscriptionResponse {
    let duration = sanitize_non_negative_finite(duration_sec);
    let mut speaker_map: HashMap<String, String> = HashMap::new();
    let mut next_speaker_idx: usize = 0;

    let mut segments: Vec<TranscriptSegment> = Vec::with_capacity(raw_segments.len());

    for raw in raw_segments {
        let text = raw.text.trim().to_owned();
        if text.is_empty() {
            continue;
        }

        let mut start = if raw.start.is_finite() {
            raw.start.max(0.0)
        } else {
            0.0
        };
        let mut end = if raw.end.is_finite() {
            raw.end.max(start)
        } else {
            start
        };
        if duration > 0.0 {
            start = start.min(duration);
            end = end.min(duration).max(start);
        }

        let speaker = match format {
            ResponseFormat::VerboseJson => None,
            ResponseFormat::DiarizedJson => {
                let key = raw
                    .speaker
                    .as_deref()
                    .and_then(normalize_speaker_key)
                    .unwrap_or_else(|| "num:0".to_owned());
                let label = speaker_map
                    .entry(key)
                    .or_insert_with(|| {
                        let lbl = format!("spk_{next_speaker_idx}");
                        next_speaker_idx += 1;
                        lbl
                    })
                    .clone();
                Some(label)
            }
        };

        let words = validate_monotonic_words(raw.words, duration).unwrap_or_default();

        segments.push(TranscriptSegment {
            start: round3(start),
            end: round3(end),
            speaker,
            text,
            confidence: sanitize_confidence(raw.confidence),
            words,
        });
    }

    let full_text = join_transcript_texts(&segments);

    TranscriptionResponse {
        text: full_text,
        duration: round3(duration),
        segments,
    }
}

/// Groups contiguous clean non-placeholder segments into bounded alignment windows (`<= 110 s`)
/// for `crispasr --align-only`. Placeholder segments or segments whose own span exceeds
/// `MAX_ALIGN_WINDOW_SEC` are excluded so they fall back losslessly to segment-level timestamps.
pub fn plan_alignment_windows(
    segments: &[TranscriptSegment],
    duration_sec: f64,
) -> Vec<AlignmentWindow> {
    let dur = sanitize_non_negative_finite(duration_sec);
    if segments.is_empty() || dur <= 0.0 {
        return Vec::new();
    }

    let mut windows: Vec<AlignmentWindow> = Vec::new();
    let mut cur_indices: Vec<usize> = Vec::new();
    let mut cur_raw_start = 0.0_f64;
    let mut cur_raw_end = 0.0_f64;

    let flush = |windows: &mut Vec<AlignmentWindow>,
                 indices: &mut Vec<usize>,
                 raw_start: f64,
                 raw_end: f64| {
        if indices.is_empty() {
            return;
        }
        let w_start = (raw_start - ALIGN_WINDOW_PAD_SEC).max(0.0);
        let w_end = (raw_end + ALIGN_WINDOW_PAD_SEC).min(dur);
        if w_end > w_start && (w_end - w_start) <= MAX_ALIGN_WINDOW_SEC + 1.0 {
            windows.push(AlignmentWindow {
                segment_indices: std::mem::take(indices),
                window_start_sec: w_start,
                window_end_sec: w_end,
            });
        } else {
            indices.clear();
        }
    };

    for (idx, seg) in segments.iter().enumerate() {
        if !seg.words.is_empty() || contains_alignment_placeholder(&seg.text) {
            flush(&mut windows, &mut cur_indices, cur_raw_start, cur_raw_end);
            continue;
        }
        let s = seg.start.clamp(0.0, dur);
        let e = seg.end.clamp(s, dur);
        let seg_span = e - s;
        if seg_span <= 0.0 || seg_span > MAX_ALIGN_WINDOW_SEC {
            flush(&mut windows, &mut cur_indices, cur_raw_start, cur_raw_end);
            continue;
        }

        if cur_indices.is_empty() {
            cur_indices.push(idx);
            cur_raw_start = s;
            cur_raw_end = e;
            continue;
        }

        let gap = s - cur_raw_end;
        let combined_span = e.max(cur_raw_end) - cur_raw_start.min(s);
        let fits = (-0.25..=ALIGN_WINDOW_MAX_GAP_SEC).contains(&gap)
            && combined_span <= MAX_ALIGN_WINDOW_SEC
            && cur_indices.len() < MAX_ALIGN_WINDOW_SEGMENTS;

        if fits {
            cur_indices.push(idx);
            cur_raw_start = cur_raw_start.min(s);
            cur_raw_end = cur_raw_end.max(e);
        } else {
            flush(&mut windows, &mut cur_indices, cur_raw_start, cur_raw_end);
            cur_indices.push(idx);
            cur_raw_start = s;
            cur_raw_end = e;
        }
    }

    flush(&mut windows, &mut cur_indices, cur_raw_start, cur_raw_end);
    windows
}

/// Filters ASR segments against kept near-field VAD sample spans (zero audio splicing; preserves
/// original timestamps). Keeps any segment that overlaps at least one kept near-field span.
pub fn filter_segments_by_nearfield(
    segments: Vec<TranscriptSegment>,
    kept_spans: &[SampleSpan],
) -> Vec<TranscriptSegment> {
    if kept_spans.is_empty() {
        return Vec::new();
    }
    let kept_sec: Vec<(f64, f64)> = kept_spans
        .iter()
        .map(|sp| {
            (
                sp.start_sample as f64 / SAMPLE_RATE_F64,
                sp.end_sample as f64 / SAMPLE_RATE_F64,
            )
        })
        .collect();

    segments
        .into_iter()
        .filter(|seg| {
            kept_sec
                .iter()
                .any(|&(ks, ke)| seg.start <= ke + 0.15 && seg.end >= ks - 0.15)
        })
        .collect()
}

pub fn join_transcript_texts(segments: &[TranscriptSegment]) -> String {
    let mut out = String::new();
    for seg in segments {
        let piece = seg.text.trim();
        if piece.is_empty() {
            continue;
        }
        if !out.is_empty() && !out.ends_with(' ') && !piece.starts_with(' ') {
            out.push(' ');
        }
        out.push_str(piece);
    }
    out
}

fn sanitize_non_negative_finite(v: f64) -> f64 {
    if v.is_finite() && v > 0.0 { v } else { 0.0 }
}

fn sanitize_confidence(c: Option<f64>) -> Option<f64> {
    c.filter(|v| v.is_finite()).map(|v| v.clamp(0.0, 1.0))
}

fn round3(v: f64) -> f64 {
    (v * 1000.0).round() / 1000.0
}

// =============================================================================
// Dual-threshold near-field anchor filter (57da6ad — preserved intact)
// =============================================================================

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
/// `(kept_spans, rejected_spans)`.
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

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn normalizes_speaker_labels_from_vibevoice_and_openai_letter_formats() {
        let raw = vec![
            RawCrispAsrSegment {
                start: 0.0,
                end: 2.0,
                speaker: Some("(Speaker 2) ".to_owned()),
                text: "First speaker".to_owned(),
                confidence: Some(0.95),
                words: vec![],
            },
            RawCrispAsrSegment {
                start: 2.1,
                end: 4.0,
                speaker: Some("B".to_owned()),
                text: "Second speaker".to_owned(),
                confidence: None,
                words: vec![],
            },
            RawCrispAsrSegment {
                start: 4.1,
                end: 6.0,
                speaker: Some("Speaker 2".to_owned()),
                text: "First speaker again".to_owned(),
                confidence: None,
                words: vec![],
            },
            RawCrispAsrSegment {
                start: 6.1,
                end: 8.0,
                speaker: Some("A".to_owned()),
                text: "Third speaker".to_owned(),
                confidence: None,
                words: vec![],
            },
        ];

        let diarized = finalize_crispasr_segments(raw.clone(), 8.0, ResponseFormat::DiarizedJson);
        assert_eq!(diarized.segments.len(), 4);
        assert_eq!(diarized.segments[0].speaker.as_deref(), Some("spk_0"));
        assert_eq!(diarized.segments[1].speaker.as_deref(), Some("spk_1"));
        assert_eq!(diarized.segments[2].speaker.as_deref(), Some("spk_0"));
        assert_eq!(diarized.segments[3].speaker.as_deref(), Some("spk_2"));

        let verbose = finalize_crispasr_segments(raw, 8.0, ResponseFormat::VerboseJson);
        assert!(verbose.segments.iter().all(|s| s.speaker.is_none()));
    }

    #[test]
    fn detects_placeholder_segments_and_splits_alignment_windows_around_them() {
        assert!(contains_alignment_placeholder("[Hard Speech]"));
        assert!(contains_alignment_placeholder("  [Environmental Sounds]. "));
        assert!(contains_alignment_placeholder("[Music]"));
        assert!(contains_alignment_placeholder("[Laughter]"));
        assert!(contains_alignment_placeholder("[Silence]"));
        assert!(contains_alignment_placeholder("Hello [Hard Speech] world"));
        assert!(!contains_alignment_placeholder("Hello everyone, welcome to the meeting."));

        let segs = vec![
            TranscriptSegment {
                start: 0.0,
                end: 3.0,
                speaker: Some("spk_0".to_owned()),
                text: "Hello everyone.".to_owned(),
                confidence: None,
                words: vec![],
            },
            TranscriptSegment {
                start: 3.0,
                end: 5.0,
                speaker: Some("spk_0".to_owned()),
                text: "[Environmental Sounds]".to_owned(),
                confidence: None,
                words: vec![],
            },
            TranscriptSegment {
                start: 5.0,
                end: 9.0,
                speaker: Some("spk_1".to_owned()),
                text: "Let us begin.".to_owned(),
                confidence: None,
                words: vec![],
            },
            TranscriptSegment {
                start: 9.0,
                end: 130.0, // > 110s -> skipped for Qwen3-FA safety
                speaker: Some("spk_1".to_owned()),
                text: "Very long segment".to_owned(),
                confidence: None,
                words: vec![],
            },
        ];

        let windows = plan_alignment_windows(&segs, 130.0);
        assert_eq!(windows.len(), 2);
        assert_eq!(windows[0].segment_indices, vec![0]);
        assert_eq!(windows[1].segment_indices, vec![2]);
    }

    #[test]
    fn validates_word_timestamp_monotonicity_and_rejects_inversions() {
        let good = vec![
            TranscriptWord {
                word: "Hello".to_owned(),
                start: 0.0,
                end: 0.32,
            },
            TranscriptWord {
                word: "world".to_owned(),
                start: 0.32,
                end: 0.80,
            },
        ];
        let validated = validate_monotonic_words(good, 2.0).expect("valid monotonic words");
        assert_eq!(validated.len(), 2);
        assert_eq!(validated[0].start, 0.0);
        assert_eq!(validated[1].end, 0.8);

        let inverted = vec![
            TranscriptWord {
                word: "Hello".to_owned(),
                start: 1.0,
                end: 1.5,
            },
            TranscriptWord {
                word: "world".to_owned(),
                start: 0.5,
                end: 0.9,
            },
        ];
        assert!(validate_monotonic_words(inverted, 2.0).is_none());

        let out_of_bounds = vec![TranscriptWord {
            word: "Hello".to_owned(),
            start: 0.0,
            end: 5.0,
        }];
        assert!(validate_monotonic_words(out_of_bounds, 2.0).is_none());
    }

    #[test]
    fn dual_threshold_nearfield_anchor_filter_preserves_57da6ad_semantics() {
        let cfg = PipelineConfig::default();
        // Distant background (-30 dB) with no anchor -> dropped.
        let far_only = vec![(0, 2000, -30.0, 0), (5000, 7000, -32.0, 0)];
        assert!(filter_nearfield_spans_ms(&far_only, &cfg).is_empty());

        // Near-field anchor (-20 dB, 1000 ms loud) opens ±45s window, keeping -30 dB partner
        // inside window while dropping distant -30 dB outside window (at 100s).
        let mixed = vec![
            (10_000, 12_000, -20.0, 1000),
            (20_000, 22_000, -30.0, 0),
            (100_000, 102_000, -30.0, 0),
        ];
        let kept = filter_nearfield_spans_ms(&mixed, &cfg);
        assert_eq!(kept, vec![(10_000, 12_000), (20_000, 22_000)]);
    }
}
