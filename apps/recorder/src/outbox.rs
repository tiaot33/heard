use crate::chunker::outbox_root;
use crate::meta::{
    IngestMeta, format_rfc3339_utc, parse_strict_rfc3339, sync_dir, write_atomic_file,
};
use anyhow::{Context, Result};
use serde::{Deserialize, Serialize};
use std::fs;
use std::path::{Path, PathBuf};
use std::time::Duration;
use time::OffsetDateTime;

const AUDIO_FILE_NAME: &str = "audio.wav";
const META_FILE_NAME: &str = "meta.json";
const UPLOAD_STATE_FILE_NAME: &str = "upload_state.json";
const UPLOADED_DIR_NAME: &str = "uploaded";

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

#[derive(Debug, Clone, Copy, Default, Serialize)]
pub struct OutboxSummary {
    pub pending: usize,
    pub failed_permanent: usize,
    pub total: usize,
}

#[derive(Debug, Clone)]
pub struct Outbox {
    data_dir: PathBuf,
}

impl Outbox {
    pub fn new(data_dir: PathBuf) -> Self {
        Self { data_dir }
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
        for dir_entry in
            fs::read_dir(&root).with_context(|| format!("failed to read {}", root.display()))?
        {
            let dir_entry = dir_entry?;
            if !dir_entry.file_type()?.is_dir() {
                continue;
            }
            let Some(name) = dir_entry.file_name().to_str().map(str::to_owned) else {
                continue;
            };
            if name.starts_with('.') {
                continue;
            }

            let dir = dir_entry.path();
            let audio_path = dir.join(AUDIO_FILE_NAME);
            let meta_path = dir.join(META_FILE_NAME);
            let state_path = dir.join(UPLOAD_STATE_FILE_NAME);
            if !audio_path.is_file() || !meta_path.is_file() {
                continue;
            }

            let audio_size_bytes = fs::metadata(&audio_path)?.len();
            let meta_bytes = fs::read(&meta_path)
                .with_context(|| format!("failed to read {}", meta_path.display()))?;
            let meta = match IngestMeta::from_json_strict(&meta_bytes) {
                Ok(m) => m,
                Err(err) => {
                    eprintln!(
                        "outbox: warning: skipping invalid meta.json in {}: {err:#}",
                        dir.display()
                    );
                    continue;
                }
            };

            let state = match fs::read(&state_path) {
                Ok(bytes) => serde_json::from_slice(&bytes).unwrap_or_else(|_| UploadState::new_pending()),
                Err(_) => UploadState::new_pending(),
            };

            let session_client_id = meta
                .session_client_id
                .clone()
                .unwrap_or_else(|| name.clone());

            entries.push(OutboxEntry {
                session_client_id,
                dir,
                audio_path,
                state_path,
                meta,
                state,
                audio_size_bytes,
            });
        }

        entries.sort_by(|a, b| {
            a.meta
                .started_at
                .cmp(&b.meta.started_at)
                .then_with(|| a.session_client_id.cmp(&b.session_client_id))
        });
        Ok(entries)
    }

    pub fn summary(&self) -> Result<OutboxSummary> {
        let entries = self.list()?;
        let mut summary = OutboxSummary {
            total: entries.len(),
            ..OutboxSummary::default()
        };
        for entry in entries {
            match entry.state.status {
                UploadStatus::Pending => summary.pending += 1,
                UploadStatus::FailedPermanent => summary.failed_permanent += 1,
            }
        }
        Ok(summary)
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
        let bytes =
            serde_json::to_vec_pretty(state).context("failed to serialize upload_state.json")?;
        write_atomic_file(&entry.state_path, &bytes)
    }

    pub fn complete_upload(&self, entry: &OutboxEntry, retain_uploaded: bool) -> Result<()> {
        if retain_uploaded {
            let uploaded_dir = self.uploaded_root();
            fs::create_dir_all(&uploaded_dir).with_context(|| {
                format!("failed to create uploaded dir {}", uploaded_dir.display())
            })?;
            let folder_name = entry
                .dir
                .file_name()
                .map(PathBuf::from)
                .unwrap_or_else(|| PathBuf::from(&entry.session_client_id));
            let dest = uploaded_dir.join(folder_name);
            if dest.exists() {
                fs::remove_dir_all(&dest).with_context(|| {
                    format!("failed to clear previous uploaded dir {}", dest.display())
                })?;
            }
            fs::rename(&entry.dir, &dest).with_context(|| {
                format!(
                    "failed to move uploaded session {} -> {}",
                    entry.dir.display(),
                    dest.display()
                )
            })?;
            sync_dir(&uploaded_dir);
            sync_dir(&self.root());
        } else {
            remove_dir_if_exists(&entry.dir)?;
            sync_dir(&self.root());
        }
        Ok(())
    }
}

fn remove_dir_if_exists(path: &Path) -> Result<()> {
    if path.exists() {
        fs::remove_dir_all(path)
            .with_context(|| format!("failed to remove outbox directory {}", path.display()))?;
    }
    Ok(())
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
}
