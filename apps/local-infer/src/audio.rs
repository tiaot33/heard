use std::fs::{File, OpenOptions};
use std::future::Future;
use std::io::{BufReader, BufWriter, Read, Write};
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::Duration;

use thiserror::Error;
use tokio::io::{AsyncReadExt, AsyncWriteExt};

pub const TARGET_SAMPLE_RATE: u32 = 16_000;
pub const VIBEVOICE_SAMPLE_RATE: u32 = 24_000;
pub const SILENCE_PEAK_THRESHOLD: f32 = 1e-6;
pub const MAX_AUDIO_DURATION_SEC: usize = 3600 * 6; // 6 hours ceiling
pub const MAX_AUDIO_SAMPLES: usize = TARGET_SAMPLE_RATE as usize * MAX_AUDIO_DURATION_SEC; // 6 hours @ 16 kHz
pub const MAX_AUDIO_SAMPLES_24K: usize = VIBEVOICE_SAMPLE_RATE as usize * MAX_AUDIO_DURATION_SEC; // 6 hours @ 24 kHz
const MAX_FFMPEG_STDERR_BYTES: usize = 16 * 1024;

pub const fn max_audio_samples_for_rate(sample_rate: u32) -> usize {
    (sample_rate as usize).saturating_mul(MAX_AUDIO_DURATION_SEC)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum MediaFormat {
    Wav,
    Ogg,
    Opus,
    Webm,
    M4a,
    Mp3,
    Flac,
}

impl MediaFormat {
    pub fn extension(self) -> &'static str {
        match self {
            Self::Wav => "wav",
            Self::Ogg => "ogg",
            Self::Opus => "opus",
            Self::Webm => "webm",
            Self::M4a => "m4a",
            Self::Mp3 => "mp3",
            Self::Flac => "flac",
        }
    }

    pub fn from_extension(ext: &str) -> Option<Self> {
        match ext
            .trim()
            .trim_start_matches('.')
            .to_ascii_lowercase()
            .as_str()
        {
            "wav" => Some(Self::Wav),
            "ogg" => Some(Self::Ogg),
            "opus" => Some(Self::Opus),
            "webm" => Some(Self::Webm),
            "m4a" => Some(Self::M4a),
            "mp3" => Some(Self::Mp3),
            "flac" => Some(Self::Flac),
            _ => None,
        }
    }

    pub fn from_mime(mime: &str) -> Option<Self> {
        match mime {
            "audio/wav" | "audio/x-wav" | "audio/wave" | "audio/vnd.wave" => Some(Self::Wav),
            "audio/ogg" | "application/ogg" => Some(Self::Ogg),
            "audio/opus" | "audio/x-opus+ogg" => Some(Self::Opus),
            "audio/webm" => Some(Self::Webm),
            "audio/mp4" | "audio/x-m4a" | "audio/m4a" => Some(Self::M4a),
            "audio/mpeg" | "audio/mp3" | "audio/x-mp3" | "audio/mpeg3" => Some(Self::Mp3),
            "audio/flac" | "audio/x-flac" => Some(Self::Flac),
            _ => None,
        }
    }
}

#[derive(Debug, Error)]
pub enum AudioError {
    #[error("unsupported media type: {0}")]
    UnsupportedMediaType(String),
    #[error("invalid or corrupt audio: {0}")]
    InvalidAudio(String),
    #[error("decoded audio exceeds limit: {0}")]
    PayloadTooLarge(String),
    #[error("audio decode timed out: {0}")]
    DecodeTimeout(String),
    #[error("audio decode cancelled")]
    Cancelled,
    #[error("external audio decoder unavailable: {0}")]
    DecoderUnavailable(String),
    #[error("audio storage I/O error: {0}")]
    StorageIo(String),
}

#[derive(Debug, Clone)]
pub struct DecodedAudio {
    pub samples: Vec<f32>,
    pub duration_sec: f64,
    pub peak: f32,
    pub is_silent: bool,
}

/// Validates both file extension and MIME type.
///
/// Go's `multipart.Writer.CreateFormFile` sends `application/octet-stream`, so generic
/// `application/octet-stream` (or missing `Content-Type`) is permitted when the filename
/// carries a supported audio extension. Explicit non-supported MIME types (e.g. `text/plain`,
/// `video/mp4`) or unsupported extensions always fail with `UnsupportedMediaType` (HTTP 415).
pub fn validate_media_type(
    filename: Option<&str>,
    content_type: Option<&str>,
) -> Result<MediaFormat, AudioError> {
    let ext_raw = filename
        .and_then(|name| Path::new(name).extension())
        .and_then(|e| e.to_str())
        .map(|s| s.trim().to_ascii_lowercase())
        .filter(|s| !s.is_empty());

    let ext_fmt = match ext_raw.as_deref() {
        Some(ext) => Some(MediaFormat::from_extension(ext).ok_or_else(|| {
            AudioError::UnsupportedMediaType(format!(
                "unsupported file extension .{ext}; supported: wav, ogg, opus, webm, m4a, mp3, flac"
            ))
        })?),
        None => None,
    };

    let mime_base = content_type
        .map(|ct| {
            ct.split(';')
                .next()
                .unwrap_or("")
                .trim()
                .to_ascii_lowercase()
        })
        .filter(|ct| !ct.is_empty());

    let mime_fmt = match mime_base.as_deref() {
        None | Some("application/octet-stream") => None,
        Some(mime) => Some(MediaFormat::from_mime(mime).ok_or_else(|| {
            AudioError::UnsupportedMediaType(format!(
                "unsupported Content-Type {mime:?}; supported audio types: wav, ogg, opus, webm, m4a, mp3, flac"
            ))
        })?),
    };

    match (ext_fmt, mime_fmt) {
        (Some(ef), Some(mf)) => {
            if formats_compatible(ef, mf) {
                Ok(ef)
            } else {
                Err(AudioError::UnsupportedMediaType(format!(
                    "file extension .{} conflicts with Content-Type {}",
                    ef.extension(),
                    mime_base.unwrap_or_default()
                )))
            }
        }
        (Some(ef), None) => Ok(ef),
        (None, Some(mf)) => Ok(mf),
        (None, None) => Err(AudioError::UnsupportedMediaType(
            "missing supported audio file extension or Content-Type".to_owned(),
        )),
    }
}

fn formats_compatible(a: MediaFormat, b: MediaFormat) -> bool {
    if a == b {
        return true;
    }
    matches!(
        (a, b),
        (MediaFormat::Ogg, MediaFormat::Opus)
            | (MediaFormat::Opus, MediaFormat::Ogg)
            | (MediaFormat::Webm, MediaFormat::Opus)
            | (MediaFormat::Opus, MediaFormat::Webm)
    )
}

pub fn decode_audio_16k_mono(
    path: &Path,
    format: MediaFormat,
    ffmpeg_bin: &str,
) -> Result<DecodedAudio, AudioError> {
    let meta = std::fs::metadata(path)
        .map_err(|e| AudioError::StorageIo(format!("cannot stat audio file: {e}")))?;
    if meta.len() == 0 {
        return Err(AudioError::InvalidAudio(
            "audio file is empty (0 bytes)".to_owned(),
        ));
    }

    let raw_samples = if format == MediaFormat::Wav {
        match try_decode_native_wav_16k_pcm16(path)? {
            NativeWavOutcome::Decoded(samples) => samples,
            NativeWavOutcome::NeedsFfmpeg => decode_via_ffmpeg(path, ffmpeg_bin)?,
        }
    } else {
        decode_via_ffmpeg(path, ffmpeg_bin)?
    };

    finalize_pcm_samples(raw_samples)
}

/// Async cancellable decoder used by the HTTP server: holds the child `ffmpeg` process under
/// `kill_on_drop(true)` and explicitly kills + reaps `ffmpeg` on client disconnect, server
/// shutdown, sample budget overflow (`> 6h` -> `413`), or decode timeout.
pub async fn decode_audio_16k_mono_async(
    path: &Path,
    format: MediaFormat,
    ffmpeg_bin: &str,
    cancel: &AtomicBool,
    decode_timeout: Duration,
) -> Result<DecodedAudio, AudioError> {
    if cancel.load(Ordering::Acquire) {
        return Err(AudioError::Cancelled);
    }
    let meta = tokio::fs::metadata(path)
        .await
        .map_err(|e| AudioError::StorageIo(format!("cannot stat temporary audio file: {e}")))?;
    if meta.len() == 0 {
        return Err(AudioError::InvalidAudio(
            "audio file is empty (0 bytes)".to_owned(),
        ));
    }

    if format == MediaFormat::Wav {
        let wav_path = path.to_path_buf();
        let native_res =
            tokio::task::spawn_blocking(move || try_decode_native_wav_16k_pcm16(&wav_path))
                .await
                .map_err(|e| AudioError::StorageIo(format!("WAV decode worker panicked: {e}")))??;
        if cancel.load(Ordering::Acquire) {
            return Err(AudioError::Cancelled);
        }
        if let NativeWavOutcome::Decoded(samples) = native_res {
            return finalize_pcm_samples(samples);
        }
    }

    let raw_samples = decode_via_ffmpeg_async(path, ffmpeg_bin, cancel, decode_timeout).await?;
    if cancel.load(Ordering::Acquire) {
        return Err(AudioError::Cancelled);
    }
    finalize_pcm_samples(raw_samples)
}

pub fn finalize_pcm_samples(mut samples: Vec<f32>) -> Result<DecodedAudio, AudioError> {
    if samples.is_empty() {
        return Err(AudioError::InvalidAudio(
            "decoded audio contains 0 PCM samples".to_owned(),
        ));
    }
    if samples.len() > MAX_AUDIO_SAMPLES {
        return Err(AudioError::PayloadTooLarge(format!(
            "decoded audio exceeds 6-hour maximum ({MAX_AUDIO_SAMPLES} samples @ 16 kHz)"
        )));
    }

    let duration_sec = samples.len() as f64 / f64::from(TARGET_SAMPLE_RATE);
    let mut peak = 0.0_f32;
    let mut all_finite = true;

    for s in &mut samples {
        if !s.is_finite() {
            all_finite = false;
            break;
        }
        let abs = s.abs();
        if abs > peak {
            peak = abs;
        }
        *s = (*s).clamp(-1.0, 1.0);
    }

    let is_silent = !all_finite || !peak.is_finite() || peak < SILENCE_PEAK_THRESHOLD;
    if !all_finite {
        // Ensure internal buffer never holds NaN/Inf.
        samples.fill(0.0);
        peak = f32::NAN;
    }

    Ok(DecodedAudio {
        samples,
        duration_sec,
        peak,
        is_silent,
    })
}

enum NativeWavOutcome {
    Decoded(Vec<f32>),
    NeedsFfmpeg,
}

const KSDATAFORMAT_SUBTYPE_PCM_TAIL: [u8; 14] = [
    0x00, 0x00, 0x00, 0x00, 0x10, 0x00, 0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71,
];

