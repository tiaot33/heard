//! Managed official prebuilt `CrispASR` subprocess runners (zero C-ABI FFI, zero Python).
//!
//! - **VibeVoice (`backend == "vibevoice"`)**: Runs via `crispasr` CLI mode per request with
//!   `--lid-backend off --chunk-seconds 0 -oj` and `--context <hotwords>`, avoiding both the
//!   `CrispASR v0.8.61 --server` 16 kHz→24 kHz 1.5x speed bug and the CLI 24 kHz→16 kHz `-am`
//!   aligner mismatch. Memory is released immediately when the CLI process exits.
//! - **16 kHz backends (`qwen3`, `firered-asr`, `parakeet`, etc.)**: Runs via a resident managed
//!   `crispasr --server` subprocess bound to an ephemeral `127.0.0.1` port with `/health` probing,
//!   request cancellation, and `idle_unload_sec` process kill to return 100% RAM/VRAM to the OS.
//! - **Word-level alignment (`--align-only`)**: Invokes `crispasr --align-only -am <qwen3-fa.gguf>`
//!   on bounded (`<= 110 s`) 16 kHz WAV windows of clean non-placeholder segments only, falling
//!   back per-segment and then losslessly to segment-level timestamps on `RC=10` or parse failure.

use std::fs::{self, File};
use std::io::{BufWriter, Read, Write};
use std::net::TcpListener;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, ExitStatus, Stdio};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::thread;
use std::time::{Duration, Instant};

use serde::{Deserialize, Serialize};
use uuid::Uuid;

use crate::audio::{self, TARGET_SAMPLE_RATE};
use crate::config::DiarizeMethod;
use crate::pipeline::{
    EngineError, RawCrispAsrSegment, ResponseFormat, TranscriptSegment, TranscriptWord,
    plan_alignment_windows, validate_monotonic_words,
};

const MAX_CAPTURED_OUTPUT_BYTES: usize = 32 * 1024 * 1024;
const MAX_CAPTURED_STDERR_BYTES: usize = 256 * 1024;
const POLL_INTERVAL: Duration = Duration::from_millis(20);
const SERVER_STARTUP_TIMEOUT: Duration = Duration::from_secs(120);
const DEFAULT_SUBPROCESS_TIMEOUT: Duration = Duration::from_secs(3600);

pub struct SubprocessOutput {
    pub status: ExitStatus,
    pub stdout: Vec<u8>,
    pub stderr: Vec<u8>,
}

fn spawn_capped_reader<R: Read + Send + 'static>(
    mut reader: R,
    cap: usize,
) -> thread::JoinHandle<Vec<u8>> {
    thread::spawn(move || {
        let mut out = Vec::new();
        let mut buf = [0u8; 8192];
        while let Ok(n) = reader.read(&mut buf) {
            if n == 0 {
                break;
            }
            if out.len() < cap {
                let take = n.min(cap - out.len());
                out.extend_from_slice(&buf[..take]);
            }
        }
        out
    })
}

/// Runs a `Command` with `stdin=null`, polling `cancel` / `shutdown` / `timeout` every 20 ms and
/// unconditionally killing + reaping the child on cancellation or timeout.
pub fn run_command_cancellable(
    cmd: &mut Command,
    cancel: &AtomicBool,
    shutdown: &AtomicBool,
    timeout: Duration,
) -> Result<SubprocessOutput, EngineError> {
    if cancel.load(Ordering::Acquire) || shutdown.load(Ordering::Acquire) {
        return Err(EngineError::Cancelled);
    }

    let mut child = cmd
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(|e| EngineError::Internal(format!("failed to spawn crispasr: {e}")))?;

    let stdout_handle = child
        .stdout
        .take()
        .map(|s| spawn_capped_reader(s, MAX_CAPTURED_OUTPUT_BYTES));
    let stderr_handle = child
        .stderr
        .take()
        .map(|s| spawn_capped_reader(s, MAX_CAPTURED_STDERR_BYTES));

    let started = Instant::now();
    let status = loop {
        match child.try_wait() {
            Ok(Some(st)) => break st,
            Ok(None) => {
                if cancel.load(Ordering::Acquire) || shutdown.load(Ordering::Acquire) {
                    let _ = child.kill();
                    let _ = child.wait();
                    return Err(EngineError::Cancelled);
                }
                if started.elapsed() > timeout {
                    let _ = child.kill();
                    let _ = child.wait();
                    return Err(EngineError::Internal(format!(
                        "crispasr subprocess timed out after {}s",
                        timeout.as_secs()
                    )));
                }
                thread::sleep(POLL_INTERVAL);
            }
            Err(e) => {
                let _ = child.kill();
                let _ = child.wait();
                return Err(EngineError::Internal(format!(
                    "failed waiting on crispasr subprocess: {e}"
                )));
            }
        }
    };

    let stdout = stdout_handle
        .and_then(|h| h.join().ok())
        .unwrap_or_default();
    let stderr = stderr_handle
        .and_then(|h| h.join().ok())
        .unwrap_or_default();

    Ok(SubprocessOutput {
        status,
        stdout,
        stderr,
    })
}

