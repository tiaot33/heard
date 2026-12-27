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
use std::sync::mpsc;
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
const ALIGN_WINDOW_TIMEOUT: Duration = Duration::from_secs(300);
const ALIGN_SEGMENT_TIMEOUT: Duration = Duration::from_secs(120);
const ALIGN_TOTAL_BUDGET: Duration = Duration::from_secs(300);

pub struct SubprocessOutput {
    pub status: ExitStatus,
    pub stdout: Vec<u8>,
    pub stderr: Vec<u8>,
}

#[cfg(unix)]
fn configure_process_group(cmd: &mut Command) {
    use std::os::unix::process::CommandExt;
    cmd.process_group(0);
}

#[cfg(not(unix))]
fn configure_process_group(_cmd: &mut Command) {}

#[cfg(unix)]
fn kill_process_group(pid: u32) {
    if let Ok(pgid) = i32::try_from(pid)
        && pgid > 0
    {
        // SAFETY: `pgid > 0` targets only the child's own dedicated process group created via
        // `CommandExt::process_group(0)`, terminating both root and any wrapper descendants.
        unsafe {
            let _ = libc::kill(-pgid, libc::SIGKILL);
        }
    }
}

#[cfg(not(unix))]
fn kill_process_group(_pid: u32) {}

fn kill_child_tree(child: &mut Child) {
    kill_process_group(child.id());
    let _ = child.kill();
    let _ = child.wait();
}

