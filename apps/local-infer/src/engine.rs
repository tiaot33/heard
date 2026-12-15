use std::collections::HashMap;
use std::ffi::{CString, c_char, c_int, c_void};
use std::io::{self, BufReader, BufWriter, Read, Write};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, OnceLock, RwLock, mpsc};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use tokio::sync::oneshot;

use crate::audio::DecodedAudio;
use crate::config::{BackendPreference, Config, ModelsConfig, PipelineConfig};
use crate::download::resolve_all_assets;
use crate::ffi::{
    self, TRANSCRIBE_BACKEND_AUTO, TRANSCRIBE_ERR_ABORTED, TRANSCRIBE_ERR_INVALID_ARG,
    TRANSCRIBE_ERR_OUTPUT_REPETITION, TRANSCRIBE_ERR_OUTPUT_TRUNCATED,
    TRANSCRIBE_ERR_UNSUPPORTED_LANGUAGE, TRANSCRIBE_FEATURE_CONTEXT_PROMPT,
    TRANSCRIBE_FEATURE_VOCABULARY, TRANSCRIBE_OK, TRANSCRIBE_ROLE_ASR, TRANSCRIBE_ROLE_DIARIZE,
    TRANSCRIBE_ROLE_VAD, TranscribeLib, backend_pref_to_raw, cstr_to_string,
    transcribe_diarize_params, transcribe_diarize_session, transcribe_diarize_session_params,
    transcribe_model, transcribe_model_load_params, transcribe_run_params, transcribe_session,
    transcribe_session_params, transcribe_speaker_segment, transcribe_token, transcribe_vad_params,
    transcribe_vad_result, transcribe_vad_segment, transcribe_vad_session,
    transcribe_vad_session_params,
};
use crate::pipeline::{
    AsrChunkOutput, BackendRuntime, EngineError, PipelineMetrics, RawSpeakerTurn, ResponseFormat,
    SampleSpan, TranscriptionResponse, VadParams, run_transcription_pipeline,
};
use crate::server::ActivePermit;

#[derive(Debug, Clone)]
pub struct HealthEngineSnapshot {
    pub device: String,
    pub asr_backend: String,
    pub diarizer_backend: String,
    pub vad_backend: String,
    pub models_loaded: bool,
}

pub struct TranscribeJob {
    pub audio: DecodedAudio,
    pub format: ResponseFormat,
    pub language: Option<String>,
    pub hotwords: Vec<String>,
    pub cancel: Arc<AtomicBool>,
    pub permit: Option<ActivePermit>,
}

pub trait InferenceService: Send + Sync + 'static {
    fn health_snapshot(&self) -> HealthEngineSnapshot;

    fn transcribe(
        &self,
        job: TranscribeJob,
    ) -> oneshot::Receiver<Result<(TranscriptionResponse, PipelineMetrics), EngineError>>;

    fn signal_shutdown(&self) {}
}

pub struct TranscribeCppRuntime {
    vad_session: *mut transcribe_vad_session,
    asr_session: *mut transcribe_session,
    diar_session: *mut transcribe_diarize_session,
    vad_model: *mut transcribe_model,
    asr_model: *mut transcribe_model,
    diar_model: *mut transcribe_model,
    supports_vocab: bool,
    supports_prompt: bool,
    pub active_device: String,
    lib: TranscribeLib,
}

impl Drop for TranscribeCppRuntime {
    fn drop(&mut self) {
        unsafe {
            if !self.vad_session.is_null() {
                (self.lib.fns.transcribe_vad_session_free)(self.vad_session);
                self.vad_session = std::ptr::null_mut();
            }
            if !self.asr_session.is_null() {
                (self.lib.fns.transcribe_session_free)(self.asr_session);
                self.asr_session = std::ptr::null_mut();
            }
            if !self.diar_session.is_null() {
                (self.lib.fns.transcribe_diarize_session_free)(self.diar_session);
                self.diar_session = std::ptr::null_mut();
            }
            if !self.vad_model.is_null() {
                (self.lib.fns.transcribe_model_free)(self.vad_model);
                self.vad_model = std::ptr::null_mut();
            }
            if !self.asr_model.is_null() {
                (self.lib.fns.transcribe_model_free)(self.asr_model);
                self.asr_model = std::ptr::null_mut();
            }
            if !self.diar_model.is_null() {
                (self.lib.fns.transcribe_model_free)(self.diar_model);
                self.diar_model = std::ptr::null_mut();
            }
        }
    }
}

unsafe extern "C" fn abort_trampoline(user_data: *mut c_void) -> bool {
    if user_data.is_null() {
        return false;
    }
    let flag = unsafe { &*(user_data as *const AtomicBool) };
    flag.load(Ordering::Relaxed)
}

impl TranscribeCppRuntime {
    pub fn load(cfg: &ModelsConfig) -> Result<Self, String> {
        let t0 = Instant::now();
        let assets = resolve_all_assets(cfg).map_err(|e| e.to_string())?;
        let lib =
            TranscribeLib::load_from_path(&assets.native_lib_path).map_err(|e| e.to_string())?;

        let mut rt = Self {
            vad_session: std::ptr::null_mut(),
            asr_session: std::ptr::null_mut(),
            diar_session: std::ptr::null_mut(),
            vad_model: std::ptr::null_mut(),
            asr_model: std::ptr::null_mut(),
            diar_model: std::ptr::null_mut(),
            supports_vocab: false,
            supports_prompt: false,
            active_device: lib.detected_primary_device(cfg.backend),
            lib,
        };

        // 1. Load Silero VAD (AUTO selects CPU F32 for reference fidelity).
        rt.vad_model = load_raw_model(&rt.lib, &assets.vad_model_path, TRANSCRIBE_BACKEND_AUTO)?;
        let vad_roles = unsafe { (rt.lib.fns.transcribe_model_roles)(rt.vad_model) };
        if (vad_roles & TRANSCRIBE_ROLE_VAD) == 0 {
            return Err(format!(
                "VAD model {} does not serve TRANSCRIBE_ROLE_VAD (roles=0x{vad_roles:x})",
                assets.vad_model_path.display()
            ));
        }
        let mut vad_sp: transcribe_vad_session_params = unsafe { std::mem::zeroed() };
        unsafe { (rt.lib.fns.transcribe_vad_session_params_init)(&mut vad_sp) };
        vad_sp.n_threads = cfg.threads;
        let st = unsafe {
            (rt.lib.fns.transcribe_vad_session_init)(rt.vad_model, &vad_sp, &mut rt.vad_session)
        };
        rt.lib
            .check_status("vad_session_init", st)
            .map_err(|e| e.to_string())?;

        // 2. Load Qwen3-ASR 1.7B Q8_0 on configured hardware backend.
        let requested_backend = backend_pref_to_raw(cfg.backend);
        rt.asr_model = load_raw_model(&rt.lib, &assets.asr_model_path, requested_backend)?;
        let asr_roles = unsafe { (rt.lib.fns.transcribe_model_roles)(rt.asr_model) };
        if (asr_roles & TRANSCRIBE_ROLE_ASR) == 0 {
            return Err(format!(
                "ASR model {} does not serve TRANSCRIBE_ROLE_ASR (roles=0x{asr_roles:x})",
                assets.asr_model_path.display()
            ));
        }
        rt.supports_vocab = unsafe {
            (rt.lib.fns.transcribe_model_supports)(rt.asr_model, TRANSCRIBE_FEATURE_VOCABULARY)
        };
        rt.supports_prompt = unsafe {
            (rt.lib.fns.transcribe_model_supports)(rt.asr_model, TRANSCRIBE_FEATURE_CONTEXT_PROMPT)
        };
        let bound_backend =
            unsafe { cstr_to_string((rt.lib.fns.transcribe_model_backend)(rt.asr_model)) };
        if !bound_backend.is_empty() {
            rt.active_device = normalize_device_kind(&bound_backend);
        }

        let mut asr_sp: transcribe_session_params = unsafe { std::mem::zeroed() };
        unsafe { (rt.lib.fns.transcribe_session_params_init)(&mut asr_sp) };
        asr_sp.n_threads = cfg.threads;
        let st = unsafe {
            (rt.lib.fns.transcribe_session_init)(rt.asr_model, &asr_sp, &mut rt.asr_session)
        };
        rt.lib
            .check_status("asr_session_init", st)
            .map_err(|e| e.to_string())?;

        // 3. Load Nemotron 3 Diarization on configured hardware backend.
        rt.diar_model = load_raw_model(&rt.lib, &assets.diar_model_path, requested_backend)?;
        let diar_roles = unsafe { (rt.lib.fns.transcribe_model_roles)(rt.diar_model) };
        if (diar_roles & TRANSCRIBE_ROLE_DIARIZE) == 0 {
            return Err(format!(
                "Diarization model {} does not serve TRANSCRIBE_ROLE_DIARIZE (roles=0x{diar_roles:x})",
                assets.diar_model_path.display()
            ));
        }
        let mut diar_sp: transcribe_diarize_session_params = unsafe { std::mem::zeroed() };
        unsafe { (rt.lib.fns.transcribe_diarize_session_params_init)(&mut diar_sp) };
        diar_sp.n_threads = cfg.threads;
        let st = unsafe {
            (rt.lib.fns.transcribe_diarize_session_init)(
                rt.diar_model,
                &diar_sp,
                &mut rt.diar_session,
            )
        };
        rt.lib
            .check_status("diarize_session_init", st)
            .map_err(|e| e.to_string())?;

        tracing::info!(
            device = %rt.active_device,
            load_sec = format!("{:.3}", t0.elapsed().as_secs_f64()),
            supports_vocab = rt.supports_vocab,
            supports_prompt = rt.supports_prompt,
            "loaded 3-model transcribe.cpp pipeline (VAD + Qwen3-ASR + Nemotron-3-Diarization)"
        );
        Ok(rt)
    }