/// Writes a bounded sample slice `[start_sample, end_sample)` from a 16 kHz mono f32le PCM file
/// into a standard 16 kHz mono PCM16 WAV file (pure Rust, zero `ffmpeg`, zero silence splicing).
pub fn write_pcm_f32_range_as_wav_16k(
    pcm_file: &Path,
    start_sample: usize,
    end_sample: usize,
    wav_out: &Path,
) -> Result<usize, EngineError> {
    if end_sample <= start_sample {
        return Err(EngineError::Internal(
            "empty sample range requested for WAV extraction".to_owned(),
        ));
    }
    let samples = audio::read_pcm_f32_range(pcm_file, start_sample, end_sample)
        .map_err(|e| EngineError::Internal(format!("failed reading PCM slice: {e}")))?;
    write_f32_slice_as_wav_16k(&samples, wav_out)?;
    Ok(samples.len())
}

pub fn write_f32_slice_as_wav_16k(samples: &[f32], wav_out: &Path) -> Result<(), EngineError> {
    let data_bytes = u32::try_from(samples.len().saturating_mul(2))
        .map_err(|_| EngineError::Internal("WAV slice exceeds 4 GiB RIFF limit".to_owned()))?;
    let riff_size = 36u32
        .checked_add(data_bytes)
        .ok_or_else(|| EngineError::Internal("WAV RIFF header overflow".to_owned()))?;

    let f = File::create(wav_out)
        .map_err(|e| EngineError::Internal(format!("failed creating temp WAV: {e}")))?;
    let mut w = BufWriter::with_capacity(64 * 1024, f);
    w.write_all(b"RIFF")
        .and_then(|_| w.write_all(&riff_size.to_le_bytes()))
        .and_then(|_| w.write_all(b"WAVE"))
        .and_then(|_| w.write_all(b"fmt "))
        .and_then(|_| w.write_all(&16u32.to_le_bytes()))
        .and_then(|_| w.write_all(&1u16.to_le_bytes())) // PCM
        .and_then(|_| w.write_all(&1u16.to_le_bytes())) // mono
        .and_then(|_| w.write_all(&TARGET_SAMPLE_RATE.to_le_bytes()))
        .and_then(|_| w.write_all(&(TARGET_SAMPLE_RATE * 2).to_le_bytes()))
        .and_then(|_| w.write_all(&2u16.to_le_bytes())) // block align
        .and_then(|_| w.write_all(&16u16.to_le_bytes())) // bits per sample
        .and_then(|_| w.write_all(b"data"))
        .and_then(|_| w.write_all(&data_bytes.to_le_bytes()))
        .map_err(|e| EngineError::Internal(format!("failed writing WAV header: {e}")))?;

    for &s in samples {
        let clamped = if s.is_finite() {
            s.clamp(-1.0, 1.0)
        } else {
            0.0
        };
        let i16_val = (clamped * 32767.0).round().clamp(-32768.0, 32767.0) as i16;
        w.write_all(&i16_val.to_le_bytes())
            .map_err(|e| EngineError::Internal(format!("failed writing WAV sample: {e}")))?;
    }
    w.flush()
        .map_err(|e| EngineError::Internal(format!("failed flushing WAV: {e}")))?;
    Ok(())
}

// =============================================================================
// CrispASR CLI (`--backend vibevoice`) JSON parsing & invocation
// =============================================================================

#[derive(Debug, Deserialize)]
struct CliJsonOutput {
    #[serde(default)]
    transcription: Vec<CliJsonSegment>,
    #[serde(default)]
    segments: Vec<ServerJsonSegment>,
}

#[derive(Debug, Deserialize)]
struct CliJsonSegment {
    #[serde(default)]
    offsets: Option<CliJsonOffsets>,
    #[serde(default)]
    start: Option<f64>,
    #[serde(default)]
    end: Option<f64>,
    #[serde(default)]
    speaker: Option<String>,
    #[serde(default)]
    text: String,
    #[serde(default)]
    words: Vec<CrispAsrWordJson>,
}

#[derive(Debug, Deserialize)]
struct CliJsonOffsets {
    from: i64,
    to: i64,
}

#[derive(Debug, Deserialize)]
struct ServerJsonOutput {
    #[serde(default)]
    text: String,
    #[serde(default)]
    segments: Vec<ServerJsonSegment>,
}

#[derive(Debug, Deserialize)]
struct ServerJsonSegment {
    #[serde(default)]
    start: f64,
    #[serde(default)]
    end: f64,
    #[serde(default)]
    speaker: Option<String>,
    #[serde(default)]
    text: String,
    #[serde(default)]
    avg_logprob: Option<f64>,
    #[serde(default)]
    confidence: Option<f64>,
    #[serde(default)]
    words: Vec<CrispAsrWordJson>,
}

#[derive(Debug, Deserialize)]
struct CrispAsrWordJson {
    #[serde(alias = "text")]
    word: String,
    start: f64,
    end: f64,
}

pub fn parse_crispasr_cli_json(raw: &str) -> Result<Vec<RawCrispAsrSegment>, EngineError> {
    let parsed: CliJsonOutput = serde_json::from_str(raw).map_err(|e| {
        EngineError::Internal(format!("failed to parse crispasr CLI JSON output: {e}"))
    })?;

    if !parsed.transcription.is_empty() {
        return Ok(parsed
            .transcription
            .into_iter()
            .map(|seg| {
                let (start, end) = if let Some(off) = seg.offsets {
                    (off.from as f64 / 1000.0, off.to as f64 / 1000.0)
                } else {
                    (seg.start.unwrap_or(0.0), seg.end.unwrap_or(0.0))
                };
                RawCrispAsrSegment {
                    start,
                    end,
                    speaker: seg.speaker,
                    text: seg.text,
                    confidence: None,
                    words: seg
                        .words
                        .into_iter()
                        .map(|w| TranscriptWord {
                            word: w.word,
                            start: w.start,
                            end: w.end,
                        })
                        .collect(),
                }
            })
            .collect());
    }

    Ok(parsed
        .segments
        .into_iter()
        .map(server_seg_to_raw)
        .collect())
}

