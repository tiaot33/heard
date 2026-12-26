use std::fs;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, RwLock, mpsc};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use serde::{Deserialize, Serialize};
use tokio::sync::oneshot;
use uuid::Uuid;

use crate::audio::{self, DecodedAudio, MAX_VOICEPRINT_SLICE_SAMPLES};
use crate::config::{Config, ModelsConfig, PipelineConfig};
use crate::crispasr::{
    ManagedCrispAsrServer, align_segments_with_crispasr, run_vibevoice_cli,
    write_pcm_f32_range_as_wav_16k,
};
use crate::download::{
    ensure_aligner_model_gguf, ensure_asr_model_gguf, ensure_crispasr_binary,
    ensure_onnxruntime_library, ensure_vad_onnx, ensure_voiceprint_onnx,
};
use crate::pipeline::{
    EngineError, PipelineMetrics, ResponseFormat, SampleSpan, TranscriptionResponse, VadParams,
    filter_nearfield_sample_spans, filter_segments_by_nearfield, finalize_crispasr_segments,
    join_transcript_texts,
};
use crate::server::ActivePermit;
use crate::vad::SileroOnnxVad;
use crate::voiceprint::{
    DEFAULT_VOICEPRINT_DIM, EmbeddingBackend, OnnxSpeakerEmbedder, SpeakerEmbeddingResult,
    SpeakerEmbeddingsResponse, get_or_init_ort_env, process_slice_waveform,
};