    fn execute_asr_call(
        &mut self,
        pcm: &[f32],
        n_samples: c_int,
        lang_cstr: Option<&CString>,
        hotwords: &[String],
        cancel: &AtomicBool,
    ) -> Result<u32, EngineError> {
        let mut params: transcribe_run_params = unsafe { std::mem::zeroed() };
        unsafe { (self.lib.fns.transcribe_run_params_init)(&mut params) };

        params.language = lang_cstr.map_or(std::ptr::null(), |c| c.as_ptr());

        let mut vocab_cstrs = Vec::new();
        let vocab_ptrs: Vec<*const c_char>;
        let mut prompt_cstr: Option<CString> = None;

        if !hotwords.is_empty() {
            if self.supports_vocab {
                for term in hotwords {
                    if let Ok(c) = CString::new(term.as_str()) {
                        vocab_cstrs.push(c);
                    }
                }
                vocab_ptrs = vocab_cstrs.iter().map(|c| c.as_ptr()).collect();
                if !vocab_ptrs.is_empty() {
                    params.vocabulary = vocab_ptrs.as_ptr();
                    params.n_vocabulary = vocab_ptrs.len() as i32;
                }
            } else if self.supports_prompt
                && let Ok(c) = CString::new(hotwords.join(", "))
            {
                vocab_ptrs = Vec::new();
                params.prompt = c.as_ptr();
                prompt_cstr = Some(c);
            } else {
                vocab_ptrs = Vec::new();
            }
        } else {
            vocab_ptrs = Vec::new();
        }
        let _keep_vocab_alive = &vocab_ptrs;
        let _keep_prompt_alive = prompt_cstr;

        struct VadOrAsrAbortClear<'a> {
            clear_fn:
                unsafe extern "C" fn(*mut transcribe_session, ffi::AbortCallback, *mut c_void),
            session: *mut transcribe_session,
            _marker: std::marker::PhantomData<&'a AtomicBool>,
        }
        impl Drop for VadOrAsrAbortClear<'_> {
            fn drop(&mut self) {
                unsafe { (self.clear_fn)(self.session, None, std::ptr::null_mut()) };
            }
        }

        let userdata = (cancel as *const AtomicBool).cast_mut().cast::<c_void>();
        unsafe {
            (self.lib.fns.transcribe_set_abort_callback)(
                self.asr_session,
                Some(abort_trampoline),
                userdata,
            );
        }
        let _guard = VadOrAsrAbortClear {
            clear_fn: self.lib.fns.transcribe_set_abort_callback,
            session: self.asr_session,
            _marker: std::marker::PhantomData,
        };

        let status = unsafe {
            (self.lib.fns.transcribe_run)(self.asr_session, pcm.as_ptr(), n_samples, &params)
        };
        Ok(status)
    }
}

fn normalize_device_kind(raw: &str) -> String {
    let lower = raw.trim().to_ascii_lowercase();
    if lower.starts_with("mtl") || lower.starts_with("metal") {
        "metal".to_owned()
    } else if lower.starts_with("cuda") {
        "cuda".to_owned()
    } else if lower.starts_with("vulkan") || lower.starts_with("vk") {
        "vulkan".to_owned()
    } else if lower.starts_with("rocm") || lower.starts_with("hip") {
        "rocm".to_owned()
    } else if lower.starts_with("cpu") || lower.starts_with("blas") || lower.starts_with("accel") {
        "cpu".to_owned()
    } else {
        lower
    }
}

fn load_raw_model(
    lib: &TranscribeLib,
    path: &Path,
    backend: u32,
) -> Result<*mut transcribe_model, String> {
    let path_str = path
        .to_str()
        .ok_or_else(|| format!("model path is not valid UTF-8: {}", path.display()))?;
    let c_path = CString::new(path_str)
        .map_err(|_| format!("model path contains NUL: {}", path.display()))?;

    let mut lp: transcribe_model_load_params = unsafe { std::mem::zeroed() };
    unsafe { (lib.fns.transcribe_model_load_params_init)(&mut lp) };
    lp.backend = backend;
    lp.no_mmap = false;

    let mut out: *mut transcribe_model = std::ptr::null_mut();
    let st = unsafe { (lib.fns.transcribe_model_load_file)(c_path.as_ptr(), &lp, &mut out) };
    lib.check_status("model_load_file", st)
        .map_err(|e| format!("failed to load {}: {e}", path.display()))?;
    if out.is_null() {
        return Err(format!(
            "transcribe_model_load_file returned NULL for {}",
            path.display()
        ));
    }
    Ok(out)
}

fn normalize_language_hint(raw: Option<&str>) -> Option<CString> {
    let trimmed = raw?.trim();
    if trimmed.is_empty() || trimmed.eq_ignore_ascii_case("auto") {
        return None;
    }
    let normalized = trimmed.replace('_', "-");
    CString::new(normalized).ok()
}

