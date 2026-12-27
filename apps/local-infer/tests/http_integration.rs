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

use heard_local_infer::audio::write_pcm16_mono_wav_16k;
use heard_local_infer::config::{CliArgs, Config, EXIT_CODE_CONFIG_ERROR};
use heard_local_infer::engine::{HealthEngineSnapshot, InferenceService, TranscribeJob};
use heard_local_infer::pipeline::{
    EngineError, PipelineMetrics, ResponseFormat, TranscriptSegment, TranscriptionResponse,
};
use heard_local_infer::server::{AppState, HealthResponse, serve_with_shutdown};

struct ControllableMockEngine {
    calls: AtomicUsize,
    cancelled_calls: Arc<AtomicUsize>,
    hold_active: Arc<AtomicBool>,
    started_notify: Notify,
    release_notify: Arc<Notify>,
}

impl ControllableMockEngine {
    fn new(hold_active: bool) -> Arc<Self> {
        Arc::new(Self {
            calls: AtomicUsize::new(0),
            cancelled_calls: Arc::new(AtomicUsize::new(0)),
            hold_active: Arc::new(AtomicBool::new(hold_active)),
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
            aligner_backend: Some("crispasr/qwen3-forced-aligner-0.6b-q4_k.gguf".to_owned()),
            models_loaded: true,
        }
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
    let health_json: serde_json::Value = serde_json::from_str(&hbody).unwrap();
    for removed in ["vad_backend", "voiceprint_model_id", "voiceprint_dim", "pipeline"] {
        assert!(
            health_json.get(removed).is_none(),
            "de-ONNXified /healthz must omit {removed}: {hbody}"
        );
    }

    // 1b. Removed ONNX endpoints (/v1/audio/vad, /v1/audio/speaker-embeddings) must return 404:
    for removed_path in ["/v1/audio/vad", "/v1/audio/speaker-embeddings"] {
        let (st_404, _, _) = send_raw_http(
            srv.addr,
            &format!(
                "POST {removed_path} HTTP/1.1\r\nHost: {}\r\nAuthorization: Bearer test-secret-token\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
                srv.addr
            ),
            b"",
        );
        assert_eq!(st_404, 404, "removed endpoint {removed_path} must return 404");
    }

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
async fn graceful_shutdown_during_multipart_upload_returns_503_with_retry_after() {
    let endpoint = "/v1/audio/transcriptions";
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
        let partial = b"--shutmp\r\nContent-Disposition: form-data; name=\"file\"; filename=\"part.wav\"\r\nContent-Type: audio/wav\r\n\r\nRIFF".as_slice();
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

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn http_server_routes_24khz_pcm_to_vibevoice_and_16khz_pcm_to_qwen3() {
    use heard_local_infer::audio::{TARGET_SAMPLE_RATE, VIBEVOICE_SAMPLE_RATE, write_pcm16_mono_wav};
    use std::sync::atomic::AtomicU32;

    struct RateCaptureEngine {
        seen_rate: Arc<AtomicU32>,
    }
    impl InferenceService for RateCaptureEngine {
        fn health_snapshot(&self) -> HealthEngineSnapshot {
            HealthEngineSnapshot {
                device: "mock".to_owned(),
                asr_backend: "crispasr/test".to_owned(),
                diarizer_backend: "crispasr/native".to_owned(),
                aligner_backend: None,
                models_loaded: false,
            }
        }
        fn transcribe(
            &self,
            job: TranscribeJob,
        ) -> oneshot::Receiver<Result<(TranscriptionResponse, PipelineMetrics), EngineError>> {
            self.seen_rate.store(job.sample_rate, Ordering::SeqCst);
            let (tx, rx) = oneshot::channel();
            let _ = tx.send(Ok((
                TranscriptionResponse {
                    text: format!("rate={}", job.sample_rate),
                    duration: job.audio.duration_sec,
                    segments: vec![TranscriptSegment {
                        start: 0.0,
                        end: job.audio.duration_sec,
                        speaker: Some("spk_0".to_owned()),
                        text: format!("rate={}", job.sample_rate),
                        confidence: None,
                        words: vec![],
                    }],
                },
                PipelineMetrics::default(),
            )));
            rx
        }
    }

    let dir = tempfile::tempdir().unwrap();
    let wav24_path = dir.path().join("speech24k.wav");
    let samples24: Vec<i16> = (0..24_000)
        .map(|i| if (i / 30) % 2 == 0 { 2200 } else { -2200 })
        .collect();
    write_pcm16_mono_wav(&wav24_path, VIBEVOICE_SAMPLE_RATE, &samples24).unwrap();
    let wav24_bytes = fs::read(&wav24_path).unwrap();

    // 1. VibeVoice backend must decode native 24 kHz WAV directly at 24,000 Hz:
    let vv_rate = Arc::new(AtomicU32::new(0));
    let vv_yaml = format!(
        "server:\n  listen_addr: \"127.0.0.1:0\"\n  temp_dir: \"{}\"\nmodels:\n  cache_dir: \"{}\"\n  backend: \"vibevoice\"\n",
        dir.path().join("vv-tmp").display(),
        dir.path().join("vv-models").display(),
    );
    let vv_cfg = Config::from_sources(&CliArgs::default(), Some(&vv_yaml), &HashMap::new()).unwrap();
    let vv_state = AppState::new(&vv_cfg, Arc::new(RateCaptureEngine { seen_rate: Arc::clone(&vv_rate) })).unwrap();
    let vv_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let vv_addr = vv_listener.local_addr().unwrap();
    let (vv_tx, vv_rx) = oneshot::channel::<()>();
    tokio::spawn(async move {
        let _ = serve_with_shutdown(vv_listener, vv_state, async move { let _ = vv_rx.await; }).await;
    });

    let (st, _, body) = post_multipart(
        vv_addr,
        None,
        "speech24k.wav",
        "audio/wav",
        &wav24_bytes,
        &[("model", "local-asr-diarize"), ("response_format", "diarized_json")],
    );
    let _ = vv_tx.send(());
    assert_eq!(st, 200, "vibevoice 24k upload failed: {body}");
    assert_eq!(vv_rate.load(Ordering::SeqCst), VIBEVOICE_SAMPLE_RATE);

    // 2. Non-VibeVoice 16 kHz backend (e.g. qwen3) must decode at 16,000 Hz:
    let q3_rate = Arc::new(AtomicU32::new(0));
    let q3_yaml = format!(
        "server:\n  listen_addr: \"127.0.0.1:0\"\n  temp_dir: \"{}\"\nmodels:\n  cache_dir: \"{}\"\n  backend: \"qwen3\"\n",
        dir.path().join("q3-tmp").display(),
        dir.path().join("q3-models").display(),
    );
    let q3_cfg = Config::from_sources(&CliArgs::default(), Some(&q3_yaml), &HashMap::new()).unwrap();
    let q3_state = AppState::new(&q3_cfg, Arc::new(RateCaptureEngine { seen_rate: Arc::clone(&q3_rate) })).unwrap();
    let q3_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let q3_addr = q3_listener.local_addr().unwrap();
    let (q3_tx, q3_rx) = oneshot::channel::<()>();
    tokio::spawn(async move {
        let _ = serve_with_shutdown(q3_listener, q3_state, async move { let _ = q3_rx.await; }).await;
    });

    let wav16_bytes = make_speech_wav_bytes(16_000);
    let (st2, _, body2) = post_multipart(
        q3_addr,
        None,
        "speech16k.wav",
        "audio/wav",
        &wav16_bytes,
        &[("model", "local-asr-diarize"), ("response_format", "diarized_json")],
    );
    let _ = q3_tx.send(());
    assert_eq!(st2, 200, "qwen3 16k upload failed: {body2}");
    assert_eq!(q3_rate.load(Ordering::SeqCst), TARGET_SAMPLE_RATE);
}
