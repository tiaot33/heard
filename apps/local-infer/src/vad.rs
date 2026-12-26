//! Pure-Rust Silero VAD ONNX runner (MIT) sharing the existing `ort` ONNX Runtime environment.
//! Supports both Silero VAD v4 (`input`, `h`, `c`, `sr`) and v5 (`input`, `state`, `sr` with
//! 64-sample context prepend) model signatures in O(1) memory over 512-sample (32 ms @ 16 kHz)
//! windows.

use std::collections::HashMap;
use std::path::Path;
use std::sync::atomic::{AtomicBool, Ordering};

use ort::session::Session;
use ort::value::{Tensor, Value, ValueType};

use crate::audio::TARGET_SAMPLE_RATE;
use crate::pipeline::{EngineError, SampleSpan, VadParams};
use crate::voiceprint::get_or_init_ort_env;

pub const SILERO_WINDOW_SAMPLES: usize = 512; // 32 ms @ 16 kHz
pub const SILERO_V5_CONTEXT_SAMPLES: usize = 64;

pub struct SileroOnnxVad {
    session: Session,
    audio_input_name: String,
    is_v5: bool,
    has_sr: bool,
    sr_rank: usize,
    context_size: usize,
    state_shape: Vec<usize>,
    h_shape: Vec<usize>,
    c_shape: Vec<usize>,
}

impl SileroOnnxVad {
    pub fn load(dylib_path: &Path, model_path: &Path, threads: i32) -> Result<Self, String> {
        let env = get_or_init_ort_env(dylib_path)?;
        let intra = if threads > 0 {
            threads as usize
        } else {
            1
        };

        let session = Session::builder(&env)
            .map_err(|e| format!("ORT VAD session builder error: {e}"))?
            .with_intra_threads(intra)
            .map_err(|e| format!("ORT VAD with_intra_threads error: {e}"))?
            .with_inter_threads(1)
            .map_err(|e| format!("ORT VAD with_inter_threads error: {e}"))?
            .commit_from_file(model_path)
            .map_err(|e| {
                format!(
                    "failed to load ONNX Silero VAD model {}: {e}",
                    model_path.display()
                )
            })?;

        let inputs = session.inputs();
        if inputs.is_empty() {
            return Err("ONNX Silero VAD model has no inputs".to_owned());
        }

        let mut shapes: HashMap<String, Vec<i64>> = HashMap::new();
        for inp in inputs {
            let dims = match inp.dtype() {
                ValueType::Tensor { shape, .. } => shape.iter().copied().collect(),
                _ => Vec::new(),
            };
            shapes.insert(inp.name().to_owned(), dims);
        }

        let is_v5 = shapes.contains_key("state");
        let has_sr = shapes.contains_key("sr");
        let sr_rank = shapes.get("sr").map_or(0, Vec::len);

        let audio_input_name = inputs
            .iter()
            .find(|inp| !matches!(inp.name(), "state" | "h" | "c" | "sr"))
            .unwrap_or(&inputs[0])
            .name()
            .to_owned();

        let last_audio_dim = shapes
            .get(&audio_input_name)
            .and_then(|dims| dims.last().copied());
        let context_size = if is_v5
            || last_audio_dim == Some((SILERO_WINDOW_SAMPLES + SILERO_V5_CONTEXT_SAMPLES) as i64)
        {
            SILERO_V5_CONTEXT_SAMPLES
        } else {
            0
        };

        let concrete_shape = |name: &str, fallback: &[usize]| -> Vec<usize> {
            match shapes.get(name) {
                Some(dims) if !dims.is_empty() => dims
                    .iter()
                    .map(|&d| usize::try_from(d).ok().filter(|&v| v > 0).unwrap_or(1))
                    .collect(),
                _ => fallback.to_vec(),
            }
        };

        let state_shape = concrete_shape("state", &[2, 1, 128]);
        let h_shape = concrete_shape("h", &[2, 1, 64]);
        let c_shape = concrete_shape("c", &[2, 1, 64]);

        tracing::info!(
            is_v5,
            context_size,
            intra_threads = intra,
            model_path = %model_path.display(),
            "loaded ONNX Silero VAD"
        );

        Ok(Self {
            session,
            audio_input_name,
            is_v5,
            has_sr,
            sr_rank,
            context_size,
            state_shape,
            h_shape,
            c_shape,
        })
    }

