use crate::chunker::outbox_root;
use crate::encoder::{AUDIO_FILE_OGG, CODEC_OGG_OPUS};
use crate::meta::{
    IngestMeta, format_rfc3339_utc, hex_encode_lower, now_utc, parse_strict_rfc3339,
    read_file_retry_windows, sync_dir, write_atomic_file, write_atomic_file_with_mode,
};
use crate::uploader::classify_safe_error_summary;
use anyhow::{Context, Result};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::fs::{self, File, OpenOptions};
use std::io::{self, Read};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::Duration;
use time::OffsetDateTime;

const META_FILE_NAME: &str = "meta.json";
const UPLOAD_STATE_FILE_NAME: &str = "upload_state.json";
const UPLOAD_RECEIPT_FILE_NAME: &str = "upload_receipt.json";
const RECENT_UPLOADS_FILE_NAME: &str = "recent_uploads.json";
const MAX_RECENT_UPLOADS: usize = 20;
const LEGACY_UPLOAD_LOCK_FILE_NAME: &str = ".upload.lock";
const SESSION_LOCKS_DIR_NAME: &str = ".locks";
const UPLOADED_DIR_NAME: &str = "uploaded";

fn path_identity(path: &Path) -> Option<(u64, u64)> {
    #[cfg(unix)]
    {
        use std::os::unix::fs::MetadataExt;
        fs::metadata(path).ok().map(|m| (m.dev(), m.ino()))
    }
    #[cfg(not(unix))]
    {
        let _ = path;
        None
    }
}

fn validate_session_client_id(session_id: &str) -> Result<()> {
    if session_id.is_empty()
        || session_id.starts_with('.')
        || session_id.contains('/')
        || session_id.contains('\\')
        || session_id.contains("..")
        || session_id.contains('\0')
    {
        anyhow::bail!("invalid outbox session_id: {:?}", session_id);
    }
    Ok(())
}

pub struct OutboxSessionLock {
    _file: File,
}

impl OutboxSessionLock {
    /// Acquires a non-moving exclusive flock at `<outbox_root>/.locks/<session_id>.lock`.
    /// Shared by both the uploader and crash recovery so an outbox directory cannot be
    /// quarantined or replaced while an upload of the same session is in flight.
    pub fn try_acquire_session(outbox_root: &Path, session_id: &str) -> Result<Option<Self>> {
        validate_session_client_id(session_id)?;

        let locks_dir = outbox_root.join(SESSION_LOCKS_DIR_NAME);
        fs::create_dir_all(&locks_dir)
            .with_context(|| format!("failed to create outbox lock dir {}", locks_dir.display()))?;
        let lock_path = locks_dir.join(format!("{session_id}.lock"));
        let file = OpenOptions::new()
            .create(true)
            .read(true)
            .write(true)
            .truncate(false)
            .open(&lock_path)
            .with_context(|| format!("failed to open lock file {}", lock_path.display()))?;

        #[cfg(unix)]
        {
            use std::os::unix::fs::MetadataExt;
            use std::os::unix::io::AsRawFd;

            // SAFETY: `file.as_raw_fd()` is a valid open file descriptor owned by `file`.
            let rc = unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) };
            if rc != 0 {
                let err = io::Error::last_os_error();
                if err.kind() == io::ErrorKind::WouldBlock
                    || err.raw_os_error() == Some(libc::EWOULDBLOCK)
                    || err.raw_os_error() == Some(libc::EAGAIN)
                {
                    return Ok(None);
                }
                return Err(err).with_context(|| {
                    format!("failed to acquire flock on {}", lock_path.display())
                });
            }

