use std::f64::consts::PI;
use std::path::Path;
use std::sync::{Arc, Mutex, OnceLock, Weak};

use base64::Engine as _;
use base64::engine::general_purpose::STANDARD as BASE64_STANDARD;
use ort::environment::Environment;
use ort::session::Session;
use ort::value::{Tensor, TensorElementType, Value, ValueType};
use serde::{Deserialize, Serialize};

use crate::audio::TARGET_SAMPLE_RATE;
use crate::pipeline::SampleSpan;

pub const MAX_SPEAKER_SLICES: usize = 64;
pub const DEFAULT_VOICEPRINT_DIM: usize = 256;

/// Shared resolution helper used by both `/healthz` and `OnnxSpeakerEmbedder` so the reported
/// `voiceprint_model_id` is always identical across health checks and embedding responses.
pub fn resolve_voiceprint_model_id(
    configured_id: &str,
    explicit_path: Option<&Path>,
    configured_file: &str,
) -> Option<String> {
    let trimmed = configured_id.trim();
    if !trimmed.is_empty() {
        return Some(trimmed.to_owned());
    }
    if let Some(stem) = explicit_path
        .and_then(|p| p.file_stem())
        .and_then(|s| s.to_str())
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        return Some(stem.to_owned());
    }
    Path::new(configured_file)
        .file_stem()
        .and_then(|s| s.to_str())
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(ToOwned::to_owned)
}

pub const MIN_USABLE_SPEECH_MS: i64 = 1_500;
pub const SUBWINDOW_TRIGGER_MS: i64 = 12_000;
pub const SUBWINDOW_MIN_MS: i64 = 6_000;
pub const SUBWINDOW_MAX_MS: i64 = 10_000;
pub const SUBWINDOW_MIN_COUNT: usize = 3;
pub const SUBWINDOW_MAX_COUNT: usize = 5;
pub const OUTLIER_MEDIAN_DROP: f64 = 0.15;
pub const OUTLIER_ABS_FLOOR: f64 = 0.45;
pub const LOW_CONSISTENCY_FLOOR: f64 = 0.35;

const FBANK_FRAME_LEN: usize = 400; // 25ms @ 16 kHz
const FBANK_FRAME_SHIFT: usize = 160; // 10ms @ 16 kHz
const FBANK_N_FFT: usize = 512;
const FBANK_N_MELS: usize = 80;
const FBANK_FMIN: f64 = 20.0;
const FBANK_FMAX: f64 = 7600.0;
const FBANK_PREEMPHASIS: f32 = 0.97;

#[derive(Debug, Clone, Deserialize)]
pub struct SpeakerSlicesMeta {
    pub slices: Vec<SpeakerSliceMeta>,
    #[serde(default)]
    pub vad_threshold: Option<f64>,
}