pub fn parse_crispasr_server_json(raw: &str) -> Result<Vec<RawCrispAsrSegment>, EngineError> {
    let parsed: ServerJsonOutput = serde_json::from_str(raw).map_err(|e| {
        EngineError::Internal(format!("failed to parse crispasr --server JSON response: {e}"))
    })?;

    if !parsed.segments.is_empty() {
        return Ok(parsed.segments.into_iter().map(server_seg_to_raw).collect());
    }
    let text = parsed.text.trim();
    if text.is_empty() {
        return Ok(Vec::new());
    }
    Ok(vec![RawCrispAsrSegment {
        start: 0.0,
        end: 0.0,
        speaker: None,
        text: text.to_owned(),
        confidence: None,
        words: Vec::new(),
    }])
}

fn server_seg_to_raw(seg: ServerJsonSegment) -> RawCrispAsrSegment {
    let confidence = seg
        .confidence
        .or_else(|| seg.avg_logprob.filter(|&lp| lp < 0.0).map(f64::exp));
    RawCrispAsrSegment {
        start: seg.start,
        end: seg.end,
        speaker: seg.speaker,
        text: seg.text,
        confidence,
        words: seg
            .words
            .into_iter()
            .map(|w| TranscriptWord {
                word: w.word,
                start: w.start,
                end: w.end,
            })
            .collect(),
    }
}

/// Runs `crispasr` in CLI mode for `vibevoice` (24 kHz native decode, `--lid-backend off`,
/// `--chunk-seconds 0`, `--context <hotwords>`, zero `-am`).
#[allow(clippy::too_many_arguments)]
pub fn run_vibevoice_cli(
    crispasr_bin: &Path,
    backend: &str,
    model_path: &Path,
    wav_path: &Path,
    work_dir: &Path,
    hotwords: &[String],
    threads: i32,
    cancel: &AtomicBool,
    shutdown: &AtomicBool,
) -> Result<Vec<RawCrispAsrSegment>, EngineError> {
    let out_prefix = work_dir.join(format!("vv-{}", Uuid::new_v4().simple()));
    let out_json = PathBuf::from(format!("{}.json", out_prefix.display()));

    let mut cmd = Command::new(crispasr_bin);
    cmd.arg("--backend")
        .arg(backend)
        .arg("-m")
        .arg(model_path)
        .arg("-f")
        .arg(wav_path)
        .arg("--lid-backend")
        .arg("off")
        .arg("--chunk-seconds")
        .arg("0")
        .arg("-oj")
        .arg("-of")
        .arg(&out_prefix);

    if threads > 0 {
        cmd.arg("-t").arg(threads.to_string());
    }

    if !hotwords.is_empty() {
        // VibeVoice-ASR ignores `--hotwords` and reads `--context` instead.
        cmd.arg("--context").arg(hotwords.join(", "));
    }

    let output = run_command_cancellable(&mut cmd, cancel, shutdown, DEFAULT_SUBPROCESS_TIMEOUT)?;
    if !output.status.success() {
        let stderr = summarize_stderr(&output.stderr);
        let _ = fs::remove_file(&out_json);
        return Err(EngineError::Internal(format!(
            "crispasr CLI ({backend}) exited with {}: {stderr}",
            output.status
        )));
    }

    let raw_json = fs::read_to_string(&out_json).map_err(|e| {
        let stderr = summarize_stderr(&output.stderr);
        EngineError::Internal(format!(
            "crispasr CLI ({backend}) succeeded but output JSON {} could not be read ({e}); stderr: {stderr}",
            out_json.display()
        ))
    })?;
    let _ = fs::remove_file(&out_json);

    parse_crispasr_cli_json(&raw_json)
}

// =============================================================================
// Managed `crispasr --server` subprocess for 16 kHz backends (qwen3, parakeet...)
// =============================================================================

pub struct ManagedCrispAsrServer {
    child: Child,
    port: u16,
    backend: String,
    model_path: PathBuf,
    diarize_method: DiarizeMethod,
}

impl Drop for ManagedCrispAsrServer {
    fn drop(&mut self) {
        self.kill_and_reap();
    }
}

impl ManagedCrispAsrServer {
    pub fn spawn(
        crispasr_bin: &Path,
        backend: &str,
        model_path: &Path,
        diarize_method: DiarizeMethod,
        threads: i32,
        cancel: &AtomicBool,
        shutdown: &AtomicBool,
    ) -> Result<Self, EngineError> {
        if cancel.load(Ordering::Acquire) || shutdown.load(Ordering::Acquire) {
            return Err(EngineError::Cancelled);
        }

        let port = pick_ephemeral_loopback_port()?;
        let mut cmd = Command::new(crispasr_bin);
        cmd.arg("--server")
            .arg("--host")
            .arg("127.0.0.1")
            .arg("--port")
            .arg(port.to_string())
            .arg("--backend")
            .arg(backend)
            .arg("-m")
            .arg(model_path)
            .arg("--lid-backend")
            .arg("off")
            .arg("--no-warmup")
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::piped());

        if threads > 0 {
            cmd.arg("-t").arg(threads.to_string());
        }
        if diarize_method != DiarizeMethod::Native {
            cmd.arg("--diarize-method").arg(diarize_method.as_str());
        }

        let mut child = cmd.spawn().map_err(|e| {
            EngineError::Internal(format!("failed to spawn crispasr --server: {e}"))
        })?;