            let fd_meta = match file.metadata() {
                Ok(m) => m,
                Err(_) => return Ok(None),
            };
            let path_meta = match fs::metadata(&lock_path) {
                Ok(m) => m,
                Err(err) if err.kind() == io::ErrorKind::NotFound => return Ok(None),
                Err(err) => {
                    return Err(err).with_context(|| {
                        format!("failed to verify lock file {}", lock_path.display())
                    });
                }
            };
            if fd_meta.dev() != path_meta.dev() || fd_meta.ino() != path_meta.ino() {
                return Ok(None);
            }
        }

        #[cfg(windows)]
        {
            use std::os::windows::io::AsRawHandle;
            use windows::Win32::Foundation::{ERROR_LOCK_VIOLATION, HANDLE};
            use windows::Win32::Storage::FileSystem::{
                LOCKFILE_EXCLUSIVE_LOCK, LOCKFILE_FAIL_IMMEDIATELY, LockFileEx,
            };
            use windows::Win32::System::IO::OVERLAPPED;

            let mut overlapped = OVERLAPPED::default();
            // SAFETY: `file.as_raw_handle()` is a valid open Win32 file handle owned by `file`,
            // and `overlapped` is zero-initialized on the stack.
            let res = unsafe {
                LockFileEx(
                    HANDLE(file.as_raw_handle()),
                    LOCKFILE_EXCLUSIVE_LOCK | LOCKFILE_FAIL_IMMEDIATELY,
                    Some(0),
                    1,
                    0,
                    &mut overlapped,
                )
            };
            if let Err(err) = res {
                if err.code() == ERROR_LOCK_VIOLATION.to_hresult() {
                    return Ok(None);
                }
                return Err(err).with_context(|| {
                    format!("failed to acquire LockFileEx on {}", lock_path.display())
                });
            }
        }

        Ok(Some(Self { _file: file }))
    }

    pub fn try_acquire(entry_dir: &Path) -> Result<Option<Self>> {
        let Some(parent) = entry_dir.parent() else {
            return Ok(None);
        };
        let Some(session_id) = entry_dir.file_name().and_then(|n| n.to_str()) else {
            return Ok(None);
        };
        if !entry_dir.is_dir() {
            return Ok(None);
        }
        let Some(lock) = Self::try_acquire_session(parent, session_id)? else {
            return Ok(None);
        };
        if !entry_dir.join(AUDIO_FILE_OGG).is_file() || !entry_dir.join(META_FILE_NAME).is_file() {
            return Ok(None);
        }
        Ok(Some(lock))
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum UploadStatus {
    Pending,
    FailedPermanent,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct UploadState {
    pub status: UploadStatus,
    pub attempts: u32,
    pub next_retry_at: Option<String>,
    pub last_error: Option<String>,
}

impl UploadState {
    pub fn new_pending() -> Self {
        Self {
            status: UploadStatus::Pending,
            attempts: 0,
            next_retry_at: None,
            last_error: None,
        }
    }

    pub fn is_due(&self, now: OffsetDateTime) -> bool {
        if self.status != UploadStatus::Pending {
            return false;
        }
        let Some(ref next_str) = self.next_retry_at else {
            return true;
        };
        match parse_strict_rfc3339(next_str) {
            Ok(next_dt) => now >= next_dt,
            Err(_) => true,
        }
    }

    pub fn record_retryable_failure(
        &mut self,
        now: OffsetDateTime,
        error: impl Into<String>,
        base_backoff: Duration,
        max_backoff: Duration,
    ) -> Result<Duration> {
        let shift = self.attempts.min(10);
        let multiplier = 1u32 << shift;
        let delay = base_backoff
            .saturating_mul(multiplier)
            .min(max_backoff.max(base_backoff));

        self.attempts = self.attempts.saturating_add(1);
        self.status = UploadStatus::Pending;
        let next_dt = now + time::Duration::milliseconds(delay.as_millis() as i64);
        self.next_retry_at = Some(format_rfc3339_utc(next_dt)?);
        self.last_error = Some(error.into());
        Ok(delay)
    }

    pub fn record_permanent_failure(&mut self, error: impl Into<String>) {
        self.attempts = self.attempts.saturating_add(1);
        self.status = UploadStatus::FailedPermanent;
        self.next_retry_at = None;
        self.last_error = Some(error.into());
    }
}

#[derive(Debug, Clone, Serialize)]
pub struct OutboxEntryInfo {
    pub session_client_id: String,
    pub source_app: String,
    pub started_at: String,
    pub duration_ms: Option<u64>,
    pub audio_size_bytes: u64,
    pub sha256: String,
    pub status: UploadStatus,
    pub attempts: u32,
    pub next_retry_at: Option<String>,
    pub last_error: Option<String>,
}

#[derive(Debug, Clone)]
pub struct OutboxEntry {
    pub session_client_id: String,
    pub dir: PathBuf,
    pub audio_path: PathBuf,
    pub state_path: PathBuf,
    pub meta: IngestMeta,
    pub state: UploadState,
    pub audio_size_bytes: u64,
    dir_identity: Option<(u64, u64)>,
    audio_identity: Option<(u64, u64)>,
}

impl OutboxEntry {
    pub fn info(&self) -> OutboxEntryInfo {
        OutboxEntryInfo {
            session_client_id: self.session_client_id.clone(),
            source_app: self
                .meta
                .source_app
                .clone()
                .unwrap_or_else(|| "unknown".to_owned()),
            started_at: self.meta.started_at.clone(),
            duration_ms: self.meta.duration_ms,
            audio_size_bytes: self.audio_size_bytes,
            sha256: self.meta.sha256.clone(),
            status: self.state.status,
            attempts: self.state.attempts,
            next_retry_at: self.state.next_retry_at.clone(),
            last_error: self.state.last_error.clone(),
        }
    }
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct OutboxSummary {
    pub pending: usize,
    pub failed_permanent: usize,
    pub total: usize,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_error: Option<String>,
    #[serde(default)]
    pub auth_failed: bool,
    #[serde(default)]
    pub server_offline: bool,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct UploadReceipt {
    pub session_client_id: String,
    pub session_id: String,
    pub job_id: String,
    pub uploaded_at: String,
    pub deduplicated: bool,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct UploadedSessionRecord {
    pub session_client_id: String,
    pub server_url: String,
    pub session_id: String,
    pub job_id: String,
    pub source_app: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub title_hint: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub tags: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ended_at: Option<String>,
    pub uploaded_at: String,
    pub deduplicated: bool,
    #[serde(default)]
    pub job_status: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub job_stage: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub failed_stage: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub summary_title: Option<String>,
    #[serde(default)]
    pub summary_ready_notified: bool,
    #[serde(default)]
    pub echo_detected: bool,
    #[serde(default)]
    pub echo_segments_removed: u32,
    #[serde(default)]
    pub echo_bleed_ratio: f64,
    #[serde(default)]
    pub echo_tip_notified: bool,
}

impl UploadedSessionRecord {
    pub fn is_terminal_job_status(&self) -> bool {
        matches!(
            self.job_status.as_str(),
            "done" | "done_empty" | "failed" | "cancelled" | "not_found"
        )
    }

    pub fn session_timestamp(&self) -> &str {
        self.ended_at.as_deref().unwrap_or(&self.uploaded_at)
    }
}

#[derive(Debug, Clone)]
pub struct RecentUploadsStore {
    path: PathBuf,
}

impl RecentUploadsStore {
    pub fn new(data_dir: &Path) -> Self {
        Self {
            path: data_dir.join(RECENT_UPLOADS_FILE_NAME),
        }
    }

    pub fn load(&self) -> Vec<UploadedSessionRecord> {
        let Ok(bytes) = read_file_retry_windows(&self.path) else {
            return Vec::new();
        };
        serde_json::from_slice(&bytes).unwrap_or_default()
    }

    pub fn save(&self, records: &[UploadedSessionRecord]) -> Result<()> {
        let capped: Vec<&UploadedSessionRecord> =
            records.iter().take(MAX_RECENT_UPLOADS).collect();
        let bytes = serde_json::to_vec_pretty(&capped)
            .context("failed to serialize recent_uploads.json")?;
        write_atomic_file_with_mode(&self.path, &bytes, Some(0o600))
    }

    pub fn record_upload(&self, record: UploadedSessionRecord) -> Result<Vec<UploadedSessionRecord>> {
        let mut records = self.load();
        records.retain(|r| {
            r.session_client_id != record.session_client_id && r.session_id != record.session_id
        });
        records.insert(0, record);
        records.truncate(MAX_RECENT_UPLOADS);
        self.save(&records)?;
        Ok(records)
    }

    pub fn update_by_session_id<F>(&self, session_id: &str, mut f: F) -> Result<bool>
    where
        F: FnMut(&mut UploadedSessionRecord),
    {
        let mut records = self.load();
        let mut updated = false;
        for rec in &mut records {
            if rec.session_id == session_id {
                f(rec);
                updated = true;
            }
        }
        if updated {
            self.save(&records)?;
        }
        Ok(updated)
    }

    pub fn update_by_job_id<F>(&self, job_id: &str, mut f: F) -> Result<bool>
    where
        F: FnMut(&mut UploadedSessionRecord),
    {
        let mut records = self.load();
        let mut updated = false;
        for rec in &mut records {
            if rec.job_id == job_id {
                f(rec);
                updated = true;
            }
        }
        if updated {
            self.save(&records)?;
        }
        Ok(updated)
    }
}

#[derive(Debug, Clone)]
pub struct Outbox {
    data_dir: PathBuf,
}

impl Outbox {
    pub fn new(data_dir: PathBuf) -> Self {
        Self { data_dir }
    }

    pub fn data_dir(&self) -> &Path {
        &self.data_dir
    }

    pub fn root(&self) -> PathBuf {
        outbox_root(&self.data_dir)
    }

    pub fn uploaded_root(&self) -> PathBuf {
        self.data_dir.join(UPLOADED_DIR_NAME)
    }

    pub fn list(&self) -> Result<Vec<OutboxEntry>> {
        let root = self.root();
        if !root.exists() {
            return Ok(Vec::new());
        }

        let mut entries = Vec::new();
        for dir_entry_res in
            fs::read_dir(&root).with_context(|| format!("failed to read {}", root.display()))?
        {
            let dir_entry = match dir_entry_res {
                Ok(e) => e,
                Err(err) => {
                    eprintln!(
                        "outbox: warning: failed to read directory entry in {}: {err}",
                        root.display()
                    );
                    continue;
                }
            };
            let is_dir = match dir_entry.file_type() {
                Ok(ft) => ft.is_dir(),
                Err(err) => {
                    eprintln!(
                        "outbox: warning: failed to stat {}: {err}",
                        dir_entry.path().display()
                    );
                    continue;
                }
            };
            if !is_dir {
                continue;
            }
            let Some(name) = dir_entry.file_name().to_str().map(str::to_owned) else {
                continue;
            };
            if name.starts_with('.') {
                continue;
            }

            let dir = dir_entry.path();
            match self.load_entry_from_dir(&dir, &name) {
                Ok(Some(entry)) => entries.push(entry),
                Ok(None) => {}
                Err(err) => {
                    eprintln!(
                        "outbox: warning: skipping unreadable/corrupt outbox session {}: {err:#}",
                        dir.display()
                    );
                }
            }
        }

        entries.sort_by(|a, b| {
            a.meta
                .started_at
                .cmp(&b.meta.started_at)
                .then_with(|| a.session_client_id.cmp(&b.session_client_id))
        });
        Ok(entries)
    }

    pub fn reload_entry(&self, dir: &Path) -> Result<Option<OutboxEntry>> {
        let Some(name) = dir.file_name().and_then(|n| n.to_str()) else {
            return Ok(None);
        };
        self.load_entry_from_dir(dir, name)
    }

    fn load_entry_from_dir(&self, dir: &Path, fallback_name: &str) -> Result<Option<OutboxEntry>> {
        let meta_path = dir.join(META_FILE_NAME);
        let state_path = dir.join(UPLOAD_STATE_FILE_NAME);
        let audio_path = dir.join(AUDIO_FILE_OGG);
        if !meta_path.is_file() || !audio_path.is_file() {
            return Ok(None);
        }

        let dir_identity = path_identity(dir);
        let meta_bytes = match fs::read(&meta_path) {
            Ok(b) => b,
            Err(err) if err.kind() == io::ErrorKind::NotFound => return Ok(None),
            Err(err) => {
                return Err(err)
                    .with_context(|| format!("failed to read {}", meta_path.display()));
            }
        };
        let meta = IngestMeta::from_json_strict(&meta_bytes)
            .with_context(|| format!("invalid meta.json in {}", dir.display()))?;
        if meta.codec.as_deref() != Some(CODEC_OGG_OPUS) {
            anyhow::bail!(
                "outbox session {} meta.json declares unsupported desktop codec {:?}; expected {:?}",
                dir.display(),
                meta.codec,
                CODEC_OGG_OPUS
            );
        }

        let audio_meta = match fs::metadata(&audio_path) {
            Ok(m) if m.is_file() => m,
            Ok(_) => return Ok(None),
            Err(err) if err.kind() == io::ErrorKind::NotFound => return Ok(None),
            Err(err) => {
                return Err(err)
                    .with_context(|| format!("failed to stat {}", audio_path.display()));
            }
        };
        let audio_size_bytes = audio_meta.len();
        #[cfg(unix)]
        let audio_identity = {
            use std::os::unix::fs::MetadataExt;
            Some((audio_meta.dev(), audio_meta.ino()))
        };
        #[cfg(not(unix))]
        let audio_identity = None;

        let state = match fs::read(&state_path) {
            Ok(bytes) => {
                serde_json::from_slice(&bytes).unwrap_or_else(|_| UploadState::new_pending())
            }
            Err(_) => UploadState::new_pending(),
        };

        let session_client_id = meta
            .session_client_id
            .clone()
            .unwrap_or_else(|| fallback_name.to_owned());

        Ok(Some(OutboxEntry {
            session_client_id,
            dir: dir.to_path_buf(),
            audio_path,
            state_path,
            meta,
            state,
            audio_size_bytes,
            dir_identity,
            audio_identity,
        }))
    }

    pub fn summary(&self) -> Result<OutboxSummary> {
        let entries = self.list()?;
        let mut summary = OutboxSummary {
            total: entries.len(),
            ..OutboxSummary::default()
        };
        let mut latest_err: Option<String> = None;
        for entry in entries {
            match entry.state.status {
                UploadStatus::Pending => summary.pending += 1,
                UploadStatus::FailedPermanent => summary.failed_permanent += 1,
            }
            if let Some(ref raw_err) = entry.state.last_error {
                let safe = classify_safe_error_summary(raw_err);
                if matches!(
                    safe.as_str(),
                    "http_401_unauthorized" | "http_403_forbidden"
                ) {
                    summary.auth_failed = true;
                } else if matches!(
                    safe.as_str(),
                    "network_or_io_error" | "http_5xx_server_error" | "http_408_request_timeout"
                ) {
                    summary.server_offline = true;
                }
                latest_err = Some(safe);
            }
        }
        summary.last_error = latest_err;
        Ok(summary)
    }

    pub fn reset_failed_permanent(&self) -> Result<usize> {
        let entries = self.list()?;
        let mut reset_count = 0usize;
        for candidate in entries {
            if candidate.state.status != UploadStatus::FailedPermanent {
                continue;
            }
            let Some(_lock) = OutboxSessionLock::try_acquire(&candidate.dir)? else {
                continue;
            };
            let Some(reloaded) = self.reload_entry(&candidate.dir)? else {
                continue;
            };
            if reloaded.state.status != UploadStatus::FailedPermanent {
                continue;
            }
            self.save_state(&reloaded, &UploadState::new_pending())?;
            reset_count += 1;
        }
        Ok(reset_count)
    }

    pub fn update_entry_metadata(
        &self,
        session_client_id: &str,
        title_hint: Option<String>,
        tags: Option<Vec<String>>,
    ) -> Result<bool> {
        validate_session_client_id(session_client_id)?;
        let entry_dir = self.root().join(session_client_id);
        let Some(_lock) = OutboxSessionLock::try_acquire(&entry_dir)? else {
            return Ok(false);
        };
        let Some(mut entry) = self.reload_entry(&entry_dir)? else {
            return Ok(false);
        };
        if let Some(raw_title) = title_hint {
            let trimmed = raw_title.trim().to_owned();
            entry.meta.title_hint = if trimmed.is_empty() {
                None
            } else {
                Some(trimmed)
            };
        }
        if let Some(raw_tags) = tags {
            let cleaned: Vec<String> = raw_tags
                .into_iter()
                .map(|t| t.trim().to_owned())
                .filter(|t| !t.is_empty())
                .collect();
            entry.meta.tags = if cleaned.is_empty() {
                None
            } else {
                Some(cleaned)
            };
        }
        let bytes = entry.meta.to_validated_json_bytes()?;
        write_atomic_file(&entry.dir.join(META_FILE_NAME), &bytes)?;
        Ok(true)
    }

    pub fn write_upload_receipt(&self, dest_dir: &Path, receipt: &UploadReceipt) -> Result<()> {
        let bytes = serde_json::to_vec_pretty(receipt)
            .context("failed to serialize upload_receipt.json")?;
        write_atomic_file(&dest_dir.join(UPLOAD_RECEIPT_FILE_NAME), &bytes)
    }

    pub fn due_entries(&self, now: OffsetDateTime, ignore_backoff: bool) -> Result<Vec<OutboxEntry>> {
        let entries = self.list()?;
        Ok(entries
            .into_iter()
            .filter(|entry| {
                entry.state.status == UploadStatus::Pending
                    && (ignore_backoff || entry.state.is_due(now))
            })
            .collect())
    }

    pub fn save_state(&self, entry: &OutboxEntry, state: &UploadState) -> Result<()> {
        if !entry_still_matches_disk(entry, false) {
            return Ok(());
        }
        let bytes =
            serde_json::to_vec_pretty(state).context("failed to serialize upload_state.json")?;
        write_atomic_file(&entry.state_path, &bytes)
    }

    pub fn complete_upload(
        &self,
        entry: &OutboxEntry,
        retain_uploaded: bool,
    ) -> Result<Option<PathBuf>> {
        if !entry_still_matches_disk(entry, true) {
            eprintln!(
                "outbox: warning: refusing to complete/delete {} because directory or audio identity/SHA-256 changed on disk",
                entry.dir.display()
            );
            return Ok(None);
        }

        if retain_uploaded {
            static RETAIN_SUFFIX_SEQ: AtomicU64 = AtomicU64::new(0);

            let uploaded_dir = self.uploaded_root();
            fs::create_dir_all(&uploaded_dir).with_context(|| {
                format!("failed to create uploaded dir {}", uploaded_dir.display())
            })?;
            let folder_name = entry
                .dir
                .file_name()
                .and_then(|n| n.to_str())
                .unwrap_or(&entry.session_client_id)
                .to_owned();
            let primary_dest = uploaded_dir.join(&folder_name);

            let audio_file_name = entry
                .audio_path
                .file_name()
                .and_then(|n| n.to_str())
                .unwrap_or(AUDIO_FILE_OGG);

            let final_dest = if primary_dest.exists() {
                if uploaded_copy_matches_sha(&primary_dest, audio_file_name, &entry.meta.sha256) {
                    if let Err(err) =
                        remove_file_if_exists(&primary_dest.join(UPLOAD_STATE_FILE_NAME))
                    {
                        eprintln!(
                            "outbox: warning: failed to remove stale {} in {}: {err:#}",
                            UPLOAD_STATE_FILE_NAME,
                            primary_dest.display()
                        );
                    }
                    sync_dir(&primary_dest);
                    remove_confirmed_entry_files(entry)?;
                    sync_dir(&self.root());
                    return Ok(Some(primary_dest));
                }
                let seq = RETAIN_SUFFIX_SEQ.fetch_add(1, Ordering::Relaxed);
                let ts_ms = now_utc().unix_timestamp_nanos() / 1_000_000;
                let mut candidate = uploaded_dir.join(format!("{folder_name}-{ts_ms}-{seq}"));
                let mut attempt = 0u32;
                while candidate.exists() {
                    attempt += 1;
                    candidate =
                        uploaded_dir.join(format!("{folder_name}-{ts_ms}-{seq}-{attempt}"));
                }
                candidate
            } else {
                primary_dest
            };

            fs::rename(&entry.dir, &final_dest).with_context(|| {
                format!(
                    "failed to move uploaded session {} -> {}",
                    entry.dir.display(),
                    final_dest.display()
                )
            })?;
            let _ = fs::remove_file(final_dest.join(LEGACY_UPLOAD_LOCK_FILE_NAME));
            if let Err(err) = remove_file_if_exists(&final_dest.join(UPLOAD_STATE_FILE_NAME)) {
                eprintln!(
                    "outbox: warning: failed to remove stale {} in {}: {err:#}",
                    UPLOAD_STATE_FILE_NAME,
                    final_dest.display()
                );
            }
            sync_dir(&final_dest);
            sync_dir(&uploaded_dir);
            sync_dir(&self.root());
            Ok(Some(final_dest))
        } else {
            remove_confirmed_entry_files(entry)?;
            sync_dir(&self.root());
            Ok(None)
        }
    }
}

fn entry_still_matches_disk(entry: &OutboxEntry, verify_audio_sha: bool) -> bool {
    if !entry.dir.is_dir() || !entry.audio_path.is_file() {
        return false;
    }
    if let Some(expected_dir_id) = entry.dir_identity
        && path_identity(&entry.dir) != Some(expected_dir_id)
    {
        return false;
    }
    if let Some(expected_audio_id) = entry.audio_identity
        && path_identity(&entry.audio_path) != Some(expected_audio_id)
    {
        return false;
    }
    let meta_path = entry.dir.join(META_FILE_NAME);
    let Ok(meta_bytes) = fs::read(&meta_path) else {
        return false;
    };
    let Ok(disk_meta) = IngestMeta::from_json_strict(&meta_bytes) else {
        return false;
    };
    if disk_meta.sha256 != entry.meta.sha256 || disk_meta.codec != entry.meta.codec {
        return false;
    }
    if verify_audio_sha && !file_matches_sha(&entry.audio_path, &entry.meta.sha256) {
        return false;
    }
    true
}

fn file_matches_sha(audio_path: &Path, expected_sha256: &str) -> bool {
    let Ok(mut f) = File::open(audio_path) else {
        return false;
    };
    let mut hasher = Sha256::new();
    let mut buf = [0u8; 64 * 1024];
    loop {
        match f.read(&mut buf) {
            Ok(0) => break,
            Ok(n) => hasher.update(&buf[..n]),
            Err(_) => return false,
        }
    }
    hex_encode_lower(&hasher.finalize()) == expected_sha256
}

fn uploaded_copy_matches_sha(dir: &Path, audio_file_name: &str, expected_sha256: &str) -> bool {
    file_matches_sha(&dir.join(audio_file_name), expected_sha256)
}

fn remove_file_if_exists(path: &Path) -> Result<()> {
    match fs::remove_file(path) {
        Ok(()) => Ok(()),
        Err(err) if err.kind() == io::ErrorKind::NotFound => Ok(()),
        Err(err) => {
            Err(err).with_context(|| format!("failed to remove outbox file {}", path.display()))
        }
    }
}

fn remove_confirmed_entry_files(entry: &OutboxEntry) -> Result<()> {
    remove_file_if_exists(&entry.audio_path)?;
    remove_file_if_exists(&entry.dir.join(META_FILE_NAME))?;
    remove_file_if_exists(&entry.state_path)?;
    remove_file_if_exists(&entry.dir.join(LEGACY_UPLOAD_LOCK_FILE_NAME))?;

    match fs::remove_dir(&entry.dir) {
        Ok(()) => Ok(()),
        Err(err) if err.kind() == io::ErrorKind::NotFound => Ok(()),
        Err(err) if err.kind() == io::ErrorKind::DirectoryNotEmpty => {
            eprintln!(
                "outbox: warning: preserving unexpected file(s) remaining in {} after cleaning confirmed upload",
                entry.dir.display()
            );
            Ok(())
        }
        Err(err) => Err(err)
            .with_context(|| format!("failed to remove outbox directory {}", entry.dir.display())),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::meta::now_utc;

    #[test]
    fn exponential_backoff_grows_and_caps_at_max() {
        let mut state = UploadState::new_pending();
        let base = Duration::from_secs(5);
        let max = Duration::from_secs(300);
        let t0 = now_utc();

        assert!(state.is_due(t0));

        let d1 = state
            .record_retryable_failure(t0, "err 1", base, max)
            .unwrap();
        assert_eq!(d1, Duration::from_secs(5));
        assert_eq!(state.attempts, 1);
        assert!(!state.is_due(t0 + time::Duration::seconds(4)));
        assert!(state.is_due(t0 + time::Duration::seconds(5)));

        let d2 = state
            .record_retryable_failure(t0, "err 2", base, max)
            .unwrap();
        assert_eq!(d2, Duration::from_secs(10));

        let d3 = state
            .record_retryable_failure(t0, "err 3", base, max)
            .unwrap();
        assert_eq!(d3, Duration::from_secs(20));

        for _ in 0..10 {
            let d = state
                .record_retryable_failure(t0, "still failing", base, max)
                .unwrap();
            assert!(d <= max);
        }
        assert_eq!(state.status, UploadStatus::Pending);

        state.record_permanent_failure("400 bad request");
        assert_eq!(state.status, UploadStatus::FailedPermanent);
        assert!(!state.is_due(t0 + time::Duration::hours(24)));
    }

    #[test]
    fn load_entry_distinguishes_missing_audio_from_unsupported_codec() {
        use crate::meta::SealedSessionMetaParams;

        let dir = std::env::temp_dir().join(format!("heard-outbox-race-test-{}", std::process::id()));
        let _ = fs::remove_dir_all(&dir);
        let outbox = Outbox::new(dir.clone());

        let sid = "550e8400-e29b-41d4-a716-446655440901".to_owned();
        let entry_dir = outbox.root().join(&sid);
        fs::create_dir_all(&entry_dir).unwrap();

        let now = now_utc();
        let mut meta = IngestMeta::for_sealed_desktop_session(SealedSessionMetaParams {
            session_client_id: sid.clone(),
            source_app: "zoom".to_owned(),
            sample_rate_hz: 48_000,
            started_at: now - time::Duration::seconds(5),
            ended_at: now,
            duration_ms: 5_000,
            sha256: "a".repeat(64),
            title_hint: None,
            tags: Vec::new(),
        })
        .unwrap();
        fs::write(
            entry_dir.join("meta.json"),
            meta.to_validated_json_bytes().unwrap(),
        )
        .unwrap();

        assert!(outbox.reload_entry(&entry_dir).unwrap().is_none());

        fs::write(entry_dir.join("audio.ogg"), b"OggS-dummy").unwrap();
        assert!(outbox.reload_entry(&entry_dir).unwrap().is_some());

        meta.codec = Some("wav".to_owned());
        fs::write(
            entry_dir.join("meta.json"),
            meta.to_validated_json_bytes().unwrap(),
        )
        .unwrap();
        assert!(outbox.reload_entry(&entry_dir).is_err());

        fs::remove_dir_all(&entry_dir).unwrap();
        assert!(outbox.reload_entry(&entry_dir).unwrap().is_none());

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn stale_receipt_cannot_delete_replacement_ogg_session() {
        use crate::meta::SealedSessionMetaParams;

        let dir = std::env::temp_dir().join(format!(
            "heard-outbox-stale-test-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&dir);
        let outbox = Outbox::new(dir.clone());
        let sid = "550e8400-e29b-41d4-a716-446655440902".to_owned();
        let entry_dir = outbox.root().join(&sid);
        fs::create_dir_all(&entry_dir).unwrap();

        let old_bytes = b"old-ogg-bytes-v1";
        let old_sha = hex_encode_lower(&Sha256::digest(old_bytes));
        let now = now_utc();
        let old_meta = IngestMeta::for_sealed_desktop_session(SealedSessionMetaParams {
            session_client_id: sid.clone(),
            source_app: "zoom".to_owned(),
            sample_rate_hz: 48_000,
            started_at: now - time::Duration::seconds(5),
            ended_at: now,
            duration_ms: 5_000,
            sha256: old_sha,
            title_hint: None,
            tags: Vec::new(),
        })
        .unwrap();
        fs::write(entry_dir.join("audio.ogg"), old_bytes).unwrap();
        fs::write(
            entry_dir.join("meta.json"),
            old_meta.to_validated_json_bytes().unwrap(),
        )
        .unwrap();

        let stale_entry = outbox.reload_entry(&entry_dir).unwrap().expect("loaded");

        fs::remove_dir_all(&entry_dir).unwrap();
        fs::create_dir_all(&entry_dir).unwrap();
        let new_bytes = b"brand-new-recording-v2";
        let new_sha = hex_encode_lower(&Sha256::digest(new_bytes));
        let new_meta = IngestMeta::for_sealed_desktop_session(SealedSessionMetaParams {
            session_client_id: sid.clone(),
            source_app: "zoom".to_owned(),
            sample_rate_hz: 48_000,
            started_at: now - time::Duration::seconds(5),
            ended_at: now,
            duration_ms: 5_000,
            sha256: new_sha,
            title_hint: None,
            tags: Vec::new(),
        })
        .unwrap();
        fs::write(entry_dir.join("audio.ogg"), new_bytes).unwrap();
        fs::write(
            entry_dir.join("meta.json"),
            new_meta.to_validated_json_bytes().unwrap(),
        )
        .unwrap();

        assert!(outbox.complete_upload(&stale_entry, false).unwrap().is_none());
        assert!(entry_dir.join("audio.ogg").is_file());
        assert_eq!(fs::read(entry_dir.join("audio.ogg")).unwrap(), new_bytes);

        let mut failed_state = UploadState::new_pending();
        failed_state.record_permanent_failure("stale error");
        outbox.save_state(&stale_entry, &failed_state).unwrap();
        assert!(!entry_dir.join("upload_state.json").exists());

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn complete_upload_preserves_unexpected_files_when_not_retaining() {
        use crate::meta::SealedSessionMetaParams;

        let dir = std::env::temp_dir().join(format!(
            "heard-outbox-preserve-extra-test-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&dir);
        let outbox = Outbox::new(dir.clone());
        let sid = "550e8400-e29b-41d4-a716-446655440903".to_owned();
        let entry_dir = outbox.root().join(&sid);
        fs::create_dir_all(&entry_dir).unwrap();

        let ogg_bytes = b"confirmed-ogg-payload";
        let ogg_sha = hex_encode_lower(&Sha256::digest(ogg_bytes));
        let now = now_utc();
        let meta = IngestMeta::for_sealed_desktop_session(SealedSessionMetaParams {
            session_client_id: sid.clone(),
            source_app: "zoom".to_owned(),
            sample_rate_hz: 48_000,
            started_at: now - time::Duration::seconds(5),
            ended_at: now,
            duration_ms: 5_000,
            sha256: ogg_sha,
            title_hint: None,
            tags: Vec::new(),
        })
        .unwrap();
        fs::write(entry_dir.join("audio.ogg"), ogg_bytes).unwrap();
        fs::write(
            entry_dir.join("meta.json"),
            meta.to_validated_json_bytes().unwrap(),
        )
        .unwrap();
        fs::write(
            entry_dir.join("upload_state.json"),
            serde_json::to_vec_pretty(&UploadState::new_pending()).unwrap(),
        )
        .unwrap();
        let stray_wav_bytes = b"RIFF0000WAVE-stray-un-uploaded";
        fs::write(entry_dir.join("audio.wav"), stray_wav_bytes).unwrap();

        let entry = outbox.reload_entry(&entry_dir).unwrap().expect("loaded");
        assert!(outbox.complete_upload(&entry, false).unwrap().is_none());

        assert!(!entry_dir.join("audio.ogg").exists());
        assert!(!entry_dir.join("meta.json").exists());
        assert!(!entry_dir.join("upload_state.json").exists());
        assert!(entry_dir.join("audio.wav").is_file());
        assert_eq!(
            fs::read(entry_dir.join("audio.wav")).unwrap(),
            stray_wav_bytes
        );
        assert!(outbox.list().unwrap().is_empty());

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn complete_upload_retain_uploaded_cleans_stale_upload_state_json() {
        use crate::meta::SealedSessionMetaParams;

        let dir = std::env::temp_dir().join(format!(
            "heard-outbox-retain-clean-state-test-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&dir);
        let outbox = Outbox::new(dir.clone());
        let sid = "550e8400-e29b-41d4-a716-446655440904".to_owned();
        let entry_dir = outbox.root().join(&sid);
        fs::create_dir_all(&entry_dir).unwrap();

        let ogg_bytes = b"OggS-retained-session-payload";
        let ogg_sha = hex_encode_lower(&Sha256::digest(ogg_bytes));
        let now = now_utc();
        let meta = IngestMeta::for_sealed_desktop_session(SealedSessionMetaParams {
            session_client_id: sid.clone(),
            source_app: "zoom".to_owned(),
            sample_rate_hz: 48_000,
            started_at: now - time::Duration::seconds(5),
            ended_at: now,
            duration_ms: 5_000,
            sha256: ogg_sha,
            title_hint: None,
            tags: Vec::new(),
        })
        .unwrap();
        fs::write(entry_dir.join("audio.ogg"), ogg_bytes).unwrap();
        fs::write(
            entry_dir.join("meta.json"),
            meta.to_validated_json_bytes().unwrap(),
        )
        .unwrap();

        let mut stale_failure = UploadState::new_pending();
        stale_failure
            .record_retryable_failure(
                now,
                "transport error: connection refused (os error 10061)",
                Duration::from_secs(5),
                Duration::from_secs(300),
            )
            .unwrap();
        fs::write(
            entry_dir.join("upload_state.json"),
            serde_json::to_vec_pretty(&stale_failure).unwrap(),
        )
        .unwrap();

        let entry = outbox.reload_entry(&entry_dir).unwrap().expect("loaded");
        let dest = outbox
            .complete_upload(&entry, true)
            .unwrap()
            .expect("retained destination");
        assert!(dest.join("audio.ogg").is_file());
        assert!(dest.join("meta.json").is_file());
        assert!(
            !dest.join("upload_state.json").exists(),
            "retained uploaded directory must not preserve stale pending upload_state.json"
        );
        assert!(outbox.list().unwrap().is_empty());

        // Deduplicated re-completion against an existing retained dir that still has a legacy
        // upload_state.json must also clean it up.
        fs::write(
            dest.join("upload_state.json"),
            serde_json::to_vec_pretty(&stale_failure).unwrap(),
        )
        .unwrap();
        fs::create_dir_all(&entry_dir).unwrap();
        fs::write(entry_dir.join("audio.ogg"), ogg_bytes).unwrap();
        fs::write(
            entry_dir.join("meta.json"),
            meta.to_validated_json_bytes().unwrap(),
        )
        .unwrap();
        let entry2 = outbox.reload_entry(&entry_dir).unwrap().expect("loaded");
        let dest2 = outbox
            .complete_upload(&entry2, true)
            .unwrap()
            .expect("retained dedup destination");
        assert_eq!(dest2, dest);
        assert!(
            !dest2.join("upload_state.json").exists(),
            "dedup retained directory must also remove stale upload_state.json"
        );

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn reset_failed_permanent_summary_classification_and_metadata_update_work() {
        use crate::meta::SealedSessionMetaParams;

        let dir = std::env::temp_dir().join(format!(
            "heard-outbox-retry-meta-test-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&dir);
        let outbox = Outbox::new(dir.clone());
        let sid = "550e8400-e29b-41d4-a716-446655440955".to_owned();
        let entry_dir = outbox.root().join(&sid);
        fs::create_dir_all(&entry_dir).unwrap();

        let ogg_bytes = b"ogg-payload-for-retry-test";
        let ogg_sha = hex_encode_lower(&Sha256::digest(ogg_bytes));
        let now = now_utc();
        let meta = IngestMeta::for_sealed_desktop_session(SealedSessionMetaParams {
            session_client_id: sid.clone(),
            source_app: "feishu".to_owned(),
            sample_rate_hz: 48_000,
            started_at: now - time::Duration::seconds(10),
            ended_at: now,
            duration_ms: 10_000,
            sha256: ogg_sha,
            title_hint: None,
            tags: Vec::new(),
        })
        .unwrap();
        fs::write(entry_dir.join("audio.ogg"), ogg_bytes).unwrap();
        fs::write(
            entry_dir.join("meta.json"),
            meta.to_validated_json_bytes().unwrap(),
        )
        .unwrap();

        let entry = outbox.reload_entry(&entry_dir).unwrap().unwrap();
        let mut perm = UploadState::new_pending();
        perm.record_permanent_failure("authentication error (HTTP 401): secret-token-leaked");
        outbox.save_state(&entry, &perm).unwrap();

        let summary = outbox.summary().unwrap();
        assert_eq!(summary.failed_permanent, 1);
        assert!(summary.auth_failed);
        assert_eq!(summary.last_error.as_deref(), Some("http_401_unauthorized"));
        assert!(
            !summary
                .last_error
                .as_deref()
                .unwrap_or("")
                .contains("secret-token-leaked")
        );

        assert!(
            outbox
                .update_entry_metadata(
                    &sid,
                    Some("Design Review".to_owned()),
                    Some(vec!["arch".to_owned(), "  ".to_owned(), "v2".to_owned()]),
                )
                .unwrap()
        );
        let updated = outbox.reload_entry(&entry_dir).unwrap().unwrap();
        assert_eq!(updated.meta.title_hint.as_deref(), Some("Design Review"));
        assert_eq!(
            updated.meta.tags,
            Some(vec!["arch".to_owned(), "v2".to_owned()])
        );

        let reset = outbox.reset_failed_permanent().unwrap();
        assert_eq!(reset, 1);
        let after = outbox.summary().unwrap();
        assert_eq!(after.failed_permanent, 0);
        assert_eq!(after.pending, 1);
        assert!(!after.auth_failed);
        assert_eq!(after.last_error, None);

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn update_entry_metadata_rejects_path_traversal_and_clears_title_hint() {
        use crate::meta::SealedSessionMetaParams;

        let dir = std::env::temp_dir().join(format!(
            "heard-outbox-meta-hardening-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&dir);
        let outbox = Outbox::new(dir.clone());
        let sid = "550e8400-e29b-41d4-a716-446655440998".to_owned();
        let entry_dir = outbox.root().join(&sid);
        fs::create_dir_all(&entry_dir).unwrap();

        let bytes = b"ogg-bytes";
        let sha = hex_encode_lower(&Sha256::digest(bytes));
        let now = now_utc();
        let meta = IngestMeta::for_sealed_desktop_session(SealedSessionMetaParams {
            session_client_id: sid.clone(),
            source_app: "zoom".to_owned(),
            sample_rate_hz: 48_000,
            started_at: now - time::Duration::seconds(5),
            ended_at: now,
            duration_ms: 5_000,
            sha256: sha,
            title_hint: Some("Auto Captured Window".to_owned()),
            tags: vec!["sync".to_owned()],
        })
        .unwrap();
        fs::write(entry_dir.join("audio.ogg"), bytes).unwrap();
        fs::write(
            entry_dir.join("meta.json"),
            meta.to_validated_json_bytes().unwrap(),
        )
        .unwrap();

        // P3 #6: Path traversal or separator characters must be rejected before joining.
        for bad_id in ["", ".", "..", ".hidden", "../uploaded/abc", "a/b", "a\\b", "abc\0def"] {
            assert!(
                outbox
                    .update_entry_metadata(bad_id, Some("Title".to_owned()), None)
                    .is_err(),
                "expected invalid session_client_id `{bad_id:?}` to error"
            );
        }

        // P2 #2: `None` leaves title_hint unchanged; `Some("")` explicitly clears it.
        assert!(
            outbox
                .update_entry_metadata(&sid, None, Some(vec!["updated".to_owned()]))
                .unwrap()
        );
        let preserved = outbox.reload_entry(&entry_dir).unwrap().unwrap();
        assert_eq!(
            preserved.meta.title_hint.as_deref(),
            Some("Auto Captured Window")
        );
        assert_eq!(preserved.meta.tags, Some(vec!["updated".to_owned()]));

        assert!(
            outbox
                .update_entry_metadata(&sid, Some("   ".to_owned()), None)
                .unwrap()
        );
        let cleared = outbox.reload_entry(&entry_dir).unwrap().unwrap();
        assert_eq!(cleared.meta.title_hint, None);
        assert_eq!(cleared.meta.tags, Some(vec!["updated".to_owned()]));

        let _ = fs::remove_dir_all(&dir);
    }
}