    pub fn detect(
        &mut self,
        pcm_16k: &[f32],
        params: &VadParams,
        cancel: &AtomicBool,
    ) -> Result<Vec<SampleSpan>, EngineError> {
        if cancel.load(Ordering::Acquire) {
            return Err(EngineError::Cancelled);
        }
        if pcm_16k.is_empty() {
            return Ok(Vec::new());
        }

        let n_frames = pcm_16k.len() / SILERO_WINDOW_SAMPLES;
        let has_tail = !pcm_16k.len().is_multiple_of(SILERO_WINDOW_SAMPLES);
        let total_frames = n_frames + usize::from(has_tail);
        if total_frames == 0 {
            return Ok(Vec::new());
        }

        let mut ctx = vec![0.0_f32; self.context_size];
        let state_elems: usize = self.state_shape.iter().product();
        let mut state = vec![0.0_f32; state_elems];
        let h_elems: usize = self.h_shape.iter().product();
        let mut h = vec![0.0_f32; h_elems];
        let c_elems: usize = self.c_shape.iter().product();
        let mut c = vec![0.0_f32; c_elems];

        let mut probs = Vec::with_capacity(total_frames);
        let mut padded_frame = [0.0_f32; SILERO_WINDOW_SAMPLES];
        let mut x_buf = vec![0.0_f32; self.context_size + SILERO_WINDOW_SAMPLES];

        for frame_idx in 0..total_frames {
            if frame_idx.is_multiple_of(32) && cancel.load(Ordering::Acquire) {
                return Err(EngineError::Cancelled);
            }
            let start = frame_idx * SILERO_WINDOW_SAMPLES;
            let frame: &[f32] = if start + SILERO_WINDOW_SAMPLES <= pcm_16k.len() {
                &pcm_16k[start..start + SILERO_WINDOW_SAMPLES]
            } else {
                padded_frame.fill(0.0);
                let rem = pcm_16k.len() - start;
                padded_frame[..rem].copy_from_slice(&pcm_16k[start..]);
                &padded_frame
            };

            if self.context_size > 0 {
                x_buf[..self.context_size].copy_from_slice(&ctx);
                x_buf[self.context_size..].copy_from_slice(frame);
                ctx.copy_from_slice(&frame[SILERO_WINDOW_SAMPLES - self.context_size..]);
            } else {
                x_buf.copy_from_slice(frame);
            }

            let x_val = Tensor::from_array(([1usize, x_buf.len()], x_buf.clone()))
                .map_err(|e| EngineError::Internal(format!("VAD input tensor error: {e}")))?
                .into_dyn();

            let mut feeds: Vec<(String, Value)> = Vec::with_capacity(4);
            feeds.push((self.audio_input_name.clone(), x_val));

            if self.has_sr {
                let sr_val: Value = if self.sr_rank >= 1 {
                    Tensor::from_array(([1usize], vec![i64::from(TARGET_SAMPLE_RATE)]))
                        .map_err(|e| EngineError::Internal(format!("VAD sr tensor error: {e}")))?
                        .into_dyn()
                } else {
                    Tensor::from_array((Vec::<usize>::new(), vec![i64::from(TARGET_SAMPLE_RATE)]))
                        .map_err(|e| EngineError::Internal(format!("VAD sr scalar error: {e}")))?
                        .into_dyn()
                };
                feeds.push(("sr".to_owned(), sr_val));
            }

            if self.is_v5 {
                let st_val = Tensor::from_array((self.state_shape.clone(), state.clone()))
                    .map_err(|e| EngineError::Internal(format!("VAD state tensor error: {e}")))?
                    .into_dyn();
                feeds.push(("state".to_owned(), st_val));
            } else {
                let h_val = Tensor::from_array((self.h_shape.clone(), h.clone()))
                    .map_err(|e| EngineError::Internal(format!("VAD h tensor error: {e}")))?
                    .into_dyn();
                let c_val = Tensor::from_array((self.c_shape.clone(), c.clone()))
                    .map_err(|e| EngineError::Internal(format!("VAD c tensor error: {e}")))?
                    .into_dyn();
                feeds.push(("h".to_owned(), h_val));
                feeds.push(("c".to_owned(), c_val));
            }

            let outputs = self
                .session
                .run(feeds)
                .map_err(|e| EngineError::Internal(format!("ONNX Silero VAD run failed: {e}")))?;

            let (_, out_data) = outputs[0]
                .try_extract_tensor::<f32>()
                .map_err(|e| EngineError::Internal(format!("VAD output extract failed: {e}")))?;
            let prob = out_data.first().copied().unwrap_or(0.0);
            probs.push(if prob.is_finite() { prob } else { 0.0 });

            if self.is_v5 {
                if outputs.len() >= 2 {
                    let (_, next_st) = outputs[1].try_extract_tensor::<f32>().map_err(|e| {
                        EngineError::Internal(format!("VAD next state extract failed: {e}"))
                    })?;
                    if next_st.len() == state.len() {
                        state.copy_from_slice(next_st);
                    }
                }
            } else if outputs.len() >= 3 {
                let (_, next_h) = outputs[1].try_extract_tensor::<f32>().map_err(|e| {
                    EngineError::Internal(format!("VAD next h extract failed: {e}"))
                })?;
                let (_, next_c) = outputs[2].try_extract_tensor::<f32>().map_err(|e| {
                    EngineError::Internal(format!("VAD next c extract failed: {e}"))
                })?;
                if next_h.len() == h.len() {
                    h.copy_from_slice(next_h);
                }
                if next_c.len() == c.len() {
                    c.copy_from_slice(next_c);
                }
            }
        }

        Ok(probs_to_sample_spans(&probs, pcm_16k.len(), params))
    }
}

