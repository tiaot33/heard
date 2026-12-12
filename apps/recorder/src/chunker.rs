use crate::meta::{
    IngestMeta, SealedSessionMetaParams, format_rfc3339_utc, hex_encode_lower, now_utc,
    parse_strict_rfc3339, sync_dir, write_atomic_file,
};
use crate::outbox::UploadState;
use anyhow::{Context, Result, bail};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::fs::{self, File, OpenOptions};
use std::io::{BufWriter, Read, Seek, SeekFrom, Write};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use time::OffsetDateTime;
use uuid::Uuid;

pub const DEFAULT_CHUNK_SECS: u32 = 60;
pub const WAV_HEADER_LEN: usize = 44;
pub const STEREO_I16_FRAME_BYTES: u64 = 4;
pub const MAX_RIFF_PCM_BYTES: u64 = (u32::MAX as u64 - 36) & !3;
pub const MAX_RIFF_PCM_FRAMES: u64 = MAX_RIFF_PCM_BYTES / STEREO_I16_FRAME_BYTES;

const STREAM_COPY_BUF_BYTES: usize = 64 * 1024;
const CHUNK_WRITER_BUF_BYTES: usize = 32 * 1024;
const CHUNK_FILE_PREFIX: &str = "chunk_";
const CHUNK_FILE_SUFFIX: &str = ".wav";
const SESSION_STATE_FILE: &str = "session.json";
const LOCK_FILE_NAME: &str = ".lock";
const STAGING_DIR_NAME: &str = "staging";
const OUTBOX_DIR_NAME: &str = "outbox";
const AUDIO_FILE_NAME: &str = "audio.wav";
const META_FILE_NAME: &str = "meta.json";
const UPLOAD_STATE_FILE_NAME: &str = "upload_state.json";

pub fn staging_root(data_dir: &Path) -> PathBuf {
    data_dir.join(STAGING_DIR_NAME)
}

pub fn outbox_root(data_dir: &Path) -> PathBuf {
    data_dir.join(OUTBOX_DIR_NAME)
}

pub fn encode_stereo_pcm16_wav_header(sample_rate_hz: u32, data_bytes: u32) -> [u8; WAV_HEADER_LEN] {
    let riff_size = if data_bytes == u32::MAX {
        u32::MAX
    } else {
        data_bytes.saturating_add(36)
    };
    let byte_rate = sample_rate_hz.saturating_mul(STEREO_I16_FRAME_BYTES as u32);

    let mut hdr = [0u8; WAV_HEADER_LEN];
    hdr[0..4].copy_from_slice(b"RIFF");
    hdr[4..8].copy_from_slice(&riff_size.to_le_bytes());
    hdr[8..12].copy_from_slice(b"WAVE");
    hdr[12..16].copy_from_slice(b"fmt ");
    hdr[16..20].copy_from_slice(&16u32.to_le_bytes());
    hdr[20..22].copy_from_slice(&1u16.to_le_bytes());
    hdr[22..24].copy_from_slice(&2u16.to_le_bytes());
    hdr[24..28].copy_from_slice(&sample_rate_hz.to_le_bytes());
    hdr[28..32].copy_from_slice(&byte_rate.to_le_bytes());
    hdr[32..34].copy_from_slice(&4u16.to_le_bytes());
    hdr[34..36].copy_from_slice(&16u16.to_le_bytes());
    hdr[36..40].copy_from_slice(b"data");
    hdr[40..44].copy_from_slice(&data_bytes.to_le_bytes());
    hdr
}

pub struct StagingLock {
    _file: File,
}

impl StagingLock {
    pub fn try_acquire(dir: &Path) -> Result<Option<Self>> {
        fs::create_dir_all(dir)
            .with_context(|| format!("failed to create staging directory {}", dir.display()))?;
        let lock_path = dir.join(LOCK_FILE_NAME);
        let file = OpenOptions::new()
            .create(true)
            .read(true)
            .write(true)
            .truncate(false)
            .open(&lock_path)
            .with_context(|| format!("failed to open lock file {}", lock_path.display()))?;

        #[cfg(unix)]
        {
            use std::os::unix::io::AsRawFd;
            // SAFETY: `file.as_raw_fd()` is a valid open file descriptor owned by `file`.
            let rc = unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) };
            if rc != 0 {
                let err = std::io::Error::last_os_error();
                if err.kind() == std::io::ErrorKind::WouldBlock
                    || err.raw_os_error() == Some(libc::EWOULDBLOCK)
                    || err.raw_os_error() == Some(libc::EAGAIN)
                {
                    return Ok(None);
                }
                return Err(err).with_context(|| {
                    format!("failed to acquire flock on {}", lock_path.display())
                });
            }
        }

        Ok(Some(Self { _file: file }))
    }
}

#[derive(Debug, Clone)]
pub struct ChunkedSessionConfig {
    pub data_dir: PathBuf,
    pub session_client_id: String,
    pub source_app: String,
    pub sample_rate_hz: u32,
    pub chunk_secs: u32,
    pub title_hint: Option<String>,
    pub tags: Vec<String>,
}