impl BackendRuntime for TranscribeCppRuntime {
    fn run_vad(
        &mut self,
        pcm: &[f32],
        params: &VadParams,
        cancel: &AtomicBool,
    ) -> Result<Vec<SampleSpan>, EngineError> {
        if cancel.load(Ordering::Relaxed) {
            return Err(EngineError::Cancelled);
        }
        let n_samples = i32::try_from(pcm.len())
            .map_err(|_| EngineError::Internal("PCM buffer exceeds i32::MAX samples".to_owned()))?;
        if n_samples <= 0 {
            return Ok(Vec::new());
        }

        let mut vp: transcribe_vad_params = unsafe { std::mem::zeroed() };
        unsafe { (self.lib.fns.transcribe_vad_params_init)(&mut vp) };
        vp.threshold = params.threshold;
        vp.min_speech_ms = params.min_speech_ms;
        vp.min_silence_ms = params.min_silence_ms;
        vp.speech_pad_ms = params.speech_pad_ms;
        vp.max_speech_ms = params.max_speech_ms;

        struct VadAbortClear<'a> {
            clear_fn:
                unsafe extern "C" fn(*mut transcribe_vad_session, ffi::AbortCallback, *mut c_void),
            session: *mut transcribe_vad_session,
            _marker: std::marker::PhantomData<&'a AtomicBool>,
        }
        impl Drop for VadAbortClear<'_> {
            fn drop(&mut self) {
                unsafe { (self.clear_fn)(self.session, None, std::ptr::null_mut()) };
            }
        }

        let userdata = (cancel as *const AtomicBool).cast_mut().cast::<c_void>();
        unsafe {
            (self.lib.fns.transcribe_vad_set_abort_callback)(
                self.vad_session,
                Some(abort_trampoline),
                userdata,
            );
        }
        let _guard = VadAbortClear {
            clear_fn: self.lib.fns.transcribe_vad_set_abort_callback,
            session: self.vad_session,
            _marker: std::marker::PhantomData,
        };

        let st = unsafe {
            (self.lib.fns.transcribe_vad_run)(self.vad_session, pcm.as_ptr(), n_samples, &vp)
        };
        if st == TRANSCRIBE_ERR_ABORTED || cancel.load(Ordering::Relaxed) {
            return Err(EngineError::Cancelled);
        }
        self.lib
            .check_status("vad_run", st)
            .map_err(|e| EngineError::Internal(e.to_string()))?;

        let mut res: transcribe_vad_result = unsafe { std::mem::zeroed() };
        unsafe { (self.lib.fns.transcribe_vad_result_init)(&mut res) };
        let st_res =
            unsafe { (self.lib.fns.transcribe_vad_get_result)(self.vad_session, &mut res) };
        self.lib
            .check_status("vad_get_result", st_res)
            .map_err(|e| EngineError::Internal(e.to_string()))?;

        let mut spans = Vec::with_capacity(res.n_segments.max(0) as usize);
        for i in 0..res.n_segments {
            let mut seg: transcribe_vad_segment = unsafe { std::mem::zeroed() };
            unsafe { (self.lib.fns.transcribe_vad_segment_init)(&mut seg) };
            let _ =
                unsafe { (self.lib.fns.transcribe_vad_get_segment)(self.vad_session, i, &mut seg) };
            let start = usize::try_from(seg.start_sample.max(0)).unwrap_or(0);
            let end = usize::try_from(seg.end_sample.max(0)).unwrap_or(0);
            if end > start {
                spans.push(SampleSpan {
                    start_sample: start.min(pcm.len()),
                    end_sample: end.min(pcm.len()),
                });
            }
        }
        Ok(spans)
    }

    fn run_asr(
        &mut self,
        pcm: &[f32],
        language: Option<&str>,
        hotwords: &[String],
        cancel: &AtomicBool,
    ) -> Result<AsrChunkOutput, EngineError> {
        if cancel.load(Ordering::Relaxed) {
            return Err(EngineError::Cancelled);
        }
        let n_samples = i32::try_from(pcm.len())
            .map_err(|_| EngineError::Internal("PCM slice exceeds i32::MAX samples".to_owned()))?;
        if n_samples <= 0 {
            return Ok(AsrChunkOutput {
                text: String::new(),
                confidence: None,
            });
        }

        let lang_cstr = normalize_language_hint(language);
        let mut status =
            self.execute_asr_call(pcm, n_samples, lang_cstr.as_ref(), hotwords, cancel)?;

        // Graceful hotword degradation: if unusual hotword tokens triggered INVALID_ARG, retry once without hotwords.
        if status == TRANSCRIBE_ERR_INVALID_ARG && !hotwords.is_empty() {
            tracing::warn!(
                "transcribe_run rejected hotword vocabulary with INVALID_ARG; retrying chunk without hotwords"
            );
            status = self.execute_asr_call(pcm, n_samples, lang_cstr.as_ref(), &[], cancel)?;
        }

        if status == TRANSCRIBE_ERR_ABORTED || cancel.load(Ordering::Relaxed) {
            return Err(EngineError::Cancelled);
        }
        if status == TRANSCRIBE_ERR_UNSUPPORTED_LANGUAGE {
            return Err(EngineError::UnsupportedLanguage(
                language.unwrap_or_default().to_owned(),
            ));
        }
        if status == TRANSCRIBE_ERR_OUTPUT_TRUNCATED || status == TRANSCRIBE_ERR_OUTPUT_REPETITION {
            tracing::warn!(
                code = status,
                "ASR chunk hit truncation/repetition guard; preserving cleaned partial transcript"
            );
        } else if status != TRANSCRIBE_OK {
            return Err(EngineError::Internal(
                self.lib
                    .check_status("transcribe_run", status)
                    .unwrap_err()
                    .to_string(),
            ));
        }

        let text = unsafe { cstr_to_string((self.lib.fns.transcribe_full_text)(self.asr_session)) };
        let n_tok = unsafe { (self.lib.fns.transcribe_n_tokens)(self.asr_session) };
        let mut prob_sum = 0.0_f64;
        let mut prob_count = 0usize;
        for i in 0..n_tok {
            let mut tok: transcribe_token = unsafe { std::mem::zeroed() };
            unsafe { (self.lib.fns.transcribe_token_init)(&mut tok) };
            let _ = unsafe { (self.lib.fns.transcribe_get_token)(self.asr_session, i, &mut tok) };
            if !tok.text.is_null() && tok.p.is_finite() && (0.0..=1.0).contains(&tok.p) {
                prob_sum += f64::from(tok.p);
                prob_count += 1;
            }
        }
        let confidence = (prob_count > 0).then(|| prob_sum / (prob_count as f64));

        Ok(AsrChunkOutput { text, confidence })
    }

    fn run_diarize(
        &mut self,
        pcm: &[f32],
        cancel: &AtomicBool,
    ) -> Result<Vec<RawSpeakerTurn>, EngineError> {
        if cancel.load(Ordering::Relaxed) {
            return Err(EngineError::Cancelled);
        }
        let n_samples = i32::try_from(pcm.len())
            .map_err(|_| EngineError::Internal("PCM buffer exceeds i32::MAX samples".to_owned()))?;
        if n_samples < 160 {
            return Ok(Vec::new());
        }

        let mut dp: transcribe_diarize_params = unsafe { std::mem::zeroed() };
        unsafe { (self.lib.fns.transcribe_diarize_params_init)(&mut dp) };

        struct DiarAbortClear<'a> {
            clear_fn: unsafe extern "C" fn(
                *mut transcribe_diarize_session,
                ffi::AbortCallback,
                *mut c_void,
            ),
            session: *mut transcribe_diarize_session,
            _marker: std::marker::PhantomData<&'a AtomicBool>,
        }
        impl Drop for DiarAbortClear<'_> {
            fn drop(&mut self) {
                unsafe { (self.clear_fn)(self.session, None, std::ptr::null_mut()) };
            }
        }

        let userdata = (cancel as *const AtomicBool).cast_mut().cast::<c_void>();
        unsafe {
            (self.lib.fns.transcribe_diarize_set_abort_callback)(
                self.diar_session,
                Some(abort_trampoline),
                userdata,
            );
        }
        let _guard = DiarAbortClear {
            clear_fn: self.lib.fns.transcribe_diarize_set_abort_callback,
            session: self.diar_session,
            _marker: std::marker::PhantomData,
        };

        let st = unsafe {
            (self.lib.fns.transcribe_diarize_run)(self.diar_session, pcm.as_ptr(), n_samples, &dp)
        };
        if st == TRANSCRIBE_ERR_ABORTED || cancel.load(Ordering::Relaxed) {
            return Err(EngineError::Cancelled);
        }
        self.lib
            .check_status("diarize_run", st)
            .map_err(|e| EngineError::Internal(e.to_string()))?;

        let count = unsafe { (self.lib.fns.transcribe_diarize_n_segments)(self.diar_session) };
        let mut turns = Vec::with_capacity(count.max(0) as usize);
        for i in 0..count {
            let mut raw: transcribe_speaker_segment = unsafe { std::mem::zeroed() };
            unsafe { (self.lib.fns.transcribe_speaker_segment_init)(&mut raw) };
            let _ = unsafe {
                (self.lib.fns.transcribe_diarize_get_segment)(self.diar_session, i, &mut raw)
            };
            if raw.speaker_id > 0 && raw.t1_ms > raw.t0_ms {
                turns.push(RawSpeakerTurn {
                    start_ms: raw.t0_ms,
                    end_ms: raw.t1_ms,
                    speaker_id: raw.speaker_id,
                    confidence: raw.p,
                });
            }
        }
        Ok(turns)
    }
}