fn try_decode_native_wav_16k_pcm16(path: &Path) -> Result<NativeWavOutcome, AudioError> {
    let file = File::open(path)
        .map_err(|e| AudioError::InvalidAudio(format!("failed to open WAV: {e}")))?;
    let file_len = file
        .metadata()
        .map_err(|e| AudioError::InvalidAudio(format!("failed to stat WAV: {e}")))?
        .len();
    if file_len < 44 {
        return Err(AudioError::InvalidAudio(
            "WAV file shorter than minimum 44-byte RIFF header".to_owned(),
        ));
    }

    let mut r = BufReader::new(file);
    let mut header = [0u8; 12];
    r.read_exact(&mut header)
        .map_err(|e| AudioError::InvalidAudio(format!("truncated RIFF header: {e}")))?;

    if &header[0..4] != b"RIFF" || &header[8..12] != b"WAVE" {
        return Err(AudioError::InvalidAudio(
            "invalid WAV header: missing RIFF/WAVE signature".to_owned(),
        ));
    }

    let mut fmt_info: Option<(u16, u16, u32, u16)> = None;
    let mut bytes_consumed: u64 = 12;

    loop {
        let mut chunk_hdr = [0u8; 8];
        match read_full_or_eof(&mut r, &mut chunk_hdr)? {
            0 => break,
            n if n < 8 => {
                return Err(AudioError::InvalidAudio(
                    "truncated RIFF chunk header".to_owned(),
                ));
            }
            _ => {}
        }
        bytes_consumed = bytes_consumed.saturating_add(8);

        let chunk_id = &chunk_hdr[0..4];
        let chunk_size =
            u32::from_le_bytes([chunk_hdr[4], chunk_hdr[5], chunk_hdr[6], chunk_hdr[7]]) as usize;

        if chunk_id == b"fmt " {
            if !(16..=4096).contains(&chunk_size) {
                return Err(AudioError::InvalidAudio(format!(
                    "invalid WAV fmt chunk size: {chunk_size}"
                )));
            }
            let mut fmt_buf = vec![0u8; chunk_size];
            r.read_exact(&mut fmt_buf)
                .map_err(|e| AudioError::InvalidAudio(format!("truncated WAV fmt chunk: {e}")))?;
            bytes_consumed = bytes_consumed.saturating_add(chunk_size as u64);
            if chunk_size % 2 == 1 {
                skip_bytes(&mut r, 1)?;
                bytes_consumed = bytes_consumed.saturating_add(1);
            }

            let mut format_tag = u16::from_le_bytes([fmt_buf[0], fmt_buf[1]]);
            let channels = u16::from_le_bytes([fmt_buf[2], fmt_buf[3]]);
            let sample_rate = u32::from_le_bytes([fmt_buf[4], fmt_buf[5], fmt_buf[6], fmt_buf[7]]);
            let bits_per_sample = u16::from_le_bytes([fmt_buf[14], fmt_buf[15]]);

            if channels == 0 || sample_rate == 0 {
                return Err(AudioError::InvalidAudio(
                    "WAV fmt has zero channels or zero sample rate".to_owned(),
                ));
            }

            if format_tag == 0xFFFE && chunk_size >= 40 {
                let sub_tag = u16::from_le_bytes([fmt_buf[24], fmt_buf[25]]);
                if fmt_buf[26..40] == KSDATAFORMAT_SUBTYPE_PCM_TAIL {
                    format_tag = sub_tag;
                }
            }

            fmt_info = Some((format_tag, channels, sample_rate, bits_per_sample));
        } else if chunk_id == b"data" {
            let Some((format_tag, channels, sample_rate, bits_per_sample)) = fmt_info else {
                return Err(AudioError::InvalidAudio(
                    "WAV data chunk encountered before fmt chunk".to_owned(),
                ));
            };

            // Fast native pure-Rust path: 16 kHz 16-bit PCM mono or stereo.
            if format_tag != 1
                || sample_rate != TARGET_SAMPLE_RATE
                || bits_per_sample != 16
                || (channels != 1 && channels != 2)
            {
                return Ok(NativeWavOutcome::NeedsFfmpeg);
            }

            let bytes_per_frame = usize::from(channels) * 2;
            if chunk_size < bytes_per_frame {
                return Err(AudioError::InvalidAudio(
                    "WAV data chunk contains zero frames".to_owned(),
                ));
            }

            // Compute actual remaining bytes from the real `data` payload offset (not a fixed 44B
            // offset, since piped WAVs often carry `LIST`/`INFO`/`JUNK` chunks before `data`).
            let remaining_bytes =
                usize::try_from(file_len.saturating_sub(bytes_consumed)).unwrap_or(usize::MAX);
            if chunk_size > remaining_bytes && chunk_size != 0xFFFF_FFFF {
                return Err(AudioError::InvalidAudio(
                    "WAV data chunk size exceeds file length".to_owned(),
                ));
            }
            let to_read = if chunk_size == 0xFFFF_FFFF {
                remaining_bytes - (remaining_bytes % bytes_per_frame)
            } else {
                chunk_size - (chunk_size % bytes_per_frame)
            };
            if to_read == 0 {
                return Err(AudioError::InvalidAudio(
                    "WAV data chunk contains zero complete frames".to_owned(),
                ));
            }

            let n_frames = to_read / bytes_per_frame;
            if n_frames > MAX_AUDIO_SAMPLES {
                return Err(AudioError::PayloadTooLarge(format!(
                    "WAV duration exceeds 6-hour maximum ({n_frames} > {MAX_AUDIO_SAMPLES} samples)"
                )));
            }
            let mut raw = vec![0u8; to_read];
            r.read_exact(&mut raw)
                .map_err(|e| AudioError::InvalidAudio(format!("truncated WAV PCM data: {e}")))?;

            let mut out = Vec::with_capacity(n_frames);
            const SCALE: f32 = 1.0 / 32768.0;
            if channels == 1 {
                for &chunk in raw.as_chunks::<2>().0 {
                    let s = i16::from_le_bytes(chunk);
                    out.push(f32::from(s) * SCALE);
                }
            } else {
                for &frame in raw.as_chunks::<4>().0 {
                    let left = i16::from_le_bytes([frame[0], frame[1]]);
                    let right = i16::from_le_bytes([frame[2], frame[3]]);
                    out.push((f32::from(left) + f32::from(right)) * (0.5 * SCALE));
                }
            }
            return Ok(NativeWavOutcome::Decoded(out));
        } else {
            let skip = (chunk_size as u64).saturating_add((chunk_size % 2) as u64);
            skip_bytes(&mut r, skip)?;
            bytes_consumed = bytes_consumed.saturating_add(skip);
        }
    }

    Err(AudioError::InvalidAudio(
        "WAV file missing fmt or data chunk".to_owned(),
    ))
}

fn read_full_or_eof<R: Read>(r: &mut R, buf: &mut [u8]) -> Result<usize, AudioError> {
    let mut total = 0;
    while total < buf.len() {
        match r.read(&mut buf[total..]) {
            Ok(0) => break,
            Ok(n) => total += n,
            Err(e) if e.kind() == std::io::ErrorKind::Interrupted => continue,
            Err(e) => {
                return Err(AudioError::InvalidAudio(format!("WAV read error: {e}")));
            }
        }
    }
    Ok(total)
}

fn skip_bytes<R: Read>(r: &mut R, count: u64) -> Result<(), AudioError> {
    let copied = std::io::copy(&mut r.take(count), &mut std::io::sink())
        .map_err(|e| AudioError::InvalidAudio(format!("WAV skip error: {e}")))?;
    if copied < count {
        return Err(AudioError::InvalidAudio(
            "unexpected EOF while skipping WAV chunk".to_owned(),
        ));
    }
    Ok(())
}

fn decode_via_ffmpeg(path: &Path, ffmpeg_bin: &str) -> Result<Vec<f32>, AudioError> {
    let output = Command::new(ffmpeg_bin)
        .arg("-nostdin")
        .arg("-hide_banner")
        .arg("-loglevel")
        .arg("error")
        .arg("-i")
        .arg(path)
        .arg("-vn")
        .arg("-sn")
        .arg("-dn")
        .arg("-ac")
        .arg("1")
        .arg("-ar")
        .arg("16000")
        .arg("-f")
        .arg("f32le")
        .arg("-acodec")
        .arg("pcm_f32le")
        .arg("pipe:1")
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .output()
        .map_err(|e| {
            if e.kind() == std::io::ErrorKind::NotFound {
                AudioError::DecoderUnavailable(format!(
                    "ffmpeg binary {:?} not found; required for compressed or non-16kHz audio",
                    ffmpeg_bin
                ))
            } else {
                AudioError::DecoderUnavailable(format!("failed to invoke ffmpeg: {e}"))
            }
        })?;

    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr);
        let first_line = stderr
            .lines()
            .next()
            .unwrap_or("ffmpeg decode failed")
            .trim();
        return Err(AudioError::InvalidAudio(format!(
            "audio decode failed: {first_line}"
        )));
    }

    if output.stdout.len() < 4 || output.stdout.len() % 4 != 0 {
        return Err(AudioError::InvalidAudio(
            "decoded PCM stream is empty or misaligned".to_owned(),
        ));
    }
    let sample_count = output.stdout.len() / 4;
    if sample_count > MAX_AUDIO_SAMPLES {
        return Err(AudioError::PayloadTooLarge(format!(
            "decoded audio exceeds 6-hour maximum ({sample_count} > {MAX_AUDIO_SAMPLES} samples)"
        )));
    }

    let mut samples = Vec::with_capacity(sample_count);
    for &b in output.stdout.as_chunks::<4>().0 {
        samples.push(f32::from_le_bytes(b));
    }
    Ok(samples)
}

async fn decode_via_ffmpeg_async(
    path: &Path,
    ffmpeg_bin: &str,
    cancel: &AtomicBool,
    decode_timeout: Duration,
) -> Result<Vec<f32>, AudioError> {
    let mut child = tokio::process::Command::new(ffmpeg_bin)
        .arg("-nostdin")
        .arg("-hide_banner")
        .arg("-loglevel")
        .arg("error")
        .arg("-i")
        .arg(path)
        .arg("-vn")
        .arg("-sn")
        .arg("-dn")
        .arg("-ac")
        .arg("1")
        .arg("-ar")
        .arg("16000")
        .arg("-f")
        .arg("f32le")
        .arg("-acodec")
        .arg("pcm_f32le")
        .arg("pipe:1")
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true)
        .spawn()
        .map_err(|e| {
            if e.kind() == std::io::ErrorKind::NotFound {
                AudioError::DecoderUnavailable(format!(
                    "ffmpeg binary {:?} not found; required for compressed or non-16kHz audio",
                    ffmpeg_bin
                ))
            } else {
                AudioError::DecoderUnavailable(format!("failed to invoke ffmpeg: {e}"))
            }
        })?;

    let mut stdout = child
        .stdout
        .take()
        .ok_or_else(|| AudioError::DecoderUnavailable("ffmpeg stdout pipe missing".to_owned()))?;
    let mut stderr = child
        .stderr
        .take()
        .ok_or_else(|| AudioError::DecoderUnavailable("ffmpeg stderr pipe missing".to_owned()))?;

    let stderr_task = tokio::spawn(async move {
        let mut buf = Vec::with_capacity(1024);
        let mut chunk = [0u8; 1024];
        while buf.len() < MAX_FFMPEG_STDERR_BYTES {
            match stderr.read(&mut chunk).await {
                Ok(0) | Err(_) => break,
                Ok(n) => {
                    let take = n.min(MAX_FFMPEG_STDERR_BYTES - buf.len());
                    buf.extend_from_slice(&chunk[..take]);
                }
            }
        }
        // Drain any remaining stderr silently so ffmpeg never blocks on a full stderr pipe.
        while let Ok(n) = stderr.read(&mut chunk).await {
            if n == 0 {
                break;
            }
        }
        buf
    });

    let stderr_abort = stderr_task.abort_handle();

    let stream_fut = async {
        let mut samples: Vec<f32> = Vec::new();
        let mut carry = [0u8; 4];
        let mut carry_len = 0usize;
        let mut buf = vec![0u8; 64 * 1024];

        loop {
            if cancel.load(Ordering::Acquire) {
                return Err(AudioError::Cancelled);
            }
            let read_res = tokio::select! {
                biased;
                _ = wait_until_cancelled(cancel) => return Err(AudioError::Cancelled),
                r = stdout.read(&mut buf) => r,
            };
            let n = read_res.map_err(|e| {
                AudioError::DecoderUnavailable(format!("failed reading ffmpeg PCM stream: {e}"))
            })?;
            if n == 0 {
                break;
            }

            let mut slice = &buf[..n];
            if carry_len > 0 {
                let need = 4 - carry_len;
                if slice.len() < need {
                    carry[carry_len..carry_len + slice.len()].copy_from_slice(slice);
                    carry_len += slice.len();
                    continue;
                }
                carry[carry_len..4].copy_from_slice(&slice[..need]);
                samples.push(f32::from_le_bytes(carry));
                carry_len = 0;
                slice = &slice[need..];
            }

            let (chunks, rem) = slice.as_chunks::<4>();
            if samples.len().saturating_add(chunks.len()) > MAX_AUDIO_SAMPLES {
                return Err(AudioError::PayloadTooLarge(format!(
                    "decoded audio exceeds 6-hour maximum ({MAX_AUDIO_SAMPLES} samples @ 16 kHz)"
                )));
            }
            samples.reserve(chunks.len());
            for &b in chunks {
                samples.push(f32::from_le_bytes(b));
            }
            if !rem.is_empty() {
                carry[..rem.len()].copy_from_slice(rem);
                carry_len = rem.len();
            }
        }

        if carry_len != 0 {
            return Err(AudioError::InvalidAudio(
                "decoded PCM stream is misaligned".to_owned(),
            ));
        }

        let status = tokio::select! {
            biased;
            _ = wait_until_cancelled(cancel) => return Err(AudioError::Cancelled),
            st = child.wait() => st.map_err(|e| AudioError::DecoderUnavailable(format!("ffmpeg wait failed: {e}")))?,
        };

        let stderr_bytes = stderr_task.await.unwrap_or_default();
        if !status.success() {
            let stderr_str = String::from_utf8_lossy(&stderr_bytes);
            let first_line = stderr_str
                .lines()
                .next()
                .unwrap_or("ffmpeg decode failed")
                .trim();
            return Err(AudioError::InvalidAudio(format!(
                "audio decode failed: {first_line}"
            )));
        }
        if samples.is_empty() {
            return Err(AudioError::InvalidAudio(
                "decoded PCM stream is empty".to_owned(),
            ));
        }
        Ok(samples)
    };

    match tokio::time::timeout(decode_timeout, stream_fut).await {
        Ok(Ok(samples)) => Ok(samples),
        Ok(Err(err)) => {
            // Explicitly kill & reap ffmpeg BEFORE returning so permit/tempdir never release early!
            let _ = child.kill().await;
            stderr_abort.abort();
            Err(err)
        }
        Err(_) => {
            let _ = child.kill().await;
            stderr_abort.abort();
            Err(AudioError::DecodeTimeout(format!(
                "ffmpeg decode exceeded {}s timeout",
                decode_timeout.as_secs()
            )))
        }
    }
}