        let stderr_handle = child
            .stderr
            .take()
            .map(|s| spawn_capped_reader(s, MAX_CAPTURED_STDERR_BYTES));

        let mut srv = Self {
            child,
            port,
            backend: backend.to_owned(),
            model_path: model_path.to_path_buf(),
            diarize_method,
        };

        if let Err(err) = srv.wait_until_healthy(cancel, shutdown) {
            srv.kill_and_reap();
            let stderr = stderr_handle
                .and_then(|h| h.join().ok())
                .map(|b| summarize_stderr(&b))
                .unwrap_or_default();
            return match err {
                EngineError::Cancelled => Err(EngineError::Cancelled),
                EngineError::Internal(msg) => {
                    if stderr.is_empty() {
                        Err(EngineError::Internal(msg))
                    } else {
                        Err(EngineError::Internal(format!("{msg}; stderr: {stderr}")))
                    }
                }
                other => Err(other),
            };
        }

        tracing::info!(
            port,
            backend = %srv.backend,
            model = %srv.model_path.display(),
            "started managed crispasr --server subprocess"
        );
        Ok(srv)
    }

    pub fn is_alive(&mut self) -> bool {
        matches!(self.child.try_wait(), Ok(None))
    }

    pub fn matches(&self, backend: &str, model_path: &Path, diarize_method: DiarizeMethod) -> bool {
        self.backend == backend
            && self.model_path == model_path
            && self.diarize_method == diarize_method
    }

    pub fn kill_and_reap(&mut self) {
        if matches!(self.child.try_wait(), Ok(None)) {
            let _ = self.child.kill();
        }
        let _ = self.child.wait();
    }

    fn wait_until_healthy(
        &mut self,
        cancel: &AtomicBool,
        shutdown: &AtomicBool,
    ) -> Result<(), EngineError> {
        let health_url = format!("http://127.0.0.1:{}/health", self.port);
        let agent = build_local_http_agent(Duration::from_secs(2));
        let started = Instant::now();

        loop {
            if cancel.load(Ordering::Acquire) || shutdown.load(Ordering::Acquire) {
                return Err(EngineError::Cancelled);
            }
            if let Ok(Some(st)) = self.child.try_wait() {
                return Err(EngineError::Internal(format!(
                    "crispasr --server exited early with {st}"
                )));
            }
            if started.elapsed() > SERVER_STARTUP_TIMEOUT {
                return Err(EngineError::Internal(format!(
                    "crispasr --server failed to become healthy within {}s",
                    SERVER_STARTUP_TIMEOUT.as_secs()
                )));
            }
            if let Ok(resp) = agent.get(&health_url).call()
                && resp.status().as_u16() == 200
            {
                return Ok(());
            }
            thread::sleep(Duration::from_millis(50));
        }
    }

    /// Forwards a 16 kHz WAV transcription request to the managed `crispasr --server`.
    /// On client cancellation or server shutdown, kills the child immediately so in-flight
    /// GPU compute stops promptly and the request unblocks.
    #[allow(clippy::too_many_arguments)]
    pub fn transcribe(
        &mut self,
        wav_path: &Path,
        format: ResponseFormat,
        language: Option<&str>,
        hotwords: &[String],
        cancel: &AtomicBool,
        shutdown: &AtomicBool,
    ) -> Result<Vec<RawCrispAsrSegment>, EngineError> {
        if cancel.load(Ordering::Acquire) || shutdown.load(Ordering::Acquire) {
            return Err(EngineError::Cancelled);
        }

        let wav_bytes = fs::read(wav_path)
            .map_err(|e| EngineError::Internal(format!("failed reading WAV for server: {e}")))?;

        let boundary = format!("----HeardCrispAsr{}", Uuid::new_v4().simple());
        let resp_fmt = match format {
            ResponseFormat::VerboseJson => "verbose_json",
            ResponseFormat::DiarizedJson => "diarized_json",
        };
        let mut fields: Vec<(String, String)> = vec![
            ("response_format".to_owned(), resp_fmt.to_owned()),
            ("lid_backend".to_owned(), "off".to_owned()),
        ];
        if let Some(lang) = language.map(str::trim).filter(|s| !s.is_empty()) {
            fields.push(("language".to_owned(), lang.to_owned()));
        }
        if !hotwords.is_empty() {
            let joined = hotwords.join(", ");
            if self.backend.starts_with("qwen3") {
                fields.push(("context".to_owned(), joined));
            } else {
                fields.push(("hotwords".to_owned(), joined));
            }
        }
        if format == ResponseFormat::DiarizedJson && self.diarize_method != DiarizeMethod::Native {
            fields.push(("diarize".to_owned(), "true".to_owned()));
            fields.push((
                "diarize_method".to_owned(),
                self.diarize_method.as_str().to_owned(),
            ));
        }

        let body = build_multipart_wav_body(&boundary, "audio.wav", &wav_bytes, &fields);
        let url = format!("http://127.0.0.1:{}/v1/audio/transcriptions", self.port);
        let content_type = format!("multipart/form-data; boundary={boundary}");

        let done = Arc::new(AtomicBool::new(false));
        let done_worker = Arc::clone(&done);
        let http_handle = thread::spawn(move || {
            let agent = build_local_http_agent(DEFAULT_SUBPROCESS_TIMEOUT);
            let res = agent
                .post(&url)
                .header("Content-Type", &content_type)
                .send(body.as_slice());
            let outcome = match res {
                Ok(mut resp) => {
                    let status = resp.status().as_u16();
                    match resp.body_mut().read_to_string() {
                        Ok(text) => Ok((status, text)),
                        Err(e) => Err(format!("failed reading crispasr --server body: {e}")),
                    }
                }
                Err(e) => Err(format!("crispasr --server HTTP request failed: {e}")),
            };
            done_worker.store(true, Ordering::Release);
            outcome
        });

        while !done.load(Ordering::Acquire) {
            if cancel.load(Ordering::Acquire) || shutdown.load(Ordering::Acquire) {
                self.kill_and_reap();
                let _ = http_handle.join();
                return Err(EngineError::Cancelled);
            }
            thread::sleep(POLL_INTERVAL);
        }

        let (status, text) = http_handle
            .join()
            .map_err(|_| EngineError::Internal("crispasr HTTP client thread panicked".to_owned()))?
            .map_err(EngineError::Internal)?;

        if status != 200 {
            return Err(EngineError::Internal(format!(
                "crispasr --server returned HTTP {status}: {}",
                text.trim()
            )));
        }

        parse_crispasr_server_json(&text)
    }
}