fn spawn_capped_reader_channel<R: Read + Send + 'static>(
    mut reader: R,
    cap: usize,
) -> (mpsc::Receiver<Vec<u8>>, thread::JoinHandle<()>) {
    let (tx, rx) = mpsc::sync_channel(1);
    let handle = thread::spawn(move || {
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
        let _ = tx.send(out);
    });
    (rx, handle)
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

/// Runs a `Command` in its own process group (on Unix) with `stdin=null`, polling `cancel` /
/// `shutdown` / `timeout` every 20 ms, killing the entire process tree on cancel/timeout, and
/// bounding stdout/stderr pipe draining to the same timeout and cancellation budget.
pub fn run_command_cancellable(
    cmd: &mut Command,
    cancel: &AtomicBool,
    shutdown: &AtomicBool,
    timeout: Duration,
) -> Result<SubprocessOutput, EngineError> {
    if cancel.load(Ordering::Acquire) || shutdown.load(Ordering::Acquire) {
        return Err(EngineError::Cancelled);
    }

    configure_process_group(cmd);
    let mut child = cmd
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(|e| EngineError::Internal(format!("failed to spawn crispasr: {e}")))?;

    let pid = child.id();
    let stdout_pipe = child
        .stdout
        .take()
        .map(|s| spawn_capped_reader_channel(s, MAX_CAPTURED_OUTPUT_BYTES));
    let stderr_pipe = child
        .stderr
        .take()
        .map(|s| spawn_capped_reader_channel(s, MAX_CAPTURED_STDERR_BYTES));

    let started = Instant::now();
    let deadline = started + timeout;
    let status = loop {
        match child.try_wait() {
            Ok(Some(st)) => break st,
            Ok(None) => {
                if cancel.load(Ordering::Acquire) || shutdown.load(Ordering::Acquire) {
                    kill_child_tree(&mut child);
                    return Err(EngineError::Cancelled);
                }
                if Instant::now() >= deadline {
                    kill_child_tree(&mut child);
                    return Err(EngineError::Internal(format!(
                        "crispasr subprocess timed out after {}s",
                        timeout.as_secs()
                    )));
                }
                thread::sleep(POLL_INTERVAL);
            }
            Err(e) => {
                kill_child_tree(&mut child);
                return Err(EngineError::Internal(format!(
                    "failed waiting on crispasr subprocess: {e}"
                )));
            }
        }
    };

    // Drain stdout/stderr under the same timeout & cancellation budget so a wrapper descendant
    // inheriting stdio pipes cannot hang indefinitely after the root process exits.
    let mut stdout_val = if stdout_pipe.is_some() {
        None
    } else {
        Some(Vec::new())
    };
    let mut stderr_val = if stderr_pipe.is_some() {
        None
    } else {
        Some(Vec::new())
    };

    loop {
        if stdout_val.is_none()
            && let Some((ref rx, _)) = stdout_pipe
        {
            match rx.try_recv() {
                Ok(buf) => stdout_val = Some(buf),
                Err(mpsc::TryRecvError::Disconnected) => stdout_val = Some(Vec::new()),
                Err(mpsc::TryRecvError::Empty) => {}
            }
        }
        if stderr_val.is_none()
            && let Some((ref rx, _)) = stderr_pipe
        {
            match rx.try_recv() {
                Ok(buf) => stderr_val = Some(buf),
                Err(mpsc::TryRecvError::Disconnected) => stderr_val = Some(Vec::new()),
                Err(mpsc::TryRecvError::Empty) => {}
            }
        }
        if stdout_val.is_some() && stderr_val.is_some() {
            break;
        }
        if cancel.load(Ordering::Acquire) || shutdown.load(Ordering::Acquire) {
            kill_process_group(pid);
            return Err(EngineError::Cancelled);
        }
        if Instant::now() >= deadline {
            kill_process_group(pid);
            return Err(EngineError::Internal(format!(
                "crispasr subprocess timed out after {}s while draining output pipes",
                timeout.as_secs()
            )));
        }
        thread::sleep(POLL_INTERVAL);
    }

    if let Some((_, h)) = stdout_pipe {
        let _ = h.join();
    }
    if let Some((_, h)) = stderr_pipe {
        let _ = h.join();
    }

    Ok(SubprocessOutput {
        status,
        stdout: stdout_val.unwrap_or_default(),
        stderr: stderr_val.unwrap_or_default(),
    })
}

// Conservative generation token cap for VibeVoice-ASR CLI (`-n`):
// Measured against the VibeVoice-ASR / Qwen2.5 tokenizer, normal 10-12m dialogue
// with per-turn JSON framing (`Start`/`End`/`Speaker`/`Content`) takes ~6.7 tokens/s
// (~4,040 tokens for 600s, ~4,856 tokens for 720s). Scaling at 8.0 tokens/s with a
// [256, 8192] primary budget gives ~19% headroom for normal-to-fast 10-12m windows
// while still capping short noise loops tightly; hitting the cap triggers truncation
// detection (one 1.5x retry up to 12,288 tokens for non-repetitive dense speech, or
// an explicit error rather than silently persisting a truncated transcript).
pub const VIBEVOICE_MAX_TOKENS_PER_SEC: f64 = 8.0;
pub const VIBEVOICE_MIN_MAX_NEW_TOKENS: usize = 256;
pub const VIBEVOICE_MAX_NEW_TOKENS_CEILING: usize = 8192;
pub const VIBEVOICE_RETRY_MAX_NEW_TOKENS_CEILING: usize = 12_288;

pub fn compute_vibevoice_max_new_tokens(duration_sec: f64) -> usize {
    if !duration_sec.is_finite() || duration_sec <= 0.0 {
        return VIBEVOICE_MIN_MAX_NEW_TOKENS;
    }
    let scaled = (duration_sec * VIBEVOICE_MAX_TOKENS_PER_SEC).ceil();
    if !scaled.is_finite() || scaled <= 0.0 {
        return VIBEVOICE_MIN_MAX_NEW_TOKENS;
    }
    (scaled as usize).clamp(VIBEVOICE_MIN_MAX_NEW_TOKENS, VIBEVOICE_MAX_NEW_TOKENS_CEILING)
}

/// Parses CrispASR's `vibevoice: generated <N> tokens` stderr line so we can detect
/// when autoregressive decoding hit the `-n` (`--max-new-tokens`) ceiling instead of EOS.
pub fn parse_vibevoice_generated_tokens(stderr: &[u8]) -> Option<usize> {
    let text = String::from_utf8_lossy(stderr);
    let mut last = None;
    for line in text.lines() {
        let Some((_, after)) = line.split_once("vibevoice: generated ") else {
            continue;
        };
        let mut parts = after.split_whitespace();
        let Some(num_str) = parts.next() else {
            continue;
        };
        let Some(unit) = parts.next() else {
            continue;
        };
        if !unit.starts_with("token") {
            continue;
        }
        if let Ok(n) = num_str.parse::<usize>() {
            last = Some(n);
        }
    }
    last
}

fn looks_like_repetition_loop(segments: &[RawCrispAsrSegment]) -> bool {
    if segments.is_empty() {
        return true;
    }
    const TAIL_REPEAT_WINDOW: usize = 4;
    if segments.len() >= TAIL_REPEAT_WINDOW {
        let tail = &segments[segments.len() - TAIL_REPEAT_WINDOW..];
        let first_text = tail[0].text.trim();
        let first_speaker = tail[0].speaker.as_deref().map(str::trim);
        if !first_text.is_empty()
            && tail.iter().all(|s| {
                s.text.trim() == first_text && s.speaker.as_deref().map(str::trim) == first_speaker
            })
        {
            return true;
        }
    }
    false
}

/// Writes a bounded sample slice `[start_sample, end_sample)` from a mono f32le PCM file
/// into a standard mono PCM16 WAV file at `sample_rate` Hz (pure Rust, zero `ffmpeg`, zero silence splicing).
pub fn write_pcm_f32_range_as_wav(
    pcm_file: &Path,
    start_sample: usize,
    end_sample: usize,
    sample_rate: u32,
    wav_out: &Path,
) -> Result<usize, EngineError> {
    if end_sample <= start_sample {
        return Err(EngineError::Internal(
            "empty sample range requested for WAV extraction".to_owned(),
        ));
    }
    let samples = audio::read_pcm_f32_range(pcm_file, start_sample, end_sample)
        .map_err(|e| EngineError::Internal(format!("failed reading PCM slice: {e}")))?;
    write_f32_slice_as_wav(&samples, sample_rate, wav_out)?;
    Ok(samples.len())
}

/// Writes a bounded sample slice `[start_sample, end_sample)` from a 16 kHz mono f32le PCM file
/// into a standard 16 kHz mono PCM16 WAV file (pure Rust, zero `ffmpeg`, zero silence splicing).
pub fn write_pcm_f32_range_as_wav_16k(
    pcm_file: &Path,
    start_sample: usize,
    end_sample: usize,
    wav_out: &Path,
) -> Result<usize, EngineError> {
    write_pcm_f32_range_as_wav(pcm_file, start_sample, end_sample, TARGET_SAMPLE_RATE, wav_out)
}

pub fn write_f32_slice_as_wav_16k(samples: &[f32], wav_out: &Path) -> Result<(), EngineError> {
    write_f32_slice_as_wav(samples, TARGET_SAMPLE_RATE, wav_out)
}

pub fn write_f32_slice_as_wav(
    samples: &[f32],
    sample_rate: u32,
    wav_out: &Path,
) -> Result<(), EngineError> {
    let data_bytes = u32::try_from(samples.len().saturating_mul(2))
        .map_err(|_| EngineError::Internal("WAV slice exceeds 4 GiB RIFF limit".to_owned()))?;
    let riff_size = 36u32
        .checked_add(data_bytes)
        .ok_or_else(|| EngineError::Internal("WAV RIFF header overflow".to_owned()))?;
    let byte_rate = sample_rate
        .checked_mul(2)
        .ok_or_else(|| EngineError::Internal("WAV byte rate overflow".to_owned()))?;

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
        .and_then(|_| w.write_all(&sample_rate.to_le_bytes()))
        .and_then(|_| w.write_all(&byte_rate.to_le_bytes()))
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

/// Runs `crispasr` in CLI mode for `vibevoice` (24 kHz native WAV input, `--lid-backend off`,
/// `--chunk-seconds 0`, `-n <max_new_tokens>`, `--context <hotwords>`, zero `-am`).
///
/// Detects when generation exhausts `-n` (`vibevoice: generated >= max_new_tokens` on stderr):
/// retries once with a 1.5x budget (up to 12,288 tokens) for non-repetitive dense speech, and
/// fails closed with an error rather than silently returning a truncated partial transcript.
#[allow(clippy::too_many_arguments)]
pub fn run_vibevoice_cli(
    crispasr_bin: &Path,
    backend: &str,
    model_path: &Path,
    wav_path: &Path,
    duration_sec: f64,
    work_dir: &Path,
    hotwords: &[String],
    threads: i32,
    cancel: &AtomicBool,
    shutdown: &AtomicBool,
) -> Result<Vec<RawCrispAsrSegment>, EngineError> {
    let initial_budget = compute_vibevoice_max_new_tokens(duration_sec);
    let (segments, generated) = invoke_vibevoice_cli_once(
        crispasr_bin,
        backend,
        model_path,
        wav_path,
        work_dir,
        hotwords,
        threads,
        initial_budget,
        cancel,
        shutdown,
    )?;

    let Some(gen_tokens) = generated else {
        return Ok(segments);
    };
    if gen_tokens < initial_budget {
        return Ok(segments);
    }

    let retry_budget = (initial_budget.saturating_mul(3) / 2).min(VIBEVOICE_RETRY_MAX_NEW_TOKENS_CEILING);
    if !looks_like_repetition_loop(&segments) && retry_budget > initial_budget {
        let last_end = segments.iter().map(|s| s.end).fold(0.0_f64, f64::max);
        tracing::warn!(
            backend,
            initial_budget,
            generated_tokens = gen_tokens,
            retry_budget,
            last_end_sec = format!("{last_end:.1}"),
            duration_sec = format!("{duration_sec:.1}"),
            "vibevoice hit -n max_new_tokens budget on dense transcript; retrying once with expanded budget"
        );
        let (retry_segments, retry_generated) = invoke_vibevoice_cli_once(
            crispasr_bin,
            backend,
            model_path,
            wav_path,
            work_dir,
            hotwords,
            threads,
            retry_budget,
            cancel,
            shutdown,
        )?;
        if retry_generated.is_none_or(|n| n < retry_budget) {
            return Ok(retry_segments);
        }
        let retry_gen = retry_generated.unwrap_or(retry_budget);
        let retry_last_end = retry_segments.iter().map(|s| s.end).fold(0.0_f64, f64::max);
        return Err(EngineError::Internal(format!(
            "crispasr CLI ({backend}) hit expanded -n max_new_tokens budget ({retry_budget}, generated {retry_gen} tokens; last segment ended at {retry_last_end:.1}s / {duration_sec:.1}s); refusing to return truncated transcript"
        )));
    }

    let last_end = segments.iter().map(|s| s.end).fold(0.0_f64, f64::max);
    Err(EngineError::Internal(format!(
        "crispasr CLI ({backend}) hit -n max_new_tokens budget ({initial_budget}, generated {gen_tokens} tokens; last segment ended at {last_end:.1}s / {duration_sec:.1}s); refusing to return truncated transcript"
    )))
}

#[allow(clippy::too_many_arguments)]
fn invoke_vibevoice_cli_once(
    crispasr_bin: &Path,
    backend: &str,
    model_path: &Path,
    wav_path: &Path,
    work_dir: &Path,
    hotwords: &[String],
    threads: i32,
    max_new_tokens: usize,
    cancel: &AtomicBool,
    shutdown: &AtomicBool,
) -> Result<(Vec<RawCrispAsrSegment>, Option<usize>), EngineError> {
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
        .arg("-n")
        .arg(max_new_tokens.to_string())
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

    let segments = parse_crispasr_cli_json(&raw_json)?;
    let generated = parse_vibevoice_generated_tokens(&output.stderr);
    Ok((segments, generated))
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

        configure_process_group(&mut cmd);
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
        kill_process_group(self.child.id());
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
        // Never route 127.0.0.1 loopback traffic through HTTP_PROXY / ALL_PROXY.
        .proxy(None)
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

enum AlignStepOutcome<T> {
    Aligned(T),
    SegmentFailed,
    AbortRemaining(String),
}

/// Runs `crispasr --align-only` over bounded (`<= 110 s`) clean non-placeholder segment windows.
///
/// - Placeholder segments (`[Hard Speech]`, `[Environmental Sounds]`, `[Music]`, etc.) are
///   skipped automatically without mutating raw transcript text.
/// - If a multi-segment window exits non-zero (e.g. `RC=10` zero-duration unit on fast Mandarin)
///   or fails monotonicity validation, retries each segment in that window individually so one
///   bad segment never discards neighboring segments.
/// - Any spawn error, timeout, or remaining-budget exhaustion aborts further alignment attempts
///   and falls back **losslessly** to segment-level `[start, end]` timestamps without failing the
///   already-completed transcription (only explicit request cancellation / server shutdown
///   propagates `EngineError::Cancelled`).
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
    align_segments_with_crispasr_with_timeouts(
        crispasr_bin,
        aligner_model_path,
        pcm_file,
        total_samples,
        duration_sec,
        work_dir,
        threads,
        segments,
        cancel,
        shutdown,
        ALIGN_WINDOW_TIMEOUT,
        ALIGN_SEGMENT_TIMEOUT,
        ALIGN_TOTAL_BUDGET,
    )
}

#[allow(clippy::too_many_arguments)]
fn align_segments_with_crispasr_with_timeouts(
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
    window_timeout: Duration,
    segment_timeout: Duration,
    total_budget: Duration,
) -> Result<(usize, usize), EngineError> {
    let windows = plan_alignment_windows(segments, duration_sec);
    let mut aligned_count = 0usize;
    let mut fallback_count = 0usize;
    let total_deadline = Instant::now() + total_budget;

    let sample_for_sec = |sec: f64| -> usize {
        ((sec.max(0.0) * f64::from(TARGET_SAMPLE_RATE)).round() as usize).min(total_samples)
    };

    for (w_idx, win) in windows.iter().enumerate() {
        if cancel.load(Ordering::Acquire) || shutdown.load(Ordering::Acquire) {
            return Err(EngineError::Cancelled);
        }

        let remaining = total_deadline.saturating_duration_since(Instant::now());
        if remaining.is_zero() {
            let unaligned: usize = windows[w_idx..].iter().map(|w| w.segment_indices.len()).sum();
            fallback_count += unaligned;
            tracing::warn!(
                unaligned_segments = unaligned,
                "alignment total time budget exhausted; preserving segment-level timestamps losslessly"
            );
            break;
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

        let mut aborted_reason: Option<String> = None;
        let batch_ok = if wrote_json {
            let step_timeout = window_timeout.min(remaining);
            match run_align_only_segment_window(
                crispasr_bin,
                aligner_model_path,
                &wav_path,
                &segs_json_path,
                threads,
                actual_offset_sec,
                duration_sec,
                win.segment_indices.len(),
                step_timeout,
                cancel,
                shutdown,
            )? {
                AlignStepOutcome::Aligned(per_seg_words) => {
                    for (&seg_idx, words) in win.segment_indices.iter().zip(per_seg_words) {
                        segments[seg_idx].words = words;
                        aligned_count += 1;
                    }
                    true
                }
                AlignStepOutcome::SegmentFailed => false,
                AlignStepOutcome::AbortRemaining(reason) => {
                    aborted_reason = Some(reason);
                    false
                }
            }
        } else {
            false
        };

        let _ = fs::remove_file(&wav_path);
        let _ = fs::remove_file(&segs_json_path);

        if let Some(reason) = aborted_reason {
            let unaligned: usize = windows[w_idx..].iter().map(|w| w.segment_indices.len()).sum();
            fallback_count += unaligned;
            tracing::warn!(
                unaligned_segments = unaligned,
                reason = %reason,
                "crispasr --align-only window failed to run or timed out; falling back losslessly to segment-level timestamps"
            );
            break;
        }

        if batch_ok {
            continue;
        }

        if win.segment_indices.len() == 1 {
            fallback_count += 1;
            continue;
        }

        // Multi-segment window failed (e.g. RC=10 on one fast Mandarin segment): retry each
        // segment individually on its own bounded audio slice so clean siblings still get words.
        let mut abort_all = false;
        for (pos, &seg_idx) in win.segment_indices.iter().enumerate() {
            if cancel.load(Ordering::Acquire) || shutdown.load(Ordering::Acquire) {
                return Err(EngineError::Cancelled);
            }
            let seg_remaining = total_deadline.saturating_duration_since(Instant::now());
            if seg_remaining.is_zero() {
                let rem_in_win = win.segment_indices.len() - pos;
                let rem_after: usize = windows[w_idx + 1..]
                    .iter()
                    .map(|w| w.segment_indices.len())
                    .sum();
                fallback_count += rem_in_win + rem_after;
                tracing::warn!(
                    unaligned_segments = rem_in_win + rem_after,
                    "alignment total time budget exhausted during per-segment retry; preserving segment-level timestamps losslessly"
                );
                abort_all = true;
                break;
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
            let step_timeout = segment_timeout.min(seg_remaining);
            let outcome = run_align_only_single_segment(
                crispasr_bin,
                aligner_model_path,
                &seg_wav,
                &segments[seg_idx].text,
                threads,
                offset_sec,
                duration_sec,
                step_timeout,
                cancel,
                shutdown,
            )?;
            let _ = fs::remove_file(&seg_wav);

            match outcome {
                AlignStepOutcome::Aligned(words) => {
                    segments[seg_idx].words = words;
                    aligned_count += 1;
                }
                AlignStepOutcome::SegmentFailed => {
                    fallback_count += 1;
                }
                AlignStepOutcome::AbortRemaining(reason) => {
                    let rem_in_win = win.segment_indices.len() - pos;
                    let rem_after: usize = windows[w_idx + 1..]
                        .iter()
                        .map(|w| w.segment_indices.len())
                        .sum();
                    fallback_count += rem_in_win + rem_after;
                    tracing::warn!(
                        unaligned_segments = rem_in_win + rem_after,
                        reason = %reason,
                        "crispasr --align-only single segment failed to run or timed out; falling back losslessly to segment-level timestamps"
                    );
                    abort_all = true;
                    break;
                }
            }
        }
        if abort_all {
            break;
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
    timeout: Duration,
    cancel: &AtomicBool,
    shutdown: &AtomicBool,
) -> Result<AlignStepOutcome<Vec<Vec<TranscriptWord>>>, EngineError> {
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

    let output = match run_command_cancellable(&mut cmd, cancel, shutdown, timeout) {
        Ok(out) => out,
        Err(EngineError::Cancelled) => return Err(EngineError::Cancelled),
        Err(other) => return Ok(AlignStepOutcome::AbortRemaining(other.to_string())),
    };
    if !output.status.success() {
        tracing::debug!(
            status = %output.status,
            stderr = %summarize_stderr(&output.stderr),
            "crispasr --align-only window failed; will fall back per segment / segment-level timestamps"
        );
        return Ok(AlignStepOutcome::SegmentFailed);
    }

    let stdout = String::from_utf8_lossy(&output.stdout);
    let raw_groups = match parse_align_only_segment_json(stdout.trim()) {
        Ok(g) if g.len() == expected_segments => g,
        _ => return Ok(AlignStepOutcome::SegmentFailed),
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
            None => return Ok(AlignStepOutcome::SegmentFailed),
        }
    }
    Ok(AlignStepOutcome::Aligned(validated))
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
    timeout: Duration,
    cancel: &AtomicBool,
    shutdown: &AtomicBool,
) -> Result<AlignStepOutcome<Vec<TranscriptWord>>, EngineError> {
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

    let output = match run_command_cancellable(&mut cmd, cancel, shutdown, timeout) {
        Ok(out) => out,
        Err(EngineError::Cancelled) => return Err(EngineError::Cancelled),
        Err(other) => return Ok(AlignStepOutcome::AbortRemaining(other.to_string())),
    };
    if !output.status.success() {
        tracing::debug!(
            status = %output.status,
            stderr = %summarize_stderr(&output.stderr),
            "crispasr --align-only single segment failed; falling back losslessly to segment timestamps"
        );
        return Ok(AlignStepOutcome::SegmentFailed);
    }

    let stdout = String::from_utf8_lossy(&output.stdout);
    let raw_words = match parse_align_only_word_json(stdout.trim()) {
        Ok(w) => w,
        Err(_) => return Ok(AlignStepOutcome::SegmentFailed),
    };
    let shifted: Vec<TranscriptWord> = raw_words
        .into_iter()
        .map(|w| TranscriptWord {
            word: w.word,
            start: w.start + offset_sec,
            end: w.end + offset_sec,
        })
        .collect();
    match validate_monotonic_words(shifted, duration_sec) {
        Some(valid) => Ok(AlignStepOutcome::Aligned(valid)),
        None => Ok(AlignStepOutcome::SegmentFailed),
    }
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

    #[cfg(unix)]
    #[test]
    fn wrapper_descendant_holding_pipes_is_killed_at_timeout_and_does_not_hang() {
        use std::os::unix::fs::PermissionsExt;

        // Regression for Codex Round 1 P2: wrapper spawns background descendant inheriting
        // stdout/stderr and exits immediately; runner must bound pipe draining to `timeout`
        // and kill the process group rather than waiting 3s for the descendant to finish.
        let dir = tempfile::tempdir().unwrap();
        let pid_file = dir.path().join("child.pid");
        let wrapper = dir.path().join("wrapper-crispasr.sh");
        let script = format!(
            "#!/bin/sh\n(sleep 5) &\necho $! > \"{}\"\nexit 0\n",
            pid_file.display()
        );
        fs::write(&wrapper, script).unwrap();
        fs::set_permissions(&wrapper, fs::Permissions::from_mode(0o755)).unwrap();

        let cancel = AtomicBool::new(false);
        let shutdown = AtomicBool::new(false);
        let t0 = Instant::now();
        let mut cmd = Command::new(&wrapper);
        let err = run_command_cancellable(&mut cmd, &cancel, &shutdown, Duration::from_millis(300))
            .err()
            .expect("wrapper with pipe-holding descendant must time out");
        let elapsed = t0.elapsed();
        assert!(
            matches!(err, EngineError::Internal(ref m) if m.contains("timed out")),
            "expected timeout error, got {err:?}"
        );
        assert!(
            elapsed < Duration::from_secs(2),
            "pipe drain hung past timeout: {elapsed:?}"
        );

        // Verify the background descendant was killed by process-group SIGKILL.
        thread::sleep(Duration::from_millis(100));
        if let Ok(pid_txt) = fs::read_to_string(&pid_file)
            && let Ok(child_pid) = pid_txt.trim().parse::<i32>()
        {
            let alive = unsafe { libc::kill(child_pid, 0) } == 0;
            assert!(!alive, "descendant pid {child_pid} survived process-group kill");
        }
    }

    #[cfg(unix)]
    #[test]
    fn align_only_timeout_and_spawn_error_fall_back_losslessly_and_preserve_cancel() {
        use std::os::unix::fs::PermissionsExt;

        let dir = tempfile::tempdir().unwrap();
        let fake_aligner = dir.path().join("aligner.gguf");
        let mut gguf = b"GGUF".to_vec();
        gguf.extend_from_slice(&3u32.to_le_bytes());
        gguf.resize(64, 0);
        fs::write(&fake_aligner, &gguf).unwrap();

        let pcm_path = dir.path().join("pcm.f32");
        let total_samples = 16_000 * 6;
        audio::write_pcm_f32_file(&pcm_path, &vec![0.1_f32; total_samples]).unwrap();

        let mk_segs = || {
            vec![
                TranscriptSegment {
                    start: 0.2,
                    end: 2.0,
                    speaker: Some("spk_0".to_owned()),
                    text: "First line.".to_owned(),
                    confidence: None,
                    words: vec![],
                },
                TranscriptSegment {
                    start: 2.5,
                    end: 4.5,
                    speaker: Some("spk_1".to_owned()),
                    text: "Second line.".to_owned(),
                    confidence: None,
                    words: vec![],
                },
            ]
        };

        // 1. Missing binary (spawn error) must NOT fail transcription.
        let missing_bin = dir.path().join("does-not-exist-crispasr");
        let mut segs = mk_segs();
        let cancel = AtomicBool::new(false);
        let shutdown = AtomicBool::new(false);
        let (aligned, fallbacks) = align_segments_with_crispasr_with_timeouts(
            &missing_bin,
            &fake_aligner,
            &pcm_path,
            total_samples,
            6.0,
            dir.path(),
            1,
            &mut segs,
            &cancel,
            &shutdown,
            Duration::from_secs(2),
            Duration::from_secs(2),
            Duration::from_secs(5),
        )
        .expect("spawn failure must fall back losslessly");
        assert_eq!(aligned, 0);
        assert_eq!(fallbacks, 2);
        assert_eq!(segs[0].text, "First line.");
        assert_eq!(segs[1].text, "Second line.");

        // 2. Slow/hung aligner timeout must NOT fail transcription and must stop promptly.
        let slow_bin = dir.path().join("slow-aligner.sh");
        fs::write(&slow_bin, "#!/bin/sh\nsleep 10\n").unwrap();
        fs::set_permissions(&slow_bin, fs::Permissions::from_mode(0o755)).unwrap();

        let mut segs2 = mk_segs();
        let t0 = Instant::now();
        let (aligned2, fallbacks2) = align_segments_with_crispasr_with_timeouts(
            &slow_bin,
            &fake_aligner,
            &pcm_path,
            total_samples,
            6.0,
            dir.path(),
            1,
            &mut segs2,
            &cancel,
            &shutdown,
            Duration::from_millis(250),
            Duration::from_millis(250),
            Duration::from_millis(500),
        )
        .expect("aligner timeout must fall back losslessly");
        assert_eq!(aligned2, 0);
        assert_eq!(fallbacks2, 2);
        assert!(t0.elapsed() < Duration::from_secs(2));
        assert_eq!(segs2[0].text, "First line.");

        // 3. Explicit cancellation MUST still propagate EngineError::Cancelled.
        let cancel_yes = AtomicBool::new(true);
        let mut segs3 = mk_segs();
        let err = align_segments_with_crispasr_with_timeouts(
            &slow_bin,
            &fake_aligner,
            &pcm_path,
            total_samples,
            6.0,
            dir.path(),
            1,
            &mut segs3,
            &cancel_yes,
            &shutdown,
            Duration::from_secs(2),
            Duration::from_secs(2),
            Duration::from_secs(5),
        )
        .unwrap_err();
        assert!(matches!(err, EngineError::Cancelled));
    }

    #[cfg(unix)]
    #[test]
    fn multi_window_alignment_applies_exact_offsets_beyond_110s() {
        use std::os::unix::fs::PermissionsExt;

        let dir = tempfile::tempdir().unwrap();
        let fake_bin = dir.path().join("multi-win-align.sh");
        // Each window starts at (seg.start - 0.16); emit relative [0.16, 0.96] -> absolute [seg.start, seg.start + 0.8].
        let script = r#"#!/bin/sh
echo '[{"text":"ok","start":0.16,"end":0.96,"words":[{"word":"ok","start":0.16,"end":0.96}]}]'
exit 0
"#;
        fs::write(&fake_bin, script).unwrap();
        fs::set_permissions(&fake_bin, fs::Permissions::from_mode(0o755)).unwrap();

        let fake_aligner = dir.path().join("aligner.gguf");
        let mut gguf = b"GGUF".to_vec();
        gguf.extend_from_slice(&3u32.to_le_bytes());
        gguf.resize(64, 0);
        fs::write(&fake_aligner, &gguf).unwrap();

        let pcm_path = dir.path().join("long.f32");
        let total_samples = 16_000 * 125;
        audio::write_pcm_f32_file(&pcm_path, &vec![0.05_f32; total_samples]).unwrap();

        let mut segs = vec![
            TranscriptSegment {
                start: 1.0,
                end: 2.0,
                speaker: Some("spk_0".to_owned()),
                text: "First".to_owned(),
                confidence: None,
                words: vec![],
            },
            TranscriptSegment {
                start: 121.0,
                end: 122.0,
                speaker: Some("spk_1".to_owned()),
                text: "Second".to_owned(),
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
            125.0,
            dir.path(),
            1,
            &mut segs,
            &cancel,
            &shutdown,
        )
        .unwrap();
        assert_eq!((aligned, fallbacks), (2, 0));
        assert!((segs[0].words[0].start - 1.0).abs() < 1e-3);
        assert!((segs[0].words[0].end - 1.8).abs() < 1e-3);
        assert!((segs[1].words[0].start - 121.0).abs() < 1e-3);
        assert!((segs[1].words[0].end - 121.8).abs() < 1e-3);
    }

    #[test]
    fn local_http_agent_ignores_http_proxy_env() {
        // Regression for Codex Round 1 P1: localhost traffic to managed crispasr --server must
        // never be routed through HTTP_PROXY / ALL_PROXY.
        let proxy_listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let proxy_addr = proxy_listener.local_addr().unwrap();
        let proxy_hits = Arc::new(AtomicBool::new(false));
        let proxy_hits_bg = Arc::clone(&proxy_hits);
        let proxy_stop = Arc::new(AtomicBool::new(false));
        let proxy_stop_bg = Arc::clone(&proxy_stop);
        proxy_listener.set_nonblocking(true).unwrap();
        let proxy_thread = thread::spawn(move || {
            while !proxy_stop_bg.load(Ordering::Acquire) {
                if let Ok((mut s, _)) = proxy_listener.accept() {
                    proxy_hits_bg.store(true, Ordering::Release);
                    let _ = s.write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nPROXY");
                }
                thread::sleep(Duration::from_millis(5));
            }
        });

        let target_listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let target_addr = target_listener.local_addr().unwrap();
        let target_thread = thread::spawn(move || {
            if let Ok((mut s, _)) = target_listener.accept() {
                let mut req = [0u8; 1024];
                let _ = s.read(&mut req);
                let _ = s.write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\nDIRECT");
            }
        });

        // Build agent with explicit proxy(None) even when proxy env is set.
        // Note: modifying env in tests is unsafe in Rust 2024; instead we verify both
        // Config::proxy() is None AND direct loopback reachability without touching env globally,
        // and test env-proxy isolation in a dedicated subprocess if needed.
        let _ = proxy_addr;
        let agent = build_local_http_agent(Duration::from_secs(2));
        assert!(
            agent.config().proxy().is_none(),
            "build_local_http_agent must explicitly disable proxy"
        );
        let mut resp = agent
            .get(&format!("http://{target_addr}/health"))
            .call()
            .unwrap();
        assert_eq!(resp.status().as_u16(), 200);
        assert_eq!(resp.body_mut().read_to_string().unwrap(), "DIRECT");

        proxy_stop.store(true, Ordering::Release);
        proxy_thread.join().unwrap();
        target_thread.join().unwrap();
        assert!(
            !proxy_hits.load(Ordering::Acquire),
            "mock proxy must never be contacted"
        );
    }

    #[test]
    fn vibevoice_max_new_tokens_bounds_and_scaling() {
        // Non-finite, zero, negative, and short clips clamp to safe floor (256).
        assert_eq!(compute_vibevoice_max_new_tokens(0.0), VIBEVOICE_MIN_MAX_NEW_TOKENS);
        assert_eq!(compute_vibevoice_max_new_tokens(-10.0), VIBEVOICE_MIN_MAX_NEW_TOKENS);
        assert_eq!(compute_vibevoice_max_new_tokens(f64::NAN), VIBEVOICE_MIN_MAX_NEW_TOKENS);
        assert_eq!(compute_vibevoice_max_new_tokens(f64::INFINITY), VIBEVOICE_MIN_MAX_NEW_TOKENS);
        assert_eq!(compute_vibevoice_max_new_tokens(5.0), 256);
        assert_eq!(compute_vibevoice_max_new_tokens(32.0), 256);

        // Normal 10-12m meetings (~6.7 tokens/s with JSON framing) fit comfortably under 8.0 tokens/s.
        assert_eq!(compute_vibevoice_max_new_tokens(60.0), 480);
        assert_eq!(compute_vibevoice_max_new_tokens(600.0), 4800);
        assert_eq!(compute_vibevoice_max_new_tokens(720.0), 5760);

        // Long recordings clamp at primary ceiling (8192) to bound runaway generation.
        assert_eq!(compute_vibevoice_max_new_tokens(1200.0), VIBEVOICE_MAX_NEW_TOKENS_CEILING);
        assert_eq!(compute_vibevoice_max_new_tokens(3600.0), VIBEVOICE_MAX_NEW_TOKENS_CEILING);

        // Stderr token count parser matches CrispASR v0.8.61 output.
        assert_eq!(
            parse_vibevoice_generated_tokens(
                b"vibevoice: prefilling 4500 tokens...\nvibevoice: generated 4801 tokens\n"
            ),
            Some(4801)
        );
        assert_eq!(parse_vibevoice_generated_tokens(b"unrelated log line\n"), None);
    }

    #[cfg(unix)]
    #[test]
    fn run_vibevoice_cli_passes_max_new_tokens_and_24khz_wav_header() {
        use std::os::unix::fs::PermissionsExt;

        let dir = tempfile::tempdir().unwrap();
        let fake_bin = dir.path().join("fake-vv.sh");
        let args_log = dir.path().join("args.log");
        let rate_log = dir.path().join("wav_rate.log");

        let script = format!(
            r#"#!/bin/sh
OUT_PREFIX=""
WAV_FILE=""
echo "$@" > "{args_log}"
while [ $# -gt 0 ]; do
  case "$1" in
    -of) OUT_PREFIX="$2"; shift 2 ;;
    -f) WAV_FILE="$2"; shift 2 ;;
    *) shift ;;
  esac
done
# Read 4-byte little-endian WAV sample rate at byte offset 24 via od
od -An -j24 -N4 -tu4 "$WAV_FILE" | tr -d ' \n' > "{rate_log}"
echo "vibevoice: generated 4040 tokens" >&2
cat > "${{OUT_PREFIX}}.json" <<'EOF'
{{"transcription":[{{"offsets":{{"from":0,"to":2000}},"speaker":"(Speaker 0)","text":"hello 24k"}}]}}
EOF
exit 0
"#,
            args_log = args_log.display(),
            rate_log = rate_log.display(),
        );
        fs::write(&fake_bin, script).unwrap();
        fs::set_permissions(&fake_bin, fs::Permissions::from_mode(0o755)).unwrap();

        let fake_model = dir.path().join("vibevoice-asr-q8_0.gguf");
        fs::write(&fake_model, b"GGUF").unwrap();

        let pcm24 = dir.path().join("pcm24.f32");
        audio::write_pcm_f32_file(&pcm24, &vec![0.1_f32; 24_000 * 2]).unwrap();
        let wav24 = dir.path().join("input.wav");
        write_pcm_f32_range_as_wav(&pcm24, 0, 48_000, audio::VIBEVOICE_SAMPLE_RATE, &wav24)
            .unwrap();

        let cancel = AtomicBool::new(false);
        let shutdown = AtomicBool::new(false);
        let segs = run_vibevoice_cli(
            &fake_bin,
            "vibevoice",
            &fake_model,
            &wav24,
            600.0,
            dir.path(),
            &["CoreAudio".to_owned()],
            0,
            &cancel,
            &shutdown,
        )
        .unwrap();
        assert_eq!(segs.len(), 1);
        assert_eq!(segs[0].text, "hello 24k");

        let recorded_args = fs::read_to_string(&args_log).unwrap();
        assert!(
            recorded_args.contains("-n 4800"),
            "expected `-n 4800` for 600s audio, got: {recorded_args}"
        );
        let recorded_rate = fs::read_to_string(&rate_log).unwrap();
        assert_eq!(
            recorded_rate.trim(),
            "24000",
            "expected 24000 Hz WAV header passed to run_vibevoice_cli, got {recorded_rate:?}"
        );
    }

    #[cfg(unix)]
    #[test]
    fn run_vibevoice_cli_retries_once_on_dense_truncation_and_rejects_persistent_or_repetitive_cap_hit()
    {
        use std::os::unix::fs::PermissionsExt;

        let dir = tempfile::tempdir().unwrap();
        let fake_model = dir.path().join("vibevoice-asr-q8_0.gguf");
        fs::write(&fake_model, b"GGUF").unwrap();
        let pcm24 = dir.path().join("pcm24.f32");
        audio::write_pcm_f32_file(&pcm24, &vec![0.1_f32; 24_000]).unwrap();
        let wav24 = dir.path().join("input.wav");
        write_pcm_f32_range_as_wav(&pcm24, 0, 24_000, audio::VIBEVOICE_SAMPLE_RATE, &wav24)
            .unwrap();

        let cancel = AtomicBool::new(false);
        let shutdown = AtomicBool::new(false);

        // 1. Dense non-repetitive speech hits initial `-n 4800` -> retries once at `-n 7200` and succeeds.
        let retry_ok_bin = dir.path().join("vv-retry-ok.sh");
        let calls_log = dir.path().join("retry_ok_calls.log");
        fs::write(
            &retry_ok_bin,
            format!(
                r#"#!/bin/sh
OUT_PREFIX=""
N_VAL=""
while [ $# -gt 0 ]; do
  case "$1" in
    -of) OUT_PREFIX="$2"; shift 2 ;;
    -n) N_VAL="$2"; shift 2 ;;
    *) shift ;;
  esac
done
echo "$N_VAL" >> "{calls_log}"
if [ "$N_VAL" -le 4800 ]; then
  echo "vibevoice: generated 4801 tokens" >&2
  cat > "${{OUT_PREFIX}}.json" <<'EOF'
{{"transcription":[{{"offsets":{{"from":0,"to":450000}},"speaker":"(Speaker 0)","text":"first part"}},{{"offsets":{{"from":450000,"to":510000}},"speaker":"(Speaker 1)","text":"second part"}}]}}
EOF
else
  echo "vibevoice: generated 5400 tokens" >&2
  cat > "${{OUT_PREFIX}}.json" <<'EOF'
{{"transcription":[{{"offsets":{{"from":0,"to":450000}},"speaker":"(Speaker 0)","text":"first part"}},{{"offsets":{{"from":450000,"to":598000}},"speaker":"(Speaker 1)","text":"complete ending"}}]}}
EOF
fi
exit 0
"#,
                calls_log = calls_log.display(),
            ),
        )
        .unwrap();
        fs::set_permissions(&retry_ok_bin, fs::Permissions::from_mode(0o755)).unwrap();

        let segs = run_vibevoice_cli(
            &retry_ok_bin,
            "vibevoice",
            &fake_model,
            &wav24,
            600.0,
            dir.path(),
            &[],
            0,
            &cancel,
            &shutdown,
        )
        .unwrap();
        assert_eq!(segs.len(), 2);
        assert_eq!(segs[1].text, "complete ending");
        let calls: Vec<String> = fs::read_to_string(&calls_log)
            .unwrap()
            .lines()
            .map(ToOwned::to_owned)
            .collect();
        assert_eq!(calls, vec!["4800", "7200"]);

        // 2. Persistent cap exhaustion even after expanded retry MUST fail closed (never silently truncate).
        let always_cap_bin = dir.path().join("vv-always-cap.sh");
        fs::write(
            &always_cap_bin,
            r#"#!/bin/sh
OUT_PREFIX=""
N_VAL=""
while [ $# -gt 0 ]; do
  case "$1" in
    -of) OUT_PREFIX="$2"; shift 2 ;;
    -n) N_VAL="$2"; shift 2 ;;
    *) shift ;;
  esac
done
echo "vibevoice: generated $((N_VAL + 1)) tokens" >&2
cat > "${OUT_PREFIX}.json" <<'EOF'
{"transcription":[{"offsets":{"from":0,"to":445000},"speaker":"(Speaker 0)","text":"partial only"}]}
EOF
exit 0
"#,
        )
        .unwrap();
        fs::set_permissions(&always_cap_bin, fs::Permissions::from_mode(0o755)).unwrap();

        let err = run_vibevoice_cli(
            &always_cap_bin,
            "vibevoice",
            &fake_model,
            &wav24,
            600.0,
            dir.path(),
            &[],
            0,
            &cancel,
            &shutdown,
        )
        .unwrap_err();
        assert!(
            err.to_string().contains("truncated") && err.to_string().contains("7200"),
            "expected explicit truncation error after retry, got: {err}"
        );

        // 3. Obvious repetition loop at cap fails closed immediately WITHOUT wasting a retry.
        let repeat_bin = dir.path().join("vv-repeat.sh");
        let repeat_calls = dir.path().join("repeat_calls.log");
        fs::write(
            &repeat_bin,
            format!(
                r#"#!/bin/sh
OUT_PREFIX=""
N_VAL=""
while [ $# -gt 0 ]; do
  case "$1" in
    -of) OUT_PREFIX="$2"; shift 2 ;;
    -n) N_VAL="$2"; shift 2 ;;
    *) shift ;;
  esac
done
echo "$N_VAL" >> "{repeat_calls}"
echo "vibevoice: generated $((N_VAL + 1)) tokens" >&2
cat > "${{OUT_PREFIX}}.json" <<'EOF'
{{"transcription":[
  {{"offsets":{{"from":0,"to":1000}},"speaker":"(Speaker 0)","text":"Thank you."}},
  {{"offsets":{{"from":1000,"to":2000}},"speaker":"(Speaker 0)","text":"Thank you."}},
  {{"offsets":{{"from":2000,"to":3000}},"speaker":"(Speaker 0)","text":"Thank you."}},
  {{"offsets":{{"from":3000,"to":4000}},"speaker":"(Speaker 0)","text":"Thank you."}}
]}}
EOF
exit 0
"#,
                repeat_calls = repeat_calls.display(),
            ),
        )
        .unwrap();
        fs::set_permissions(&repeat_bin, fs::Permissions::from_mode(0o755)).unwrap();

        let rep_err = run_vibevoice_cli(
            &repeat_bin,
            "vibevoice",
            &fake_model,
            &wav24,
            10.0,
            dir.path(),
            &[],
            0,
            &cancel,
            &shutdown,
        )
        .unwrap_err();
        assert!(rep_err.to_string().contains("truncated"), "err={rep_err}");
        let rep_calls: Vec<String> = fs::read_to_string(&repeat_calls)
            .unwrap()
            .lines()
            .map(ToOwned::to_owned)
            .collect();
        assert_eq!(
            rep_calls,
            vec!["256"],
            "repetition loop must fail closed without wasting an expanded retry"
        );

        // 4. Four different speakers giving the same short acknowledgement ("同意。") at cap
        // must NOT be mistaken for a repetition loop and must get the single 1.5x recovery retry.
        let ack_bin = dir.path().join("vv-multi-ack.sh");
        let ack_calls = dir.path().join("multi_ack_calls.log");
        fs::write(
            &ack_bin,
            format!(
                r#"#!/bin/sh
OUT_PREFIX=""
N_VAL=""
while [ $# -gt 0 ]; do
  case "$1" in
    -of) OUT_PREFIX="$2"; shift 2 ;;
    -n) N_VAL="$2"; shift 2 ;;
    *) shift ;;
  esac
