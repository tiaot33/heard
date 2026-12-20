use std::collections::HashMap;
use std::fs;
use std::io::{Read, Write};
use std::net::{SocketAddr, TcpStream};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::time::{Duration, Instant};

use tokio::net::TcpListener;
use tokio::sync::{Notify, oneshot};

use heard_local_infer::audio::write_pcm16_mono_wav_16k;
use heard_local_infer::config::{CliArgs, Config};
use heard_local_infer::engine::{HealthEngineSnapshot, InferenceService, TranscribeJob};
use heard_local_infer::pipeline::{
    EngineError, PipelineMetrics, ResponseFormat, TranscriptSegment, TranscriptionResponse,
};
use heard_local_infer::server::{AppState, HealthResponse, serve_with_shutdown};

struct GoCompatMockEngine {
    calls: AtomicUsize,
    gate_first: AtomicBool,
    first_entered: Notify,
    release_first: Arc<Notify>,
}

impl GoCompatMockEngine {
    fn new() -> Arc<Self> {
        Arc::new(Self {
            calls: AtomicUsize::new(0),
            gate_first: AtomicBool::new(false),
            first_entered: Notify::new(),
            release_first: Arc::new(Notify::new()),
        })
    }
}

impl InferenceService for GoCompatMockEngine {
    fn health_snapshot(&self) -> HealthEngineSnapshot {
        HealthEngineSnapshot {
            device: "metal".to_owned(),
            asr_backend: "transcribe.cpp/Qwen3-ASR-1.7B-Q8_0.gguf".to_owned(),
            diarizer_backend: "transcribe.cpp/Nemotron-3-Diarization-BF16.gguf".to_owned(),
            vad_backend: "transcribe.cpp/silero-vad-v6.2-F32.gguf".to_owned(),
            models_loaded: true,
            voiceprint_dim: Some(256),
        }
    }