fn pick_ephemeral_loopback_port() -> Result<u16, EngineError> {
    let listener = TcpListener::bind("127.0.0.1:0")
        .map_err(|e| EngineError::Internal(format!("failed binding ephemeral port: {e}")))?;
    let port = listener
        .local_addr()
        .map_err(|e| EngineError::Internal(format!("failed reading ephemeral port: {e}")))?
        .port();
    drop(listener);
    Ok(port)
}

fn build_local_http_agent(timeout: Duration) -> ureq::Agent {
    let cfg = ureq::Agent::config_builder()
        .http_status_as_error(false)
        .timeout_connect(Some(Duration::from_secs(5)))
        .timeout_global(Some(timeout))
        .build();
    ureq::Agent::new_with_config(cfg)
}

fn build_multipart_wav_body(
    boundary: &str,
    filename: &str,
    wav_bytes: &[u8],
    fields: &[(String, String)],
) -> Vec<u8> {
    let mut body = Vec::with_capacity(wav_bytes.len() + 1024);
    for (k, v) in fields {
        body.extend_from_slice(format!("--{boundary}\r\n").as_bytes());
        body.extend_from_slice(
            format!("Content-Disposition: form-data; name=\"{k}\"\r\n\r\n{v}\r\n").as_bytes(),
        );
    }
    body.extend_from_slice(format!("--{boundary}\r\n").as_bytes());
    body.extend_from_slice(
        format!(
            "Content-Disposition: form-data; name=\"file\"; filename=\"{filename}\"\r\nContent-Type: audio/wav\r\n\r\n"
        )
        .as_bytes(),
    );
    body.extend_from_slice(wav_bytes);
    body.extend_from_slice(format!("\r\n--{boundary}--\r\n").as_bytes());
    body
}

// =============================================================================
// Word-level alignment via `crispasr --align-only` (with lossless fallback)
// =============================================================================

#[derive(Debug, Serialize)]
struct AlignInputSegment<'a> {
    text: &'a str,
}

#[derive(Debug, Deserialize)]
struct AlignOutputSegment {
    #[serde(default)]
    words: Vec<CrispAsrWordJson>,
}

pub fn parse_align_only_segment_json(raw: &str) -> Result<Vec<Vec<TranscriptWord>>, EngineError> {
    let parsed: Vec<AlignOutputSegment> = serde_json::from_str(raw).map_err(|e| {
        EngineError::Internal(format!("failed to parse --align-only segment JSON: {e}"))
    })?;
    Ok(parsed
        .into_iter()
        .map(|s| {
            s.words
                .into_iter()
                .map(|w| TranscriptWord {
                    word: w.word,
                    start: w.start,
                    end: w.end,
                })
                .collect()
        })
        .collect())
}

pub fn parse_align_only_word_json(raw: &str) -> Result<Vec<TranscriptWord>, EngineError> {
    let parsed: Vec<CrispAsrWordJson> = serde_json::from_str(raw).map_err(|e| {
        EngineError::Internal(format!("failed to parse --align-only word JSON: {e}"))
    })?;
    Ok(parsed
        .into_iter()
        .map(|w| TranscriptWord {
            word: w.word,
            start: w.start,
            end: w.end,
        })
        .collect())
}