async fn wait_until_cancelled(cancel: &AtomicBool) {
    loop {
        if cancel.load(Ordering::Acquire) {
            return;
        }
        tokio::time::sleep(Duration::from_millis(15)).await;
    }
}

/// Metadata for a decoded mono f32le PCM file stored privately on disk.
#[derive(Debug, Clone)]
pub struct DecodedPcmFile {
    pub path: PathBuf,
    pub sample_rate: u32,
    pub sample_count: usize,
    pub duration_sec: f64,
    pub peak: f32,
    pub is_silent: bool,
}

fn open_private_file_create(path: &Path, create_new: bool) -> std::io::Result<File> {
    let mut opts = OpenOptions::new();
    opts.write(true);
    if create_new {
        opts.create_new(true);
    } else {
        opts.create(true).truncate(true);
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        opts.mode(0o600);
    }
    opts.open(path)
}

async fn open_private_tokio_file(path: &Path) -> std::io::Result<tokio::fs::File> {
    let mut opts = tokio::fs::OpenOptions::new();
    opts.write(true).create(true).truncate(true);
    #[cfg(unix)]
    {
        opts.mode(0o600);
    }
    opts.open(path).await
}

struct FileCleanupGuard {
    path: PathBuf,
    armed: bool,
}

impl FileCleanupGuard {
    fn new(path: PathBuf) -> Self {
        Self { path, armed: true }
    }
    fn disarm(&mut self) {
        self.armed = false;
    }
}

impl Drop for FileCleanupGuard {
    fn drop(&mut self) {
        if self.armed {
            let _ = std::fs::remove_file(&self.path);
        }
    }
}

pub fn write_pcm_f32_file(path: &Path, samples: &[f32]) -> std::io::Result<()> {
    let f = open_private_file_create(path, false)?;
    let mut w = BufWriter::with_capacity(128 * 1024, f);
    for &s in samples {
        w.write_all(&s.to_le_bytes())?;
    }
    w.flush()
}

/// Atomically creates a new private (`0600` on Unix) PCM file with `create_new(true)` and
/// automatically unlinks it on any write/flush error (e.g. disk full).
pub fn write_pcm_f32_file_atomic(path: &Path, samples: &[f32]) -> std::io::Result<()> {
    let f = open_private_file_create(path, true)?;
    let mut guard = FileCleanupGuard::new(path.to_path_buf());
    let mut w = BufWriter::with_capacity(128 * 1024, f);
    for &s in samples {
        w.write_all(&s.to_le_bytes())?;
    }
    w.flush()?;
    guard.disarm();
    Ok(())
}

pub fn read_pcm_f32_file(path: &Path, expected_samples: Option<usize>) -> std::io::Result<Vec<f32>> {
    read_pcm_f32_file_bounded(path, expected_samples, MAX_AUDIO_SAMPLES)
}

/// Reads a bounded sub-slice `[start_sample..end_sample]` from a raw little-endian `f32` PCM file.
pub fn read_pcm_f32_range(
    path: &Path,
    start_sample: usize,
    end_sample: usize,
) -> std::io::Result<Vec<f32>> {
    use std::io::{Seek, SeekFrom};
    if end_sample <= start_sample {
        return Ok(Vec::new());
    }
    let count = end_sample - start_sample;
    if count > MAX_AUDIO_SAMPLES_24K {
        return Err(std::io::Error::new(
            std::io::ErrorKind::InvalidData,
            format!("PCM slice count {count} exceeds maximum {MAX_AUDIO_SAMPLES_24K}"),
        ));
    }
    let mut f = File::open(path)?;
    f.seek(SeekFrom::Start((start_sample as u64).saturating_mul(4)))?;
    let mut out = vec![0.0_f32; count];
    let mut r = BufReader::with_capacity(64 * 1024, f);
    let mut buf = [0u8; 64 * 1024];
    let mut offset = 0usize;
    while offset < count {
        let need_bytes = ((count - offset) * 4).min(buf.len());
        let read_bytes = need_bytes - (need_bytes % 4);
        r.read_exact(&mut buf[..read_bytes])?;
        for &chunk in buf[..read_bytes].as_chunks::<4>().0 {
            out[offset] = f32::from_le_bytes(chunk);
            offset += 1;
        }
    }
    Ok(out)
}

pub fn read_pcm_f32_file_bounded(
    path: &Path,
    expected_samples: Option<usize>,
    max_samples: usize,
) -> std::io::Result<Vec<f32>> {
    let f = File::open(path)?;
    let byte_len = f.metadata()?.len();
    if !byte_len.is_multiple_of(4) {
        return Err(std::io::Error::new(
            std::io::ErrorKind::InvalidData,
            format!(
                "PCM file {} byte length {byte_len} is not a multiple of 4",
                path.display()
            ),
        ));
    }
    let sample_count = usize::try_from(byte_len / 4).map_err(|_| {
        std::io::Error::new(std::io::ErrorKind::InvalidData, "PCM file exceeds usize")
    })?;
    if let Some(exp) = expected_samples
        && sample_count != exp
    {
        return Err(std::io::Error::new(
            std::io::ErrorKind::InvalidData,
            format!(
                "PCM file {} sample count mismatch: got {sample_count}, expected {exp}",
                path.display()
            ),
        ));
    }
    if sample_count > max_samples {
        return Err(std::io::Error::new(
            std::io::ErrorKind::InvalidData,
            format!("PCM file sample count {sample_count} exceeds maximum {max_samples}"),
        ));
    }
    let mut out = vec![0.0_f32; sample_count];
    if sample_count > 0 {
        let mut r = BufReader::with_capacity(128 * 1024, f);
        let mut buf = [0u8; 64 * 1024];
        let mut offset = 0usize;
        while offset < sample_count {
            let need_bytes = ((sample_count - offset) * 4).min(buf.len());
            let read_bytes = need_bytes - (need_bytes % 4);
            r.read_exact(&mut buf[..read_bytes])?;
            for &chunk in buf[..read_bytes].as_chunks::<4>().0 {
                out[offset] = f32::from_le_bytes(chunk);
                offset += 1;
            }
        }
    }
    Ok(out)
}

/// Streams audio decoding directly into a private raw little-endian `f32` PCM file on disk at
/// `target_sample_rate` Hz (e.g. 24 kHz native for VibeVoice, 16 kHz for 16 kHz backends) so the
/// HTTP parent process holds only ~64 KiB of RAM instead of allocating a full `Vec<f32>`.
#[allow(clippy::too_many_arguments)]
pub async fn decode_audio_mono_to_file_async(
    src_path: &Path,
    format: MediaFormat,
    dest_pcm_path: &Path,
    target_sample_rate: u32,
    ffmpeg_bin: &str,
    cancel: &Arc<AtomicBool>,
    decode_timeout: Duration,
) -> Result<DecodedPcmFile, AudioError> {
    decode_audio_mono_to_file_bounded_async(
        src_path,
        format,
        dest_pcm_path,
        target_sample_rate,
        ffmpeg_bin,
        max_audio_samples_for_rate(target_sample_rate),
        cancel,
        decode_timeout,
    )
    .await
}

/// Streams audio decoding directly into a private raw little-endian `f32` PCM file on disk so
/// the HTTP parent process holds only ~64 KiB of RAM instead of allocating a full `Vec<f32>`.
pub async fn decode_audio_16k_mono_to_file_async(
    src_path: &Path,
    format: MediaFormat,
    dest_pcm_path: &Path,
    ffmpeg_bin: &str,
    cancel: &Arc<AtomicBool>,
    decode_timeout: Duration,
) -> Result<DecodedPcmFile, AudioError> {
    decode_audio_mono_to_file_bounded_async(
        src_path,
        format,
        dest_pcm_path,
        TARGET_SAMPLE_RATE,
        ffmpeg_bin,
        MAX_AUDIO_SAMPLES,
        cancel,
        decode_timeout,
    )
    .await
}

/// Bounded variant of `decode_audio_16k_mono_to_file_async` enforcing a caller-specified maximum
/// decoded sample cap (`max_samples`) inside both native WAV and `ffmpeg` streaming decoders.
#[allow(clippy::too_many_arguments)]
pub async fn decode_audio_16k_mono_to_file_bounded_async(
    src_path: &Path,
    format: MediaFormat,
    dest_pcm_path: &Path,
    ffmpeg_bin: &str,
    max_samples: usize,
    cancel: &Arc<AtomicBool>,
    decode_timeout: Duration,
) -> Result<DecodedPcmFile, AudioError> {
    decode_audio_mono_to_file_bounded_async(
        src_path,
        format,
        dest_pcm_path,
        TARGET_SAMPLE_RATE,
        ffmpeg_bin,
        max_samples,
        cancel,
        decode_timeout,
    )
    .await
}

