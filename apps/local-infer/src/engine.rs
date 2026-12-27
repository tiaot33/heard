use std::fs;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, RwLock, mpsc};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use tokio::sync::oneshot;
use uuid::Uuid;

use crate::audio::{
    self, DecodedAudio, TARGET_SAMPLE_RATE, VIBEVOICE_SAMPLE_RATE,
};
use crate::config::{Config, ModelsConfig};
use crate::crispasr::{
    ManagedCrispAsrServer, align_segments_with_crispasr, run_vibevoice_cli,
    write_pcm_f32_range_as_wav, write_pcm_f32_range_as_wav_16k,
};
use crate::download::{ensure_aligner_model_gguf, ensure_asr_model_gguf, ensure_crispasr_binary};
use crate::pipeline::{
    EngineError, PipelineMetrics, ResponseFormat, TranscriptionResponse, finalize_crispasr_segments,
};
use crate::server::ActivePermit;

#[derive(Debug, Clone)]
pub struct HealthEngineSnapshot {
    pub device: String,
    pub asr_backend: String,
    pub diarizer_backend: String,
    pub aligner_backend: Option<String>,
    pub models_loaded: bool,
}

pub struct TranscribeJob {
    pub audio: DecodedAudio,
    pub pcm_file: Option<PathBuf>,
    pub sample_rate: u32,
    pub sample_count: usize,
    pub format: ResponseFormat,
    pub language: Option<String>,
    pub hotwords: Vec<String>,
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

    fn signal_shutdown(&self) {}
}

enum EngineCmd {
    Transcribe {
        job: TranscribeJob,
        reply: oneshot::Sender<Result<(TranscriptionResponse, PipelineMetrics), EngineError>>,
    },
    Shutdown,
}

struct WorkerRuntimeState {
    models_cfg: ModelsConfig,
    temp_dir: PathBuf,
    managed_server: Option<ManagedCrispAsrServer>,
}

impl WorkerRuntimeState {
    fn new(cfg: &Config, temp_dir: PathBuf) -> Self {
        Self {
            models_cfg: cfg.models.clone(),
            temp_dir,
            managed_server: None,
        }
    }

    fn has_resident_resources(&self) -> bool {
        self.managed_server.is_some()
    }