/// Runs `crispasr --align-only` over bounded (`<= 110 s`) clean non-placeholder segment windows.
///
/// - Placeholder segments (`[Hard Speech]`, `[Environmental Sounds]`, `[Music]`, etc.) are
///   skipped automatically without mutating raw transcript text.
/// - If a multi-segment window exits non-zero (e.g. `RC=10` zero-duration unit on fast Mandarin)
///   or fails monotonicity validation, retries each segment in that window individually so one
///   bad segment never discards neighboring segments.
/// - Any segment that still fails falls back **losslessly** to its segment-level `[start, end]`
///   with `words: []` (returns `(aligned_count, fallback_count)`).
#[allow(clippy::too_many_arguments)]
pub fn align_segments_with_crispasr(
    crispasr_bin: &Path,
    aligner_model_path: &Path,
    pcm_file: &Path,
    total_samples: usize,
    duration_sec: f64,
    work_dir: &Path,
    threads: i32,
    segments: &mut [TranscriptSegment],
    cancel: &AtomicBool,
    shutdown: &AtomicBool,
) -> Result<(usize, usize), EngineError> {
    let windows = plan_alignment_windows(segments, duration_sec);
    let mut aligned_count = 0usize;
    let mut fallback_count = 0usize;

    let sample_for_sec = |sec: f64| -> usize {
        ((sec.max(0.0) * f64::from(TARGET_SAMPLE_RATE)).round() as usize).min(total_samples)
    };

    for (w_idx, win) in windows.iter().enumerate() {
        if cancel.load(Ordering::Acquire) || shutdown.load(Ordering::Acquire) {
            return Err(EngineError::Cancelled);
        }

        let start_sample = sample_for_sec(win.window_start_sec);
        let end_sample = sample_for_sec(win.window_end_sec);
        if end_sample <= start_sample {
            fallback_count += win.segment_indices.len();
            continue;
        }
        let actual_offset_sec = start_sample as f64 / f64::from(TARGET_SAMPLE_RATE);

        let wav_path = work_dir.join(format!("align-w{w_idx}-{}.wav", Uuid::new_v4().simple()));
        let segs_json_path =
            work_dir.join(format!("align-w{w_idx}-{}.json", Uuid::new_v4().simple()));

        if write_pcm_f32_range_as_wav_16k(pcm_file, start_sample, end_sample, &wav_path).is_err() {
            fallback_count += win.segment_indices.len();
            continue;
        }

        let input_segs: Vec<AlignInputSegment<'_>> = win
            .segment_indices
            .iter()
            .map(|&idx| AlignInputSegment {
                text: segments[idx].text.as_str(),
            })
            .collect();

        let wrote_json = serde_json::to_string(&input_segs)
            .ok()
            .and_then(|s| fs::write(&segs_json_path, s).ok())
            .is_some();

        let batch_ok = if wrote_json {
            match run_align_only_segment_window(
                crispasr_bin,
                aligner_model_path,
                &wav_path,
                &segs_json_path,
                threads,
                actual_offset_sec,
                duration_sec,
                win.segment_indices.len(),
                cancel,
                shutdown,
            )? {
                Some(per_seg_words) => {
                    for (&seg_idx, words) in win.segment_indices.iter().zip(per_seg_words) {
                        segments[seg_idx].words = words;
                        aligned_count += 1;
                    }
                    true
                }
                None => false,
            }
        } else {
            false
        };

        let _ = fs::remove_file(&wav_path);
        let _ = fs::remove_file(&segs_json_path);

        if batch_ok {
            continue;
        }

        if win.segment_indices.len() == 1 {
            fallback_count += 1;
            continue;
        }

        // Multi-segment window failed (e.g. RC=10 on one fast Mandarin segment): retry each
        // segment individually on its own bounded audio slice so clean siblings still get words.
        for &seg_idx in &win.segment_indices {
            if cancel.load(Ordering::Acquire) || shutdown.load(Ordering::Acquire) {
                return Err(EngineError::Cancelled);
            }
            let seg_start = (segments[seg_idx].start - 0.16).max(0.0);
            let seg_end = (segments[seg_idx].end + 0.16).min(duration_sec);
            let s0 = sample_for_sec(seg_start);
            let s1 = sample_for_sec(seg_end);
            if s1 <= s0 {
                fallback_count += 1;
                continue;
            }
            let offset_sec = s0 as f64 / f64::from(TARGET_SAMPLE_RATE);
            let seg_wav = work_dir.join(format!("align-s{seg_idx}-{}.wav", Uuid::new_v4().simple()));
            if write_pcm_f32_range_as_wav_16k(pcm_file, s0, s1, &seg_wav).is_err() {
                fallback_count += 1;
                continue;
            }
            let aligned = run_align_only_single_segment(
                crispasr_bin,
                aligner_model_path,
                &seg_wav,
                &segments[seg_idx].text,
                threads,
                offset_sec,
                duration_sec,
                cancel,
                shutdown,
            )?;
            let _ = fs::remove_file(&seg_wav);

            if let Some(words) = aligned {
                segments[seg_idx].words = words;
                aligned_count += 1;
            } else {
                fallback_count += 1;
            }
        }
    }

    Ok((aligned_count, fallback_count))
}

#[allow(clippy::too_many_arguments)]
fn run_align_only_segment_window(
    crispasr_bin: &Path,
    aligner_model_path: &Path,
    wav_path: &Path,
    segs_json_path: &Path,
    threads: i32,
    offset_sec: f64,
    duration_sec: f64,
    expected_segments: usize,
    cancel: &AtomicBool,
    shutdown: &AtomicBool,
) -> Result<Option<Vec<Vec<TranscriptWord>>>, EngineError> {
    let mut cmd = Command::new(crispasr_bin);
    cmd.arg("--align-only")
        .arg("-am")
        .arg(aligner_model_path)
        .arg("-f")
        .arg(wav_path)
        .arg("--text-file")
        .arg(segs_json_path)
        .arg("--align-format")
        .arg("json")
        .arg("--align-granularity")
        .arg("segment")
        .arg("--no-prints");
    if threads > 0 {
        cmd.arg("-t").arg(threads.to_string());
    }

    let output = run_command_cancellable(&mut cmd, cancel, shutdown, Duration::from_secs(300))?;
    if !output.status.success() {
        tracing::debug!(
            status = %output.status,
            stderr = %summarize_stderr(&output.stderr),
            "crispasr --align-only window failed; will fall back per segment / segment-level timestamps"
        );
        return Ok(None);
    }

    let stdout = String::from_utf8_lossy(&output.stdout);
    let raw_groups = match parse_align_only_segment_json(stdout.trim()) {
        Ok(g) if g.len() == expected_segments => g,
        _ => return Ok(None),
    };

    let mut validated = Vec::with_capacity(expected_segments);
    for group in raw_groups {
        let shifted: Vec<TranscriptWord> = group
            .into_iter()
            .map(|w| TranscriptWord {
                word: w.word,
                start: w.start + offset_sec,
                end: w.end + offset_sec,
            })
            .collect();
        match validate_monotonic_words(shifted, duration_sec) {
            Some(valid) => validated.push(valid),
            None => return Ok(None),
        }
    }
    Ok(Some(validated))
}