/// Bounded streaming mono decoder targeting `target_sample_rate` Hz.
#[allow(clippy::too_many_arguments)]
pub async fn decode_audio_mono_to_file_bounded_async(
    src_path: &Path,
    format: MediaFormat,
    dest_pcm_path: &Path,
    target_sample_rate: u32,
    ffmpeg_bin: &str,
    max_samples: usize,
    cancel: &Arc<AtomicBool>,
    decode_timeout: Duration,
) -> Result<DecodedPcmFile, AudioError> {
    if cancel.load(Ordering::Acquire) {
        return Err(AudioError::Cancelled);
    }
    let meta = tokio::fs::metadata(src_path)
        .await
        .map_err(|e| AudioError::StorageIo(format!("cannot stat temporary audio file: {e}")))?;
    if meta.len() == 0 {
        return Err(AudioError::InvalidAudio(
            "audio file is empty (0 bytes)".to_owned(),
        ));
    }

    if format == MediaFormat::Wav {
        let wav_path = src_path.to_path_buf();
        let out_path = dest_pcm_path.to_path_buf();
        let cancel_blocking = Arc::clone(cancel);
        let native_res = tokio::task::spawn_blocking(move || {
            try_stream_native_wav_pcm16_to_file(
                &wav_path,
                &out_path,
                target_sample_rate,
                max_samples,
                &cancel_blocking,
            )
        })
        .await
        .map_err(|e| AudioError::StorageIo(format!("WAV decode worker panicked: {e}")))??;
        if cancel.load(Ordering::Acquire) {
            let _ = tokio::fs::remove_file(dest_pcm_path).await;
            return Err(AudioError::Cancelled);
        }
        if let Some(decoded) = native_res {
            if decoded.is_silent {
                let _ = tokio::fs::remove_file(dest_pcm_path).await;
            }
            return Ok(decoded);
        }
    }

    let decoded = decode_via_ffmpeg_to_file_async(
        src_path,
        dest_pcm_path,
        target_sample_rate,
        ffmpeg_bin,
        max_samples,
        cancel,
        decode_timeout,
    )
    .await?;
    if cancel.load(Ordering::Acquire) {
        let _ = tokio::fs::remove_file(dest_pcm_path).await;
        return Err(AudioError::Cancelled);
    }
    if decoded.is_silent {
        let _ = tokio::fs::remove_file(dest_pcm_path).await;
    }
    Ok(decoded)
}

fn try_stream_native_wav_pcm16_to_file(
    src_path: &Path,
    dest_pcm_path: &Path,
    target_sample_rate: u32,
    max_samples: usize,
    cancel: &AtomicBool,
) -> Result<Option<DecodedPcmFile>, AudioError> {
    if cancel.load(Ordering::Acquire) {
        return Err(AudioError::Cancelled);
    }
    let file = File::open(src_path)
        .map_err(|e| AudioError::InvalidAudio(format!("failed to open WAV: {e}")))?;
    let file_len = file
        .metadata()
        .map_err(|e| AudioError::InvalidAudio(format!("failed to stat WAV: {e}")))?
        .len();
    if file_len < 44 {
        return Err(AudioError::InvalidAudio(
            "WAV file shorter than minimum 44-byte RIFF header".to_owned(),
        ));
    }

    let mut r = BufReader::with_capacity(64 * 1024, file);
    let mut header = [0u8; 12];
    r.read_exact(&mut header)
        .map_err(|e| AudioError::InvalidAudio(format!("truncated RIFF header: {e}")))?;
    if &header[0..4] != b"RIFF" || &header[8..12] != b"WAVE" {
        return Err(AudioError::InvalidAudio(
            "invalid WAV header: missing RIFF/WAVE signature".to_owned(),
        ));
    }

    let mut fmt_info: Option<(u16, u16, u32, u16)> = None;
    let mut bytes_consumed: u64 = 12;

    loop {
        let mut chunk_hdr = [0u8; 8];
        match read_full_or_eof(&mut r, &mut chunk_hdr)? {
            0 => break,
            n if n < 8 => {
                return Err(AudioError::InvalidAudio(
                    "truncated RIFF chunk header".to_owned(),
                ));
            }
            _ => {}
        }
        bytes_consumed = bytes_consumed.saturating_add(8);

        let chunk_id = &chunk_hdr[0..4];
        let chunk_size =
            u32::from_le_bytes([chunk_hdr[4], chunk_hdr[5], chunk_hdr[6], chunk_hdr[7]]) as usize;

        if chunk_id == b"fmt " {
            if !(16..=4096).contains(&chunk_size) {
                return Err(AudioError::InvalidAudio(format!(
                    "invalid WAV fmt chunk size: {chunk_size}"
                )));
            }
            let mut fmt_buf = vec![0u8; chunk_size];
            r.read_exact(&mut fmt_buf)
                .map_err(|e| AudioError::InvalidAudio(format!("truncated WAV fmt chunk: {e}")))?;
            bytes_consumed = bytes_consumed.saturating_add(chunk_size as u64);
            if chunk_size % 2 == 1 {
                skip_bytes(&mut r, 1)?;
                bytes_consumed = bytes_consumed.saturating_add(1);
            }

            let mut format_tag = u16::from_le_bytes([fmt_buf[0], fmt_buf[1]]);
            let channels = u16::from_le_bytes([fmt_buf[2], fmt_buf[3]]);
            let sample_rate = u32::from_le_bytes([fmt_buf[4], fmt_buf[5], fmt_buf[6], fmt_buf[7]]);
            let bits_per_sample = u16::from_le_bytes([fmt_buf[14], fmt_buf[15]]);

            if channels == 0 || sample_rate == 0 {
                return Err(AudioError::InvalidAudio(
                    "WAV fmt has zero channels or zero sample rate".to_owned(),
                ));
            }
            if format_tag == 0xFFFE && chunk_size >= 40 {
                let sub_tag = u16::from_le_bytes([fmt_buf[24], fmt_buf[25]]);
                if fmt_buf[26..40] == KSDATAFORMAT_SUBTYPE_PCM_TAIL {
                    format_tag = sub_tag;
                }
            }
            fmt_info = Some((format_tag, channels, sample_rate, bits_per_sample));
        } else if chunk_id == b"data" {
            let Some((format_tag, channels, sample_rate, bits_per_sample)) = fmt_info else {
                return Err(AudioError::InvalidAudio(
                    "WAV data chunk encountered before fmt chunk".to_owned(),
                ));
            };
            let native_direct = sample_rate == target_sample_rate;
            let native_upsample_16k_to_24k =
                sample_rate == TARGET_SAMPLE_RATE && target_sample_rate == VIBEVOICE_SAMPLE_RATE;
            if format_tag != 1
                || (!native_direct && !native_upsample_16k_to_24k)
                || bits_per_sample != 16
                || (channels != 1 && channels != 2)
            {
                return Ok(None);
            }

            let bytes_per_frame = usize::from(channels) * 2;
            if chunk_size < bytes_per_frame {
                return Err(AudioError::InvalidAudio(
                    "WAV data chunk contains zero frames".to_owned(),
                ));
            }
            let remaining_bytes =
                usize::try_from(file_len.saturating_sub(bytes_consumed)).unwrap_or(usize::MAX);
            if chunk_size > remaining_bytes && chunk_size != 0xFFFF_FFFF {
                return Err(AudioError::InvalidAudio(
                    "WAV data chunk size exceeds file length".to_owned(),
                ));
            }
            let to_read = if chunk_size == 0xFFFF_FFFF {
                remaining_bytes - (remaining_bytes % bytes_per_frame)
            } else {
                chunk_size - (chunk_size % bytes_per_frame)
            };
            if to_read == 0 {
                return Err(AudioError::InvalidAudio(
                    "WAV data chunk contains zero complete frames".to_owned(),
                ));
            }
            let n_frames = to_read / bytes_per_frame;
            let expected_out_frames = if native_upsample_16k_to_24k {
                (n_frames.saturating_mul(3)).div_ceil(2)
            } else {
                n_frames
            };
            if expected_out_frames > max_samples {
                return Err(AudioError::PayloadTooLarge(format!(
                    "WAV duration exceeds maximum ({expected_out_frames} > {max_samples} samples @ {target_sample_rate} Hz)"
                )));
            }

            let out_f = open_private_file_create(dest_pcm_path, false).map_err(|e| {
                AudioError::StorageIo(format!("failed creating PCM temp file: {e}"))
            })?;
            let mut cleanup = FileCleanupGuard::new(dest_pcm_path.to_path_buf());
            let mut writer = BufWriter::with_capacity(128 * 1024, out_f);
            let mut in_buf = vec![0u8; 64 * 1024];
            let mut mono_buf: Vec<f32> = Vec::with_capacity(32 * 1024);
            let mut out_buf = Vec::with_capacity(192 * 1024);
            let mut remaining = to_read;
            let mut peak = 0.0_f32;
            let mut written_samples = 0usize;
            // State for exact 2:3 (16 kHz -> 24 kHz) linear upsampling across streaming chunks.
            let mut prev_sample: Option<f32> = None;
            let mut odd_carry: Option<f32> = None;
            const SCALE: f32 = 1.0 / 32768.0;

            while remaining > 0 {
                if cancel.load(Ordering::Acquire) {
                    return Err(AudioError::Cancelled);
                }
                let want = remaining.min(in_buf.len());
                let want = want - (want % bytes_per_frame);
                r.read_exact(&mut in_buf[..want])
                    .map_err(|e| AudioError::InvalidAudio(format!("truncated WAV PCM data: {e}")))?;
                mono_buf.clear();
                if channels == 1 {
                    for &chunk in in_buf[..want].as_chunks::<2>().0 {
                        let s = (f32::from(i16::from_le_bytes(chunk)) * SCALE).clamp(-1.0, 1.0);
                        peak = peak.max(s.abs());
                        mono_buf.push(s);
                    }
                } else {
                    for &frame in in_buf[..want].as_chunks::<4>().0 {
                        let left = i16::from_le_bytes([frame[0], frame[1]]);
                        let right = i16::from_le_bytes([frame[2], frame[3]]);
                        let s = ((f32::from(left) + f32::from(right)) * (0.5 * SCALE))
                            .clamp(-1.0, 1.0);
                        peak = peak.max(s.abs());
                        mono_buf.push(s);
                    }
                }

                out_buf.clear();
                if native_direct {
                    for &s in &mono_buf {
                        out_buf.extend_from_slice(&s.to_le_bytes());
                    }
                    written_samples += mono_buf.len();
                } else {
                    // Pure-Rust 16 kHz -> 24 kHz (2:3) linear upsampling for native 16 kHz WAVs
                    // when VibeVoice runs in 24 kHz mode without requiring external ffmpeg.
                    let mut idx = 0usize;
                    if let Some(first) = odd_carry.take()
                        && !mono_buf.is_empty()
                    {
                        let second = mono_buf[0];
                        let p = prev_sample.unwrap_or(first);
                        let y0 = (p * (1.0 / 3.0) + first * (2.0 / 3.0)).clamp(-1.0, 1.0);
                        let y1 = (first * (2.0 / 3.0) + second * (1.0 / 3.0)).clamp(-1.0, 1.0);
                        let y2 = second.clamp(-1.0, 1.0);
                        for y in [y0, y1, y2] {
                            out_buf.extend_from_slice(&y.to_le_bytes());
                        }
                        written_samples += 3;
                        prev_sample = Some(second);
                        idx = 1;
                    }
                    while idx + 1 < mono_buf.len() {
                        let a = mono_buf[idx];
                        let b = mono_buf[idx + 1];
                        let p = prev_sample.unwrap_or(a);
                        let y0 = (p * (1.0 / 3.0) + a * (2.0 / 3.0)).clamp(-1.0, 1.0);
                        let y1 = (a * (2.0 / 3.0) + b * (1.0 / 3.0)).clamp(-1.0, 1.0);
                        let y2 = b.clamp(-1.0, 1.0);
                        for y in [y0, y1, y2] {
                            out_buf.extend_from_slice(&y.to_le_bytes());
                        }
                        written_samples += 3;
                        prev_sample = Some(b);
                        idx += 2;
                    }
                    if idx < mono_buf.len() {
                        odd_carry = Some(mono_buf[idx]);
                    }
                }
                if !out_buf.is_empty() {
                    writer.write_all(&out_buf).map_err(|e| {
                        AudioError::StorageIo(format!("failed writing PCM temp file: {e}"))
                    })?;
                }
                remaining -= want;
            }
            if let Some(last) = odd_carry.take() {
                let p = prev_sample.unwrap_or(last);
                let y0 = (p * (1.0 / 3.0) + last * (2.0 / 3.0)).clamp(-1.0, 1.0);
                let y1 = last.clamp(-1.0, 1.0);
                out_buf.clear();
                out_buf.extend_from_slice(&y0.to_le_bytes());
                out_buf.extend_from_slice(&y1.to_le_bytes());
                writer.write_all(&out_buf).map_err(|e| {
                    AudioError::StorageIo(format!("failed writing PCM temp file: {e}"))
                })?;
                written_samples += 2;
            }
            writer
                .flush()
                .map_err(|e| AudioError::StorageIo(format!("failed flushing PCM temp file: {e}")))?;
            cleanup.disarm();

            let duration_sec = written_samples as f64 / f64::from(target_sample_rate);
            let is_silent = !peak.is_finite() || peak < SILENCE_PEAK_THRESHOLD;
            return Ok(Some(DecodedPcmFile {
                path: dest_pcm_path.to_path_buf(),
                sample_rate: target_sample_rate,
                sample_count: written_samples,
                duration_sec,
                peak,
                is_silent,
            }));
        } else {
            let skip = (chunk_size as u64).saturating_add((chunk_size % 2) as u64);
            skip_bytes(&mut r, skip)?;
            bytes_consumed = bytes_consumed.saturating_add(skip);
        }
    }

    Err(AudioError::InvalidAudio(
        "WAV file missing fmt or data chunk".to_owned(),
    ))
}

