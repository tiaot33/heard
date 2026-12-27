use std::collections::HashMap;
use std::fs;
use std::io::{Read, Write};
use std::net::{SocketAddr, TcpStream};
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::time::{Duration, Instant};

use tokio::net::TcpListener;
use tokio::sync::{Notify, oneshot};

use heard_local_infer::audio::{read_pcm_f32_file, write_pcm16_mono_wav_16k};
use heard_local_infer::config::{CliArgs, Config, EXIT_CODE_CONFIG_ERROR};
use heard_local_infer::engine::{
    HealthEngineSnapshot, InferenceService, SpeakerEmbeddingsJob, TranscribeJob, VadChunkJob,
    VadResponse,
};
use heard_local_infer::pipeline::{
    EngineError, PipelineMetrics, ResponseFormat, SampleSpan, TranscriptSegment,
    TranscriptionResponse,
};
use heard_local_infer::server::{AppState, HealthResponse, serve_with_shutdown};
use heard_local_infer::voiceprint::{
    EmbeddingBackend, SpeakerEmbeddingsResponse, process_slice_waveform,
};

struct ControllableMockEngine {
    calls: AtomicUsize,
    cancelled_calls: Arc<AtomicUsize>,
    hold_active: Arc<AtomicBool>,
    fail_embeddings: Arc<AtomicBool>,
    started_notify: Notify,
    release_notify: Arc<Notify>,
}

impl ControllableMockEngine {
    fn new(hold_active: bool) -> Arc<Self> {
        Arc::new(Self {
            calls: AtomicUsize::new(0),
            cancelled_calls: Arc::new(AtomicUsize::new(0)),
            hold_active: Arc::new(AtomicBool::new(hold_active)),
            fail_embeddings: Arc::new(AtomicBool::new(false)),
            started_notify: Notify::new(),
            release_notify: Arc::new(Notify::new()),
        })
    }
}

impl InferenceService for ControllableMockEngine {
    fn health_snapshot(&self) -> HealthEngineSnapshot {
        HealthEngineSnapshot {
            device: "mock-metal".to_owned(),
            asr_backend: "crispasr/vibevoice/vibevoice-asr-q4_k.gguf".to_owned(),
            diarizer_backend: "crispasr/native".to_owned(),
            vad_backend: "onnx/silero_vad.onnx".to_owned(),
            aligner_backend: Some("crispasr/qwen3-forced-aligner-0.6b-q4_k.gguf".to_owned()),
            models_loaded: true,
            voiceprint_dim: Some(256),
        }
    }

    fn run_vad_chunk(
        &self,
        job: VadChunkJob,
    ) -> oneshot::Receiver<Result<Vec<SampleSpan>, EngineError>> {
        let (tx, rx) = oneshot::channel();
        tokio::spawn(async move {
            if job.cancel.load(Ordering::Acquire) {
                let _ = tx.send(Err(EngineError::Cancelled));
                return;
            }
            let pcm = match read_pcm_f32_file(&job.pcm_file, Some(job.sample_count)) {
                Ok(p) => p,
                Err(e) => {
                    let _ = tx.send(Err(EngineError::Internal(e.to_string())));
                    return;
                }
            };
            // Simple threshold energy detector for mock VAD tests.
            let thresh = (job.threshold.unwrap_or(0.5) as f32 * 0.05).max(0.005);
            let mut spans = Vec::new();
            let mut in_speech: Option<usize> = None;
            for (idx, &s) in pcm.iter().enumerate() {
                if s.abs() >= thresh {
                    if in_speech.is_none() {
                        in_speech = Some(idx);
                    }
                } else if let Some(start) = in_speech.take()
                    && idx - start >= 160
                {
                    spans.push(SampleSpan {
                        start_sample: start,
                        end_sample: idx,
                    });
                }
            }
            if let Some(start) = in_speech
                && pcm.len() - start >= 160
            {
                spans.push(SampleSpan {
                    start_sample: start,
                    end_sample: pcm.len(),
                });
            }
            let _ = tx.send(Ok(spans));
        });
        rx
    }

    fn extract_speaker_embeddings(
        &self,
        job: SpeakerEmbeddingsJob,
    ) -> oneshot::Receiver<Result<SpeakerEmbeddingsResponse, EngineError>> {
        struct DeterministicMockEmbedder;
        impl EmbeddingBackend for DeterministicMockEmbedder {
            fn model_id(&self) -> &str {
                "wespeaker-cnceleb-resnet34-lm-v1"
            }
            fn dim(&self) -> usize {
                256
            }
            fn embed_window(&mut self, speech_16k: &[f32]) -> Result<Vec<f32>, String> {
                let mut v = vec![0.0_f32; 256];
                let mean_abs: f32 = speech_16k.iter().map(|s| s.abs()).sum::<f32>()
                    / (speech_16k.len().max(1) as f32);
                v[0] = 1.0;
                v[1] = mean_abs;
                Ok(v)
            }
        }

        let hold = Arc::clone(&self.hold_active);
        let fail_embeddings = Arc::clone(&self.fail_embeddings);
        let release = Arc::clone(&self.release_notify);
        let (tx, rx) = oneshot::channel();
        tokio::spawn(async move {
            let _permit = job.permit;
            let _temp_guard = job.temp_guard;
            while hold.load(Ordering::SeqCst) {
                if job.cancel.load(Ordering::Acquire) {
                    let _ = tx.send(Err(EngineError::Cancelled));
                    return;
                }
                tokio::select! {
                    _ = release.notified() => break,
                    _ = tokio::time::sleep(Duration::from_millis(10)) => {}
                }
            }
            if job.cancel.load(Ordering::Acquire) {
                let _ = tx.send(Err(EngineError::Cancelled));
                return;
            }
            if fail_embeddings.load(Ordering::SeqCst) {
                let _ = tx.send(Err(EngineError::Internal(
                    "mock ORT runtime failure".to_owned(),
                )));
                return;
            }
            let mut embedder = DeterministicMockEmbedder;
            let mut results = Vec::with_capacity(job.slices.len());
            for slice in &job.slices {
                let pcm = if slice.is_silent {
                    Vec::new()
                } else {
                    match read_pcm_f32_file(&slice.pcm_file, Some(slice.sample_count)) {
                        Ok(p) => p,
                        Err(e) => {
                            let _ = tx.send(Err(EngineError::Internal(e.to_string())));
                            return;
                        }
                    }
                };
                let spans = if pcm.is_empty() {
                    Vec::new()
                } else {
                    vec![SampleSpan {
                        start_sample: 0,
                        end_sample: pcm.len(),
                    }]
                };
                match process_slice_waveform(&slice.speaker_label, &pcm, &spans, &mut embedder) {
                    Ok(r) => results.push(r),
                    Err(e) => {
                        let _ = tx.send(Err(EngineError::Internal(e)));
                        return;
                    }
                }
            }
            let _ = tx.send(Ok(SpeakerEmbeddingsResponse {
                model_id: embedder.model_id().to_owned(),
                dim: embedder.dim(),
                results,
            }));
        });
        rx
    }

    fn transcribe(
        &self,
        job: TranscribeJob,
    ) -> oneshot::Receiver<Result<(TranscriptionResponse, PipelineMetrics), EngineError>> {
        let call_num = self.calls.fetch_add(1, Ordering::SeqCst) + 1;
        self.started_notify.notify_one();

        let hold = Arc::clone(&self.hold_active);
        let release = Arc::clone(&self.release_notify);
        let cancelled = Arc::clone(&self.cancelled_calls);
        let (tx, rx) = oneshot::channel();

        tokio::spawn(async move {
            let _hold_permit_until_unwind = job.permit;
            let _hold_temp_until_unwind = job.temp_guard;
            while hold.load(Ordering::SeqCst) {
                if job.cancel.load(Ordering::Acquire) {
                    cancelled.fetch_add(1, Ordering::SeqCst);
                    let _ = tx.send(Err(EngineError::Cancelled));
                    return;
                }
                tokio::select! {
                    _ = release.notified() => break,
                    _ = tokio::time::sleep(Duration::from_millis(10)) => {}
                }
            }

            if job.cancel.load(Ordering::Acquire) {
                cancelled.fetch_add(1, Ordering::SeqCst);
                let _ = tx.send(Err(EngineError::Cancelled));
                return;
            }

            if job.audio.is_silent {
                let _ = tx.send(Ok((
                    TranscriptionResponse {
                        text: String::new(),
                        duration: job.audio.duration_sec,
                        segments: Vec::new(),
                    },
                    PipelineMetrics::default(),
                )));
                return;
            }

            let hw_suffix = if job.hotwords.is_empty() {
                String::new()
            } else {
                format!(" [hw={}]", job.hotwords.join("|"))
            };
            let text = format!("mock-{call_num}{hw_suffix}");
            let speaker = match job.format {
                ResponseFormat::VerboseJson => None,
                ResponseFormat::DiarizedJson => Some("spk_0".to_owned()),
            };
            let _ = tx.send(Ok((
                TranscriptionResponse {
                    text: text.clone(),
                    duration: job.audio.duration_sec,
                    segments: vec![TranscriptSegment {
                        start: 0.0,
                        end: job.audio.duration_sec,
                        speaker,
                        text,
                        confidence: Some(0.95),
                        words: vec![],
                    }],
                },
                PipelineMetrics {
                    aligned_segments: 0,
                    ..Default::default()
                },
            )));
        });

        rx
    }
}

struct RunningTestServer {
    addr: SocketAddr,
    temp_dir: PathBuf,
    engine: Arc<ControllableMockEngine>,
    shutdown_tx: Option<oneshot::Sender<()>>,
}

impl Drop for RunningTestServer {
    fn drop(&mut self) {
        if let Some(tx) = self.shutdown_tx.take() {
            let _ = tx.send(());
        }
    }
}

async fn start_test_server(
    temp_root: &Path,
    max_upload_bytes: u64,
    upload_timeout_sec: u64,
    hold_active: bool,
) -> RunningTestServer {
    let temp_dir = temp_root.join("temp-uploads");
    let cache_dir = temp_root.join("models");
    let yaml = format!(
        r#"
server:
  listen_addr: "127.0.0.1:0"
  temp_dir: "{}"
  max_upload_bytes: {max_upload_bytes}
  upload_timeout_sec: {upload_timeout_sec}
  max_queue_size: 1
auth:
  api_key: "test-secret-token"
models:
  cache_dir: "{}"
"#,
        temp_dir.display(),
        cache_dir.display()
    );

    let cfg = Config::from_sources(&CliArgs::default(), Some(&yaml), &HashMap::new()).unwrap();
    let engine = ControllableMockEngine::new(hold_active);
    let state = AppState::new(&cfg, engine.clone()).unwrap();
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let (shutdown_tx, shutdown_rx) = oneshot::channel::<()>();

    tokio::spawn(async move {
        let _ = serve_with_shutdown(listener, state, async move {
            let _ = shutdown_rx.await;
        })
        .await;
    });

    RunningTestServer {
        addr,
        temp_dir,
        engine,
        shutdown_tx: Some(shutdown_tx),
    }
}

fn make_speech_wav_bytes(samples_count: usize) -> Vec<u8> {
    let dir = tempfile::tempdir().unwrap();
    let p = dir.path().join("clip.wav");
    let samples: Vec<i16> = (0..samples_count)
        .map(|i| if (i / 40) % 2 == 0 { 1800 } else { -1800 })
        .collect();
    write_pcm16_mono_wav_16k(&p, &samples).unwrap();
    fs::read(&p).unwrap()
}

fn build_multipart_body(
    boundary: &str,
    filename: &str,
    file_content_type: &str,
    file_bytes: &[u8],
    fields: &[(&str, &str)],
) -> Vec<u8> {
    let mut body = Vec::new();
    for (k, v) in fields {
        body.extend_from_slice(format!("--{boundary}\r\n").as_bytes());
        body.extend_from_slice(
            format!("Content-Disposition: form-data; name=\"{k}\"\r\n\r\n{v}\r\n").as_bytes(),
        );
    }
    body.extend_from_slice(format!("--{boundary}\r\n").as_bytes());
    body.extend_from_slice(
        format!(
            "Content-Disposition: form-data; name=\"file\"; filename=\"{filename}\"\r\nContent-Type: {file_content_type}\r\n\r\n"
        )
        .as_bytes(),
    );
    body.extend_from_slice(file_bytes);
    body.extend_from_slice(format!("\r\n--{boundary}--\r\n").as_bytes());
    body
}

fn send_raw_http(addr: SocketAddr, req_head: &str, body: &[u8]) -> (u16, String, String) {
    let mut stream = TcpStream::connect(addr).unwrap();
    stream
        .set_read_timeout(Some(Duration::from_secs(10)))
        .unwrap();
    stream.write_all(req_head.as_bytes()).unwrap();
    if !body.is_empty() {
        stream.write_all(body).unwrap();
    }
    stream.flush().unwrap();

    let mut raw = Vec::new();
    let _ = stream.read_to_end(&mut raw);
    let text = String::from_utf8_lossy(&raw).into_owned();
    let (headers_part, body_part) = text.split_once("\r\n\r\n").unwrap_or((&text, ""));
    let status = headers_part
        .lines()
        .next()
        .and_then(|l| l.split_whitespace().nth(1))
        .and_then(|s| s.parse::<u16>().ok())
        .unwrap_or(0);
    (status, headers_part.to_owned(), body_part.to_owned())
}

fn post_multipart(
    addr: SocketAddr,
    auth: Option<&str>,
    filename: &str,
    content_type: &str,
    file_bytes: &[u8],
    fields: &[(&str, &str)],
) -> (u16, String, String) {
    let boundary = "heard-test-boundary-9911";
    let body = build_multipart_body(boundary, filename, content_type, file_bytes, fields);
    let auth_hdr = auth
        .map(|a| format!("Authorization: {a}\r\n"))
        .unwrap_or_default();
    let head = format!(
        "POST /v1/audio/transcriptions HTTP/1.1\r\nHost: {addr}\r\n{auth_hdr}Content-Type: multipart/form-data; boundary={boundary}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
        body.len()
    );
    send_raw_http(addr, &head, &body)
}

fn assert_no_leftover_req_dirs(temp_dir: &Path) {
    let mut leftovers = Vec::new();
    if let Ok(entries) = fs::read_dir(temp_dir) {
        for entry in entries.flatten() {
            let name = entry.file_name().to_string_lossy().into_owned();
            if name.starts_with("req-") {
                leftovers.push(entry.path());
            } else if name.starts_with("inst-")
                && let Ok(sub) = fs::read_dir(entry.path())
            {
                for sub_entry in sub.flatten() {
                    if sub_entry.file_name().to_string_lossy().starts_with("req-") {
                        leftovers.push(sub_entry.path());
                    }
                }
            }
        }
    }
    assert!(
        leftovers.is_empty(),
        "expected zero leftover request temp dirs under {}, found: {leftovers:?}",
        temp_dir.display()
    );
}