#[allow(clippy::too_many_arguments)]
fn run_align_only_single_segment(
    crispasr_bin: &Path,
    aligner_model_path: &Path,
    wav_path: &Path,
    text: &str,
    threads: i32,
    offset_sec: f64,
    duration_sec: f64,
    cancel: &AtomicBool,
    shutdown: &AtomicBool,
) -> Result<Option<Vec<TranscriptWord>>, EngineError> {
    let mut cmd = Command::new(crispasr_bin);
    cmd.arg("--align-only")
        .arg("-am")
        .arg(aligner_model_path)
        .arg("-f")
        .arg(wav_path)
        .arg("--ref-text")
        .arg(text)
        .arg("--align-format")
        .arg("json")
        .arg("--align-granularity")
        .arg("word")
        .arg("--no-prints");
    if threads > 0 {
        cmd.arg("-t").arg(threads.to_string());
    }

    let output = run_command_cancellable(&mut cmd, cancel, shutdown, Duration::from_secs(120))?;
    if !output.status.success() {
        tracing::debug!(
            status = %output.status,
            stderr = %summarize_stderr(&output.stderr),
            "crispasr --align-only single segment failed; falling back losslessly to segment timestamps"
        );
        return Ok(None);
    }

    let stdout = String::from_utf8_lossy(&output.stdout);
    let raw_words = match parse_align_only_word_json(stdout.trim()) {
        Ok(w) => w,
        Err(_) => return Ok(None),
    };
    let shifted: Vec<TranscriptWord> = raw_words
        .into_iter()
        .map(|w| TranscriptWord {
            word: w.word,
            start: w.start + offset_sec,
            end: w.end + offset_sec,
        })
        .collect();
    Ok(validate_monotonic_words(shifted, duration_sec))
}

fn summarize_stderr(stderr: &[u8]) -> String {
    let s = String::from_utf8_lossy(stderr);
    let lines: Vec<&str> = s
        .lines()
        .map(str::trim)
        .filter(|l| !l.is_empty())
        .collect();
    if lines.len() <= 5 {
        lines.join(" | ")
    } else {
        lines[lines.len() - 5..].join(" | ")
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_vibevoice_cli_json_and_server_diarized_json() {
        let cli_json = r#"{
            "crispasr": {"backend": "vibevoice", "model": "vibevoice-asr-q4_k.gguf", "language": "auto"},
            "transcription": [
                {"offsets": {"from": 0, "to": 6160}, "speaker": "(Speaker 0) ", "text": "Good morning team."},
                {"offsets": {"from": 7830, "to": 13310}, "speaker": "(Speaker 1) ", "text": "Ready to ship."}
            ]
        }"#;
        let segs = parse_crispasr_cli_json(cli_json).unwrap();
        assert_eq!(segs.len(), 2);
        assert_eq!(segs[0].start, 0.0);
        assert_eq!(segs[0].end, 6.16);
        assert_eq!(segs[0].speaker.as_deref(), Some("(Speaker 0) "));
        assert_eq!(segs[1].start, 7.83);
        assert_eq!(segs[1].speaker.as_deref(), Some("(Speaker 1) "));

        let srv_json = r#"{
            "task": "transcribe",
            "language": "zh",
            "duration": 5.0,
            "text": "你好世界",
            "segments": [
                {
                    "id": 0, "start": 0.1, "end": 4.8, "text": "你好世界",
                    "speaker": "A", "type": "transcript.text.segment",
                    "words": [
                        {"word": "你好", "start": 0.1, "end": 2.0},
                        {"word": "世界", "start": 2.0, "end": 4.8}
                    ]
                }
            ]
        }"#;
        let srv_segs = parse_crispasr_server_json(srv_json).unwrap();
        assert_eq!(srv_segs.len(), 1);
        assert_eq!(srv_segs[0].speaker.as_deref(), Some("A"));
        assert_eq!(srv_segs[0].words.len(), 2);
    }

    #[test]
    fn parses_align_only_segment_and_word_json() {
        let seg_json = r#"[
            {"text": "Hello world.", "start": 0.0, "end": 1.2, "words": [
                {"word": "Hello", "start": 0.0, "end": 0.5},
                {"word": "world.", "start": 0.5, "end": 1.2}
            ]}
        ]"#;
        let groups = parse_align_only_segment_json(seg_json).unwrap();
        assert_eq!(groups.len(), 1);
        assert_eq!(groups[0].len(), 2);
        assert_eq!(groups[0][1].word, "world.");

        let word_json = r#"[{"word":"Hello","start":0.0,"end":0.5}]"#;
        let words = parse_align_only_word_json(word_json).unwrap();
        assert_eq!(words.len(), 1);
        assert_eq!(words[0].end, 0.5);
    }

    #[cfg(unix)]
    #[test]
    fn align_only_skips_placeholders_and_falls_back_losslessly_on_rc10() {
        use std::os::unix::fs::PermissionsExt;

        let dir = tempfile::tempdir().unwrap();
        let fake_bin = dir.path().join("fake-crispasr.sh");
        // Fake crispasr --align-only script:
        // - If batch JSON contains "FAIL_SEGMENT", exit 10 (simulating Qwen3-FA Mandarin collapse)
        // - If single --ref-text is "FAIL_SEGMENT", exit 10
        // - Otherwise emit valid JSON for segment or word granularity.
        let script = r#"#!/bin/sh
TEXT_FILE=""
REF_TEXT=""
GRAN="word"
while [ $# -gt 0 ]; do
  case "$1" in
    --text-file) TEXT_FILE="$2"; shift 2 ;;
    --ref-text) REF_TEXT="$2"; shift 2 ;;
    --align-granularity) GRAN="$2"; shift 2 ;;
    *) shift ;;
  esac