struct ChildReapGuard(Option<tokio::process::Child>);

impl ChildReapGuard {
    fn new(child: tokio::process::Child) -> Self {
        Self(Some(child))
    }

    fn as_mut(&mut self) -> Option<&mut tokio::process::Child> {
        self.0.as_mut()
    }

    async fn kill_and_reap(&mut self) {
        if let Some(mut child) = self.0.take() {
            let _ = child.kill().await;
        }
    }

    fn disarm(&mut self) {
        self.0 = None;
    }
}

impl Drop for ChildReapGuard {
    fn drop(&mut self) {
        if let Some(mut child) = self.0.take() {
            let _ = child.start_kill();
            for _ in 0..500 {
                if matches!(child.try_wait(), Ok(Some(_)) | Err(_)) {
                    break;
                }
                std::thread::sleep(Duration::from_millis(1));
            }
        }
    }
}

#[allow(clippy::too_many_arguments)]
async fn decode_via_ffmpeg_to_file_async(
    src_path: &Path,
    dest_pcm_path: &Path,
    target_sample_rate: u32,
    ffmpeg_bin: &str,
    max_samples: usize,
    cancel: &AtomicBool,
    decode_timeout: Duration,
) -> Result<DecodedPcmFile, AudioError> {
    let mut child = spawn_ffmpeg_pcm_child_at_rate(src_path, ffmpeg_bin, target_sample_rate)?;
    let mut stdout = child
        .stdout
        .take()
        .ok_or_else(|| AudioError::DecoderUnavailable("ffmpeg stdout pipe missing".to_owned()))?;
    let stderr = child
        .stderr
        .take()
        .ok_or_else(|| AudioError::DecoderUnavailable("ffmpeg stderr pipe missing".to_owned()))?;
    let mut child_guard = ChildReapGuard::new(child);
    let stderr_task = spawn_stderr_collector(stderr);
    let stderr_abort = stderr_task.abort_handle();

    let out_file = open_private_tokio_file(dest_pcm_path)
        .await
        .map_err(|e| AudioError::StorageIo(format!("failed creating PCM temp file: {e}")))?;
    let mut writer = tokio::io::BufWriter::with_capacity(128 * 1024, out_file);

    let stream_fut = async {
        let mut sample_count = 0usize;
        let mut peak = 0.0_f32;
        let mut all_finite = true;
        let mut carry = [0u8; 4];
        let mut carry_len = 0usize;
        let mut buf = vec![0u8; 64 * 1024];
        let mut out_buf = Vec::with_capacity(64 * 1024);

        loop {
            if cancel.load(Ordering::Acquire) {
                return Err(AudioError::Cancelled);
            }
            let read_res = tokio::select! {
                biased;
                _ = wait_until_cancelled(cancel) => return Err(AudioError::Cancelled),
                r = stdout.read(&mut buf) => r,
            };
            let n = read_res.map_err(|e| {
                AudioError::DecoderUnavailable(format!("failed reading ffmpeg PCM stream: {e}"))
            })?;
            if n == 0 {
                break;
            }

            out_buf.clear();
            let mut slice = &buf[..n];
            if carry_len > 0 {
                let need = 4 - carry_len;
                if slice.len() < need {
                    carry[carry_len..carry_len + slice.len()].copy_from_slice(slice);
                    carry_len += slice.len();
                    continue;
                }
                carry[carry_len..4].copy_from_slice(&slice[..need]);
                let raw_s = f32::from_le_bytes(carry);
                let s = sanitize_sample(raw_s, &mut peak, &mut all_finite);
                out_buf.extend_from_slice(&s.to_le_bytes());
                sample_count += 1;
                carry_len = 0;
                slice = &slice[need..];
            }

            let (chunks, rem) = slice.as_chunks::<4>();
            if sample_count.saturating_add(chunks.len()) > max_samples {
                return Err(AudioError::PayloadTooLarge(format!(
                    "decoded audio exceeds maximum ({max_samples} samples @ {target_sample_rate} Hz)"
                )));
            }
            for &b in chunks {
                let s = sanitize_sample(f32::from_le_bytes(b), &mut peak, &mut all_finite);
                out_buf.extend_from_slice(&s.to_le_bytes());
            }
            sample_count += chunks.len();
            if !rem.is_empty() {
                carry[..rem.len()].copy_from_slice(rem);
                carry_len = rem.len();
            }

            if !out_buf.is_empty() {
                writer
                    .write_all(&out_buf)
                    .await
                    .map_err(|e| AudioError::StorageIo(format!("failed writing PCM temp file: {e}")))?;
            }
        }

        if carry_len != 0 {
            return Err(AudioError::InvalidAudio(
                "decoded PCM stream is misaligned".to_owned(),
            ));
        }

        writer
            .flush()
            .await
            .map_err(|e| AudioError::StorageIo(format!("failed flushing PCM temp file: {e}")))?;

        let status = tokio::select! {
            biased;
            _ = wait_until_cancelled(cancel) => return Err(AudioError::Cancelled),
            st = child_guard.as_mut().expect("child active").wait() => st.map_err(|e| AudioError::DecoderUnavailable(format!("ffmpeg wait failed: {e}")))?,
        };
        child_guard.disarm();

        let stderr_bytes = stderr_task.await.unwrap_or_default();
        if !status.success() {
            let stderr_str = String::from_utf8_lossy(&stderr_bytes);
            let first_line = stderr_str
                .lines()
                .next()
                .unwrap_or("ffmpeg decode failed")
                .trim();
            return Err(AudioError::InvalidAudio(format!(
                "audio decode failed: {first_line}"
            )));
        }
        if sample_count == 0 {
            return Err(AudioError::InvalidAudio(
                "decoded PCM stream is empty".to_owned(),
            ));
        }

        let duration_sec = sample_count as f64 / f64::from(target_sample_rate);
        let is_silent = !all_finite || !peak.is_finite() || peak < SILENCE_PEAK_THRESHOLD;
        Ok(DecodedPcmFile {
            path: dest_pcm_path.to_path_buf(),
            sample_rate: target_sample_rate,
            sample_count,
            duration_sec,
            peak: if all_finite { peak } else { f32::NAN },
            is_silent,
        })
    };

    match tokio::time::timeout(decode_timeout, stream_fut).await {
        Ok(Ok(decoded)) => Ok(decoded),
        Ok(Err(err)) => {
            child_guard.kill_and_reap().await;
            stderr_abort.abort();
            let _ = tokio::fs::remove_file(dest_pcm_path).await;
            Err(err)
        }
        Err(_) => {
            child_guard.kill_and_reap().await;
            stderr_abort.abort();
            let _ = tokio::fs::remove_file(dest_pcm_path).await;
            Err(AudioError::DecodeTimeout(format!(
                "ffmpeg decode exceeded {}s timeout",
                decode_timeout.as_secs()
            )))
        }
    }
}