impl ChunkedSessionConfig {
    pub fn new(
        data_dir: PathBuf,
        source_app: impl Into<String>,
        sample_rate_hz: u32,
        chunk_secs: u32,
    ) -> Self {
        Self {
            data_dir,
            session_client_id: Uuid::new_v4().to_string(),
            source_app: source_app.into(),
            sample_rate_hz,
            chunk_secs: chunk_secs.max(1),
            title_hint: None,
            tags: Vec::new(),
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct StagingSessionState {
    pub session_client_id: String,
    pub source_app: String,
    pub sample_rate_hz: u32,
    pub chunk_secs: u32,
    pub started_at: String,
    pub last_updated_at: String,
    pub finalized_chunks: Vec<String>,
    pub active_chunk: Option<String>,
    pub total_finalized_frames: u64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub title_hint: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub tags: Vec<String>,
}

#[derive(Debug, Clone)]
pub struct SealedSession {
    pub session_client_id: String,
    pub outbox_dir: PathBuf,
    pub audio_path: PathBuf,
    pub meta_path: PathBuf,
    pub meta: IngestMeta,
    pub frames_written: u64,
    pub chunks_merged: usize,
}

#[derive(Debug, Default)]
pub struct RecoveryReport {
    pub recovered: Vec<SealedSession>,
    pub discarded_empty: usize,
    pub skipped_active: usize,
    pub cleaned_duplicates: usize,
}

pub struct ChunkedSessionWriter {
    data_dir: PathBuf,
    staging_dir: PathBuf,
    _lock: StagingLock,
    state: StagingSessionState,
    active_chunk_index: u32,
    active_writer: Option<BufWriter<File>>,
    active_chunk_frames: u64,
    frames_per_chunk: u64,
    flush_interval_frames: u64,
    frames_since_flush: u64,
    total_frames: u64,
}

impl ChunkedSessionWriter {
    pub fn create(cfg: ChunkedSessionConfig) -> Result<Self> {
        if cfg.sample_rate_hz < 8_000 {
            bail!(
                "sample_rate_hz must be >= 8000 for chunked recording (got {})",
                cfg.sample_rate_hz
            );
        }
        let chunk_secs = cfg.chunk_secs.max(1);
        let frames_per_chunk = u64::from(cfg.sample_rate_hz)
            .checked_mul(u64::from(chunk_secs))
            .context("chunk frame count overflow")?;
        let max_chunk_frames = MAX_RIFF_PCM_FRAMES;
        if frames_per_chunk > max_chunk_frames {
            bail!("chunk duration exceeds 4 GiB RIFF WAV limit");
        }

        let staging_dir = staging_root(&cfg.data_dir).join(&cfg.session_client_id);
        let lock = StagingLock::try_acquire(&staging_dir)?
            .with_context(|| format!("staging session {} is already locked", cfg.session_client_id))?;

        let started = format_rfc3339_utc(now_utc())?;
        let title_hint = cfg
            .title_hint
            .map(|s| s.trim().to_owned())
            .filter(|s| !s.is_empty());
        let tags: Vec<String> = cfg
            .tags
            .into_iter()
            .map(|t| t.trim().to_owned())
            .filter(|t| !t.is_empty())
            .collect();

        let first_chunk_name = chunk_file_name(0);
        let first_chunk_path = staging_dir.join(&first_chunk_name);
        let first_writer = create_chunk_wav(&first_chunk_path, cfg.sample_rate_hz)?;

        let state = StagingSessionState {
            session_client_id: cfg.session_client_id,
            source_app: cfg.source_app,
            sample_rate_hz: cfg.sample_rate_hz,
            chunk_secs,
            started_at: started.clone(),
            last_updated_at: started,
            finalized_chunks: Vec::new(),
            active_chunk: Some(first_chunk_name),
            total_finalized_frames: 0,
            title_hint,
            tags,
        };
        persist_session_state(&staging_dir, &state)?;

        Ok(Self {
            data_dir: cfg.data_dir,
            staging_dir,
            _lock: lock,
            state,
            active_chunk_index: 0,
            active_writer: Some(first_writer),
            active_chunk_frames: 0,
            frames_per_chunk,
            // Flush to OS page cache roughly once per second of audio so SIGKILL preserves recent PCM.
            flush_interval_frames: u64::from(cfg.sample_rate_hz),
            frames_since_flush: 0,
            total_frames: 0,
        })
    }

    pub fn write_frame(&mut self, left: i16, right: i16) -> Result<()> {
        if self.total_frames >= MAX_RIFF_PCM_FRAMES {
            bail!("WAV 4 GiB RIFF size limit reached");
        }
        if self.active_chunk_frames >= self.frames_per_chunk {
            self.rotate_chunk()?;
        }

        let writer = self
            .active_writer
            .as_mut()
            .context("chunk writer missing active chunk file")?;
        let mut frame = [0u8; 4];
        frame[0..2].copy_from_slice(&left.to_le_bytes());
        frame[2..4].copy_from_slice(&right.to_le_bytes());
        writer
            .write_all(&frame)
            .context("failed to write stereo PCM frame to chunk")?;

        self.active_chunk_frames += 1;
        self.total_frames += 1;
        self.frames_since_flush += 1;

        if self.frames_since_flush >= self.flush_interval_frames {
            writer
                .flush()
                .context("failed to flush buffered chunk PCM to OS")?;
            self.frames_since_flush = 0;
        }
        Ok(())
    }

    pub fn rotate_chunk(&mut self) -> Result<()> {
        let finished_name = chunk_file_name(self.active_chunk_index);
        if let Some(writer) = self.active_writer.take() {
            finalize_chunk_wav(writer, self.state.sample_rate_hz, self.active_chunk_frames)?;
        }

        self.state.finalized_chunks.push(finished_name);
        self.state.total_finalized_frames = self
            .state
            .total_finalized_frames
            .saturating_add(self.active_chunk_frames);
        self.state.last_updated_at = format_rfc3339_utc(now_utc())?;

        self.active_chunk_index = self
            .active_chunk_index
            .checked_add(1)
            .context("chunk index overflow")?;
        let next_name = chunk_file_name(self.active_chunk_index);
        let next_path = self.staging_dir.join(&next_name);
        let next_writer = create_chunk_wav(&next_path, self.state.sample_rate_hz)?;

        self.state.active_chunk = Some(next_name);
        persist_session_state(&self.staging_dir, &self.state)?;

        self.active_writer = Some(next_writer);
        self.active_chunk_frames = 0;
        self.frames_since_flush = 0;
        Ok(())
    }

    pub fn finish_and_seal(mut self) -> Result<Option<SealedSession>> {
        let current_name = chunk_file_name(self.active_chunk_index);
        if let Some(writer) = self.active_writer.take() {
            if self.active_chunk_frames > 0 {
                finalize_chunk_wav(writer, self.state.sample_rate_hz, self.active_chunk_frames)?;
                self.state.finalized_chunks.push(current_name);
                self.state.total_finalized_frames = self
                    .state
                    .total_finalized_frames
                    .saturating_add(self.active_chunk_frames);
            } else {
                drop(writer);
                let _ = fs::remove_file(self.staging_dir.join(&current_name));
            }
        }

        self.state.active_chunk = None;
        self.state.last_updated_at = format_rfc3339_utc(now_utc())?;
        persist_session_state(&self.staging_dir, &self.state)?;

        let sealed = seal_staging_dir_locked(
            &self.data_dir,
            &self.staging_dir,
            &self.state,
            now_utc(),
        )?;

        remove_staging_dir_safely(&self.staging_dir);
        Ok(sealed)
    }

    pub fn finalize_best_effort(mut self) {
        if let Some(mut writer) = self.active_writer.take() {
            let _ = writer.flush();
            if self.active_chunk_frames > 0 {
                let _ = finalize_chunk_wav(
                    writer,
                    self.state.sample_rate_hz,
                    self.active_chunk_frames,
                );
            }
        }
    }

    #[cfg(test)]
    pub fn staging_dir(&self) -> &Path {
        &self.staging_dir
    }
}

fn chunk_file_name(index: u32) -> String {
    format!("{CHUNK_FILE_PREFIX}{index:06}{CHUNK_FILE_SUFFIX}")
}

fn parse_chunk_index(file_name: &str) -> Option<u32> {
    let rest = file_name.strip_prefix(CHUNK_FILE_PREFIX)?;
    let num = rest.strip_suffix(CHUNK_FILE_SUFFIX)?;
    if num.is_empty() || !num.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    num.parse::<u32>().ok()
}

fn create_chunk_wav(path: &Path, sample_rate_hz: u32) -> Result<BufWriter<File>> {
    let file = OpenOptions::new()
        .create(true)
        .truncate(true)
        .read(true)
        .write(true)
        .open(path)
        .with_context(|| format!("failed to create chunk WAV {}", path.display()))?;
    let mut writer = BufWriter::with_capacity(CHUNK_WRITER_BUF_BYTES, file);
    let header = encode_stereo_pcm16_wav_header(sample_rate_hz, 0);
    writer
        .write_all(&header)
        .with_context(|| format!("failed to write initial header to {}", path.display()))?;
    writer
        .flush()
        .with_context(|| format!("failed to flush initial header for {}", path.display()))?;
    Ok(writer)
}

fn finalize_chunk_wav(
    mut writer: BufWriter<File>,
    sample_rate_hz: u32,
    frames_written: u64,
) -> Result<()> {
    writer.flush().context("failed to flush chunk WAV")?;
    let mut file = writer
        .into_inner()
        .map_err(|err| anyhow::anyhow!("failed to unwrap chunk BufWriter: {}", err.error()))?;
    let data_bytes_u64 = frames_written
        .checked_mul(STEREO_I16_FRAME_BYTES)
        .context("chunk byte length overflow")?;
    let data_bytes = u32::try_from(data_bytes_u64)
        .context("chunk WAV exceeded 32-bit RIFF data size limit")?;
    let header = encode_stereo_pcm16_wav_header(sample_rate_hz, data_bytes);
    file.seek(SeekFrom::Start(0))
        .context("failed to seek to chunk WAV header")?;
    file.write_all(&header)
        .context("failed to rewrite finalized chunk WAV header")?;
    file.sync_all()
        .context("failed to fsync finalized chunk WAV")?;
    Ok(())
}

fn persist_session_state(staging_dir: &Path, state: &StagingSessionState) -> Result<()> {
    let bytes = serde_json::to_vec_pretty(state).context("failed to serialize session.json")?;
    write_atomic_file(&staging_dir.join(SESSION_STATE_FILE), &bytes)
}

#[derive(Debug, Clone)]
struct WavChunkSpan {
    path: PathBuf,
    data_offset: u64,
    data_bytes: u64,
    sample_rate_hz: u32,
}

fn inspect_wav_chunk(path: &Path) -> Result<Option<WavChunkSpan>> {
    let mut file = File::open(path)
        .with_context(|| format!("failed to open chunk WAV {}", path.display()))?;
    let file_len = file
        .metadata()
        .with_context(|| format!("failed to stat chunk WAV {}", path.display()))?
        .len();
    if file_len < WAV_HEADER_LEN as u64 {
        return Ok(None);
    }

    let mut riff_hdr = [0u8; 12];
    file.read_exact(&mut riff_hdr)
        .with_context(|| format!("failed to read RIFF header from {}", path.display()))?;
    if &riff_hdr[0..4] != b"RIFF" || &riff_hdr[8..12] != b"WAVE" {
        return Ok(None);
    }
    let riff_size = u32::from_le_bytes(riff_hdr[4..8].try_into().expect("4 bytes"));

    let mut offset = 12u64;
    let mut fmt_sample_rate: Option<u32> = None;
    let mut data_span: Option<(u64, u32)> = None;

    while offset.saturating_add(8) <= file_len {
        file.seek(SeekFrom::Start(offset))?;
        let mut chunk_hdr = [0u8; 8];
        if file.read_exact(&mut chunk_hdr).is_err() {
            break;
        }
        let tag = &chunk_hdr[0..4];
        let chunk_size = u32::from_le_bytes(chunk_hdr[4..8].try_into().expect("4 bytes"));
        let payload_offset = offset + 8;

        if tag == b"fmt " {
            if chunk_size < 16 || payload_offset.saturating_add(16) > file_len {
                return Ok(None);
            }
            let mut fmt_buf = [0u8; 16];
            file.read_exact(&mut fmt_buf)?;
            let audio_format = u16::from_le_bytes(fmt_buf[0..2].try_into().expect("2 bytes"));
            let channels = u16::from_le_bytes(fmt_buf[2..4].try_into().expect("2 bytes"));
            let sample_rate = u32::from_le_bytes(fmt_buf[4..8].try_into().expect("4 bytes"));
            let bits_per_sample = u16::from_le_bytes(fmt_buf[14..16].try_into().expect("2 bytes"));
            if audio_format != 1 || channels != 2 || bits_per_sample != 16 || sample_rate < 8_000 {
                return Ok(None);
            }
            fmt_sample_rate = Some(sample_rate);
        } else if tag == b"data" {
            data_span = Some((payload_offset, chunk_size));
            break;
        }

        let padded_size = u64::from(chunk_size).saturating_add(u64::from(chunk_size & 1));
        offset = match payload_offset.checked_add(padded_size) {
            Some(next) if next > offset => next,
            _ => break,
        };
    }

    let (Some(sample_rate_hz), Some((data_offset, header_data_size))) = (fmt_sample_rate, data_span)
    else {
        return Ok(None);
    };

    let available_bytes = file_len.saturating_sub(data_offset);
    let raw_valid_bytes = if riff_size == 0
        || riff_size == u32::MAX
        || header_data_size == 0
        || header_data_size == u32::MAX
        || u64::from(header_data_size) > available_bytes
    {
        available_bytes
    } else {
        u64::from(header_data_size)
    };

    // Align down to whole 4-byte stereo 16-bit PCM frames to discard partial tail bytes after crash.
    let aligned_bytes = (raw_valid_bytes / STEREO_I16_FRAME_BYTES) * STEREO_I16_FRAME_BYTES;
    if aligned_bytes == 0 {
        return Ok(None);
    }

    Ok(Some(WavChunkSpan {
        path: path.to_path_buf(),
        data_offset,
        data_bytes: aligned_bytes,
        sample_rate_hz,
    }))
}

fn list_sorted_chunk_files(staging_dir: &Path) -> Result<Vec<PathBuf>> {
    let mut indexed = Vec::new();
    for entry in fs::read_dir(staging_dir)
        .with_context(|| format!("failed to read staging dir {}", staging_dir.display()))?
    {
        let entry = entry?;
        let name = entry.file_name();
        let Some(name_str) = name.to_str() else {
            continue;
        };
        if let Some(idx) = parse_chunk_index(name_str) {
            indexed.push((idx, entry.path()));
        }
    }
    indexed.sort_by_key(|(idx, _)| *idx);
    Ok(indexed.into_iter().map(|(_, p)| p).collect())
}

fn seal_staging_dir_locked(
    data_dir: &Path,
    staging_dir: &Path,
    state: &StagingSessionState,
    ended_at: OffsetDateTime,
) -> Result<Option<SealedSession>> {
    static SEAL_TMP_COUNTER: AtomicU64 = AtomicU64::new(0);

    let chunk_paths = list_sorted_chunk_files(staging_dir)?;
    let mut spans = Vec::new();
    let mut sample_rate_hz = state.sample_rate_hz;
    let mut total_data_bytes = 0u64;

    for path in chunk_paths {
        let Some(mut span) = inspect_wav_chunk(&path)? else {
            continue;
        };
        if sample_rate_hz < 8_000 {
            sample_rate_hz = span.sample_rate_hz;
        }
        if span.sample_rate_hz != sample_rate_hz {
            continue;
        }
        let remaining_cap = MAX_RIFF_PCM_BYTES.saturating_sub(total_data_bytes);
        if remaining_cap < STEREO_I16_FRAME_BYTES {
            break;
        }
        if span.data_bytes > remaining_cap {
            span.data_bytes = (remaining_cap / STEREO_I16_FRAME_BYTES) * STEREO_I16_FRAME_BYTES;
        }
        if span.data_bytes == 0 {
            continue;
        }
        total_data_bytes += span.data_bytes;
        spans.push(span);
    }

    if total_data_bytes == 0 || spans.is_empty() {
        return Ok(None);
    }

    let outbox_dir_root = outbox_root(data_dir);
    fs::create_dir_all(&outbox_dir_root)
        .with_context(|| format!("failed to create outbox dir {}", outbox_dir_root.display()))?;

    let final_outbox_dir = outbox_dir_root.join(&state.session_client_id);
    if final_outbox_dir.exists() {
        // Idempotent guard if a previous seal already published atomically.
        let existing_meta_bytes = fs::read(final_outbox_dir.join(META_FILE_NAME))
            .context("existing outbox session missing meta.json")?;
        let meta = IngestMeta::from_json_strict(&existing_meta_bytes)?;
        let frames_written = total_data_bytes / STEREO_I16_FRAME_BYTES;
        return Ok(Some(SealedSession {
            session_client_id: state.session_client_id.clone(),
            audio_path: final_outbox_dir.join(AUDIO_FILE_NAME),
            meta_path: final_outbox_dir.join(META_FILE_NAME),
            outbox_dir: final_outbox_dir,
            meta,
            frames_written,
            chunks_merged: spans.len(),
        }));
    }

    let seq = SEAL_TMP_COUNTER.fetch_add(1, Ordering::Relaxed);
    let tmp_dir = outbox_dir_root.join(format!(
        ".tmp-{}-{}-{seq}",
        state.session_client_id,
        std::process::id()
    ));
    fs::create_dir_all(&tmp_dir)
        .with_context(|| format!("failed to create temp outbox dir {}", tmp_dir.display()))?;

    let publish_res = (|| -> Result<SealedSession> {
        let tmp_audio_path = tmp_dir.join(AUDIO_FILE_NAME);
        let audio_file = OpenOptions::new()
            .create_new(true)
            .write(true)
            .open(&tmp_audio_path)
            .with_context(|| format!("failed to create sealed WAV {}", tmp_audio_path.display()))?;
        let mut out_writer = BufWriter::with_capacity(STREAM_COPY_BUF_BYTES, audio_file);

        let total_data_u32 = u32::try_from(total_data_bytes)
            .context("sealed WAV data bytes exceed 32-bit RIFF limit")?;
        let header = encode_stereo_pcm16_wav_header(sample_rate_hz, total_data_u32);

        let mut hasher = Sha256::new();
        hasher.update(header);
        out_writer
            .write_all(&header)
            .context("failed to write sealed WAV header")?;

        let mut copy_buf = vec![0u8; STREAM_COPY_BUF_BYTES];
        for span in &spans {
            let mut src = File::open(&span.path)
                .with_context(|| format!("failed to reopen chunk {}", span.path.display()))?;
            src.seek(SeekFrom::Start(span.data_offset))?;
            let mut remaining = span.data_bytes;
            while remaining > 0 {
                let to_read = (remaining as usize).min(copy_buf.len());
                let n = src.read(&mut copy_buf[..to_read])?;
                if n == 0 {
                    bail!(
                        "unexpected EOF while streaming chunk {} ({} bytes remaining)",
                        span.path.display(),
                        remaining
                    );
                }
                hasher.update(&copy_buf[..n]);
                out_writer.write_all(&copy_buf[..n])?;
                remaining -= n as u64;
            }
        }

        out_writer.flush().context("failed to flush sealed WAV")?;
        let audio_file = out_writer
            .into_inner()
            .map_err(|err| anyhow::anyhow!("failed to unwrap sealed WAV writer: {}", err.error()))?;
        audio_file
            .sync_all()
            .context("failed to fsync sealed WAV")?;

        let sha256 = hex_encode_lower(&hasher.finalize());
        let total_frames = total_data_bytes / STEREO_I16_FRAME_BYTES;
        let duration_ms = ((u128::from(total_frames) * 1_000) / u128::from(sample_rate_hz)) as u64;

        let started_dt = parse_strict_rfc3339(&state.started_at).unwrap_or(ended_at);
        let min_ended = started_dt + time::Duration::milliseconds(duration_ms as i64);
        let final_ended = if ended_at < min_ended {
            min_ended
        } else {
            ended_at
        };

        let meta = IngestMeta::for_sealed_desktop_session(SealedSessionMetaParams {
            session_client_id: state.session_client_id.clone(),
            source_app: state.source_app.clone(),
            sample_rate_hz,
            started_at: started_dt,
            ended_at: final_ended,
            duration_ms,
            sha256,
            title_hint: state.title_hint.clone(),
            tags: state.tags.clone(),
        })?;
        let meta_bytes = meta.to_validated_json_bytes()?;

        let tmp_meta_path = tmp_dir.join(META_FILE_NAME);
        write_file_and_sync(&tmp_meta_path, &meta_bytes)?;

        let upload_state_bytes = serde_json::to_vec_pretty(&UploadState::new_pending())
            .context("failed to serialize initial upload_state.json")?;
        let tmp_upload_state_path = tmp_dir.join(UPLOAD_STATE_FILE_NAME);
        write_file_and_sync(&tmp_upload_state_path, &upload_state_bytes)?;

        sync_dir(&tmp_dir);

        fs::rename(&tmp_dir, &final_outbox_dir).with_context(|| {
            format!(
                "failed to atomically publish outbox session {} -> {}",
                tmp_dir.display(),
                final_outbox_dir.display()
            )
        })?;
        sync_dir(&outbox_dir_root);

        Ok(SealedSession {
            session_client_id: state.session_client_id.clone(),
            audio_path: final_outbox_dir.join(AUDIO_FILE_NAME),
            meta_path: final_outbox_dir.join(META_FILE_NAME),
            outbox_dir: final_outbox_dir,
            meta,
            frames_written: total_frames,
            chunks_merged: spans.len(),
        })
    })();

    if publish_res.is_err() {
        let _ = fs::remove_dir_all(&tmp_dir);
    }

    publish_res.map(Some)
}

fn write_file_and_sync(path: &Path, bytes: &[u8]) -> Result<()> {
    let mut f = OpenOptions::new()
        .create_new(true)
        .write(true)
        .open(path)
        .with_context(|| format!("failed to create {}", path.display()))?;
    f.write_all(bytes)
        .with_context(|| format!("failed to write {}", path.display()))?;
    f.sync_all()
        .with_context(|| format!("failed to fsync {}", path.display()))?;
    Ok(())
}

fn remove_staging_dir_safely(staging_dir: &Path) {
    let _ = fs::remove_dir_all(staging_dir);
}

pub fn recover_incomplete_sessions(data_dir: &Path) -> Result<RecoveryReport> {
    let mut report = RecoveryReport::default();
    let root = staging_root(data_dir);
    if !root.exists() {
        return Ok(report);
    }

    let mut entries = Vec::new();
    for entry in fs::read_dir(&root)
        .with_context(|| format!("failed to read staging root {}", root.display()))?
    {
        let entry = entry?;
        if entry.file_type()?.is_dir() {
            entries.push(entry.path());
        }
    }
    entries.sort();

    for session_dir in entries {
        let Some(dir_name) = session_dir.file_name().and_then(|s| s.to_str()) else {
            continue;
        };
        if dir_name.starts_with('.') {
            continue;
        }

        let Some(_lock) = StagingLock::try_acquire(&session_dir)? else {
            report.skipped_active += 1;
            continue;
        };

        let existing_outbox = outbox_root(data_dir).join(dir_name);
        if existing_outbox.join(AUDIO_FILE_NAME).is_file()
            && existing_outbox.join(META_FILE_NAME).is_file()
        {
            remove_staging_dir_safely(&session_dir);
            report.cleaned_duplicates += 1;
            continue;
        }

        let state = load_or_reconstruct_staging_state(&session_dir, dir_name)?;
        let ended_at = parse_strict_rfc3339(&state.last_updated_at).unwrap_or_else(|_| now_utc());

        match seal_staging_dir_locked(data_dir, &session_dir, &state, ended_at)? {
            Some(sealed) => {
                remove_staging_dir_safely(&session_dir);
                report.recovered.push(sealed);
            }
            None => {
                remove_staging_dir_safely(&session_dir);
                report.discarded_empty += 1;
            }
        }
    }

    Ok(report)
}

fn load_or_reconstruct_staging_state(
    session_dir: &Path,
    dir_name: &str,
) -> Result<StagingSessionState> {
    let state_path = session_dir.join(SESSION_STATE_FILE);
    if let Ok(bytes) = fs::read(&state_path)
        && let Ok(parsed) = serde_json::from_slice::<StagingSessionState>(&bytes)
    {
        return Ok(parsed);
    }

    // Reconstruct minimal metadata from chunks on disk if session.json was never written or corrupted.
    let mut sample_rate_hz = 48_000u32;
    let chunks = list_sorted_chunk_files(session_dir)?;
    for chunk in &chunks {
        if let Ok(Some(span)) = inspect_wav_chunk(chunk) {
            sample_rate_hz = span.sample_rate_hz;
            break;
        }
    }

    let now_str = format_rfc3339_utc(now_utc())?;
    let session_client_id = if Uuid::parse_str(dir_name).is_ok() {
        dir_name.to_owned()
    } else {
        Uuid::new_v4().to_string()
    };

    Ok(StagingSessionState {
        session_client_id,
        source_app: "unknown".to_owned(),
        sample_rate_hz,
        chunk_secs: DEFAULT_CHUNK_SECS,
        started_at: now_str.clone(),
        last_updated_at: now_str,
        finalized_chunks: Vec::new(),
        active_chunk: None,
        total_finalized_frames: 0,
        title_hint: None,
        tags: Vec::new(),
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use hound::WavReader;
    use std::f64::consts::TAU;

    fn temp_data_dir(label: &str) -> PathBuf {
        static DIR_COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = DIR_COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "heard-chunker-test-{}-{}-{id}",
            std::process::id(),
            label
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    fn compute_file_sha256(path: &Path) -> String {
        let mut f = File::open(path).unwrap();
        let mut hasher = Sha256::new();
        let mut buf = [0u8; 64 * 1024];
        loop {
            let n = f.read(&mut buf).unwrap();
            if n == 0 {
                break;
            }
            hasher.update(&buf[..n]);
        }
        hex_encode_lower(&hasher.finalize())
    }

    #[test]
    fn sixty_second_chunk_rotation_preserves_continuous_multi_minute_sine_with_zero_sample_loss() {
        let data_dir = temp_data_dir("zero-gap-60s");
        // Use 8 kHz with real 60-second chunks (480,000 frames/chunk) across 3 rotations (185 seconds = 1,480,000 frames).
        let sample_rate = 8_000u32;
        let chunk_secs = 60u32;
        let total_frames = (sample_rate as usize) * 185;
        let freq_left = 440.0f64;
        let freq_right = 880.0f64;

        let mut cfg = ChunkedSessionConfig::new(data_dir.clone(), "zoom", sample_rate, chunk_secs);
        cfg.title_hint = Some("Rotation Continuity Test".to_owned());
        cfg.tags = vec!["continuity".to_owned()];

        let mut writer = ChunkedSessionWriter::create(cfg).unwrap();
        let mut expected_left = Vec::with_capacity(total_frames);
        let mut expected_right = Vec::with_capacity(total_frames);

        for i in 0..total_frames {
            let t = i as f64 / f64::from(sample_rate);
            let l = ((TAU * freq_left * t).sin() * 20_000.0).round() as i16;
            let r = ((TAU * freq_right * t).sin() * 15_000.0).round() as i16;
            expected_left.push(l);
            expected_right.push(r);
            writer.write_frame(l, r).unwrap();
        }

        // Verify 4 chunk files exist in staging (0, 1, 2 finalized + 3 active) before seal.
        let staged_chunks = list_sorted_chunk_files(writer.staging_dir()).unwrap();
        assert_eq!(staged_chunks.len(), 4);

        let sealed = writer.finish_and_seal().unwrap().expect("should seal");
        assert_eq!(sealed.chunks_merged, 4);
        assert_eq!(sealed.frames_written, total_frames as u64);
        assert_eq!(sealed.meta.duration_ms, Some(185_000));
        assert_eq!(sealed.meta.chunk_index, Some(0));
        assert_eq!(sealed.meta.is_final_chunk, Some(true));
        assert_eq!(sealed.meta.sha256, compute_file_sha256(&sealed.audio_path));
        assert!(
            !staging_root(&data_dir)
                .join(&sealed.session_client_id)
                .exists(),
            "staging dir must be cleaned up after atomic publish"
        );

        let mut reader = WavReader::open(&sealed.audio_path).unwrap();
        let spec = reader.spec();
        assert_eq!(spec.channels, 2);
        assert_eq!(spec.sample_rate, sample_rate);
        assert_eq!(spec.bits_per_sample, 16);

        let samples: Vec<i16> = reader.samples::<i16>().map(|s| s.unwrap()).collect();
        assert_eq!(samples.len(), total_frames * 2);

        // Verify bit-for-bit exactness across every single frame, especially at all 3 chunk boundaries!
        for i in 0..total_frames {
            assert_eq!(
                samples[i * 2],
                expected_left[i],
                "left channel mismatch at frame {i}"
            );
            assert_eq!(
                samples[i * 2 + 1],
                expected_right[i],
                "right channel mismatch at frame {i}"
            );
        }

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn simulated_sigkill_crash_recovery_merges_finalized_and_unfinalized_truncated_chunks() {
        let data_dir = temp_data_dir("sigkill-recovery");
        let session_id = Uuid::new_v4().to_string();
        let stage_dir = staging_root(&data_dir).join(&session_id);
        fs::create_dir_all(&stage_dir).unwrap();

        let sample_rate = 16_000u32;
        let mut expected_frames: Vec<(i16, i16)> = Vec::new();

        // Chunk 0: cleanly finalized (1000 frames).
        {
            let mut w = create_chunk_wav(&stage_dir.join("chunk_000000.wav"), sample_rate).unwrap();
            for i in 0..1_000i16 {
                let l = i;
                let r = -i;
                expected_frames.push((l, r));
                w.write_all(&l.to_le_bytes()).unwrap();
                w.write_all(&r.to_le_bytes()).unwrap();
            }
            finalize_chunk_wav(w, sample_rate, 1_000).unwrap();
        }

        // Chunk 1: cleanly finalized (1000 frames).
        {
            let mut w = create_chunk_wav(&stage_dir.join("chunk_000001.wav"), sample_rate).unwrap();
            for i in 1_000..2_000i16 {
                let l = i;
                let r = -i;
                expected_frames.push((l, r));
                w.write_all(&l.to_le_bytes()).unwrap();
                w.write_all(&r.to_le_bytes()).unwrap();
            }
            finalize_chunk_wav(w, sample_rate, 1_000).unwrap();
        }

        // Chunk 2: simulated SIGKILL with 0xFFFFFFFF RIFF/data header + 500 full frames + 3 trailing partial bytes.
        {
            let mut f = File::create(stage_dir.join("chunk_000002.wav")).unwrap();
            let unfinalized_hdr = encode_stereo_pcm16_wav_header(sample_rate, u32::MAX);
            f.write_all(&unfinalized_hdr).unwrap();
            for i in 2_000..2_500i16 {
                let l = i;
                let r = -i;
                expected_frames.push((l, r));
                f.write_all(&l.to_le_bytes()).unwrap();
                f.write_all(&r.to_le_bytes()).unwrap();
            }
            // Write 3 partial trailing bytes that must be aligned down & discarded.
            f.write_all(&[0xAA, 0xBB, 0xCC]).unwrap();
            f.sync_all().unwrap();
        }

        // Chunk 3: simulated SIGKILL with 0-sized unfinalized data header + 250 full frames + 1 trailing byte.
        {
            let mut f = File::create(stage_dir.join("chunk_000003.wav")).unwrap();
            let zero_hdr = encode_stereo_pcm16_wav_header(sample_rate, 0);
            f.write_all(&zero_hdr).unwrap();
            for i in 2_500..2_750i16 {
                let l = i;
                let r = -i;
                expected_frames.push((l, r));
                f.write_all(&l.to_le_bytes()).unwrap();
                f.write_all(&r.to_le_bytes()).unwrap();
            }
            f.write_all(&[0xDD]).unwrap();
            f.sync_all().unwrap();
        }

        // Also create an empty crashed session (0 valid frames) that must be removed cleanly.
        let empty_id = Uuid::new_v4().to_string();
        let empty_dir = staging_root(&data_dir).join(&empty_id);
        fs::create_dir_all(&empty_dir).unwrap();
        fs::write(
            empty_dir.join("chunk_000000.wav"),
            encode_stereo_pcm16_wav_header(sample_rate, 0),
        )
        .unwrap();

        // Also create a live locked session that MUST be skipped!
        let live_cfg = ChunkedSessionConfig::new(data_dir.clone(), "feishu", sample_rate, 60);
        let live_id = live_cfg.session_client_id.clone();
        let mut live_writer = ChunkedSessionWriter::create(live_cfg).unwrap();
        live_writer.write_frame(42, -42).unwrap();

        // Write session.json for the crashed session.
        let now_str = format_rfc3339_utc(now_utc()).unwrap();
        let state = StagingSessionState {
            session_client_id: session_id.clone(),
            source_app: "tencent_meeting".to_owned(),
            sample_rate_hz: sample_rate,
            chunk_secs: 60,
            started_at: now_str.clone(),
            last_updated_at: now_str,
            finalized_chunks: vec!["chunk_000000.wav".to_owned(), "chunk_000001.wav".to_owned()],
            active_chunk: Some("chunk_000002.wav".to_owned()),
            total_finalized_frames: 2_000,
            title_hint: Some("Recovered Call".to_owned()),
            tags: vec!["crash-test".to_owned()],
        };
        persist_session_state(&stage_dir, &state).unwrap();

        let report = recover_incomplete_sessions(&data_dir).unwrap();
        assert_eq!(report.recovered.len(), 1);
        assert_eq!(report.discarded_empty, 1);
        assert_eq!(report.skipped_active, 1);
        assert!(!stage_dir.exists());
        assert!(!empty_dir.exists());
        assert!(staging_root(&data_dir).join(&live_id).exists());

        let recovered = &report.recovered[0];
        assert_eq!(recovered.session_client_id, session_id);
        assert_eq!(recovered.chunks_merged, 4);
        assert_eq!(recovered.frames_written, 2_750);
        assert_eq!(
            recovered.meta.sha256,
            compute_file_sha256(&recovered.audio_path)
        );
        let disk_meta_bytes = fs::read(&recovered.meta_path).unwrap();
        let parsed_meta = IngestMeta::from_json_strict(&disk_meta_bytes).unwrap();
        assert_eq!(parsed_meta.source_app.as_deref(), Some("tencent_meeting"));
        assert_eq!(parsed_meta.title_hint.as_deref(), Some("Recovered Call"));

        let mut reader = WavReader::open(&recovered.audio_path).unwrap();
        let samples: Vec<i16> = reader.samples::<i16>().map(|s| s.unwrap()).collect();
        assert_eq!(samples.len(), expected_frames.len() * 2);
        for (i, &(el, er)) in expected_frames.iter().enumerate() {
            assert_eq!((samples[i * 2], samples[i * 2 + 1]), (el, er));
        }

        drop(live_writer);
        let _ = fs::remove_dir_all(&data_dir);
    }
}