    fn unload_idle(&mut self) -> bool {
        let had = self.has_resident_resources();
        if let Some(mut srv) = self.managed_server.take() {
            tracing::info!(
                "idle_unload_sec expired; killing managed crispasr --server subprocess to release memory"
            );
            srv.kill_and_reap();
        }
        had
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
        let t_asr = Instant::now();
        let raw_segments = if self.models_cfg.is_vibevoice_backend() {
            // VibeVoice ALWAYS receives a 24 kHz native WAV via CLI subprocess (zero 16k->24k resampling).
            let vv_rate = if job.sample_rate > 0 {
                job.sample_rate
            } else {
                VIBEVOICE_SAMPLE_RATE
            };
            write_pcm_f32_range_as_wav(pcm_file, 0, job.sample_count, vv_rate, &wav_path)?;
            run_vibevoice_cli(
                &crispasr_bin,
                &self.models_cfg.backend,
                &model_path,
                &wav_path,
                duration,
                &work_dir,
                &job.hotwords,
                self.models_cfg.threads,
                &job.cancel,
                shutdown,
            )?
        } else {
            write_pcm_f32_range_as_wav_16k(pcm_file, 0, job.sample_count, &wav_path)?;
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

        // Optional word-level alignment via `crispasr --align-only` on clean non-placeholder
        // segments, with lossless fallback to segment-level timestamps on error / RC=10.
        // Qwen3-ForcedAligner always requires 16 kHz PCM; when VibeVoice ran at native 24 kHz,
        // downsample to a temporary 16 kHz PCM file on demand inside `work_dir`.
        if !response.segments.is_empty() {
            match ensure_aligner_model_gguf(&self.models_cfg, Some(&job.cancel)) {
                Ok(Some(aligner_path)) => {
                    let t_align = Instant::now();
                    let align_pcm_res: Result<(PathBuf, usize), EngineError> =
                        if job.sample_rate == TARGET_SAMPLE_RATE {
                            Ok((pcm_file.to_path_buf(), job.sample_count))
                        } else if job.sample_rate == VIBEVOICE_SAMPLE_RATE {
                            let align_16k = work_dir.join("align_16k.f32");
                            match audio::resample_pcm_f32_file_24k_to_16k(
                                pcm_file,
                                job.sample_count,
                                &align_16k,
                                &job.cancel,
                                shutdown,
                            ) {
                                Ok(n16) => Ok((align_16k, n16)),
                                Err(audio::AudioError::Cancelled) => Err(EngineError::Cancelled),
                                Err(err) => Err(EngineError::Internal(format!(
                                    "failed downsampling 24 kHz PCM to 16 kHz for aligner: {err}"
                                ))),
                            }
                        } else {
                            Err(EngineError::Internal(format!(
                                "unsupported sample rate {} Hz for 16 kHz aligner",
                                job.sample_rate
                            )))
                        };

                    match align_pcm_res {
                        Ok((align_pcm_path, align_samples)) => {
                            match align_segments_with_crispasr(
                                &crispasr_bin,
                                &aligner_path,
                                &align_pcm_path,
                                align_samples,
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
                        Err(EngineError::Cancelled) => return Err(EngineError::Cancelled),
                        Err(err) => {
                            metrics.align_ms = t_align.elapsed().as_secs_f64() * 1000.0;
                            metrics.fallback_segments = response.segments.len();
                            tracing::warn!(
                                "word-level alignment prep failed ({err}); returning transcription losslessly with segment-level timestamps"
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
            aligner_backend: cfg.models.aligner_label(),
            models_loaded: false,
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
                    update_health_loaded(&health_worker, state.has_resident_resources());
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
                        update_health_loaded(&health_worker, false);
                        break;
                    }

                    match rx.recv_timeout(poll) {
                        Ok(EngineCmd::Shutdown) | Err(mpsc::RecvTimeoutError::Disconnected) => {
                            state.unload_idle();
                            update_health_loaded(&health_worker, false);
                            break;
                        }
                        Ok(EngineCmd::Transcribe { job, reply }) => {
                            let res = state.handle_transcribe(job, &shutdown_worker);
                            last_activity = Instant::now();
                            update_health_loaded(&health_worker, state.has_resident_resources());
                            let _ = reply.send(res);
                        }
                        Err(mpsc::RecvTimeoutError::Timeout) => {
                            if idle_unload_sec > 0
                                && state.has_resident_resources()
                                && last_activity.elapsed() >= Duration::from_secs(idle_unload_sec)
                            {
                                state.unload_idle();
                                update_health_loaded(&health_worker, false);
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

fn update_health_loaded(health: &RwLock<HealthEngineSnapshot>, models_loaded: bool) {
    if let Ok(mut g) = health.write() {
        g.models_loaded = models_loaded;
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
                aligner_backend: None,
                models_loaded: false,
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
    use crate::config::{CliArgs, Config};
    use std::collections::HashMap;

    #[cfg(unix)]
    #[test]
    fn vibevoice_engine_feeds_24khz_wav_to_cli_and_16khz_wav_to_forced_aligner() {
        use std::os::unix::fs::PermissionsExt;

        let dir = tempfile::tempdir().unwrap();
        let fake_crispasr = dir.path().join("fake-crispasr.sh");
        let vv_rate_file = dir.path().join("vv_rate.txt");
        let align_rate_file = dir.path().join("align_rate.txt");
        let vv_args_file = dir.path().join("vv_args.txt");

        let script = format!(
            r#"#!/bin/sh
IS_ALIGN=0
OUT_PREFIX=""
WAV_FILE=""
ARGS="$*"
while [ $# -gt 0 ]; do
  case "$1" in
    --align-only) IS_ALIGN=1; shift ;;
    -of) OUT_PREFIX="$2"; shift 2 ;;
    -f) WAV_FILE="$2"; shift 2 ;;
    *) shift ;;
  esac
done
RATE=$(od -An -j24 -N4 -tu4 "$WAV_FILE" | tr -d ' \n')
if [ "$IS_ALIGN" -eq 1 ]; then
  echo "$RATE" > "{align_rate}"
  echo '[{{"text":"native 24k test","start":0.10,"end":1.80,"words":[{{"word":"native","start":0.10,"end":0.60}},{{"word":"24k","start":0.60,"end":1.10}},{{"word":"test","start":1.10,"end":1.80}}]}}]'
  exit 0
fi
echo "$RATE" > "{vv_rate}"
echo "$ARGS" > "{vv_args}"
cat > "${{OUT_PREFIX}}.json" <<'EOF'
{{"transcription":[{{"offsets":{{"from":100,"to":1800}},"speaker":"(Speaker 0)","text":"native 24k test"}}]}}
EOF
exit 0
"#,
            vv_rate = vv_rate_file.display(),
            align_rate = align_rate_file.display(),
            vv_args = vv_args_file.display(),
        );
        fs::write(&fake_crispasr, script).unwrap();
        fs::set_permissions(&fake_crispasr, fs::Permissions::from_mode(0o755)).unwrap();

        let make_fake_gguf = |name: &str| {
            let p = dir.path().join(name);
            let mut data = b"GGUF".to_vec();
            data.extend_from_slice(&3u32.to_le_bytes());
            data.resize(64, 0);
            fs::write(&p, data).unwrap();
            p
        };
        let model_path = make_fake_gguf("vibevoice-asr-q8_0.gguf");
        let aligner_path = make_fake_gguf("qwen3-forced-aligner-0.6b-q4_k.gguf");

        let yaml = format!(
            r#"
server:
  listen_addr: "127.0.0.1:0"
  temp_dir: "{}"
models:
  cache_dir: "{}"
  crispasr_bin: "{}"
  auto_download: false
  backend: "vibevoice"
  model_path: "{}"
  aligner_model_path: "{}"
"#,
            dir.path().join("tmp").display(),
            dir.path().join("models").display(),
            fake_crispasr.display(),
            model_path.display(),
            aligner_path.display(),
        );
        let cfg = Config::from_sources(&CliArgs::default(), Some(&yaml), &HashMap::new()).unwrap();
        let mut state = WorkerRuntimeState::new(&cfg, dir.path().join("work"));
        fs::create_dir_all(&state.temp_dir).unwrap();

        let pcm24_path = dir.path().join("input_24k.f32");
        let sample_count_24k = VIBEVOICE_SAMPLE_RATE as usize * 2; // 2.0s @ 24 kHz
        audio::write_pcm_f32_file(&pcm24_path, &vec![0.15_f32; sample_count_24k]).unwrap();

        let job = TranscribeJob {
            audio: DecodedAudio {
                samples: Vec::new(),
                duration_sec: 2.0,
                peak: 0.15,
                is_silent: false,
            },
            pcm_file: Some(pcm24_path),
            sample_rate: VIBEVOICE_SAMPLE_RATE,
            sample_count: sample_count_24k,
            format: ResponseFormat::DiarizedJson,
            language: Some("en".to_owned()),
            hotwords: vec!["VibeVoice".to_owned()],
            cancel: Arc::new(AtomicBool::new(false)),
            permit: None,
            temp_guard: None,
        };
        let shutdown = AtomicBool::new(false);
        let (resp, metrics) = state.handle_transcribe(job, &shutdown).unwrap();

        assert_eq!(resp.segments.len(), 1);
        assert_eq!(resp.segments[0].speaker.as_deref(), Some("spk_0"));
        assert_eq!(resp.segments[0].words.len(), 3);
        assert_eq!(metrics.aligned_segments, 1);

        // VibeVoice CLI MUST receive 24,000 Hz WAV header and `-n` token cap:
        assert_eq!(
            fs::read_to_string(&vv_rate_file).unwrap().trim(),
            "24000",
            "VibeVoice CLI must receive 24 kHz WAV directly"
        );
        assert!(
            fs::read_to_string(&vv_args_file)
                .unwrap()
                .contains("-n 256"),
            "VibeVoice CLI must include conservative -n cap"
        );
        // Qwen3-ForcedAligner MUST still receive 16,000 Hz WAV header:
        assert_eq!(
            fs::read_to_string(&align_rate_file).unwrap().trim(),
            "16000",
            "Qwen3-ForcedAligner must still receive 16 kHz WAV"
        );
    }
}