const IPC_MAGIC: [u8; 4] = *b"HLIF";
const MAX_IPC_JSON_BYTES: usize = 32 * 1024 * 1024;
const MAX_IPC_SAMPLES: usize = crate::audio::MAX_AUDIO_SAMPLES; // 6 hours @ 16 kHz symmetric ceiling
const WORKER_CANCEL_GRACE: Duration = Duration::from_millis(800);

static REGISTERED_WORKER_EXE: OnceLock<PathBuf> = OnceLock::new();

/// Called at startup of `heard-local-infer` (`main.rs`) so spawning `--internal-worker` always
/// invokes the exact running binary regardless of how the binary file was renamed on disk.
pub fn register_current_exe_as_worker() {
    if let Ok(exe) = std::env::current_exe() {
        let _ = REGISTERED_WORKER_EXE.set(exe);
    }
}

#[derive(Debug, Serialize, Deserialize)]
enum WorkerWireReq {
    Init {
        models: Box<ModelsConfig>,
        pipeline: PipelineConfig,
        log_level: String,
    },
    Job {
        job_id: u64,
        format: ResponseFormat,
        language: Option<String>,
        hotwords: Vec<String>,
        duration_sec: f64,
        peak: f32,
    },
    Cancel {
        job_id: u64,
    },
    Shutdown,
}

#[derive(Debug, Serialize, Deserialize)]
enum WorkerWireResp {
    InitOk {
        active_device: String,
    },
    InitErr {
        message: String,
    },
    JobOk {
        job_id: u64,
        response: TranscriptionResponse,
        metrics: PipelineMetrics,
    },
    JobCancelled {
        job_id: u64,
    },
    JobUnsupportedLanguage {
        job_id: u64,
        language: String,
    },
    JobErr {
        job_id: u64,
        message: String,
    },
}

fn write_ipc_frame<W: Write, T: Serialize>(w: &mut W, msg: &T, pcm: &[f32]) -> io::Result<()> {
    if pcm.len() > MAX_IPC_SAMPLES {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            format!("IPC PCM payload exceeds {MAX_IPC_SAMPLES} samples"),
        ));
    }
    let json_bytes =
        serde_json::to_vec(msg).map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))?;
    let json_len = u32::try_from(json_bytes.len()).map_err(|_| {
        io::Error::new(
            io::ErrorKind::InvalidInput,
            "IPC JSON control frame exceeds u32::MAX",
        )
    })?;
    let sample_count = u32::try_from(pcm.len()).map_err(|_| {
        io::Error::new(
            io::ErrorKind::InvalidInput,
            "IPC PCM sample count exceeds u32::MAX",
        )
    })?;

    w.write_all(&IPC_MAGIC)?;
    w.write_all(&json_len.to_le_bytes())?;
    w.write_all(&sample_count.to_le_bytes())?;
    w.write_all(&json_bytes)?;
    if !pcm.is_empty() {
        // SAFETY: parent and child are the exact same binary on the same host architecture;
        // `f32` slice has `pcm.len() * 4` contiguous initialized bytes.
        let raw_pcm =
            unsafe { std::slice::from_raw_parts(pcm.as_ptr().cast::<u8>(), pcm.len() * 4) };
        w.write_all(raw_pcm)?;
    }
    w.flush()
}

fn read_ipc_frame<R: Read, T: DeserializeOwned>(r: &mut R) -> io::Result<Option<(T, Vec<f32>)>> {
    let mut magic = [0u8; 4];
    match r.read(&mut magic[..1])? {
        0 => return Ok(None),
        1 => r.read_exact(&mut magic[1..])?,
        _ => unreachable!(),
    }
    if magic != IPC_MAGIC {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            format!("corrupt worker IPC frame magic: {magic:?}"),
        ));
    }

    let mut hdr = [0u8; 8];
    r.read_exact(&mut hdr)?;
    let json_len = u32::from_le_bytes([hdr[0], hdr[1], hdr[2], hdr[3]]) as usize;
    let sample_count = u32::from_le_bytes([hdr[4], hdr[5], hdr[6], hdr[7]]) as usize;

    if json_len > MAX_IPC_JSON_BYTES {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            format!("IPC JSON payload too large: {json_len} bytes"),
        ));
    }
    if sample_count > MAX_IPC_SAMPLES {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            format!("IPC PCM payload too large: {sample_count} samples"),
        ));
    }

    let mut json_buf = vec![0u8; json_len];
    r.read_exact(&mut json_buf)?;
    let parsed: T = serde_json::from_slice(&json_buf)
        .map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))?;

    let mut pcm = Vec::new();
    if sample_count > 0 {
        pcm.resize(sample_count, 0.0_f32);
        // SAFETY: `pcm` owns `sample_count * 4` initialized writable bytes and `f32` accepts all bit patterns.
        let raw_out = unsafe {
            std::slice::from_raw_parts_mut(pcm.as_mut_ptr().cast::<u8>(), sample_count * 4)
        };
        r.read_exact(raw_out)?;
    }

    Ok(Some((parsed, pcm)))
}

struct QueuedChildJob {
    job_id: u64,
    format: ResponseFormat,
    language: Option<String>,
    hotwords: Vec<String>,
    duration_sec: f64,
    peak: f32,
    pcm: Vec<f32>,
    cancel: Arc<AtomicBool>,
}