/// Streams 16 kHz mono f32 PCM in bounded overlapping windows (default 5 min window / 2 s overlap),
/// bypassing `MAX_AUDIO_SAMPLES` so 8h–24h recordings run VAD in constant memory (`< 256 MiB` RSS).
#[allow(clippy::too_many_arguments)]
pub async fn stream_audio_16k_chunks_async<F, Fut>(
    src_path: &Path,
    format: MediaFormat,
    ffmpeg_bin: &str,
    chunk_samples: usize,
    overlap_samples: usize,
    cancel: &AtomicBool,
    idle_read_timeout: Duration,
    mut on_chunk: F,
) -> Result<u64, AudioError>
where
    F: FnMut(u64, &[f32], bool) -> Fut,
    Fut: Future<Output = Result<(), AudioError>>,
{
    if cancel.load(Ordering::Acquire) {
        return Err(AudioError::Cancelled);
    }
    let meta = tokio::fs::metadata(src_path)
        .await
        .map_err(|e| AudioError::StorageIo(format!("cannot stat temporary audio file: {e}")))?;
    if meta.len() == 0 {
        return Err(AudioError::InvalidAudio(
            "audio file is empty (0 bytes)".to_owned(),
        ));
    }

    let chunk_cap = chunk_samples.max(16_000);
    let overlap_cap = overlap_samples.min(chunk_cap / 2);

    if format == MediaFormat::Wav {
        let wav_path = src_path.to_path_buf();
        let probe_res = tokio::task::spawn_blocking(move || probe_native_wav_16k_pcm16(&wav_path))
            .await
            .map_err(|e| AudioError::StorageIo(format!("WAV probe worker panicked: {e}")))??;
        if let Some((data_offset, channels, to_read)) = probe_res {
            return stream_native_wav_chunks_async(
                src_path,
                data_offset,
                channels,
                to_read,
                chunk_cap,
                overlap_cap,
                cancel,
                &mut on_chunk,
            )
            .await;
        }
    }

    let mut child = spawn_ffmpeg_pcm_child(src_path, ffmpeg_bin)?;
    let mut stdout = child
        .stdout
        .take()
        .ok_or_else(|| AudioError::DecoderUnavailable("ffmpeg stdout pipe missing".to_owned()))?;
    let stderr = child
        .stderr
        .take()
        .ok_or_else(|| AudioError::DecoderUnavailable("ffmpeg stderr pipe missing".to_owned()))?;
    let mut child_guard = ChildReapGuard::new(child);
    let stderr_task = spawn_stderr_collector(stderr);
    let stderr_abort = stderr_task.abort_handle();

    let run_res: Result<u64, AudioError> = async {
        let mut window: Vec<f32> = Vec::new();
        let mut window_start_sample: u64 = 0;
        let mut total_samples: u64 = 0;
        let mut peak: f32 = 0.0;
        let mut all_finite = true;
        let mut carry = [0u8; 4];
        let mut carry_len = 0usize;
        let mut buf = vec![0u8; 64 * 1024];

        loop {
            if cancel.load(Ordering::Acquire) {
                return Err(AudioError::Cancelled);
            }
            let read_outcome = tokio::time::timeout(idle_read_timeout, async {
                tokio::select! {
                    biased;
                    _ = wait_until_cancelled(cancel) => Err(AudioError::Cancelled),
                    r = stdout.read(&mut buf) => r.map_err(|e| {
                        AudioError::DecoderUnavailable(format!("failed reading ffmpeg PCM stream: {e}"))
                    }),
                }
            })
            .await
            .map_err(|_| {
                AudioError::DecodeTimeout(format!(
                    "ffmpeg chunk read stalled beyond {}s timeout",
                    idle_read_timeout.as_secs()
                ))
            })?;

            let n = read_outcome?;
            if n == 0 {
                break;
            }

            let mut slice = &buf[..n];
            if carry_len > 0 {
                let need = 4 - carry_len;
                if slice.len() < need {
                    carry[carry_len..carry_len + slice.len()].copy_from_slice(slice);
                    carry_len += slice.len();
                    continue;
                }
                carry[carry_len..4].copy_from_slice(&slice[..need]);
                let s = sanitize_sample(f32::from_le_bytes(carry), &mut peak, &mut all_finite);
                window.push(s);
                total_samples += 1;
                carry_len = 0;
                slice = &slice[need..];
            }

            let (chunks, rem) = slice.as_chunks::<4>();
            let mut idx = 0usize;
            while idx < chunks.len() {
                let space = chunk_cap - window.len();
                let take = space.min(chunks.len() - idx);
                for &b in &chunks[idx..idx + take] {
                    let s = sanitize_sample(f32::from_le_bytes(b), &mut peak, &mut all_finite);
                    window.push(s);
                }
                total_samples += take as u64;
                idx += take;

                if window.len() >= chunk_cap {
                    let is_silent =
                        !all_finite || !peak.is_finite() || peak < SILENCE_PEAK_THRESHOLD;
                    on_chunk(window_start_sample, &window, is_silent).await?;
                    if cancel.load(Ordering::Acquire) {
                        return Err(AudioError::Cancelled);
                    }
                    let prev_len = window.len();
                    let keep = overlap_cap.min(prev_len);
                    window.copy_within(prev_len - keep.., 0);
                    window.truncate(keep);
                    window_start_sample += (prev_len - keep) as u64;
                    peak = 0.0;
                    all_finite = true;
                    for &s in &window {
                        if !s.is_finite() {
                            all_finite = false;
                        } else {
                            peak = peak.max(s.abs());
                        }
                    }
                }
            }

            if !rem.is_empty() {
                carry[..rem.len()].copy_from_slice(rem);
                carry_len = rem.len();
            }
        }

        if carry_len != 0 {
            return Err(AudioError::InvalidAudio(
                "decoded PCM stream is misaligned".to_owned(),
            ));
        }

        if !window.is_empty() {
            let is_silent = !all_finite || !peak.is_finite() || peak < SILENCE_PEAK_THRESHOLD;
            on_chunk(window_start_sample, &window, is_silent).await?;
        }

        let status = tokio::time::timeout(idle_read_timeout, async {
            tokio::select! {
                biased;
                _ = wait_until_cancelled(cancel) => Err(AudioError::Cancelled),
                st = child_guard.as_mut().expect("child active").wait() => st.map_err(|e| {
                    AudioError::DecoderUnavailable(format!("ffmpeg wait failed: {e}"))
                }),
            }
        })
        .await
        .map_err(|_| {
            AudioError::DecodeTimeout(format!(
                "ffmpeg exit wait exceeded {}s timeout",
                idle_read_timeout.as_secs()
            ))
        })??;
        child_guard.disarm();

        let stderr_bytes = tokio::time::timeout(idle_read_timeout, async {
            tokio::select! {
                biased;
                _ = wait_until_cancelled(cancel) => Err(AudioError::Cancelled),
                res = stderr_task => Ok(res.unwrap_or_default()),
            }
        })
        .await
        .map_err(|_| {
            AudioError::DecodeTimeout(format!(
                "ffmpeg stderr drain exceeded {}s timeout",
                idle_read_timeout.as_secs()
            ))
        })??;
        if !status.success() {
            let stderr_str = String::from_utf8_lossy(&stderr_bytes);
            let first_line = stderr_str
                .lines()
                .next()
                .unwrap_or("ffmpeg decode failed")
                .trim();
            return Err(AudioError::InvalidAudio(format!(
                "audio decode failed: {first_line}"
            )));
        }
        if total_samples == 0 {
            return Err(AudioError::InvalidAudio(
                "decoded PCM stream is empty".to_owned(),
            ));
        }

        Ok(total_samples)
    }
    .await;

    if run_res.is_err() {
        child_guard.kill_and_reap().await;
        stderr_abort.abort();
    }
    run_res
}

fn probe_native_wav_16k_pcm16(path: &Path) -> Result<Option<(u64, u16, u64)>, AudioError> {
    let file = File::open(path)
        .map_err(|e| AudioError::InvalidAudio(format!("failed to open WAV: {e}")))?;
    let file_len = file
        .metadata()
        .map_err(|e| AudioError::InvalidAudio(format!("failed to stat WAV: {e}")))?
        .len();
    if file_len < 44 {
        return Err(AudioError::InvalidAudio(
            "WAV file shorter than minimum 44-byte RIFF header".to_owned(),
        ));
    }

    let mut r = BufReader::new(file);
    let mut header = [0u8; 12];
    r.read_exact(&mut header)
        .map_err(|e| AudioError::InvalidAudio(format!("truncated RIFF header: {e}")))?;
    if &header[0..4] != b"RIFF" || &header[8..12] != b"WAVE" {
        return Err(AudioError::InvalidAudio(
            "invalid WAV header: missing RIFF/WAVE signature".to_owned(),
        ));
    }

    let mut fmt_info: Option<(u16, u16, u32, u16)> = None;
    let mut bytes_consumed: u64 = 12;

    loop {
        let mut chunk_hdr = [0u8; 8];
        match read_full_or_eof(&mut r, &mut chunk_hdr)? {
            0 => break,
            n if n < 8 => {
                return Err(AudioError::InvalidAudio(
                    "truncated RIFF chunk header".to_owned(),
                ));
            }
            _ => {}
        }
        bytes_consumed = bytes_consumed.saturating_add(8);

        let chunk_id = &chunk_hdr[0..4];
        let chunk_size =
            u32::from_le_bytes([chunk_hdr[4], chunk_hdr[5], chunk_hdr[6], chunk_hdr[7]]) as usize;

        if chunk_id == b"fmt " {
            if !(16..=4096).contains(&chunk_size) {
                return Err(AudioError::InvalidAudio(format!(
                    "invalid WAV fmt chunk size: {chunk_size}"
                )));
            }
            let mut fmt_buf = vec![0u8; chunk_size];
            r.read_exact(&mut fmt_buf)
                .map_err(|e| AudioError::InvalidAudio(format!("truncated WAV fmt chunk: {e}")))?;
            bytes_consumed = bytes_consumed.saturating_add(chunk_size as u64);
            if chunk_size % 2 == 1 {
                skip_bytes(&mut r, 1)?;
                bytes_consumed = bytes_consumed.saturating_add(1);
            }
            let mut format_tag = u16::from_le_bytes([fmt_buf[0], fmt_buf[1]]);
            let channels = u16::from_le_bytes([fmt_buf[2], fmt_buf[3]]);
            let sample_rate = u32::from_le_bytes([fmt_buf[4], fmt_buf[5], fmt_buf[6], fmt_buf[7]]);
            let bits_per_sample = u16::from_le_bytes([fmt_buf[14], fmt_buf[15]]);
            if channels == 0 || sample_rate == 0 {
                return Err(AudioError::InvalidAudio(
                    "WAV fmt has zero channels or zero sample rate".to_owned(),
                ));
            }
            if format_tag == 0xFFFE && chunk_size >= 40 {
                let sub_tag = u16::from_le_bytes([fmt_buf[24], fmt_buf[25]]);
                if fmt_buf[26..40] == KSDATAFORMAT_SUBTYPE_PCM_TAIL {
                    format_tag = sub_tag;
                }
            }
            fmt_info = Some((format_tag, channels, sample_rate, bits_per_sample));
        } else if chunk_id == b"data" {
            let Some((format_tag, channels, sample_rate, bits_per_sample)) = fmt_info else {
                return Err(AudioError::InvalidAudio(
                    "WAV data chunk encountered before fmt chunk".to_owned(),
                ));
            };
            if format_tag != 1
                || sample_rate != TARGET_SAMPLE_RATE
                || bits_per_sample != 16
                || (channels != 1 && channels != 2)
            {
                return Ok(None);
            }
            let bytes_per_frame = u64::from(channels) * 2;
            let remaining_bytes = file_len.saturating_sub(bytes_consumed);
            let chunk_size_u64 = chunk_size as u64;
            if chunk_size_u64 < bytes_per_frame {
                return Err(AudioError::InvalidAudio(
                    "WAV data chunk contains zero frames".to_owned(),
                ));
            }
            if chunk_size_u64 > remaining_bytes && chunk_size != 0xFFFF_FFFF {
                return Err(AudioError::InvalidAudio(
                    "WAV data chunk size exceeds file length".to_owned(),
                ));
            }
            let to_read = if chunk_size == 0xFFFF_FFFF {
                remaining_bytes - (remaining_bytes % bytes_per_frame)
            } else {
                chunk_size_u64 - (chunk_size_u64 % bytes_per_frame)
            };
            if to_read == 0 {
                return Err(AudioError::InvalidAudio(
                    "WAV data chunk contains zero complete frames".to_owned(),
                ));
            }
            return Ok(Some((bytes_consumed, channels, to_read)));
        } else {
            let skip = (chunk_size as u64).saturating_add((chunk_size % 2) as u64);
            skip_bytes(&mut r, skip)?;
            bytes_consumed = bytes_consumed.saturating_add(skip);
        }
    }

    Err(AudioError::InvalidAudio(
        "WAV file missing fmt or data chunk".to_owned(),
    ))
}

#[allow(clippy::too_many_arguments)]
async fn stream_native_wav_chunks_async<F, Fut>(
    src_path: &Path,
    data_offset: u64,
    channels: u16,
    mut remaining_bytes: u64,
    chunk_cap: usize,
    overlap_cap: usize,
    cancel: &AtomicBool,
    on_chunk: &mut F,
) -> Result<u64, AudioError>
where
    F: FnMut(u64, &[f32], bool) -> Fut,
    Fut: Future<Output = Result<(), AudioError>>,
{
    use tokio::io::AsyncSeekExt;
    let mut file = tokio::fs::File::open(src_path)
        .await
        .map_err(|e| AudioError::InvalidAudio(format!("failed to open WAV: {e}")))?;
    file.seek(std::io::SeekFrom::Start(data_offset))
        .await
        .map_err(|e| AudioError::InvalidAudio(format!("failed to seek WAV data: {e}")))?;

    let bytes_per_frame = usize::from(channels) * 2;
    let mut raw_buf = vec![0u8; 64 * 1024];
    let mut window: Vec<f32> = Vec::new();
    let mut window_start_sample: u64 = 0;
    let mut total_samples: u64 = 0;
    let mut peak: f32 = 0.0;
    const SCALE: f32 = 1.0 / 32768.0;

    while remaining_bytes > 0 {
        if cancel.load(Ordering::Acquire) {
            return Err(AudioError::Cancelled);
        }
        let want = (remaining_bytes as usize).min(raw_buf.len());
        let want = want - (want % bytes_per_frame);
        if want == 0 {
            break;
        }
        file.read_exact(&mut raw_buf[..want])
            .await
            .map_err(|e| AudioError::InvalidAudio(format!("truncated WAV PCM data: {e}")))?;
        remaining_bytes -= want as u64;

        let frames = want / bytes_per_frame;
        let mut f_idx = 0usize;
        while f_idx < frames {
            let space = chunk_cap - window.len();
            let take = space.min(frames - f_idx);
            if channels == 1 {
                for &chunk in raw_buf[f_idx * 2..(f_idx + take) * 2].as_chunks::<2>().0 {
                    let s = (f32::from(i16::from_le_bytes(chunk)) * SCALE).clamp(-1.0, 1.0);
                    peak = peak.max(s.abs());
                    window.push(s);
                }
            } else {
                for &frame in raw_buf[f_idx * 4..(f_idx + take) * 4].as_chunks::<4>().0 {
                    let left = i16::from_le_bytes([frame[0], frame[1]]);
                    let right = i16::from_le_bytes([frame[2], frame[3]]);
                    let s =
                        ((f32::from(left) + f32::from(right)) * (0.5 * SCALE)).clamp(-1.0, 1.0);
                    peak = peak.max(s.abs());
                    window.push(s);
                }
            }
            total_samples += take as u64;
            f_idx += take;

            if window.len() >= chunk_cap {
                let is_silent = !peak.is_finite() || peak < SILENCE_PEAK_THRESHOLD;
                on_chunk(window_start_sample, &window, is_silent).await?;
                if cancel.load(Ordering::Acquire) {
                    return Err(AudioError::Cancelled);
                }
                let prev_len = window.len();
                let keep = overlap_cap.min(prev_len);
                window.copy_within(prev_len - keep.., 0);
                window.truncate(keep);
                window_start_sample += (prev_len - keep) as u64;
                peak = window
                    .iter()
                    .copied()
                    .map(f32::abs)
                    .fold(0.0_f32, f32::max);
            }
        }
    }

    if !window.is_empty() {
        let is_silent = !peak.is_finite() || peak < SILENCE_PEAK_THRESHOLD;
        on_chunk(window_start_sample, &window, is_silent).await?;
    }

    Ok(total_samples)
}