    fn transcribe(
        &self,
        job: TranscribeJob,
    ) -> oneshot::Receiver<Result<(TranscriptionResponse, PipelineMetrics), EngineError>> {
        let _idx = self.calls.fetch_add(1, Ordering::SeqCst);
        let should_gate = self.gate_first.load(Ordering::SeqCst);
        self.first_entered.notify_one();
        let release = Arc::clone(&self.release_first);

        let (tx, rx) = oneshot::channel();
        tokio::spawn(async move {
            let _permit = job.permit;
            let _temp_guard = job.temp_guard;
            if should_gate {
                release.notified().await;
            }
            if job.cancel.load(Ordering::Acquire) {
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

            let joined_hw = job.hotwords.join(",");
            match job.format {
                ResponseFormat::VerboseJson => {
                    // Simulate dual-track left [我] channel (no speaker field!)
                    let text = format!("左边声道发言 [hotwords:{joined_hw}]");
                    let _ = tx.send(Ok((
                        TranscriptionResponse {
                            text: text.clone(),
                            duration: job.audio.duration_sec,
                            segments: vec![TranscriptSegment {
                                start: 0.25,
                                end: (job.audio.duration_sec - 0.1).max(0.3),
                                speaker: None,
                                text,
                                confidence: Some(0.96),
                            }],
                        },
                        PipelineMetrics::default(),
                    )));
                }
                ResponseFormat::DiarizedJson => {
                    let s1 = format!("我们先过一下接口 [hotwords:{joined_hw}]");
                    let s2 = "同意，马上跟进。".to_owned();
                    let full = format!("{s1}{s2}");
                    let mid = (job.audio.duration_sec * 0.5).max(0.5);
                    let _ = tx.send(Ok((
                        TranscriptionResponse {
                            text: full,
                            duration: job.audio.duration_sec,
                            segments: vec![
                                TranscriptSegment {
                                    start: 0.10,
                                    end: mid,
                                    speaker: Some("spk_0".to_owned()),
                                    text: s1,
                                    confidence: Some(0.94),
                                },
                                TranscriptSegment {
                                    start: mid + 0.05,
                                    end: job.audio.duration_sec.max(mid + 0.1),
                                    speaker: Some("spk_1".to_owned()),
                                    text: s2,
                                    confidence: Some(0.91),
                                },
                            ],
                        },
                        PipelineMetrics::default(),
                    )));
                }
            }
        });
        rx
    }
}

fn repo_root() -> PathBuf {
    PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .parent()
        .unwrap()
        .parent()
        .unwrap()
        .to_path_buf()
}

/// Copies `apps/server/go.mod`, `go.sum`, and `internal/provider/*.go` into an ephemeral tempdir
/// so `go test` runs the exact unmodified `apps/server/internal/provider/openai_asr.go` client
/// while leaving `git diff apps/server/` 100% empty.
fn prepare_ephemeral_go_provider_harness(temp_root: &Path, extra_test_go: &str) -> PathBuf {
    let server_src = repo_root().join("apps").join("server");
    let harness_dir = temp_root.join("go-server-harness");
    let provider_dst = harness_dir.join("internal").join("provider");
    fs::create_dir_all(&provider_dst).unwrap();

    fs::copy(server_src.join("go.mod"), harness_dir.join("go.mod")).unwrap();
    if server_src.join("go.sum").is_file() {
        fs::copy(server_src.join("go.sum"), harness_dir.join("go.sum")).unwrap();
    }

    for entry in fs::read_dir(server_src.join("internal").join("provider")).unwrap() {
        let entry = entry.unwrap();
        let path = entry.path();
        if path.extension().and_then(|s| s.to_str()) == Some("go")
            && !path
                .file_name()
                .unwrap()
                .to_string_lossy()
                .ends_with("_test.go")
        {
            fs::copy(&path, provider_dst.join(path.file_name().unwrap())).unwrap();
        }
    }

    fs::write(
        provider_dst.join("local_infer_compat_test.go"),
        extra_test_go,
    )
    .unwrap();
    harness_dir
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn go_openai_asr_client_end_to_end_compatibility() {
    if Command::new("go").arg("version").output().is_err() {
        eprintln!("skipping Go compatibility test: `go` binary not in PATH");
        return;
    }

    let dir = tempfile::tempdir().unwrap();
    let temp_uploads = dir.path().join("uploads");
    let cache_dir = dir.path().join("models");
    let yaml = format!(
        r#"
server:
  listen_addr: "127.0.0.1:0"
  temp_dir: "{}"
  max_queue_size: 1
auth:
  api_key: "go-e2e-secret"
models:
  cache_dir: "{}"
"#,
        temp_uploads.display(),
        cache_dir.display()
    );

    let cfg = Config::from_sources(&CliArgs::default(), Some(&yaml), &HashMap::new()).unwrap();
    let engine = GoCompatMockEngine::new();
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

    // Write test audio fixtures into tempdir (never into repo!):
    let speech_wav = dir.path().join("speech.wav");
    let samples: Vec<i16> = (0..32_000)
        .map(|i| if (i / 32) % 2 == 0 { 2400 } else { -2400 })
        .collect();
    write_pcm16_mono_wav_16k(&speech_wav, &samples).unwrap();

    let silence_wav = dir.path().join("silence.wav");
    write_pcm16_mono_wav_16k(&silence_wav, &vec![0i16; 16_000 * 2]).unwrap();

    let corrupt_wav = dir.path().join("corrupt.wav");
    fs::write(&corrupt_wav, b"NOT_A_WAV_FILE_12345678901234567890").unwrap();

    let bad_ext = dir.path().join("notes.txt");
    fs::write(&bad_ext, b"hello world").unwrap();

    let speech_webm = dir.path().join("speech.webm");
    let has_webm_fixture = Command::new("ffmpeg")
        .args([
            "-hide_banner",
            "-loglevel",
            "error",
            "-nostdin",
            "-y",
            "-i",
        ])
        .arg(&speech_wav)
        .args(["-c:a", "libopus", "-b:a", "24k", "-f", "webm"])
        .arg(&speech_webm)
        .output()
        .is_ok_and(|o| o.status.success());

    let go_test_src = r#"package provider

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
)

func TestLocalInferOpenAICompatE2E(t *testing.T) {
	baseURL := os.Getenv("TEST_LOCAL_INFER_BASE_URL")
	speechWav := os.Getenv("TEST_SPEECH_WAV")
	speechWebm := os.Getenv("TEST_SPEECH_WEBM")
	silenceWav := os.Getenv("TEST_SILENCE_WAV")
	corruptWav := os.Getenv("TEST_CORRUPT_WAV")
	badExt := os.Getenv("TEST_BAD_EXT")

	client, err := NewOpenAICompatASR(OpenAICompatASRConfig{
		BaseURL:  baseURL,
		APIKey:   "go-e2e-secret",
		Model:    "local-asr-diarize",
		Language: "zh",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}

	ctx := context.Background()
	hotwords := []string{"CoreAudio", "Tailscale", "比亚迪 DM-i"}

	// 1. Concurrent dual-track (left Diarize=false -> verbose_json, right Diarize=true -> diarized_json)
	var wg sync.WaitGroup
	var leftSegs, rightSegs []ASRSegment
	var leftErr, rightErr error

	wg.Add(2)
	go func() {
		defer wg.Done()
		leftSegs, leftErr = client.Transcribe(ctx, ASRRequest{
			AudioPath: speechWav,
			Diarize:   false,
			Hotwords:  hotwords,
		})
	}()
	go func() {
		defer wg.Done()
		rightSegs, rightErr = client.Transcribe(ctx, ASRRequest{
			AudioPath: speechWav,
			Diarize:   true,
			Hotwords:  hotwords,
		})
	}()
	wg.Wait()

	if leftErr != nil {
		t.Fatalf("dual-track left verbose_json failed: %v", leftErr)
	}
	if rightErr != nil {
		t.Fatalf("dual-track right diarized_json failed: %v", rightErr)
	}
	if len(leftSegs) != 1 || leftSegs[0].Speaker != "" {
		t.Fatalf("expected 1 left segment with empty speaker, got: %+v", leftSegs)
	}
	if !strings.Contains(leftSegs[0].Text, "CoreAudio,Tailscale,比亚迪 DM-i") {
		t.Fatalf("expected hotwords propagated to left track, got: %q", leftSegs[0].Text)
	}
	if len(rightSegs) != 2 || rightSegs[0].Speaker != "spk_0" || rightSegs[1].Speaker != "spk_1" {
		t.Fatalf("expected 2 diarized right segments (spk_0, spk_1), got: %+v", rightSegs)
	}

	// 2. Pure silence WAV -> empty nil/0 segments, no error:
	silSegs, err := client.Transcribe(ctx, ASRRequest{
		AudioPath: silenceWav,
		Diarize:   true,
	})
	if err != nil {
		t.Fatalf("silence transcribe failed: %v", err)
	}
	if len(silSegs) != 0 {
		t.Fatalf("expected 0 segments on silence, got: %+v", silSegs)
	}

	// 2b. WebM Opus upload via Go OpenAICompatASR:
	if speechWebm != "" {
		webmSegs, err := client.Transcribe(ctx, ASRRequest{
			AudioPath: speechWebm,
			Diarize:   true,
			Hotwords:  hotwords,
		})
		if err != nil {
			t.Fatalf("webm transcribe failed: %v", err)
		}
		if len(webmSegs) != 2 || webmSegs[0].Speaker != "spk_0" || webmSegs[1].Speaker != "spk_1" {
			t.Fatalf("expected 2 diarized webm segments, got: %+v", webmSegs)
		}
	}

	// 3. Error codes & IsRetryable() semantics:
	badAuthClient, err := NewOpenAICompatASR(OpenAICompatASRConfig{
		BaseURL: baseURL,
		APIKey:  "wrong-token",
		Model:   "local-asr-diarize",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR badAuth: %v", err)
	}
	_, err = badAuthClient.Transcribe(ctx, ASRRequest{AudioPath: speechWav, Diarize: true})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 401 || apiErr.IsRetryable() {
		t.Fatalf("expected non-retryable 401 APIError, got: %v", err)
	}

	_, err = client.Transcribe(ctx, ASRRequest{AudioPath: badExt, Diarize: true})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 415 || apiErr.IsRetryable() {
		t.Fatalf("expected non-retryable 415 APIError, got: %v", err)
	}

	_, err = client.Transcribe(ctx, ASRRequest{AudioPath: corruptWav, Diarize: true})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 || apiErr.IsRetryable() {
		t.Fatalf("expected non-retryable 400 APIError, got: %v", err)
	}
}

func TestLocalInferOpenAICompat503Retryable(t *testing.T) {
	baseURL := os.Getenv("TEST_LOCAL_INFER_BASE_URL")
	speechWav := os.Getenv("TEST_SPEECH_WAV")

	client, err := NewOpenAICompatASR(OpenAICompatASRConfig{
		BaseURL: baseURL,
		APIKey:  "go-e2e-secret",
		Model:   "local-asr-diarize",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}

	_, err = client.Transcribe(context.Background(), ASRRequest{
		AudioPath: speechWav,
		Diarize:   true,
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 503 || !apiErr.IsRetryable() {
		t.Fatalf("expected retryable 503 APIError, got: %v", err)
	}
}
"#;

    let harness_dir = prepare_ephemeral_go_provider_harness(dir.path(), go_test_src);
    let base_url = format!("http://{addr}/v1");

    // Run Part 1: dual-track concurrency, verbose_json, diarized_json, hotwords, silence, 401/415/400
    let harness_p1 = harness_dir.clone();
    let base_p1 = base_url.clone();
    let sw_p1 = speech_wav.clone();
    let webm_p1 = if has_webm_fixture {
        speech_webm.to_string_lossy().into_owned()
    } else {
        String::new()
    };
    let sil_p1 = silence_wav.clone();
    let cor_p1 = corrupt_wav.clone();
    let bad_p1 = bad_ext.clone();
    let out1 = tokio::task::spawn_blocking(move || {
        Command::new("go")
            .arg("test")
            .arg("-v")
            .arg("./internal/provider")
            .arg("-run")
            .arg("^TestLocalInferOpenAICompatE2E$")
            .current_dir(&harness_p1)
            .env("TEST_LOCAL_INFER_BASE_URL", &base_p1)
            .env("TEST_SPEECH_WAV", &sw_p1)
            .env("TEST_SPEECH_WEBM", &webm_p1)
            .env("TEST_SILENCE_WAV", &sil_p1)
            .env("TEST_CORRUPT_WAV", &cor_p1)
            .env("TEST_BAD_EXT", &bad_p1)
            .output()
            .unwrap()
    })
    .await
    .unwrap();
    assert!(
        out1.status.success(),
        "Go E2E compatibility test failed:\nstdout:\n{}\nstderr:\n{}",
        String::from_utf8_lossy(&out1.stdout),
        String::from_utf8_lossy(&out1.stderr)
    );

    // Run Part 2: saturate active + queue (1 + 1) using self-contained Rust TCP sockets (no `curl` PATH dependency!),
    // poll `/healthz` until `active_jobs == 1 && queued_jobs == 1`, then verify Go client receives retryable 503!
    let send_wav_raw = |target: SocketAddr, wav_bytes: Vec<u8>| {
        let boundary = "go503b";
        let mut body = Vec::new();
        body.extend_from_slice(
            b"--go503b\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nlocal-asr-diarize\r\n--go503b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"speech.wav\"\r\nContent-Type: audio/wav\r\n\r\n",
        );
        body.extend_from_slice(&wav_bytes);
        body.extend_from_slice(b"\r\n--go503b--\r\n");
        let head = format!(
            "POST /v1/audio/transcriptions HTTP/1.1\r\nHost: {target}\r\nAuthorization: Bearer go-e2e-secret\r\nContent-Type: multipart/form-data; boundary={boundary}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
            body.len()
        );
        let mut sock = TcpStream::connect(target).unwrap();
        sock.set_read_timeout(Some(Duration::from_secs(10)))
            .unwrap();
        sock.write_all(head.as_bytes()).unwrap();
        sock.write_all(&body).unwrap();
        sock.flush().unwrap();
        let mut resp = Vec::new();
        let _ = sock.read_to_end(&mut resp);
    };

    let speech_bytes = fs::read(&speech_wav).unwrap();
    engine.gate_first.store(true, Ordering::SeqCst);
    let sb1 = speech_bytes.clone();
    let hold_req1 = tokio::task::spawn_blocking(move || send_wav_raw(addr, sb1));
    tokio::time::timeout(Duration::from_secs(5), engine.first_entered.notified())
        .await
        .expect("hold_req1 never entered engine");

    let sb2 = speech_bytes.clone();
    let hold_req2 = tokio::task::spawn_blocking(move || send_wav_raw(addr, sb2));

    let t_q = Instant::now();
    loop {
        let mut hs = TcpStream::connect(addr).unwrap();
        hs.write_all(
            format!("GET /healthz HTTP/1.1\r\nHost: {addr}\r\nConnection: close\r\n\r\n")
                .as_bytes(),
        )
        .unwrap();
        let mut hraw = String::new();
        let _ = hs.read_to_string(&mut hraw);
        if let Some((_, hjson)) = hraw.split_once("\r\n\r\n")
            && let Ok(parsed) = serde_json::from_str::<HealthResponse>(hjson)
            && parsed.active_jobs == 1
            && parsed.queued_jobs == 1
        {
            break;
        }
        assert!(
            t_q.elapsed() < Duration::from_secs(3),
            "timed out waiting for active_jobs=1 && queued_jobs=1"
        );
        tokio::time::sleep(Duration::from_millis(15)).await;
    }

    let harness_p2 = harness_dir.clone();
    let base_p2 = base_url.clone();
    let sw_p2 = speech_wav.clone();
    let out2 = tokio::task::spawn_blocking(move || {
        Command::new("go")
            .arg("test")
            .arg("-v")
            .arg("./internal/provider")
            .arg("-run")
            .arg("^TestLocalInferOpenAICompat503Retryable$")
            .current_dir(&harness_p2)
            .env("TEST_LOCAL_INFER_BASE_URL", &base_p2)
            .env("TEST_SPEECH_WAV", &sw_p2)
            .output()
            .unwrap()
    })
    .await
    .unwrap();

    engine.gate_first.store(false, Ordering::SeqCst);
    engine.release_first.notify_waiters();
    let _ = hold_req1.await;
    let _ = hold_req2.await;

    assert!(
        out2.status.success(),
        "Go 503 IsRetryable test failed:\nstdout:\n{}\nstderr:\n{}",
        String::from_utf8_lossy(&out2.stdout),
        String::from_utf8_lossy(&out2.stderr)
    );

    let _ = shutdown_tx.send(());
}

struct ChildGuard(Child);
impl Drop for ChildGuard {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

/// Live end-to-end test spawning the real `heard-local-infer` binary backed by `transcribe.cpp`
/// Metal + real GGUFs (when present on this machine) and calling it via Go's `openai_asr.go`.
#[test]
fn go_openai_asr_against_live_transcribe_cpp_metal_binary_when_models_cached() {
    let native_dir = Path::new(
        "/Users/dur/.gemini/antigravity-cli/brain/309a443e-39d5-4815-ad46-1cac490b9185/scratch/tcpp-bench/transcribe-native-macos-arm64-metal",
    );
    if !native_dir.join("libtranscribe.dylib").is_file() {
        eprintln!("skipping live Metal Go E2E: local prebuilt libtranscribe.dylib not present");
        return;
    }
    let Some(home) = std::env::var_os("HOME").map(PathBuf::from) else {
        return;
    };
    let hf_hub = home.join(".cache").join("huggingface").join("hub");
    if !hf_hub
        .join("models--handy-computer--qwen3-asr-1.7b-gguf")
        .is_dir()
    {
        eprintln!(
            "skipping live Metal Go E2E: Qwen3-ASR GGUF not cached in ~/.cache/huggingface/hub"
        );
        return;
    }

    let dir = tempfile::tempdir().unwrap();
    // Pick an available port:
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
  idle_unload_sec: 2
auth:
  api_key: "live-metal-go-key"
models:
  cache_dir: "{}"
  native_lib_dir: "{}"
  auto_download: false
"#,
            dir.path().join("tmp").display(),
            dir.path().join("models").display(),
            native_dir.display()
        ),
    )
    .unwrap();

    // Copy the binary under a custom renamed filename (`heard-local-infer-renamed`) to verify
    // `--internal-worker` child spawning works regardless of deployment binary filename!
    let orig_bin = Path::new(env!("CARGO_BIN_EXE_heard-local-infer"));
    let renamed_bin = dir.path().join(if cfg!(windows) {
        "heard-local-infer-renamed.exe"
    } else {
        "heard-local-infer-renamed"
    });
    fs::copy(orig_bin, &renamed_bin).unwrap();
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        fs::set_permissions(&renamed_bin, fs::Permissions::from_mode(0o755)).unwrap();
    }

    let child = Command::new(&renamed_bin)
        .arg("--config")
        .arg(&cfg_path)
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .unwrap();
    let _guard = ChildGuard(child);

    // Wait for /healthz ready in lazy-load state (models_loaded == false):
    let fetch_health = || -> Option<String> {
        let mut s = TcpStream::connect(("127.0.0.1", port)).ok()?;
        s.set_read_timeout(Some(Duration::from_secs(2))).ok()?;
        s.write_all(
            format!("GET /healthz HTTP/1.1\r\nHost: 127.0.0.1:{port}\r\nConnection: close\r\n\r\n")
                .as_bytes(),
        )
        .ok()?;
        let mut resp = String::new();
        s.read_to_string(&mut resp).ok()?;
        resp.starts_with("HTTP/1.1 200")
            .then(|| resp.split_once("\r\n\r\n").map(|(_, b)| b.to_owned()))
            .flatten()
    };
    let t0 = Instant::now();
    loop {
        if let Some(body) = fetch_health()
            && body.contains("\"models_loaded\":false")
            && body.contains("\"device\":\"metal\"")
        {
            break;
        }
        assert!(
            t0.elapsed() < Duration::from_secs(10),
            "timed out waiting for lazy-started heard-local-infer /healthz"
        );
        std::thread::sleep(Duration::from_millis(30));
    }

    // 1) 5s pure zero WAV (should short-circuit without loading models)
    let zero_wav = dir.path().join("zero5s.wav");
    write_pcm16_mono_wav_16k(&zero_wav, &vec![0i16; 16_000 * 5]).unwrap();

    // 2) 5s -54 dBFS 60 Hz hum WAV (above 1e-6 pre-gate so it lazy-loads real models and hits Silero VAD)
    let hum_wav = dir.path().join("hum60hz.wav");
    let hum_amp = 32768.0 * 10.0_f64.powf(-54.0 / 20.0); // ~65.38 i16 units
    let hum_samples: Vec<i16> = (0..(16_000 * 5))
        .map(|i| {
            let t = i as f64 / 16_000.0;
            (hum_amp * (2.0 * std::f64::consts::PI * 60.0 * t).sin()).round() as i16
        })
        .collect();
    write_pcm16_mono_wav_16k(&hum_wav, &hum_samples).unwrap();

    let go_live_src = r#"package provider

import (
	"context"
	"os"
	"testing"
)

func TestLiveMetalSingleFileGate(t *testing.T) {
	baseURL := os.Getenv("TEST_LOCAL_INFER_BASE_URL")
	wavPath := os.Getenv("TEST_WAV_PATH")

	client, err := NewOpenAICompatASR(OpenAICompatASRConfig{
		BaseURL:  baseURL,
		APIKey:   "live-metal-go-key",
		Model:    "local-asr-diarize",
		Language: "zh",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}

	segs, err := client.Transcribe(context.Background(), ASRRequest{
		AudioPath: wavPath,
		Diarize:   true,
		Hotwords:  []string{"CoreAudio", "Tailscale"},
	})
	if err != nil {
		t.Fatalf("Transcribe(%s) failed: %v", wavPath, err)
	}
	if len(segs) != 0 {
		t.Fatalf("expected 0 segments (no hallucination), got: %+v", segs)
	}
}
"#;

    let harness_dir = prepare_ephemeral_go_provider_harness(dir.path(), go_live_src);
    let run_go_file = |wav: &Path| {
        let out = Command::new("go")
            .arg("test")
            .arg("-count=1")
            .arg("-v")
            .arg("./internal/provider")
            .arg("-run")
            .arg("^TestLiveMetalSingleFileGate$")
            .current_dir(&harness_dir)
            .env(
                "TEST_LOCAL_INFER_BASE_URL",
                format!("http://127.0.0.1:{port}/v1"),
            )
            .env("TEST_WAV_PATH", wav)
            .output()
            .unwrap();
        assert!(
            out.status.success(),
            "Live Metal Go test failed for {}:\nstdout:\n{}\nstderr:\n{}",
            wav.display(),
            String::from_utf8_lossy(&out.stdout),
            String::from_utf8_lossy(&out.stderr)
        );
    };

    // Step A: Pure zero silence short-circuits WITHOUT waking/loading models:
    run_go_file(&zero_wav);
    let health_after_zero = fetch_health().expect("/healthz after zero wav");
    assert!(
        health_after_zero.contains("\"models_loaded\":false"),
        "pure zero wav should not wake models: {health_after_zero}"
    );

    // Step B: Non-zero hum lazy-loads models on demand and runs real Silero VAD:
    run_go_file(&hum_wav);
    let health_after_hum = fetch_health().expect("/healthz after hum wav");
    assert!(
        health_after_hum.contains("\"models_loaded\":true"),
        "expected lazy-loaded models_loaded=true after hum wav: {health_after_hum}"
    );

    // Step C: Wait past idle_unload_sec=1 and verify automatic unload:
    let t_unload = Instant::now();
    loop {
        if let Some(body) = fetch_health()
            && body.contains("\"models_loaded\":false")
        {
            break;
        }
        assert!(
            t_unload.elapsed() < Duration::from_secs(5),
            "timed out waiting for idle_unload_sec=1 to unload models"
        );
        std::thread::sleep(Duration::from_millis(100));
    }

    // Step D: Send non-zero hum again to verify clean reload without dlclose/Metal issues:
    run_go_file(&hum_wav);
    let health_reloaded = fetch_health().expect("/healthz after reload");
    assert!(
        health_reloaded.contains("\"models_loaded\":true"),
        "expected models_loaded=true after reload: {health_reloaded}"
    );
}