#[derive(Debug, Clone, Deserialize)]
pub struct SpeakerSliceMeta {
    pub speaker_label: String,
    pub field: String,
    #[serde(default)]
    pub source_type: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SpeakerEmbeddingResult {
    pub speaker_label: String,
    pub status: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub vector_f32_b64: Option<String>,
    pub speech_ms: i64,
    pub window_count: usize,
    pub dropped_outliers: usize,
    pub quality_score: f64,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SpeakerEmbeddingsResponse {
    pub model_id: String,
    pub dim: usize,
    pub results: Vec<SpeakerEmbeddingResult>,
}

pub trait EmbeddingBackend {
    fn model_id(&self) -> &str;
    fn dim(&self) -> usize;
    fn embed_window(&mut self, speech_16k: &[f32]) -> Result<Vec<f32>, String>;
}

struct FbankTables {
    povey: [f32; FBANK_FRAME_LEN],
    tw_re: [f32; FBANK_N_FFT / 2],
    tw_im: [f32; FBANK_N_FFT / 2],
    mel_sparse: Vec<(usize, Vec<f32>)>,
}

static FBANK_TABLES: OnceLock<FbankTables> = OnceLock::new();

fn fbank_tables() -> &'static FbankTables {
    FBANK_TABLES.get_or_init(|| {
        let mut povey = [0.0_f32; FBANK_FRAME_LEN];
        for (n, slot) in povey.iter_mut().enumerate() {
            let v =
                0.5 - 0.5 * (2.0 * PI * (n as f64) / ((FBANK_FRAME_LEN - 1) as f64)).cos();
            *slot = v.powf(0.85) as f32;
        }

        let mut tw_re = [0.0_f32; FBANK_N_FFT / 2];
        let mut tw_im = [0.0_f32; FBANK_N_FFT / 2];
        for k in 0..(FBANK_N_FFT / 2) {
            let ang = -2.0 * PI * (k as f64) / (FBANK_N_FFT as f64);
            tw_re[k] = ang.cos() as f32;
            tw_im[k] = ang.sin() as f32;
        }

        let mel_sparse = build_mel_filterbank_sparse(
            TARGET_SAMPLE_RATE as usize,
            FBANK_N_FFT,
            FBANK_N_MELS,
            FBANK_FMIN,
            FBANK_FMAX,
        );

        FbankTables {
            povey,
            tw_re,
            tw_im,
            mel_sparse,
        }
    })
}

fn hz_to_mel(hz: f64) -> f64 {
    2595.0 * (1.0 + hz / 700.0).log10()
}

fn mel_to_hz(mel: f64) -> f64 {
    700.0 * (10.0_f64.powf(mel / 2595.0) - 1.0)
}

fn build_mel_filterbank_sparse(
    sample_rate: usize,
    n_fft: usize,
    n_mels: usize,
    fmin: f64,
    fmax: f64,
) -> Vec<(usize, Vec<f32>)> {
    let mel_min = hz_to_mel(fmin);
    let mel_max = hz_to_mel(fmax);
    let mut bins = Vec::with_capacity(n_mels + 2);
    for i in 0..(n_mels + 2) {
        let mel = mel_min + (mel_max - mel_min) * (i as f64) / ((n_mels + 1) as f64);
        let hz = mel_to_hz(mel);
        bins.push((((n_fft + 1) as f64) * hz / (sample_rate as f64)).floor() as usize);
    }

    let n_bins = n_fft / 2 + 1;
    let mut fb = Vec::with_capacity(n_mels);
    for m in 1..=n_mels {
        let (left, center, right) = (bins[m - 1], bins[m], bins[m + 1]);
        let start = left.min(n_bins);
        let end = right.min(n_bins);
        let mut weights = vec![0.0_f32; end.saturating_sub(start)];
        if center > left {
            for k in left..center.min(n_bins) {
                weights[k - start] = ((k - left) as f64 / (center - left) as f64) as f32;
            }
        }
        if right > center {
            for k in center..right.min(n_bins) {
                weights[k - start] = ((right - k) as f64 / (right - center) as f64) as f32;
            }
        }
        fb.push((start, weights));
    }
    fb
}

fn fft_radix2_f32(re: &mut [f32], im: &mut [f32], tw_re: &[f32], tw_im: &[f32]) {
    let n = re.len();
    let mut j = 0usize;
    for i in 1..n {
        let mut bit = n >> 1;
        while j & bit != 0 {
            j ^= bit;
            bit >>= 1;
        }
        j ^= bit;
        if i < j {
            re.swap(i, j);
            im.swap(i, j);
        }
    }
    let mut len = 2usize;
    let mut tw_step = n / 2;
    while len <= n {
        let half = len / 2;
        for i in (0..n).step_by(len) {
            for k in 0..half {
                let w_re = tw_re[k * tw_step];
                let w_im = tw_im[k * tw_step];
                let u_re = re[i + k];
                let u_im = im[i + k];
                let v_re = re[i + k + half] * w_re - im[i + k + half] * w_im;
                let v_im = re[i + k + half] * w_im + im[i + k + half] * w_re;
                re[i + k] = u_re + v_re;
                im[i + k] = u_im + v_im;
                re[i + k + half] = u_re - v_re;
                im[i + k + half] = u_im - v_im;
            }
        }
        len <<= 1;
        tw_step >>= 1;
    }
}

/// Computes Kaldi-style 80-dim log-Mel filterbank features with utterance mean CMVN
/// matching `apps/server/tools/onnx-helper/heard_onnx_helper/audio.py:compute_fbank_80`
/// (Povey window, preemphasis 0.97, fmin 20 Hz, fmax 7600 Hz, n_fft 512, n_mels 80).
/// Returns flattened row-major `[T, 80]` data and frame count `T`.
pub fn compute_fbank_80(waveform: &[f32]) -> (Vec<f32>, usize) {
    let tables = fbank_tables();
    let padded;
    let wav = if waveform.len() < FBANK_FRAME_LEN {
        let mut buf = vec![0.0_f32; FBANK_FRAME_LEN];
        buf[..waveform.len()].copy_from_slice(waveform);
        padded = buf;
        &padded[..]
    } else {
        waveform
    };

    let num_frames = 1 + (wav.len() - FBANK_FRAME_LEN) / FBANK_FRAME_SHIFT;
    let n_bins = FBANK_N_FFT / 2 + 1;

    let mut feats = vec![0.0_f32; num_frames * FBANK_N_MELS];
    let mut frame = [0.0_f32; FBANK_FRAME_LEN];
    let mut re = [0.0_f32; FBANK_N_FFT];
    let mut im = [0.0_f32; FBANK_N_FFT];
    let mut power = [0.0_f32; FBANK_N_FFT / 2 + 1];

    for t in 0..num_frames {
        let start = t * FBANK_FRAME_SHIFT;
        frame.copy_from_slice(&wav[start..start + FBANK_FRAME_LEN]);

        let mean: f32 = frame.iter().sum::<f32>() / (FBANK_FRAME_LEN as f32);
        for s in &mut frame {
            *s -= mean;
        }
        for i in (1..FBANK_FRAME_LEN).rev() {
            frame[i] -= FBANK_PREEMPHASIS * frame[i - 1];
        }
        frame[0] *= 1.0 - FBANK_PREEMPHASIS;

        for i in 0..FBANK_FRAME_LEN {
            re[i] = frame[i] * tables.povey[i];
            im[i] = 0.0;
        }
        for i in FBANK_FRAME_LEN..FBANK_N_FFT {
            re[i] = 0.0;
            im[i] = 0.0;
        }

        fft_radix2_f32(&mut re, &mut im, &tables.tw_re, &tables.tw_im);
        for k in 0..n_bins {
            power[k] = re[k] * re[k] + im[k] * im[k];
        }

        let row_off = t * FBANK_N_MELS;
        for (m, (start_k, weights)) in tables.mel_sparse.iter().enumerate() {
            let mut sum = 0.0_f32;
            for (idx, &w) in weights.iter().enumerate() {
                sum += power[*start_k + idx] * w;
            }
            feats[row_off + m] = sum.max(1e-10).ln();
        }
    }

    // Utterance-level mean CMVN across time axis.
    for m in 0..FBANK_N_MELS {
        let mut sum = 0.0_f64;
        for t in 0..num_frames {
            sum += f64::from(feats[t * FBANK_N_MELS + m]);
        }
        let mean = (sum / (num_frames as f64)) as f32;
        for t in 0..num_frames {
            feats[t * FBANK_N_MELS + m] -= mean;
        }
    }

    (feats, num_frames)
}

pub fn l2_normalize(vec: &[f32]) -> Result<Vec<f32>, String> {
    if vec.is_empty() || !vec.iter().all(|v| v.is_finite()) {
        return Err("embedding vector is empty or contains non-finite values".to_owned());
    }
    let norm = vec
        .iter()
        .map(|&v| f64::from(v) * f64::from(v))
        .sum::<f64>()
        .sqrt();
    if norm <= 0.0 || !norm.is_finite() {
        return Err("embedding vector has zero norm".to_owned());
    }
    Ok(vec.iter().map(|&v| (f64::from(v) / norm) as f32).collect())
}

pub fn encode_vector_f32_b64(vec: &[f32]) -> Result<String, String> {
    let norm = l2_normalize(vec)?;
    let mut bytes = Vec::with_capacity(norm.len() * 4);
    for v in norm {
        bytes.extend_from_slice(&v.to_le_bytes());
    }
    Ok(BASE64_STANDARD.encode(bytes))
}

pub fn collect_speech_waveform(waveform: &[f32], spans: &[SampleSpan]) -> (Vec<f32>, i64) {
    if waveform.is_empty() || spans.is_empty() {
        return (Vec::new(), 0);
    }
    let n = waveform.len();
    let mut cleaned: Vec<(usize, usize)> = spans
        .iter()
        .filter_map(|sp| {
            let s = sp.start_sample.min(n);
            let e = sp.end_sample.min(n);
            (e > s).then_some((s, e))
        })
        .collect();
    if cleaned.is_empty() {
        return (Vec::new(), 0);
    }
    cleaned.sort_by_key(|&(s, e)| (s, e));
    let mut merged: Vec<(usize, usize)> = Vec::with_capacity(cleaned.len());
    for (s, e) in cleaned {
        if let Some(last) = merged.last_mut()
            && s <= last.1
        {
            last.1 = last.1.max(e);
        } else {
            merged.push((s, e));
        }
    }
    let total_samples: usize = merged.iter().map(|(s, e)| e - s).sum();
    let mut speech = Vec::with_capacity(total_samples);
    for (s, e) in merged {
        speech.extend_from_slice(&waveform[s..e]);
    }
    let speech_ms = ((speech.len() as f64) * 1000.0 / f64::from(TARGET_SAMPLE_RATE)).round() as i64;
    (speech, speech_ms)
}

/// Splits speech > 12s into 3..5 overlapping sub-windows of 6..10s; <= 12s returns a single window.
pub fn split_subwindows(speech_16k: &[f32]) -> Vec<&[f32]> {
    let speech_ms =
        ((speech_16k.len() as f64) * 1000.0 / f64::from(TARGET_SAMPLE_RATE)).round() as i64;
    if speech_ms <= SUBWINDOW_TRIGGER_MS {
        return vec![speech_16k];
    }

    let n_win = ((speech_ms as f64 / 7500.0).round() as usize)
        .clamp(SUBWINDOW_MIN_COUNT, SUBWINDOW_MAX_COUNT);
    let win_ms = (speech_ms / (n_win as i64)).clamp(SUBWINDOW_MIN_MS, SUBWINDOW_MAX_MS);
    let win_samples = (((win_ms as f64) * f64::from(TARGET_SAMPLE_RATE) / 1000.0).round() as usize)
        .min(speech_16k.len());
    if win_samples == 0 || n_win <= 1 || speech_16k.len() <= win_samples {
        return vec![speech_16k];
    }

    let stride = (speech_16k.len() - win_samples) as f64 / ((n_win - 1) as f64);
    let mut windows = Vec::with_capacity(n_win);
    for i in 0..n_win {
        let start = ((i as f64) * stride).round() as usize;
        let end = (start + win_samples).min(speech_16k.len());
        windows.push(&speech_16k[start..end]);
    }
    windows
}

fn dot_f64(a: &[f32], b: &[f32]) -> f64 {
    a.iter()
        .zip(b.iter())
        .map(|(&x, &y)| f64::from(x) * f64::from(y))
        .sum()
}

fn median_f64(values: &[f64]) -> f64 {
    let mut sorted = values.to_vec();
    sorted.sort_by(|a, b| a.total_cmp(b));
    let n = sorted.len();
    if n == 0 {
        return 0.0;
    }
    if n % 2 == 1 {
        sorted[n / 2]
    } else {
        0.5 * (sorted[n / 2 - 1] + sorted[n / 2])
    }
}

pub struct AggregatedEmbedding {
    pub avg_vec: Option<Vec<f32>>,
    pub dropped_outliers: usize,
    pub consistency: f64,
    pub status: &'static str,
}

/// Filters outlier sub-windows by pairwise cosine similarity and returns the aggregated result.
pub fn aggregate_subwindow_embeddings(
    window_vectors: &[Vec<f32>],
) -> Result<AggregatedEmbedding, String> {
    if window_vectors.is_empty() {
        return Ok(AggregatedEmbedding {
            avg_vec: None,
            dropped_outliers: 0,
            consistency: 0.0,
            status: "insufficient_speech",
        });
    }

    let mut normed = Vec::with_capacity(window_vectors.len());
    for v in window_vectors {
        normed.push(l2_normalize(v)?);
    }
    let n = normed.len();
    if n == 1 {
        return Ok(AggregatedEmbedding {
            avg_vec: Some(normed.remove(0)),
            dropped_outliers: 0,
            consistency: 1.0,
            status: "ok",
        });
    }

    let dim = normed[0].len();
    if normed.iter().any(|v| v.len() != dim) {
        return Err("sub-window embedding dimensions do not match".to_owned());
    }

    let mut other_means = vec![0.0_f64; n];
    for i in 0..n {
        let mut sum = 0.0_f64;
        for j in 0..n {
            if i != j {
                sum += dot_f64(&normed[i], &normed[j]).clamp(-1.0, 1.0);
            }
        }
        other_means[i] = sum / ((n - 1) as f64);
    }
    let med = median_f64(&other_means);

    let mut keep_indices: Vec<usize> = Vec::with_capacity(n);
    if n >= 3 {
        for (i, &om) in other_means.iter().enumerate() {
            let is_outlier = (om < med - OUTLIER_MEDIAN_DROP)
                || (om < OUTLIER_ABS_FLOOR && med >= OUTLIER_ABS_FLOOR);
            if !is_outlier {
                keep_indices.push(i);
            }
        }
        if keep_indices.len() < 2 {
            let mut order: Vec<usize> = (0..n).collect();
            order.sort_by(|&a, &b| other_means[b].total_cmp(&other_means[a]));
            order.truncate(2);
            order.sort_unstable();
            keep_indices = order;
        }
    } else {
        keep_indices.extend(0..n);
    }

    let dropped = n - keep_indices.len();
    let k = keep_indices.len();
    let consistency = if k >= 2 {
        let mut pair_sum = 0.0_f64;
        for &i in &keep_indices {
            for &j in &keep_indices {
                if i != j {
                    pair_sum += dot_f64(&normed[i], &normed[j]).clamp(-1.0, 1.0);
                }
            }
        }
        pair_sum / ((k * (k - 1)) as f64)
    } else {
        1.0
    };

    if consistency < LOW_CONSISTENCY_FLOOR {
        return Ok(AggregatedEmbedding {
            avg_vec: None,
            dropped_outliers: dropped,
            consistency: consistency.max(0.0),
            status: "low_consistency",
        });
    }

    let mut mean_vec = vec![0.0_f64; dim];
    for &i in &keep_indices {
        for (acc, &val) in mean_vec.iter_mut().zip(normed[i].iter()) {
            *acc += f64::from(val);
        }
    }
    let inv_k = 1.0 / (k as f64);
    let mean_f32: Vec<f32> = mean_vec.into_iter().map(|v| (v * inv_k) as f32).collect();
    let avg = l2_normalize(&mean_f32)?;
    Ok(AggregatedEmbedding {
        avg_vec: Some(avg),
        dropped_outliers: dropped,
        consistency: consistency.clamp(0.0, 1.0),
        status: "ok",
    })
}

pub fn compute_quality_score(speech_ms: i64, consistency: f64, speech_wav: &[f32]) -> f64 {
    let dur_score = ((speech_ms as f64) / 15_000.0).clamp(0.0, 1.0);
    let rms = if speech_wav.is_empty() {
        0.0
    } else {
        let mean_sq = speech_wav
            .iter()
            .map(|&s| f64::from(s) * f64::from(s))
            .sum::<f64>()
            / (speech_wav.len() as f64);
        (mean_sq + 1e-12).sqrt()
    };
    let energy_score = ((rms - 0.005) / 0.06).clamp(0.0, 1.0);
    let cons_score = consistency.clamp(0.0, 1.0);
    let score = (0.45 * dur_score + 0.40 * cons_score + 0.15 * energy_score).clamp(0.0, 1.0);
    (score * 10_000.0).round() / 10_000.0
}

/// Runs VAD purification -> sub-windowing -> embedding -> outlier drop -> L2 norm for one slice.
pub fn process_slice_waveform(
    speaker_label: &str,
    waveform: &[f32],
    vad_spans: &[SampleSpan],
    embedder: &mut dyn EmbeddingBackend,
) -> Result<SpeakerEmbeddingResult, String> {
    let (speech_wav, speech_ms) = collect_speech_waveform(waveform, vad_spans);
    if speech_ms < MIN_USABLE_SPEECH_MS {
        let raw_q = ((speech_ms as f64) / (MIN_USABLE_SPEECH_MS as f64) * 0.2).clamp(0.0, 0.2);
        let q = (raw_q * 10_000.0).round() / 10_000.0;
        return Ok(SpeakerEmbeddingResult {
            speaker_label: speaker_label.to_owned(),
            status: "insufficient_speech".to_owned(),
            vector_f32_b64: None,
            speech_ms,
            window_count: 0,
            dropped_outliers: 0,
            quality_score: q,
        });
    }

    let windows = split_subwindows(&speech_wav);
    let mut win_vecs = Vec::with_capacity(windows.len());
    for w in &windows {
        win_vecs.push(embedder.embed_window(w)?);
    }

    let agg = aggregate_subwindow_embeddings(&win_vecs)?;
    let quality = compute_quality_score(speech_ms, agg.consistency, &speech_wav);

    let Some(vec) = agg.avg_vec else {
        return Ok(SpeakerEmbeddingResult {
            speaker_label: speaker_label.to_owned(),
            status: agg.status.to_owned(),
            vector_f32_b64: None,
            speech_ms,
            window_count: windows.len(),
            dropped_outliers: agg.dropped_outliers,
            quality_score: quality,
        });
    };

    Ok(SpeakerEmbeddingResult {
        speaker_label: speaker_label.to_owned(),
        status: "ok".to_owned(),
        vector_f32_b64: Some(encode_vector_f32_b64(&vec)?),
        speech_ms,
        window_count: windows.len(),
        dropped_outliers: agg.dropped_outliers,
        quality_score: quality,
    })
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum PrimaryInputLayout {
    /// 2D raw 16 kHz waveform `[1, N]`.
    RawWaveform2D,
    /// 3D Kaldi 80-dim Fbank `[1, T, 80]`.
    Fbank3DTimeFirst,
    /// 3D Kaldi 80-dim Fbank `[1, 80, T]`.
    Fbank3DFeatFirst,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum LengthDtype {
    I64,
    I32,
    F32,
}

#[derive(Debug, Clone)]
struct LengthInputSpec {
    name: String,
    rank: usize,
    dtype: LengthDtype,
}

static ORT_ENV: Mutex<Option<Weak<Environment>>> = Mutex::new(None);

/// Returns a shared, ref-counted ONNX Runtime `Environment`.
///
/// Storing only a `Weak<Environment>` in the process-wide slot ensures the `OrtEnv` is
/// released cleanly as soon as the last `SileroOnnxVad` / `OnnxSpeakerEmbedder` session
/// drops (both on idle unload and on graceful `SIGTERM` shutdown), avoiding macOS ORT C++
/// static-destructor `SIGABRT` (`mutex lock failed: Invalid argument`) at process exit.
pub(crate) fn get_or_init_ort_env(dylib_path: &Path) -> Result<Arc<Environment>, String> {
    let mut guard = ORT_ENV
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner());
    if let Some(existing) = guard.as_ref().and_then(Weak::upgrade) {
        return Ok(existing);
    }
    let env = ort::init_from(dylib_path)
        .map_err(|e| {
            format!(
                "failed to load ONNX Runtime library {}: {e}",
                dylib_path.display()
            )
        })?
        .with_name("heard-local-infer")
        .build()
        .map_err(|e| format!("failed to initialize ONNX Runtime environment: {e}"))?;
    let arc = Arc::new(env);
    *guard = Some(Arc::downgrade(&arc));
    Ok(arc)
}

pub struct OnnxSpeakerEmbedder {
    model_id: String,
    dim: usize,
    session: Session,
    input_name: String,
    layout: PrimaryInputLayout,
    length_input: Option<LengthInputSpec>,
    // Declared after `session` so Rust drops the ORT `Session` before releasing `Environment`.
    _ort_env: Arc<Environment>,
}

impl OnnxSpeakerEmbedder {
    pub fn load(
        dylib_path: &Path,
        model_path: &Path,
        model_id: &str,
        threads: i32,
    ) -> Result<Self, String> {
        let env = get_or_init_ort_env(dylib_path)?;
        let intra = if threads > 0 {
            threads as usize
        } else {
            std::thread::available_parallelism()
                .map(|n| n.get().min(4))
                .unwrap_or(4)
        };

        let session = Session::builder(&env)
            .map_err(|e| format!("ORT session builder error: {e}"))?
            .with_intra_threads(intra)
            .map_err(|e| format!("ORT with_intra_threads error: {e}"))?
            .with_inter_threads(1)
            .map_err(|e| format!("ORT with_inter_threads error: {e}"))?
            .commit_from_file(model_path)
            .map_err(|e| {
                format!(
                    "failed to load ONNX voiceprint model {}: {e}",
                    model_path.display()
                )
            })?;

        let inputs = session.inputs();
        if inputs.is_empty() {
            return Err("ONNX speaker model has no inputs".to_owned());
        }

        let mut primary_idx = 0usize;
        let mut length_idx: Option<usize> = None;

        if inputs.len() >= 2 {
            for (idx, inp) in inputs.iter().enumerate() {
                let lower = inp.name().to_ascii_lowercase();
                if lower.contains("len") {
                    length_idx = Some(idx);
                } else if primary_idx == 0 && inputs[0].name().to_ascii_lowercase().contains("len")
                {
                    primary_idx = idx;
                }
            }
            if length_idx.is_none() {
                for (idx, inp) in inputs.iter().enumerate() {
                    if idx == primary_idx {
                        continue;
                    }
                    if let ValueType::Tensor { ty, shape, .. } = inp.dtype() {
                        let is_int = matches!(
                            ty,
                            TensorElementType::Int32
                                | TensorElementType::Int64
                                | TensorElementType::Uint32
                                | TensorElementType::Uint64
                        );
                        if is_int || shape.len() <= 1 {
                            length_idx = Some(idx);
                            break;
                        }
                    }
                }
            }
        }

        let primary = &inputs[primary_idx];
        let input_name = primary.name().to_owned();
        let layout = match primary.dtype() {
            ValueType::Tensor { shape, .. } => {
                if shape.len() == 2 {
                    PrimaryInputLayout::RawWaveform2D
                } else if shape.len() == 3 && shape[1] == 80 {
                    PrimaryInputLayout::Fbank3DFeatFirst
                } else {
                    PrimaryInputLayout::Fbank3DTimeFirst
                }
            }
            _ => PrimaryInputLayout::Fbank3DTimeFirst,
        };

        let length_input = length_idx.map(|idx| {
            let inp = &inputs[idx];
            let (rank, dtype) = match inp.dtype() {
                ValueType::Tensor { ty, shape, .. } => {
                    let dt = match ty {
                        TensorElementType::Int32 => LengthDtype::I32,
                        TensorElementType::Float32 => LengthDtype::F32,
                        _ => LengthDtype::I64,
                    };
                    (shape.len(), dt)
                }
                _ => (1, LengthDtype::I64),
            };
            LengthInputSpec {
                name: inp.name().to_owned(),
                rank,
                dtype,
            }
        });

        let dim = session
            .outputs()
            .first()
            .and_then(|o| match o.dtype() {
                ValueType::Tensor { shape, .. } => shape
                    .last()
                    .copied()
                    .and_then(|d| usize::try_from(d).ok())
                    .filter(|&d| d > 0),
                _ => None,
            })
            .unwrap_or(0);

        let resolved_model_id =
            resolve_voiceprint_model_id(model_id, Some(model_path), "")
                .unwrap_or_else(|| "voiceprint".to_owned());

        tracing::info!(
            model_id = %resolved_model_id,
            dim,
            layout = ?layout,
            intra_threads = intra,
            model_path = %model_path.display(),
            "loaded ONNX WeSpeaker voiceprint embedder"
        );

        Ok(Self {
            model_id: resolved_model_id,
            dim,
            session,
            input_name,
            layout,
            length_input,
            _ort_env: env,
        })
    }
}

impl EmbeddingBackend for OnnxSpeakerEmbedder {
    fn model_id(&self) -> &str {
        &self.model_id
    }

    fn dim(&self) -> usize {
        self.dim
    }

    fn embed_window(&mut self, speech_16k: &[f32]) -> Result<Vec<f32>, String> {
        let (primary_val, seq_len): (Value, usize) = match self.layout {
            PrimaryInputLayout::RawWaveform2D => {
                let n = speech_16k.len();
                let tensor = Tensor::from_array(([1usize, n], speech_16k.to_vec()))
                    .map_err(|e| format!("failed creating 2D waveform tensor: {e}"))?;
                (tensor.into_dyn(), n)
            }
            PrimaryInputLayout::Fbank3DTimeFirst => {
                let (feats, num_frames) = compute_fbank_80(speech_16k);
                let tensor = Tensor::from_array(([1usize, num_frames, FBANK_N_MELS], feats))
                    .map_err(|e| format!("failed creating [1,T,80] fbank tensor: {e}"))?;
                (tensor.into_dyn(), num_frames)
            }
            PrimaryInputLayout::Fbank3DFeatFirst => {
                let (feats, num_frames) = compute_fbank_80(speech_16k);
                let mut transposed = vec![0.0_f32; FBANK_N_MELS * num_frames];
                for t in 0..num_frames {
                    for m in 0..FBANK_N_MELS {
                        transposed[m * num_frames + t] = feats[t * FBANK_N_MELS + m];
                    }
                }
                let tensor = Tensor::from_array(([1usize, FBANK_N_MELS, num_frames], transposed))
                    .map_err(|e| format!("failed creating [1,80,T] fbank tensor: {e}"))?;
                (tensor.into_dyn(), num_frames)
            }
        };

        let mut feeds: Vec<(String, Value)> = Vec::with_capacity(2);
        feeds.push((self.input_name.clone(), primary_val));

        if let Some(len_spec) = &self.length_input {
            let len_val: Value = match (len_spec.dtype, len_spec.rank) {
                (LengthDtype::I64, 0) => Tensor::from_array((Vec::<usize>::new(), vec![seq_len as i64]))
                    .map_err(|e| format!("failed creating i64 scalar length tensor: {e}"))?
                    .into_dyn(),
                (LengthDtype::I64, _) => Tensor::from_array(([1usize], vec![seq_len as i64]))
                    .map_err(|e| format!("failed creating i64 length tensor: {e}"))?
                    .into_dyn(),
                (LengthDtype::I32, 0) => Tensor::from_array((Vec::<usize>::new(), vec![seq_len as i32]))
                    .map_err(|e| format!("failed creating i32 scalar length tensor: {e}"))?
                    .into_dyn(),
                (LengthDtype::I32, _) => Tensor::from_array(([1usize], vec![seq_len as i32]))
                    .map_err(|e| format!("failed creating i32 length tensor: {e}"))?
                    .into_dyn(),
                (LengthDtype::F32, 0) => Tensor::from_array((Vec::<usize>::new(), vec![seq_len as f32]))
                    .map_err(|e| format!("failed creating f32 scalar length tensor: {e}"))?
                    .into_dyn(),
                (LengthDtype::F32, _) => Tensor::from_array(([1usize], vec![seq_len as f32]))
                    .map_err(|e| format!("failed creating f32 length tensor: {e}"))?
                    .into_dyn(),
            };
            feeds.push((len_spec.name.clone(), len_val));
        }

        let outputs = self
            .session
            .run(feeds)
            .map_err(|e| format!("ONNX voiceprint inference failed: {e}"))?;
        let (_, data) = outputs[0]
            .try_extract_tensor::<f32>()
            .map_err(|e| format!("failed extracting ONNX embedding output tensor: {e}"))?;
        if self.dim == 0 && !data.is_empty() {
            self.dim = data.len();
        }
        l2_normalize(data)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    struct MockEmbedder {
        vectors: Vec<Vec<f32>>,
        idx: usize,
    }

    impl EmbeddingBackend for MockEmbedder {
        fn model_id(&self) -> &str {
            "mock-wespeaker"
        }

        fn dim(&self) -> usize {
            self.vectors.first().map_or(4, Vec::len)
        }

        fn embed_window(&mut self, _speech_16k: &[f32]) -> Result<Vec<f32>, String> {
            let v = self.vectors[self.idx % self.vectors.len()].clone();
            self.idx += 1;
            l2_normalize(&v)
        }
    }

    #[test]
    fn fbank_shape_cmvn_and_finite_values() {
        let wav: Vec<f32> = (0..16_000)
            .map(|i| (2.0 * PI * 440.0 * (i as f64) / 16_000.0).sin() as f32 * 0.4)
            .collect();
        let (feats, frames) = compute_fbank_80(&wav);
        assert_eq!(frames, 98); // 1 + (16000 - 400) / 160
        assert_eq!(feats.len(), frames * 80);
        assert!(feats.iter().all(|v| v.is_finite()));
        // Mean CMVN: each mel bin column mean is ~0.0.
        for m in 0..80 {
            let col_mean: f64 = (0..frames)
                .map(|t| f64::from(feats[t * 80 + m]))
                .sum::<f64>()
                / (frames as f64);
            assert!(col_mean.abs() < 1e-4, "col {m} mean={col_mean}");
        }
    }

    #[test]
    fn subwindowing_outlier_drop_and_insufficient_speech_behavior() {
        // 1) Insufficient speech (< 1500 ms)
        let short_wav = vec![0.1_f32; 16_000]; // 1.0 s
        let mut emb = MockEmbedder {
            vectors: vec![vec![1.0, 0.0, 0.0, 0.0]],
            idx: 0,
        };
        let short_res = process_slice_waveform(
            "spk_0",
            &short_wav,
            &[SampleSpan {
                start_sample: 0,
                end_sample: short_wav.len(),
            }],
            &mut emb,
        )
        .unwrap();
        assert_eq!(short_res.status, "insufficient_speech");
        assert!(short_res.vector_f32_b64.is_none());
        assert_eq!(short_res.speech_ms, 1000);

        // 2) 24s speech -> 3 sub-windows; 1 outlier dropped, remaining 2 averaged & L2-normalized.
        let long_wav = vec![0.15_f32; 16_000 * 24];
        let mut emb_outlier = MockEmbedder {
            vectors: vec![
                vec![1.0, 0.0, 0.0, 0.0],
                vec![0.99, 0.14, 0.0, 0.0],
                vec![0.0, 0.0, 0.0, 1.0], // orthogonal outlier!
            ],
            idx: 0,
        };
        let ok_res = process_slice_waveform(
            "spk_1",
            &long_wav,
            &[SampleSpan {
                start_sample: 0,
                end_sample: long_wav.len(),
            }],
            &mut emb_outlier,
        )
        .unwrap();
        assert_eq!(ok_res.status, "ok");
        assert_eq!(ok_res.window_count, 3);
        assert_eq!(ok_res.dropped_outliers, 1);
        assert!(ok_res.quality_score > 0.8);
        let b64 = ok_res.vector_f32_b64.expect("base64 vector");
        let raw = BASE64_STANDARD.decode(b64).unwrap();
        assert_eq!(raw.len(), 16);
        let vec: Vec<f32> = raw
            .as_chunks::<4>()
            .0
            .iter()
            .map(|&c| f32::from_le_bytes(c))
            .collect();
        let norm: f32 = vec.iter().map(|v| v * v).sum::<f32>().sqrt();
        assert!((norm - 1.0).abs() < 1e-5);
        assert!(vec[0] > 0.99 && vec[3].abs() < 1e-5);
    }

    #[test]
    fn resolve_voiceprint_model_id_precedence() {
        let custom_path = std::path::PathBuf::from("/models/custom_speaker_v2.onnx");
        assert_eq!(
            resolve_voiceprint_model_id("explicit-id", Some(&custom_path), "default.onnx")
                .as_deref(),
            Some("explicit-id")
        );
        assert_eq!(
            resolve_voiceprint_model_id("   ", Some(&custom_path), "default.onnx").as_deref(),
            Some("custom_speaker_v2")
        );
        assert_eq!(
            resolve_voiceprint_model_id("", None, "cnceleb_resnet34_LM.onnx").as_deref(),
            Some("cnceleb_resnet34_LM")
        );
        assert_eq!(resolve_voiceprint_model_id(" ", None, " "), None);
    }
}