done
echo "$N_VAL" >> "{ack_calls}"
if [ "$N_VAL" -le 4800 ]; then
  echo "vibevoice: generated 4801 tokens" >&2
  cat > "${{OUT_PREFIX}}.json" <<'EOF'
{{"transcription":[
  {{"offsets":{{"from":500000,"to":502000}},"speaker":"(Speaker 0)","text":"同意。"}},
  {{"offsets":{{"from":502000,"to":504000}},"speaker":"(Speaker 1)","text":"同意。"}},
  {{"offsets":{{"from":504000,"to":506000}},"speaker":"(Speaker 2)","text":"同意。"}},
  {{"offsets":{{"from":506000,"to":508000}},"speaker":"(Speaker 3)","text":"同意。"}}
]}}
EOF
else
  echo "vibevoice: generated 5100 tokens" >&2
  cat > "${{OUT_PREFIX}}.json" <<'EOF'
{{"transcription":[
  {{"offsets":{{"from":500000,"to":502000}},"speaker":"(Speaker 0)","text":"同意。"}},
  {{"offsets":{{"from":502000,"to":504000}},"speaker":"(Speaker 1)","text":"同意。"}},
  {{"offsets":{{"from":504000,"to":506000}},"speaker":"(Speaker 2)","text":"同意。"}},
  {{"offsets":{{"from":506000,"to":508000}},"speaker":"(Speaker 3)","text":"同意。"}},
  {{"offsets":{{"from":508000,"to":595000}},"speaker":"(Speaker 0)","text":"那我们按这个方案推进。"}}
]}}
EOF
fi
exit 0
"#,
                ack_calls = ack_calls.display(),
            ),
        )
        .unwrap();
        fs::set_permissions(&ack_bin, fs::Permissions::from_mode(0o755)).unwrap();

        let ack_segs = run_vibevoice_cli(
            &ack_bin,
            "vibevoice",
            &fake_model,
            &wav24,
            600.0,
            dir.path(),
            &[],
            0,
            &cancel,
            &shutdown,
        )
        .unwrap();
        assert_eq!(ack_segs.len(), 5);
        assert_eq!(ack_segs[4].text, "那我们按这个方案推进。");
        let ack_call_list: Vec<String> = fs::read_to_string(&ack_calls)
            .unwrap()
            .lines()
            .map(ToOwned::to_owned)
            .collect();
        assert_eq!(
            ack_call_list,
            vec!["4800", "7200"],
            "distinct-speaker short acknowledgements must receive the single 1.5x recovery retry"
        );
    }
}