fn sanitize_sample(raw: f32, peak: &mut f32, all_finite: &mut bool) -> f32 {
    if !raw.is_finite() {
        *all_finite = false;
        return 0.0;
    }
    let abs = raw.abs();
    if abs > *peak {
        *peak = abs;
    }
    raw.clamp(-1.0, 1.0)
}

fn spawn_ffmpeg_pcm_child(
    path: &Path,
    ffmpeg_bin: &str,
) -> Result<tokio::process::Child, AudioError> {
    spawn_ffmpeg_pcm_child_at_rate(path, ffmpeg_bin, TARGET_SAMPLE_RATE)
}

fn spawn_ffmpeg_pcm_child_at_rate(
    path: &Path,
    ffmpeg_bin: &str,
    target_sample_rate: u32,
) -> Result<tokio::process::Child, AudioError> {
    tokio::process::Command::new(ffmpeg_bin)
        .arg("-nostdin")
        .arg("-hide_banner")
        .arg("-loglevel")
        .arg("error")
        .arg("-i")
        .arg(path)
        .arg("-vn")
        .arg("-sn")
        .arg("-dn")
        .arg("-ac")
        .arg("1")
        .arg("-ar")
        .arg(target_sample_rate.to_string())
        .arg("-f")
        .arg("f32le")
        .arg("-acodec")
        .arg("pcm_f32le")
        .arg("pipe:1")
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true)
        .spawn()
        .map_err(|e| {
            if e.kind() == std::io::ErrorKind::NotFound {
                AudioError::DecoderUnavailable(format!(
                    "ffmpeg binary {:?} not found; required for compressed or non-{target_sample_rate}Hz audio",
                    ffmpeg_bin
                ))
            } else {
                AudioError::DecoderUnavailable(format!("failed to invoke ffmpeg: {e}"))
            }
        })
}

/// Anti-aliased streaming 24 kHz -> 16 kHz (3:2) mono f32le PCM downsampler used when
/// VibeVoice runs at native 24 kHz and Qwen3-ForcedAligner subsequently requires 16 kHz PCM.
/// Uses a Hann-windowed sinc low-pass kernel (fc = 7.2 kHz < 8 kHz Nyquist) in bounded RAM.
pub fn resample_pcm_f32_file_24k_to_16k(
    src_24k: &Path,
    sample_count_24k: usize,
    dst_16k: &Path,
    cancel: &AtomicBool,
    shutdown: &AtomicBool,
) -> Result<usize, AudioError> {
    if cancel.load(Ordering::Acquire) || shutdown.load(Ordering::Acquire) {
        return Err(AudioError::Cancelled);
    }
    if sample_count_24k == 0 {
        return Ok(0);
    }

    const HALF_TAPS: isize = 7; // 15-tap kernel covering [-7..=7]
    const FC: f64 = 0.30; // 7.2 kHz / 24 kHz cutoff
    let build_kernel = |phase: f64| -> Vec<f32> {
        let mut weights = Vec::with_capacity((HALF_TAPS * 2 + 1) as usize);
        let mut sum = 0.0_f64;
        let radius = HALF_TAPS as f64 + 1.0;
        for k in -HALF_TAPS..=HALF_TAPS {
            let x = (k as f64) - phase;
            let sinc = if x.abs() < 1e-9 {
                2.0 * FC
            } else {
                (2.0 * std::f64::consts::PI * FC * x).sin() / (std::f64::consts::PI * x)
            };
            let w_pos = (x + radius) / (2.0 * radius);
            let hann = if (0.0..=1.0).contains(&w_pos) {
                0.5 * (1.0 - (2.0 * std::f64::consts::PI * w_pos).cos())
            } else {
                0.0
            };
            let val = sinc * hann;
            weights.push(val);
            sum += val;
        }
        let inv = if sum.abs() > 1e-12 { 1.0 / sum } else { 1.0 };
        weights.into_iter().map(|v| (v * inv) as f32).collect()
    };
    let k_even = build_kernel(0.0); // evaluates at integer position i
    let k_odd = build_kernel(0.5); // evaluates at half-integer position i + 1.5 (centered on i+1 with +0.5)

    let out_count = (sample_count_24k.saturating_mul(2)) / 3;
    if out_count == 0 {
        return Ok(0);
    }

    let out_f = open_private_file_create(dst_16k, false)
        .map_err(|e| AudioError::StorageIo(format!("failed creating 16k align PCM file: {e}")))?;
    let mut cleanup = FileCleanupGuard::new(dst_16k.to_path_buf());
    let mut writer = BufWriter::with_capacity(128 * 1024, out_f);

    const CHUNK_OUT_PAIRS: usize = 8192; // 16,384 output samples (24,576 input samples) per block
    let halo = HALF_TAPS as usize + 2;
    let mut out_bytes = Vec::with_capacity(CHUNK_OUT_PAIRS * 2 * 4);
    let mut written = 0usize;

    let mut out_idx = 0usize;
    while out_idx < out_count {
        if cancel.load(Ordering::Acquire) || shutdown.load(Ordering::Acquire) {
            return Err(AudioError::Cancelled);
        }
        let block_out_end = (out_idx + CHUNK_OUT_PAIRS * 2).min(out_count);
        let first_in = (out_idx / 2) * 3;
        let last_in = ((block_out_end - 1) / 2) * 3 + 2;
        let read_start = first_in.saturating_sub(halo);
        let read_end = (last_in + halo + 1).min(sample_count_24k);

        let chunk = read_pcm_f32_range(src_24k, read_start, read_end)
            .map_err(|e| AudioError::StorageIo(format!("failed reading 24k PCM for aligner: {e}")))?;
        let sample_at = |pos: isize| -> f32 {
            let clamped = pos.clamp(0, (sample_count_24k - 1) as isize) as usize;
            chunk[clamped.saturating_sub(read_start).min(chunk.len() - 1)]
        };

        out_bytes.clear();
        for o in out_idx..block_out_end {
            let pair = (o / 2) as isize;
            let (center, kernel) = if o % 2 == 0 {
                (pair * 3, &k_even)
            } else {
                (pair * 3 + 1, &k_odd)
            };
            let mut acc = 0.0_f32;
            for (ti, &w) in kernel.iter().enumerate() {
                let offset = ti as isize - HALF_TAPS;
                acc += w * sample_at(center + offset);
            }
            let clamped = if acc.is_finite() {
                acc.clamp(-1.0, 1.0)
            } else {
                0.0
            };
            out_bytes.extend_from_slice(&clamped.to_le_bytes());
            written += 1;
        }
        writer
            .write_all(&out_bytes)
            .map_err(|e| AudioError::StorageIo(format!("failed writing 16k align PCM file: {e}")))?;
        out_idx = block_out_end;
    }

    writer
        .flush()
        .map_err(|e| AudioError::StorageIo(format!("failed flushing 16k align PCM file: {e}")))?;
    cleanup.disarm();
    Ok(written)
}

fn spawn_stderr_collector(
    mut stderr: tokio::process::ChildStderr,
) -> tokio::task::JoinHandle<Vec<u8>> {
    tokio::spawn(async move {
        let mut buf = Vec::with_capacity(1024);
        let mut chunk = [0u8; 1024];
        while buf.len() < MAX_FFMPEG_STDERR_BYTES {
            match stderr.read(&mut chunk).await {
                Ok(0) | Err(_) => break,
                Ok(n) => {
                    let take = n.min(MAX_FFMPEG_STDERR_BYTES - buf.len());
                    buf.extend_from_slice(&chunk[..take]);
                }
            }
        }
        while let Ok(n) = stderr.read(&mut chunk).await {
            if n == 0 {
                break;
            }
        }
        buf
    })
}

/// Helper used by tests and benchmarks to write a standard mono 16-bit PCM WAV at `sample_rate`.
pub fn write_pcm16_mono_wav(path: &Path, sample_rate: u32, samples: &[i16]) -> std::io::Result<()> {
    use std::io::Write;
    let data_bytes = (samples.len() * 2) as u32;
    let riff_size = 36u32.saturating_add(data_bytes);
    let mut f = File::create(path)?;
    f.write_all(b"RIFF")?;
    f.write_all(&riff_size.to_le_bytes())?;
    f.write_all(b"WAVE")?;
    f.write_all(b"fmt ")?;
    f.write_all(&16u32.to_le_bytes())?;
    f.write_all(&1u16.to_le_bytes())?; // PCM
    f.write_all(&1u16.to_le_bytes())?; // mono
    f.write_all(&sample_rate.to_le_bytes())?;
    f.write_all(&(sample_rate * 2).to_le_bytes())?; // byte rate
    f.write_all(&2u16.to_le_bytes())?; // block align
    f.write_all(&16u16.to_le_bytes())?; // bits per sample
    f.write_all(b"data")?;
    f.write_all(&data_bytes.to_le_bytes())?;
    let mut raw = Vec::with_capacity(samples.len() * 2);
    for &s in samples {
        raw.extend_from_slice(&s.to_le_bytes());
    }
    f.write_all(&raw)?;
    Ok(())
}