/// Entrypoint for `heard-local-infer --internal-worker`: loads `transcribe.cpp` and all 3 GGUF
/// models in an isolated child process so terminating the child on idle returns 100% of GPU/driver,
/// Metal/CUDA shader pipeline, and `libmalloc` memory back to the OS.
pub fn run_internal_worker_stdio() -> Result<(), String> {
    #[cfg(unix)]
    let ipc_out_raw: Box<dyn Write + Send> = unsafe {
        use std::os::fd::FromRawFd;
        let dup_fd = libc::dup(libc::STDOUT_FILENO);
        if dup_fd < 0 {
            return Err(format!(
                "dup(STDOUT_FILENO) failed: {}",
                io::Error::last_os_error()
            ));
        }
        // Redirect C/C++ stdout (fd 1) to stderr (fd 2) so stray driver printf output can never
        // corrupt binary IPC frames.
        if libc::dup2(libc::STDERR_FILENO, libc::STDOUT_FILENO) < 0 {
            let err = io::Error::last_os_error();
            let _ = libc::close(dup_fd);
            return Err(format!("dup2(STDERR, STDOUT) failed: {err}"));
        }
        Box::new(std::fs::File::from_raw_fd(dup_fd))
    };
    #[cfg(not(unix))]
    let ipc_out_raw: Box<dyn Write + Send> = Box::new(io::stdout());

    let mut ipc_out = BufWriter::new(ipc_out_raw);
    let mut ipc_in = BufReader::new(io::stdin());

    let Some((first_msg, _)) =
        read_ipc_frame::<_, WorkerWireReq>(&mut ipc_in).map_err(|e| e.to_string())?
    else {
        return Ok(());
    };

    let (models_cfg, pipeline_cfg, log_level) = match first_msg {
        WorkerWireReq::Init {
            models,
            pipeline,
            log_level,
        } => (*models, pipeline, log_level),
        WorkerWireReq::Shutdown => return Ok(()),
        other => {
            return Err(format!(
                "expected WorkerWireReq::Init as first frame, got {other:?}"
            ));
        }
    };

    let filter = tracing_subscriber::EnvFilter::try_new(&log_level)
        .unwrap_or_else(|_| tracing_subscriber::EnvFilter::new("info"));
    let _ = tracing_subscriber::fmt()
        .with_env_filter(filter)
        .with_writer(io::stderr)
        .with_target(false)
        .try_init();

    let mut runtime = match TranscribeCppRuntime::load(&models_cfg) {
        Ok(rt) => rt,
        Err(message) => {
            let _ = write_ipc_frame(&mut ipc_out, &WorkerWireResp::InitErr { message }, &[]);
            return Ok(());
        }
    };

    write_ipc_frame(
        &mut ipc_out,
        &WorkerWireResp::InitOk {
            active_device: runtime.active_device.clone(),
        },
        &[],
    )
    .map_err(|e| format!("failed to send InitOk: {e}"))?;

    let cancel_map: Arc<Mutex<HashMap<u64, Arc<AtomicBool>>>> =
        Arc::new(Mutex::new(HashMap::new()));
    let cancel_map_reader = Arc::clone(&cancel_map);
    let (job_tx, job_rx) = mpsc::channel::<QueuedChildJob>();

    let reader_handle = thread::Builder::new()
        .name("worker-ipc-in".to_owned())
        .spawn(move || {
            while let Ok(Some((req, pcm))) = read_ipc_frame::<_, WorkerWireReq>(&mut ipc_in) {
                match req {
                    WorkerWireReq::Job {
                        job_id,
                        format,
                        language,
                        hotwords,
                        duration_sec,
                        peak,
                    } => {
                        let cancel = Arc::new(AtomicBool::new(false));
                        if let Ok(mut map) = cancel_map_reader.lock() {
                            map.insert(job_id, Arc::clone(&cancel));
                        }
                        if job_tx
                            .send(QueuedChildJob {
                                job_id,
                                format,
                                language,
                                hotwords,
                                duration_sec,
                                peak,
                                pcm,
                                cancel,
                            })
                            .is_err()
                        {
                            break;
                        }
                    }
                    WorkerWireReq::Cancel { job_id } => {
                        if let Ok(map) = cancel_map_reader.lock()
                            && let Some(flag) = map.get(&job_id)
                        {
                            flag.store(true, Ordering::Release);
                        }
                    }
                    WorkerWireReq::Shutdown => break,
                    WorkerWireReq::Init { .. } => {}
                }
            }
            // Parent closed pipe or requested shutdown: abort any active GPU decode immediately.
            if let Ok(map) = cancel_map_reader.lock() {
                for flag in map.values() {
                    flag.store(true, Ordering::Release);
                }
            }
        })
        .map_err(|e| format!("failed to spawn worker stdin reader: {e}"))?;

    while let Ok(job) = job_rx.recv() {
        let audio = DecodedAudio {
            samples: job.pcm,
            duration_sec: job.duration_sec,
            peak: job.peak,
            is_silent: false,
        };
        let res = run_transcription_pipeline(
            &mut runtime,
            &audio,
            &pipeline_cfg,
            job.format,
            job.language.as_deref(),
            &job.hotwords,
            &job.cancel,
        );
        if let Ok(mut map) = cancel_map.lock() {
            map.remove(&job.job_id);
        }

        let resp = match res {
            Ok((response, metrics)) => WorkerWireResp::JobOk {
                job_id: job.job_id,
                response,
                metrics,
            },
            Err(EngineError::Cancelled) => WorkerWireResp::JobCancelled { job_id: job.job_id },
            Err(EngineError::UnsupportedLanguage(language)) => {
                WorkerWireResp::JobUnsupportedLanguage {
                    job_id: job.job_id,
                    language,
                }
            }
            Err(EngineError::Internal(message)) => WorkerWireResp::JobErr {
                job_id: job.job_id,
                message,
            },
        };

        if write_ipc_frame(&mut ipc_out, &resp, &[]).is_err() {
            break;
        }
    }

    drop(runtime);
    let _ = reader_handle.join();
    Ok(())
}

fn resolve_worker_executable() -> Result<PathBuf, String> {
    if let Some(registered) = REGISTERED_WORKER_EXE.get() {
        return Ok(registered.clone());
    }
    let exe =
        std::env::current_exe().map_err(|e| format!("failed to locate current executable: {e}"))?;
    let bin_name = if cfg!(windows) {
        "heard-local-infer.exe"
    } else {
        "heard-local-infer"
    };
    if exe
        .file_name()
        .is_some_and(|n| n.to_string_lossy().eq_ignore_ascii_case(bin_name))
    {
        return Ok(exe);
    }
    // Fallback only when GpuWorkerEngine is instantiated directly inside a `cargo test` harness:
    if let Some(parent) = exe.parent() {
        let sibling = parent.join(bin_name);
        if sibling.is_file() {
            return Ok(sibling);
        }
        if let Some(grandparent) = parent.parent() {
            let up = grandparent.join(bin_name);
            if up.is_file() {
                return Ok(up);
            }
        }
    }
    Err(format!(
        "could not locate {bin_name} worker binary relative to {}",
        exe.display()
    ))
}

enum OutboundFrame {
    Job { req: WorkerWireReq, pcm: Vec<f32> },
    Control(WorkerWireReq),
}

enum WorkerSpawnError {
    Cancelled,
    Fatal(String),
}

enum WorkerRunError {
    CancelledForceKill,
    Fatal(String),
}

struct ChildWorker {
    worker_gen: u64,
    child: Child,
    writer_tx: Option<mpsc::Sender<OutboundFrame>>,
    writer_handle: Option<JoinHandle<()>>,
    reply_rx: mpsc::Receiver<io::Result<WorkerWireResp>>,
    reader_handle: Option<JoinHandle<()>>,
    active_device: String,
}

impl ChildWorker {
    fn spawn(
        worker_gen: u64,
        models: &ModelsConfig,
        pipeline: &PipelineConfig,
        log_level: &str,
        coord_tx: mpsc::Sender<WorkerCmd>,
        cancel: Option<&AtomicBool>,
        shutdown_flag: &AtomicBool,
    ) -> Result<Self, WorkerSpawnError> {
        let worker_bin = resolve_worker_executable().map_err(WorkerSpawnError::Fatal)?;
        let mut child = Command::new(&worker_bin)
            .arg("--internal-worker")
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::inherit())
            .spawn()
            .map_err(|e| {
                WorkerSpawnError::Fatal(format!(
                    "failed to spawn worker process {}: {e}",
                    worker_bin.display()
                ))
            })?;