done
if [ -n "$TEXT_FILE" ]; then
  if grep -q "FAIL_SEGMENT" "$TEXT_FILE"; then
    echo "crispasr[aligner-qwen3]: isolated zero-duration unit at 32 cs; discarding alignment" >&2
    exit 10
  fi
  echo '[{"text":"Clean one.","start":0.16,"end":1.5,"words":[{"word":"Clean","start":0.16,"end":0.7},{"word":"one.","start":0.7,"end":1.5}]}]'
  exit 0
fi
if [ "$REF_TEXT" = "FAIL_SEGMENT" ]; then
  echo "crispasr[aligner-qwen3]: isolated zero-duration unit; discarding alignment" >&2
  exit 10
fi
echo '[{"word":"Sibling","start":0.16,"end":0.8},{"word":"ok.","start":0.8,"end":1.4}]'
exit 0
"#;
        fs::write(&fake_bin, script).unwrap();
        fs::set_permissions(&fake_bin, fs::Permissions::from_mode(0o755)).unwrap();

        let fake_aligner = dir.path().join("qwen3-forced-aligner-0.6b-q4_k.gguf");
        let mut gguf = b"GGUF".to_vec();
        gguf.extend_from_slice(&3u32.to_le_bytes());
        gguf.resize(64, 0);
        fs::write(&fake_aligner, &gguf).unwrap();

        let pcm_path = dir.path().join("pcm.f32");
        let total_samples = 16_000 * 12;
        audio::write_pcm_f32_file(&pcm_path, &vec![0.1_f32; total_samples]).unwrap();

        let mut segs = vec![
            TranscriptSegment {
                start: 0.0,
                end: 2.0,
                speaker: Some("spk_0".to_owned()),
                text: "Clean one.".to_owned(),
                confidence: None,
                words: vec![],
            },
            TranscriptSegment {
                start: 2.0,
                end: 4.0,
                speaker: Some("spk_0".to_owned()),
                text: "[Hard Speech]".to_owned(),
                confidence: None,
                words: vec![],
            },
            TranscriptSegment {
                start: 4.0,
                end: 6.0,
                speaker: Some("spk_1".to_owned()),
                text: "Sibling ok.".to_owned(),
                confidence: None,
                words: vec![],
            },
            TranscriptSegment {
                start: 6.2,
                end: 8.5,
                speaker: Some("spk_1".to_owned()),
                text: "FAIL_SEGMENT".to_owned(),
                confidence: None,
                words: vec![],
            },
        ];

        let cancel = AtomicBool::new(false);
        let shutdown = AtomicBool::new(false);
        let (aligned, fallbacks) = align_segments_with_crispasr(
            &fake_bin,
            &fake_aligner,
            &pcm_path,
            total_samples,
            12.0,
            dir.path(),
            1,
            &mut segs,
            &cancel,
            &shutdown,
        )
        .unwrap();

        assert_eq!(aligned, 2, "clean window + clean sibling must both align");
        assert_eq!(fallbacks, 1, "FAIL_SEGMENT must fall back losslessly");
        assert_eq!(segs[0].words.len(), 2);
        assert!(segs[1].words.is_empty(), "placeholder must stay unaligned");
        assert_eq!(segs[1].text, "[Hard Speech]");
        assert_eq!(segs[2].words.len(), 2, "clean sibling must still get words");
        assert!(
            segs[3].words.is_empty(),
            "RC=10 segment must fall back losslessly to segment timestamps"
        );
        assert_eq!(segs[3].start, 6.2);
        assert_eq!(segs[3].end, 8.5);
    }

    #[cfg(unix)]
    #[test]
    fn cancels_and_kills_long_running_subprocess_promptly() {
        use std::os::unix::fs::PermissionsExt;

        let dir = tempfile::tempdir().unwrap();
        let sleeper = dir.path().join("sleep-crispasr.sh");
        fs::write(&sleeper, "#!/bin/sh\nsleep 30\n").unwrap();
        fs::set_permissions(&sleeper, fs::Permissions::from_mode(0o755)).unwrap();

        let cancel = Arc::new(AtomicBool::new(false));
        let shutdown = Arc::new(AtomicBool::new(false));
        let cancel_bg = Arc::clone(&cancel);
        thread::spawn(move || {
            thread::sleep(Duration::from_millis(80));
            cancel_bg.store(true, Ordering::Release);
        });

        let t0 = Instant::now();
        let mut cmd = Command::new(&sleeper);
        let err = run_command_cancellable(&mut cmd, &cancel, &shutdown, Duration::from_secs(10))
            .err()
            .expect("must cancel");
        assert!(matches!(err, EngineError::Cancelled));
        assert!(
            t0.elapsed() < Duration::from_secs(2),
            "cancel kill took too long: {:?}",
            t0.elapsed()
        );
    }
}