#[derive(Debug, Clone)]
pub struct HealthEngineSnapshot {
    pub device: String,
    pub asr_backend: String,
    pub diarizer_backend: String,
    pub vad_backend: String,
    pub aligner_backend: Option<String>,
    pub models_loaded: bool,
    pub voiceprint_dim: Option<usize>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct VadSegment {
    pub start_ms: i64,
    pub end_ms: i64,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct VadResponse {
    pub segments: Vec<VadSegment>,
}

pub struct TranscribeJob {
    pub audio: DecodedAudio,
    pub pcm_file: Option<PathBuf>,
    pub sample_count: usize,
    pub format: ResponseFormat,
    pub language: Option<String>,
    pub hotwords: Vec<String>,
    pub nearfield_filter: bool,
    pub cancel: Arc<AtomicBool>,
    pub permit: Option<ActivePermit>,
    pub temp_guard: Option<Box<dyn Send + Sync>>,
}

pub struct VadChunkJob {
    pub pcm_file: PathBuf,
    pub sample_count: usize,
    pub threshold: Option<f64>,
    pub cancel: Arc<AtomicBool>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SpeakerSlicePcm {
    pub speaker_label: String,
    pub pcm_file: PathBuf,
    pub sample_count: usize,
    pub is_silent: bool,
}

pub struct SpeakerEmbeddingsJob {
    pub slices: Vec<SpeakerSlicePcm>,
    pub vad_threshold: f64,
    pub cancel: Arc<AtomicBool>,
    pub permit: Option<ActivePermit>,
    pub temp_guard: Option<Box<dyn Send + Sync>>,
}

pub trait InferenceService: Send + Sync + 'static {
    fn health_snapshot(&self) -> HealthEngineSnapshot;

    fn transcribe(
        &self,
        job: TranscribeJob,
    ) -> oneshot::Receiver<Result<(TranscriptionResponse, PipelineMetrics), EngineError>>;

    fn run_vad_chunk(
        &self,
        _job: VadChunkJob,
    ) -> oneshot::Receiver<Result<Vec<SampleSpan>, EngineError>> {
        let (tx, rx) = oneshot::channel();
        let _ = tx.send(Err(EngineError::Internal(
            "VAD endpoint not supported by this inference service".to_owned(),
        )));
        rx
    }

    fn extract_speaker_embeddings(
        &self,
        _job: SpeakerEmbeddingsJob,
    ) -> oneshot::Receiver<Result<SpeakerEmbeddingsResponse, EngineError>> {
        let (tx, rx) = oneshot::channel();
        let _ = tx.send(Err(EngineError::Internal(
            "speaker-embeddings endpoint not supported by this inference service".to_owned(),
        )));
        rx
    }

    fn signal_shutdown(&self) {}
}

/// Stitches chunk-level millisecond speech spans (from overlapping chunked VAD) into sorted,
/// non-overlapping spans, merging across chunk boundaries when gap <= `min_silence_ms`.
pub fn stitch_vad_segments(mut spans_ms: Vec<(i64, i64)>, min_silence_ms: i64) -> Vec<VadSegment> {
    spans_ms.retain(|&(s, e)| s >= 0 && e > s);
    if spans_ms.is_empty() {
        return Vec::new();
    }
    spans_ms.sort_by_key(|&(s, e)| (s, e));
    let merge_gap = min_silence_ms.max(0);
    let mut out: Vec<VadSegment> = Vec::with_capacity(spans_ms.len());
    for (s, e) in spans_ms {
        if let Some(prev) = out.last_mut()
            && s <= prev.end_ms.saturating_add(merge_gap)
        {
            prev.end_ms = prev.end_ms.max(e);
        } else {
            out.push(VadSegment {
                start_ms: s,
                end_ms: e,
            });
        }
    }
    out
}

enum EngineCmd {
    Transcribe {
        job: TranscribeJob,
        reply: oneshot::Sender<Result<(TranscriptionResponse, PipelineMetrics), EngineError>>,
    },
    VadChunk {
        job: VadChunkJob,
        reply: oneshot::Sender<Result<Vec<SampleSpan>, EngineError>>,
    },
    SpeakerEmbeddings {
        job: SpeakerEmbeddingsJob,
        reply: oneshot::Sender<Result<SpeakerEmbeddingsResponse, EngineError>>,
    },
    Shutdown,
}

struct WorkerRuntimeState {
    models_cfg: ModelsConfig,
    pipeline_cfg: PipelineConfig,
    temp_dir: PathBuf,
    vad: Option<SileroOnnxVad>,
    voiceprint: Option<OnnxSpeakerEmbedder>,
    managed_server: Option<ManagedCrispAsrServer>,
    // Held for the lifetime of the engine worker thread so ONNX sessions can unload/reload
    // across `idle_unload_sec` without recreating `OrtEnv` (ORT allows only one env per process),
    // and dropped cleanly AFTER `vad`/`voiceprint` when the worker exits on `SIGTERM` (preventing
    // macOS ORT static-destructor `SIGABRT`).
    ort_env: Option<Arc<ort::environment::Environment>>,
}

impl WorkerRuntimeState {
    fn new(cfg: &Config, temp_dir: PathBuf) -> Self {
        Self {
            models_cfg: cfg.models.clone(),
            pipeline_cfg: cfg.pipeline.clone(),
            temp_dir,
            vad: None,
            voiceprint: None,
            managed_server: None,
            ort_env: None,
        }
    }

    fn has_resident_resources(&self) -> bool {
        self.managed_server.is_some() || self.vad.is_some() || self.voiceprint.is_some()
    }

    fn unload_idle(&mut self) -> bool {
        let had = self.has_resident_resources();
        if let Some(mut srv) = self.managed_server.take() {
            tracing::info!("idle_unload_sec expired; killing managed crispasr --server subprocess to release memory");
            srv.kill_and_reap();
        }
        self.vad = None;
        self.voiceprint = None;
        had
    }

    fn ensure_vad_loaded(&mut self, cancel: &AtomicBool) -> Result<&mut SileroOnnxVad, EngineError> {
        if self.vad.is_none() {
            let dylib = ensure_onnxruntime_library(&self.models_cfg)
                .map_err(|e| EngineError::Internal(e.to_string()))?;
            if self.ort_env.is_none() {
                let env = get_or_init_ort_env(&dylib).map_err(EngineError::Internal)?;
                self.ort_env = Some(env);
            }
            let model_path = ensure_vad_onnx(&self.models_cfg, Some(cancel)).map_err(|e| {
                if cancel.load(Ordering::Acquire) {
                    EngineError::Cancelled
                } else {
                    EngineError::Internal(e.to_string())
                }
            })?;
            let vad = SileroOnnxVad::load(&dylib, &model_path, self.models_cfg.threads)
                .map_err(EngineError::Internal)?;
            self.vad = Some(vad);
        }
        Ok(self.vad.as_mut().expect("vad loaded"))
    }

    fn ensure_voiceprint_loaded(
        &mut self,
        cancel: &AtomicBool,
    ) -> Result<&mut OnnxSpeakerEmbedder, EngineError> {
        if self.voiceprint.is_none() {
            let dylib = ensure_onnxruntime_library(&self.models_cfg)
                .map_err(|e| EngineError::Internal(e.to_string()))?;
            if self.ort_env.is_none() {
                let env = get_or_init_ort_env(&dylib).map_err(EngineError::Internal)?;
                self.ort_env = Some(env);
            }
            let model_path =
                ensure_voiceprint_onnx(&self.models_cfg, Some(cancel)).map_err(|e| {
                    if cancel.load(Ordering::Acquire) {
                        EngineError::Cancelled
                    } else {
                        EngineError::Internal(e.to_string())
                    }
                })?;
            let embedder = OnnxSpeakerEmbedder::load(
                &dylib,
                &model_path,
                &self.models_cfg.voiceprint_model_id,
                self.models_cfg.threads,
            )
            .map_err(EngineError::Internal)?;
            self.voiceprint = Some(embedder);
        }
        Ok(self.voiceprint.as_mut().expect("voiceprint loaded"))
    }

    fn run_vad_on_pcm(
        &mut self,
        pcm: &[f32],
        threshold: Option<f64>,
        cancel: &AtomicBool,
    ) -> Result<Vec<SampleSpan>, EngineError> {
        let mut params = VadParams {
            threshold: threshold.unwrap_or(self.pipeline_cfg.vad_threshold),
            min_speech_ms: self.pipeline_cfg.vad_min_speech_ms,
            min_silence_ms: self.pipeline_cfg.vad_min_silence_ms,
            speech_pad_ms: self.pipeline_cfg.vad_speech_pad_ms,
            max_speech_ms: 0,
        };
        if !params.threshold.is_finite() || params.threshold <= 0.0 || params.threshold >= 1.0 {
            params.threshold = self.pipeline_cfg.vad_threshold;
        }
        let vad = self.ensure_vad_loaded(cancel)?;
        vad.detect(pcm, &params, cancel)
    }

    fn handle_vad_chunk(&mut self, job: VadChunkJob) -> Result<Vec<SampleSpan>, EngineError> {
        if job.cancel.load(Ordering::Acquire) {
            return Err(EngineError::Cancelled);
        }
        let pcm = audio::read_pcm_f32_file(&job.pcm_file, Some(job.sample_count))
            .map_err(|e| EngineError::Internal(format!("failed reading VAD chunk PCM: {e}")))?;
        self.run_vad_on_pcm(&pcm, job.threshold, &job.cancel)
    }

    fn handle_speaker_embeddings(
        &mut self,
        job: SpeakerEmbeddingsJob,
    ) -> Result<SpeakerEmbeddingsResponse, EngineError> {
        let _permit = job.permit;
        let _temp_guard = job.temp_guard;
        if job.cancel.load(Ordering::Acquire) {
            return Err(EngineError::Cancelled);
        }

        self.ensure_vad_loaded(&job.cancel)?;
        self.ensure_voiceprint_loaded(&job.cancel)?;

        let mut results: Vec<SpeakerEmbeddingResult> = Vec::with_capacity(job.slices.len());
        for slice in &job.slices {
            if job.cancel.load(Ordering::Acquire) {
                return Err(EngineError::Cancelled);
            }
            if slice.is_silent || slice.sample_count == 0 {
                results.push(SpeakerEmbeddingResult {
                    speaker_label: slice.speaker_label.clone(),
                    status: "insufficient_speech".to_owned(),
                    vector_f32_b64: None,
                    speech_ms: 0,
                    window_count: 0,
                    dropped_outliers: 0,
                    quality_score: 0.0,
                });
                continue;
            }
            let pcm = audio::read_pcm_f32_file_bounded(
                &slice.pcm_file,
                Some(slice.sample_count),
                MAX_VOICEPRINT_SLICE_SAMPLES,
            )
            .map_err(|e| EngineError::Internal(format!("failed reading slice PCM: {e}")))?;
            let spans = self.run_vad_on_pcm(&pcm, Some(job.vad_threshold), &job.cancel)?;
            let embedder = self.voiceprint.as_mut().expect("voiceprint loaded");
            let res = process_slice_waveform(&slice.speaker_label, &pcm, &spans, embedder)
                .map_err(EngineError::Internal)?;
            results.push(res);
        }

        let embedder = self.voiceprint.as_ref().expect("voiceprint loaded");
        Ok(SpeakerEmbeddingsResponse {
            model_id: embedder.model_id().to_owned(),
            dim: embedder.dim(),
            results,
        })
    }

    fn handle_transcribe(
        &mut self,
        job: TranscribeJob,
        shutdown: &AtomicBool,
    ) -> Result<(TranscriptionResponse, PipelineMetrics), EngineError> {
        let _permit = job.permit;
        let _temp_guard = job.temp_guard;
        if job.cancel.load(Ordering::Acquire) || shutdown.load(Ordering::Acquire) {
            return Err(EngineError::Cancelled);
        }

        let duration = if job.audio.duration_sec.is_finite() && job.audio.duration_sec > 0.0 {
            job.audio.duration_sec
        } else {
            0.0
        };
        let mut metrics = PipelineMetrics::default();

        if job.audio.is_silent || job.sample_count == 0 || duration <= 0.0 {
            return Ok((
                TranscriptionResponse {
                    text: String::new(),
                    duration,
                    segments: Vec::new(),
                },
                metrics,
            ));
        }

        let Some(pcm_file) = job.pcm_file.as_deref() else {
            return Ok((
                TranscriptionResponse {
                    text: String::new(),
                    duration,
                    segments: Vec::new(),
                },
                metrics,
            ));
        };

        // Optional dual-threshold near-field anchor check (57da6ad) without audio splicing (#64).
        let kept_nearfield_spans = if job.nearfield_filter {
            let t_vad = Instant::now();
            let pcm = audio::read_pcm_f32_file(pcm_file, Some(job.sample_count))
                .map_err(|e| EngineError::Internal(format!("failed reading PCM for nearfield VAD: {e}")))?;
            let raw_spans = self.run_vad_on_pcm(&pcm, None, &job.cancel)?;
            metrics.vad_ms = t_vad.elapsed().as_secs_f64() * 1000.0;
            let (kept, _) = filter_nearfield_sample_spans(&raw_spans, &pcm, &self.pipeline_cfg);
            if kept.is_empty() {
                return Ok((
                    TranscriptionResponse {
                        text: String::new(),
                        duration,
                        segments: Vec::new(),
                    },
                    metrics,
                ));
            }
            Some(kept)
        } else {
            None
        };

        // Resolve CrispASR binary & ASR model GGUF.
        let crispasr_bin = ensure_crispasr_binary(&self.models_cfg, Some(&job.cancel))
            .map_err(|e| map_download_err(e, &job.cancel))?;
        let model_path = ensure_asr_model_gguf(&self.models_cfg, Some(&job.cancel))
            .map_err(|e| map_download_err(e, &job.cancel))?;

        let work_dir = self
            .temp_dir
            .join(format!("crispasr-job-{}", Uuid::new_v4().simple()));
        fs::create_dir_all(&work_dir)
            .map_err(|e| EngineError::Internal(format!("failed creating job work dir: {e}")))?;
        struct DirCleanup(PathBuf);
        impl Drop for DirCleanup {
            fn drop(&mut self) {
                let _ = fs::remove_dir_all(&self.0);
            }
        }
        let _dir_cleanup = DirCleanup(work_dir.clone());

        let wav_path = work_dir.join("input.wav");
        write_pcm_f32_range_as_wav_16k(pcm_file, 0, job.sample_count, &wav_path)?;

        let t_asr = Instant::now();
        let raw_segments = if self.models_cfg.is_vibevoice_backend() {
            // VibeVoice ALWAYS runs via CLI subprocess (24 kHz native decode, zero 16k->24k bug).
            run_vibevoice_cli(
                &crispasr_bin,
                &self.models_cfg.backend,
                &model_path,
                &wav_path,
                &work_dir,
                &job.hotwords,
                self.models_cfg.threads,
                &job.cancel,
                shutdown,
            )?
        } else {
            // 16 kHz backends run via managed `crispasr --server` subprocess with idle kill.
            let need_respawn = match self.managed_server.as_mut() {
                Some(srv) => {
                    !srv.is_alive()
                        || !srv.matches(
                            &self.models_cfg.backend,
                            &model_path,
                            self.models_cfg.diarize_method,
                        )
                }
                None => true,
            };
            if need_respawn {
                if let Some(mut old) = self.managed_server.take() {
                    old.kill_and_reap();
                }
                let srv = ManagedCrispAsrServer::spawn(
                    &crispasr_bin,
                    &self.models_cfg.backend,
                    &model_path,
                    self.models_cfg.diarize_method,
                    self.models_cfg.threads,
                    &job.cancel,
                    shutdown,
                )?;
                self.managed_server = Some(srv);
            }
            let srv = self.managed_server.as_mut().expect("server spawned");
            let res = srv.transcribe(
                &wav_path,
                job.format,
                job.language.as_deref(),
                &job.hotwords,
                &job.cancel,
                shutdown,
            );
            if res.is_err() && !srv.is_alive() {
                self.managed_server = None;
            }
            res?
        };
        metrics.asr_ms = t_asr.elapsed().as_secs_f64() * 1000.0;

        let mut response = finalize_crispasr_segments(raw_segments, duration, job.format);

        if let Some(kept_spans) = kept_nearfield_spans {
            response.segments = filter_segments_by_nearfield(response.segments, &kept_spans);
            response.text = join_transcript_texts(&response.segments);
        }

        // Optional word-level alignment via `crispasr --align-only` on clean non-placeholder
        // segments, with lossless fallback to segment-level timestamps on error / RC=10.
        if !response.segments.is_empty() {
            match ensure_aligner_model_gguf(&self.models_cfg, Some(&job.cancel)) {
                Ok(Some(aligner_path)) => {
                    let t_align = Instant::now();
                    match align_segments_with_crispasr(
                        &crispasr_bin,
                        &aligner_path,
                        pcm_file,
                        job.sample_count,
                        duration,
                        &work_dir,
                        self.models_cfg.threads,
                        &mut response.segments,
                        &job.cancel,
                        shutdown,
                    ) {
                        Ok((aligned, fallbacks)) => {
                            metrics.align_ms = t_align.elapsed().as_secs_f64() * 1000.0;
                            metrics.aligned_segments = aligned;
                            metrics.fallback_segments = fallbacks;
                        }
                        Err(EngineError::Cancelled) => return Err(EngineError::Cancelled),
                        Err(err) => {
                            metrics.align_ms = t_align.elapsed().as_secs_f64() * 1000.0;
                            metrics.fallback_segments = response.segments.len();
                            tracing::warn!(
                                "word-level alignment failed ({err}); returning transcription losslessly with segment-level timestamps"
                            );
                        }
                    }
                }
                Ok(None) => {}
                Err(err) => {
                    if job.cancel.load(Ordering::Acquire) {
                        return Err(EngineError::Cancelled);
                    }
                    tracing::warn!(
                        "aligner model unavailable ({err}); continuing losslessly with segment-level timestamps"
                    );
                }
            }
        }

        Ok((response, metrics))
    }
}

fn map_download_err(err: crate::download::DownloadError, cancel: &AtomicBool) -> EngineError {
    if cancel.load(Ordering::Acquire)
        || matches!(err, crate::download::DownloadError::Cancelled { .. })
    {
        EngineError::Cancelled
    } else {
        EngineError::Internal(err.to_string())
    }
}

fn host_device_label() -> String {
    if cfg!(all(target_os = "macos", target_arch = "aarch64")) {
        "metal".to_owned()
    } else if cfg!(target_os = "linux") && Path::new("/dev/nvidiactl").exists() {
        "cuda".to_owned()
    } else {
        "cpu".to_owned()
    }
}

pub struct CrispAsrEngine {
    tx: Mutex<Option<mpsc::Sender<EngineCmd>>>,
    health: Arc<RwLock<HealthEngineSnapshot>>,
    shutdown_flag: Arc<AtomicBool>,
    worker_handle: Mutex<Option<JoinHandle<()>>>,
}

impl CrispAsrEngine {
    pub fn spawn_with_temp_dir(cfg: &Config, temp_dir: PathBuf) -> Result<Arc<Self>, String> {
        let initial_health = HealthEngineSnapshot {
            device: host_device_label(),
            asr_backend: cfg.models.asr_model_label(),
            diarizer_backend: cfg.models.diarizer_label(),
            vad_backend: cfg.models.vad_label(),
            aligner_backend: cfg.models.aligner_label(),
            models_loaded: false,
            voiceprint_dim: Some(DEFAULT_VOICEPRINT_DIM),
        };

        let health = Arc::new(RwLock::new(initial_health));
        let shutdown_flag = Arc::new(AtomicBool::new(false));
        let (tx, rx) = mpsc::channel::<EngineCmd>();

        let cfg_clone = cfg.clone();
        let health_worker = Arc::clone(&health);
        let shutdown_worker = Arc::clone(&shutdown_flag);
        let idle_unload_sec = cfg.server.idle_unload_sec;
        let preload = cfg.server.preload;

        let (ready_tx, ready_rx) = mpsc::channel::<Result<(), String>>();

        let handle = thread::Builder::new()
            .name("crispasr-engine".to_owned())
            .spawn(move || {
                let mut state = WorkerRuntimeState::new(&cfg_clone, temp_dir);

                if preload {
                    let preload_res = (|| -> Result<(), String> {
                        let bin = ensure_crispasr_binary(&state.models_cfg, None)
                            .map_err(|e| e.to_string())?;
                        let model = ensure_asr_model_gguf(&state.models_cfg, None)
                            .map_err(|e| e.to_string())?;
                        let _ = ensure_aligner_model_gguf(&state.models_cfg, None);
                        if !state.models_cfg.is_vibevoice_backend() {
                            let cancel = AtomicBool::new(false);
                            let srv = ManagedCrispAsrServer::spawn(
                                &bin,
                                &state.models_cfg.backend,
                                &model,
                                state.models_cfg.diarize_method,
                                state.models_cfg.threads,
                                &cancel,
                                &shutdown_worker,
                            )
                            .map_err(|e| e.to_string())?;
                            state.managed_server = Some(srv);
                        }
                        Ok(())
                    })();
                    update_health_loaded(&health_worker, state.has_resident_resources(), None);
                    if let Err(err) = preload_res {
                        let _ = ready_tx.send(Err(err));
                        return;
                    }
                }
                let _ = ready_tx.send(Ok(()));

                let mut last_activity = Instant::now();
                let poll = Duration::from_millis(250);

                loop {
                    if shutdown_worker.load(Ordering::Acquire) {
                        state.unload_idle();
                        update_health_loaded(&health_worker, false, None);
                        break;
                    }

                    match rx.recv_timeout(poll) {
                        Ok(EngineCmd::Shutdown) | Err(mpsc::RecvTimeoutError::Disconnected) => {
                            state.unload_idle();
                            update_health_loaded(&health_worker, false, None);
                            break;
                        }
                        Ok(EngineCmd::Transcribe { job, reply }) => {
                            let res = state.handle_transcribe(job, &shutdown_worker);
                            last_activity = Instant::now();
                            update_health_loaded(
                                &health_worker,
                                state.has_resident_resources(),
                                None,
                            );
                            let _ = reply.send(res);
                        }
                        Ok(EngineCmd::VadChunk { job, reply }) => {
                            let res = state.handle_vad_chunk(job);
                            last_activity = Instant::now();
                            update_health_loaded(
                                &health_worker,
                                state.has_resident_resources(),
                                None,
                            );
                            let _ = reply.send(res);
                        }
                        Ok(EngineCmd::SpeakerEmbeddings { job, reply }) => {
                            let res = state.handle_speaker_embeddings(job);
                            last_activity = Instant::now();
                            let dim = state.voiceprint.as_ref().map(|v| v.dim());
                            update_health_loaded(
                                &health_worker,
                                state.has_resident_resources(),
                                dim,
                            );
                            let _ = reply.send(res);
                        }
                        Err(mpsc::RecvTimeoutError::Timeout) => {
                            if idle_unload_sec > 0
                                && state.has_resident_resources()
                                && last_activity.elapsed() >= Duration::from_secs(idle_unload_sec)
                            {
                                state.unload_idle();
                                update_health_loaded(&health_worker, false, None);
                            }
                        }
                    }
                }
            })
            .map_err(|e| format!("failed to spawn crisp-asr engine thread: {e}"))?;

        ready_rx
            .recv()
            .map_err(|_| "crisp-asr engine thread exited before startup".to_owned())??;

        Ok(Arc::new(Self {
            tx: Mutex::new(Some(tx)),
            health,
            shutdown_flag,
            worker_handle: Mutex::new(Some(handle)),
        }))
    }
}

fn update_health_loaded(
    health: &RwLock<HealthEngineSnapshot>,
    models_loaded: bool,
    voiceprint_dim: Option<usize>,
) {
    if let Ok(mut g) = health.write() {
        g.models_loaded = models_loaded;
        if let Some(dim) = voiceprint_dim.filter(|&d| d > 0) {
            g.voiceprint_dim = Some(dim);
        }
    }
}

impl Drop for CrispAsrEngine {
    fn drop(&mut self) {
        self.signal_shutdown();
        if let Ok(mut g) = self.tx.lock() {
            g.take();
        }
        if let Ok(mut h) = self.worker_handle.lock()
            && let Some(join) = h.take()
        {
            let _ = join.join();
        }
    }
}

impl InferenceService for CrispAsrEngine {
    fn health_snapshot(&self) -> HealthEngineSnapshot {
        self.health
            .read()
            .map(|g| g.clone())
            .unwrap_or(HealthEngineSnapshot {
                device: host_device_label(),
                asr_backend: "crispasr".to_owned(),
                diarizer_backend: "crispasr/native".to_owned(),
                vad_backend: "onnx/silero_vad.onnx".to_owned(),
                aligner_backend: None,
                models_loaded: false,
                voiceprint_dim: Some(DEFAULT_VOICEPRINT_DIM),
            })
    }

    fn transcribe(
        &self,
        job: TranscribeJob,
    ) -> oneshot::Receiver<Result<(TranscriptionResponse, PipelineMetrics), EngineError>> {
        let (reply, rx) = oneshot::channel();
        let sent = self
            .tx
            .lock()
            .ok()
            .and_then(|g| g.as_ref().cloned())
            .is_some_and(|tx| tx.send(EngineCmd::Transcribe { job, reply }).is_ok());
        if !sent {
            let (err_tx, err_rx) = oneshot::channel();
            let _ = err_tx.send(Err(EngineError::Internal(
                "crispasr engine worker is shut down".to_owned(),
            )));
            return err_rx;
        }
        rx
    }

    fn run_vad_chunk(
        &self,
        job: VadChunkJob,
    ) -> oneshot::Receiver<Result<Vec<SampleSpan>, EngineError>> {
        let (reply, rx) = oneshot::channel();
        let sent = self
            .tx
            .lock()
            .ok()
            .and_then(|g| g.as_ref().cloned())
            .is_some_and(|tx| tx.send(EngineCmd::VadChunk { job, reply }).is_ok());
        if !sent {
            let (err_tx, err_rx) = oneshot::channel();
            let _ = err_tx.send(Err(EngineError::Internal(
                "crispasr engine worker is shut down".to_owned(),
            )));
            return err_rx;
        }
        rx
    }

    fn extract_speaker_embeddings(
        &self,
        job: SpeakerEmbeddingsJob,
    ) -> oneshot::Receiver<Result<SpeakerEmbeddingsResponse, EngineError>> {
        let (reply, rx) = oneshot::channel();
        let sent = self
            .tx
            .lock()
            .ok()
            .and_then(|g| g.as_ref().cloned())
            .is_some_and(|tx| tx.send(EngineCmd::SpeakerEmbeddings { job, reply }).is_ok());
        if !sent {
            let (err_tx, err_rx) = oneshot::channel();
            let _ = err_tx.send(Err(EngineError::Internal(
                "crispasr engine worker is shut down".to_owned(),
            )));
            return err_rx;
        }
        rx
    }

    fn signal_shutdown(&self) {
        self.shutdown_flag.store(true, Ordering::Release);
        if let Ok(g) = self.tx.lock()
            && let Some(tx) = g.as_ref()
        {
            let _ = tx.send(EngineCmd::Shutdown);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn stitches_overlapping_vad_segments_across_chunks() {
        let stitched = stitch_vad_segments(
            vec![(100, 1200), (1100, 2400), (2700, 3100), (5000, 6200)],
            400,
        );
        assert_eq!(
            stitched,
            vec![
                VadSegment {
                    start_ms: 100,
                    end_ms: 3100
                },
                VadSegment {
                    start_ms: 5000,
                    end_ms: 6200
                },
            ]
        );
    }
}