        let child_stdin = child
            .stdin
            .take()
            .ok_or_else(|| WorkerSpawnError::Fatal("worker stdin pipe unavailable".to_owned()))?;
        let child_stdout = child
            .stdout
            .take()
            .ok_or_else(|| WorkerSpawnError::Fatal("worker stdout pipe unavailable".to_owned()))?;

        // Dedicated non-blocking pipe writer thread so even a paused/wedged child with a full pipe
        // can never block the coordinator from observing client disconnect or SIGTERM.
        let (writer_tx, writer_rx) = mpsc::channel::<OutboundFrame>();
        let writer_handle = thread::Builder::new()
            .name("worker-ipc-write".to_owned())
            .spawn(move || {
                let mut writer = BufWriter::new(child_stdin);
                while let Ok(item) = writer_rx.recv() {
                    let res = match item {
                        OutboundFrame::Job { req, pcm } => write_ipc_frame(&mut writer, &req, &pcm),
                        OutboundFrame::Control(req) => write_ipc_frame(&mut writer, &req, &[]),
                    };
                    if res.is_err() {
                        break;
                    }
                }
            })
            .map_err(|e| {
                WorkerSpawnError::Fatal(format!("failed to spawn worker stdin writer: {e}"))
            })?;

        let (reply_tx, reply_rx) = mpsc::channel::<io::Result<WorkerWireResp>>();
        let reader_handle = thread::Builder::new()
            .name("worker-ipc-out".to_owned())
            .spawn(move || {
                let mut reader = BufReader::new(child_stdout);
                loop {
                    match read_ipc_frame::<_, WorkerWireResp>(&mut reader) {
                        Ok(Some((msg, _))) => {
                            if reply_tx.send(Ok(msg)).is_err() {
                                break;
                            }
                        }
                        Ok(None) => break,
                        Err(err) => {
                            let _ = reply_tx.send(Err(err));
                            break;
                        }
                    }
                }
                // Notify coordinator immediately if the child process exits while idle so zombies
                // are reaped and `/healthz` `models_loaded` refreshes without waiting for a request.
                let _ = coord_tx.send(WorkerCmd::ChildExited { worker_gen });
            })
            .map_err(|e| {
                WorkerSpawnError::Fatal(format!("failed to spawn worker stdout reader: {e}"))
            })?;

        let mut worker = Self {
            worker_gen,
            child,
            writer_tx: Some(writer_tx),
            writer_handle: Some(writer_handle),
            reply_rx,
            reader_handle: Some(reader_handle),
            active_device: initial_device_guess(models.backend),
        };

        let init_req = WorkerWireReq::Init {
            models: Box::new(models.clone()),
            pipeline: pipeline.clone(),
            log_level: log_level.to_owned(),
        };
        if let Some(tx) = worker.writer_tx.as_ref() {
            tx.send(OutboundFrame::Control(init_req)).map_err(|_| {
                WorkerSpawnError::Fatal("failed to queue Init to worker process".to_owned())
            })?;
        }

        loop {
            if shutdown_flag.load(Ordering::Acquire)
                || cancel.is_some_and(|c| c.load(Ordering::Acquire))
            {
                worker.force_kill_and_reap();
                return Err(WorkerSpawnError::Cancelled);
            }
            match worker.reply_rx.recv_timeout(Duration::from_millis(20)) {
                Ok(Ok(WorkerWireResp::InitOk { active_device })) => {
                    worker.active_device = active_device;
                    return Ok(worker);
                }
                Ok(Ok(WorkerWireResp::InitErr { message })) => {
                    worker.terminate_and_reap();
                    return Err(WorkerSpawnError::Fatal(message));
                }
                Ok(Ok(other)) => {
                    worker.force_kill_and_reap();
                    return Err(WorkerSpawnError::Fatal(format!(
                        "unexpected worker Init reply: {other:?}"
                    )));
                }
                Ok(Err(io_err)) => {
                    worker.force_kill_and_reap();
                    return Err(WorkerSpawnError::Fatal(format!(
                        "worker IPC error during model load: {io_err}"
                    )));
                }
                Err(mpsc::RecvTimeoutError::Timeout) => continue,
                Err(mpsc::RecvTimeoutError::Disconnected) => {
                    worker.force_kill_and_reap();
                    return Err(WorkerSpawnError::Fatal(
                        "worker process exited unexpectedly during model load".to_owned(),
                    ));
                }
            }
        }
    }

    fn is_alive(&mut self) -> bool {
        matches!(self.child.try_wait(), Ok(None))
    }

    fn run_job(
        &mut self,
        job_id: u64,
        job: &mut TranscribeJob,
        shutdown_flag: &AtomicBool,
    ) -> Result<Result<(TranscriptionResponse, PipelineMetrics), EngineError>, WorkerRunError> {
        let req = WorkerWireReq::Job {
            job_id,
            format: job.format,
            language: job.language.clone(),
            hotwords: job.hotwords.clone(),
            duration_sec: job.audio.duration_sec,
            peak: job.audio.peak,
        };
        let pcm = std::mem::take(&mut job.audio.samples);
        {
            let tx = self
                .writer_tx
                .as_ref()
                .ok_or_else(|| WorkerRunError::Fatal("worker stdin closed".to_owned()))?;
            tx.send(OutboundFrame::Job { req, pcm }).map_err(|_| {
                WorkerRunError::Fatal("failed to queue audio to worker process".to_owned())
            })?;
        }

        let mut cancel_deadline: Option<Instant> = None;
        loop {
            if shutdown_flag.load(Ordering::Acquire) {
                return Err(WorkerRunError::CancelledForceKill);
            }
            if cancel_deadline.is_none() && job.cancel.load(Ordering::Acquire) {
                if let Some(tx) = self.writer_tx.as_ref() {
                    let _ = tx.send(OutboundFrame::Control(WorkerWireReq::Cancel { job_id }));
                }
                cancel_deadline = Some(Instant::now() + WORKER_CANCEL_GRACE);
            }
            if let Some(deadline) = cancel_deadline
                && Instant::now() >= deadline
            {
                return Err(WorkerRunError::CancelledForceKill);
            }

            match self.reply_rx.recv_timeout(Duration::from_millis(15)) {
                Ok(Ok(resp)) => match resp {
                    WorkerWireResp::JobOk {
                        job_id: id,
                        response,
                        metrics,
                    } if id == job_id => return Ok(Ok((response, metrics))),
                    WorkerWireResp::JobCancelled { job_id: id } if id == job_id => {
                        return Ok(Err(EngineError::Cancelled));
                    }
                    WorkerWireResp::JobUnsupportedLanguage {
                        job_id: id,
                        language,
                    } if id == job_id => {
                        return Ok(Err(EngineError::UnsupportedLanguage(language)));
                    }
                    WorkerWireResp::JobErr {
                        job_id: id,
                        message,
                    } if id == job_id => {
                        return Ok(Err(EngineError::Internal(message)));
                    }
                    _ => continue,
                },
                Ok(Err(io_err)) => {
                    return Err(WorkerRunError::Fatal(format!(
                        "worker IPC read failed: {io_err}"
                    )));
                }
                Err(mpsc::RecvTimeoutError::Timeout) => continue,
                Err(mpsc::RecvTimeoutError::Disconnected) => {
                    if cancel_deadline.is_some() || job.cancel.load(Ordering::Acquire) {
                        return Err(WorkerRunError::CancelledForceKill);
                    }
                    return Err(WorkerRunError::Fatal(
                        "inference worker process terminated unexpectedly".to_owned(),
                    ));
                }
            }
        }
    }

    fn force_kill_and_reap(&mut self) {
        self.writer_tx.take();
        let _ = self.child.kill();
        let _ = self.child.wait();
        if let Some(h) = self.writer_handle.take() {
            let _ = h.join();
        }
        if let Some(h) = self.reader_handle.take() {
            let _ = h.join();
        }
    }

    fn terminate_and_reap(&mut self) {
        if let Some(tx) = self.writer_tx.take() {
            let _ = tx.send(OutboundFrame::Control(WorkerWireReq::Shutdown));
            drop(tx);
        }
        let deadline = Instant::now() + Duration::from_millis(500);
        loop {
            match self.child.try_wait() {
                Ok(Some(_)) => break,
                Ok(None) if Instant::now() < deadline => {
                    thread::sleep(Duration::from_millis(10));
                }
                _ => {
                    let _ = self.child.kill();
                    let _ = self.child.wait();
                    break;
                }
            }
        }
        if let Some(h) = self.writer_handle.take() {
            let _ = h.join();
        }
        if let Some(h) = self.reader_handle.take() {
            let _ = h.join();
        }
    }
}

