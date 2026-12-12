use crate::cli::{AudioCodec, RecorderConfig};
use crate::encoder::{
    AUDIO_FILE_OGG, AUDIO_FILE_WAV, CODEC_OGG_OPUS, DEFAULT_OPUS_BITRATE_BPS, HashingWriter,
    OggOpusStreamEncoder, audio_file_name, audio_file_name_for_meta_codec, validate_ogg_opus_file,
};
use crate::meta::{
    IngestMeta, SealedSessionMetaParams, format_rfc3339_utc, hex_encode_lower, now_utc,
    parse_strict_rfc3339, sync_dir, write_atomic_file,
};
use crate::outbox::{OutboxSessionLock, UploadState};
use anyhow::{Context, Result, bail};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::collections::BTreeSet;
use std::fmt;
use std::fs::{self, File, OpenOptions};
use std::io::{BufWriter, Read, Seek, SeekFrom, Write};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use time::OffsetDateTime;
use uuid::Uuid;

#[derive(Debug, Clone, Copy)]
pub struct RiffCapacityLimitError;

impl fmt::Display for RiffCapacityLimitError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("WAV 4 GiB RIFF size limit reached")
    }
}

impl std::error::Error for RiffCapacityLimitError {}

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

#[derive(Debug)]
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
    pub audio_codec: AudioCodec,
    pub title_hint: Option<String>,
    pub tags: Vec<String>,
    pub started_at_override: Option<OffsetDateTime>,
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
            audio_codec: AudioCodec::Wav,
            title_hint: None,
            tags: Vec::new(),
            started_at_override: None,
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct StagingSessionState {
    pub session_client_id: String,
    pub source_app: String,
    pub sample_rate_hz: u32,
    pub chunk_secs: u32,
    #[serde(default)]
    pub audio_codec: AudioCodec,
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

/// A finalized staging session whose active chunk WAV and `session.json` have
/// already been flushed to disk, ready to be compressed and atomically
/// published into `outbox/` on a background thread while keeping `StagingLock`
/// held so concurrent crash recovery skips it.
#[derive(Debug)]
pub struct StagedSessionForSeal {
    data_dir: PathBuf,
    staging_dir: PathBuf,
    _lock: StagingLock,
    state: StagingSessionState,
    ended_at: OffsetDateTime,
}

impl StagedSessionForSeal {
    pub fn session_client_id(&self) -> &str {
        &self.state.session_client_id
    }

    pub fn audio_codec(&self) -> AudioCodec {
        self.state.audio_codec
    }

    pub fn seal(self) -> Result<Option<SealedSession>> {
        let outbox_dir_root = outbox_root(&self.data_dir);
        let Some(_outbox_lock) =
            OutboxSessionLock::try_acquire_session(&outbox_dir_root, &self.state.session_client_id)?
        else {
            bail!(
                "outbox session {} is currently locked; preserving staging dir",
                self.state.session_client_id
            );
        };

        let sealed = seal_staging_dir_locked_with_wav_cap(
            &self.data_dir,
            &self.staging_dir,
            &self.state,
            self.ended_at,
            MAX_RIFF_PCM_BYTES,
            false,
        )?;

        remove_staging_dir_safely(&self.staging_dir);
        Ok(sealed)
    }
}

#[derive(Debug, Default)]
pub struct RecoveryReport {
    pub recovered: Vec<SealedSession>,
    pub discarded_empty: usize,
    pub skipped_active: usize,
    pub cleaned_duplicates: usize,
    pub quarantined_corrupt_outbox: usize,
    pub cleaned_orphan_tmps: usize,
    pub errors: Vec<String>,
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
        if Uuid::parse_str(&cfg.session_client_id).is_err() {
            bail!(
                "session_client_id must be a valid UUID (got {:?})",
                cfg.session_client_id
            );
        }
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

        let now = now_utc();
        let started_dt = cfg.started_at_override.unwrap_or(now);
        let started = format_rfc3339_utc(started_dt)?;
        let updated = format_rfc3339_utc(now)?;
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
            audio_codec: cfg.audio_codec,
            started_at: started,
            last_updated_at: updated,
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
            flush_interval_frames: u64::from(cfg.sample_rate_hz),
            frames_since_flush: 0,
            total_frames: 0,
        })
    }

    pub fn write_frame(&mut self, left: i16, right: i16) -> Result<()> {
        if self.state.audio_codec == AudioCodec::Wav && self.total_frames >= MAX_RIFF_PCM_FRAMES {
            return Err(anyhow::Error::new(RiffCapacityLimitError));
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

    /// Finalizes the active WAV chunk and `session.json` in a few milliseconds
    /// without running final WAV merge or Ogg Opus compression yet.
    ///
    /// The returned [`StagedSessionForSeal`] retains the exclusive
    /// [`StagingLock`] until [`StagedSessionForSeal::seal`] finishes.
    pub fn finish_staging_for_seal(mut self) -> Result<StagedSessionForSeal> {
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

        let ended_at = now_utc();
        self.state.active_chunk = None;
        self.state.last_updated_at = format_rfc3339_utc(ended_at)?;
        persist_session_state(&self.staging_dir, &self.state)?;

        Ok(StagedSessionForSeal {
            data_dir: self.data_dir,
            staging_dir: self.staging_dir,
            _lock: self._lock,
            state: self.state,
            ended_at,
        })
    }

    pub fn finish_and_seal(self) -> Result<Option<SealedSession>> {
        self.finish_staging_for_seal()?.seal()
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

    pub fn audio_codec(&self) -> AudioCodec {
        self.state.audio_codec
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

fn compute_file_sha256_streaming(path: &Path) -> Result<String> {
    let mut f =
        File::open(path).with_context(|| format!("failed to open {} for SHA-256", path.display()))?;
    let mut hasher = Sha256::new();
    let mut buf = [0u8; STREAM_COPY_BUF_BYTES];
    loop {
        let n = f
            .read(&mut buf)
            .with_context(|| format!("failed to read {} for SHA-256", path.display()))?;
        if n == 0 {
            break;
        }
        hasher.update(&buf[..n]);
    }
    Ok(hex_encode_lower(&hasher.finalize()))
}

fn verify_valid_outbox_session(
    outbox_dir: &Path,
    expected_session_id: &str,
) -> Result<(IngestMeta, PathBuf)> {
    let meta_path = outbox_dir.join(META_FILE_NAME);
    if !meta_path.is_file() {
        bail!("existing outbox session missing {}", META_FILE_NAME);
    }
    let meta_bytes = fs::read(&meta_path)
        .with_context(|| format!("failed to read {}", meta_path.display()))?;
    let meta = IngestMeta::from_json_strict(&meta_bytes)
        .with_context(|| format!("invalid meta.json in {}", outbox_dir.display()))?;
    meta.validate_desktop_outbox_invariants()?;
    if meta.session_client_id.as_deref() != Some(expected_session_id) {
        bail!(
            "outbox meta session_client_id {:?} does not match expected {:?}",
            meta.session_client_id,
            expected_session_id
        );
    }

    let audio_file_name = audio_file_name_for_meta_codec(meta.codec.as_deref());
    let opposite_audio_file = if audio_file_name == AUDIO_FILE_OGG {
        AUDIO_FILE_WAV
    } else {
        AUDIO_FILE_OGG
    };
    if outbox_dir.join(opposite_audio_file).exists() {
        bail!(
            "existing outbox session {} contains unexpected sibling audio file {}",
            outbox_dir.display(),
            opposite_audio_file
        );
    }
    let audio_path = outbox_dir.join(audio_file_name);
    if !audio_path.is_file() {
        bail!("existing outbox session missing {}", audio_file_name);
    }
    let audio_len = fs::metadata(&audio_path)
        .with_context(|| format!("failed to stat {}", audio_path.display()))?
        .len();

    if matches!(meta.codec.as_deref(), Some(CODEC_OGG_OPUS) | Some("opus")) {
        if audio_len == 0 {
            bail!("existing outbox audio {} is empty", audio_path.display());
        }
        validate_ogg_opus_file(&audio_path).with_context(|| {
            format!(
                "existing outbox audio {} is not a valid stereo Ogg Opus file",
                audio_path.display()
            )
        })?;
    } else {
        if audio_len <= WAV_HEADER_LEN as u64 {
            bail!(
                "existing outbox audio {} is empty or truncated ({audio_len} bytes)",
                audio_path.display()
            );
        }
        if inspect_wav_chunk(&audio_path)?.is_none() {
            bail!(
                "existing outbox audio {} is not a valid non-empty stereo 16-bit WAV",
                audio_path.display()
            );
        }
    }

    let actual_sha = compute_file_sha256_streaming(&audio_path)?;
    if actual_sha != meta.sha256 {
        bail!(
            "outbox audio SHA-256 mismatch (expected {}, got {})",
            meta.sha256,
            actual_sha
        );
    }
    Ok((meta, audio_path))
}

fn quarantine_corrupt_outbox_dir(
    outbox_dir_root: &Path,
    bad_dir: &Path,
    session_id: &str,
) -> Result<PathBuf> {
    static QUARANTINE_SEQ: AtomicU64 = AtomicU64::new(0);
    let seq = QUARANTINE_SEQ.fetch_add(1, Ordering::Relaxed);
    let ts_ms = now_utc().unix_timestamp_nanos() / 1_000_000;
    let mut quarantine_dir =
        outbox_dir_root.join(format!(".corrupt-{session_id}-{ts_ms}-{seq}"));
    let mut attempt = 0u32;
    while quarantine_dir.exists() {
        attempt += 1;
        quarantine_dir =
            outbox_dir_root.join(format!(".corrupt-{session_id}-{ts_ms}-{seq}-{attempt}"));
    }
    fs::rename(bad_dir, &quarantine_dir).with_context(|| {
        format!(
            "failed to quarantine corrupt outbox dir {} -> {}",
            bad_dir.display(),
            quarantine_dir.display()
        )
    })?;
    sync_dir(outbox_dir_root);
    Ok(quarantine_dir)
}

fn cleanup_tmp_outbox_dirs_for_session(outbox_dir_root: &Path, session_id: &str) -> usize {
    let Ok(entries) = fs::read_dir(outbox_dir_root) else {
        return 0;
    };
    let prefix = format!(".tmp-{session_id}-");
    let mut removed = 0usize;
    for entry in entries.flatten() {
        let Some(name) = entry.file_name().to_str().map(str::to_owned) else {
            continue;
        };
        if name.starts_with(&prefix) && fs::remove_dir_all(entry.path()).is_ok() {
            removed += 1;
        }
    }
    if removed > 0 {
        sync_dir(outbox_dir_root);
    }
    removed
}

fn parse_tmp_outbox_dir_name(name: &str) -> Option<(String, u32)> {
    let rest = name.strip_prefix(".tmp-")?;
    let (before_seq, _seq_str) = rest.rsplit_once('-')?;
    let (session_id, pid_str) = before_seq.rsplit_once('-')?;
    if session_id.is_empty() {
        return None;
    }
    let pid = pid_str.parse::<u32>().ok()?;
    Some((session_id.to_owned(), pid))
}

#[cfg(unix)]
fn is_process_alive(pid: u32) -> bool {
    let Ok(pid_t) = libc::pid_t::try_from(pid) else {
        return false;
    };
    if pid_t <= 0 {
        return false;
    }
    // SAFETY: `kill(pid, 0)` checks process existence without sending a signal.
    let rc = unsafe { libc::kill(pid_t, 0) };
    if rc == 0 {
        return true;
    }
    std::io::Error::last_os_error().raw_os_error() == Some(libc::EPERM)
}

#[cfg(not(unix))]
fn is_process_alive(pid: u32) -> bool {
    pid == std::process::id()
}

fn cleanup_orphaned_tmp_outbox_dirs(data_dir: &Path) -> usize {
    let outbox_dir_root = outbox_root(data_dir);
    let Ok(entries) = fs::read_dir(&outbox_dir_root) else {
        return 0;
    };
    let mut removed = 0usize;
    for entry in entries.flatten() {
        let Some(name) = entry.file_name().to_str().map(str::to_owned) else {
            continue;
        };
        let Some((session_id, pid)) = parse_tmp_outbox_dir_name(&name) else {
            continue;
        };
        let stage_dir = staging_root(data_dir).join(&session_id);
        let can_remove = if stage_dir.exists() {
            matches!(StagingLock::try_acquire(&stage_dir), Ok(Some(_)))
        } else {
            pid != std::process::id() && !is_process_alive(pid)
        };
        if can_remove && fs::remove_dir_all(entry.path()).is_ok() {
            removed += 1;
        }
    }
    if removed > 0 {
        sync_dir(&outbox_dir_root);
    }
    removed
}

fn seal_staging_dir_locked_with_wav_cap(
    data_dir: &Path,
    staging_dir: &Path,
    state: &StagingSessionState,
    ended_at: OffsetDateTime,
    max_wav_pcm_bytes: u64,
    allow_overflow_upgrade_to_opus: bool,
) -> Result<Option<SealedSession>> {
    static SEAL_TMP_COUNTER: AtomicU64 = AtomicU64::new(0);

    let chunk_paths = list_sorted_chunk_files(staging_dir)?;
    let mut spans = Vec::new();
    let mut total_data_bytes = 0u64;
    for path in chunk_paths {
        if let Some(span) = inspect_wav_chunk(&path)? {
            total_data_bytes = total_data_bytes
                .checked_add(span.data_bytes)
                .context("total staged PCM byte count overflow")?;
            spans.push(span);
        }
    }

    if total_data_bytes == 0 || spans.is_empty() {
        return Ok(None);
    }

    let distinct_rates: BTreeSet<u32> = spans.iter().map(|s| s.sample_rate_hz).collect();
    if distinct_rates.len() > 1 {
        bail!(
            "conflicting WAV chunk sample rates in staging session {}: {:?}; preserving staging dir",
            state.session_client_id,
            distinct_rates
        );
    }
    let sample_rate_hz = *distinct_rates
        .iter()
        .next()
        .expect("non-empty spans has a sample rate");
    if state.sample_rate_hz != sample_rate_hz {
        eprintln!(
            "recovery: warning: staging session {} session.json sample_rate_hz={} disagreed with WAV chunk headers ({}Hz); using WAV header rate",
            state.session_client_id, state.sample_rate_hz, sample_rate_hz
        );
    }

    let mut effective_codec = state.audio_codec;
    if effective_codec == AudioCodec::Wav && total_data_bytes > max_wav_pcm_bytes {
        if allow_overflow_upgrade_to_opus {
            eprintln!(
                "recovery: warning: reconstructed staging session {} has {} PCM bytes (> {} byte WAV RIFF cap); upgrading recovery codec to ogg_opus to avoid truncation",
                state.session_client_id, total_data_bytes, max_wav_pcm_bytes
            );
            effective_codec = AudioCodec::OggOpus;
        } else {
            bail!(
                "staging session {} has {} PCM bytes exceeding WAV RIFF cap ({} bytes); refusing to truncate and preserving staging dir",
                state.session_client_id,
                total_data_bytes,
                max_wav_pcm_bytes
            );
        }
    }

    let outbox_dir_root = outbox_root(data_dir);
    fs::create_dir_all(&outbox_dir_root)
        .with_context(|| format!("failed to create outbox dir {}", outbox_dir_root.display()))?;

    let final_outbox_dir = outbox_dir_root.join(&state.session_client_id);
    if final_outbox_dir.exists() {
        match verify_valid_outbox_session(&final_outbox_dir, &state.session_client_id) {
            Ok((meta, audio_path)) => {
                let frames_written = total_data_bytes / STEREO_I16_FRAME_BYTES;
                return Ok(Some(SealedSession {
                    session_client_id: state.session_client_id.clone(),
                    audio_path,
                    meta_path: final_outbox_dir.join(META_FILE_NAME),
                    outbox_dir: final_outbox_dir,
                    meta,
                    frames_written,
                    chunks_merged: spans.len(),
                }));
            }
            Err(err) => {
                let quarantined = quarantine_corrupt_outbox_dir(
                    &outbox_dir_root,
                    &final_outbox_dir,
                    &state.session_client_id,
                )?;
                eprintln!(
                    "recovery: warning: quarantined invalid outbox dir {} -> {} ({err:#}); re-sealing from staging",
                    final_outbox_dir.display(),
                    quarantined.display()
                );
            }
        }
    }

    let seq = SEAL_TMP_COUNTER.fetch_add(1, Ordering::Relaxed);
    let tmp_dir = outbox_dir_root.join(format!(
        ".tmp-{}-{}-{seq}",
        state.session_client_id,
        std::process::id()
    ));
    fs::create_dir_all(&tmp_dir)
        .with_context(|| format!("failed to create temp outbox dir {}", tmp_dir.display()))?;

    let out_audio_file_name = audio_file_name(effective_codec);
    let publish_res = (|| -> Result<SealedSession> {
        let tmp_audio_path = tmp_dir.join(out_audio_file_name);
        let sha256 = match effective_codec {
            AudioCodec::Wav => {
                stream_seal_wav(&tmp_audio_path, sample_rate_hz, total_data_bytes, &spans)?
            }
            AudioCodec::OggOpus => {
                stream_seal_ogg_opus(&tmp_audio_path, sample_rate_hz, &spans)?
            }
        };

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
            codec: effective_codec,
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
            audio_path: final_outbox_dir.join(out_audio_file_name),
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

fn stream_seal_wav(
    tmp_audio_path: &Path,
    sample_rate_hz: u32,
    total_data_bytes: u64,
    spans: &[WavChunkSpan],
) -> Result<String> {
    let audio_file = OpenOptions::new()
        .create_new(true)
        .write(true)
        .open(tmp_audio_path)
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
    for span in spans {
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
    Ok(hex_encode_lower(&hasher.finalize()))
}

fn stream_seal_ogg_opus(
    tmp_audio_path: &Path,
    sample_rate_hz: u32,
    spans: &[WavChunkSpan],
) -> Result<String> {
    let audio_file = OpenOptions::new()
        .create_new(true)
        .write(true)
        .open(tmp_audio_path)
        .with_context(|| {
            format!(
                "failed to create sealed Ogg Opus {}",
                tmp_audio_path.display()
            )
        })?;
    let buffered = BufWriter::with_capacity(STREAM_COPY_BUF_BYTES, audio_file);
    let hashing = HashingWriter::new(buffered);
    let mut encoder = OggOpusStreamEncoder::new(hashing, sample_rate_hz, DEFAULT_OPUS_BITRATE_BPS)?;

    let mut copy_buf = vec![0u8; STREAM_COPY_BUF_BYTES];
    for span in spans {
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
            encoder.write_pcm16_le_bytes(&copy_buf[..n])?;
            remaining -= n as u64;
        }
    }

    let (hashing, _stats) = encoder.finish()?;
    let (buffered, sha256) = hashing
        .into_inner_and_sha256()
        .context("failed to flush sealed Ogg Opus writer")?;
    let audio_file = buffered.into_inner().map_err(|err| {
        anyhow::anyhow!("failed to unwrap sealed Ogg Opus writer: {}", err.error())
    })?;
    audio_file
        .sync_all()
        .context("failed to fsync sealed Ogg Opus")?;
    Ok(sha256)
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

enum SingleRecoveryOutcome {
    SkippedActive,
    CleanedDuplicate { cleaned_tmps: usize },
    Recovered {
        sealed: Box<SealedSession>,
        quarantined: usize,
        cleaned_tmps: usize,
    },
    DiscardedEmpty {
        quarantined: usize,
        cleaned_tmps: usize,
    },
}

fn recover_single_staging_session(
    data_dir: &Path,
    session_dir: &Path,
    dir_name: &str,
) -> Result<SingleRecoveryOutcome> {
    if Uuid::parse_str(dir_name).is_err() {
        bail!(
            "staging directory {:?} is not a valid UUID session_client_id; preserving",
            dir_name
        );
    }

    let Some(_lock) = StagingLock::try_acquire(session_dir)? else {
        return Ok(SingleRecoveryOutcome::SkippedActive);
    };

    let outbox_dir_root = outbox_root(data_dir);
    let Some(_outbox_lock) = OutboxSessionLock::try_acquire_session(&outbox_dir_root, dir_name)?
    else {
        return Ok(SingleRecoveryOutcome::SkippedActive);
    };

    let cleaned_tmps = cleanup_tmp_outbox_dirs_for_session(&outbox_dir_root, dir_name);

    let mut quarantined = 0usize;
    let existing_outbox = outbox_dir_root.join(dir_name);
    if existing_outbox.exists() {
        match verify_valid_outbox_session(&existing_outbox, dir_name) {
            Ok(_) => {
                remove_staging_dir_safely(session_dir);
                return Ok(SingleRecoveryOutcome::CleanedDuplicate { cleaned_tmps });
            }
            Err(err) => {
                let q_path =
                    quarantine_corrupt_outbox_dir(&outbox_dir_root, &existing_outbox, dir_name)?;
                quarantined += 1;
                eprintln!(
                    "recovery: warning: quarantined invalid outbox dir {} -> {} ({err:#}); re-sealing from staging",
                    existing_outbox.display(),
                    q_path.display()
                );
            }
        }
    }

    let (state, reconstructed) = load_or_reconstruct_staging_state(data_dir, session_dir, dir_name)?;
    let ended_at = parse_strict_rfc3339(&state.last_updated_at).unwrap_or_else(|_| now_utc());

    match seal_staging_dir_locked_with_wav_cap(
        data_dir,
        session_dir,
        &state,
        ended_at,
        MAX_RIFF_PCM_BYTES,
        reconstructed,
    )? {
        Some(sealed) => {
            remove_staging_dir_safely(session_dir);
            Ok(SingleRecoveryOutcome::Recovered {
                sealed: Box::new(sealed),
                quarantined,
                cleaned_tmps,
            })
        }
        None => {
            remove_staging_dir_safely(session_dir);
            Ok(SingleRecoveryOutcome::DiscardedEmpty {
                quarantined,
                cleaned_tmps,
            })
        }
    }
}

pub fn recover_incomplete_sessions(data_dir: &Path) -> Result<RecoveryReport> {
    let mut report = RecoveryReport::default();
    let root = staging_root(data_dir);

    if root.exists() {
        let mut entries = Vec::new();
        for entry_res in fs::read_dir(&root)
            .with_context(|| format!("failed to read staging root {}", root.display()))?
        {
            match entry_res {
                Ok(entry) => match entry.file_type() {
                    Ok(ft) if ft.is_dir() => entries.push(entry.path()),
                    Ok(_) => {}
                    Err(err) => {
                        let msg = format!(
                            "failed to stat staging entry {}: {err}",
                            entry.path().display()
                        );
                        eprintln!("recovery: warning: {msg}");
                        report.errors.push(msg);
                    }
                },
                Err(err) => {
                    let msg = format!("failed to read staging directory entry: {err}");
                    eprintln!("recovery: warning: {msg}");
                    report.errors.push(msg);
                }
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

            match recover_single_staging_session(data_dir, &session_dir, dir_name) {
                Ok(SingleRecoveryOutcome::SkippedActive) => {
                    report.skipped_active += 1;
                }
                Ok(SingleRecoveryOutcome::CleanedDuplicate { cleaned_tmps }) => {
                    report.cleaned_duplicates += 1;
                    report.cleaned_orphan_tmps += cleaned_tmps;
                }
                Ok(SingleRecoveryOutcome::Recovered {
                    sealed,
                    quarantined,
                    cleaned_tmps,
                }) => {
                    report.recovered.push(*sealed);
                    report.quarantined_corrupt_outbox += quarantined;
                    report.cleaned_orphan_tmps += cleaned_tmps;
                }
                Ok(SingleRecoveryOutcome::DiscardedEmpty {
                    quarantined,
                    cleaned_tmps,
                }) => {
                    report.discarded_empty += 1;
                    report.quarantined_corrupt_outbox += quarantined;
                    report.cleaned_orphan_tmps += cleaned_tmps;
                }
                Err(err) => {
                    let msg = format!(
                        "failed to recover staging session {} (preserving staging dir): {err:#}",
                        session_dir.display()
                    );
                    eprintln!("recovery: warning: {msg}");
                    report.errors.push(msg);
                }
            }
        }
    }

    report.cleaned_orphan_tmps += cleanup_orphaned_tmp_outbox_dirs(data_dir);
    Ok(report)
}

fn load_or_reconstruct_staging_state(
    data_dir: &Path,
    session_dir: &Path,
    dir_name: &str,
) -> Result<(StagingSessionState, bool)> {
    let state_path = session_dir.join(SESSION_STATE_FILE);
    if let Ok(bytes) = fs::read(&state_path)
        && let Ok(parsed) = serde_json::from_slice::<StagingSessionState>(&bytes)
    {
        if parsed.session_client_id != dir_name {
            bail!(
                "staging session.json session_client_id {:?} does not match staging directory {:?}; preserving",
                parsed.session_client_id,
                dir_name
            );
        }
        return Ok((parsed, false));
    }

    let chunks = list_sorted_chunk_files(session_dir)?;
    let mut sample_rate_hz: Option<u32> = None;
    let mut total_data_bytes = 0u64;
    let mut latest_mtime: Option<OffsetDateTime> = None;

    for chunk in &chunks {
        if let Some(span) = inspect_wav_chunk(chunk)? {
            if sample_rate_hz.is_none() {
                sample_rate_hz = Some(span.sample_rate_hz);
            }
            if sample_rate_hz == Some(span.sample_rate_hz) {
                total_data_bytes = total_data_bytes.saturating_add(span.data_bytes);
            }
            if let Ok(meta) = fs::metadata(chunk)
                && let Ok(modified) = meta.modified()
            {
                let dt = OffsetDateTime::from(modified);
                latest_mtime = Some(match latest_mtime {
                    Some(prev) if prev >= dt => prev,
                    _ => dt,
                });
            }
        }
    }

    let effective_rate = sample_rate_hz.unwrap_or(48_000);
    let total_frames = total_data_bytes / STEREO_I16_FRAME_BYTES;
    let duration_ms = ((u128::from(total_frames) * 1_000) / u128::from(effective_rate)) as u64;

    let now = now_utc();
    let ended_dt = match latest_mtime {
        Some(mtime) if mtime <= now => mtime,
        _ => now,
    };
    let started_dt = ended_dt - time::Duration::milliseconds(duration_ms as i64);

    let started_str = format_rfc3339_utc(started_dt)?;
    let ended_str = format_rfc3339_utc(ended_dt)?;
    let session_client_id = dir_name.to_owned();

    if total_frames > 0 {
        eprintln!(
            "recovery: warning: reconstructed missing/corrupt session.json for {session_client_id} from chunk mtime (started_at={started_str}, ended_at={ended_str}, duration_ms={duration_ms})"
        );
    }

    let fallback_codec = RecorderConfig::load(data_dir)
        .map(|cfg| cfg.audio_codec)
        .unwrap_or_default();

    Ok((
        StagingSessionState {
            session_client_id,
            source_app: "unknown".to_owned(),
            sample_rate_hz: effective_rate,
            chunk_secs: DEFAULT_CHUNK_SECS,
            audio_codec: fallback_codec,
            started_at: started_str,
            last_updated_at: ended_str,
            finalized_chunks: Vec::new(),
            active_chunk: None,
            total_finalized_frames: 0,
            title_hint: None,
            tags: Vec::new(),
        },
        true,
    ))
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
            f.write_all(&[0xAA, 0xBB, 0xCC]).unwrap();
            f.sync_all().unwrap();
        }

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

        let empty_id = Uuid::new_v4().to_string();
        let empty_dir = staging_root(&data_dir).join(&empty_id);
        fs::create_dir_all(&empty_dir).unwrap();
        fs::write(
            empty_dir.join("chunk_000000.wav"),
            encode_stereo_pcm16_wav_header(sample_rate, 0),
        )
        .unwrap();

        let live_cfg = ChunkedSessionConfig::new(data_dir.clone(), "feishu", sample_rate, 60);
        let live_id = live_cfg.session_client_id.clone();
        let mut live_writer = ChunkedSessionWriter::create(live_cfg).unwrap();
        live_writer.write_frame(42, -42).unwrap();

        let now_str = format_rfc3339_utc(now_utc()).unwrap();
        let state = StagingSessionState {
            session_client_id: session_id.clone(),
            source_app: "tencent_meeting".to_owned(),
            sample_rate_hz: sample_rate,
            chunk_secs: 60,
            audio_codec: AudioCodec::Wav,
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

    fn write_test_chunk(path: &Path, sample_rate: u32, frames: usize) {
        let mut w = create_chunk_wav(path, sample_rate).unwrap();
        for i in 0..frames {
            let l = (i % 10_000) as i16;
            let r = -l;
            w.write_all(&l.to_le_bytes()).unwrap();
            w.write_all(&r.to_le_bytes()).unwrap();
        }
        finalize_chunk_wav(w, sample_rate, frames as u64).unwrap();
    }

    fn seed_staging_session(
        data_dir: &Path,
        session_id: &str,
        sample_rate: u32,
        frames: usize,
        state_rate_override: Option<u32>,
    ) -> PathBuf {
        let stage_dir = staging_root(data_dir).join(session_id);
        fs::create_dir_all(&stage_dir).unwrap();
        write_test_chunk(&stage_dir.join("chunk_000000.wav"), sample_rate, frames);
        let now_str = format_rfc3339_utc(now_utc()).unwrap();
        let state = StagingSessionState {
            session_client_id: session_id.to_owned(),
            source_app: "zoom".to_owned(),
            sample_rate_hz: state_rate_override.unwrap_or(sample_rate),
            chunk_secs: 60,
            audio_codec: AudioCodec::Wav,
            started_at: now_str.clone(),
            last_updated_at: now_str,
            finalized_chunks: vec!["chunk_000000.wav".to_owned()],
            active_chunk: None,
            total_finalized_frames: frames as u64,
            title_hint: Some("Intact".to_owned()),
            tags: vec![],
        };
        persist_session_state(&stage_dir, &state).unwrap();
        stage_dir
    }

    #[test]
    fn recovery_quarantines_partial_zero_corrupt_or_hash_mismatched_outbox_and_reseals_from_staging() {
        for case in [
            "missing_audio",
            "zero_audio",
            "hash_mismatch",
            "missing_meta",
            "corrupt_meta",
            "valid_pair",
        ] {
            let data_dir = temp_data_dir(&format!("dup-{case}"));
            let sid = Uuid::new_v4().to_string();

            let stage_dir = seed_staging_session(&data_dir, &sid, 16_000, 1_600, None);
            let initial_report = recover_incomplete_sessions(&data_dir).unwrap();
            assert_eq!(initial_report.recovered.len(), 1);
            let expected_sha = initial_report.recovered[0].meta.sha256.clone();

            let _ = seed_staging_session(&data_dir, &sid, 16_000, 1_600, None);
            let ob_dir = outbox_root(&data_dir).join(&sid);
            match case {
                "missing_audio" => fs::remove_file(ob_dir.join("audio.wav")).unwrap(),
                "zero_audio" => fs::write(ob_dir.join("audio.wav"), b"").unwrap(),
                "hash_mismatch" => {
                    let mut bytes = fs::read(ob_dir.join("audio.wav")).unwrap();
                    let last = bytes.len() - 1;
                    bytes[last] ^= 0xFF;
                    fs::write(ob_dir.join("audio.wav"), bytes).unwrap();
                }
                "missing_meta" => fs::remove_file(ob_dir.join("meta.json")).unwrap(),
                "corrupt_meta" => fs::write(ob_dir.join("meta.json"), b"{bad json").unwrap(),
                "valid_pair" => {}
                _ => unreachable!(),
            }

            let report = recover_incomplete_sessions(&data_dir).unwrap();
            assert!(report.errors.is_empty(), "case {case} unexpected errors: {:?}", report.errors);
            assert!(!stage_dir.exists(), "case {case} should clean staging after seal/verify");
            assert!(
                ob_dir.join("audio.wav").is_file(),
                "case {case} must end with valid outbox audio.wav"
            );
            assert_eq!(
                compute_file_sha256(&ob_dir.join("audio.wav")),
                expected_sha,
                "case {case} must preserve intact original audio SHA-256"
            );
            let parsed_meta =
                IngestMeta::from_json_strict(&fs::read(ob_dir.join("meta.json")).unwrap()).unwrap();
            assert_eq!(parsed_meta.sha256, expected_sha);

            if case == "valid_pair" {
                assert_eq!(report.cleaned_duplicates, 1);
                assert_eq!(report.quarantined_corrupt_outbox, 0);
            } else {
                assert_eq!(report.recovered.len(), 1, "case {case} must re-seal from staging");
                assert_eq!(report.quarantined_corrupt_outbox, 1, "case {case} must quarantine bad outbox");
            }

            let _ = fs::remove_dir_all(&data_dir);
        }
    }

    #[test]
    fn recovery_cleans_up_orphaned_tmp_outbox_dirs_from_interrupted_seal() {
        let data_dir = temp_data_dir("orphan-tmp");
        let sid = Uuid::new_v4().to_string();
        let _stage = seed_staging_session(&data_dir, &sid, 16_000, 800, None);

        let ob_root = outbox_root(&data_dir);
        fs::create_dir_all(&ob_root).unwrap();
        let stale_tmp = ob_root.join(format!(".tmp-{sid}-999999-0"));
        fs::create_dir_all(&stale_tmp).unwrap();
        fs::write(stale_tmp.join("audio.wav"), vec![0u8; 4096]).unwrap();

        let dead_sid = Uuid::new_v4().to_string();
        let dead_tmp = ob_root.join(format!(".tmp-{dead_sid}-999999-0"));
        fs::create_dir_all(&dead_tmp).unwrap();
        fs::write(dead_tmp.join("audio.wav"), vec![0u8; 2048]).unwrap();

        let report = recover_incomplete_sessions(&data_dir).unwrap();
        assert_eq!(report.recovered.len(), 1);
        assert!(!stale_tmp.exists(), "interrupted seal .tmp dir must be removed");
        assert!(!dead_tmp.exists(), "dead-pid orphan .tmp dir must be removed");
        assert!(report.cleaned_orphan_tmps >= 2);

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[cfg(unix)]
    #[test]
    fn recovery_isolates_unreadable_chunk_and_still_recovers_healthy_sessions() {
        use std::os::unix::fs::PermissionsExt;

        let data_dir = temp_data_dir("unreadable-chunk");
        let bad_sid = Uuid::new_v4().to_string();
        let good_sid = Uuid::new_v4().to_string();
        let bad_stage = seed_staging_session(&data_dir, &bad_sid, 16_000, 800, None);
        let good_stage = seed_staging_session(&data_dir, &good_sid, 16_000, 800, None);

        let bad_chunk = bad_stage.join("chunk_000000.wav");
        fs::set_permissions(&bad_chunk, fs::Permissions::from_mode(0o000)).unwrap();

        let report = recover_incomplete_sessions(&data_dir).unwrap();

        fs::set_permissions(&bad_chunk, fs::Permissions::from_mode(0o644)).unwrap();

        assert_eq!(report.recovered.len(), 1);
        assert_eq!(report.recovered[0].session_client_id, good_sid);
        assert_eq!(report.errors.len(), 1);
        assert!(bad_stage.exists(), "unreadable staging dir must be preserved untouched");
        assert!(!good_stage.exists(), "healthy staging dir must be recovered and cleaned");

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn recovery_infers_rate_when_session_json_rate_is_stale_and_preserves_conflicting_chunks() {
        let data_dir = temp_data_dir("stale-rate");
        let stale_sid = Uuid::new_v4().to_string();
        let stale_stage = seed_staging_session(&data_dir, &stale_sid, 48_000, 4_800, Some(44_100));

        let conflict_sid = Uuid::new_v4().to_string();
        let conflict_stage = seed_staging_session(&data_dir, &conflict_sid, 48_000, 1_000, None);
        write_test_chunk(&conflict_stage.join("chunk_000001.wav"), 16_000, 1_000);

        let report = recover_incomplete_sessions(&data_dir).unwrap();
        assert_eq!(report.recovered.len(), 1);
        assert_eq!(report.recovered[0].session_client_id, stale_sid);
        assert_eq!(report.recovered[0].meta.sample_rate_hz, Some(48_000));
        assert_eq!(report.recovered[0].frames_written, 4_800);
        assert!(!stale_stage.exists());

        assert_eq!(report.errors.len(), 1);
        assert!(
            conflict_stage.exists(),
            "conflicting WAV chunk rates must preserve staging instead of deleting as empty"
        );
        assert_eq!(report.discarded_empty, 0);

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn recovery_without_session_json_backdates_timestamps_from_chunk_mtime_not_future() {
        let data_dir = temp_data_dir("missing-session-json");
        let sid = Uuid::new_v4().to_string();
        let stage_dir = staging_root(&data_dir).join(&sid);
        fs::create_dir_all(&stage_dir).unwrap();

        let chunk_path = stage_dir.join("chunk_000000.wav");
        write_test_chunk(&chunk_path, 8_000, 80_000);

        let before_recovery = now_utc();
        let report = recover_incomplete_sessions(&data_dir).unwrap();
        let after_recovery = now_utc();
        assert_eq!(report.recovered.len(), 1);

        let meta = &report.recovered[0].meta;
        assert_eq!(meta.duration_ms, Some(10_000));
        let started = parse_strict_rfc3339(&meta.started_at).unwrap();
        let ended = parse_strict_rfc3339(meta.ended_at.as_deref().unwrap()).unwrap();
        assert!(
            ended <= after_recovery + time::Duration::seconds(1),
            "recovered ended_at ({ended}) must not extend into the future past now ({after_recovery})"
        );
        let span_ms = (ended - started).whole_milliseconds();
        assert_eq!(span_ms, 10_000);
        assert!(
            started <= before_recovery - time::Duration::seconds(9),
            "started_at ({started}) should be backdated by ~10s before ended_at ({ended})"
        );

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn ogg_opus_sealing_and_wav_fallback_produce_valid_audio_meta_and_sha256() {
        let data_dir = temp_data_dir("ogg-and-wav-fallback");
        let sample_rate = 48_000u32;
        let chunk_secs = 1u32;
        let total_frames = (sample_rate as usize) * 2 + 500;

        let mut opus_cfg =
            ChunkedSessionConfig::new(data_dir.clone(), "zoom", sample_rate, chunk_secs);
        opus_cfg.audio_codec = AudioCodec::OggOpus;
        opus_cfg.title_hint = Some("Opus Multi-Chunk".to_owned());
        opus_cfg.tags = vec!["opus".to_owned()];

        let mut writer = ChunkedSessionWriter::create(opus_cfg).unwrap();
        for i in 0..total_frames {
            let t = i as f64 / f64::from(sample_rate);
            let l = ((TAU * 440.0 * t).sin() * 18_000.0).round() as i16;
            writer.write_frame(l, 0).unwrap();
        }
        assert_eq!(list_sorted_chunk_files(writer.staging_dir()).unwrap().len(), 3);

        let sealed_ogg = writer.finish_and_seal().unwrap().expect("should seal ogg");
        assert_eq!(
            sealed_ogg.audio_path.file_name().and_then(|n| n.to_str()),
            Some("audio.ogg")
        );
        assert_eq!(sealed_ogg.meta.codec.as_deref(), Some("ogg_opus"));
        assert_eq!(sealed_ogg.chunks_merged, 3);
        assert_eq!(sealed_ogg.frames_written, total_frames as u64);
        assert_eq!(
            sealed_ogg.meta.sha256,
            compute_file_sha256(&sealed_ogg.audio_path)
        );
        validate_ogg_opus_file(&sealed_ogg.audio_path).unwrap();
        let ogg_len = fs::metadata(&sealed_ogg.audio_path).unwrap().len();
        let raw_wav_len = 44 + (total_frames as u64) * 4;
        assert!(
            ogg_len * 10 < raw_wav_len,
            "expected Ogg Opus ({ogg_len} B) to be < 10% of raw WAV ({raw_wav_len} B)"
        );

        // Verify AudioCodec::Wav fallback remains supported alongside OggOpus in the same data_dir
        let mut wav_cfg =
            ChunkedSessionConfig::new(data_dir.clone(), "feishu", sample_rate, chunk_secs);
        wav_cfg.audio_codec = AudioCodec::Wav;
        let mut wav_writer = ChunkedSessionWriter::create(wav_cfg).unwrap();
        for i in 0..4_800i16 {
            wav_writer.write_frame(i, -i).unwrap();
        }
        let sealed_wav = wav_writer.finish_and_seal().unwrap().expect("should seal wav");
        assert_eq!(
            sealed_wav.audio_path.file_name().and_then(|n| n.to_str()),
            Some("audio.wav")
        );
        assert_eq!(sealed_wav.meta.codec.as_deref(), Some("wav"));
        assert_eq!(
            sealed_wav.meta.sha256,
            compute_file_sha256(&sealed_wav.audio_path)
        );

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn simulated_sigkill_crash_recovery_seals_into_ogg_opus_and_quarantines_corrupt_ogg() {
        let data_dir = temp_data_dir("sigkill-ogg-recovery");
        let sid = Uuid::new_v4().to_string();
        let stage_dir = staging_root(&data_dir).join(&sid);
        fs::create_dir_all(&stage_dir).unwrap();

        let sample_rate = 16_000u32;
        write_test_chunk(&stage_dir.join("chunk_000000.wav"), sample_rate, 16_000);

        // Simulate SIGKILL mid-write on chunk_000001.wav (unfinalized header + trailing partial bytes)
        {
            let mut f = File::create(stage_dir.join("chunk_000001.wav")).unwrap();
            f.write_all(&encode_stereo_pcm16_wav_header(sample_rate, u32::MAX))
                .unwrap();
            for i in 0..8_000i16 {
                f.write_all(&i.to_le_bytes()).unwrap();
                f.write_all(&0i16.to_le_bytes()).unwrap();
            }
            f.write_all(&[0xDE, 0xAD, 0xBE]).unwrap();
            f.sync_all().unwrap();
        }

        let now_str = format_rfc3339_utc(now_utc()).unwrap();
        let state = StagingSessionState {
            session_client_id: sid.clone(),
            source_app: "tencent_meeting".to_owned(),
            sample_rate_hz: sample_rate,
            chunk_secs: 60,
            audio_codec: AudioCodec::OggOpus,
            started_at: now_str.clone(),
            last_updated_at: now_str,
            finalized_chunks: vec!["chunk_000000.wav".to_owned()],
            active_chunk: Some("chunk_000001.wav".to_owned()),
            total_finalized_frames: 16_000,
            title_hint: Some("SIGKILL Ogg Recovery".to_owned()),
            tags: vec!["crash".to_owned()],
        };
        persist_session_state(&stage_dir, &state).unwrap();

        let report = recover_incomplete_sessions(&data_dir).unwrap();
        assert!(report.errors.is_empty());
        assert_eq!(report.recovered.len(), 1);
        assert!(!stage_dir.exists());

        let recovered = &report.recovered[0];
        assert_eq!(recovered.session_client_id, sid);
        assert_eq!(recovered.chunks_merged, 2);
        assert_eq!(recovered.frames_written, 24_000);
        assert_eq!(recovered.meta.codec.as_deref(), Some("ogg_opus"));
        assert_eq!(
            recovered.audio_path.file_name().and_then(|n| n.to_str()),
            Some("audio.ogg")
        );
        let expected_sha = compute_file_sha256(&recovered.audio_path);
        assert_eq!(recovered.meta.sha256, expected_sha);
        validate_ogg_opus_file(&recovered.audio_path).unwrap();

        // Now corrupt outbox audio.ogg while staging reappears and confirm quarantine + re-seal
        fs::create_dir_all(&stage_dir).unwrap();
        write_test_chunk(&stage_dir.join("chunk_000000.wav"), sample_rate, 16_000);
        persist_session_state(&stage_dir, &state).unwrap();

        let mut bad_bytes = fs::read(&recovered.audio_path).unwrap();
        bad_bytes.truncate(bad_bytes.len() / 2);
        fs::write(&recovered.audio_path, &bad_bytes).unwrap();

        let report2 = recover_incomplete_sessions(&data_dir).unwrap();
        assert!(report2.errors.is_empty());
        assert_eq!(report2.quarantined_corrupt_outbox, 1);
        assert_eq!(report2.recovered.len(), 1);
        validate_ogg_opus_file(&report2.recovered[0].audio_path).unwrap();
        assert_eq!(
            report2.recovered[0].meta.sha256,
            compute_file_sha256(&report2.recovered[0].audio_path)
        );

        // Dual sibling audio files (audio.ogg + stale audio.wav) must also quarantine & re-seal cleanly
        fs::create_dir_all(&stage_dir).unwrap();
        write_test_chunk(&stage_dir.join("chunk_000000.wav"), sample_rate, 16_000);
        persist_session_state(&stage_dir, &state).unwrap();
        fs::write(
            outbox_root(&data_dir).join(&sid).join("audio.wav"),
            encode_stereo_pcm16_wav_header(sample_rate, 0),
        )
        .unwrap();

        let report3 = recover_incomplete_sessions(&data_dir).unwrap();
        assert!(report3.errors.is_empty());
        assert_eq!(report3.quarantined_corrupt_outbox, 1);
        assert_eq!(report3.recovered.len(), 1);
        assert!(outbox_root(&data_dir).join(&sid).join("audio.ogg").is_file());
        assert!(!outbox_root(&data_dir).join(&sid).join("audio.wav").exists());

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn recovery_upgrades_reconstructed_overflow_to_ogg_opus_and_preserves_explicit_wav_overflow() {
        let data_dir = temp_data_dir("wav-cap-overflow");
        let sample_rate = 16_000u32;
        let frames = 2_000usize; // 8,000 PCM bytes (> small synthetic 1,024-byte cap)

        // Case 1: Reconstructed state (missing session.json, fallback codec = Wav) exceeding WAV cap
        // must upgrade to OggOpus and preserve 100% of frames without truncation.
        let sid_reconstructed = Uuid::new_v4().to_string();
        let stage_reconstructed = staging_root(&data_dir).join(&sid_reconstructed);
        fs::create_dir_all(&stage_reconstructed).unwrap();
        write_test_chunk(
            &stage_reconstructed.join("chunk_000000.wav"),
            sample_rate,
            frames,
        );
        let (reconstructed_state, was_reconstructed) =
            load_or_reconstruct_staging_state(&data_dir, &stage_reconstructed, &sid_reconstructed)
                .unwrap();
        assert!(was_reconstructed);
        assert_eq!(reconstructed_state.audio_codec, AudioCodec::Wav);

        let sealed = seal_staging_dir_locked_with_wav_cap(
            &data_dir,
            &stage_reconstructed,
            &reconstructed_state,
            now_utc(),
            1_024,
            true,
        )
        .unwrap()
        .expect("reconstructed overflow should upgrade to Ogg Opus");
        assert_eq!(sealed.meta.codec.as_deref(), Some("ogg_opus"));
        assert_eq!(sealed.frames_written, frames as u64);
        assert_eq!(
            sealed.audio_path.file_name().and_then(|n| n.to_str()),
            Some("audio.ogg")
        );
        validate_ogg_opus_file(&sealed.audio_path).unwrap();

        // Case 2: Explicit Wav state exceeding WAV cap must return Err and NOT truncate/publish.
        let sid_explicit = Uuid::new_v4().to_string();
        let stage_explicit =
            seed_staging_session(&data_dir, &sid_explicit, sample_rate, frames, None);
        let (explicit_state, was_reconstructed_2) =
            load_or_reconstruct_staging_state(&data_dir, &stage_explicit, &sid_explicit).unwrap();
        assert!(!was_reconstructed_2);
        let err = seal_staging_dir_locked_with_wav_cap(
            &data_dir,
            &stage_explicit,
            &explicit_state,
            now_utc(),
            1_024,
            false,
        )
        .unwrap_err();
        assert!(
            format!("{err:#}").contains("exceeding WAV RIFF cap"),
            "unexpected error: {err:#}"
        );
        assert!(
            stage_explicit.exists(),
            "explicit WAV overflow must preserve staging dir"
        );
        assert!(
            !outbox_root(&data_dir).join(&sid_explicit).exists(),
            "explicit WAV overflow must not publish truncated outbox"
        );

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn recovery_skips_session_when_outbox_upload_lock_is_held() {
        let data_dir = temp_data_dir("outbox-lock-race");
        let sid = Uuid::new_v4().to_string();
        let stage_dir = seed_staging_session(&data_dir, &sid, 16_000, 1_600, None);

        // Seed an existing (even corrupt) outbox dir for the same session and hold its
        // external OutboxSessionLock as an active uploader would.
        let ob_root = outbox_root(&data_dir);
        let ob_dir = ob_root.join(&sid);
        fs::create_dir_all(&ob_dir).unwrap();
        fs::write(ob_dir.join("audio.wav"), b"corrupt-in-flight").unwrap();
        fs::write(ob_dir.join("meta.json"), b"{}").unwrap();

        let upload_lock = OutboxSessionLock::try_acquire(&ob_dir)
            .unwrap()
            .expect("uploader lock must acquire");

        let report = recover_incomplete_sessions(&data_dir).unwrap();
        assert_eq!(report.skipped_active, 1);
        assert_eq!(report.quarantined_corrupt_outbox, 0);
        assert!(report.recovered.is_empty());
        assert!(stage_dir.exists(), "staging must wait while upload lock is held");
        assert!(
            ob_dir.join("audio.wav").is_file(),
            "in-flight outbox dir must not be quarantined while locked by uploader"
        );

        drop(upload_lock);

        let report2 = recover_incomplete_sessions(&data_dir).unwrap();
        assert_eq!(report2.quarantined_corrupt_outbox, 1);
        assert_eq!(report2.recovered.len(), 1);
        assert!(!stage_dir.exists());

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn recovery_rejects_mismatched_session_json_id_and_non_uuid_dir_preserving_staging() {
        let data_dir = temp_data_dir("mismatched-sid");
        let dir_sid = Uuid::new_v4().to_string();
        let victim_sid = Uuid::new_v4().to_string();

        // Seed valid victim outbox entry that must not be touched by mismatched staging.
        let victim_stage = seed_staging_session(&data_dir, &victim_sid, 16_000, 1_600, None);
        let r0 = recover_incomplete_sessions(&data_dir).unwrap();
        assert_eq!(r0.recovered.len(), 1);
        assert!(!victim_stage.exists());
        let victim_sha = r0.recovered[0].meta.sha256.clone();

        // Create staging/<dir_sid> whose session.json claims victim_sid.
        let spoof_stage = staging_root(&data_dir).join(&dir_sid);
        fs::create_dir_all(&spoof_stage).unwrap();
        write_test_chunk(&spoof_stage.join("chunk_000000.wav"), 16_000, 800);
        let now_str = format_rfc3339_utc(now_utc()).unwrap();
        let spoof_state = StagingSessionState {
            session_client_id: victim_sid.clone(),
            source_app: "zoom".to_owned(),
            sample_rate_hz: 16_000,
            chunk_secs: 60,
            audio_codec: AudioCodec::OggOpus,
            started_at: now_str.clone(),
            last_updated_at: now_str,
            finalized_chunks: vec!["chunk_000000.wav".to_owned()],
            active_chunk: None,
            total_finalized_frames: 800,
            title_hint: None,
            tags: vec![],
        };
        persist_session_state(&spoof_stage, &spoof_state).unwrap();

        // Also create a non-UUID staging directory.
        let non_uuid_stage = staging_root(&data_dir).join("not-a-uuid-dir");
        fs::create_dir_all(&non_uuid_stage).unwrap();
        write_test_chunk(&non_uuid_stage.join("chunk_000000.wav"), 16_000, 400);

        let report = recover_incomplete_sessions(&data_dir).unwrap();
        assert_eq!(report.recovered.len(), 0);
        assert_eq!(report.errors.len(), 2);
        assert!(spoof_stage.exists(), "mismatched staging dir must be preserved");
        assert!(
            non_uuid_stage.exists(),
            "non-UUID staging dir must be preserved"
        );
        assert_eq!(
            compute_file_sha256(&outbox_root(&data_dir).join(&victim_sid).join("audio.wav")),
            victim_sha,
            "victim outbox entry must remain untouched"
        );

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn deferred_staging_finalize_holds_lock_against_recovery_until_background_seal_completes() {
        let data_dir = temp_data_dir("deferred-seal");
        let mut cfg = ChunkedSessionConfig::new(data_dir.clone(), "zoom", 16_000, 60);
        cfg.audio_codec = AudioCodec::OggOpus;
        let sid = cfg.session_client_id.clone();

        let mut writer = ChunkedSessionWriter::create(cfg).unwrap();
        for i in 0..8_000i16 {
            writer.write_frame(i, -i).unwrap();
        }
        let staged = writer.finish_staging_for_seal().unwrap();
        assert_eq!(staged.session_client_id(), sid);

        // Concurrent recovery must skip this session while StagedSessionForSeal owns StagingLock.
        let r_during = recover_incomplete_sessions(&data_dir).unwrap();
        assert_eq!(r_during.skipped_active, 1);
        assert!(r_during.recovered.is_empty());

        let sealed = staged.seal().unwrap().expect("background seal must succeed");
        assert_eq!(sealed.session_client_id, sid);
        assert_eq!(sealed.meta.codec.as_deref(), Some("ogg_opus"));
        assert!(!staging_root(&data_dir).join(&sid).exists());
        validate_ogg_opus_file(&sealed.audio_path).unwrap();

        let _ = fs::remove_dir_all(&data_dir);
    }
}