#[test]
fn binary_fails_fast_with_exit_code_2_on_invalid_configs() {
    let bin = env!("CARGO_BIN_EXE_heard-local-infer");
    let dir = tempfile::tempdir().unwrap();

    // 1. Non-loopback bind with empty api_key must fail fast with exit code 2
    let out1 = Command::new(bin)
        .args(["--listen-addr", "0.0.0.0:18090"])
        .env("HOME", dir.path())
        .env("USERPROFILE", dir.path())
        .env("XDG_CONFIG_HOME", dir.path())
        .env("APPDATA", dir.path())
        .env_remove("LOCAL_INFER_API_KEY")
        .env_remove("LOCAL_INFER_CONFIG")
        .current_dir(dir.path())
        .output()
        .unwrap();
    assert_eq!(out1.status.code(), Some(EXIT_CODE_CONFIG_ERROR));

    // 2. Unknown top-level YAML key
    let bad_yaml = dir.path().join("unknown.yaml");
    fs::write(&bad_yaml, "auth:\n  api_key: secret\nunknown_root_key: 1\n").unwrap();
    let out2 = Command::new(bin)
        .arg("--config")
        .arg(&bad_yaml)
        .output()
        .unwrap();
    assert_eq!(out2.status.code(), Some(EXIT_CODE_CONFIG_ERROR));

    // 3. Invalid numeric config
    let bad_num = dir.path().join("bad_num.yaml");
    fs::write(
        &bad_num,
        "auth:\n  api_key: secret\nserver:\n  max_upload_bytes: 0\n",
    )
    .unwrap();
    let out3 = Command::new(bin)
        .arg("--config")
        .arg(&bad_num)
        .output()
        .unwrap();
    assert_eq!(out3.status.code(), Some(EXIT_CODE_CONFIG_ERROR));
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn auth_media_bounds_timeout_and_zero_retention() {
    let dir = tempfile::tempdir().unwrap();
    let srv = start_test_server(dir.path(), 4096, 1, false).await;
    let wav = make_speech_wav_bytes(800); // 1644 bytes

    // 1. Unauthenticated /healthz works:
    let (st, _, hbody) = send_raw_http(
        srv.addr,
        &format!(
            "GET /healthz HTTP/1.1\r\nHost: {}\r\nConnection: close\r\n\r\n",
            srv.addr
        ),
        b"",
    );
    assert_eq!(st, 200);
    let health: HealthResponse = serde_json::from_str(&hbody).unwrap();
    assert_eq!(health.service, "heard-local-infer");
    assert_eq!(health.status, "ok");
    assert!(health.voiceprint_model_id.is_some());

    // 2. Missing / wrong token -> 401:
    let (st, _, _) = post_multipart(
        srv.addr,
        None,
        "a.wav",
        "audio/wav",
        &wav,
        &[("model", "local-asr-diarize")],
    );
    assert_eq!(st, 401);
    let (st, _, _) = post_multipart(
        srv.addr,
        Some("Bearer wrong-secret"),
        "a.wav",
        "audio/wav",
        &wav,
        &[("model", "local-asr-diarize")],
    );
    assert_eq!(st, 401);

    // 3. Unsupported extension / MIME -> 415:
    let (st, _, _) = post_multipart(
        srv.addr,
        Some("Bearer test-secret-token"),
        "notes.txt",
        "text/plain",
        b"hello",
        &[("model", "local-asr-diarize")],
    );
    assert_eq!(st, 415);
    let (st, _, _) = post_multipart(
        srv.addr,
        Some("Bearer test-secret-token"),
        "clip.mp4",
        "video/mp4",
        b"0000",
        &[("model", "local-asr-diarize")],
    );
    assert_eq!(st, 415);

    // 4. Empty & corrupt WAV -> 400:
    let (st, _, _) = post_multipart(
        srv.addr,
        Some("Bearer test-secret-token"),
        "empty.wav",
        "audio/wav",
        b"",
        &[("model", "local-asr-diarize")],
    );
    assert_eq!(st, 400);
    let (st, _, _) = post_multipart(
        srv.addr,
        Some("Bearer test-secret-token"),
        "corrupt.wav",
        "audio/wav",
        b"CORRUPT_NOT_RIFF_WAVE_BYTES_012345678901234567890123456789",
        &[("model", "local-asr-diarize")],
    );
    assert_eq!(st, 400);

    // 5. Payload exceeding max_upload_bytes (4096) via Content-Length -> 413:
    let big_wav = make_speech_wav_bytes(4000); // > 8000 bytes
    let (st, _, _) = post_multipart(
        srv.addr,
        Some("Bearer test-secret-token"),
        "big.wav",
        "audio/wav",
        &big_wav,
        &[("model", "local-asr-diarize")],
    );
    assert_eq!(st, 413);

    // 6. Payload exceeding max_upload_bytes via chunked Transfer-Encoding (no Content-Length) -> 413:
    let boundary = "chunked-bound-1";
    let mp_big = build_multipart_body(
        boundary,
        "big.wav",
        "audio/wav",
        &big_wav,
        &[("model", "local-asr-diarize")],
    );
    let mut chunked_wire = Vec::new();
    chunked_wire.extend_from_slice(format!("{:X}\r\n", mp_big.len()).as_bytes());
    chunked_wire.extend_from_slice(&mp_big);
    chunked_wire.extend_from_slice(b"\r\n0\r\n\r\n");
    let chunked_head = format!(
        "POST /v1/audio/transcriptions HTTP/1.1\r\nHost: {}\r\nAuthorization: Bearer test-secret-token\r\nContent-Type: multipart/form-data; boundary={boundary}\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n",
        srv.addr
    );
    let (st, _, _) = send_raw_http(srv.addr, &chunked_head, &chunked_wire);
    assert_eq!(st, 413);

    // 7. Stalled chunked upload exceeding upload_timeout_sec (1s) -> 408:
    let addr = srv.addr;
    let st_timeout = tokio::task::spawn_blocking(move || {
        let mut s = TcpStream::connect(addr).unwrap();
        s.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
        let req = format!(
            "POST /v1/audio/transcriptions HTTP/1.1\r\nHost: {addr}\r\nAuthorization: Bearer test-secret-token\r\nContent-Type: multipart/form-data; boundary=slowb\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n"
        );
        s.write_all(req.as_bytes()).unwrap();
        let first_chunk = b"--slowb\r\nContent-Disposition: form-data; name=\"file\"; filename=\"slow.wav\"\r\nContent-Type: audio/wav\r\n\r\nRIFF";
        s.write_all(format!("{:X}\r\n", first_chunk.len()).as_bytes())
            .unwrap();
        s.write_all(first_chunk).unwrap();
        s.write_all(b"\r\n").unwrap();
        s.flush().unwrap();

        std::thread::sleep(Duration::from_millis(1350));
        let mut resp = String::new();
        let _ = s.read_to_string(&mut resp);
        resp
    })
    .await
    .unwrap();
    assert!(
        st_timeout.starts_with("HTTP/1.1 408"),
        "expected 408 timeout response, got: {st_timeout}"
    );

    // 8. Valid request succeeds and parses hotwords:
    let (st, _, ok_body) = post_multipart(
        srv.addr,
        Some("Bearer test-secret-token"),
        "good.wav",
        "application/octet-stream",
        &wav,
        &[
            ("model", "local-asr-diarize"),
            ("response_format", "diarized_json"),
            ("prompt", "CoreAudio，Tailscale; coreaudio"),
        ],
    );
    assert_eq!(st, 200);
    let parsed: TranscriptionResponse = serde_json::from_str(&ok_body).unwrap();
    assert!(
        parsed.text.contains("[hw=CoreAudio|Tailscale]"),
        "text={}",
        parsed.text
    );
    assert_eq!(parsed.segments[0].speaker.as_deref(), Some("spk_0"));

    // Allow background drop tasks a moment, then verify 0 temp dirs remain!
    tokio::time::sleep(Duration::from_millis(50)).await;
    assert_no_leftover_req_dirs(&srv.temp_dir);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn dual_track_fifo_queue_503_retry_after_and_responsive_healthz() {
    let dir = tempfile::tempdir().unwrap();
    let srv = start_test_server(dir.path(), 1024 * 1024, 30, true).await;
    let wav = make_speech_wav_bytes(800);
    let addr = srv.addr;

    // Start Request 1 (occupies active slot):
    let wav1 = wav.clone();
    let r1 = tokio::task::spawn_blocking(move || {
        post_multipart(
            addr,
            Some("Bearer test-secret-token"),
            "left.wav",
            "audio/wav",
            &wav1,
            &[
                ("model", "local-asr-diarize"),
                ("response_format", "verbose_json"),
            ],
        )
    });

    // Wait until Request 1 reaches the engine:
    tokio::time::timeout(Duration::from_secs(5), srv.engine.started_notify.notified())
        .await
        .expect("Request 1 never reached engine");

    // Start Request 2 (occupies the single FIFO queue slot):
    let wav2 = wav.clone();
    let r2 = tokio::task::spawn_blocking(move || {
        post_multipart(
            addr,
            Some("Bearer test-secret-token"),
            "right.wav",
            "audio/wav",
            &wav2,
            &[
                ("model", "local-asr-diarize"),
                ("response_format", "diarized_json"),
            ],
        )
    });

    // Wait until healthz shows active_jobs=1, queued_jobs=1 (and prove /healthz stays instant!):
    let t_health = Instant::now();
    loop {
        let (st, _, hbody) = send_raw_http(
            addr,
            &format!("GET /healthz HTTP/1.1\r\nHost: {addr}\r\nConnection: close\r\n\r\n"),
            b"",
        );
        assert_eq!(st, 200);
        let h: HealthResponse = serde_json::from_str(&hbody).unwrap();
        if h.active_jobs == 1 && h.queued_jobs == 1 {
            break;
        }
        assert!(
            t_health.elapsed() < Duration::from_secs(2),
            "timed out waiting for queued_jobs=1"
        );
        tokio::time::sleep(Duration::from_millis(15)).await;
    }

    let t_probe = Instant::now();
    let (st_h, _, _) = send_raw_http(
        addr,
        &format!("GET /healthz HTTP/1.1\r\nHost: {addr}\r\nConnection: close\r\n\r\n"),
        b"",
    );
    assert_eq!(st_h, 200);
    assert!(
        t_probe.elapsed() < Duration::from_millis(100),
        "/healthz must stay fast while saturated"
    );

    // 3rd concurrent request — even a stalled/partial upload — must immediately receive 503 with Retry-After: 5!
    let (st3, hdr3, _) = tokio::task::spawn_blocking(move || {
        let mut s = TcpStream::connect(addr).unwrap();
        s.set_read_timeout(Some(Duration::from_secs(3))).unwrap();
        let partial_head = format!(
            "POST /v1/audio/transcriptions HTTP/1.1\r\nHost: {addr}\r\nAuthorization: Bearer test-secret-token\r\nContent-Type: multipart/form-data; boundary=thirdb\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n"
        );
        s.write_all(partial_head.as_bytes()).unwrap();
        s.flush().unwrap();
        let mut raw = Vec::new();
        let _ = s.read_to_end(&mut raw);
        let text = String::from_utf8_lossy(&raw).into_owned();
        let (h, b) = text.split_once("\r\n\r\n").unwrap_or((&text, ""));
        let code = h
            .lines()
            .next()
            .and_then(|l| l.split_whitespace().nth(1))
            .and_then(|c| c.parse::<u16>().ok())
            .unwrap_or(0);
        (code, h.to_owned(), b.to_owned())
    })
    .await
    .unwrap();
    assert_eq!(st3, 503);
    assert!(
        hdr3.to_ascii_lowercase().contains("retry-after: 5"),
        "expected Retry-After: 5 header, got:\n{hdr3}"
    );

    // Release Request 1, then release Request 2:
    srv.engine.hold_active.store(false, Ordering::SeqCst);
    srv.engine.release_notify.notify_waiters();

    let (st1, _, body1) = r1.await.unwrap();
    let (st2, _, body2) = r2.await.unwrap();
    assert_eq!(st1, 200);
    assert_eq!(st2, 200);

    let tr1: TranscriptionResponse = serde_json::from_str(&body1).unwrap();
    let tr2: TranscriptionResponse = serde_json::from_str(&body2).unwrap();
    assert_eq!(tr1.segments[0].speaker, None);
    assert_eq!(tr2.segments[0].speaker.as_deref(), Some("spk_0"));
    assert_eq!(tr1.text, "mock-1");
    assert_eq!(tr2.text, "mock-2");

    tokio::time::sleep(Duration::from_millis(50)).await;
    assert_no_leftover_req_dirs(&srv.temp_dir);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn disconnect_while_queued_and_mid_inference_aborts_and_never_runs_stale_work() {
    let dir = tempfile::tempdir().unwrap();
    let srv = start_test_server(dir.path(), 1024 * 1024, 30, true).await;
    let wav = make_speech_wav_bytes(800);
    let addr = srv.addr;

    // 1. Client 1 starts inference and holds the active slot; then Client 2 queues behind Client 1
    //    and disconnects while still queued!
    let boundary = "disc-bound-1";
    let body = build_multipart_body(
        boundary,
        "a.wav",
        "audio/wav",
        &wav,
        &[("model", "local-asr-diarize")],
    );
    let req_wire = format!(
        "POST /v1/audio/transcriptions HTTP/1.1\r\nHost: {addr}\r\nAuthorization: Bearer test-secret-token\r\nContent-Type: multipart/form-data; boundary={boundary}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
        body.len()
    );

    let mut c1 = TcpStream::connect(addr).unwrap();
    c1.write_all(req_wire.as_bytes()).unwrap();
    c1.write_all(&body).unwrap();
    c1.flush().unwrap();

    tokio::time::timeout(Duration::from_secs(5), srv.engine.started_notify.notified())
        .await
        .expect("Client 1 never reached engine");
    assert_eq!(srv.engine.calls.load(Ordering::SeqCst), 1);

    // Client 2 uploads full request and enters FIFO queue:
    let mut c2 = TcpStream::connect(addr).unwrap();
    c2.write_all(req_wire.as_bytes()).unwrap();
    c2.write_all(&body).unwrap();
    c2.flush().unwrap();

    // Wait for queued_jobs == 1:
    let t0 = Instant::now();
    loop {
        let (_, _, hb) = send_raw_http(
            addr,
            &format!("GET /healthz HTTP/1.1\r\nHost: {addr}\r\nConnection: close\r\n\r\n"),
            b"",
        );
        let h: HealthResponse = serde_json::from_str(&hb).unwrap();
        if h.queued_jobs == 1 {
            break;
        }
        assert!(t0.elapsed() < Duration::from_secs(2));
        tokio::time::sleep(Duration::from_millis(15)).await;
    }

    // Drop Client 2 while Client 1 is still active!
    drop(c2);

    // Queued count must drop back to 0 promptly without releasing Client 1!
    let t_drop = Instant::now();
    loop {
        let (_, _, hb) = send_raw_http(
            addr,
            &format!("GET /healthz HTTP/1.1\r\nHost: {addr}\r\nConnection: close\r\n\r\n"),
            b"",
        );
        let h: HealthResponse = serde_json::from_str(&hb).unwrap();
        if h.queued_jobs == 0 && h.active_jobs == 1 {
            break;
        }
        assert!(
            t_drop.elapsed() < Duration::from_secs(1),
            "queued client disconnect did not release queue slot promptly"
        );
        tokio::time::sleep(Duration::from_millis(15)).await;
    }

    // Now drop Client 1 mid-inference! Engine must observe cancellation and active_jobs must drop to 0!
    drop(c1);

    let t_cancel = Instant::now();
    loop {
        let (_, _, hb) = send_raw_http(
            addr,
            &format!("GET /healthz HTTP/1.1\r\nHost: {addr}\r\nConnection: close\r\n\r\n"),
            b"",
        );
        let h: HealthResponse = serde_json::from_str(&hb).unwrap();
        if h.active_jobs == 0 && h.queued_jobs == 0 {
            break;
        }
        assert!(
            t_cancel.elapsed() < Duration::from_secs(1),
            "mid-inference disconnect did not abort and release active slot promptly"
        );
        tokio::time::sleep(Duration::from_millis(15)).await;
    }

    // CRITICAL: Client 2 NEVER ran inference (total engine calls stayed at 1, and that 1 call was cancelled)!
    assert_eq!(srv.engine.calls.load(Ordering::SeqCst), 1);
    assert_eq!(srv.engine.cancelled_calls.load(Ordering::SeqCst), 1);

    tokio::time::sleep(Duration::from_millis(50)).await;
    assert_no_leftover_req_dirs(&srv.temp_dir);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn disconnect_mid_upload_and_at_queue_promotion_race_never_leaks_or_infers() {
    let dir = tempfile::tempdir().unwrap();
    let srv = start_test_server(dir.path(), 1024 * 1024, 30, true).await;
    let wav = make_speech_wav_bytes(800);
    let addr = srv.addr;

    // 1. Mid-upload disconnect: send multipart header + half body and drop TCP socket.
    {
        let mut partial = TcpStream::connect(addr).unwrap();
        let head = format!(
            "POST /v1/audio/transcriptions HTTP/1.1\r\nHost: {addr}\r\nAuthorization: Bearer test-secret-token\r\nContent-Type: multipart/form-data; boundary=halfb\r\nContent-Length: 50000\r\nConnection: close\r\n\r\n--halfb\r\nContent-Disposition: form-data; name=\"file\"; filename=\"half.wav\"\r\nContent-Type: audio/wav\r\n\r\nRIFF1234"
        );
        partial.write_all(head.as_bytes()).unwrap();
        partial.flush().unwrap();
        drop(partial);
    }
    tokio::time::sleep(Duration::from_millis(60)).await;
    assert_eq!(srv.engine.calls.load(Ordering::SeqCst), 0);
    assert_no_leftover_req_dirs(&srv.temp_dir);

    // 2. Race right at queue promotion: Client 1 holds active slot, Client 2 is queued;
    //    drop Client 2 at the exact instant Client 1 finishes and promotes Client 2!
    let boundary = "race-bound-1";
    let body = build_multipart_body(
        boundary,
        "a.wav",
        "audio/wav",
        &wav,
        &[("model", "local-asr-diarize")],
    );
    let req_wire = format!(
        "POST /v1/audio/transcriptions HTTP/1.1\r\nHost: {addr}\r\nAuthorization: Bearer test-secret-token\r\nContent-Type: multipart/form-data; boundary={boundary}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
        body.len()
    );

    let req_wire_c1 = req_wire.clone();
    let body_c1 = body.clone();
    let c1_task = tokio::task::spawn_blocking(move || send_raw_http(addr, &req_wire_c1, &body_c1));

    tokio::time::timeout(Duration::from_secs(5), srv.engine.started_notify.notified())
        .await
        .expect("Client 1 never reached engine in race test");

    let mut c2 = TcpStream::connect(addr).unwrap();
    c2.write_all(req_wire.as_bytes()).unwrap();
    c2.write_all(&body).unwrap();
    c2.flush().unwrap();

    // Wait until Client 2 is in queue:
    loop {
        let (_, _, hb) = send_raw_http(
            addr,
            &format!("GET /healthz HTTP/1.1\r\nHost: {addr}\r\nConnection: close\r\n\r\n"),
            b"",
        );
        let h: HealthResponse = serde_json::from_str(&hb).unwrap();
        if h.queued_jobs == 1 {
            break;
        }
        tokio::time::sleep(Duration::from_millis(10)).await;
    }

    // Close Client 2 and simultaneously release Client 1 to trigger the exact promotion race!
    drop(c2);
    srv.engine.hold_active.store(false, Ordering::SeqCst);
    srv.engine.release_notify.notify_waiters();

    let (st1, _, _) = c1_task.await.unwrap();
    assert_eq!(st1, 200);

    tokio::time::sleep(Duration::from_millis(80)).await;
    // Client 2 must NEVER have been dispatched to inference!
    assert_eq!(srv.engine.calls.load(Ordering::SeqCst), 1);

    // And a fresh Client 3 afterwards succeeds cleanly (no leaked slot):
    let (st3, _, _) = post_multipart(
        addr,
        Some("Bearer test-secret-token"),
        "c3.wav",
        "audio/wav",
        &wav,
        &[("model", "local-asr-diarize")],
    );
    assert_eq!(st3, 200);
    assert_eq!(srv.engine.calls.load(Ordering::SeqCst), 2);
    assert_no_leftover_req_dirs(&srv.temp_dir);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn review_regressions_tempdir_isolation_wire_413_connected_400_and_ffmpeg_kill() {
    let dir = tempfile::tempdir().unwrap();
    // Limit = 1720 bytes: 1644-byte WAV fits alone, but full multipart wire body (~1850B) exceeds 1720!
    let srv1 = start_test_server(dir.path(), 1720, 10, false).await;
    let wav = make_speech_wav_bytes(800); // 1644 bytes

    // 1. Both Content-Length and chunked Transfer-Encoding enforce the exact same 1720-byte wire limit (413):
    let (st_cl, _, _) = post_multipart(
        srv1.addr,
        Some("Bearer test-secret-token"),
        "wire.wav",
        "audio/wav",
        &wav,
        &[("model", "local-asr-diarize")],
    );
    assert_eq!(st_cl, 413);

    let boundary = "heard-test-boundary-9911";
    let mp_wire = build_multipart_body(
        boundary,
        "wire.wav",
        "audio/wav",
        &wav,
        &[("model", "local-asr-diarize")],
    );
    let mut chunked_wire = Vec::new();
    chunked_wire.extend_from_slice(format!("{:X}\r\n", mp_wire.len()).as_bytes());
    chunked_wire.extend_from_slice(&mp_wire);
    chunked_wire.extend_from_slice(b"\r\n0\r\n\r\n");
    let chunked_head = format!(
        "POST /v1/audio/transcriptions HTTP/1.1\r\nHost: {}\r\nAuthorization: Bearer test-secret-token\r\nContent-Type: multipart/form-data; boundary={boundary}\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n",
        srv1.addr
    );
    let (st_ch, _, _) = send_raw_http(srv1.addr, &chunked_head, &chunked_wire);
    assert_eq!(st_ch, 413);

    // 2. Connected client sending clean EOF on chunked stream without closing multipart boundary -> 400 (NOT 499):
    let incomplete_part =
        b"--incb\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nlocal-asr";
    let mut inc_wire = Vec::new();
    inc_wire.extend_from_slice(format!("{:X}\r\n", incomplete_part.len()).as_bytes());
    inc_wire.extend_from_slice(incomplete_part);
    inc_wire.extend_from_slice(b"\r\n0\r\n\r\n");
    let inc_head = format!(
        "POST /v1/audio/transcriptions HTTP/1.1\r\nHost: {}\r\nAuthorization: Bearer test-secret-token\r\nContent-Type: multipart/form-data; boundary=incb\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n",
        srv1.addr
    );
    let (st_inc, _, _) = send_raw_http(srv1.addr, &inc_head, &inc_wire);
    assert_eq!(st_inc, 400);

    // 3. Second instance sharing the exact same `temp_dir` (and duplicate binary launch on same port)
    //    must NEVER delete an active upload in progress on the first instance!
    let srv_iso = start_test_server(&dir.path().join("iso"), 64 * 1024, 15, false).await;
    let addr_iso = srv_iso.addr;
    let small_wav = make_speech_wav_bytes(400);
    let full_mp = build_multipart_body(
        "isobound",
        "live.wav",
        "audio/wav",
        &small_wav,
        &[("model", "local-asr-diarize")],
    );
    let split_at = full_mp.len() - 32;

    let mut live_conn = TcpStream::connect(addr_iso).unwrap();
    live_conn
        .set_read_timeout(Some(Duration::from_secs(5)))
        .unwrap();
    let iso_head = format!(
        "POST /v1/audio/transcriptions HTTP/1.1\r\nHost: {addr_iso}\r\nAuthorization: Bearer test-secret-token\r\nContent-Type: multipart/form-data; boundary=isobound\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
        full_mp.len()
    );
    live_conn.write_all(iso_head.as_bytes()).unwrap();
    live_conn.write_all(&full_mp[..split_at]).unwrap();
    live_conn.flush().unwrap();
    tokio::time::sleep(Duration::from_millis(60)).await;

    // Launch a second binary targeting the SAME port & SAME temp_dir (fails on port bind before touching temp_dir):
    let bin = env!("CARGO_BIN_EXE_heard-local-infer");
    let dup_out = Command::new(bin)
        .args(["--listen-addr", &format!("127.0.0.1:{}", addr_iso.port())])
        .env("LOCAL_INFER_API_KEY", "test-secret-token")
        .env("LOCAL_INFER_TEMP_DIR", &srv_iso.temp_dir)
        .output()
        .unwrap();
    assert!(!dup_out.status.success());

    // Also initialize a second live AppState sharing the exact same `temp_dir` on another port:
    let _srv_peer = start_test_server(&dir.path().join("iso"), 64 * 1024, 15, false).await;

    // Finish the in-flight upload on the first instance -> must succeed with 200 OK!
    live_conn.write_all(&full_mp[split_at..]).unwrap();
    live_conn.flush().unwrap();
    let mut iso_resp = String::new();
    let _ = live_conn.read_to_string(&mut iso_resp);
    assert!(
        iso_resp.starts_with("HTTP/1.1 200"),
        "in-flight upload was corrupted by peer startup: {iso_resp}"
    );

    // 4. Client disconnect during slow `ffmpeg` decode immediately kills & reaps `ffmpeg` before releasing slot:
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let pid_file = dir.path().join("fake_ffmpeg.pid");
        let fake_ffmpeg = dir.path().join("fake-ffmpeg.sh");
        fs::write(
            &fake_ffmpeg,
            format!(
                "#!/bin/sh\necho $$ > \"{}\"\nexec sleep 30\n",
                pid_file.display()
            ),
        )
        .unwrap();
        fs::set_permissions(&fake_ffmpeg, fs::Permissions::from_mode(0o755)).unwrap();

        let yaml = format!(
            r#"
server:
  listen_addr: "127.0.0.1:0"
  temp_dir: "{}"
  max_queue_size: 0
  ffmpeg_bin: "{}"
auth:
  api_key: "test-secret-token"
models:
  cache_dir: "{}"
"#,
            dir.path().join("ff-tmp").display(),
            fake_ffmpeg.display(),
            dir.path().join("ff-models").display()
        );
        let cfg = Config::from_sources(&CliArgs::default(), Some(&yaml), &HashMap::new()).unwrap();
        let eng = ControllableMockEngine::new(false);
        let st = AppState::new(&cfg, eng).unwrap();
        let lst = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let ff_addr = lst.local_addr().unwrap();
        let (ff_shut_tx, ff_shut_rx) = oneshot::channel::<()>();
        tokio::spawn(async move {
            let _ = serve_with_shutdown(lst, st, async move {
                let _ = ff_shut_rx.await;
            })
            .await;
        });

        let ogg_body = build_multipart_body(
            "oggb",
            "slow.ogg",
            "audio/ogg",
            b"OggS-fake-payload",
            &[("model", "local-asr-diarize")],
        );
        let mut ff_conn = TcpStream::connect(ff_addr).unwrap();
        let ff_head = format!(
            "POST /v1/audio/transcriptions HTTP/1.1\r\nHost: {ff_addr}\r\nAuthorization: Bearer test-secret-token\r\nContent-Type: multipart/form-data; boundary=oggb\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
            ogg_body.len()
        );
        ff_conn.write_all(ff_head.as_bytes()).unwrap();
        ff_conn.write_all(&ogg_body).unwrap();
        ff_conn.flush().unwrap();

        // Wait until fake_ffmpeg writes its PID:
        let t_pid = Instant::now();
        let ffmpeg_pid: i32 = loop {
            if let Ok(raw_pid) = fs::read_to_string(&pid_file)
                && let Ok(p) = raw_pid.trim().parse::<i32>()
            {
                break p;
            }
            assert!(
                t_pid.elapsed() < Duration::from_secs(3),
                "fake ffmpeg never started"
            );
            tokio::time::sleep(Duration::from_millis(15)).await;
        };

        // Disconnect client mid-decode!
        drop(ff_conn);

        // Wait until active_jobs returns to 0, then verify fake_ffmpeg PID is already dead & reaped!
        let t_reap = Instant::now();
        loop {
            let (_, _, hb) = send_raw_http(
                ff_addr,
                &format!("GET /healthz HTTP/1.1\r\nHost: {ff_addr}\r\nConnection: close\r\n\r\n"),
                b"",
            );
            let h: HealthResponse = serde_json::from_str(&hb).unwrap();
            if h.active_jobs == 0 {
                break;
            }
            assert!(t_reap.elapsed() < Duration::from_secs(2));
            tokio::time::sleep(Duration::from_millis(15)).await;
        }

        let alive = unsafe { libc::kill(ffmpeg_pid, 0) == 0 };
        assert!(
            !alive,
            "ffmpeg subprocess {ffmpeg_pid} must be killed and reaped before active slot releases"
        );
        let _ = ff_shut_tx.send(());
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn webm_opus_upload_decodes_and_transcribes() {
    if Command::new("ffmpeg").arg("-version").output().is_err() {
        eprintln!("skipping webm opus integration test: ffmpeg not in PATH");
        return;
    }

    let dir = tempfile::tempdir().unwrap();
    let wav_path = dir.path().join("src.wav");
    let webm_path = dir.path().join("clip.webm");
    let samples: Vec<i16> = (0..16_000)
        .map(|i| if (i / 32) % 2 == 0 { 2400 } else { -2400 })
        .collect();
    write_pcm16_mono_wav_16k(&wav_path, &samples).unwrap();

    let enc = Command::new("ffmpeg")
        .args([
            "-hide_banner",
            "-loglevel",
            "error",
            "-nostdin",
            "-y",
            "-i",
        ])
        .arg(&wav_path)
        .args(["-c:a", "libopus", "-b:a", "24k", "-f", "webm"])
        .arg(&webm_path)
        .output()
        .unwrap();
    assert!(
        enc.status.success(),
        "ffmpeg webm opus encode failed: {}",
        String::from_utf8_lossy(&enc.stderr)
    );
    let webm_bytes = fs::read(&webm_path).unwrap();

    let srv = start_test_server(dir.path(), 1024 * 1024, 30, false).await;
    let (st, _, ok_body) = post_multipart(
        srv.addr,
        Some("Bearer test-secret-token"),
        "clip.webm",
        "audio/webm; codecs=opus",
        &webm_bytes,
        &[
            ("model", "local-asr-diarize"),
            ("response_format", "diarized_json"),
        ],
    );
    assert_eq!(st, 200, "unexpected webm response body: {ok_body}");
    let parsed: TranscriptionResponse = serde_json::from_str(&ok_body).unwrap();
    assert!(
        (parsed.duration - 1.0).abs() < 0.15,
        "decoded webm duration = {}, want ~1.0s",
        parsed.duration
    );
    assert_eq!(parsed.segments.len(), 1);
    assert_eq!(parsed.segments[0].speaker.as_deref(), Some("spk_0"));

    // Extension/MIME conflict with .webm must still return 415.
    let (st_bad, _, _) = post_multipart(
        srv.addr,
        Some("Bearer test-secret-token"),
        "clip.webm",
        "video/webm",
        &webm_bytes,
        &[("model", "local-asr-diarize")],
    );
    assert_eq!(st_bad, 415);

    tokio::time::sleep(Duration::from_millis(50)).await;
    assert_no_leftover_req_dirs(&srv.temp_dir);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn loopback_zero_config_skips_bearer_auth_and_reports_service_identity() {
    let dir = tempfile::tempdir().unwrap();
    let yaml = format!(
        r#"
server:
  listen_addr: "127.0.0.1:0"
  temp_dir: "{}"
models:
  cache_dir: "{}"
"#,
        dir.path().join("tmp").display(),
        dir.path().join("models").display()
    );
    let cfg = Config::from_sources(&CliArgs::default(), Some(&yaml), &HashMap::new()).unwrap();
    assert!(cfg.is_loopback_no_key());
    let engine = ControllableMockEngine::new(false);
    let state = AppState::new(&cfg, engine).unwrap();
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let (shutdown_tx, shutdown_rx) = oneshot::channel::<()>();
    tokio::spawn(async move {
        let _ = serve_with_shutdown(listener, state, async move {
            let _ = shutdown_rx.await;
        })
        .await;
    });

    let (st_h, _, hbody) = send_raw_http(
        addr,
        &format!("GET /healthz HTTP/1.1\r\nHost: {addr}\r\nConnection: close\r\n\r\n"),
        b"",
    );
    assert_eq!(st_h, 200);
    let health: HealthResponse = serde_json::from_str(&hbody).unwrap();
    assert_eq!(health.service, "heard-local-infer");
    assert_eq!(health.status, "ok");

    // POST without Authorization header succeeds on loopback no-key mode.
    let wav = make_speech_wav_bytes(800);
    let (st, _, ok_body) = post_multipart(
        addr,
        None,
        "good.wav",
        "audio/wav",
        &wav,
        &[
            ("model", "heard-local-infer"),
            ("response_format", "diarized_json"),
        ],
    );
    assert_eq!(st, 200, "body={ok_body}");
    assert_eq!(health.voiceprint_dim, Some(256));
    let _ = shutdown_tx.send(());
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn graceful_shutdown_returns_503_with_retry_after_never_499() {
    let dir = tempfile::tempdir().unwrap();
    let mut srv = start_test_server(dir.path(), 1024 * 1024, 30, true).await;
    let addr = srv.addr;
    let wav = make_speech_wav_bytes(1600);

    // 1. Send in-flight transcription request (held inside mock engine).
    let wav1 = wav.clone();
    let req1 = tokio::task::spawn_blocking(move || {
        post_multipart(
            addr,
            Some("Bearer test-secret-token"),
            "inflight.wav",
            "audio/wav",
            &wav1,
            &[("model", "local-asr-diarize")],
        )
    });

    // Wait until request 1 enters the active engine slot.
    srv.engine.started_notify.notified().await;

    // 2. Send a second request that waits in the FIFO queue behind request 1.
    let wav2 = wav.clone();
    let req2 = tokio::task::spawn_blocking(move || {
        post_multipart(
            addr,
            Some("Bearer test-secret-token"),
            "queued.wav",
            "audio/wav",
            &wav2,
            &[("model", "local-asr-diarize")],
        )
    });
    tokio::time::sleep(Duration::from_millis(80)).await;

    // 3. Trigger graceful server shutdown while both requests are live!
    if let Some(tx) = srv.shutdown_tx.take() {
        let _ = tx.send(());
    }

    let (st1, hdr1, body1) = req1.await.unwrap();
    let (st2, hdr2, body2) = req2.await.unwrap();

    assert_eq!(
        st1, 503,
        "in-flight request during shutdown must return 503 (never 499): hdr={hdr1}, body={body1}"
    );
    assert!(
        hdr1.to_ascii_lowercase().contains("retry-after:"),
        "in-flight shutdown 503 must include Retry-After header: {hdr1}"
    );
    assert_eq!(
        st2, 503,
        "queued request during shutdown must return 503 (never 499): hdr={hdr2}, body={body2}"
    );
    assert!(
        hdr2.to_ascii_lowercase().contains("retry-after:"),
        "queued shutdown 503 must include Retry-After header: {hdr2}"
    );
    assert_no_leftover_req_dirs(&srv.temp_dir);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn vad_endpoint_detects_speech_and_validates_threshold() {
    let dir = tempfile::tempdir().unwrap();
    let srv = start_test_server(dir.path(), 4 * 1024 * 1024, 30, false).await;
    let addr = srv.addr;

    // Construct a 3-second 16kHz WAV: [0..0.5s silence] [0.5..1.5s tone] [1.5..2.5s silence] [2.5..3.0s tone]
    let mut samples = vec![0i16; 16_000 * 3];
    for s in &mut samples[8_000..24_000] {
        *s = 6000;
    }
    for s in &mut samples[40_000..48_000] {
        *s = -6000;
    }
    let wav_path = dir.path().join("vad_test.wav");
    write_pcm16_mono_wav_16k(&wav_path, &samples).unwrap();
    let wav_bytes = fs::read(&wav_path).unwrap();

    let post_vad = |auth: Option<&str>, bytes: &[u8], fields: &[(&str, &str)]| {
        let boundary = "vad-boundary-42";
        let body = build_multipart_body(boundary, "vad_test.wav", "audio/wav", bytes, fields);
        let auth_hdr = auth
            .map(|a| format!("Authorization: {a}\r\n"))
            .unwrap_or_default();
        let head = format!(
            "POST /v1/audio/vad HTTP/1.1\r\nHost: {addr}\r\n{auth_hdr}Content-Type: multipart/form-data; boundary={boundary}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
            body.len()
        );
        send_raw_http(addr, &head, &body)
    };

    // Auth required
    let (st_unauth, _, _) = post_vad(None, &wav_bytes, &[]);
    assert_eq!(st_unauth, 401);

    // Invalid threshold rejected with 400
    for bad in ["0.0", "1.0", "-0.2", "NaN", "abc"] {
        let (st_bad, _, _) = post_vad(
            Some("Bearer test-secret-token"),
            &wav_bytes,
            &[("threshold", bad)],
        );
        assert_eq!(st_bad, 400, "threshold={bad} must return 400");
    }

    // Valid request returns stitched millisecond segments
    let (st_ok, _, body_ok) = post_vad(
        Some("Bearer test-secret-token"),
        &wav_bytes,
        &[("threshold", "0.5")],
    );
    assert_eq!(st_ok, 200, "body={body_ok}");
    let parsed: VadResponse = serde_json::from_str(&body_ok).unwrap();
    assert_eq!(parsed.segments.len(), 2, "segments={:?}", parsed.segments);
    assert!((parsed.segments[0].start_ms - 500).abs() <= 5);
    assert!((parsed.segments[0].end_ms - 1500).abs() <= 5);
    assert!((parsed.segments[1].start_ms - 2500).abs() <= 5);
    assert!((parsed.segments[1].end_ms - 3000).abs() <= 5);

    // Pure silence returns empty segments array
    let silent_path = dir.path().join("silent_vad.wav");
    write_pcm16_mono_wav_16k(&silent_path, &vec![0i16; 16_000 * 2]).unwrap();
    let silent_bytes = fs::read(&silent_path).unwrap();
    let (st_sil, _, body_sil) = post_vad(Some("Bearer test-secret-token"), &silent_bytes, &[]);
    assert_eq!(st_sil, 200);
    let sil_parsed: VadResponse = serde_json::from_str(&body_sil).unwrap();
    assert!(sil_parsed.segments.is_empty());

    assert_no_leftover_req_dirs(&srv.temp_dir);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn speaker_embeddings_endpoint_contract_and_limits() {
    let dir = tempfile::tempdir().unwrap();
    let srv = start_test_server(dir.path(), 8 * 1024 * 1024, 30, false).await;
    let addr = srv.addr;

    let speech_2s = make_speech_wav_bytes(16_000 * 2);
    let speech_half_s = make_speech_wav_bytes(8_000);

    let send_emb = |auth: Option<&str>, meta_json: &str, parts: &[(&str, &str, &[u8])]| {
        let boundary = "emb-boundary-77";
        let mut body = Vec::new();
        body.extend_from_slice(format!("--{boundary}\r\n").as_bytes());
        body.extend_from_slice(
            format!("Content-Disposition: form-data; name=\"meta\"\r\n\r\n{meta_json}\r\n")
                .as_bytes(),
        );
        for (field, filename, data) in parts {
            body.extend_from_slice(format!("--{boundary}\r\n").as_bytes());
            body.extend_from_slice(
                format!(
                    "Content-Disposition: form-data; name=\"{field}\"; filename=\"{filename}\"\r\nContent-Type: audio/wav\r\n\r\n"
                )
                .as_bytes(),
            );
            body.extend_from_slice(data);
            body.extend_from_slice(b"\r\n");
        }
        body.extend_from_slice(format!("--{boundary}--\r\n").as_bytes());
        let auth_hdr = auth
            .map(|a| format!("Authorization: {a}\r\n"))
            .unwrap_or_default();
        let head = format!(
            "POST /v1/audio/speaker-embeddings HTTP/1.1\r\nHost: {addr}\r\n{auth_hdr}Content-Type: multipart/form-data; boundary={boundary}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
            body.len()
        );
        send_raw_http(addr, &head, &body)
    };

    let valid_meta = r#"{"slices":[{"speaker_label":"spk_0","field":"file_0","source_type":"desktop_macos"},{"speaker_label":"spk_1","field":"file_1","source_type":"desktop_macos"}]}"#;

    // 1. Auth required -> 401
    let (st_unauth, _, _) = send_emb(
        None,
        valid_meta,
        &[
            ("file_0", "s0.wav", &speech_2s),
            ("file_1", "s1.wav", &speech_half_s),
        ],
    );
    assert_eq!(st_unauth, 401);

    // 2. Valid 2-slice extraction -> 200 OK with exact frozen wire shape
    let (st_ok, _, body_ok) = send_emb(
        Some("Bearer test-secret-token"),
        valid_meta,
        &[
            ("file_0", "s0.wav", &speech_2s),
            ("file_1", "s1.wav", &speech_half_s),
        ],
    );
    assert_eq!(st_ok, 200, "body={body_ok}");
    let resp: SpeakerEmbeddingsResponse = serde_json::from_str(&body_ok).unwrap();
    assert_eq!(resp.model_id, "wespeaker-cnceleb-resnet34-lm-v1");
    assert_eq!(resp.dim, 256);
    assert_eq!(resp.results.len(), 2);
    assert_eq!(resp.results[0].speaker_label, "spk_0");
    assert_eq!(resp.results[0].status, "ok");
    assert!(resp.results[0].vector_f32_b64.is_some());
    assert_eq!(resp.results[0].speech_ms, 2000);
    assert_eq!(resp.results[0].window_count, 1);
    assert_eq!(resp.results[0].dropped_outliers, 0);
    assert!(resp.results[0].quality_score > 0.0);

    assert_eq!(resp.results[1].speaker_label, "spk_1");
    assert_eq!(resp.results[1].status, "insufficient_speech");
    assert!(resp.results[1].vector_f32_b64.is_none());
    assert_eq!(resp.results[1].speech_ms, 500);

    // 3. > 64 slices rejected with 400
    let over_64_slices: Vec<String> = (0..65)
        .map(|i| format!(r#"{{"speaker_label":"spk_{i}","field":"file_{i}"}}"#))
        .collect();
    let over_64_meta = format!(r#"{{"slices":[{}]}}"#, over_64_slices.join(","));
    let (st_over, _, _) = send_emb(Some("Bearer test-secret-token"), &over_64_meta, &[]);
    assert_eq!(st_over, 400);

    // 4. Malformed meta JSON rejected with 400
    let (st_bad_json, _, _) = send_emb(Some("Bearer test-secret-token"), "{not-json", &[]);
    assert_eq!(st_bad_json, 400);

    // 5. Missing referenced slice part rejected with 400
    let (st_missing_part, _, _) = send_emb(
        Some("Bearer test-secret-token"),
        valid_meta,
        &[("file_0", "s0.wav", &speech_2s)],
    );
    assert_eq!(st_missing_part, 400);

    // 6. Duplicate speaker_label rejected with 400
    let dup_label_meta = r#"{"slices":[{"speaker_label":"spk_0","field":"file_0"},{"speaker_label":"spk_0","field":"file_1"}]}"#;
    let (st_dup_label, _, _) = send_emb(
        Some("Bearer test-secret-token"),
        dup_label_meta,
        &[
            ("file_0", "s0.wav", &speech_2s),
            ("file_1", "s1.wav", &speech_2s),
        ],
    );
    assert_eq!(st_dup_label, 400);

    // 7. Duplicate referenced field rejected with 400
    let dup_field_meta = r#"{"slices":[{"speaker_label":"spk_0","field":"file_0"},{"speaker_label":"spk_1","field":"file_0"}]}"#;
    let (st_dup_field, _, _) = send_emb(
        Some("Bearer test-secret-token"),
        dup_field_meta,
        &[("file_0", "s0.wav", &speech_2s)],
    );
    assert_eq!(st_dup_field, 400);

    // 8. Non-file_i unexpected multipart field rejected with 400
    let single_meta = r#"{"slices":[{"speaker_label":"spk_0","field":"file_0"}]}"#;
    let (st_extra_non_file, _, _) = send_emb(
        Some("Bearer test-secret-token"),
        single_meta,
        &[
            ("file_0", "s0.wav", &speech_2s),
            ("unexpected_part", "s1.wav", &speech_2s),
        ],
    );
    assert_eq!(st_extra_non_file, 400);

    // 9. Duplicate multipart part name rejected with 400
    let (st_dup_part, _, _) = send_emb(
        Some("Bearer test-secret-token"),
        single_meta,
        &[
            ("file_0", "s0.wav", &speech_2s),
            ("file_0", "s0_dup.wav", &speech_2s),
        ],
    );
    assert_eq!(st_dup_part, 400);

    // 10. Extra unreferenced file_1 part rejected with 400
    let (st_unref_part, _, _) = send_emb(
        Some("Bearer test-secret-token"),
        single_meta,
        &[
            ("file_0", "s0.wav", &speech_2s),
            ("file_1", "s1.wav", &speech_2s),
        ],
    );
    assert_eq!(st_unref_part, 400);

    // 11. Empty uploaded slice -> 422 Unprocessable Entity
    let (st_empty_slice, _, _) = send_emb(
        Some("Bearer test-secret-token"),
        single_meta,
        &[("file_0", "empty.wav", b"")],
    );
    assert_eq!(st_empty_slice, 422);

    // 12. Corrupt slice audio -> 422 Unprocessable Entity
    let (st_corrupt_slice, _, _) = send_emb(
        Some("Bearer test-secret-token"),
        single_meta,
        &[(
            "file_0",
            "corrupt.wav",
            b"NOT_A_VALID_WAV_HEADER_012345678901234567890123456789",
        )],
    );
    assert_eq!(st_corrupt_slice, 422);

    // 13. Oversized slice duration (> 120s per-slice cap, 121s 16kHz PCM16 WAV = ~3.87 MiB < 8 MiB upload limit) -> 422
    let oversized_121s = make_speech_wav_bytes(16_000 * 121);
    let (st_oversized_slice, _, body_oversized) = send_emb(
        Some("Bearer test-secret-token"),
        single_meta,
        &[("file_0", "too_long.wav", &oversized_121s)],
    );
    assert_eq!(
        st_oversized_slice, 422,
        "121s slice must exceed 120s voiceprint cap with 422, got {st_oversized_slice}: {body_oversized}"
    );

    // 14. Runtime / ORT failure -> 500 Internal Server Error
    srv.engine.fail_embeddings.store(true, Ordering::SeqCst);
    let (st_runtime_err, _, body_runtime_err) = send_emb(
        Some("Bearer test-secret-token"),
        single_meta,
        &[("file_0", "s0.wav", &speech_2s)],
    );
    assert_eq!(
        st_runtime_err, 500,
        "runtime/ORT failure must return 500, got {st_runtime_err}: {body_runtime_err}"
    );

    tokio::time::sleep(Duration::from_millis(50)).await;
    assert_no_leftover_req_dirs(&srv.temp_dir);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn graceful_shutdown_during_multipart_upload_returns_503_with_retry_after() {
    for endpoint in [
        "/v1/audio/transcriptions",
        "/v1/audio/vad",
        "/v1/audio/speaker-embeddings",
    ] {
        let dir = tempfile::tempdir().unwrap();
        let mut srv = start_test_server(dir.path(), 4 * 1024 * 1024, 30, false).await;
        let addr = srv.addr;
        let endpoint_owned = endpoint.to_owned();

        let client = tokio::task::spawn_blocking(move || {
            let mut s = TcpStream::connect(addr).unwrap();
            s.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
            let head = format!(
                "POST {endpoint_owned} HTTP/1.1\r\nHost: {addr}\r\nAuthorization: Bearer test-secret-token\r\nContent-Type: multipart/form-data; boundary=shutmp\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n"
            );
            s.write_all(head.as_bytes()).unwrap();
            let partial = if endpoint_owned.ends_with("speaker-embeddings") {
                b"--shutmp\r\nContent-Disposition: form-data; name=\"file_0\"; filename=\"part.wav\"\r\nContent-Type: audio/wav\r\n\r\nRIFF".as_slice()
            } else {
                b"--shutmp\r\nContent-Disposition: form-data; name=\"file\"; filename=\"part.wav\"\r\nContent-Type: audio/wav\r\n\r\nRIFF".as_slice()
            };
            s.write_all(format!("{:X}\r\n", partial.len()).as_bytes())
                .unwrap();
            s.write_all(partial).unwrap();
            s.write_all(b"\r\n").unwrap();
            s.flush().unwrap();

            let mut raw = Vec::new();
            let _ = s.read_to_end(&mut raw);
            let text = String::from_utf8_lossy(&raw).into_owned();
            let (hdr, body) = text.split_once("\r\n\r\n").unwrap_or((&text, ""));
            let code = hdr
                .lines()
                .next()
                .and_then(|l| l.split_whitespace().nth(1))
                .and_then(|c| c.parse::<u16>().ok())
                .unwrap_or(0);
            (code, hdr.to_owned(), body.to_owned())
        });

        // Give the handler time to enter multipart chunk reading.
        tokio::time::sleep(Duration::from_millis(80)).await;
        let t_shut = Instant::now();
        if let Some(tx) = srv.shutdown_tx.take() {
            let _ = tx.send(());
        }

        let (st, hdr, body) = client.await.unwrap();
        assert!(
            t_shut.elapsed() < Duration::from_secs(2),
            "shutdown during multipart upload on {endpoint} stalled: {:?}",
            t_shut.elapsed()
        );
        assert_eq!(
            st, 503,
            "shutdown during multipart upload on {endpoint} must return 503 (never 499): hdr={hdr}, body={body}"
        );
        assert!(
            hdr.to_ascii_lowercase().contains("retry-after:"),
            "shutdown 503 on {endpoint} must include Retry-After: {hdr}"
        );
        tokio::time::sleep(Duration::from_millis(50)).await;
        assert_no_leftover_req_dirs(&srv.temp_dir);
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn nearfield_filter_modes_and_form_fields_across_vad_and_transcriptions() {
    use heard_local_infer::config::PipelineConfig;
    use heard_local_infer::pipeline::{
        RawCrispAsrSegment, VadParams, filter_nearfield_sample_spans,
        filter_segments_by_nearfield, finalize_crispasr_segments, join_transcript_texts,
    };

    struct EnergyAcousticEngine {
        pipeline_cfg: PipelineConfig,
    }

    fn detect_energy_spans(pcm: &[f32], pad_ms: i32) -> Vec<SampleSpan> {
        let thresh = 0.01_f32;
        let pad_samples = ((pad_ms.max(0) as usize) * 16_000) / 1000;
        let mut spans = Vec::new();
        let mut in_speech: Option<usize> = None;
        for (idx, &s) in pcm.iter().enumerate() {
            if s.abs() >= thresh {
                if in_speech.is_none() {
                    in_speech = Some(idx);
                }
            } else if let Some(start) = in_speech.take()
                && idx - start >= 160
            {
                spans.push(SampleSpan {
                    start_sample: start.saturating_sub(pad_samples),
                    end_sample: (idx + pad_samples).min(pcm.len()),
                });
            }
        }
        if let Some(start) = in_speech
            && pcm.len() - start >= 160
        {
            spans.push(SampleSpan {
                start_sample: start.saturating_sub(pad_samples),
                end_sample: pcm.len(),
            });
        }
        spans
    }

    impl InferenceService for EnergyAcousticEngine {
        fn health_snapshot(&self) -> HealthEngineSnapshot {
            HealthEngineSnapshot {
                device: "mock-metal".to_owned(),
                asr_backend: "crispasr/vibevoice/vibevoice-asr-q4_k.gguf".to_owned(),
                diarizer_backend: "crispasr/native".to_owned(),
                vad_backend: "onnx/silero_vad.onnx".to_owned(),
                aligner_backend: None,
                models_loaded: true,
                voiceprint_dim: Some(256),
            }
        }

        fn run_vad_chunk(
            &self,
            job: VadChunkJob,
        ) -> oneshot::Receiver<Result<Vec<SampleSpan>, EngineError>> {
            let (tx, rx) = oneshot::channel();
            tokio::spawn(async move {
                let pcm = match read_pcm_f32_file(&job.pcm_file, Some(job.sample_count)) {
                    Ok(p) => p,
                    Err(e) => {
                        let _ = tx.send(Err(EngineError::Internal(e.to_string())));
                        return;
                    }
                };
                let _ = tx.send(Ok(detect_energy_spans(&pcm, 200)));
            });
            rx
        }

        fn transcribe(
            &self,
            job: TranscribeJob,
        ) -> oneshot::Receiver<Result<(TranscriptionResponse, PipelineMetrics), EngineError>> {
            let cfg = self.pipeline_cfg.clone();
            let (tx, rx) = oneshot::channel();
            tokio::spawn(async move {
                let _permit = job.permit;
                let _temp_guard = job.temp_guard;
                let samples = if let Some(ref path) = job.pcm_file {
                    match read_pcm_f32_file(path, Some(job.sample_count)) {
                        Ok(s) => s,
                        Err(e) => {
                            let _ = tx.send(Err(EngineError::Internal(e.to_string())));
                            return;
                        }
                    }
                } else {
                    Vec::new()
                };
                let raw_spans = detect_energy_spans(&samples, cfg.vad_speech_pad_ms);
                let raw_segs: Vec<RawCrispAsrSegment> = raw_spans
                    .iter()
                    .map(|sp| RawCrispAsrSegment {
                        start: sp.start_sample as f64 / 16_000.0,
                        end: sp.end_sample as f64 / 16_000.0,
                        speaker: Some("Speaker 0".to_owned()),
                        text: format!("seg_{}", sp.end_sample - sp.start_sample),
                        confidence: Some(0.95),
                        words: vec![],
                    })
                    .collect();
                let mut resp =
                    finalize_crispasr_segments(raw_segs, job.audio.duration_sec, job.format);
                if job.nearfield_filter {
                    let (kept, _) = filter_nearfield_sample_spans(&raw_spans, &samples, &cfg);
                    resp.segments = filter_segments_by_nearfield(resp.segments, &kept);
                    resp.text = join_transcript_texts(&resp.segments);
                }
                let _ = tx.send(Ok((resp, PipelineMetrics::default())));
            });
            rx
        }
    }

    let _ = VadParams {
        threshold: 0.5,
        min_speech_ms: 150,
        min_silence_ms: 800,
        speech_pad_ms: 200,
        max_speech_ms: 0,
    };

    let dir = tempfile::tempdir().unwrap();
    let dbfs_i16 = |db: f64| -> i16 { (32767.0 * 10.0_f64.powf(db / 20.0)).round() as i16 };

    // Fixture 1: Far-field only WAV (3s total: [0.5s..1.5s] at -35 dBFS -> |s| ≈ 0.0178 >= 0.01 VAD, < -24 dB anchor)
    let mut far_samples = vec![0i16; 16_000 * 3];
    let amp_far = dbfs_i16(-35.0);
    for (i, s) in far_samples[8_000..24_000].iter_mut().enumerate() {
        *s = if (i / 20) % 2 == 0 { amp_far } else { -amp_far };
    }
    let far_wav_path = dir.path().join("far_only.wav");
    write_pcm16_mono_wav_16k(&far_wav_path, &far_samples).unwrap();
    let far_wav_bytes = fs::read(&far_wav_path).unwrap();

    // Fixture 2: Mixed WAV (10s total, tested with nearfield_window_sec = 3.0s, merge_gap_sec = 0.5s):
    //   [0.5..1.2s] = -18 dBFS anchor (700ms >= 400ms, padded [0.3..1.4s]) -> opens window [0..4.4s]
    //   [2.7..3.4s] = -30 dBFS colleague reply (padded [2.5..3.6s], gap 1.1s > 800ms min_silence, inside 3s window) -> KEPT
    //   [7.5..8.5s] = -30 dBFS distant talk (padded [7.3..8.7s], outside 3s window, < -24 dB) -> FILTERED OUT
    let mut mixed_samples = vec![0i16; 16_000 * 10];
    let amp_anchor = dbfs_i16(-18.0);
    let amp_reply = dbfs_i16(-30.0);
    for (i, s) in mixed_samples[8_000..19_200].iter_mut().enumerate() {
        *s = if (i / 20) % 2 == 0 { amp_anchor } else { -amp_anchor };
    }
    for (i, s) in mixed_samples[43_200..54_400].iter_mut().enumerate() {
        *s = if (i / 20) % 2 == 0 { amp_reply } else { -amp_reply };
    }
    for (i, s) in mixed_samples[120_000..136_000].iter_mut().enumerate() {
        *s = if (i / 20) % 2 == 0 { amp_reply } else { -amp_reply };
    }
    let mixed_wav_path = dir.path().join("mixed.wav");
    write_pcm16_mono_wav_16k(&mixed_wav_path, &mixed_samples).unwrap();
    let mixed_wav_bytes = fs::read(&mixed_wav_path).unwrap();

    let post_endpoint = |addr: SocketAddr, endpoint: &str, bytes: &[u8], fields: &[(&str, &str)]| {
        let boundary = "nf-test-boundary-88";
        let body = build_multipart_body(boundary, "clip.wav", "audio/wav", bytes, fields);
        let head = format!(
            "POST {endpoint} HTTP/1.1\r\nHost: {addr}\r\nAuthorization: Bearer test-secret-token\r\nContent-Type: multipart/form-data; boundary={boundary}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
            body.len()
        );
        send_raw_http(addr, &head, &body)
    };

    for mode in ["request", "always", "off"] {
        let mode_dir = dir.path().join(format!("mode-{mode}"));
        let yaml = format!(
            r#"
server:
  listen_addr: "127.0.0.1:0"
  temp_dir: "{}"
auth:
  api_key: "test-secret-token"
models:
  cache_dir: "{}"
pipeline:
  nearfield_filter_mode: "{mode}"
  nearfield_anchor_db: -24.0
  nearfield_anchor_min_ms: 400
  nearfield_keep_db: -34.0
  nearfield_window_sec: 3.0
"#,
            mode_dir.join("tmp").display(),
            mode_dir.join("models").display()
        );
        let cfg = Config::from_sources(&CliArgs::default(), Some(&yaml), &HashMap::new()).unwrap();
        let engine = Arc::new(EnergyAcousticEngine {
            pipeline_cfg: cfg.pipeline.clone(),
        });
        let state = AppState::new(&cfg, engine).unwrap();
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let (shut_tx, shut_rx) = oneshot::channel::<()>();
        tokio::spawn(async move {
            let _ = serve_with_shutdown(listener, state, async move {
                let _ = shut_rx.await;
            })
            .await;
        });

        // 1. Invalid non-empty `nearfield_filter` value -> 400 invalid_request_error on BOTH endpoints regardless of mode!
        for bad_val in ["invalid", "2", "maybe"] {
            let (st_v, _, body_v) = post_endpoint(
                addr,
                "/v1/audio/vad",
                &far_wav_bytes,
                &[("nearfield_filter", bad_val)],
            );
            assert_eq!(st_v, 400, "mode={mode} vad bad_val={bad_val}: {body_v}");
            assert!(body_v.contains("invalid_request_error"), "body={body_v}");

            let (st_t, _, body_t) = post_endpoint(
                addr,
                "/v1/audio/transcriptions",
                &far_wav_bytes,
                &[("model", "local-asr"), ("nearfield_filter", bad_val)],
            );
            assert_eq!(st_t, 400, "mode={mode} asr bad_val={bad_val}: {body_t}");
            assert!(body_t.contains("invalid_request_error"), "body={body_t}");
        }

        // 2. Test omitted, empty "", true variants, and false variants across both endpoints:
        let cases: &[(&str, Option<&str>, bool)] = &[
            ("omitted", None, mode == "always"),
            ("empty", Some("   "), mode == "always"),
            ("true", Some("true"), mode != "off"),
            ("YES", Some("YES"), mode != "off"),
            ("1", Some("1"), mode != "off"),
            ("On", Some("On"), mode != "off"),
            ("false", Some("false"), mode == "always"),
            ("NO", Some("NO"), mode == "always"),
            ("0", Some("0"), mode == "always"),
            ("Off", Some("Off"), mode == "always"),
        ];

        for &(label, field_opt, expect_filtered) in cases {
            let mut vad_fields = Vec::new();
            let mut asr_fields = vec![("model", "local-asr"), ("response_format", "diarized_json")];
            if let Some(v) = field_opt {
                vad_fields.push(("nearfield_filter", v));
                asr_fields.push(("nearfield_filter", v));
            }

            // Far-only WAV: 0 segments when filtered, 1 segment when unfiltered
            let (st_vf, _, body_vf) =
                post_endpoint(addr, "/v1/audio/vad", &far_wav_bytes, &vad_fields);
            assert_eq!(st_vf, 200, "mode={mode} case={label} vad far: {body_vf}");
            let vad_far: VadResponse = serde_json::from_str(&body_vf).unwrap();
            let expected_far_len = if expect_filtered { 0 } else { 1 };
            assert_eq!(
                vad_far.segments.len(),
                expected_far_len,
                "mode={mode} case={label} vad far segments={:?}",
                vad_far.segments
            );

            let (st_tf, _, body_tf) = post_endpoint(
                addr,
                "/v1/audio/transcriptions",
                &far_wav_bytes,
                &asr_fields,
            );
            assert_eq!(st_tf, 200, "mode={mode} case={label} asr far: {body_tf}");
            let tr_far: TranscriptionResponse = serde_json::from_str(&body_tf).unwrap();
            assert_eq!(
                tr_far.segments.len(),
                expected_far_len,
                "mode={mode} case={label} asr far segments={:?}",
                tr_far.segments
            );

            // Mixed WAV: 2 segments when filtered (anchor + in-window reply), 3 segments when unfiltered
            let (st_vm, _, body_vm) =
                post_endpoint(addr, "/v1/audio/vad", &mixed_wav_bytes, &vad_fields);
            assert_eq!(st_vm, 200);
            let vad_mix: VadResponse = serde_json::from_str(&body_vm).unwrap();
            let expected_mix_len = if expect_filtered { 2 } else { 3 };
            assert_eq!(
                vad_mix.segments.len(),
                expected_mix_len,
                "mode={mode} case={label} vad mix segments={:?}",
                vad_mix.segments
            );

            let (st_tm, _, body_tm) = post_endpoint(
                addr,
                "/v1/audio/transcriptions",
                &mixed_wav_bytes,
                &asr_fields,
            );
            assert_eq!(st_tm, 200);
            let tr_mix: TranscriptionResponse = serde_json::from_str(&body_tm).unwrap();
            assert_eq!(
                tr_mix.segments.len(),
                expected_mix_len,
                "mode={mode} case={label} asr mix segments={:?}",
                tr_mix.segments
            );
        }

        let _ = shut_tx.send(());
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn vad_200ms_silence_padding_around_150ms_burst_does_not_open_nearfield_window() {
    use heard_local_infer::config::PipelineConfig;
    use heard_local_infer::pipeline::{
        RawCrispAsrSegment, filter_nearfield_sample_spans, filter_segments_by_nearfield,
        finalize_crispasr_segments, join_transcript_texts,
    };

    fn detect_padded_spans(pcm: &[f32], pad_ms: i32) -> Vec<SampleSpan> {
        let pad = ((pad_ms.max(0) as usize) * 16_000) / 1000;
        let mut raw = Vec::new();
        let mut in_sp: Option<usize> = None;
        for (i, &s) in pcm.iter().enumerate() {
            if s.abs() >= 0.01 {
                if in_sp.is_none() {
                    in_sp = Some(i);
                }
            } else if let Some(st) = in_sp.take()
                && i - st >= 160
            {
                raw.push(SampleSpan {
                    start_sample: st.saturating_sub(pad),
                    end_sample: (i + pad).min(pcm.len()),
                });
            }
        }
        if let Some(st) = in_sp
            && pcm.len() - st >= 160
        {
            raw.push(SampleSpan {
                start_sample: st.saturating_sub(pad),
                end_sample: pcm.len(),
            });
        }
        raw
    }

    struct PaddedTestEngine(PipelineConfig);
    impl InferenceService for PaddedTestEngine {
        fn health_snapshot(&self) -> HealthEngineSnapshot {
            HealthEngineSnapshot {
                device: "mock-metal".to_owned(),
                asr_backend: "crispasr/vibevoice/vibevoice-asr-q4_k.gguf".to_owned(),
                diarizer_backend: "crispasr/native".to_owned(),
                vad_backend: "onnx/silero_vad.onnx".to_owned(),
                aligner_backend: None,
                models_loaded: true,
                voiceprint_dim: Some(256),
            }
        }
        fn run_vad_chunk(
            &self,
            job: VadChunkJob,
        ) -> oneshot::Receiver<Result<Vec<SampleSpan>, EngineError>> {
            let pad_ms = self.0.vad_speech_pad_ms;
            let (tx, rx) = oneshot::channel();
            tokio::spawn(async move {
                let pcm = read_pcm_f32_file(&job.pcm_file, Some(job.sample_count)).unwrap();
                let _ = tx.send(Ok(detect_padded_spans(&pcm, pad_ms)));
            });
            rx
        }
        fn transcribe(
            &self,
            job: TranscribeJob,
        ) -> oneshot::Receiver<Result<(TranscriptionResponse, PipelineMetrics), EngineError>> {
            let cfg = self.0.clone();
            let (tx, rx) = oneshot::channel();
            tokio::spawn(async move {
                let _p = job.permit;
                let _g = job.temp_guard;
                let samples =
                    read_pcm_f32_file(job.pcm_file.as_ref().unwrap(), Some(job.sample_count))
                        .unwrap();
                let raw_spans = detect_padded_spans(&samples, cfg.vad_speech_pad_ms);
                let raw_segs: Vec<RawCrispAsrSegment> = raw_spans
                    .iter()
                    .map(|sp| RawCrispAsrSegment {
                        start: sp.start_sample as f64 / 16_000.0,
                        end: sp.end_sample as f64 / 16_000.0,
                        speaker: Some("Speaker 0".to_owned()),
                        text: format!("n={}", sp.end_sample - sp.start_sample),
                        confidence: Some(0.95),
                        words: vec![],
                    })
                    .collect();
                let mut resp =
                    finalize_crispasr_segments(raw_segs, job.audio.duration_sec, job.format);
                if job.nearfield_filter {
                    let (kept, _) = filter_nearfield_sample_spans(&raw_spans, &samples, &cfg);
                    resp.segments = filter_segments_by_nearfield(resp.segments, &kept);
                    resp.text = join_transcript_texts(&resp.segments);
                }
                let _ = tx.send(Ok((resp, PipelineMetrics::default())));
            });
            rx
        }
    }

    let dir = tempfile::tempdir().unwrap();
    let yaml = format!(
        r#"
server:
  listen_addr: "127.0.0.1:0"
  temp_dir: "{}"
auth:
  api_key: "test-secret-token"
models:
  cache_dir: "{}"
"#,
        dir.path().join("tmp").display(),
        dir.path().join("models").display()
    );
    let cfg = Config::from_sources(&CliArgs::default(), Some(&yaml), &HashMap::new()).unwrap();
    assert_eq!(cfg.pipeline.vad_speech_pad_ms, 200);
    assert_eq!(cfg.pipeline.nearfield_anchor_min_ms, 400);

    let state = AppState::new(&cfg, Arc::new(PaddedTestEngine(cfg.pipeline.clone()))).unwrap();
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let (shut_tx, shut_rx) = oneshot::channel::<()>();
    tokio::spawn(async move {
        let _ = serve_with_shutdown(listener, state, async move {
            let _ = shut_rx.await;
        })
        .await;
    });

    // 14s WAV: [1.20s..1.35s] = 150ms @ -18 dBFS (padded by ±200ms -> [1.00s..1.55s] = 550ms total!)
    //          [10.0s..11.5s] = 1.5s @ -30 dBFS background colleague (within ±45s if window opened!)
    let mut samples = vec![0i16; 16_000 * 14];
    let amp_loud = (32767.0 * 10.0_f64.powf(-18.0 / 20.0)).round() as i16;
    let amp_bg = (32767.0 * 10.0_f64.powf(-30.0 / 20.0)).round() as i16;
    for (i, s) in samples[19_200..21_600].iter_mut().enumerate() {
        *s = if (i / 20) % 2 == 0 { amp_loud } else { -amp_loud };
    }
    for (i, s) in samples[160_000..184_000].iter_mut().enumerate() {
        *s = if (i / 20) % 2 == 0 { amp_bg } else { -amp_bg };
    }
    let wav_path = dir.path().join("padded_150ms.wav");
    write_pcm16_mono_wav_16k(&wav_path, &samples).unwrap();
    let wav_bytes = fs::read(&wav_path).unwrap();

    // 1. /v1/audio/vad with nearfield_filter=true keeps ONLY the 550ms padded burst, drops 10s background!
    let boundary = "pad-test-bound";
    let vad_body = build_multipart_body(
        boundary,
        "padded.wav",
        "audio/wav",
        &wav_bytes,
        &[("nearfield_filter", "true")],
    );
    let vad_head = format!(
        "POST /v1/audio/vad HTTP/1.1\r\nHost: {addr}\r\nAuthorization: Bearer test-secret-token\r\nContent-Type: multipart/form-data; boundary={boundary}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
        vad_body.len()
    );
    let (st_v, _, body_v) = send_raw_http(addr, &vad_head, &vad_body);
    assert_eq!(st_v, 200, "body={body_v}");
    let vad_resp: VadResponse = serde_json::from_str(&body_v).unwrap();
    assert_eq!(
        vad_resp.segments.len(),
        1,
        "150ms burst padded to 550ms must NOT open window for 10s background: {:?}",
        vad_resp.segments
    );
    assert!((vad_resp.segments[0].start_ms - 1000).abs() <= 5);
    assert!((vad_resp.segments[0].end_ms - 1550).abs() <= 5);

    // 2. /v1/audio/transcriptions with nearfield_filter=true also keeps ONLY the short burst!
    let (st_t, _, body_t) = post_multipart(
        addr,
        Some("Bearer test-secret-token"),
        "padded.wav",
        "audio/wav",
        &wav_bytes,
        &[("model", "local-asr"), ("nearfield_filter", "true")],
    );
    assert_eq!(st_t, 200, "body={body_t}");
    let tr_resp: TranscriptionResponse = serde_json::from_str(&body_t).unwrap();
    assert_eq!(tr_resp.segments.len(), 1);
    assert!(tr_resp.segments[0].end < 2.0);

    let _ = shut_tx.send(());
}

#[test]
#[ignore = "requires local cached models (run with -- --ignored)"]
fn live_silero_vad_200ms_padding_on_150ms_speech_does_not_open_window_when_cached() {
    let home = PathBuf::from(
        std::env::var_os("HOME")
            .expect("HOME environment variable must be set for live Silero ONNX VAD test"),
    );
    let models_dir = home.join(".cache").join("heard-local-infer").join("models");
    let vad_onnx = models_dir.join("silero_vad.onnx");
    let ort_dir = home
        .join(".cache")
        .join("heard-local-infer")
        .join("native")
        .join("onnxruntime-osx-arm64-1.22.0")
        .join("lib");
    assert!(
        vad_onnx.is_file(),
        "missing cached Silero VAD model: {}",
        vad_onnx.display()
    );
    assert!(
        ort_dir.is_dir(),
        "missing cached ONNX Runtime native library dir: {}",
        ort_dir.display()
    );
    assert!(
        Command::new("say")
            .arg("-v")
            .arg("?")
            .output()
            .is_ok_and(|o| o.status.success()),
        "macOS `say` command is required for live Silero VAD padding test"
    );
    assert!(
        Command::new("ffmpeg")
            .arg("-version")
            .output()
            .is_ok_and(|o| o.status.success()),
        "`ffmpeg` is required for live Silero VAD padding test"
    );

    let dir = tempfile::tempdir().unwrap();
    let short_aiff = dir.path().join("short.aiff");
    let bg_aiff = dir.path().join("bg.aiff");
    let short_pcm = dir.path().join("short.s16");
    let bg_pcm = dir.path().join("bg.s16");

    assert!(
        Command::new("say")
            .args(["-o"])
            .arg(&short_aiff)
            .arg("好")
            .status()
            .is_ok_and(|s| s.success()),
        "`say` synthesis failed for short clip"
    );
    assert!(
        Command::new("say")
            .args(["-o"])
            .arg(&bg_aiff)
            .arg("我们今天下午再讨论一下这个接口方案")
            .status()
            .is_ok_and(|s| s.success()),
        "`say` synthesis failed for background clip"
    );

    for (src, dst) in [(&short_aiff, &short_pcm), (&bg_aiff, &bg_pcm)] {
        let ok = Command::new("ffmpeg")
            .args(["-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-i"])
            .arg(src)
            .args(["-ac", "1", "-ar", "16000", "-f", "s16le"])
            .arg(dst)
            .status()
            .is_ok_and(|s| s.success());
        assert!(ok, "ffmpeg s16le conversion failed");
    }

    let read_i16 = |p: &Path| -> Vec<i16> {
        let raw = fs::read(p).unwrap();
        let mut v: Vec<i16> = raw
            .as_chunks::<2>()
            .0
            .iter()
            .map(|&c| i16::from_le_bytes(c))
            .collect();
        // Trim leading/trailing near-silence produced by TTS
        while v.first().is_some_and(|s| s.unsigned_abs() < 400) {
            v.remove(0);
        }
        while v.last().is_some_and(|s| s.unsigned_abs() < 400) {
            v.pop();
        }
        v
    };

    let scale_to_dbfs = |src: &[i16], target_dbfs: f64| -> Vec<i16> {
        let sum_sq: f64 = src
            .iter()
            .map(|&x| {
                let f = f64::from(x) / 32768.0;
                f * f
            })
            .sum();
        let rms = (sum_sq / (src.len().max(1) as f64)).sqrt().max(1e-6);
        let target_rms = 10.0_f64.powf(target_dbfs / 20.0);
        let gain = target_rms / rms;
        src.iter()
            .map(|&x| ((f64::from(x) * gain).round().clamp(-32767.0, 32767.0)) as i16)
            .collect()
    };

    let mut short_active = read_i16(&short_pcm);
    assert!(
        short_active.len() >= 2400,
        "TTS burst too short: {}",
        short_active.len()
    );
    // Truncate strictly to 150ms (2400 samples @ 16 kHz) and normalize RMS to -16 dBFS (> -24 dB anchor!)
    short_active.truncate(2400);
    let short_scaled = scale_to_dbfs(&short_active, -16.0);

    let bg_active = read_i16(&bg_pcm);
    assert!(bg_active.len() >= 16_000);
    // Normalize background colleague utterance to -30 dBFS (between -34 keep_db and -24 anchor_db!)
    let bg_scaled = scale_to_dbfs(&bg_active, -30.0);

    // Place 150ms loud burst at t=1.20s..1.35s, and -30 dBFS background speech at t=10.0s..
    let total_len = 16_000 * 15;
    let mut mix = vec![0i16; total_len];
    mix[19_200..19_200 + short_scaled.len()].copy_from_slice(&short_scaled);
    let bg_end = (160_000 + bg_scaled.len()).min(total_len - 8_000);
    mix[160_000..bg_end].copy_from_slice(&bg_scaled[..bg_end - 160_000]);

    let wav_path = dir.path().join("live_silero_pad.wav");
    write_pcm16_mono_wav_16k(&wav_path, &mix).unwrap();
    let wav_bytes = fs::read(&wav_path).unwrap();

    let port = std::net::TcpListener::bind("127.0.0.1:0")
        .unwrap()
        .local_addr()
        .unwrap()
        .port();
    let cfg_path = dir.path().join("config.yaml");
    fs::write(
        &cfg_path,
        format!(
            r#"
server:
  listen_addr: "127.0.0.1:{port}"
  temp_dir: "{}"
  preload: false
  idle_unload_sec: 10
models:
  cache_dir: "{}"
  native_lib_dir: "{}"
  vad_path: "{}"
  auto_download: false
"#,
            dir.path().join("tmp").display(),
            dir.path().join("models").display(),
            ort_dir.display(),
            vad_onnx.display()
        ),
    )
    .unwrap();

    struct ChildGuard(std::process::Child);
    impl Drop for ChildGuard {
        fn drop(&mut self) {
            let _ = self.0.kill();
            let _ = self.0.wait();
        }
    }

    let bin = env!("CARGO_BIN_EXE_heard-local-infer");
    let child = Command::new(bin)
        .arg("--config")
        .arg(&cfg_path)
        .stdout(std::process::Stdio::piped())
        .stderr(std::process::Stdio::piped())
        .spawn()
        .unwrap();
    let _guard = ChildGuard(child);

    let addr: SocketAddr = format!("127.0.0.1:{port}").parse().unwrap();
    let t0 = Instant::now();
    loop {
        if let Ok(mut s) = TcpStream::connect(addr) {
            let _ = s.write_all(
                format!("GET /healthz HTTP/1.1\r\nHost: {addr}\r\nConnection: close\r\n\r\n")
                    .as_bytes(),
            );
            let mut resp = String::new();
            let _ = s.read_to_string(&mut resp);
            if resp.starts_with("HTTP/1.1 200") {
                break;
            }
        }
        assert!(t0.elapsed() < Duration::from_secs(10));
        std::thread::sleep(Duration::from_millis(30));
    }

    let call_vad = |nf: &str| -> VadResponse {
        let boundary = "live-silero-nf-bound";
        let body = build_multipart_body(
            boundary,
            "live.wav",
            "audio/wav",
            &wav_bytes,
            &[("nearfield_filter", nf)],
        );
        let head = format!(
            "POST /v1/audio/vad HTTP/1.1\r\nHost: {addr}\r\nContent-Type: multipart/form-data; boundary={boundary}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
            body.len()
        );
        let (st, _, resp_body) = send_raw_http(addr, &head, &body);
        assert_eq!(st, 200, "nf={nf} body={resp_body}");
        serde_json::from_str(&resp_body).unwrap()
    };

    // 1. With nearfield_filter=false: real Silero VAD v6.2 detects BOTH the 150ms burst (padded by
    //    ±200ms to >= 400ms total span!) AND the -30 dBFS background speech at 10s!
    let off = call_vad("false");
    assert!(
        off.segments.len() >= 2,
        "expected real Silero VAD to detect both 150ms burst and 10s background, got {:?}",
        off.segments
    );
    let padded_dur_ms = off.segments[0].end_ms - off.segments[0].start_ms;
    assert!(
        padded_dur_ms >= 400,
        "expected real Silero VAD ±200ms pad to inflate 150ms burst to >= 400ms, got {padded_dur_ms}ms ({:?})",
        off.segments[0]
    );

    // 2. With nearfield_filter=true: loud_ms (~150ms < 400ms) prevents the padded 500ms+ span from
    //    opening a ±45s window, so ONLY the near-field burst is kept and the 10s background is dropped!
    let on = call_vad("true");
    assert_eq!(
        on.segments.len(),
        1,
        "150ms burst padded by real Silero VAD must NOT open window for 10s background: off={:?}, on={:?}",
        off.segments,
        on.segments
    );
    assert!(on.segments[0].end_ms < 2500);
}


#[cfg(unix)]
#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn crispasr_vibevoice_cli_and_align_only_end_to_end_with_mock_binary() {
    use std::os::unix::fs::PermissionsExt;
    use heard_local_infer::engine::CrispAsrEngine;

    let dir = tempfile::tempdir().unwrap();
    let args_log = dir.path().join("invocations.log");
    let fake_bin = dir.path().join("mock-crispasr");

    let script = format!(
        r#"#!/bin/sh
printf '%s\n' "$*" >> "{}"
MODE="cli"
OUT_PREFIX=""
TEXT_FILE=""
REF_TEXT=""
for arg in "$@"; do
  if [ "$arg" = "--align-only" ]; then MODE="align"; fi
done
if [ "$MODE" = "cli" ]; then
  # Verify VibeVoice CLI invariants: --lid-backend off, --chunk-seconds 0, --context, NO -am
  echo "$*" | grep -q -- "--backend vibevoice" || exit 41
  echo "$*" | grep -q -- "--lid-backend off" || exit 42
  echo "$*" | grep -q -- "--chunk-seconds 0" || exit 43
  echo "$*" | grep -q -- "--context CoreAudio, Tailscale" || exit 44
  if echo "$*" | grep -q -- " -am "; then exit 45; fi
  while [ $# -gt 0 ]; do
    if [ "$1" = "-of" ]; then OUT_PREFIX="$2"; shift 2; else shift; fi
  done
  cat <<'JSON' > "${{OUT_PREFIX}}.json"
{{
  "crispasr": {{"backend": "vibevoice", "model": "vibevoice-asr-q4_k.gguf", "language": "auto"}},
  "transcription": [
    {{"offsets": {{"from": 0, "to": 2000}}, "speaker": "(Speaker 2) ", "text": "Hello team."}},
    {{"offsets": {{"from": 2000, "to": 3500}}, "speaker": "(Speaker 2) ", "text": "[Environmental Sounds]"}},
    {{"offsets": {{"from": 3500, "to": 5500}}, "speaker": "(Speaker 0) ", "text": "Clean reply."}},
    {{"offsets": {{"from": 5600, "to": 7500}}, "speaker": "(Speaker 0) ", "text": "COLLAPSE_ME"}}
  ]
}}
JSON
  exit 0
fi

while [ $# -gt 0 ]; do
  case "$1" in
    --text-file) TEXT_FILE="$2"; shift 2 ;;
    --ref-text) REF_TEXT="$2"; shift 2 ;;
    *) shift ;;
  esac
done
if [ -n "$TEXT_FILE" ]; then
  if grep -q "Environmental Sounds" "$TEXT_FILE"; then
    echo "placeholder leaked into --align-only!" >&2
    exit 99
  fi
  if grep -q "COLLAPSE_ME" "$TEXT_FILE"; then
    echo "crispasr[aligner-qwen3]: isolated zero-duration unit; discarding alignment" >&2
    exit 10
  fi
  echo '[{{"text":"Hello team.","start":0.0,"end":1.8,"words":[{{"word":"Hello","start":0.0,"end":0.8}},{{"word":"team.","start":0.8,"end":1.8}}]}}]'
  exit 0
fi
if [ "$REF_TEXT" = "COLLAPSE_ME" ]; then
  exit 10
fi
echo '[{{"word":"Clean","start":0.16,"end":0.9}},{{"word":"reply.","start":0.9,"end":1.8}}]'
exit 0
"#,
        args_log.display()
    );
    fs::write(&fake_bin, script).unwrap();
    fs::set_permissions(&fake_bin, fs::Permissions::from_mode(0o755)).unwrap();

    let mut fake_gguf = b"GGUF".to_vec();
    fake_gguf.extend_from_slice(&3u32.to_le_bytes());
    fake_gguf.resize(128, 0x11);
    let model_path = dir.path().join("vibevoice-asr-q4_k.gguf");
    let aligner_path = dir.path().join("qwen3-forced-aligner-0.6b-q4_k.gguf");
    fs::write(&model_path, &fake_gguf).unwrap();
    fs::write(&aligner_path, &fake_gguf).unwrap();

    let yaml = format!(
        r#"
server:
  listen_addr: "127.0.0.1:0"
  temp_dir: "{}"
auth:
  api_key: "test-secret-token"
models:
  cache_dir: "{}"
  crispasr_bin: "{}"
  auto_download: false
  backend: "vibevoice"
  model_path: "{}"
  aligner_model_path: "{}"
  diarize_method: "native"
"#,
        dir.path().join("tmp").display(),
        dir.path().join("models").display(),
        fake_bin.display(),
        model_path.display(),
        aligner_path.display()
    );
    let cfg = Config::from_sources(&CliArgs::default(), Some(&yaml), &HashMap::new()).unwrap();
    let inst_temp = heard_local_infer::server::InstanceTempRoot::initialize(&cfg.server.temp_dir)
        .unwrap();
    let engine = CrispAsrEngine::spawn_with_temp_dir(&cfg, inst_temp.path().to_path_buf()).unwrap();
    let state = AppState::new_with_temp_root(&cfg, engine, inst_temp);
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let (shut_tx, shut_rx) = oneshot::channel::<()>();
    tokio::spawn(async move {
        let _ = serve_with_shutdown(listener, state, async move {
            let _ = shut_rx.await;
        })
        .await;
    });

    let wav_bytes = make_speech_wav_bytes(16_000 * 8);
    let (st, _, body) = post_multipart(
        addr,
        Some("Bearer test-secret-token"),
        "meeting.wav",
        "audio/wav",
        &wav_bytes,
        &[
            ("model", "local-asr-diarize"),
            ("response_format", "diarized_json"),
            ("prompt", "CoreAudio, Tailscale"),
        ],
    );
    assert_eq!(st, 200, "body={body}");
    let resp: TranscriptionResponse = serde_json::from_str(&body).unwrap();
    assert_eq!(resp.segments.len(), 4);
    assert_eq!(resp.segments[0].speaker.as_deref(), Some("spk_0"));
    assert_eq!(resp.segments[0].words.len(), 2);
    assert_eq!(resp.segments[0].words[0].word, "Hello");
    assert_eq!(resp.segments[1].text, "[Environmental Sounds]");
    assert!(resp.segments[1].words.is_empty());
    assert_eq!(resp.segments[2].speaker.as_deref(), Some("spk_1"));
    assert_eq!(resp.segments[2].words.len(), 2);
    assert_eq!(resp.segments[2].words[0].word, "Clean");
    assert!(resp.segments[2].words[0].start >= 3.3);
    assert_eq!(resp.segments[3].text, "COLLAPSE_ME");
    assert!(
        resp.segments[3].words.is_empty(),
        "RC=10 segment must fall back losslessly to segment timestamps"
    );
    assert_eq!(resp.segments[3].start, 5.6);
    assert_eq!(resp.segments[3].end, 7.5);

    let _ = shut_tx.send(());
}

#[test]
#[ignore]
fn mock_crispasr_http_server_helper() {
    let port: u16 = std::env::var("MOCK_CRISPASR_PORT")
        .expect("MOCK_CRISPASR_PORT")
        .parse()
        .expect("valid port");
    if let Ok(pid_file) = std::env::var("MOCK_CRISPASR_PID_FILE") {
        let _ = fs::write(&pid_file, std::process::id().to_string());
    }
    let listener = std::net::TcpListener::bind(("127.0.0.1", port)).expect("bind mock crispasr");
    for stream in listener.incoming().flatten() {
        let mut s = stream;
        let _ = s.set_read_timeout(Some(Duration::from_secs(2)));
        let mut buf = vec![0u8; 64 * 1024];
        let n = s.read(&mut buf).unwrap_or(0);
        let req = String::from_utf8_lossy(&buf[..n]);
        let first_line = req.lines().next().unwrap_or("");
        if first_line.starts_with("GET /health") {
            let body = r#"{"status":"ok","backend":"qwen3"}"#;
            let resp = format!(
                "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            );
            let _ = s.write_all(resp.as_bytes());
        } else if first_line.starts_with("POST /v1/audio/transcriptions") {
            let body = r#"{"task":"transcribe","language":"en","duration":2.0,"text":"Server mode works.","segments":[{"id":0,"start":0.0,"end":1.9,"text":"Server mode works.","speaker":"A","type":"transcript.text.segment","words":[{"word":"Server","start":0.0,"end":0.6},{"word":"mode","start":0.6,"end":1.1},{"word":"works.","start":1.1,"end":1.9}]}]}"#;
            let resp = format!(
                "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            );
            let _ = s.write_all(resp.as_bytes());
        }
    }
}

#[cfg(unix)]
#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn crispasr_managed_server_spawns_forwards_and_kills_on_idle_unload() {
    use std::os::unix::fs::PermissionsExt;
    use heard_local_infer::engine::CrispAsrEngine;

    let dir = tempfile::tempdir().unwrap();
    let pid_file = dir.path().join("child.pid");
    let fake_bin = dir.path().join("mock-crispasr-server");
    let test_exe = std::env::current_exe().unwrap();

    // Pure-Rust child process wrapper (zero Python!): parses `--port` and execs our ignored test helper.
    let script = format!(
        r#"#!/bin/sh
PORT=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--port" ]; then PORT="$2"; shift 2; else shift; fi
done
export MOCK_CRISPASR_PORT="$PORT"
export MOCK_CRISPASR_PID_FILE="{}"
exec "{}" --exact mock_crispasr_http_server_helper --ignored --nocapture
"#,
        pid_file.display(),
        test_exe.display()
    );
    fs::write(&fake_bin, script).unwrap();
    fs::set_permissions(&fake_bin, fs::Permissions::from_mode(0o755)).unwrap();

    let mut fake_gguf = b"GGUF".to_vec();
    fake_gguf.extend_from_slice(&3u32.to_le_bytes());
    fake_gguf.resize(128, 0x22);
    let model_path = dir.path().join("qwen3-asr-1.7b-q8_0.gguf");
    fs::write(&model_path, &fake_gguf).unwrap();

    let yaml = format!(
        r#"
server:
  listen_addr: "127.0.0.1:0"
  temp_dir: "{}"
  idle_unload_sec: 1
auth:
  api_key: "test-secret-token"
models:
  cache_dir: "{}"
  crispasr_bin: "{}"
  auto_download: false
  backend: "qwen3"
  model_path: "{}"
  aligner_file: ""
  diarize_method: "native"
"#,
        dir.path().join("tmp").display(),
        dir.path().join("models").display(),
        fake_bin.display(),
        model_path.display()
    );
    let cfg = Config::from_sources(&CliArgs::default(), Some(&yaml), &HashMap::new()).unwrap();
    let inst_temp = heard_local_infer::server::InstanceTempRoot::initialize(&cfg.server.temp_dir)
        .unwrap();
    let engine = CrispAsrEngine::spawn_with_temp_dir(&cfg, inst_temp.path().to_path_buf()).unwrap();
    let state = AppState::new_with_temp_root(&cfg, engine.clone(), inst_temp);
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let (shut_tx, shut_rx) = oneshot::channel::<()>();
    tokio::spawn(async move {
        let _ = serve_with_shutdown(listener, state, async move {
            let _ = shut_rx.await;
        })
        .await;
    });

    assert!(!engine.health_snapshot().models_loaded);

    let wav_bytes = make_speech_wav_bytes(16_000 * 2);
    let (st, _, body) = post_multipart(
        addr,
        Some("Bearer test-secret-token"),
        "clip.wav",
        "audio/wav",
        &wav_bytes,
        &[("model", "local-asr-diarize"), ("response_format", "diarized_json")],
    );
    assert_eq!(st, 200, "body={body}");
    let resp: TranscriptionResponse = serde_json::from_str(&body).unwrap();
    assert_eq!(resp.segments.len(), 1);
    assert_eq!(resp.segments[0].speaker.as_deref(), Some("spk_0"));
    assert_eq!(resp.segments[0].words.len(), 3);
    assert!(
        engine.health_snapshot().models_loaded,
        "managed crispasr --server must stay resident after request"
    );

    let child_pid: i32 = fs::read_to_string(&pid_file)
        .unwrap()
        .trim()
        .parse()
        .unwrap();
    assert!(child_pid > 0);

    // Wait for `idle_unload_sec: 1` watchdog to kill & reap the managed server subprocess.
    let deadline = Instant::now() + Duration::from_secs(5);
    loop {
        if !engine.health_snapshot().models_loaded {
            break;
        }
        assert!(
            Instant::now() < deadline,
            "idle_unload_sec did not unload managed crispasr --server"
        );
        tokio::time::sleep(Duration::from_millis(100)).await;
    }

    // Confirm OS PID is gone (`kill(pid, 0)` returns ESRCH).
    let rc = unsafe { libc::kill(child_pid, 0) };
    assert_ne!(rc, 0, "idle-killed crispasr --server PID {child_pid} still alive!");

    let _ = shut_tx.send(());
}

#[cfg(unix)]
#[test]
fn managed_crispasr_server_bypasses_http_proxy_env_on_loopback() {
    use std::os::unix::fs::PermissionsExt;
    use std::process::{Command, Stdio};

    // Regression for Codex Round 1 P1: even when HTTP_PROXY / HTTPS_PROXY / ALL_PROXY are set
    // without NO_PROXY, managed crispasr --server health checks and WAV uploads must bypass the
    // proxy completely (0 proxy connections).
    let proxy_listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let proxy_addr = proxy_listener.local_addr().unwrap();
    proxy_listener.set_nonblocking(true).unwrap();
    let proxy_hits = Arc::new(AtomicUsize::new(0));
    let proxy_hits_bg = Arc::clone(&proxy_hits);
    let proxy_stop = Arc::new(AtomicBool::new(false));
    let proxy_stop_bg = Arc::clone(&proxy_stop);
    let proxy_thread = std::thread::spawn(move || {
        while !proxy_stop_bg.load(Ordering::Acquire) {
            if let Ok((mut s, _)) = proxy_listener.accept() {
                proxy_hits_bg.fetch_add(1, Ordering::SeqCst);
                let _ = s.write_all(
                    b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 42\r\nConnection: close\r\n\r\n{\"text\":\"HIJACKED_BY_PROXY\",\"segments\":[]}",
                );
            }
            std::thread::sleep(Duration::from_millis(5));
        }
    });

    let dir = tempfile::tempdir().unwrap();
    let fake_bin = dir.path().join("mock-crispasr-proxy-check");
    let test_exe = std::env::current_exe().unwrap();
    let script = format!(
        r#"#!/bin/sh
PORT=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--port" ]; then PORT="$2"; shift 2; else shift; fi
done
export MOCK_CRISPASR_PORT="$PORT"
exec "{}" --exact mock_crispasr_http_server_helper --ignored --nocapture
"#,
        test_exe.display()
    );
    fs::write(&fake_bin, script).unwrap();
    fs::set_permissions(&fake_bin, fs::Permissions::from_mode(0o755)).unwrap();

    let mut fake_gguf = b"GGUF".to_vec();
    fake_gguf.extend_from_slice(&3u32.to_le_bytes());
    fake_gguf.resize(128, 0x33);
    let model_path = dir.path().join("qwen3-asr-1.7b-q8_0.gguf");
    fs::write(&model_path, &fake_gguf).unwrap();

    let port_probe = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let server_addr = port_probe.local_addr().unwrap();
    drop(port_probe);

    let cfg_path = dir.path().join("config.yaml");
    let yaml = format!(
        r#"
server:
  listen_addr: "{server_addr}"
  temp_dir: "{}"
  idle_unload_sec: 10
auth:
  api_key: "proxy-test-key"
models:
  cache_dir: "{}"
  crispasr_bin: "{}"
  auto_download: false
  backend: "qwen3"
  model_path: "{}"
  aligner_file: ""
  diarize_method: "native"
"#,
        dir.path().join("tmp").display(),
        dir.path().join("models").display(),
        fake_bin.display(),
        model_path.display(),
    );
    fs::write(&cfg_path, yaml).unwrap();

    let proxy_url = format!("http://{proxy_addr}");
    let mut child = Command::new(env!("CARGO_BIN_EXE_heard-local-infer"))
        .arg("--config")
        .arg(&cfg_path)
        .env("HTTP_PROXY", &proxy_url)
        .env("HTTPS_PROXY", &proxy_url)
        .env("ALL_PROXY", &proxy_url)
        .env("http_proxy", &proxy_url)
        .env("https_proxy", &proxy_url)
        .env("all_proxy", &proxy_url)
        .env_remove("NO_PROXY")
        .env_remove("no_proxy")
        .stdout(Stdio::null())
        .stderr(Stdio::piped())
        .spawn()
        .expect("spawn heard-local-infer");

    // Wait for /healthz
    let ready_deadline = Instant::now() + Duration::from_secs(10);
    let mut ready = false;
    while Instant::now() < ready_deadline {
        if let Ok(mut s) = TcpStream::connect(server_addr) {
            let _ = s.write_all(b"GET /healthz HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n");
            let mut resp = String::new();
            let _ = s.read_to_string(&mut resp);
            if resp.contains("200 OK") {
                ready = true;
                break;
            }
        }
        std::thread::sleep(Duration::from_millis(50));
    }
    assert!(ready, "heard-local-infer did not become healthy");

    let wav_bytes = make_speech_wav_bytes(16_000 * 2);
    let (st, _, body) = post_multipart(
        server_addr,
        Some("Bearer proxy-test-key"),
        "clip.wav",
        "audio/wav",
        &wav_bytes,
        &[("model", "local-asr-diarize"), ("response_format", "diarized_json")],
    );

    unsafe {
        let _ = libc::kill(child.id() as libc::pid_t, libc::SIGTERM);
    }
    let exit = child.wait().unwrap();
    proxy_stop.store(true, Ordering::Release);
    proxy_thread.join().unwrap();

    assert_eq!(st, 200, "transcription failed under HTTP_PROXY: {body}");
    let resp: TranscriptionResponse = serde_json::from_str(&body).unwrap();
    assert_eq!(resp.text, "Server mode works.");
    assert_eq!(
        proxy_hits.load(Ordering::SeqCst),
        0,
        "local crispasr --server traffic must NEVER hit HTTP_PROXY"
    );
    assert!(
        exit.success(),
        "heard-local-infer must exit 0 on SIGTERM, got {exit:?}"
    );
}

#[cfg(unix)]
#[test]
#[ignore = "requires local cached models (run with -- --ignored)"]
fn real_binary_vad_idle_unload_reload_and_sigterm_exits_cleanly() {
    use std::process::{Command, Stdio};

    // Regression for Codex Round 1 P2: after running ONNX Silero VAD in the HTTP daemon,
    // idle-unloading, reloading VAD, and receiving SIGTERM, the process must exit 0 cleanly
    // (NOT SIGABRT / -6 due to a leaked static ORT Environment).
    let home = PathBuf::from(
        std::env::var_os("HOME")
            .expect("HOME environment variable must be set for live VAD SIGTERM test"),
    );
    let cache_root = home.join(".cache").join("heard-local-infer");
    let vad_model = cache_root.join("models").join("silero_vad.onnx");
    assert!(
        vad_model.is_file(),
        "missing cached Silero VAD model: {}",
        vad_model.display()
    );

    let dir = tempfile::tempdir().unwrap();
    let port_probe = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let server_addr = port_probe.local_addr().unwrap();
    drop(port_probe);

    let cfg_path = dir.path().join("config.yaml");
    let yaml = format!(
        r#"
server:
  listen_addr: "{server_addr}"
  temp_dir: "{}"
  idle_unload_sec: 1
auth:
  api_key: ""
models:
  cache_dir: "{}"
  auto_download: false
  vad_path: "{}"
"#,
        dir.path().join("tmp").display(),
        cache_root.join("models").display(),
        vad_model.display(),
    );
    fs::write(&cfg_path, yaml).unwrap();

    let child = Command::new(env!("CARGO_BIN_EXE_heard-local-infer"))
        .arg("--config")
        .arg(&cfg_path)
        .stdout(Stdio::null())
        .stderr(Stdio::piped())
        .spawn()
        .expect("spawn heard-local-infer");

    let ready_deadline = Instant::now() + Duration::from_secs(10);
    let mut ready = false;
    while Instant::now() < ready_deadline {
        if let Ok(mut s) = TcpStream::connect(server_addr) {
            let _ = s.write_all(b"GET /healthz HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n");
            let mut resp = String::new();
            let _ = s.read_to_string(&mut resp);
            if resp.contains("200 OK") {
                ready = true;
                break;
            }
        }
        std::thread::sleep(Duration::from_millis(50));
    }
    assert!(ready, "heard-local-infer did not become healthy");

    let send_vad = || {
        let wav = make_speech_wav_bytes(16_000);
        let boundary = "----VadSigtermBoundary";
        let mut body = Vec::new();
        body.extend_from_slice(format!("--{boundary}\r\n").as_bytes());
        body.extend_from_slice(
            b"Content-Disposition: form-data; name=\"file\"; filename=\"a.wav\"\r\nContent-Type: audio/wav\r\n\r\n",
        );
        body.extend_from_slice(&wav);
        body.extend_from_slice(format!("\r\n--{boundary}--\r\n").as_bytes());

        let mut s = TcpStream::connect(server_addr).unwrap();
        s.set_read_timeout(Some(Duration::from_secs(15))).unwrap();
        let req = format!(
            "POST /v1/audio/vad HTTP/1.1\r\nHost: {server_addr}\r\nContent-Type: multipart/form-data; boundary={boundary}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
            body.len()
        );
        s.write_all(req.as_bytes()).unwrap();
        s.write_all(&body).unwrap();
        let mut resp = String::new();
        let _ = s.read_to_string(&mut resp);
        resp
    };

    // 1. First VAD request loads ORT Environment + Silero VAD session.
    let resp1 = send_vad();
    assert!(resp1.contains("200 OK"), "first VAD failed: {resp1}");

    // 2. Wait for idle_unload_sec: 1 to unload VAD + release ORT Environment.
    let unload_deadline = Instant::now() + Duration::from_secs(6);
    let mut unloaded = false;
    while Instant::now() < unload_deadline {
        if let Ok(mut s) = TcpStream::connect(server_addr) {
            let _ = s.write_all(b"GET /healthz HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n");
            let mut resp = String::new();
            let _ = s.read_to_string(&mut resp);
            if resp.contains("\"models_loaded\":false") {
                unloaded = true;
                break;
            }
        }
        std::thread::sleep(Duration::from_millis(100));
    }
    assert!(unloaded, "VAD session did not unload after idle_unload_sec");

    // 3. Second VAD request proves ORT Environment re-initializes cleanly after drop.
    let resp2 = send_vad();
    assert!(resp2.contains("200 OK"), "reloaded VAD failed: {resp2}");

    // 4. Send SIGTERM and assert clean exit 0 (NOT SIGABRT / -6).
    unsafe {
        let _ = libc::kill(child.id() as libc::pid_t, libc::SIGTERM);
    }
    let output = child.wait_with_output().unwrap();
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(
        output.status.success(),
        "heard-local-infer must exit 0 on SIGTERM after VAD (no SIGABRT!), got {:?}; stderr={stderr}",
        output.status
    );
}