/// Converts per-32ms-frame Silero VAD speech probabilities into merged sample spans using
/// hysteresis (`threshold` / `neg_threshold`), `min_speech_ms`, `min_silence_ms`, and
/// `speech_pad_ms`.
pub fn probs_to_sample_spans(
    probs: &[f32],
    total_samples: usize,
    params: &VadParams,
) -> Vec<SampleSpan> {
    if probs.is_empty() || total_samples == 0 {
        return Vec::new();
    }

    let threshold = if params.threshold.is_finite() {
        params.threshold.clamp(0.01, 0.99)
    } else {
        0.5
    };
    let neg_threshold = (threshold - 0.15).max(0.05);
    let min_speech_samples =
        ((params.min_speech_ms.max(0) as u64) * u64::from(TARGET_SAMPLE_RATE) / 1000) as usize;
    let min_silence_frames =
        (((params.min_silence_ms.max(0) as f64) / 32.0).round() as usize).max(1);
    let pad_samples =
        ((params.speech_pad_ms.max(0) as u64) * u64::from(TARGET_SAMPLE_RATE) / 1000) as usize;

    let mut raw: Vec<SampleSpan> = Vec::new();
    let mut triggered = false;
    let mut start_frame: usize = 0;
    let mut silence_run: usize = 0;

    for (i, &p) in probs.iter().enumerate() {
        let prob = f64::from(p);
        if !triggered {
            if prob >= threshold {
                triggered = true;
                start_frame = i;
                silence_run = 0;
            }
        } else if prob < neg_threshold {
            silence_run += 1;
            if silence_run >= min_silence_frames {
                let end_frame = i + 1 - silence_run;
                let s = (start_frame * SILERO_WINDOW_SAMPLES).saturating_sub(pad_samples);
                let e = (end_frame * SILERO_WINDOW_SAMPLES + pad_samples).min(total_samples);
                if e.saturating_sub(s) >= min_speech_samples && e > s {
                    raw.push(SampleSpan {
                        start_sample: s,
                        end_sample: e,
                    });
                }
                triggered = false;
                silence_run = 0;
            }
        } else {
            silence_run = 0;
        }
    }

    if triggered {
        let s = (start_frame * SILERO_WINDOW_SAMPLES).saturating_sub(pad_samples);
        let e = total_samples;
        if e.saturating_sub(s) >= min_speech_samples && e > s {
            raw.push(SampleSpan {
                start_sample: s,
                end_sample: e,
            });
        }
    }

    if raw.is_empty() {
        return raw;
    }

    let mut merged: Vec<SampleSpan> = Vec::with_capacity(raw.len());
    for sp in raw {
        if let Some(last) = merged.last_mut()
            && sp.start_sample <= last.end_sample
        {
            last.end_sample = last.end_sample.max(sp.end_sample);
        } else {
            merged.push(sp);
        }
    }
    merged
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn hysteresis_splits_and_pads_speech_spans() {
        // 10 frames silence, 20 frames speech (640 ms), 30 frames silence (960 ms), 15 frames speech (480 ms)
        let mut probs = vec![0.05_f32; 10];
        probs.extend(vec![0.85_f32; 20]);
        probs.extend(vec![0.05_f32; 30]);
        probs.extend(vec![0.80_f32; 15]);
        probs.extend(vec![0.05_f32; 10]);

        let total_samples = probs.len() * SILERO_WINDOW_SAMPLES;
        let params = VadParams {
            threshold: 0.5,
            min_speech_ms: 150,
            min_silence_ms: 500,
            speech_pad_ms: 64,
            max_speech_ms: 0,
        };
        let spans = probs_to_sample_spans(&probs, total_samples, &params);
        assert_eq!(spans.len(), 2);
        assert!(spans[0].start_sample < 10 * SILERO_WINDOW_SAMPLES);
        assert!(spans[0].end_sample > 30 * SILERO_WINDOW_SAMPLES);
        assert!(spans[1].start_sample > spans[0].end_sample);
        assert!(spans[1].end_sample <= total_samples);
    }

    #[test]
    fn filters_short_bursts_below_min_speech_ms() {
        let mut probs = vec![0.05_f32; 10];
        probs.extend(vec![0.9_f32; 2]); // 64 ms
        probs.extend(vec![0.05_f32; 30]);
        let params = VadParams {
            threshold: 0.5,
            min_speech_ms: 250,
            min_silence_ms: 300,
            speech_pad_ms: 0,
            max_speech_ms: 0,
        };
        let spans = probs_to_sample_spans(&probs, probs.len() * SILERO_WINDOW_SAMPLES, &params);
        assert!(spans.is_empty());
    }
}