impl Drop for ChildWorker {
    fn drop(&mut self) {
        self.force_kill_and_reap();
    }
}

enum WorkerCmd {
    Preload {
        reply: std::sync::mpsc::Sender<Result<(), String>>,
    },
    Transcribe {
        job: TranscribeJob,
        reply: oneshot::Sender<Result<(TranscriptionResponse, PipelineMetrics), EngineError>>,
    },
    ChildExited {
        worker_gen: u64,
    },
    Shutdown,
}

/// Process-isolated GPU inference coordinator: the HTTP daemon itself never loads `libtranscribe`,
/// Metal, CUDA, or Vulkan. Instead, a single serialized `--internal-worker` child process is
/// spawned on demand and cleanly terminated after `idle_unload_sec` so idle RAM drops strictly back
/// to the ~7 MB HTTP baseline.
pub struct GpuWorkerEngine {
    tx: mpsc::Sender<WorkerCmd>,
    health: Arc<RwLock<HealthEngineSnapshot>>,
    shutdown_flag: Arc<AtomicBool>,
    join_handle: std::sync::Mutex<Option<JoinHandle<()>>>,
}

fn initial_device_guess(pref: BackendPreference) -> String {
    if pref != BackendPreference::Auto {
        return pref.as_str().to_owned();
    }
    if cfg!(all(target_os = "macos", target_arch = "aarch64")) {
        "metal".to_owned()
    } else {
        "auto".to_owned()
    }
}

fn is_trivially_silent(audio: &DecodedAudio) -> bool {
    audio.is_silent
        || audio.samples.is_empty()
        || !audio.duration_sec.is_finite()
        || audio.duration_sec <= 0.0
}

impl GpuWorkerEngine {
    pub fn spawn(cfg: &Config) -> Result<Arc<Self>, String> {
        let idle_unload = (cfg.server.idle_unload_sec > 0)
            .then(|| Duration::from_secs(cfg.server.idle_unload_sec));
        Self::spawn_with_idle_timeout(cfg, idle_unload)
    }

    pub fn spawn_with_idle_timeout(
        cfg: &Config,
        idle_unload: Option<Duration>,
    ) -> Result<Arc<Self>, String> {
        let models_cfg = cfg.models.clone();
        let pipeline_cfg: PipelineConfig = cfg.pipeline.clone();
        let log_level = cfg.server.log_level.clone();
        let health = Arc::new(RwLock::new(HealthEngineSnapshot {
            device: initial_device_guess(models_cfg.backend),
            asr_backend: format!("transcribe.cpp/{}", models_cfg.asr_file),
            diarizer_backend: format!("transcribe.cpp/{}", models_cfg.diar_file),
            vad_backend: format!("transcribe.cpp/{}", models_cfg.vad_file),
            models_loaded: false,
        }));

        let (tx, rx) = mpsc::channel::<WorkerCmd>();
        let coord_tx = tx.clone();
        let health_worker = Arc::clone(&health);
        let shutdown_flag = Arc::new(AtomicBool::new(false));
        let shutdown_worker = Arc::clone(&shutdown_flag);

        let handle = thread::Builder::new()
            .name("local-infer-coord".to_owned())
            .spawn(move || {
                let mut worker: Option<ChildWorker> = None;
                let mut last_used = Instant::now();
                let mut next_job_id: u64 = 1;
                let mut next_worker_gen: u64 = 1;

                let ensure_worker = |slot: &mut Option<ChildWorker>,
                                     gen_counter: &mut u64,
                                     cancel: Option<&AtomicBool>|
                 -> Result<(), WorkerSpawnError> {
                    if let Some(existing) = slot.as_mut()
                        && !existing.is_alive()
                    {
                        if let Some(mut dead) = slot.take() {
                            dead.force_kill_and_reap();
                        }
                        if let Ok(mut snap) = health_worker.write() {
                            snap.models_loaded = false;
                        }
                    }
                    if slot.is_none() {
                        let w_gen = *gen_counter;
                        *gen_counter = gen_counter.wrapping_add(1);
                        let spawned = ChildWorker::spawn(
                            w_gen,
                            &models_cfg,
                            &pipeline_cfg,
                            &log_level,
                            coord_tx.clone(),
                            cancel,
                            &shutdown_worker,
                        )?;
                        if let Ok(mut snap) = health_worker.write() {
                            snap.device = spawned.active_device.clone();
                            snap.models_loaded = true;
                        }
                        *slot = Some(spawned);
                    }
                    Ok(())
                };

                let unload_idle = |slot: &mut Option<ChildWorker>, timeout: Duration| {
                    if let Some(mut w) = slot.take() {
                        w.terminate_and_reap();
                        if let Ok(mut snap) = health_worker.write() {
                            snap.models_loaded = false;
                        }
                        tracing::info!(
                            idle_sec = format!("{:.1}", timeout.as_secs_f64()),
                            "terminated idle inference worker process to reclaim GPU/RAM memory"
                        );
                    }
                };

                loop {
                    if shutdown_worker.load(Ordering::Acquire) {
                        break;
                    }
                    let cmd = match (&worker, idle_unload) {
                        (Some(_), Some(timeout)) => {
                            if let Some(remaining) = timeout.checked_sub(last_used.elapsed()) {
                                match rx.recv_timeout(remaining) {
                                    Ok(cmd) => cmd,
                                    Err(mpsc::RecvTimeoutError::Timeout) => {
                                        unload_idle(&mut worker, timeout);
                                        continue;
                                    }
                                    Err(mpsc::RecvTimeoutError::Disconnected) => break,
                                }
                            } else {
                                unload_idle(&mut worker, timeout);
                                continue;
                            }
                        }
                        _ => match rx.recv() {
                            Ok(cmd) => cmd,
                            Err(_) => break,
                        },
                    };

                    match cmd {
                        WorkerCmd::Preload { reply } => {
                            let res = ensure_worker(&mut worker, &mut next_worker_gen, None)
                                .map_err(|e| match e {
                                    WorkerSpawnError::Cancelled => {
                                        "preload cancelled by shutdown".to_owned()
                                    }
                                    WorkerSpawnError::Fatal(msg) => msg,
                                });
                            if res.is_ok() {
                                last_used = Instant::now();
                            }
                            let _ = reply.send(res);
                        }
                        WorkerCmd::ChildExited { worker_gen } => {
                            if worker.as_ref().is_some_and(|w| w.worker_gen == worker_gen) {
                                if let Some(mut dead) = worker.take() {
                                    dead.force_kill_and_reap();
                                }
                                if let Ok(mut snap) = health_worker.write() {
                                    snap.models_loaded = false;
                                }
                                tracing::warn!(
                                    worker_gen,
                                    "idle inference worker process exited; reaped child and cleared models_loaded"
                                );
                            }
                        }
                        WorkerCmd::Transcribe { mut job, reply } => {
                            if job.cancel.load(Ordering::Acquire)
                                || shutdown_worker.load(Ordering::Acquire)
                            {
                                let _ = reply.send(Err(EngineError::Cancelled));
                                continue;
                            }
                            // Pure-zero / empty audio short-circuits in the HTTP parent without
                            // spawning a worker process or loading 2.4 GB of models.
                            if is_trivially_silent(&job.audio) {
                                let duration = if job.audio.duration_sec.is_finite()
                                    && job.audio.duration_sec > 0.0
                                {
                                    job.audio.duration_sec
                                } else {
                                    0.0
                                };
                                let _ = reply.send(Ok((
                                    TranscriptionResponse {
                                        text: String::new(),
                                        duration,
                                        segments: Vec::new(),
                                    },
                                    PipelineMetrics::default(),
                                )));
                                continue;
                            }
                            match ensure_worker(
                                &mut worker,
                                &mut next_worker_gen,
                                Some(&job.cancel),
                            ) {
                                Ok(()) => {}
                                Err(WorkerSpawnError::Cancelled) => {
                                    let _ = reply.send(Err(EngineError::Cancelled));
                                    continue;
                                }
                                Err(WorkerSpawnError::Fatal(err)) => {
                                    let _ = reply.send(Err(EngineError::Internal(err)));
                                    continue;
                                }
                            }
                            if job.cancel.load(Ordering::Acquire)
                                || shutdown_worker.load(Ordering::Acquire)
                            {
                                last_used = Instant::now();
                                let _ = reply.send(Err(EngineError::Cancelled));
                                continue;
                            }

                            let job_id = next_job_id;
                            next_job_id = next_job_id.wrapping_add(1);
                            let w = worker.as_mut().expect("worker spawned");
                            match w.run_job(job_id, &mut job, &shutdown_worker) {
                                Ok(res) => {
                                    last_used = Instant::now();
                                    let _ = reply.send(res);
                                }
                                Err(WorkerRunError::CancelledForceKill) => {
                                    if let Some(mut stuck) = worker.take() {
                                        stuck.force_kill_and_reap();
                                    }
                                    if let Ok(mut snap) = health_worker.write() {
                                        snap.models_loaded = false;
                                    }
                                    let _ = reply.send(Err(EngineError::Cancelled));
                                }
                                Err(WorkerRunError::Fatal(crash_msg)) => {
                                    tracing::error!("{crash_msg}");
                                    if let Some(mut dead) = worker.take() {
                                        dead.force_kill_and_reap();
                                    }
                                    if let Ok(mut snap) = health_worker.write() {
                                        snap.models_loaded = false;
                                    }
                                    let _ = reply.send(Err(EngineError::Internal(crash_msg)));
                                }
                            }
                        }
                        WorkerCmd::Shutdown => break,
                    }
                }

                if let Some(mut w) = worker.take() {
                    w.force_kill_and_reap();
                    if let Ok(mut snap) = health_worker.write() {
                        snap.models_loaded = false;
                    }
                }
            })
            .map_err(|e| format!("failed to spawn GPU coordinator thread: {e}"))?;

        let engine = Arc::new(Self {
            tx,
            health,
            shutdown_flag,
            join_handle: std::sync::Mutex::new(Some(handle)),
        });

        if cfg.server.preload {
            engine.preload_blocking()?;
        }

        Ok(engine)
    }