/// Helper used by tests and benchmarks to write a standard 16 kHz mono 16-bit PCM WAV.
pub fn write_pcm16_mono_wav_16k(path: &Path, samples: &[i16]) -> std::io::Result<()> {
    write_pcm16_mono_wav(path, TARGET_SAMPLE_RATE, samples)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn validates_supported_extensions_and_mimes() {
        for (file, mime, expected) in [
            ("a.wav", Some("application/octet-stream"), MediaFormat::Wav),
            ("a.WAV", Some("audio/wav"), MediaFormat::Wav),
            ("a.ogg", Some("audio/ogg; codecs=opus"), MediaFormat::Ogg),
            ("a.opus", None, MediaFormat::Opus),
            ("a.webm", Some("audio/webm"), MediaFormat::Webm),
            ("a.webm", Some("audio/webm; codecs=opus"), MediaFormat::Webm),
            ("a.webm", Some("application/octet-stream"), MediaFormat::Webm),
            ("a.webm", None, MediaFormat::Webm),
            ("a.m4a", Some("audio/mp4"), MediaFormat::M4a),
            ("a.mp3", Some("audio/mpeg"), MediaFormat::Mp3),
            ("a.flac", Some("audio/flac"), MediaFormat::Flac),
        ] {
            assert_eq!(validate_media_type(Some(file), mime).unwrap(), expected);
        }

        for (file, mime) in [
            (Some("a.txt"), Some("text/plain")),
            (Some("a.mp4"), Some("video/mp4")),
            (Some("a.webm"), Some("video/webm")),
            (Some("a.webm"), Some("audio/mpeg")),
            (Some("a.wav"), Some("text/plain")),
            (Some("a.wav"), Some("audio/mpeg")),
            (Some("no_ext"), Some("application/octet-stream")),
            (None, None),
        ] {
            assert!(
                matches!(
                    validate_media_type(file, mime),
                    Err(AudioError::UnsupportedMediaType(_))
                ),
                "expected 415 for file={file:?}, mime={mime:?}"
            );
        }
    }

    #[test]
    fn native_wav_decoder_works_without_ffmpeg_and_preserves_quiet_speech() {
        let dir = tempfile::tempdir().unwrap();
        let wav_path = dir.path().join("quiet.wav");
        // 0.0024 peak (~79 / 32768) must NOT be gated as silence before Silero VAD!
        let samples: Vec<i16> = (0..16_000)
            .map(|i| if i % 2 == 0 { 79 } else { -79 })
            .collect();
        write_pcm16_mono_wav_16k(&wav_path, &samples).unwrap();

        let decoded = decode_audio_16k_mono(
            &wav_path,
            MediaFormat::Wav,
            "/nonexistent/ffmpeg-must-not-be-called",
        )
        .unwrap();
        assert_eq!(decoded.samples.len(), 16_000);
        assert!((decoded.duration_sec - 1.0).abs() < 1e-6);
        assert!(!decoded.is_silent);
        assert!((decoded.peak - (79.0 / 32768.0)).abs() < 1e-5);
    }

    #[test]
    fn gates_pure_zero_and_non_finite_pcm_and_rejects_corrupt_wav() {
        let dir = tempfile::tempdir().unwrap();
        let zero_path = dir.path().join("zero.wav");
        write_pcm16_mono_wav_16k(&zero_path, &vec![0i16; 16_000 * 5]).unwrap();
        let zero = decode_audio_16k_mono(&zero_path, MediaFormat::Wav, "/no/ffmpeg").unwrap();
        assert!(zero.is_silent);
        assert!((zero.duration_sec - 5.0).abs() < 1e-6);

        let nan_audio = finalize_pcm_samples(vec![0.1, f32::NAN, 0.2]).unwrap();
        assert!(nan_audio.is_silent);

        let corrupt_path = dir.path().join("corrupt.wav");
        std::fs::write(
            &corrupt_path,
            b"NOT_A_RIFF_WAVE_FILE_AT_ALL_12345678901234567890",
        )
        .unwrap();
        assert!(matches!(
            decode_audio_16k_mono(&corrupt_path, MediaFormat::Wav, "/no/ffmpeg"),
            Err(AudioError::InvalidAudio(_))
        ));

        let empty_path = dir.path().join("empty.wav");
        std::fs::write(&empty_path, b"").unwrap();
        assert!(matches!(
            decode_audio_16k_mono(&empty_path, MediaFormat::Wav, "/no/ffmpeg"),
            Err(AudioError::InvalidAudio(_))
        ));

        // Piped WAV with LIST chunk before `data` and streaming data size `0xFFFF_FFFF` must decode cleanly!
        let piped_wav = dir.path().join("piped_list.wav");
        {
            use std::io::Write;
            let mut f = File::create(&piped_wav).unwrap();
            f.write_all(b"RIFF").unwrap();
            f.write_all(&0xFFFF_FFFFu32.to_le_bytes()).unwrap();
            f.write_all(b"WAVE").unwrap();
            f.write_all(b"fmt ").unwrap();
            f.write_all(&16u32.to_le_bytes()).unwrap();
            f.write_all(&1u16.to_le_bytes()).unwrap();
            f.write_all(&1u16.to_le_bytes()).unwrap();
            f.write_all(&TARGET_SAMPLE_RATE.to_le_bytes()).unwrap();
            f.write_all(&(TARGET_SAMPLE_RATE * 2).to_le_bytes())
                .unwrap();
            f.write_all(&2u16.to_le_bytes()).unwrap();
            f.write_all(&16u16.to_le_bytes()).unwrap();
            // Extra 26-byte LIST chunk (+ 8B header = 34B offset shift, reproducing ffmpeg pipe:1 layout):
            f.write_all(b"LIST").unwrap();
            f.write_all(&26u32.to_le_bytes()).unwrap();
            f.write_all(&[0u8; 26]).unwrap();
            f.write_all(b"data").unwrap();
            f.write_all(&0xFFFF_FFFFu32.to_le_bytes()).unwrap();
            for _ in 0..1600 {
                f.write_all(&120i16.to_le_bytes()).unwrap();
            }
        }
        let piped_decoded =
            decode_audio_16k_mono(&piped_wav, MediaFormat::Wav, "/no/ffmpeg").unwrap();
        assert_eq!(piped_decoded.samples.len(), 1600);
        assert!(!piped_decoded.is_silent);
    }

    #[tokio::test]
    async fn streams_to_pcm_file_and_overlapping_chunks_accurately() {
        let dir = tempfile::tempdir().unwrap();
        let wav_path = dir.path().join("chunk_test.wav");
        // 3.5 seconds @ 16 kHz = 56,000 samples
        let samples: Vec<i16> = (0..56_000)
            .map(|i| if (i / 100) % 2 == 0 { 2000 } else { -2000 })
            .collect();
        write_pcm16_mono_wav_16k(&wav_path, &samples).unwrap();

        let pcm_file_path = dir.path().join("out.f32");
        let cancel = Arc::new(AtomicBool::new(false));
        let decoded = decode_audio_16k_mono_to_file_async(
            &wav_path,
            MediaFormat::Wav,
            &pcm_file_path,
            "/no/ffmpeg",
            &cancel,
            Duration::from_secs(10),
        )
        .await
        .unwrap();
        assert_eq!(decoded.sample_count, 56_000);
        assert!(!decoded.is_silent);
        let read_back = read_pcm_f32_file(&decoded.path, Some(56_000)).unwrap();
        assert_eq!(read_back.len(), 56_000);
        assert!((read_back[0] - (2000.0 / 32768.0)).abs() < 1e-5);

        // Tight per-slice sample cap rejects exceeding audio with PayloadTooLarge and leaves no output file.
        let capped_path = dir.path().join("capped.f32");
        let err_cap = decode_audio_16k_mono_to_file_bounded_async(
            &wav_path,
            MediaFormat::Wav,
            &capped_path,
            "/no/ffmpeg",
            32_000, // 2.0s cap vs 3.5s WAV
            &cancel,
            Duration::from_secs(10),
        )
        .await
        .unwrap_err();
        assert!(matches!(err_cap, AudioError::PayloadTooLarge(_)));
        assert!(!capped_path.exists());

        // Bounded PCM reader enforces the same cap before worker allocation.
        assert!(read_pcm_f32_file_bounded(&decoded.path, Some(56_000), 32_000).is_err());

        // Cancellation aborts native WAV decode cleanly.
        let pre_cancelled = Arc::new(AtomicBool::new(true));
        let cancel_path = dir.path().join("cancelled.f32");
        let err_cancel = decode_audio_16k_mono_to_file_async(
            &wav_path,
            MediaFormat::Wav,
            &cancel_path,
            "/no/ffmpeg",
            &pre_cancelled,
            Duration::from_secs(10),
        )
        .await
        .unwrap_err();
        assert!(matches!(err_cancel, AudioError::Cancelled));
        assert!(!cancel_path.exists());

        // Atomic 0600 temp file creation refuses overwriting an existing file.
        let atomic_path = dir.path().join("atomic.f32");
        write_pcm_f32_file_atomic(&atomic_path, &[0.25_f32, -0.25_f32]).unwrap();
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(&atomic_path).unwrap().permissions().mode() & 0o777;
            assert_eq!(mode, 0o600, "atomic IPC PCM file must be mode 0600");
        }
        assert!(write_pcm_f32_file_atomic(&atomic_path, &[0.5_f32]).is_err());

        // Stream in 1.5s chunks (24,000) with 0.5s overlap (8,000) -> stride 16,000:
        // Chunk 0: start=0, len=24000
        // Chunk 1: start=16000, len=24000
        // Chunk 2: start=32000, len=24000 (hits exact end at 56,000 -> leaves 8,000 tail overlap)
        // Final flush: start=48000, len=8000
        let mut ranges: Vec<(u64, usize)> = Vec::new();
        let total = stream_audio_16k_chunks_async(
            &wav_path,
            MediaFormat::Wav,
            "/no/ffmpeg",
            24_000,
            8_000,
            &cancel,
            Duration::from_secs(10),
            |start, chunk, is_silent| {
                assert!(!is_silent);
                ranges.push((start, chunk.len()));
                async { Ok(()) }
            },
        )
        .await
        .unwrap();
        assert_eq!(total, 56_000);
        assert_eq!(ranges[0], (0, 24_000));
        assert_eq!(ranges[1], (16_000, 24_000));
        assert_eq!(ranges[2], (32_000, 24_000));
    }

    #[tokio::test]
    async fn native_24k_decode_and_24k_to_16k_resampler_preserve_duration_and_bandlimit() {
        let dir = tempfile::tempdir().unwrap();
        let wav24 = dir.path().join("tone24k.wav");
        // 1.5s @ 24 kHz = 36,000 samples: 440 Hz tone + 10 kHz tone
        let n24 = 36_000usize;
        let samples_24k: Vec<i16> = (0..n24)
            .map(|i| {
                let t = i as f64 / f64::from(VIBEVOICE_SAMPLE_RATE);
                let s = 0.4 * (2.0 * std::f64::consts::PI * 440.0 * t).sin();
                (s * 32767.0) as i16
            })
            .collect();
        write_pcm16_mono_wav(&wav24, VIBEVOICE_SAMPLE_RATE, &samples_24k).unwrap();

        let pcm24_path = dir.path().join("pcm24.f32");
        let cancel = Arc::new(AtomicBool::new(false));
        let shutdown = AtomicBool::new(false);
        let decoded24 = decode_audio_mono_to_file_async(
            &wav24,
            MediaFormat::Wav,
            &pcm24_path,
            VIBEVOICE_SAMPLE_RATE,
            "/no/ffmpeg",
            &cancel,
            Duration::from_secs(10),
        )
        .await
        .unwrap();
        assert_eq!(decoded24.sample_rate, VIBEVOICE_SAMPLE_RATE);
        assert_eq!(decoded24.sample_count, n24);
        assert!((decoded24.duration_sec - 1.5).abs() < 1e-6);
        assert!(!decoded24.is_silent);

        // Downsample 24 kHz -> 16 kHz for Qwen3-ForcedAligner:
        let pcm16_path = dir.path().join("align16.f32");
        let n16 = resample_pcm_f32_file_24k_to_16k(
            &pcm24_path,
            decoded24.sample_count,
            &pcm16_path,
            &cancel,
            &shutdown,
        )
        .unwrap();
        assert_eq!(n16, 24_000, "1.5s @ 16 kHz must be 24,000 samples");
        let out16 = read_pcm_f32_file(&pcm16_path, Some(n16)).unwrap();
        let rms16 = (out16.iter().map(|&x| f64::from(x) * f64::from(x)).sum::<f64>()
            / out16.len() as f64)
            .sqrt();
        assert!(
            rms16 > 0.25 && rms16 < 0.35,
            "440 Hz tone RMS after 24k->16k downsample should stay ~0.283, got {rms16}"
        );

        // Verify pure-Rust 16 kHz WAV -> 24 kHz decode works without ffmpeg too:
        let wav16 = dir.path().join("tone16k.wav");
        let s16: Vec<i16> = (0..16_000)
            .map(|i| if (i / 20) % 2 == 0 { 4000 } else { -4000 })
            .collect();
        write_pcm16_mono_wav_16k(&wav16, &s16).unwrap();
        let up24_path = dir.path().join("up24.f32");
        let dec_up = decode_audio_mono_to_file_async(
            &wav16,
            MediaFormat::Wav,
            &up24_path,
            VIBEVOICE_SAMPLE_RATE,
            "/no/ffmpeg",
            &cancel,
            Duration::from_secs(10),
        )
        .await
        .unwrap();
        assert_eq!(dec_up.sample_rate, VIBEVOICE_SAMPLE_RATE);
        assert_eq!(dec_up.sample_count, 24_000);
        assert!((dec_up.duration_sec - 1.0).abs() < 1e-6);
    }
}