    pub fn preload_blocking(&self) -> Result<(), String> {
        let (reply_tx, reply_rx) = mpsc::channel();
        self.tx
            .send(WorkerCmd::Preload { reply: reply_tx })
            .map_err(|_| "GPU worker thread exited unexpectedly during preload".to_owned())?;
        reply_rx
            .recv()
            .map_err(|_| "GPU worker thread dropped preload response".to_owned())?
    }
}

impl Drop for GpuWorkerEngine {
    fn drop(&mut self) {
        self.shutdown_flag.store(true, Ordering::Release);
        let _ = self.tx.send(WorkerCmd::Shutdown);
        if let Ok(mut guard) = self.join_handle.lock()
            && let Some(h) = guard.take()
        {
            let _ = h.join();
        }
    }
}

impl InferenceService for GpuWorkerEngine {
    fn health_snapshot(&self) -> HealthEngineSnapshot {
        self.health
            .read()
            .map(|g| g.clone())
            .unwrap_or_else(|e| e.into_inner().clone())
    }

    fn signal_shutdown(&self) {
        self.shutdown_flag.store(true, Ordering::Release);
        let _ = self.tx.send(WorkerCmd::Shutdown);
    }

    fn transcribe(
        &self,
        job: TranscribeJob,
    ) -> oneshot::Receiver<Result<(TranscriptionResponse, PipelineMetrics), EngineError>> {
        let (tx, rx) = oneshot::channel();
        if self
            .tx
            .send(WorkerCmd::Transcribe { job, reply: tx })
            .is_err()
        {
            let (err_tx, err_rx) = oneshot::channel();
            let _ = err_tx.send(Err(EngineError::Internal(
                "GPU inference worker thread is unavailable".to_owned(),
            )));
            return err_rx;
        }
        rx
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn ipc_frame_roundtrips_control_and_raw_pcm_and_handles_clean_eof() {
        let mut pipe_buf = Vec::new();
        let req = WorkerWireReq::Job {
            job_id: 42,
            format: ResponseFormat::DiarizedJson,
            language: Some("zh".to_owned()),
            hotwords: vec!["CoreAudio".to_owned(), "Tailscale".to_owned()],
            duration_sec: 1.5,
            peak: 0.42,
        };
        let samples = vec![-0.42_f32, 0.0, 0.125, 0.42];
        write_ipc_frame(&mut pipe_buf, &req, &samples).unwrap();
        write_ipc_frame(&mut pipe_buf, &WorkerWireReq::Cancel { job_id: 42 }, &[]).unwrap();

        let mut cursor = io::Cursor::new(pipe_buf);
        let (decoded1, pcm1) = read_ipc_frame::<_, WorkerWireReq>(&mut cursor)
            .unwrap()
            .expect("frame 1");
        match decoded1 {
            WorkerWireReq::Job {
                job_id,
                format,
                language,
                hotwords,
                duration_sec,
                peak,
            } => {
                assert_eq!(job_id, 42);
                assert_eq!(format, ResponseFormat::DiarizedJson);
                assert_eq!(language.as_deref(), Some("zh"));
                assert_eq!(hotwords.len(), 2);
                assert!((duration_sec - 1.5).abs() < 1e-9);
                assert!((peak - 0.42).abs() < 1e-6);
            }
            other => panic!("unexpected frame 1: {other:?}"),
        }
        assert_eq!(pcm1, samples);

        let (decoded2, pcm2) = read_ipc_frame::<_, WorkerWireReq>(&mut cursor)
            .unwrap()
            .expect("frame 2");
        assert!(matches!(decoded2, WorkerWireReq::Cancel { job_id: 42 }));
        assert!(pcm2.is_empty());

        let eof = read_ipc_frame::<_, WorkerWireReq>(&mut cursor).unwrap();
        assert!(eof.is_none());
    }
}
