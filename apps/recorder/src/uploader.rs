use crate::encoder::{AUDIO_FILE_OGG, AUDIO_MIME_OGG};
use crate::meta::{format_rfc3339_utc, now_utc};
use crate::outbox::{
    Outbox, OutboxEntry, OutboxSessionLock, RecentUploadsStore, UploadReceipt, UploadStatus,
    UploadedSessionRecord,
};
use anyhow::{Context, Result, bail};
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
use std::fmt;
use std::fs::File;
use std::io::{self, Cursor, Read};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::time::{Duration, Instant};
use ureq::tls::{RootCerts, TlsConfig, TlsProvider};
use uuid::Uuid;

pub const DEFAULT_CONNECT_TIMEOUT: Duration = Duration::from_secs(10);
pub const DEFAULT_IDLE_TIMEOUT: Duration = Duration::from_secs(60);
pub const DEFAULT_RESPONSE_TIMEOUT: Duration = Duration::from_secs(120);
pub const DEFAULT_REQUEST_TIMEOUT: Duration = DEFAULT_IDLE_TIMEOUT;
pub const DEFAULT_AWAIT_100_TIMEOUT: Duration = Duration::from_millis(500);
pub const DEFAULT_BASE_BACKOFF: Duration = Duration::from_secs(5);
pub const DEFAULT_MAX_BACKOFF: Duration = Duration::from_secs(300);
pub const DEFAULT_PROBE_TIMEOUT: Duration = Duration::from_secs(5);
pub const DEFAULT_POLL_TIMEOUT: Duration = Duration::from_secs(10);
const MAX_ERROR_BODY_BYTES: usize = 4 * 1024;
const MAX_POLL_BODY_BYTES: usize = 256 * 1024;
const MAX_PROBE_AUTH_BODY_BYTES: usize = 1024 * 1024;
const MAX_SERVER_ID_BYTES: usize = 128;

fn validate_server_id(raw: &str) -> Result<String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() || trimmed.len() > MAX_SERVER_ID_BYTES {
        bail!("invalid server identifier length");
    }
    if !trimmed
        .bytes()
        .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_' | b'.'))
    {
        bail!("server identifier contains disallowed characters");
    }
    Ok(trimmed.to_owned())
}

/// Maps any persisted `last_error` string (including legacy free-text entries) to a closed
/// set of trusted error categories so untrusted server bodies or credentials are never echoed.
pub fn classify_safe_error_summary(raw: &str) -> String {
    let lower = raw.to_ascii_lowercase();
    if lower.contains("401") || lower.contains("unauthorized") || lower.contains("authentication error")
    {
        return "http_401_unauthorized".to_owned();
    }
    if lower.contains("403") || lower.contains("forbidden") {
        return "http_403_forbidden".to_owned();
    }
    if lower.contains("413") || lower.contains("payload too large") {
        return "http_413_payload_too_large".to_owned();
    }
    if lower.contains("415") || lower.contains("unsupported media type") {
        return "http_415_unsupported_media_type".to_owned();
    }
    if lower.contains("400") || lower.contains("bad request") {
        return "http_400_bad_request".to_owned();
    }
    if lower.contains("422") || lower.contains("unprocessable") {
        return "http_422_unprocessable_entity".to_owned();
    }
    if lower.contains("408") || lower.contains("request timeout") {
        return "http_408_request_timeout".to_owned();
    }
    if lower.contains("redirect") || lower.contains("http 3") {
        return "http_3xx_redirect".to_owned();
    }
    if lower.contains("429") || lower.contains("too many requests") {
        return "http_429_too_many_requests".to_owned();
    }
    if lower.contains("http 5")
        || lower.contains("server error")
        || lower.contains("500")
        || lower.contains("502")
        || lower.contains("503")
        || lower.contains("504")
    {
        return "http_5xx_server_error".to_owned();
    }
    if lower.contains("contradictory") || lower.contains("invalid or incomplete json") || lower.contains("missing or invalid session_id") {
        return "invalid_server_response".to_owned();
    }
    if lower.contains("network")
        || lower.contains("timed out")
        || lower.contains("connection")
        || lower.contains("broken pipe")
        || lower.contains("tls")
        || lower.contains("dns")
        || lower.contains("transport error")
        || lower.contains("host not found")
        || lower.contains("unreachable")
    {
        return "network_or_io_error".to_owned();
    }
    if lower.contains("audio") || lower.contains("meta.json") || lower.contains("sha256") {
        return "local_audio_or_meta_error".to_owned();
    }
    if lower.contains("http ") {
        return "http_status_error".to_owned();
    }
    "upload_error".to_owned()
}

fn format_upload_success_log(session_client_id: &str, deduplicated: bool) -> String {
    let status = if deduplicated { 200 } else { 201 };
    format!(
        "uploader: uploaded session_client_id={session_client_id} http_status={status} deduplicated={deduplicated}"
    )
}

#[derive(Clone)]
pub struct UploaderConfig {
    pub server_url: String,
    pub auth_token: String,
    pub retain_uploaded: bool,
    pub loopback_token_data_dir: Option<PathBuf>,
    pub connect_timeout: Duration,
    pub idle_timeout: Duration,
    pub response_timeout: Duration,
    pub request_timeout: Duration,
    pub await_100_timeout: Duration,
    pub base_backoff: Duration,
    pub max_backoff: Duration,
}

impl fmt::Debug for UploaderConfig {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("UploaderConfig")
            .field("server_url", &self.server_url)
            .field(
                "auth_token",
                &if self.auth_token.is_empty() {
                    ""
                } else {
                    "[REDACTED]"
                },
            )
            .field("retain_uploaded", &self.retain_uploaded)
            .field("loopback_token_data_dir", &self.loopback_token_data_dir)
            .field("connect_timeout", &self.connect_timeout)
            .field("idle_timeout", &self.idle_timeout)
            .field("response_timeout", &self.response_timeout)
            .field("request_timeout", &self.request_timeout)
            .field("await_100_timeout", &self.await_100_timeout)
            .field("base_backoff", &self.base_backoff)
            .field("max_backoff", &self.max_backoff)
            .finish()
    }
}

impl UploaderConfig {
    pub fn new(server_url: impl Into<String>, auth_token: impl Into<String>) -> Self {
        Self {
            server_url: server_url.into(),
            auth_token: auth_token.into(),
            retain_uploaded: false,
            loopback_token_data_dir: None,
            connect_timeout: DEFAULT_CONNECT_TIMEOUT,
            idle_timeout: DEFAULT_IDLE_TIMEOUT,
            response_timeout: DEFAULT_RESPONSE_TIMEOUT,
            request_timeout: DEFAULT_REQUEST_TIMEOUT,
            await_100_timeout: DEFAULT_AWAIT_100_TIMEOUT,
            base_backoff: DEFAULT_BASE_BACKOFF,
            max_backoff: DEFAULT_MAX_BACKOFF,
        }
    }

    pub fn upload_endpoint(&self) -> String {
        format!(
            "{}/api/v1/ingest/upload",
            self.server_url.trim().trim_end_matches('/')
        )
    }

    pub fn base_url(&self) -> String {
        self.server_url.trim().trim_end_matches('/').to_owned()
    }

    pub fn effective_auth_token(&self) -> Option<String> {
        let trimmed = self.auth_token.trim();
        if !trimmed.is_empty() {
            Some(trimmed.to_owned())
        } else if let Some(ref data_dir) = self.loopback_token_data_dir {
            crate::cli::discover_loopback_auth_token(&self.server_url, data_dir)
        } else {
            None
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ActiveUploadProgress {
    pub session_client_id: String,
    pub file_name: String,
    pub bytes_sent: u64,
    pub total_bytes: u64,
    pub percent: u8,
}

pub type UploadProgressCallback = Arc<dyn Fn(ActiveUploadProgress) + Send + Sync>;

fn sanitize_echo_bleed_ratio(raw: Option<f64>) -> Option<f64> {
    raw.filter(|v| v.is_finite() && *v > 0.0)
        .map(|v| v.clamp(0.0, 1.0))
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct PolledJobStatus {
    #[serde(alias = "id")]
    pub job_id: String,
    #[serde(default)]
    pub session_id: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub stage: String,
    #[serde(default)]
    pub failed_stage: Option<String>,
    #[serde(default)]
    pub last_error: Option<String>,
    #[serde(default)]
    pub echo_detected: Option<bool>,
    #[serde(default)]
    pub echo_segments_removed: Option<u32>,
    #[serde(default)]
    pub echo_bleed_ratio: Option<f64>,
}

impl PolledJobStatus {
    pub fn has_echo_bleed(&self) -> bool {
        self.echo_detected.unwrap_or(false)
    }

    pub fn sanitized_echo_bleed_ratio(&self) -> Option<f64> {
        sanitize_echo_bleed_ratio(self.echo_bleed_ratio)
    }
}

#[derive(Debug, Clone, PartialEq)]
pub enum PollJobOutcome {
    Found(PolledJobStatus),
    NotFound,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct PolledSessionDetail {
    #[serde(default)]
    pub session_id: String,
    #[serde(default)]
    pub title: Option<String>,
    #[serde(default)]
    pub status: Option<String>,
    #[serde(default)]
    pub echo_detected: Option<bool>,
    #[serde(default)]
    pub echo_segments_removed: Option<u32>,
    #[serde(default)]
    pub echo_bleed_ratio: Option<f64>,
    #[serde(default)]
    pub job: Option<PolledJobStatus>,
}

impl PolledSessionDetail {
    pub fn has_echo_bleed(&self) -> bool {
        self.echo_detected.unwrap_or(false)
            || self
                .job
                .as_ref()
                .is_some_and(PolledJobStatus::has_echo_bleed)
    }

    pub fn resolved_echo_segments_removed(&self) -> Option<u32> {
        self.echo_segments_removed
            .filter(|n| *n > 0)
            .or_else(|| {
                self.job
                    .as_ref()
                    .and_then(|j| j.echo_segments_removed)
                    .filter(|n| *n > 0)
            })
    }

    pub fn resolved_echo_bleed_ratio(&self) -> Option<f64> {
        sanitize_echo_bleed_ratio(self.echo_bleed_ratio).or_else(|| {
            self.job
                .as_ref()
                .and_then(PolledJobStatus::sanitized_echo_bleed_ratio)
        })
    }
}

#[derive(Debug, Clone, Deserialize, Serialize)]
pub struct UploadSuccessResponse {
    pub session_id: String,
    pub job_id: String,
    pub deduplicated: bool,
    #[serde(default)]
    pub status: String,
}

#[derive(Debug, Clone)]
pub enum UploadAttemptOutcome {
    Uploaded(UploadSuccessResponse),
    RetryableError {
        http_status: Option<u16>,
        message: String,
    },
    PermanentError {
        http_status: Option<u16>,
        message: String,
    },
}

#[derive(Debug, Clone, Default, Serialize)]
pub struct FlushReport {
    pub attempted: usize,
    pub uploaded: usize,
    pub deduplicated: usize,
    pub retryable_failed: usize,
    pub permanent_failed: usize,
    pub remaining_pending: usize,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_error_kind: Option<String>,
    #[serde(skip)]
    pub uploaded_destinations: BTreeMap<String, Option<PathBuf>>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub uploaded_receipts: Vec<UploadReceipt>,
}

enum MultipartStage {
    Prefix(Cursor<Vec<u8>>),
    Audio { file: File, remaining: u64 },
    Suffix(Cursor<Vec<u8>>),
    Done,
}

struct ProgressTracker {
    session_client_id: String,
    file_name: String,
    total_bytes: u64,
    bytes_sent: AtomicU64,
    last_reported_percent: AtomicU64,
    callback: UploadProgressCallback,
}

impl ProgressTracker {
    fn record_bytes(&self, n: usize) {
        if n == 0 {
            return;
        }
        let sent = self
            .bytes_sent
            .fetch_add(n as u64, Ordering::Relaxed)
            .saturating_add(n as u64)
            .min(self.total_bytes);
        let pct = sent
            .saturating_mul(100)
            .checked_div(self.total_bytes)
            .map_or(100, |v| v.min(100)) as u8;
        let prev = self.last_reported_percent.load(Ordering::Relaxed);
        if u64::from(pct) != prev || sent == self.total_bytes {
            self.last_reported_percent
                .store(u64::from(pct), Ordering::Relaxed);
            (self.callback)(ActiveUploadProgress {
                session_client_id: self.session_client_id.clone(),
                file_name: self.file_name.clone(),
                bytes_sent: sent,
                total_bytes: self.total_bytes,
                percent: pct,
            });
        }
    }
}

pub struct MultipartUploadReader {
    boundary: String,
    total_len: u64,
    stage: MultipartStage,
    audio_file: Option<(File, u64)>,
    suffix_bytes: Option<Vec<u8>>,
    progress: Option<ProgressTracker>,
}

impl MultipartUploadReader {
    pub fn new(meta_json_bytes: &[u8], audio_path: &Path) -> Result<Self> {
        Self::new_with_progress(meta_json_bytes, audio_path, None)
    }

    pub fn new_with_progress(
        meta_json_bytes: &[u8],
        audio_path: &Path,
        progress: Option<(String, String, UploadProgressCallback)>,
    ) -> Result<Self> {
        let audio_file = File::open(audio_path)
            .with_context(|| format!("failed to open audio file {}", audio_path.display()))?;
        let audio_len = audio_file
            .metadata()
            .with_context(|| format!("failed to stat audio file {}", audio_path.display()))?
            .len();

        let boundary = format!("heard-boundary-{}", Uuid::new_v4().simple());
        let upload_filename = AUDIO_FILE_OGG;
        let audio_content_type = AUDIO_MIME_OGG;

        let mut prefix = Vec::with_capacity(meta_json_bytes.len() + 256);
        prefix.extend_from_slice(b"--");
        prefix.extend_from_slice(boundary.as_bytes());
        prefix.extend_from_slice(b"\r\n");
        prefix.extend_from_slice(b"Content-Disposition: form-data; name=\"meta\"\r\n");
        prefix.extend_from_slice(b"Content-Type: application/json\r\n\r\n");
        prefix.extend_from_slice(meta_json_bytes);
        prefix.extend_from_slice(b"\r\n--");
        prefix.extend_from_slice(boundary.as_bytes());
        prefix.extend_from_slice(b"\r\n");
        prefix.extend_from_slice(
            format!(
                "Content-Disposition: form-data; name=\"audio\"; filename=\"{upload_filename}\"\r\n"
            )
            .as_bytes(),
        );
        prefix.extend_from_slice(format!("Content-Type: {audio_content_type}\r\n\r\n").as_bytes());

        let mut suffix = Vec::with_capacity(boundary.len() + 16);
        suffix.extend_from_slice(b"\r\n--");
        suffix.extend_from_slice(boundary.as_bytes());
        suffix.extend_from_slice(b"--\r\n");

        let total_len = (prefix.len() as u64)
            .checked_add(audio_len)
            .and_then(|v| v.checked_add(suffix.len() as u64))
            .context("multipart body length overflow")?;

        let tracker = progress.map(|(session_client_id, file_name, callback)| {
            callback(ActiveUploadProgress {
                session_client_id: session_client_id.clone(),
                file_name: file_name.clone(),
                bytes_sent: 0,
                total_bytes: total_len,
                percent: 0,
            });
            ProgressTracker {
                session_client_id,
                file_name,
                total_bytes: total_len,
                bytes_sent: AtomicU64::new(0),
                last_reported_percent: AtomicU64::new(0),
                callback,
            }
        });

        Ok(Self {
            boundary,
            total_len,
            stage: MultipartStage::Prefix(Cursor::new(prefix)),
            audio_file: Some((audio_file, audio_len)),
            suffix_bytes: Some(suffix),
            progress: tracker,
        })
    }

    pub fn content_type(&self) -> String {
        format!("multipart/form-data; boundary={}", self.boundary)
    }

    pub fn content_length(&self) -> u64 {
        self.total_len
    }
}

impl Read for MultipartUploadReader {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        if buf.is_empty() {
            return Ok(0);
        }
        loop {
            match &mut self.stage {
                MultipartStage::Prefix(cursor) => {
                    let n = cursor.read(buf)?;
                    if n > 0 {
                        if let Some(ref tracker) = self.progress {
                            tracker.record_bytes(n);
                        }
                        return Ok(n);
                    }
                    let (file, remaining) = self
                        .audio_file
                        .take()
                        .expect("audio file present on prefix transition");
                    self.stage = MultipartStage::Audio { file, remaining };
                }
                MultipartStage::Audio { file, remaining } => {
                    if *remaining == 0 {
                        let suffix = self
                            .suffix_bytes
                            .take()
                            .expect("suffix present on audio transition");
                        self.stage = MultipartStage::Suffix(Cursor::new(suffix));
                        continue;
                    }
                    let max_read = ((*remaining).min(buf.len() as u64)) as usize;
                    let n = file.read(&mut buf[..max_read])?;
                    if n == 0 {
                        return Err(io::Error::new(
                            io::ErrorKind::UnexpectedEof,
                            "audio file truncated while streaming multipart upload",
                        ));
                    }
                    *remaining -= n as u64;
                    if let Some(ref tracker) = self.progress {
                        tracker.record_bytes(n);
                    }
                    return Ok(n);
                }
                MultipartStage::Suffix(cursor) => {
                    let n = cursor.read(buf)?;
                    if n > 0 {
                        if let Some(ref tracker) = self.progress {
                            tracker.record_bytes(n);
                        }
                        return Ok(n);
                    }
                    self.stage = MultipartStage::Done;
                }
                MultipartStage::Done => return Ok(0),
            }
        }
    }
}

pub struct Uploader {
    config: UploaderConfig,
    agent: ureq::Agent,
    api_agent: ureq::Agent,
}

impl Uploader {
    pub fn new(config: UploaderConfig) -> Result<Self> {
        if config.server_url.trim().is_empty() {
            bail!("server_url must not be empty");
        }
        let effective_idle = config.idle_timeout.min(config.request_timeout);
        let effective_response = if config.request_timeout != DEFAULT_REQUEST_TIMEOUT {
            config.response_timeout.min(config.request_timeout)
        } else {
            config.response_timeout
        };
        let tls = TlsConfig::builder()
            .provider(TlsProvider::NativeTls)
            .root_certs(RootCerts::PlatformVerifier)
            .build();
        // Progress/idle-aware timeouts without a rigid 300s global ceiling so slow large uploads
        // making steady progress succeed while stalled connections abort cleanly; redirects are
        // strictly disabled (`max_redirects(0)`) so Bearer credentials are never forwarded.
        let agent_cfg = ureq::Agent::config_builder()
            .tls_config(tls.clone())
            .http_status_as_error(false)
            .max_redirects(0)
            .timeout_connect(Some(config.connect_timeout))
            .timeout_per_write(Some(effective_idle))
            .timeout_per_read(Some(effective_idle))
            .timeout_recv_response(Some(effective_response))
            .timeout_recv_body(Some(effective_idle))
            .timeout_await_100(Some(config.await_100_timeout))
            .build();
        let agent = ureq::Agent::new_with_config(agent_cfg);

        let api_cfg = ureq::Agent::config_builder()
            .tls_config(tls)
            .http_status_as_error(false)
            .max_redirects(0)
            .timeout_connect(Some(config.connect_timeout.min(DEFAULT_POLL_TIMEOUT)))
            .timeout_global(Some(DEFAULT_POLL_TIMEOUT))
            .build();
        let api_agent = ureq::Agent::new_with_config(api_cfg);

        Ok(Self {
            config,
            agent,
            api_agent,
        })
    }

    pub fn server_url(&self) -> &str {
        &self.config.server_url
    }

    fn effective_auth_token(&self) -> Option<String> {
        self.config.effective_auth_token()
    }

    pub fn upload_entry(&self, entry: &OutboxEntry) -> Result<UploadAttemptOutcome> {
        self.upload_entry_with_progress(entry, None)
    }

    pub fn upload_entry_with_progress(
        &self,
        entry: &OutboxEntry,
        progress_cb: Option<UploadProgressCallback>,
    ) -> Result<UploadAttemptOutcome> {
        if let Err(err) = entry.meta.validate_desktop_outbox_invariants() {
            return Ok(UploadAttemptOutcome::PermanentError {
                http_status: None,
                message: format!(
                    "local outbox metadata failed desktop single-file dual-track validation: {err:#}"
                ),
            });
        }
        let meta_bytes = match entry.meta.to_validated_json_bytes() {
            Ok(bytes) => bytes,
            Err(err) => {
                return Ok(UploadAttemptOutcome::PermanentError {
                    http_status: None,
                    message: format!(
                        "outbox entry failed metadata schema validation before upload: {err:#}"
                    ),
                });
            }
        };
        let file_name = entry
            .audio_path
            .file_name()
            .and_then(|n| n.to_str())
            .unwrap_or(AUDIO_FILE_OGG)
            .to_owned();
        let reader = match MultipartUploadReader::new_with_progress(
            &meta_bytes,
            &entry.audio_path,
            progress_cb.map(|cb| (entry.session_client_id.clone(), file_name, cb)),
        ) {
            Ok(r) => r,
            Err(err) => {
                return Ok(UploadAttemptOutcome::RetryableError {
                    http_status: None,
                    message: format!("local audio read error: {err:#}"),
                });
            }
        };
        let content_type = reader.content_type();
        let content_length = reader.content_length().to_string();
        let url = self.config.upload_endpoint();

        let mut req = self
            .agent
            .post(&url)
            .header("Content-Type", &content_type)
            .header("Content-Length", &content_length)
            .header("Expect", "100-continue");
        if let Some(ref tok) = self.effective_auth_token() {
            req = req.header("Authorization", &format!("Bearer {tok}"));
        }

        let response = match req.send(ureq::SendBody::from_owned_reader(reader)) {
            Ok(resp) => resp,
            Err(ureq::Error::TooManyRedirects) => {
                return Ok(UploadAttemptOutcome::RetryableError {
                    http_status: None,
                    message: "unexpected HTTP redirect (redirects disabled to protect credentials)"
                        .to_owned(),
                });
            }
            Err(err) => {
                return Ok(UploadAttemptOutcome::RetryableError {
                    http_status: None,
                    message: format!("transport error: {err}"),
                });
            }
        };

        let status = response.status().as_u16();
        let mut body_bytes = Vec::new();
        let mut body_reader = response.into_body().into_reader().take(MAX_ERROR_BODY_BYTES as u64);
        let _ = body_reader.read_to_end(&mut body_bytes);

        match status {
            200 | 201 => match serde_json::from_slice::<UploadSuccessResponse>(&body_bytes) {
                Ok(mut parsed) => {
                    let (Ok(session_id), Ok(job_id)) = (
                        validate_server_id(&parsed.session_id),
                        validate_server_id(&parsed.job_id),
                    ) else {
                        return Ok(UploadAttemptOutcome::RetryableError {
                            http_status: Some(status),
                            message: format!(
                                "server returned HTTP {status} with missing or invalid session_id/job_id (response body omitted)"
                            ),
                        });
                    };
                    let expected_dedup = status == 200;
                    if parsed.deduplicated != expected_dedup {
                        return Ok(UploadAttemptOutcome::RetryableError {
                            http_status: Some(status),
                            message: format!(
                                "server returned contradictory HTTP {status} response (expected deduplicated={expected_dedup}, got {})",
                                parsed.deduplicated
                            ),
                        });
                    }
                    parsed.session_id = session_id;
                    parsed.job_id = job_id;
                    Ok(UploadAttemptOutcome::Uploaded(parsed))
                }
                Err(_) => Ok(UploadAttemptOutcome::RetryableError {
                    http_status: Some(status),
                    message: format!(
                        "server returned HTTP {status} with invalid or incomplete JSON (response body omitted)"
                    ),
                }),
            },
            300..=399 => Ok(UploadAttemptOutcome::RetryableError {
                http_status: Some(status),
                message: format!(
                    "unexpected redirect (HTTP {status}); redirects disabled to protect credentials"
                ),
            }),
            400 | 413 | 415 | 422 => Ok(UploadAttemptOutcome::PermanentError {
                http_status: Some(status),
                message: match status {
                    413 => "HTTP 413 Payload Too Large (exceeds server upload limit; raise server --max-upload-bytes or use shorter recordings)".to_owned(),
                    415 => "HTTP 415 Unsupported Media Type (server rejected audio codec/content type)".to_owned(),
                    400 => "HTTP 400 Bad Request (server rejected upload payload)".to_owned(),
                    _ => "HTTP 422 Unprocessable Entity (server rejected upload metadata)".to_owned(),
                },
            }),
            401 | 403 => Ok(UploadAttemptOutcome::RetryableError {
                http_status: Some(status),
                message: format!(
                    "authentication error (HTTP {status}): verify --auth-token; audio preserved in outbox"
                ),
            }),
            408 => Ok(UploadAttemptOutcome::RetryableError {
                http_status: Some(status),
                message: "HTTP 408 Request Timeout (retryable)".to_owned(),
            }),
            429 => Ok(UploadAttemptOutcome::RetryableError {
                http_status: Some(status),
                message: "HTTP 429 Too Many Requests (retryable)".to_owned(),
            }),
            500..=599 => Ok(UploadAttemptOutcome::RetryableError {
                http_status: Some(status),
                message: format!("HTTP {status} server error (retryable)"),
            }),
            other => Ok(UploadAttemptOutcome::RetryableError {
                http_status: Some(other),
                message: format!("unexpected HTTP {other} response (retryable)"),
            }),
        }
    }

    pub fn poll_job_status(&self, job_id: &str) -> Result<PollJobOutcome> {
        let clean_id = validate_server_id(job_id)?;
        let url = format!("{}/api/v1/jobs/{clean_id}", self.config.base_url());
        let mut req = self.api_agent.get(&url);
        if let Some(ref tok) = self.effective_auth_token() {
            req = req.header("Authorization", &format!("Bearer {tok}"));
        }
        let resp = req
            .call()
            .map_err(|e| anyhow::anyhow!("job status request failed: {}", describe_probe_transport_error(&e)))?;
        let status = resp.status().as_u16();
        if status == 404 {
            return Ok(PollJobOutcome::NotFound);
        }
        if status != 200 {
            bail!("job status returned HTTP {status}");
        }
        let (body, truncated) = read_bounded_body(resp.into_body().into_reader(), MAX_POLL_BODY_BYTES)
            .context("failed to read job status body")?;
        if truncated {
            bail!("job status response exceeded size limit");
        }
        let parsed: PolledJobStatus =
            serde_json::from_slice(&body).context("failed to parse job status JSON")?;
        Ok(PollJobOutcome::Found(parsed))
    }

    pub fn fetch_session_detail(&self, session_id: &str) -> Result<PolledSessionDetail> {
        let clean_id = validate_server_id(session_id)?;
        let url = format!("{}/api/v1/sessions/{clean_id}", self.config.base_url());
        let mut req = self.api_agent.get(&url);
        if let Some(ref tok) = self.effective_auth_token() {
            req = req.header("Authorization", &format!("Bearer {tok}"));
        }
        let resp = req
            .call()
            .map_err(|e| anyhow::anyhow!("session detail request failed: {}", describe_probe_transport_error(&e)))?;
        let status = resp.status().as_u16();
        if status != 200 {
            bail!("session detail returned HTTP {status}");
        }
        let (body, truncated) = read_bounded_body(resp.into_body().into_reader(), MAX_POLL_BODY_BYTES)
            .context("failed to read session detail body")?;
        if truncated {
            bail!("session detail response exceeded size limit");
        }
        serde_json::from_slice(&body).context("failed to parse session detail JSON")
    }

    pub fn patch_session_metadata(
        &self,
        session_id: &str,
        title: Option<&str>,
        tags: Option<&[String]>,
    ) -> Result<()> {
        let clean_id = validate_server_id(session_id)?;
        let mut payload = serde_json::Map::new();
        if let Some(t) = title {
            let trimmed = t.trim();
            if !trimmed.is_empty() {
                payload.insert("title".to_owned(), serde_json::Value::String(trimmed.to_owned()));
            }
        }
        if let Some(tag_list) = tags {
            let cleaned: Vec<serde_json::Value> = tag_list
                .iter()
                .map(|s| s.trim())
                .filter(|s| !s.is_empty())
                .map(|s| serde_json::Value::String(s.to_owned()))
                .collect();
            payload.insert("tags".to_owned(), serde_json::Value::Array(cleaned));
        }
        if payload.is_empty() {
            return Ok(());
        }
        let body = serde_json::to_vec(&serde_json::Value::Object(payload))
            .context("failed to serialize PATCH session metadata payload")?;
        let url = format!("{}/api/v1/sessions/{clean_id}", self.config.base_url());
        let mut req = self
            .api_agent
            .patch(&url)
            .header("Content-Type", "application/json");
        if let Some(ref tok) = self.effective_auth_token() {
            req = req.header("Authorization", &format!("Bearer {tok}"));
        }
        let resp = req
            .send(body)
            .map_err(|e| anyhow::anyhow!("PATCH session metadata failed: {}", describe_probe_transport_error(&e)))?;
        let status = resp.status().as_u16();
        if !(200..300).contains(&status) {
            bail!("server rejected session metadata update (HTTP {status})");
        }
        Ok(())
    }

    pub fn flush_outbox(&self, outbox: &Outbox, ignore_backoff: bool) -> Result<FlushReport> {
        self.flush_outbox_with_progress(outbox, ignore_backoff, None, None)
    }

    pub fn flush_outbox_cancellable(
        &self,
        outbox: &Outbox,
        ignore_backoff: bool,
        stop_flag: Option<&AtomicBool>,
    ) -> Result<FlushReport> {
        self.flush_outbox_with_progress(outbox, ignore_backoff, stop_flag, None)
    }

    pub fn flush_outbox_with_progress(
        &self,
        outbox: &Outbox,
        ignore_backoff: bool,
        stop_flag: Option<&AtomicBool>,
        progress_cb: Option<UploadProgressCallback>,
    ) -> Result<FlushReport> {
        let due = outbox.due_entries(now_utc(), ignore_backoff)?;
        let recent_store = RecentUploadsStore::new(outbox.data_dir());
        let mut report = FlushReport::default();

        for candidate in due {
            if stop_flag.is_some_and(|flag| flag.load(Ordering::Acquire)) {
                break;
            }

            let _session_lock = match OutboxSessionLock::try_acquire(&candidate.dir) {
                Ok(Some(lock)) => lock,
                Ok(None) => continue,
                Err(err) => {
                    eprintln!(
                        "uploader: warning: failed to lock outbox session {}: {err:#}",
                        candidate.dir.display()
                    );
                    report.retryable_failed += 1;
                    continue;
                }
            };

            let entry = match outbox.reload_entry(&candidate.dir) {
                Ok(Some(reloaded)) => reloaded,
                Ok(None) => continue,
                Err(err) => {
                    eprintln!(
                        "uploader: warning: failed to reload outbox session {}: {err:#}",
                        candidate.dir.display()
                    );
                    report.retryable_failed += 1;
                    continue;
                }
            };

            if entry.state.status != UploadStatus::Pending
                || (!ignore_backoff && !entry.state.is_due(now_utc()))
            {
                continue;
            }

            report.attempted += 1;
            match self.upload_entry_with_progress(&entry, progress_cb.clone())? {
                UploadAttemptOutcome::Uploaded(resp) => {
                    let uploaded_at = format_rfc3339_utc(now_utc()).unwrap_or_default();
                    let final_dir = outbox.complete_upload(&entry, self.config.retain_uploaded)?;
                    let receipt = UploadReceipt {
                        session_client_id: entry.session_client_id.clone(),
                        session_id: resp.session_id.clone(),
                        job_id: resp.job_id.clone(),
                        uploaded_at: uploaded_at.clone(),
                        deduplicated: resp.deduplicated,
                    };
                    if let Some(ref retained_dir) = final_dir
                        && let Err(err) = outbox.write_upload_receipt(retained_dir, &receipt)
                    {
                        eprintln!(
                            "uploader: warning: failed to persist upload_receipt.json for {}: {err:#}",
                            entry.session_client_id
                        );
                    }
                    let job_status = if resp.status.trim().is_empty() {
                        "queued".to_owned()
                    } else {
                        resp.status.trim().to_owned()
                    };
                    let record = UploadedSessionRecord {
                        session_client_id: entry.session_client_id.clone(),
                        server_url: self.config.base_url(),
                        session_id: resp.session_id.clone(),
                        job_id: resp.job_id.clone(),
                        source_app: entry
                            .meta
                            .source_app
                            .clone()
                            .unwrap_or_else(|| "unknown".to_owned()),
                        title_hint: entry.meta.title_hint.clone(),
                        tags: entry.meta.tags.clone().unwrap_or_default(),
                        ended_at: entry
                            .meta
                            .ended_at
                            .clone()
                            .or_else(|| Some(entry.meta.started_at.clone())),
                        uploaded_at,
                        deduplicated: resp.deduplicated,
                        job_status,
                        job_stage: None,
                        failed_stage: None,
                        summary_title: None,
                        summary_ready_notified: false,
                        echo_detected: false,
                        echo_segments_removed: 0,
                        echo_bleed_ratio: 0.0,
                        echo_tip_notified: false,
                    };
                    if let Err(err) = recent_store.record_upload(record) {
                        eprintln!(
                            "uploader: warning: failed to persist recent_uploads.json for {}: {err:#}",
                            entry.session_client_id
                        );
                    }
                    report
                        .uploaded_destinations
                        .insert(entry.session_client_id.clone(), final_dir);
                    report.uploaded_receipts.push(receipt);
                    report.uploaded += 1;
                    if resp.deduplicated {
                        report.deduplicated += 1;
                    }
                    eprintln!(
                        "{}",
                        format_upload_success_log(&entry.session_client_id, resp.deduplicated)
                    );
                }
                UploadAttemptOutcome::RetryableError {
                    http_status,
                    message,
                } => {
                    let mut next_state = entry.state.clone();
                    let delay = next_state.record_retryable_failure(
                        now_utc(),
                        message.clone(),
                        self.config.base_backoff,
                        self.config.max_backoff,
                    )?;
                    if let Err(err) = outbox.save_state(&entry, &next_state) {
                        eprintln!(
                            "uploader: warning: failed to persist retry state for {}: {err:#}",
                            entry.session_client_id
                        );
                    }
                    report.retryable_failed += 1;
                    report.last_error_kind = Some(classify_safe_error_summary(&message));
                    eprintln!(
                        "uploader: retryable failure for {} (status={:?}, attempt={}, retry_in={}s): {}",
                        entry.session_client_id,
                        http_status,
                        next_state.attempts,
                        delay.as_secs(),
                        message
                    );
                }
                UploadAttemptOutcome::PermanentError {
                    http_status,
                    message,
                } => {
                    let mut next_state = entry.state.clone();
                    next_state.record_permanent_failure(message.clone());
                    if let Err(err) = outbox.save_state(&entry, &next_state) {
                        eprintln!(
                            "uploader: warning: failed to persist permanent failure state for {}: {err:#}",
                            entry.session_client_id
                        );
                    }
                    report.permanent_failed += 1;
                    report.last_error_kind = Some(classify_safe_error_summary(&message));
                    eprintln!(
                        "uploader: permanent failure for {} (status={:?}): {}",
                        entry.session_client_id, http_status, message
                    );
                }
            }
        }

        report.remaining_pending = outbox.summary()?.pending;
        Ok(report)
    }

    /// Directly retries `FailedPermanent` entries while holding `OutboxSessionLock` throughout
    /// each upload so a running daemon with different settings (e.g. `retain_uploaded: false`)
    /// cannot race to steal and delete the entry before this CLI upload finishes.
    pub fn retry_failed_permanent_outbox(&self, outbox: &Outbox) -> Result<(usize, FlushReport)> {
        let entries = outbox.list()?;
        let recent_store = RecentUploadsStore::new(outbox.data_dir());
        let mut reset_count = 0usize;
        let mut report = FlushReport::default();

        for candidate in entries {
            if candidate.state.status != UploadStatus::FailedPermanent {
                continue;
            }
            let _session_lock = match OutboxSessionLock::try_acquire(&candidate.dir) {
                Ok(Some(lock)) => lock,
                Ok(None) => continue,
                Err(err) => {
                    eprintln!(
                        "uploader: warning: failed to lock failed outbox session {}: {err:#}",
                        candidate.dir.display()
                    );
                    report.retryable_failed += 1;
                    continue;
                }
            };
            let Some(entry) = outbox.reload_entry(&candidate.dir)? else {
                continue;
            };
            if entry.state.status != UploadStatus::FailedPermanent {
                continue;
            }
            reset_count += 1;
            report.attempted += 1;
            match self.upload_entry_with_progress(&entry, None)? {
                UploadAttemptOutcome::Uploaded(resp) => {
                    let uploaded_at = format_rfc3339_utc(now_utc()).unwrap_or_default();
                    let final_dir = outbox.complete_upload(&entry, self.config.retain_uploaded)?;
                    let receipt = UploadReceipt {
                        session_client_id: entry.session_client_id.clone(),
                        session_id: resp.session_id.clone(),
                        job_id: resp.job_id.clone(),
                        uploaded_at: uploaded_at.clone(),
                        deduplicated: resp.deduplicated,
                    };
                    if let Some(ref retained_dir) = final_dir {
                        let _ = outbox.write_upload_receipt(retained_dir, &receipt);
                    }
                    let job_status = if resp.status.trim().is_empty() {
                        "queued".to_owned()
                    } else {
                        resp.status.trim().to_owned()
                    };
                    let record = UploadedSessionRecord {
                        session_client_id: entry.session_client_id.clone(),
                        server_url: self.config.base_url(),
                        session_id: resp.session_id.clone(),
                        job_id: resp.job_id.clone(),
                        source_app: entry
                            .meta
                            .source_app
                            .clone()
                            .unwrap_or_else(|| "unknown".to_owned()),
                        title_hint: entry.meta.title_hint.clone(),
                        tags: entry.meta.tags.clone().unwrap_or_default(),
                        ended_at: entry
                            .meta
                            .ended_at
                            .clone()
                            .or_else(|| Some(entry.meta.started_at.clone())),
                        uploaded_at,
                        deduplicated: resp.deduplicated,
                        job_status,
                        job_stage: None,
                        failed_stage: None,
                        summary_title: None,
                        summary_ready_notified: false,
                        echo_detected: false,
                        echo_segments_removed: 0,
                        echo_bleed_ratio: 0.0,
                        echo_tip_notified: false,
                    };
                    let _ = recent_store.record_upload(record);
                    report
                        .uploaded_destinations
                        .insert(entry.session_client_id.clone(), final_dir);
                    report.uploaded_receipts.push(receipt);
                    report.uploaded += 1;
                    if resp.deduplicated {
                        report.deduplicated += 1;
                    }
                }
                UploadAttemptOutcome::RetryableError { message, .. } => {
                    let mut next_state = crate::outbox::UploadState::new_pending();
                    let _ = next_state.record_retryable_failure(
                        now_utc(),
                        message.clone(),
                        self.config.base_backoff,
                        self.config.max_backoff,
                    )?;
                    let _ = outbox.save_state(&entry, &next_state);
                    report.retryable_failed += 1;
                    report.last_error_kind = Some(classify_safe_error_summary(&message));
                }
                UploadAttemptOutcome::PermanentError { message, .. } => {
                    let mut next_state = entry.state.clone();
                    next_state.record_permanent_failure(message.clone());
                    let _ = outbox.save_state(&entry, &next_state);
                    report.permanent_failed += 1;
                    report.last_error_kind = Some(classify_safe_error_summary(&message));
                }
            }
        }

        report.remaining_pending = outbox.summary()?.pending;
        Ok((reset_count, report))
    }
}

fn deserialize_non_empty_opt_string<'de, D>(
    deserializer: D,
) -> std::result::Result<Option<String>, D::Error>
where
    D: serde::Deserializer<'de>,
{
    let raw = Option::<String>::deserialize(deserializer)?;
    Ok(raw
        .map(|s| s.trim().to_owned())
        .filter(|s| !s.is_empty()))
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct LocalInferRuntimeParams {
    #[serde(default)]
    pub backend: String,
    #[serde(default)]
    pub threads: i32,
    #[serde(default)]
    pub preload: bool,
    #[serde(default)]
    pub idle_unload_sec: u64,
    #[serde(default)]
    pub max_upload_bytes: u64,
    #[serde(default)]
    pub upload_timeout_sec: u64,
    #[serde(default)]
    pub auto_download: bool,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct LocalInferNodeStatus {
    #[serde(default)]
    pub configured: bool,
    #[serde(default)]
    pub discovered: bool,
    #[serde(default)]
    pub active: bool,
    #[serde(default)]
    pub online: bool,
    #[serde(
        default,
        skip_serializing_if = "Option::is_none",
        deserialize_with = "deserialize_non_empty_opt_string"
    )]
    pub url: Option<String>,
    #[serde(
        default,
        skip_serializing_if = "Option::is_none",
        deserialize_with = "deserialize_non_empty_opt_string"
    )]
    pub device: Option<String>,
    #[serde(
        default,
        skip_serializing_if = "Option::is_none",
        deserialize_with = "deserialize_non_empty_opt_string"
    )]
    pub asr_backend: Option<String>,
    #[serde(
        default,
        skip_serializing_if = "Option::is_none",
        deserialize_with = "deserialize_non_empty_opt_string"
    )]
    pub diarizer_backend: Option<String>,
    #[serde(
        default,
        skip_serializing_if = "Option::is_none",
        deserialize_with = "deserialize_non_empty_opt_string"
    )]
    pub aligner_backend: Option<String>,
    #[serde(default)]
    pub models_loaded: bool,
    #[serde(default)]
    pub active_jobs: usize,
    #[serde(default)]
    pub queued_jobs: usize,
    #[serde(default)]
    pub max_queue_size: usize,
    #[serde(default)]
    pub queue_depth: usize,
    #[serde(default)]
    pub paused: bool,
    #[serde(
        default,
        skip_serializing_if = "Option::is_none",
        deserialize_with = "deserialize_non_empty_opt_string"
    )]
    pub paused_at: Option<String>,
    #[serde(
        default,
        skip_serializing_if = "Option::is_none",
        deserialize_with = "deserialize_non_empty_opt_string"
    )]
    pub pause_reason: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub runtime: Option<LocalInferRuntimeParams>,
    #[serde(
        default,
        skip_serializing_if = "Option::is_none",
        deserialize_with = "deserialize_non_empty_opt_string"
    )]
    pub last_checked_at: Option<String>,
    #[serde(
        default,
        skip_serializing_if = "Option::is_none",
        deserialize_with = "deserialize_non_empty_opt_string"
    )]
    pub last_error: Option<String>,
    /// True when synthesized from a legacy `/api/v1/capabilities` payload that exposed only
    /// `local_infer_active`/`local_infer_online` without the nested `local_infer` object.
    #[serde(default, skip_serializing_if = "is_false")]
    pub legacy_summary_only: bool,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum LocalInferControlOutcome {
    Ok {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        paused: Option<bool>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        aborted_jobs: Option<usize>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        woken_jobs: Option<usize>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        unloaded: Option<bool>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        local_infer: Option<Box<LocalInferNodeStatus>>,
    },
    Busy,
    Unsupported {
        status: u16,
    },
    AuthFailed {
        status: u16,
    },
    ServerError {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        status: Option<u16>,
        detail: String,
    },
    Unreachable {
        detail: String,
    },
    InvalidConfig {
        detail: String,
    },
}

fn is_false(v: &bool) -> bool {
    !*v
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ServerCapabilities {
    pub version: String,
    pub max_upload_bytes: u64,
    #[serde(default)]
    pub timezone: String,
    #[serde(default)]
    pub asr_configured: bool,
    #[serde(default)]
    pub asr_backend: String,
    #[serde(default)]
    pub local_infer_active: bool,
    #[serde(default)]
    pub local_infer_online: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub local_infer: Option<LocalInferNodeStatus>,
    #[serde(default)]
    pub llm_configured: bool,
    #[serde(default)]
    pub correction_enabled: bool,
    #[serde(default)]
    pub embedding_configured: bool,
    #[serde(default)]
    pub voiceprint_enabled: bool,
}

impl ServerCapabilities {
    pub fn to_ops_status(&self) -> ServerOpsStatus {
        let local_infer = self.local_infer.clone().or_else(|| {
            if self.local_infer_active || self.local_infer_online {
                Some(LocalInferNodeStatus {
                    active: self.local_infer_active,
                    online: self.local_infer_online,
                    legacy_summary_only: true,
                    ..LocalInferNodeStatus::default()
                })
            } else {
                None
            }
        });
        ServerOpsStatus {
            asr_configured: self.asr_configured,
            asr_backend: self.asr_backend.clone(),
            voiceprint_enabled: self.voiceprint_enabled,
            local_infer,
        }
    }
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ServerOpsStatus {
    #[serde(default)]
    pub asr_configured: bool,
    #[serde(default)]
    pub asr_backend: String,
    #[serde(default)]
    pub voiceprint_enabled: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub local_infer: Option<LocalInferNodeStatus>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum ServerOpsOutcome {
    Available { status: Box<ServerOpsStatus> },
    LegacyServer,
    AuthFailed { status: u16 },
    NotHeardServer { status: u16, detail: String },
    Unreachable { detail: String },
    InvalidConfig { detail: String },
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ServerOpsReport {
    pub normalized_url: Option<String>,
    pub outcome: ServerOpsOutcome,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum ConnectionCheckStatus {
    Connected { latency_ms: u64 },
    AuthFailed { status: u16 },
    NotHeardServer { status: u16, detail: String },
    Unreachable { detail: String },
    InvalidConfig { detail: String },
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ServerConnectionReport {
    pub normalized_url: Option<String>,
    pub status: ConnectionCheckStatus,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub capabilities: Option<ServerCapabilities>,
}

impl ServerConnectionReport {
    pub fn is_connected(&self) -> bool {
        matches!(self.status, ConnectionCheckStatus::Connected { .. })
    }
}

fn describe_probe_io_error(io_err: &io::Error) -> String {
    if let Some(ureq_err) = io_err
        .get_ref()
        .and_then(|e| e.downcast_ref::<ureq::Error>())
    {
        return describe_probe_transport_error(ureq_err);
    }
    match io_err.kind() {
        io::ErrorKind::ConnectionRefused => "connection refused".to_owned(),
        io::ErrorKind::TimedOut | io::ErrorKind::WouldBlock => "connection timed out".to_owned(),
        io::ErrorKind::ConnectionReset | io::ErrorKind::ConnectionAborted => {
            "connection reset by peer".to_owned()
        }
        io::ErrorKind::UnexpectedEof => "server closed connection unexpectedly".to_owned(),
        _ => "network I/O error".to_owned(),
    }
}

fn describe_probe_transport_error(err: &ureq::Error) -> String {
    match err {
        ureq::Error::Timeout(_) => "connection timed out".to_owned(),
        ureq::Error::HostNotFound => "host not found (DNS lookup failed)".to_owned(),
        ureq::Error::ConnectionFailed => "connection failed".to_owned(),
        ureq::Error::Tls(_) | ureq::Error::NativeTls(_) => "TLS handshake failed".to_owned(),
        ureq::Error::Protocol(_) => "invalid HTTP response from server".to_owned(),
        ureq::Error::Io(io_err) => describe_probe_io_error(io_err),
        _ => "network request failed".to_owned(),
    }
}

fn read_bounded_body(reader: impl Read, limit: usize) -> io::Result<(Vec<u8>, bool)> {
    let mut buf = Vec::new();
    reader.take((limit + 1) as u64).read_to_end(&mut buf)?;
    if buf.len() > limit {
        buf.truncate(limit);
        Ok((buf, true))
    } else {
        Ok((buf, false))
    }
}

fn is_valid_healthz_body(body: &[u8]) -> bool {
    serde_json::from_slice::<serde_json::Value>(body)
        .ok()
        .and_then(|v| {
            let obj = v.as_object()?;
            Some(obj.get("status").and_then(|s| s.as_str()) == Some("ok"))
        })
        .unwrap_or(false)
}

fn is_valid_hotwords_body(body: &[u8]) -> bool {
    serde_json::from_slice::<serde_json::Value>(body)
        .ok()
        .and_then(|v| v.as_object()?.get("hotwords")?.as_array().map(|_| ()))
        .is_some()
}

fn parse_capabilities_body(body: &[u8]) -> Option<ServerCapabilities> {
    let val = serde_json::from_slice::<serde_json::Value>(body).ok()?;
    let version = {
        let obj = val.as_object()?;
        let version = obj.get("version")?.as_str()?.trim();
        if version.is_empty() {
            return None;
        }
        let _ = obj.get("max_upload_bytes")?.as_u64()?;
        version.to_owned()
    };
    let mut caps: ServerCapabilities = serde_json::from_value(val).ok()?;
    caps.version = version;
    Some(caps)
}

fn parse_ops_status_body(body: &[u8]) -> Option<ServerOpsStatus> {
    let val = serde_json::from_slice::<serde_json::Value>(body).ok()?;
    let obj = val.as_object()?;
    if !obj.contains_key("asr_configured")
        && !obj.contains_key("asr_backend")
        && !obj.contains_key("local_infer")
    {
        return None;
    }
    if let Some(li) = obj.get("local_infer")
        && !li.is_null()
        && !li.is_object()
    {
        return None;
    }
    serde_json::from_value(val).ok()
}

fn build_probe_agent(timeout: Duration) -> ureq::Agent {
    let tls = TlsConfig::builder()
        .provider(TlsProvider::NativeTls)
        .root_certs(RootCerts::PlatformVerifier)
        .build();
    let agent_cfg = ureq::Agent::config_builder()
        .tls_config(tls)
        .http_status_as_error(false)
        .max_redirects(0)
        .timeout_connect(Some(timeout))
        .timeout_global(Some(timeout))
        .build();
    ureq::Agent::new_with_config(agent_cfg)
}

/// Probes whether `server_url` is a reachable `heard` server, whether `auth_token`
/// (if provided) passes Bearer authentication on `GET /api/v1/capabilities` (degrading cleanly
/// to `GET /api/v1/hotwords` on older servers), and returns discovered server capabilities.
///
/// Redirects are strictly disabled (`max_redirects(0)`) so `Authorization: Bearer <token>`
/// can never be forwarded to a redirect target, and `/healthz` is probed without auth first.
pub fn probe_server_connection(
    server_url: &str,
    auth_token: Option<&str>,
) -> ServerConnectionReport {
    probe_server_connection_with_timeout(server_url, auth_token, DEFAULT_PROBE_TIMEOUT)
}

pub fn probe_server_connection_with_timeout(
    server_url: &str,
    auth_token: Option<&str>,
    timeout: Duration,
) -> ServerConnectionReport {
    let normalized_url = match crate::cli::normalize_server_url(server_url) {
        Ok(url) => url,
        Err(err) => {
            return ServerConnectionReport {
                normalized_url: None,
                status: ConnectionCheckStatus::InvalidConfig {
                    detail: err.to_string(),
                },
                capabilities: None,
            };
        }
    };

    let clean_token = match auth_token {
        Some(raw) => {
            if raw.chars().any(char::is_control) {
                return ServerConnectionReport {
                    normalized_url: Some(normalized_url),
                    status: ConnectionCheckStatus::InvalidConfig {
                        detail: "auth token contains invalid control characters".to_owned(),
                    },
                    capabilities: None,
                };
            }
            let trimmed = raw.trim();
            if trimmed.is_empty() {
                None
            } else {
                Some(trimmed)
            }
        }
        None => None,
    };

    let agent = build_probe_agent(timeout);

    let started = Instant::now();

    // Step 1: Unauthenticated /healthz reachability & Heard identity check.
    let health_url = format!("{normalized_url}/healthz");
    let health_resp = match agent.get(&health_url).call() {
        Ok(resp) => resp,
        Err(err) => {
            return ServerConnectionReport {
                normalized_url: Some(normalized_url),
                status: ConnectionCheckStatus::Unreachable {
                    detail: describe_probe_transport_error(&err),
                },
                capabilities: None,
            };
        }
    };
    let health_status = health_resp.status().as_u16();
    if (300..400).contains(&health_status) {
        return ServerConnectionReport {
            normalized_url: Some(normalized_url),
            status: ConnectionCheckStatus::NotHeardServer {
                status: health_status,
                detail: format!("unexpected redirect (HTTP {health_status}) from /healthz"),
            },
            capabilities: None,
        };
    }
    if health_status != 200 {
        return ServerConnectionReport {
            normalized_url: Some(normalized_url),
            status: ConnectionCheckStatus::NotHeardServer {
                status: health_status,
                detail: format!("/healthz returned HTTP {health_status}"),
            },
            capabilities: None,
        };
    }
    let (health_body, health_truncated) =
        match read_bounded_body(health_resp.into_body().into_reader(), MAX_ERROR_BODY_BYTES) {
            Ok(pair) => pair,
            Err(io_err) => {
                return ServerConnectionReport {
                    normalized_url: Some(normalized_url),
                    status: ConnectionCheckStatus::Unreachable {
                        detail: describe_probe_io_error(&io_err),
                    },
                    capabilities: None,
                };
            }
        };
    if health_truncated || !is_valid_healthz_body(&health_body) {
        return ServerConnectionReport {
            normalized_url: Some(normalized_url),
            status: ConnectionCheckStatus::NotHeardServer {
                status: health_status,
                detail: "/healthz did not return expected Heard health JSON".to_owned(),
            },
            capabilities: None,
        };
    }

    // Step 2: Authenticated capabilities discovery on GET /api/v1/capabilities.
    let caps_url = format!("{normalized_url}/api/v1/capabilities");
    let mut caps_req = agent.get(&caps_url);
    if let Some(tok) = clean_token {
        caps_req = caps_req.header("Authorization", &format!("Bearer {tok}"));
    }
    let caps_resp = match caps_req.call() {
        Ok(resp) => resp,
        Err(err) => {
            return ServerConnectionReport {
                normalized_url: Some(normalized_url),
                status: ConnectionCheckStatus::Unreachable {
                    detail: describe_probe_transport_error(&err),
                },
                capabilities: None,
            };
        }
    };
    let caps_status = caps_resp.status().as_u16();
    match caps_status {
        200 => {
            return match read_bounded_body(
                caps_resp.into_body().into_reader(),
                MAX_PROBE_AUTH_BODY_BYTES,
            ) {
                Err(io_err) => ServerConnectionReport {
                    normalized_url: Some(normalized_url),
                    status: ConnectionCheckStatus::Unreachable {
                        detail: describe_probe_io_error(&io_err),
                    },
                    capabilities: None,
                },
                Ok((_, true)) => ServerConnectionReport {
                    normalized_url: Some(normalized_url),
                    status: ConnectionCheckStatus::NotHeardServer {
                        status: caps_status,
                        detail: "/api/v1/capabilities response exceeded 1 MiB limit".to_owned(),
                    },
                    capabilities: None,
                },
                Ok((caps_body, false)) => {
                    if let Some(caps) = parse_capabilities_body(&caps_body) {
                        let latency_ms =
                            started.elapsed().as_millis().min(u64::MAX as u128) as u64;
                        ServerConnectionReport {
                            normalized_url: Some(normalized_url),
                            status: ConnectionCheckStatus::Connected { latency_ms },
                            capabilities: Some(caps),
                        }
                    } else {
                        ServerConnectionReport {
                            normalized_url: Some(normalized_url),
                            status: ConnectionCheckStatus::NotHeardServer {
                                status: caps_status,
                                detail: "/api/v1/capabilities did not return expected Heard JSON"
                                    .to_owned(),
                            },
                            capabilities: None,
                        }
                    }
                }
            };
        }
        401 | 403 => {
            return ServerConnectionReport {
                normalized_url: Some(normalized_url),
                status: ConnectionCheckStatus::AuthFailed {
                    status: caps_status,
                },
                capabilities: None,
            };
        }
        300..=399 => {
            return ServerConnectionReport {
                normalized_url: Some(normalized_url),
                status: ConnectionCheckStatus::NotHeardServer {
                    status: caps_status,
                    detail: format!(
                        "unexpected redirect (HTTP {caps_status}) from /api/v1/capabilities"
                    ),
                },
                capabilities: None,
            };
        }
        // Clean degradation for older servers that do not yet expose /api/v1/capabilities.
        404 | 405 | 501 => {}
        other => {
            return ServerConnectionReport {
                normalized_url: Some(normalized_url),
                status: ConnectionCheckStatus::NotHeardServer {
                    status: other,
                    detail: format!("/api/v1/capabilities returned HTTP {other}"),
                },
                capabilities: None,
            };
        }
    }

    // Step 2b (fallback): Authenticated read-only probe against /api/v1/hotwords.
    let auth_url = format!("{normalized_url}/api/v1/hotwords");
    let mut req = agent.get(&auth_url);
    if let Some(tok) = clean_token {
        req = req.header("Authorization", &format!("Bearer {tok}"));
    }
    let auth_resp = match req.call() {
        Ok(resp) => resp,
        Err(err) => {
            return ServerConnectionReport {
                normalized_url: Some(normalized_url),
                status: ConnectionCheckStatus::Unreachable {
                    detail: describe_probe_transport_error(&err),
                },
                capabilities: None,
            };
        }
    };
    let auth_status = auth_resp.status().as_u16();

    let status = match auth_status {
        200 => {
            match read_bounded_body(
                auth_resp.into_body().into_reader(),
                MAX_PROBE_AUTH_BODY_BYTES,
            ) {
                Err(io_err) => ConnectionCheckStatus::Unreachable {
                    detail: describe_probe_io_error(&io_err),
                },
                Ok((_, true)) => ConnectionCheckStatus::NotHeardServer {
                    status: auth_status,
                    detail: "/api/v1/hotwords response exceeded 1 MiB limit".to_owned(),
                },
                Ok((auth_body, false)) => {
                    if is_valid_hotwords_body(&auth_body) {
                        let latency_ms =
                            started.elapsed().as_millis().min(u64::MAX as u128) as u64;
                        ConnectionCheckStatus::Connected { latency_ms }
                    } else {
                        ConnectionCheckStatus::NotHeardServer {
                            status: auth_status,
                            detail: "/api/v1/hotwords did not return expected Heard JSON"
                                .to_owned(),
                        }
                    }
                }
            }
        }
        401 | 403 => ConnectionCheckStatus::AuthFailed {
            status: auth_status,
        },
        300..=399 => ConnectionCheckStatus::NotHeardServer {
            status: auth_status,
            detail: format!("unexpected redirect (HTTP {auth_status}) from /api/v1/hotwords"),
        },
        other => ConnectionCheckStatus::NotHeardServer {
            status: other,
            detail: format!("/api/v1/hotwords returned HTTP {other}"),
        },
    };

    ServerConnectionReport {
        normalized_url: Some(normalized_url),
        status,
        capabilities: None,
    }
}

/// Fetches the lightweight `GET /api/v1/ops/status` snapshot from `apps/server` (appending
/// `?probe=1` when `force_probe` is `true` for manual refresh clicks).
///
/// Degrades gracefully against older Heard servers:
/// - If `/api/v1/ops/status` returns 404/405/501, falls back to `GET /api/v1/capabilities`.
/// - If `/api/v1/capabilities` also returns 404/405/501, verifies `/healthz` + `/api/v1/hotwords`
///   and returns [`ServerOpsOutcome::LegacyServer`].
pub fn fetch_server_ops_status(
    server_url: &str,
    auth_token: Option<&str>,
    force_probe: bool,
) -> ServerOpsReport {
    fetch_server_ops_status_with_timeout(server_url, auth_token, force_probe, DEFAULT_PROBE_TIMEOUT)
}

pub fn fetch_server_ops_status_with_timeout(
    server_url: &str,
    auth_token: Option<&str>,
    force_probe: bool,
    timeout: Duration,
) -> ServerOpsReport {
    let normalized_url = match crate::cli::normalize_server_url(server_url) {
        Ok(url) => url,
        Err(err) => {
            return ServerOpsReport {
                normalized_url: None,
                outcome: ServerOpsOutcome::InvalidConfig {
                    detail: err.to_string(),
                },
            };
        }
    };

    let clean_token = match auth_token {
        Some(raw) => {
            if raw.chars().any(char::is_control) {
                return ServerOpsReport {
                    normalized_url: Some(normalized_url),
                    outcome: ServerOpsOutcome::InvalidConfig {
                        detail: "auth token contains invalid control characters".to_owned(),
                    },
                };
            }
            let trimmed = raw.trim();
            if trimmed.is_empty() {
                None
            } else {
                Some(trimmed)
            }
        }
        None => None,
    };

    let agent = build_probe_agent(timeout);

    // Step 1: Lightweight GET /api/v1/ops/status (single roundtrip on modern servers).
    let ops_url = if force_probe {
        format!("{normalized_url}/api/v1/ops/status?probe=1")
    } else {
        format!("{normalized_url}/api/v1/ops/status")
    };
    let mut ops_req = agent.get(&ops_url);
    if let Some(tok) = clean_token {
        ops_req = ops_req.header("Authorization", &format!("Bearer {tok}"));
    }
    let ops_resp = match ops_req.call() {
        Ok(resp) => resp,
        Err(err) => {
            return ServerOpsReport {
                normalized_url: Some(normalized_url),
                outcome: ServerOpsOutcome::Unreachable {
                    detail: describe_probe_transport_error(&err),
                },
            };
        }
    };
    let ops_status = ops_resp.status().as_u16();
    match ops_status {
        200 => {
            return match read_bounded_body(
                ops_resp.into_body().into_reader(),
                MAX_PROBE_AUTH_BODY_BYTES,
            ) {
                Err(io_err) => ServerOpsReport {
                    normalized_url: Some(normalized_url),
                    outcome: ServerOpsOutcome::Unreachable {
                        detail: describe_probe_io_error(&io_err),
                    },
                },
                Ok((_, true)) => ServerOpsReport {
                    normalized_url: Some(normalized_url),
                    outcome: ServerOpsOutcome::NotHeardServer {
                        status: ops_status,
                        detail: "/api/v1/ops/status response exceeded 1 MiB limit".to_owned(),
                    },
                },
                Ok((body, false)) => match parse_ops_status_body(&body) {
                    Some(status) => ServerOpsReport {
                        normalized_url: Some(normalized_url),
                        outcome: ServerOpsOutcome::Available {
                            status: Box::new(status),
                        },
                    },
                    None => ServerOpsReport {
                        normalized_url: Some(normalized_url),
                        outcome: ServerOpsOutcome::NotHeardServer {
                            status: ops_status,
                            detail: "/api/v1/ops/status did not return expected Heard JSON"
                                .to_owned(),
                        },
                    },
                },
            };
        }
        401 | 403 => {
            return ServerOpsReport {
                normalized_url: Some(normalized_url),
                outcome: ServerOpsOutcome::AuthFailed { status: ops_status },
            };
        }
        300..=399 => {
            return ServerOpsReport {
                normalized_url: Some(normalized_url),
                outcome: ServerOpsOutcome::NotHeardServer {
                    status: ops_status,
                    detail: format!("unexpected redirect (HTTP {ops_status}) from /api/v1/ops/status"),
                },
            };
        }
        404 | 405 | 501 => {}
        other => {
            return ServerOpsReport {
                normalized_url: Some(normalized_url),
                outcome: ServerOpsOutcome::NotHeardServer {
                    status: other,
                    detail: format!("/api/v1/ops/status returned HTTP {other}"),
                },
            };
        }
    }

    // Step 2 (fallback): Older Heard servers with GET /api/v1/capabilities.
    let caps_url = format!("{normalized_url}/api/v1/capabilities");
    let mut caps_req = agent.get(&caps_url);
    if let Some(tok) = clean_token {
        caps_req = caps_req.header("Authorization", &format!("Bearer {tok}"));
    }
    let caps_resp = match caps_req.call() {
        Ok(resp) => resp,
        Err(err) => {
            return ServerOpsReport {
                normalized_url: Some(normalized_url),
                outcome: ServerOpsOutcome::Unreachable {
                    detail: describe_probe_transport_error(&err),
                },
            };
        }
    };
    let caps_status = caps_resp.status().as_u16();
    match caps_status {
        200 => {
            return match read_bounded_body(
                caps_resp.into_body().into_reader(),
                MAX_PROBE_AUTH_BODY_BYTES,
            ) {
                Err(io_err) => ServerOpsReport {
                    normalized_url: Some(normalized_url),
                    outcome: ServerOpsOutcome::Unreachable {
                        detail: describe_probe_io_error(&io_err),
                    },
                },
                Ok((_, true)) => ServerOpsReport {
                    normalized_url: Some(normalized_url),
                    outcome: ServerOpsOutcome::NotHeardServer {
                        status: caps_status,
                        detail: "/api/v1/capabilities response exceeded 1 MiB limit".to_owned(),
                    },
                },
                Ok((body, false)) => match parse_capabilities_body(&body) {
                    Some(caps) => ServerOpsReport {
                        normalized_url: Some(normalized_url),
                        outcome: ServerOpsOutcome::Available {
                            status: Box::new(caps.to_ops_status()),
                        },
                    },
                    None => ServerOpsReport {
                        normalized_url: Some(normalized_url),
                        outcome: ServerOpsOutcome::NotHeardServer {
                            status: caps_status,
                            detail: "/api/v1/capabilities did not return expected Heard JSON"
                                .to_owned(),
                        },
                    },
                },
            };
        }
        401 | 403 => {
            return ServerOpsReport {
                normalized_url: Some(normalized_url),
                outcome: ServerOpsOutcome::AuthFailed {
                    status: caps_status,
                },
            };
        }
        300..=399 => {
            return ServerOpsReport {
                normalized_url: Some(normalized_url),
                outcome: ServerOpsOutcome::NotHeardServer {
                    status: caps_status,
                    detail: format!(
                        "unexpected redirect (HTTP {caps_status}) from /api/v1/capabilities"
                    ),
                },
            };
        }
        404 | 405 | 501 => {}
        other => {
            return ServerOpsReport {
                normalized_url: Some(normalized_url),
                outcome: ServerOpsOutcome::NotHeardServer {
                    status: other,
                    detail: format!("/api/v1/capabilities returned HTTP {other}"),
                },
            };
        }
    }

    // Step 3 (legacy fallback): Verify unauthenticated /healthz + authenticated /api/v1/hotwords.
    let health_url = format!("{normalized_url}/healthz");
    let health_resp = match agent.get(&health_url).call() {
        Ok(resp) => resp,
        Err(err) => {
            return ServerOpsReport {
                normalized_url: Some(normalized_url),
                outcome: ServerOpsOutcome::Unreachable {
                    detail: describe_probe_transport_error(&err),
                },
            };
        }
    };
    let health_status = health_resp.status().as_u16();
    if health_status != 200 {
        return ServerOpsReport {
            normalized_url: Some(normalized_url),
            outcome: ServerOpsOutcome::NotHeardServer {
                status: health_status,
                detail: format!("/healthz returned HTTP {health_status}"),
            },
        };
    }
    match read_bounded_body(health_resp.into_body().into_reader(), MAX_ERROR_BODY_BYTES) {
        Ok((hb, false)) if is_valid_healthz_body(&hb) => {}
        Ok(_) => {
            return ServerOpsReport {
                normalized_url: Some(normalized_url),
                outcome: ServerOpsOutcome::NotHeardServer {
                    status: 200,
                    detail: "/healthz did not return expected Heard health JSON".to_owned(),
                },
            };
        }
        Err(io_err) => {
            return ServerOpsReport {
                normalized_url: Some(normalized_url),
                outcome: ServerOpsOutcome::Unreachable {
                    detail: describe_probe_io_error(&io_err),
                },
            };
        }
    }

    let hotwords_url = format!("{normalized_url}/api/v1/hotwords");
    let mut hw_req = agent.get(&hotwords_url);
    if let Some(tok) = clean_token {
        hw_req = hw_req.header("Authorization", &format!("Bearer {tok}"));
    }
    let hw_resp = match hw_req.call() {
        Ok(resp) => resp,
        Err(err) => {
            return ServerOpsReport {
                normalized_url: Some(normalized_url),
                outcome: ServerOpsOutcome::Unreachable {
                    detail: describe_probe_transport_error(&err),
                },
            };
        }
    };
    let hw_status = hw_resp.status().as_u16();
    let outcome = match hw_status {
        200 => match read_bounded_body(
            hw_resp.into_body().into_reader(),
            MAX_PROBE_AUTH_BODY_BYTES,
        ) {
            Ok((body, false)) if is_valid_hotwords_body(&body) => ServerOpsOutcome::LegacyServer,
            Ok((_, true)) => ServerOpsOutcome::NotHeardServer {
                status: 200,
                detail: "/api/v1/hotwords response exceeded 1 MiB limit".to_owned(),
            },
            Ok(_) => ServerOpsOutcome::NotHeardServer {
                status: 200,
                detail: "/api/v1/hotwords did not return expected Heard JSON".to_owned(),
            },
            Err(io_err) => ServerOpsOutcome::Unreachable {
                detail: describe_probe_io_error(&io_err),
            },
        },
        401 | 403 => ServerOpsOutcome::AuthFailed { status: hw_status },
        other => ServerOpsOutcome::NotHeardServer {
            status: other,
            detail: format!("/api/v1/hotwords returned HTTP {other}"),
        },
    };
    ServerOpsReport {
        normalized_url: Some(normalized_url),
        outcome,
    }
}

#[derive(Deserialize)]
struct LocalInferControlBody {
    #[serde(default)]
    paused: Option<bool>,
    #[serde(default)]
    aborted_jobs: Option<usize>,
    #[serde(default)]
    woken_jobs: Option<usize>,
    #[serde(default)]
    unloaded: Option<bool>,
    #[serde(default)]
    local_infer: Option<LocalInferNodeStatus>,
}

fn parse_local_infer_control_body(body: &[u8]) -> Option<LocalInferControlOutcome> {
    let val = serde_json::from_slice::<serde_json::Value>(body).ok()?;
    let obj = val.as_object()?;
    if obj.get("status").and_then(|s| s.as_str()) != Some("ok") {
        return None;
    }
    if let Some(li) = obj.get("local_infer")
        && !li.is_null()
        && !li.is_object()
    {
        return None;
    }
    let parsed: LocalInferControlBody = serde_json::from_value(val).ok()?;
    Some(LocalInferControlOutcome::Ok {
        paused: parsed.paused,
        aborted_jobs: parsed.aborted_jobs,
        woken_jobs: parsed.woken_jobs,
        unloaded: parsed.unloaded,
        local_infer: parsed.local_infer.map(Box::new),
    })
}

fn build_control_agent(cfg: &UploaderConfig) -> ureq::Agent {
    let tls = TlsConfig::builder()
        .provider(TlsProvider::NativeTls)
        .root_certs(RootCerts::PlatformVerifier)
        .build();
    let connect_timeout = cfg.connect_timeout.min(DEFAULT_POLL_TIMEOUT);
    let global_timeout = cfg.request_timeout.min(DEFAULT_POLL_TIMEOUT);
    let agent_cfg = ureq::Agent::config_builder()
        .tls_config(tls)
        .http_status_as_error(false)
        .max_redirects(0)
        .timeout_connect(Some(connect_timeout))
        .timeout_global(Some(global_timeout))
        .build();
    ureq::Agent::new_with_config(agent_cfg)
}

fn post_local_infer_control(
    cfg: &UploaderConfig,
    endpoint_path: &str,
    payload: &serde_json::Value,
) -> LocalInferControlOutcome {
    let normalized_url = match crate::cli::normalize_server_url(&cfg.server_url) {
        Ok(url) => url,
        Err(err) => {
            return LocalInferControlOutcome::InvalidConfig {
                detail: err.to_string(),
            };
        }
    };

    if cfg.auth_token.chars().any(char::is_control) {
        return LocalInferControlOutcome::InvalidConfig {
            detail: "auth token contains invalid control characters".to_owned(),
        };
    }
    let clean_token = if !cfg.auth_token.trim().is_empty() {
        Some(cfg.auth_token.trim().to_owned())
    } else if let Some(ref data_dir) = cfg.loopback_token_data_dir {
        crate::cli::discover_loopback_auth_token(&normalized_url, data_dir)
    } else {
        None
    };
    if let Some(ref tok) = clean_token
        && tok.chars().any(char::is_control)
    {
        return LocalInferControlOutcome::InvalidConfig {
            detail: "auth token contains invalid control characters".to_owned(),
        };
    }

    let body_bytes = match serde_json::to_vec(payload) {
        Ok(bytes) => bytes,
        Err(err) => {
            return LocalInferControlOutcome::InvalidConfig {
                detail: format!("failed to serialize control request payload: {err}"),
            };
        }
    };

    let agent = build_control_agent(cfg);
    let url = format!("{normalized_url}{endpoint_path}");
    let mut req = agent
        .post(&url)
        .header("Content-Type", "application/json");
    if let Some(ref tok) = clean_token {
        req = req.header("Authorization", &format!("Bearer {tok}"));
    }

    let resp = match req.send(&body_bytes[..]) {
        Ok(resp) => resp,
        Err(ureq::Error::TooManyRedirects) => {
            return LocalInferControlOutcome::ServerError {
                status: None,
                detail: format!("unexpected HTTP redirect from {endpoint_path}"),
            };
        }
        Err(err) => {
            return LocalInferControlOutcome::Unreachable {
                detail: describe_probe_transport_error(&err),
            };
        }
    };

    let status = resp.status().as_u16();
    match status {
        200 => match read_bounded_body(
            resp.into_body().into_reader(),
            MAX_PROBE_AUTH_BODY_BYTES,
        ) {
            Err(io_err) => LocalInferControlOutcome::Unreachable {
                detail: describe_probe_io_error(&io_err),
            },
            Ok((_, true)) => LocalInferControlOutcome::ServerError {
                status: Some(status),
                detail: format!("{endpoint_path} response exceeded 1 MiB limit"),
            },
            Ok((body, false)) => match parse_local_infer_control_body(&body) {
                Some(outcome) => outcome,
                None => LocalInferControlOutcome::ServerError {
                    status: Some(status),
                    detail: format!("{endpoint_path} did not return expected Heard JSON"),
                },
            },
        },
        409 => LocalInferControlOutcome::Busy,
        404 | 405 | 501 => LocalInferControlOutcome::Unsupported { status },
        401 | 403 => LocalInferControlOutcome::AuthFailed { status },
        300..=399 => LocalInferControlOutcome::ServerError {
            status: Some(status),
            detail: format!("unexpected redirect (HTTP {status}) from {endpoint_path}"),
        },
        other => LocalInferControlOutcome::ServerError {
            status: Some(other),
            detail: format!("{endpoint_path} returned HTTP {other}"),
        },
    }
}

/// Requests `apps/server` to pause dispatching transcription jobs to `heard-local-infer`
/// (`POST /api/v1/ops/local-infer/pause`), optionally aborting any in-flight local-infer jobs so
/// recordings return safely to the server queue.
pub fn pause_local_infer(cfg: &UploaderConfig, abort_in_flight: bool) -> LocalInferControlOutcome {
    pause_local_infer_with_reason(cfg, abort_in_flight, None)
}

pub fn pause_local_infer_with_reason(
    cfg: &UploaderConfig,
    abort_in_flight: bool,
    reason: Option<&str>,
) -> LocalInferControlOutcome {
    let payload = match reason.map(str::trim).filter(|r| !r.is_empty()) {
        Some(r) => serde_json::json!({
            "abort_in_flight": abort_in_flight,
            "reason": r,
        }),
        None => serde_json::json!({
            "abort_in_flight": abort_in_flight,
        }),
    };
    post_local_infer_control(cfg, "/api/v1/ops/local-infer/pause", &payload)
}

/// Requests `apps/server` to resume dispatching queued transcription jobs to `heard-local-infer`
/// (`POST /api/v1/ops/local-infer/resume`).
pub fn resume_local_infer(cfg: &UploaderConfig) -> LocalInferControlOutcome {
    post_local_infer_control(cfg, "/api/v1/ops/local-infer/resume", &serde_json::json!({}))
}

/// Requests `apps/server` to unload resident `heard-local-infer` models from memory when idle
/// (`POST /api/v1/ops/local-infer/unload`). Returns [`LocalInferControlOutcome::Busy`] on `409`.
pub fn unload_local_infer(cfg: &UploaderConfig) -> LocalInferControlOutcome {
    post_local_infer_control(cfg, "/api/v1/ops/local-infer/unload", &serde_json::json!({}))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::chunker::{ChunkedSessionConfig, ChunkedSessionWriter};
    use crate::encoder::{
        DEFAULT_OPUS_BITRATE_BPS, HashingWriter, OggOpusStreamEncoder, validate_ogg_opus_file,
    };
    use crate::meta::{IngestMeta, SealedSessionMetaParams, hex_encode_lower};
    use crate::outbox::{UploadState, UploadStatus};
    use sha2::{Digest, Sha256};
    use std::fs;
    use std::io::{BufRead, BufReader, Write};
    use std::net::{TcpListener, TcpStream};
    use std::path::PathBuf;
    use std::sync::atomic::{AtomicU64, AtomicUsize, Ordering};
    use std::sync::{Arc, Mutex};
    use std::thread;

    fn temp_dir(label: &str) -> PathBuf {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "heard-uploader-test-{}-{}-{id}",
            std::process::id(),
            label
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[derive(Debug, Clone)]
    struct ReceivedUpload {
        auth_header: Option<String>,
        meta_json: Vec<u8>,
        audio_part_headers: String,
        audio_sha256: String,
        audio_bytes: u64,
    }

    #[derive(Clone)]
    struct MockServerResponse {
        status_line: &'static str,
        body: String,
    }

    fn parse_streaming_multipart_request(stream: &mut TcpStream) -> Result<ReceivedUpload> {
        let mut reader = BufReader::with_capacity(64 * 1024, stream.try_clone()?);
        let mut request_line = String::new();
        reader.read_line(&mut request_line)?;
        assert!(
            request_line.starts_with("POST /api/v1/ingest/upload "),
            "unexpected request line: {request_line:?}"
        );

        let mut content_length: u64 = 0;
        let mut auth_header: Option<String> = None;
        let mut boundary = String::new();
        let mut expect_100 = false;

        loop {
            let mut line = String::new();
            reader.read_line(&mut line)?;
            let trimmed = line.trim_end_matches(&['\r', '\n'][..]);
            if trimmed.is_empty() {
                break;
            }
            if let Some((name, val)) = trimmed.split_once(':') {
                let lower = name.trim().to_ascii_lowercase();
                let val = val.trim();
                match lower.as_str() {
                    "content-length" => content_length = val.parse()?,
                    "authorization" => auth_header = Some(val.to_owned()),
                    "expect" if val.eq_ignore_ascii_case("100-continue") => expect_100 = true,
                    "content-type" => {
                        if let Some((_, b)) = val.split_once("boundary=") {
                            boundary = b.trim_matches('"').to_owned();
                        }
                    }
                    _ => {}
                }
            }
        }
        assert!(!boundary.is_empty(), "missing multipart boundary");
        assert!(content_length > 0, "expected Content-Length header");
        if expect_100 {
            stream.write_all(b"HTTP/1.1 100 Continue\r\n\r\n")?;
            stream.flush()?;
        }

        let mut limited = reader.take(content_length);

        let first_delim = format!("--{boundary}\r\n");
        let mid_delim = format!("\r\n--{boundary}\r\n");
        let end_delim = format!("\r\n--{boundary}--\r\n");

        let mut prefix_buf = Vec::new();
        let mut tmp = [0u8; 4096];
        let audio_start_idx = loop {
            let n = limited.read(&mut tmp)?;
            assert!(n > 0, "unexpected EOF before audio part");
            prefix_buf.extend_from_slice(&tmp[..n]);
            if let Some(mid_pos) = find_subslice(&prefix_buf, mid_delim.as_bytes()) {
                let after_mid = mid_pos + mid_delim.len();
                if let Some(hdr_end_rel) = find_subslice(&prefix_buf[after_mid..], b"\r\n\r\n") {
                    break after_mid + hdr_end_rel + 4;
                }
            }
        };

        assert!(prefix_buf.starts_with(first_delim.as_bytes()));
        let meta_hdr_end = find_subslice(&prefix_buf, b"\r\n\r\n").expect("meta header end") + 4;
        let mid_pos = find_subslice(&prefix_buf, mid_delim.as_bytes()).expect("mid boundary");
        let meta_json = prefix_buf[meta_hdr_end..mid_pos].to_vec();
        let audio_part_headers =
            String::from_utf8_lossy(&prefix_buf[mid_pos + mid_delim.len()..audio_start_idx - 4])
                .into_owned();

        let suffix_len = end_delim.len();
        let mut hasher = Sha256::new();
        let mut audio_bytes = 0u64;
        let mut tail = Vec::with_capacity(suffix_len + 64 * 1024);
        tail.extend_from_slice(&prefix_buf[audio_start_idx..]);

        let mut stream_buf = vec![0u8; 64 * 1024];
        loop {
            if tail.len() > suffix_len {
                let flush_len = tail.len() - suffix_len;
                hasher.update(&tail[..flush_len]);
                audio_bytes += flush_len as u64;
                tail.drain(..flush_len);
            }
            let n = limited.read(&mut stream_buf)?;
            if n == 0 {
                break;
            }
            tail.extend_from_slice(&stream_buf[..n]);
        }

        assert_eq!(
            tail.as_slice(),
            end_delim.as_bytes(),
            "closing multipart boundary mismatch"
        );

        Ok(ReceivedUpload {
            auth_header,
            meta_json,
            audio_part_headers,
            audio_sha256: hex_encode_lower(&hasher.finalize()),
            audio_bytes,
        })
    }

    fn find_subslice(haystack: &[u8], needle: &[u8]) -> Option<usize> {
        haystack
            .windows(needle.len())
            .position(|window| window == needle)
    }

    fn spawn_mock_server(
        responses: Vec<MockServerResponse>,
    ) -> (
        String,
        Arc<Mutex<Vec<ReceivedUpload>>>,
        thread::JoinHandle<()>,
    ) {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let received = Arc::new(Mutex::new(Vec::new()));
        let received_bg = Arc::clone(&received);
        let idx = Arc::new(AtomicUsize::new(0));

        let handle = thread::spawn(move || {
            for resp in responses {
                let (mut stream, _) = listener.accept().unwrap();
                let upload = parse_streaming_multipart_request(&mut stream).unwrap();
                received_bg.lock().unwrap().push(upload);
                let http_resp = format!(
                    "HTTP/1.1 {}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                    resp.status_line,
                    resp.body.len(),
                    resp.body
                );
                stream.write_all(http_resp.as_bytes()).unwrap();
                stream.flush().unwrap();
                idx.fetch_add(1, Ordering::Relaxed);
            }
        });

        (format!("http://{addr}"), received, handle)
    }

    fn seed_small_outbox_session(data_dir: &Path, label: &str) -> String {
        let cfg = ChunkedSessionConfig::new(data_dir.to_path_buf(), label, 8_000, 60);
        let sid = cfg.session_client_id.clone();
        let mut writer = ChunkedSessionWriter::create(cfg).unwrap();
        for i in 0..800i16 {
            writer.write_frame(i, -i).unwrap();
        }
        writer.finish_and_seal().unwrap().expect("sealed");
        sid
    }

    #[test]
    fn outbox_handles_offline_503_recovery_dedup_auth_and_permanent_errors() {
        let data_dir = temp_dir("retry-dedup");
        let outbox = Outbox::new(data_dir.clone());
        let sid = seed_small_outbox_session(&data_dir, "zoom");

        let closed_listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let dead_url = format!("http://{}", closed_listener.local_addr().unwrap());
        drop(closed_listener);

        let mut offline_cfg = UploaderConfig::new(dead_url, "secret-token");
        offline_cfg.base_backoff = Duration::from_secs(5);
        offline_cfg.connect_timeout = Duration::from_secs(1);
        let offline_uploader = Uploader::new(offline_cfg).unwrap();

        let report1 = offline_uploader.flush_outbox(&outbox, false).unwrap();
        assert_eq!(report1.attempted, 1);
        assert_eq!(report1.retryable_failed, 1);
        assert_eq!(report1.remaining_pending, 1);

        let entry = outbox.list().unwrap().pop().unwrap();
        assert_eq!(entry.session_client_id, sid);
        assert_eq!(entry.state.status, UploadStatus::Pending);
        assert_eq!(entry.state.attempts, 1);
        assert!(entry.state.next_retry_at.is_some());
        let expected_sha = entry.meta.sha256.clone();

        let report_skipped = offline_uploader.flush_outbox(&outbox, false).unwrap();
        assert_eq!(report_skipped.attempted, 0);

        let (server_url, received, server_handle) = spawn_mock_server(vec![
            MockServerResponse {
                status_line: "503 Service Unavailable",
                body: r#"{"error":"upstream down"}"#.to_owned(),
            },
            MockServerResponse {
                status_line: "401 Unauthorized",
                body: r#"{"error":"bad token"}"#.to_owned(),
            },
            MockServerResponse {
                status_line: "201 Created",
                body: r#"{"session_id":"srv-sess-1","job_id":"job-1","deduplicated":false,"status":"queued"}"#.to_owned(),
            },
            MockServerResponse {
                status_line: "200 OK",
                body: r#"{"session_id":"srv-sess-2","job_id":"job-2","deduplicated":true,"status":"done"}"#.to_owned(),
            },
            MockServerResponse {
                status_line: "422 Unprocessable Entity",
                body: r#"{"error":"invalid audio"}"#.to_owned(),
            },
        ]);

        let mut cfg = UploaderConfig::new(server_url, "secret-token");
        cfg.base_backoff = Duration::from_secs(5);
        let uploader = Uploader::new(cfg).unwrap();

        let r503 = uploader.flush_outbox(&outbox, true).unwrap();
        assert_eq!(r503.retryable_failed, 1);
        assert_eq!(r503.remaining_pending, 1);

        let r401 = uploader.flush_outbox(&outbox, true).unwrap();
        assert_eq!(r401.retryable_failed, 1);
        let e401 = outbox.list().unwrap().pop().unwrap();
        assert_eq!(e401.state.status, UploadStatus::Pending);
        assert!(
            e401.state
                .last_error
                .as_deref()
                .unwrap_or("")
                .contains("authentication error")
        );

        let r201 = uploader.flush_outbox(&outbox, true).unwrap();
        assert_eq!(r201.uploaded, 1);
        assert_eq!(r201.deduplicated, 0);
        assert_eq!(r201.remaining_pending, 0);
        assert!(outbox.list().unwrap().is_empty());

        let _sid2 = seed_small_outbox_session(&data_dir, "feishu");
        let r200 = uploader.flush_outbox(&outbox, true).unwrap();
        assert_eq!(r200.uploaded, 1);
        assert_eq!(r200.deduplicated, 1);
        assert!(outbox.list().unwrap().is_empty());

        let _sid3 = seed_small_outbox_session(&data_dir, "teams");
        let r422 = uploader.flush_outbox(&outbox, true).unwrap();
        assert_eq!(r422.permanent_failed, 1);
        assert_eq!(r422.remaining_pending, 0);
        let summary = outbox.summary().unwrap();
        assert_eq!(summary.failed_permanent, 1);
        assert_eq!(summary.pending, 0);
        let r_after = uploader.flush_outbox(&outbox, true).unwrap();
        assert_eq!(r_after.attempted, 0);

        server_handle.join().unwrap();

        let captured = received.lock().unwrap();
        assert_eq!(captured.len(), 5);
        assert_eq!(
            captured[2].auth_header.as_deref(),
            Some("Bearer secret-token")
        );
        assert_eq!(captured[2].audio_sha256, expected_sha);
        let parsed_meta = IngestMeta::from_json_strict(&captured[2].meta_json).unwrap();
        assert_eq!(parsed_meta.sha256, expected_sha);

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn thirty_minute_opus_streaming_upload_matches_sha256_and_stays_under_100mb_rss() {
        let data_dir = temp_dir("large-30min-opus-stream");
        let outbox = Outbox::new(data_dir.clone());
        let session_id = Uuid::new_v4().to_string();
        let entry_dir = outbox.root().join(&session_id);
        fs::create_dir_all(&entry_dir).unwrap();

        let sample_rate = 48_000u32;
        let duration_secs = 30u64 * 60;
        let audio_path = entry_dir.join("audio.ogg");

        let (head, one_sec_packets) = {
            let mut one_sec_stereo = vec![0i16; (sample_rate as usize) * 2];
            for i in 0..(sample_rate as usize) {
                let t = i as f64 / f64::from(sample_rate);
                let l = ((std::f64::consts::TAU * 330.0 * t).sin() * 12_000.0).round() as i16;
                let r = ((std::f64::consts::TAU * 520.0 * t).sin() * 10_000.0).round() as i16;
                one_sec_stereo[i * 2] = l;
                one_sec_stereo[i * 2 + 1] = r;
            }
            let mut enc =
                OggOpusStreamEncoder::new(Vec::new(), sample_rate, DEFAULT_OPUS_BITRATE_BPS)
                    .unwrap();
            enc.write_interleaved_i16(&one_sec_stereo).unwrap();
            let (ogg_bytes, _stats) = enc.finish().unwrap();
            let mut reader = opus_pure::OggOpusReader::new(Cursor::new(ogg_bytes)).unwrap();
            let head = reader.head().clone();
            let mut packets = Vec::with_capacity(50);
            while let Some(pkt) = reader.read_packet().unwrap() {
                packets.push(pkt.data);
                if packets.len() == 50 {
                    break;
                }
            }
            assert_eq!(packets.len(), 50);
            (head, packets)
        };

        let expected_sha = {
            let file = File::create(&audio_path).unwrap();
            let buffered = std::io::BufWriter::with_capacity(64 * 1024, file);
            let hashing = HashingWriter::new(buffered);
            let mut tags = opus_pure::OpusTags::new();
            tags.vendor = "heard-recorder".to_owned();
            let mut ogg_writer = opus_pure::OggOpusWriter::with_tags(hashing, head, tags).unwrap();
            for _ in 0..duration_secs {
                for pkt in &one_sec_packets {
                    ogg_writer.write_packet_with_duration(pkt, 960).unwrap();
                }
            }
            let hashing = ogg_writer.finish().unwrap();
            let (buffered, sha) = hashing.into_inner_and_sha256().unwrap();
            let file = buffered.into_inner().unwrap();
            file.sync_all().unwrap();
            sha
        };

        validate_ogg_opus_file(&audio_path).unwrap();
        let expected_file_len = fs::metadata(&audio_path).unwrap().len();
        assert!(
            expected_file_len <= 15 * 1024 * 1024,
            "expected 30-min dual-track Ogg Opus <= 15 MiB, got {:.2} MiB",
            expected_file_len as f64 / (1024.0 * 1024.0)
        );

        let started = now_utc() - time::Duration::seconds(duration_secs as i64);
        let ended = now_utc();
        let meta = IngestMeta::for_sealed_desktop_session(SealedSessionMetaParams {
            session_client_id: session_id.clone(),
            source_app: "zoom".to_owned(),
            sample_rate_hz: sample_rate,
            started_at: started,
            ended_at: ended,
            duration_ms: duration_secs * 1_000,
            sha256: expected_sha.clone(),
            title_hint: Some("30-Minute Opus Streaming Benchmark".to_owned()),
            tags: vec!["perf".to_owned()],
        })
        .unwrap();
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

        let (server_url, received, server_handle) = spawn_mock_server(vec![MockServerResponse {
            status_line: "201 Created",
            body: r#"{"session_id":"srv-30m","job_id":"job-30m","deduplicated":false,"status":"queued"}"#.to_owned(),
        }]);

        let uploader = Uploader::new(UploaderConfig::new(server_url, "bench-token")).unwrap();
        let report = uploader.flush_outbox(&outbox, true).unwrap();
        server_handle.join().unwrap();

        let rss_mb = crate::current_rss_mb();
        eprintln!(
            "benchmark: 30-min Ogg Opus ({:.2} MiB) streamed upload verified; process RSS = {:.2} MB",
            expected_file_len as f64 / (1024.0 * 1024.0),
            rss_mb
        );

        assert_eq!(report.uploaded, 1);
        assert!(outbox.list().unwrap().is_empty());

        let captured = received.lock().unwrap();
        assert_eq!(captured.len(), 1);
        assert_eq!(captured[0].audio_bytes, expected_file_len);
        assert_eq!(captured[0].audio_sha256, expected_sha);
        assert!(captured[0].audio_part_headers.contains("filename=\"audio.ogg\""));
        assert!(captured[0].audio_part_headers.contains("Content-Type: audio/ogg"));
        assert!(
            rss_mb < 100.0,
            "expected peak RSS < 100 MB during 30-min Ogg Opus streaming upload, got {rss_mb:.2} MB"
        );

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn concurrent_outbox_flush_with_retain_uploaded_serializes_and_preserves_retained_copy() {
        let data_dir = temp_dir("concurrent-retain");
        let outbox = Outbox::new(data_dir.clone());
        let sid = seed_small_outbox_session(&data_dir, "zoom");

        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let request_count = Arc::new(AtomicUsize::new(0));
        let request_count_bg = Arc::clone(&request_count);
        let server_started_tx = Arc::new(std::sync::Barrier::new(2));
        let server_started_bg = Arc::clone(&server_started_tx);

        let server_handle = thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            let _upload = parse_streaming_multipart_request(&mut stream).unwrap();
            request_count_bg.fetch_add(1, Ordering::SeqCst);
            server_started_bg.wait();
            thread::sleep(Duration::from_millis(120));
            let body = r#"{"session_id":"srv-conc","job_id":"job-conc","deduplicated":false,"status":"queued"}"#;
            let resp = format!(
                "HTTP/1.1 201 Created\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            );
            stream.write_all(resp.as_bytes()).unwrap();
            stream.flush().unwrap();
        });

        let server_url = format!("http://{addr}");
        let mut cfg1 = UploaderConfig::new(server_url.clone(), "tok");
        cfg1.retain_uploaded = true;
        let uploader1 = Uploader::new(cfg1).unwrap();

        let mut cfg2 = UploaderConfig::new(server_url, "tok");
        cfg2.retain_uploaded = true;
        let uploader2 = Uploader::new(cfg2).unwrap();

        let outbox1 = outbox.clone();
        let t1 = thread::spawn(move || uploader1.flush_outbox(&outbox1, true));

        server_started_tx.wait();
        let r2 = uploader2.flush_outbox(&outbox, true).unwrap();
        let r1 = t1.join().unwrap().unwrap();
        server_handle.join().unwrap();

        assert_eq!(request_count.load(Ordering::SeqCst), 1);
        assert_eq!(r1.uploaded, 1);
        assert_eq!(r2.attempted, 0);
        assert!(outbox.list().unwrap().is_empty());
        assert!(
            !outbox.root().join(&sid).exists(),
            "no ghost directory should remain in outbox/"
        );
        let retained_dir = r1
            .uploaded_destinations
            .get(&sid)
            .and_then(|d| d.as_ref())
            .expect("retained destination recorded");
        assert!(retained_dir.join("audio.ogg").is_file());
        assert!(retained_dir.join("meta.json").is_file());

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn contradictory_http_200_201_responses_preserve_local_audio() {
        let data_dir = temp_dir("strict-200-201");
        let outbox = Outbox::new(data_dir.clone());
        let sid = seed_small_outbox_session(&data_dir, "feishu");

        let (server_url, _received, server_handle) = spawn_mock_server(vec![
            MockServerResponse {
                status_line: "200 OK",
                body: r#"{"session_id":"s1","job_id":"j1","deduplicated":false,"status":"queued"}"#.to_owned(),
            },
            MockServerResponse {
                status_line: "200 OK",
                body: r#"{"session_id":"s1","job_id":"j1"}"#.to_owned(),
            },
            MockServerResponse {
                status_line: "201 Created",
                body: r#"{"session_id":"s1","job_id":"j1","deduplicated":true,"status":"queued"}"#.to_owned(),
            },
            MockServerResponse {
                status_line: "201 Created",
                body: r#"{"session_id":"s1","job_id":"j1"}"#.to_owned(),
            },
        ]);

        let uploader = Uploader::new(UploaderConfig::new(server_url, "tok")).unwrap();
        for _ in 0..4 {
            let report = uploader.flush_outbox(&outbox, true).unwrap();
            assert_eq!(report.attempted, 1);
            assert_eq!(report.uploaded, 0);
            assert_eq!(report.retryable_failed, 1);
            assert!(
                outbox.root().join(&sid).join("audio.ogg").is_file(),
                "local audio must be preserved on contradictory/incomplete 200/201 JSON"
            );
        }
        server_handle.join().unwrap();

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn http_415_is_permanent_failure_and_desktop_meta_invariants_reject_without_deleting_audio() {
        let data_dir = temp_dir("415-and-desktop-meta");
        let outbox = Outbox::new(data_dir.clone());

        let sid_415 = seed_small_outbox_session(&data_dir, "zoom");
        let (server_url, received, server_handle) = spawn_mock_server(vec![MockServerResponse {
            status_line: "415 Unsupported Media Type",
            body: r#"{"error":"unsupported media type"}"#.to_owned(),
        }]);
        let uploader = Uploader::new(UploaderConfig::new(server_url.clone(), "tok")).unwrap();
        let r1 = uploader.flush_outbox(&outbox, true).unwrap();
        assert_eq!(r1.permanent_failed, 1);
        assert_eq!(r1.remaining_pending, 0);
        assert!(outbox.root().join(&sid_415).join("audio.ogg").is_file());
        let r2 = uploader.flush_outbox(&outbox, true).unwrap();
        assert_eq!(r2.attempted, 0);
        server_handle.join().unwrap();
        assert_eq!(received.lock().unwrap().len(), 1);

        for (idx, field, val) in [
            (1, "chunk_index", serde_json::json!(3)),
            (2, "is_final_chunk", serde_json::json!(false)),
            (3, "channel_layout", serde_json::json!("mono_mixed")),
        ] {
            let sid = seed_small_outbox_session(&data_dir, &format!("app-{idx}"));
            let meta_path = outbox.root().join(&sid).join("meta.json");
            let mut obj: serde_json::Map<String, serde_json::Value> =
                serde_json::from_slice(&fs::read(&meta_path).unwrap()).unwrap();
            obj.insert(field.to_owned(), val);
            fs::write(&meta_path, serde_json::to_vec_pretty(&obj).unwrap()).unwrap();

            let report = uploader.flush_outbox(&outbox, true).unwrap();
            assert_eq!(report.attempted, 1);
            assert_eq!(report.permanent_failed, 1);
            assert_eq!(report.uploaded, 0);
            assert!(
                outbox.root().join(&sid).join("audio.ogg").is_file(),
                "audio must stay intact when desktop invariant fails for {field}"
            );
            let entry = outbox
                .list()
                .unwrap()
                .into_iter()
                .find(|e| e.session_client_id == sid)
                .unwrap();
            assert_eq!(entry.state.status, UploadStatus::FailedPermanent);
        }

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn early_http_413_and_401_rejections_on_large_upload_classify_accurately_instead_of_broken_pipe() {
        let data_dir = temp_dir("early-413-401");
        let outbox = Outbox::new(data_dir.clone());
        let sid = Uuid::new_v4().to_string();
        let entry_dir = outbox.root().join(&sid);
        fs::create_dir_all(&entry_dir).unwrap();

        let sample_rate = 48_000u32;
        let data_bytes = 4 * 1024 * 1024usize;
        let audio_path = entry_dir.join("audio.ogg");
        let mut hasher = Sha256::new();
        {
            let mut f = File::create(&audio_path).unwrap();
            let block = vec![0x11u8; 64 * 1024];
            let mut rem = data_bytes;
            while rem > 0 {
                let n = rem.min(block.len());
                hasher.update(&block[..n]);
                f.write_all(&block[..n]).unwrap();
                rem -= n;
            }
            f.sync_all().unwrap();
        }
        let sha = hex_encode_lower(&hasher.finalize());
        let now = now_utc();
        let meta = IngestMeta::for_sealed_desktop_session(SealedSessionMetaParams {
            session_client_id: sid.clone(),
            source_app: "zoom".to_owned(),
            sample_rate_hz: sample_rate,
            started_at: now - time::Duration::seconds(20),
            ended_at: now,
            duration_ms: 20_000,
            sha256: sha,
            title_hint: None,
            tags: Vec::new(),
        })
        .unwrap();
        fs::write(entry_dir.join("meta.json"), meta.to_validated_json_bytes().unwrap()).unwrap();
        fs::write(
            entry_dir.join("upload_state.json"),
            serde_json::to_vec_pretty(&UploadState::new_pending()).unwrap(),
        )
        .unwrap();

        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let server_handle = thread::spawn(move || {
            for (status, body) in [
                ("401 Unauthorized", r#"{"error":"unauthorized"}"#),
                (
                    "413 Request Entity Too Large",
                    r#"{"error":"upload exceeds maximum allowed size"}"#,
                ),
            ] {
                let (mut stream, _) = listener.accept().unwrap();
                let mut reader = BufReader::new(stream.try_clone().unwrap());
                loop {
                    let mut line = String::new();
                    reader.read_line(&mut line).unwrap();
                    if line.trim().is_empty() {
                        break;
                    }
                }
                let resp = format!(
                    "HTTP/1.1 {status}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                    body.len()
                );
                stream.write_all(resp.as_bytes()).unwrap();
                stream.flush().unwrap();
            }
        });

        let uploader =
            Uploader::new(UploaderConfig::new(format!("http://{addr}"), "wrong-token")).unwrap();

        let r401 = uploader.flush_outbox(&outbox, true).unwrap();
        assert_eq!(r401.retryable_failed, 1);
        let e401 = outbox.list().unwrap().pop().unwrap();
        assert_eq!(e401.state.status, UploadStatus::Pending);
        let err401 = e401.state.last_error.unwrap_or_default();
        assert!(
            err401.contains("authentication error (HTTP 401)"),
            "expected HTTP 401 auth error, got: {err401}"
        );

        let r413 = uploader.flush_outbox(&outbox, true).unwrap();
        assert_eq!(r413.permanent_failed, 1);
        let e413 = outbox.list().unwrap().pop().unwrap();
        assert_eq!(e413.state.status, UploadStatus::FailedPermanent);
        let err413 = e413.state.last_error.unwrap_or_default();
        assert!(
            err413.contains("HTTP 413"),
            "expected HTTP 413 permanent error, got: {err413}"
        );
        assert!(audio_path.is_file());

        server_handle.join().unwrap();
        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn server_ignoring_expect_100_continue_still_succeeds_after_timeout() {
        let data_dir = temp_dir("no-100-continue");
        let outbox = Outbox::new(data_dir.clone());
        let _sid = seed_small_outbox_session(&data_dir, "teams");

        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let server_handle = thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            let mut reader = BufReader::new(stream.try_clone().unwrap());
            let mut content_len = 0u64;
            loop {
                let mut line = String::new();
                reader.read_line(&mut line).unwrap();
                let trimmed = line.trim();
                if trimmed.is_empty() {
                    break;
                }
                if let Some((k, v)) = trimmed.split_once(':')
                    && k.trim().eq_ignore_ascii_case("content-length")
                {
                    content_len = v.trim().parse().unwrap();
                }
            }
            let mut limited = reader.take(content_len);
            let mut sink = Vec::new();
            limited.read_to_end(&mut sink).unwrap();
            let body = r#"{"session_id":"s-no100","job_id":"j-no100","deduplicated":false,"status":"queued"}"#;
            let resp = format!(
                "HTTP/1.1 201 Created\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            );
            stream.write_all(resp.as_bytes()).unwrap();
            stream.flush().unwrap();
        });

        let mut cfg = UploaderConfig::new(format!("http://{addr}"), "tok");
        cfg.await_100_timeout = Duration::from_millis(50);
        let uploader = Uploader::new(cfg).unwrap();
        let report = uploader.flush_outbox(&outbox, true).unwrap();
        assert_eq!(report.uploaded, 1);
        assert!(outbox.list().unwrap().is_empty());

        server_handle.join().unwrap();
        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn flush_outbox_cancellable_stops_before_next_session_on_sigterm() {
        let data_dir = temp_dir("sigterm-stop-next");
        let outbox = Outbox::new(data_dir.clone());
        let _s1 = seed_small_outbox_session(&data_dir, "zoom");
        let _s2 = seed_small_outbox_session(&data_dir, "feishu");

        let stop_flag = Arc::new(AtomicBool::new(false));
        let stop_bg = Arc::clone(&stop_flag);
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let requests = Arc::new(AtomicUsize::new(0));
        let requests_bg = Arc::clone(&requests);

        let server_handle = thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            let _upload = parse_streaming_multipart_request(&mut stream).unwrap();
            requests_bg.fetch_add(1, Ordering::SeqCst);
            stop_bg.store(true, Ordering::Release);
            let body = r#"{"session_id":"s1","job_id":"j1","deduplicated":false,"status":"queued"}"#;
            let resp = format!(
                "HTTP/1.1 201 Created\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            );
            stream.write_all(resp.as_bytes()).unwrap();
            stream.flush().unwrap();
        });

        let uploader = Uploader::new(UploaderConfig::new(format!("http://{addr}"), "tok")).unwrap();
        let report = uploader
            .flush_outbox_cancellable(&outbox, true, Some(&stop_flag))
            .unwrap();
        server_handle.join().unwrap();

        assert_eq!(requests.load(Ordering::SeqCst), 1);
        assert_eq!(report.attempted, 1);
        assert_eq!(report.uploaded, 1);
        assert_eq!(report.remaining_pending, 1);
        assert_eq!(outbox.list().unwrap().len(), 1);

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[cfg(unix)]
    #[test]
    fn unreadable_outbox_audio_is_isolated_and_healthy_sessions_still_upload() {
        use std::os::unix::fs::PermissionsExt;

        let data_dir = temp_dir("unreadable-outbox");
        let outbox = Outbox::new(data_dir.clone());
        let bad_sid = seed_small_outbox_session(&data_dir, "zoom");
        thread::sleep(Duration::from_millis(10));
        let good_sid = seed_small_outbox_session(&data_dir, "feishu");

        let bad_audio = outbox.root().join(&bad_sid).join("audio.ogg");
        fs::set_permissions(&bad_audio, fs::Permissions::from_mode(0o000)).unwrap();

        let (server_url, received, server_handle) = spawn_mock_server(vec![MockServerResponse {
            status_line: "201 Created",
            body: r#"{"session_id":"s-good","job_id":"j-good","deduplicated":false,"status":"queued"}"#.to_owned(),
        }]);

        let uploader = Uploader::new(UploaderConfig::new(server_url, "tok")).unwrap();
        let report = uploader.flush_outbox(&outbox, true).unwrap();
        server_handle.join().unwrap();

        fs::set_permissions(&bad_audio, fs::Permissions::from_mode(0o644)).unwrap();

        assert_eq!(report.uploaded, 1);
        assert_eq!(report.retryable_failed, 1);
        assert_eq!(received.lock().unwrap().len(), 1);
        assert!(!outbox.root().join(&good_sid).exists());
        assert!(bad_audio.is_file());

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn outbox_uploads_ogg_opus_with_audio_ogg_headers_sha256_and_retain_uploaded() {
        let data_dir = temp_dir("ogg-opus-upload");
        let outbox = Outbox::new(data_dir.clone());

        let cfg = ChunkedSessionConfig::new(data_dir.clone(), "feishu", 48_000, 60);
        let sid = cfg.session_client_id.clone();
        let mut writer = ChunkedSessionWriter::create(cfg).unwrap();
        for i in 0..24_000i16 {
            writer.write_frame(i.wrapping_mul(3), 0).unwrap();
        }
        let sealed = writer.finish_and_seal().unwrap().expect("sealed ogg");
        assert_eq!(
            sealed.audio_path.file_name().and_then(|n| n.to_str()),
            Some("audio.ogg")
        );
        let expected_sha = sealed.meta.sha256.clone();
        let expected_size = fs::metadata(&sealed.audio_path).unwrap().len();

        let listed = outbox.list().unwrap();
        assert_eq!(listed.len(), 1);
        assert_eq!(listed[0].audio_path, sealed.audio_path);
        assert_eq!(listed[0].meta.codec.as_deref(), Some("ogg_opus"));
        assert_eq!(listed[0].audio_size_bytes, expected_size);

        let (server_url, received, server_handle) = spawn_mock_server(vec![MockServerResponse {
            status_line: "201 Created",
            body: r#"{"session_id":"srv-ogg-1","job_id":"job-ogg-1","deduplicated":false,"status":"queued"}"#.to_owned(),
        }]);

        let mut upload_cfg = UploaderConfig::new(server_url, "ogg-token");
        upload_cfg.retain_uploaded = true;
        let uploader = Uploader::new(upload_cfg).unwrap();

        let report = uploader.flush_outbox(&outbox, true).unwrap();
        server_handle.join().unwrap();

        assert_eq!(report.uploaded, 1);
        assert_eq!(report.remaining_pending, 0);
        assert!(outbox.list().unwrap().is_empty());

        let retained_dir = report
            .uploaded_destinations
            .get(&sid)
            .and_then(|p| p.as_ref())
            .expect("retained ogg dir");
        assert!(retained_dir.join("audio.ogg").is_file());
        assert!(retained_dir.join("meta.json").is_file());

        let captured = received.lock().unwrap();
        assert_eq!(captured.len(), 1);
        assert_eq!(captured[0].audio_bytes, expected_size);
        assert_eq!(captured[0].audio_sha256, expected_sha);
        assert!(
            captured[0]
                .audio_part_headers
                .contains("filename=\"audio.ogg\""),
            "expected filename=\"audio.ogg\" in headers: {}",
            captured[0].audio_part_headers
        );
        assert!(
            captured[0]
                .audio_part_headers
                .contains("Content-Type: audio/ogg"),
            "expected Content-Type: audio/ogg in headers: {}",
            captured[0].audio_part_headers
        );
        let parsed_meta = IngestMeta::from_json_strict(&captured[0].meta_json).unwrap();
        assert_eq!(parsed_meta.codec.as_deref(), Some("ogg_opus"));
        assert_eq!(parsed_meta.sha256, expected_sha);

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn uploader_never_leaks_echoed_token_into_error_state_or_debug() {
        let data_dir = temp_dir("echo-token-redaction");
        let outbox = Outbox::new(data_dir.clone());
        let sid = seed_small_outbox_session(&data_dir, "zoom");

        let secret = "super-secret-bearer-token-987654";
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();

        let server = thread::spawn(move || {
            if let Ok((mut stream, _)) = listener.accept() {
                let mut buf = [0u8; 4096];
                let n = stream.read(&mut buf).unwrap_or(0);
                let req_str = String::from_utf8_lossy(&buf[..n]).into_owned();
                let auth_line = req_str
                    .lines()
                    .find(|l| l.to_ascii_lowercase().starts_with("authorization:"))
                    .unwrap_or("Authorization: missing");
                let body = format!("{{\"error\":\"rejected\",\"echo\":\"{auth_line}\"}}");
                let resp = format!(
                    "HTTP/1.1 401 Unauthorized\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                    body.len(),
                    body
                );
                let _ = stream.write_all(resp.as_bytes());
                let _ = stream.flush();
            }
        });

        let mut cfg = UploaderConfig::new(format!("http://{addr}"), secret);
        cfg.await_100_timeout = Duration::from_millis(50);
        let debug_str = format!("{cfg:?}");
        assert!(
            !debug_str.contains(secret),
            "UploaderConfig Debug must redact auth_token: {debug_str}"
        );
        assert!(debug_str.contains("[REDACTED]"));

        let uploader = Uploader::new(cfg).unwrap();
        let report = uploader.flush_outbox(&outbox, true).unwrap();
        assert_eq!(report.retryable_failed, 1);

        let entry = outbox.list().unwrap().pop().unwrap();
        let err_msg = entry.state.last_error.unwrap_or_default();
        assert!(err_msg.contains("authentication error (HTTP 401)"));
        assert!(
            !err_msg.contains(secret),
            "echoed token must never appear in last_error: {err_msg}"
        );

        let raw_state =
            fs::read_to_string(data_dir.join("outbox").join(&sid).join("upload_state.json"))
                .unwrap();
        assert!(
            !raw_state.contains(secret),
            "echoed token must never be persisted to upload_state.json: {raw_state}"
        );

        let legacy_bearer = format!("HTTP 401: Authorization: Bearer {secret}");
        let legacy_json = format!("{{\"error\":\"fail\",\"auth_token\":\"{secret}\"}}");
        let legacy_quoted = format!("\"Authorization\": \"Bearer {secret}\"");
        for sample in [&legacy_bearer, &legacy_json, &legacy_quoted] {
            let safe = classify_safe_error_summary(sample);
            assert!(
                !safe.contains(secret),
                "safe error classification leaked secret: {safe}"
            );
        }
        assert_eq!(
            classify_safe_error_summary(&legacy_bearer),
            "http_401_unauthorized"
        );
        assert_eq!(classify_safe_error_summary(&legacy_json), "upload_error");

        // Success logs omit server-controlled session_id/job_id even if the server echoes a token.
        let success_log = format_upload_success_log(&sid, false);
        assert!(success_log.contains(&sid));
        assert!(success_log.contains("http_status=201"));
        assert!(!success_log.contains(secret));

        server.join().unwrap();
        let _ = fs::remove_dir_all(&data_dir);
    }

    #[derive(Debug, Clone)]
    struct ReceivedGetRequest {
        path: String,
        auth_header: Option<String>,
    }

    struct ProbeMockResponse {
        status_line: &'static str,
        extra_headers: Vec<(String, String)>,
        body: String,
    }

    fn spawn_probe_mock_server(
        responses: Vec<ProbeMockResponse>,
    ) -> (
        String,
        Arc<Mutex<Vec<ReceivedGetRequest>>>,
        thread::JoinHandle<()>,
    ) {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let received = Arc::new(Mutex::new(Vec::new()));
        let received_bg = Arc::clone(&received);

        let handle = thread::spawn(move || {
            for resp in responses {
                let (mut stream, _) = listener.accept().unwrap();
                stream
                    .set_read_timeout(Some(Duration::from_secs(3)))
                    .unwrap();
                let mut reader = BufReader::new(stream.try_clone().unwrap());
                let mut req_line = String::new();
                reader.read_line(&mut req_line).unwrap();
                let path = req_line
                    .split_whitespace()
                    .nth(1)
                    .unwrap_or("")
                    .to_owned();
                let mut auth_header = None;
                loop {
                    let mut line = String::new();
                    reader.read_line(&mut line).unwrap();
                    if line == "\r\n" || line == "\n" || line.is_empty() {
                        break;
                    }
                    if let Some((k, v)) = line.split_once(':')
                        && k.trim().eq_ignore_ascii_case("authorization")
                    {
                        auth_header = Some(v.trim().to_owned());
                    }
                }
                received_bg
                    .lock()
                    .unwrap()
                    .push(ReceivedGetRequest { path, auth_header });

                let mut raw = format!("HTTP/1.1 {}\r\n", resp.status_line);
                let mut has_ct = false;
                for (k, v) in &resp.extra_headers {
                    if k.eq_ignore_ascii_case("content-type") {
                        has_ct = true;
                    }
                    raw.push_str(&format!("{k}: {v}\r\n"));
                }
                if !has_ct {
                    raw.push_str("Content-Type: application/json\r\n");
                }
                raw.push_str(&format!(
                    "Content-Length: {}\r\nConnection: close\r\n\r\n{}",
                    resp.body.len(),
                    resp.body
                ));
                stream.write_all(raw.as_bytes()).unwrap();
                stream.flush().unwrap();
            }
        });

        (format!("http://{addr}"), received, handle)
    }

    #[test]
    fn probe_connected_verifies_healthz_and_bearer_auth() {
        let secret = "probe-secret-tok-123";
        let (url, received, handle) = spawn_probe_mock_server(vec![
            ProbeMockResponse {
                status_line: "200 OK",
                extra_headers: vec![],
                body: r#"{"status":"ok"}"#.to_owned(),
            },
            ProbeMockResponse {
                status_line: "200 OK",
                extra_headers: vec![],
                body: r#"{"version":"0.2.0","max_upload_bytes":536870912,"timezone":"Asia/Shanghai","asr_configured":true,"asr_backend":"local_infer","local_infer_active":true,"local_infer_online":true,"llm_configured":true,"correction_enabled":true,"embedding_configured":false,"voiceprint_enabled":true}"#.to_owned(),
            },
        ]);

        let report = probe_server_connection(&format!("  {url}/  "), Some(secret));
        assert!(report.is_connected(), "expected Connected, got {report:?}");
        assert_eq!(report.normalized_url.as_deref(), Some(url.as_str()));
        let caps = report.capabilities.as_ref().expect("capabilities populated");
        assert_eq!(caps.version, "0.2.0");
        assert_eq!(caps.max_upload_bytes, 536_870_912);
        assert!(caps.asr_configured);
        assert!(caps.local_infer_active);
        assert!(caps.local_infer_online);
        assert!(caps.voiceprint_enabled);
        assert!(!format!("{report:?}").contains(secret));

        handle.join().unwrap();
        let reqs = received.lock().unwrap();
        assert_eq!(reqs.len(), 2);
        assert_eq!(reqs[0].path, "/healthz");
        assert_eq!(
            reqs[0].auth_header, None,
            "/healthz must be probed without sending Authorization header"
        );
        assert_eq!(reqs[1].path, "/api/v1/capabilities");
        assert_eq!(
            reqs[1].auth_header.as_deref(),
            Some("Bearer probe-secret-tok-123")
        );
    }

    #[test]
    fn probe_degrades_cleanly_to_hotwords_when_capabilities_not_found() {
        let secret = "legacy-srv-tok";
        let (url, received, handle) = spawn_probe_mock_server(vec![
            ProbeMockResponse {
                status_line: "200 OK",
                extra_headers: vec![],
                body: r#"{"status":"ok"}"#.to_owned(),
            },
            ProbeMockResponse {
                status_line: "404 Not Found",
                extra_headers: vec![],
                body: r#"{"error":"not found"}"#.to_owned(),
            },
            ProbeMockResponse {
                status_line: "200 OK",
                extra_headers: vec![],
                body: r#"{"hotwords":["Antigravity","heard"]}"#.to_owned(),
            },
        ]);

        let report = probe_server_connection(&url, Some(secret));
        assert!(report.is_connected(), "expected Connected fallback, got {report:?}");
        assert_eq!(report.capabilities, None);
        assert!(!format!("{report:?}").contains(secret));

        handle.join().unwrap();
        let reqs = received.lock().unwrap();
        assert_eq!(reqs.len(), 3);
        assert_eq!(reqs[0].path, "/healthz");
        assert_eq!(reqs[1].path, "/api/v1/capabilities");
        assert_eq!(reqs[2].path, "/api/v1/hotwords");
        assert_eq!(reqs[2].auth_header.as_deref(), Some("Bearer legacy-srv-tok"));
    }

    #[test]
    fn uploader_discovers_loopback_0600_token_file_when_auth_token_empty() {
        let data_dir = temp_dir("loopback-upload");
        let outbox = Outbox::new(data_dir.clone());
        let _sid = seed_small_outbox_session(&data_dir, "zoom");

        crate::meta::write_atomic_file_with_mode(
            &data_dir.join("auth_token"),
            b"auto-loopback-secret-tok\n",
            Some(0o600),
        )
        .unwrap();

        let (server_url, received, server_handle) = spawn_mock_server(vec![MockServerResponse {
            status_line: "201 Created",
            body: r#"{"session_id":"srv-lb-1","job_id":"job-lb-1","deduplicated":false,"status":"queued"}"#.to_owned(),
        }]);

        let mut cfg = UploaderConfig::new(server_url, "");
        cfg.loopback_token_data_dir = Some(data_dir.clone());
        let uploader = Uploader::new(cfg).unwrap();
        let report = uploader.flush_outbox(&outbox, true).unwrap();
        assert_eq!(report.uploaded, 1);

        server_handle.join().unwrap();
        let captured = received.lock().unwrap();
        assert_eq!(captured.len(), 1);
        assert_eq!(
            captured[0].auth_header.as_deref(),
            Some("Bearer auto-loopback-secret-tok")
        );

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn probe_auth_failed_on_401_and_never_echoes_token() {
        let secret = "wrong-secret-tok-999";
        let (url, received, handle) = spawn_probe_mock_server(vec![
            ProbeMockResponse {
                status_line: "200 OK",
                extra_headers: vec![],
                body: r#"{"status":"ok"}"#.to_owned(),
            },
            ProbeMockResponse {
                status_line: "401 Unauthorized",
                extra_headers: vec![],
                body: format!(r#"{{"error":"unauthorized for Bearer {secret}"}}"#),
            },
            ProbeMockResponse {
                status_line: "200 OK",
                extra_headers: vec![],
                body: r#"{"status":"ok"}"#.to_owned(),
            },
            ProbeMockResponse {
                status_line: "401 Unauthorized",
                extra_headers: vec![],
                body: r#"{"error":"unauthorized"}"#.to_owned(),
            },
        ]);

        let report_wrong = probe_server_connection(&url, Some(secret));
        assert_eq!(
            report_wrong.status,
            ConnectionCheckStatus::AuthFailed { status: 401 }
        );
        assert!(!format!("{report_wrong:?}").contains(secret));

        let report_empty = probe_server_connection(&url, None);
        assert_eq!(
            report_empty.status,
            ConnectionCheckStatus::AuthFailed { status: 401 }
        );

        handle.join().unwrap();
        let reqs = received.lock().unwrap();
        assert_eq!(reqs.len(), 4);
        assert_eq!(reqs[3].path, "/api/v1/capabilities");
        assert_eq!(reqs[3].auth_header, None);
    }

    #[test]
    fn probe_classifies_non_heard_server_and_skips_auth_step_on_bad_healthz() {
        // Non-200 /healthz must not even proceed to /api/v1/hotwords.
        let (url_404, received_404, h1) = spawn_probe_mock_server(vec![ProbeMockResponse {
            status_line: "404 Not Found",
            extra_headers: vec![],
            body: "not found".to_owned(),
        }]);
        let r1 = probe_server_connection(&url_404, Some("never-send-tok"));
        assert!(
            matches!(r1.status, ConnectionCheckStatus::NotHeardServer { status: 404, .. }),
            "expected NotHeardServer(404), got {r1:?}"
        );
        h1.join().unwrap();
        assert_eq!(received_404.lock().unwrap().len(), 1);

        // 200 HTML /healthz must be rejected as non-Heard without sending auth token.
        let (url_html, received_html, h2) = spawn_probe_mock_server(vec![ProbeMockResponse {
            status_line: "200 OK",
            extra_headers: vec![("Content-Type".to_owned(), "text/html".to_owned())],
            body: "<html><body>nginx ok</body></html>".to_owned(),
        }]);
        let r2 = probe_server_connection(&url_html, Some("never-send-tok"));
        assert!(
            matches!(r2.status, ConnectionCheckStatus::NotHeardServer { status: 200, .. }),
            "expected NotHeardServer(200) for HTML /healthz, got {r2:?}"
        );
        h2.join().unwrap();
        assert_eq!(received_html.lock().unwrap().len(), 1);

        // Valid /healthz + non-Heard JSON on /api/v1/hotwords.
        let (url_bad_api, _, h3) = spawn_probe_mock_server(vec![
            ProbeMockResponse {
                status_line: "200 OK",
                extra_headers: vec![],
                body: r#"{"status":"ok"}"#.to_owned(),
            },
            ProbeMockResponse {
                status_line: "200 OK",
                extra_headers: vec![],
                body: r#"{"unrelated":true}"#.to_owned(),
            },
        ]);
        let r3 = probe_server_connection(&url_bad_api, Some("tok"));
        assert!(
            matches!(r3.status, ConnectionCheckStatus::NotHeardServer { status: 200, .. }),
            "expected NotHeardServer(200) for non-Heard /api/v1/hotwords body, got {r3:?}"
        );
        h3.join().unwrap();
    }

    #[test]
    fn probe_reports_unreachable_and_invalid_config() {
        let closed = TcpListener::bind("127.0.0.1:0").unwrap();
        let dead_url = format!("http://{}", closed.local_addr().unwrap());
        drop(closed);

        let r_dead =
            probe_server_connection_with_timeout(&dead_url, Some("tok"), Duration::from_secs(1));
        assert!(
            matches!(r_dead.status, ConnectionCheckStatus::Unreachable { .. }),
            "expected Unreachable, got {r_dead:?}"
        );

        for bad_url in [
            "",
            "   ",
            "ftp://heard.example.com",
            "file:///etc/passwd",
            "https://heard.example.com\n",
            "https://user:pass@heard.example.com",
            "https://heard.example.com?token=abc",
            "https://heard.example.com#frag",
            "https://",
        ] {
            let r = probe_server_connection(bad_url, Some("tok"));
            assert!(
                matches!(r.status, ConnectionCheckStatus::InvalidConfig { .. }),
                "expected InvalidConfig for {bad_url:?}, got {r:?}"
            );
            assert!(r.normalized_url.is_none());
        }

        let bad_tok = "secret\r\nX-Injected: 1";
        let r_tok = probe_server_connection("https://heard.example.com", Some(bad_tok));
        assert!(matches!(
            r_tok.status,
            ConnectionCheckStatus::InvalidConfig { .. }
        ));
        assert!(!format!("{r_tok:?}").contains("secret"));
    }

    #[test]
    fn probe_never_follows_redirects_or_leaks_authorization_header() {
        let trap_listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let trap_addr = trap_listener.local_addr().unwrap();
        trap_listener.set_nonblocking(true).unwrap();
        let trap_url = format!("http://{trap_addr}/steal");

        // Case 1: Redirect on /api/v1/hotwords after valid /healthz.
        let secret = "top-secret-bearer-token";
        let (url, received, handle) = spawn_probe_mock_server(vec![
            ProbeMockResponse {
                status_line: "200 OK",
                extra_headers: vec![],
                body: r#"{"status":"ok"}"#.to_owned(),
            },
            ProbeMockResponse {
                status_line: "302 Found",
                extra_headers: vec![("Location".to_owned(), trap_url.clone())],
                body: String::new(),
            },
        ]);

        let report = probe_server_connection(&url, Some(secret));
        assert!(
            matches!(
                report.status,
                ConnectionCheckStatus::NotHeardServer { status: 302, .. }
            ),
            "expected NotHeardServer(302) without following redirect, got {report:?}"
        );
        assert!(!format!("{report:?}").contains(secret));
        handle.join().unwrap();
        assert_eq!(received.lock().unwrap().len(), 2);

        // Verify the third-party trap listener NEVER received any TCP connection.
        assert!(
            matches!(
                trap_listener.accept(),
                Err(ref err) if err.kind() == io::ErrorKind::WouldBlock
            ),
            "redirect target must NEVER be contacted by probe"
        );

        // Case 2: Redirect on /healthz itself.
        let (url2, received2, handle2) = spawn_probe_mock_server(vec![ProbeMockResponse {
            status_line: "301 Moved Permanently",
            extra_headers: vec![("Location".to_owned(), trap_url)],
            body: String::new(),
        }]);
        let report2 = probe_server_connection(&url2, Some(secret));
        assert!(matches!(
            report2.status,
            ConnectionCheckStatus::NotHeardServer { status: 301, .. }
        ));
        handle2.join().unwrap();
        assert_eq!(received2.lock().unwrap().len(), 1);
        assert!(matches!(
            trap_listener.accept(),
            Err(ref err) if err.kind() == io::ErrorKind::WouldBlock
        ));
    }

    #[test]
    fn probe_accepts_large_utf8_hotwords_payload_over_64kib_and_rejects_invalid_json_shapes() {
        // 500 multi-byte Chinese hotword entries (~90+ KiB > 64 KiB).
        let items: Vec<serde_json::Value> = (0..500)
            .map(|i| {
                serde_json::json!({
                    "term": format!("中文专有名词热词测试条目编号零零零零零零零零零零零零零零零零-{i:03}"),
                    "created_at": "2026-12-13T12:00:00Z"
                })
            })
            .collect();
        let large_body = serde_json::json!({ "hotwords": items }).to_string();
        assert!(
            large_body.len() > 64 * 1024,
            "test payload must exceed 64 KiB (got {} bytes)",
            large_body.len()
        );

        let (url_large, _, h_large) = spawn_probe_mock_server(vec![
            ProbeMockResponse {
                status_line: "200 OK",
                extra_headers: vec![],
                body: r#"{"status":"ok"}"#.to_owned(),
            },
            ProbeMockResponse {
                status_line: "404 Not Found",
                extra_headers: vec![],
                body: r#"{"error":"not found"}"#.to_owned(),
            },
            ProbeMockResponse {
                status_line: "200 OK",
                extra_headers: vec![],
                body: large_body,
            },
        ]);
        let r_large = probe_server_connection(&url_large, Some("tok"));
        assert!(
            r_large.is_connected(),
            "large >64KiB UTF-8 hotwords list must succeed, got {r_large:?}"
        );
        h_large.join().unwrap();

        // Invalid shapes such as `{"hotwords": false}` or `{"hotwords": null}` must be rejected.
        for bad_body in [
            r#"{"hotwords":false}"#,
            r#"{"hotwords":null}"#,
            r#"{"hotwords":"not-array"}"#,
            r#"{"hotwords":{}}"#,
        ] {
            let (url_bad, _, h_bad) = spawn_probe_mock_server(vec![
                ProbeMockResponse {
                    status_line: "200 OK",
                    extra_headers: vec![],
                    body: r#"{"status":"ok"}"#.to_owned(),
                },
                ProbeMockResponse {
                    status_line: "404 Not Found",
                    extra_headers: vec![],
                    body: r#"{"error":"not found"}"#.to_owned(),
                },
                ProbeMockResponse {
                    status_line: "200 OK",
                    extra_headers: vec![],
                    body: bad_body.to_owned(),
                },
            ]);
            let r_bad = probe_server_connection(&url_bad, Some("tok"));
            assert!(
                matches!(
                    r_bad.status,
                    ConnectionCheckStatus::NotHeardServer { status: 200, .. }
                ),
                "invalid hotwords shape {bad_body} must be rejected as NotHeardServer, got {r_bad:?}"
            );
            h_bad.join().unwrap();
        }
    }

    #[test]
    fn probe_classifies_200_body_eof_and_read_timeout_as_unreachable() {
        // Case 1: /healthz returns 200 OK with Content-Length: 256, then closes stream early.
        let listener1 = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr1 = listener1.local_addr().unwrap();
        let h1 = thread::spawn(move || {
            let (mut stream, _) = listener1.accept().unwrap();
            let mut reader = BufReader::new(stream.try_clone().unwrap());
            loop {
                let mut line = String::new();
                if reader.read_line(&mut line).unwrap() == 0 || line == "\r\n" || line == "\n" {
                    break;
                }
            }
            let _ = stream.write_all(
                b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 256\r\n\r\n{\"status\":",
            );
            let _ = stream.flush();
            // Drop stream without writing the remaining declared bytes.
        });
        let r_eof = probe_server_connection_with_timeout(
            &format!("http://{addr1}"),
            Some("tok"),
            Duration::from_secs(2),
        );
        assert!(
            matches!(r_eof.status, ConnectionCheckStatus::Unreachable { .. }),
            "truncated 200 /healthz stream must be classified as Unreachable, got {r_eof:?}"
        );
        h1.join().unwrap();

        // Case 2: /healthz OK, /api/v1/hotwords returns 200 OK headers then stalls past timeout.
        let listener2 = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr2 = listener2.local_addr().unwrap();
        let h2 = thread::spawn(move || {
            // Request 1: valid /healthz.
            {
                let (mut s, _) = listener2.accept().unwrap();
                let mut r = BufReader::new(s.try_clone().unwrap());
                loop {
                    let mut line = String::new();
                    if r.read_line(&mut line).unwrap() == 0 || line == "\r\n" || line == "\n" {
                        break;
                    }
                }
                let body = r#"{"status":"ok"}"#;
                let resp = format!(
                    "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                    body.len()
                );
                let _ = s.write_all(resp.as_bytes());
                let _ = s.flush();
            }
            // Request 2: /api/v1/hotwords sends 200 headers then stalls past probe timeout.
            {
                let (mut s, _) = listener2.accept().unwrap();
                let mut r = BufReader::new(s.try_clone().unwrap());
                loop {
                    let mut line = String::new();
                    if r.read_line(&mut line).unwrap() == 0 || line == "\r\n" || line == "\n" {
                        break;
                    }
                }
                let _ = s.write_all(
                    b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 512\r\n\r\n{\"hotwords\":[",
                );
                let _ = s.flush();
                thread::sleep(Duration::from_millis(600));
            }
        });
        let r_timeout = probe_server_connection_with_timeout(
            &format!("http://{addr2}"),
            Some("tok"),
            Duration::from_millis(250),
        );
        assert!(
            matches!(r_timeout.status, ConnectionCheckStatus::Unreachable { .. }),
            "200 /api/v1/hotwords body read timeout must be classified as Unreachable, got {r_timeout:?}"
        );
        h2.join().unwrap();
    }

    #[test]
    fn uploader_disables_redirects_and_never_forwards_authorization_header() {
        let dir = temp_dir("no-redirect");
        let _sid = seed_small_outbox_session(&dir, "zoom");
        let entry = Outbox::new(dir.clone()).list().unwrap().pop().unwrap();

        // Second server that MUST NOT receive any request or Authorization header.
        let sink = TcpListener::bind("127.0.0.1:0").unwrap();
        let sink_addr = sink.local_addr().unwrap();
        sink.set_nonblocking(true).unwrap();

        let redirector = TcpListener::bind("127.0.0.1:0").unwrap();
        let redir_addr = redirector.local_addr().unwrap();
        let h = thread::spawn(move || {
            let (mut s, _) = redirector.accept().unwrap();
            let mut r = BufReader::new(s.try_clone().unwrap());
            loop {
                let mut line = String::new();
                if r.read_line(&mut line).unwrap() == 0 || line == "\r\n" || line == "\n" {
                    break;
                }
            }
            let resp = format!(
                "HTTP/1.1 302 Found\r\nLocation: http://{sink_addr}/steal\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
            );
            let _ = s.write_all(resp.as_bytes());
            let _ = s.flush();
        });

        let uploader = Uploader::new(UploaderConfig::new(
            format!("http://{redir_addr}"),
            "super-secret-token",
        ))
        .unwrap();
        let outcome = uploader.upload_entry(&entry).unwrap();
        match outcome {
            UploadAttemptOutcome::RetryableError { message, .. } => {
                assert!(
                    message.to_ascii_lowercase().contains("redirect"),
                    "expected redirect error message, got: {message}"
                );
                assert!(!message.contains("super-secret-token"));
            }
            other => panic!("expected RetryableError on 302 redirect, got {other:?}"),
        }
        h.join().unwrap();
        assert!(
            matches!(sink.accept(), Err(e) if e.kind() == io::ErrorKind::WouldBlock),
            "redirect target must NEVER receive a forwarded request or Bearer token"
        );
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn uploader_persists_recent_upload_ids_tracks_progress_and_polls_job_session_patch() {
        let dir = temp_dir("telemetry-poll-patch");
        let _sid = seed_small_outbox_session(&dir, "zoom");
        let outbox = Outbox::new(dir.clone());
        let entry = outbox.list().unwrap().pop().unwrap();

        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let patched_body = Arc::new(std::sync::Mutex::new(String::new()));
        let patched_body_bg = Arc::clone(&patched_body);

        let srv = thread::spawn(move || {
            for _ in 0..4 {
                let (mut s, _) = listener.accept().unwrap();
                let mut r = BufReader::new(s.try_clone().unwrap());
                let mut req_line = String::new();
                r.read_line(&mut req_line).unwrap();
                let mut content_len = 0usize;
                let mut expect_100 = false;
                loop {
                    let mut line = String::new();
                    if r.read_line(&mut line).unwrap() == 0 || line == "\r\n" || line == "\n" {
                        break;
                    }
                    let lower = line.to_ascii_lowercase();
                    if let Some(rest) = lower.strip_prefix("content-length:") {
                        content_len = rest.trim().parse().unwrap_or(0);
                    }
                    if lower.contains("expect:") && lower.contains("100-continue") {
                        expect_100 = true;
                    }
                }
                if expect_100 {
                    let _ = s.write_all(b"HTTP/1.1 100 Continue\r\n\r\n");
                    let _ = s.flush();
                }
                let mut body = vec![0u8; content_len];
                if content_len > 0 {
                    r.read_exact(&mut body).unwrap();
                }
                let (status_line, resp_body) = if req_line.starts_with("POST /api/v1/ingest/upload")
                {
                    (
                        "HTTP/1.1 201 Created",
                        r#"{"session_id":"sess_01","job_id":"job_01","deduplicated":false,"status":"queued"}"#,
                    )
                } else if req_line.starts_with("GET /api/v1/jobs/job_01") {
                    (
                        "HTTP/1.1 200 OK",
                        r#"{"job_id":"job_01","session_id":"sess_01","status":"done","stage":"done","echo_detected":true,"echo_segments_removed":6,"echo_bleed_ratio":0.42}"#,
                    )
                } else if req_line.starts_with("GET /api/v1/sessions/sess_01") {
                    (
                        "HTTP/1.1 200 OK",
                        r#"{"session_id":"sess_01","title":"Weekly Architecture Sync","status":"done","echo_detected":true,"echo_segments_removed":6,"echo_bleed_ratio":0.42}"#,
                    )
                } else if req_line.starts_with("PATCH /api/v1/sessions/sess_01") {
                    *patched_body_bg.lock().unwrap() = String::from_utf8_lossy(&body).into_owned();
                    ("HTTP/1.1 200 OK", r#"{"session_id":"sess_01"}"#)
                } else {
                    ("HTTP/1.1 404 Not Found", r#"{"error":"not found"}"#)
                };
                let resp = format!(
                    "{status_line}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{resp_body}",
                    resp_body.len()
                );
                let _ = s.write_all(resp.as_bytes());
                let _ = s.flush();
            }
        });

        let uploader = Uploader::new(UploaderConfig::new(
            format!("http://{addr}"),
            "tok-test",
        ))
        .unwrap();
        let max_pct = Arc::new(AtomicU64::new(0));
        let max_pct_cb = Arc::clone(&max_pct);
        let report = uploader
            .flush_outbox_with_progress(
                &outbox,
                true,
                None,
                Some(Arc::new(move |p| {
                    max_pct_cb.fetch_max(u64::from(p.percent), Ordering::Relaxed);
                })),
            )
            .unwrap();
        assert_eq!(report.uploaded, 1);
        assert_eq!(report.uploaded_receipts.len(), 1);
        assert_eq!(report.uploaded_receipts[0].session_id, "sess_01");
        assert_eq!(report.uploaded_receipts[0].job_id, "job_01");
        assert_eq!(max_pct.load(Ordering::Relaxed), 100);

        // Verify persistence survives fresh store load.
        let recent = RecentUploadsStore::new(&dir).load();
        assert_eq!(recent.len(), 1);
        assert_eq!(recent[0].session_client_id, entry.session_client_id);
        assert_eq!(recent[0].session_id, "sess_01");
        assert_eq!(recent[0].job_id, "job_01");

        let job = match uploader.poll_job_status("job_01").unwrap() {
            PollJobOutcome::Found(j) => j,
            PollJobOutcome::NotFound => panic!("expected PollJobOutcome::Found"),
        };
        assert_eq!(job.status, "done");
        assert!(job.has_echo_bleed());
        assert_eq!(job.echo_segments_removed, Some(6));
        assert!((job.sanitized_echo_bleed_ratio().unwrap() - 0.42).abs() < 1e-6);
        let detail = uploader.fetch_session_detail("sess_01").unwrap();
        assert_eq!(detail.title.as_deref(), Some("Weekly Architecture Sync"));
        assert!(detail.has_echo_bleed());
        assert_eq!(detail.resolved_echo_segments_removed(), Some(6));
        assert!((detail.resolved_echo_bleed_ratio().unwrap() - 0.42).abs() < 1e-6);

        let tags = vec!["roadmap".to_owned(), "q1".to_owned()];
        uploader
            .patch_session_metadata("sess_01", Some("Updated Sync"), Some(&tags))
            .unwrap();
        srv.join().unwrap();

        let patch_json: serde_json::Value =
            serde_json::from_str(&patched_body.lock().unwrap()).unwrap();
        assert_eq!(patch_json["title"], "Updated Sync");
        assert_eq!(patch_json["tags"], serde_json::json!(["roadmap", "q1"]));

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn polled_job_and_session_parse_exact_server_echo_fields_and_omitzero_defaults() {
        // Exact PR-16 GET /api/v1/jobs/{job_id} response when echo_detected is true.
        let job_with_echo: PolledJobStatus = serde_json::from_str(
            r#"{
                "job_id": "job_echo_1",
                "session_id": "sess_echo_1",
                "asset_id": "asset_1",
                "job_type": "transcribe_session",
                "status": "done",
                "stage": "done",
                "attempts": 1,
                "max_attempts": 10,
                "echo_detected": true,
                "echo_segments_removed": 6,
                "echo_bleed_ratio": 0.42,
                "created_at": "2026-12-20T10:00:00Z",
                "updated_at": "2026-12-20T10:02:00Z"
            }"#,
        )
        .unwrap();
        assert!(job_with_echo.has_echo_bleed());
        assert_eq!(job_with_echo.echo_segments_removed, Some(6));
        assert!((job_with_echo.sanitized_echo_bleed_ratio().unwrap() - 0.42).abs() < 1e-6);

        // Exact PR-16 GET /api/v1/jobs/{job_id} response with Go omitzero (no echo).
        let job_clean: PolledJobStatus = serde_json::from_str(
            r#"{
                "job_id": "job_clean_1",
                "session_id": "sess_clean_1",
                "status": "done",
                "stage": "done"
            }"#,
        )
        .unwrap();
        assert!(!job_clean.has_echo_bleed());
        assert_eq!(job_clean.echo_segments_removed, None);
        assert_eq!(job_clean.sanitized_echo_bleed_ratio(), None);

        // Exact PR-16 GET /api/v1/sessions/{session_id} response with top-level echo fields
        // and fallback to nested job object.
        let detail_from_job: PolledSessionDetail = serde_json::from_str(
            r#"{
                "session_id": "sess_nested",
                "title": "Nested Echo",
                "status": "done",
                "job": {
                    "job_id": "job_nested",
                    "session_id": "sess_nested",
                    "status": "done",
                    "stage": "done",
                    "echo_detected": true,
                    "echo_segments_removed": 4,
                    "echo_bleed_ratio": 0.55
                }
            }"#,
        )
        .unwrap();
        assert!(detail_from_job.has_echo_bleed());
        assert_eq!(detail_from_job.resolved_echo_segments_removed(), Some(4));
        assert!((detail_from_job.resolved_echo_bleed_ratio().unwrap() - 0.55).abs() < 1e-6);

        // Out-of-range / non-positive bleed ratios are sanitized cleanly.
        let job_clamped: PolledJobStatus = serde_json::from_str(
            r#"{"job_id":"j2","status":"done","echo_detected":true,"echo_bleed_ratio":1.75}"#,
        )
        .unwrap();
        assert_eq!(job_clamped.sanitized_echo_bleed_ratio(), Some(1.0));

        let job_negative: PolledJobStatus = serde_json::from_str(
            r#"{"job_id":"j3","status":"done","echo_detected":true,"echo_bleed_ratio":-0.25}"#,
        )
        .unwrap();
        assert_eq!(job_negative.sanitized_echo_bleed_ratio(), None);
    }

    #[test]
    fn capabilities_parses_mlx_local_infer_node_and_tolerates_legacy_fields() {
        // 1. Modern MLX payload with aligner_backend + paused metadata.
        let mlx_raw = r#"{
            "version": "0.3.0",
            "max_upload_bytes": 536870912,
            "timezone": "Asia/Shanghai",
            "asr_configured": true,
            "asr_backend": "local_infer",
            "local_infer_active": true,
            "local_infer_online": true,
            "local_infer": {
                "configured": true,
                "discovered": false,
                "active": true,
                "online": true,
                "url": "http://192.168.5.20:8090",
                "device": "metal",
                "asr_backend": "mlx/vibevoice/VibeVoice-ASR-8bit",
                "diarizer_backend": "mlx/native",
                "aligner_backend": "mlx/Qwen3-ForcedAligner-0.6B-bf16",
                "models_loaded": true,
                "active_jobs": 0,
                "queued_jobs": 0,
                "max_queue_size": 1,
                "queue_depth": 0,
                "paused": true,
                "paused_at": "2026-12-30T01:00:00Z",
                "pause_reason": "  释放 Mac GPU  ",
                "runtime": {
                    "backend": "mlx",
                    "threads": 0,
                    "preload": false,
                    "idle_unload_sec": 180,
                    "max_upload_bytes": 536870912,
                    "upload_timeout_sec": 120,
                    "auto_download": true
                },
                "last_checked_at": "2026-12-30T00:36:08Z",
                "last_error": "   "
            },
            "llm_configured": true,
            "correction_enabled": true,
            "embedding_configured": true,
            "voiceprint_enabled": true
        }"#
        .as_bytes();

        let caps = parse_capabilities_body(mlx_raw).expect("valid MLX capabilities JSON");
        let node = caps.local_infer.as_ref().expect("nested local_infer");
        assert!(node.configured && node.active && node.online && node.models_loaded);
        assert_eq!(node.url.as_deref(), Some("http://192.168.5.20:8090"));
        assert_eq!(node.device.as_deref(), Some("metal"));
        assert_eq!(
            node.asr_backend.as_deref(),
            Some("mlx/vibevoice/VibeVoice-ASR-8bit")
        );
        assert_eq!(node.diarizer_backend.as_deref(), Some("mlx/native"));
        assert_eq!(
            node.aligner_backend.as_deref(),
            Some("mlx/Qwen3-ForcedAligner-0.6B-bf16")
        );
        assert!(node.paused);
        assert_eq!(node.paused_at.as_deref(), Some("2026-12-30T01:00:00Z"));
        assert_eq!(node.pause_reason.as_deref(), Some("释放 Mac GPU"));
        assert_eq!(node.last_error, None);

        let rt = node.runtime.as_ref().expect("runtime snapshot");
        assert_eq!(rt.backend, "mlx");
        assert_eq!(rt.threads, 0);
        assert!(!rt.preload);
        assert_eq!(rt.idle_unload_sec, 180);
        assert_eq!(rt.max_upload_bytes, 536_870_912);
        assert_eq!(rt.upload_timeout_sec, 120);
        assert!(rt.auto_download);

        // 2. Legacy server payload with dead unknown fields (`vad_backend`, `voiceprint_*`,
        //    `pipeline`) and omitting `aligner_backend`/`paused` must still deserialize cleanly.
        let legacy_raw = br#"{
            "version": "0.1.3",
            "max_upload_bytes": 536870912,
            "asr_configured": true,
            "asr_backend": "local_infer",
            "local_infer_active": true,
            "local_infer_online": true,
            "local_infer": {
                "configured": true,
                "active": true,
                "online": true,
                "url": "http://100.64.0.10:8090",
                "device": "metal",
                "vad_backend": "transcribe.cpp/silero-vad-v6.2-F32.gguf",
                "asr_backend": "crispasr/vibevoice/vibevoice-asr-q8_0.gguf",
                "diarizer_backend": "crispasr/native",
                "models_loaded": false,
                "voiceprint_model_id": "wespeaker-cnceleb-resnet34-lm-v1",
                "voiceprint_dim": 256,
                "pipeline": {
                    "vad_threshold": 0.5,
                    "max_chunk_sec": 28.0
                }
            }
        }"#;
        let legacy_caps =
            parse_capabilities_body(legacy_raw).expect("legacy unknown fields ignored");
        let legacy_node = legacy_caps
            .local_infer
            .as_ref()
            .expect("legacy nested local_infer");
        assert_eq!(
            legacy_node.asr_backend.as_deref(),
            Some("crispasr/vibevoice/vibevoice-asr-q8_0.gguf")
        );
        assert_eq!(legacy_node.diarizer_backend.as_deref(), Some("crispasr/native"));
        assert_eq!(legacy_node.aligner_backend, None);
        assert!(!legacy_node.paused);
        assert_eq!(legacy_node.paused_at, None);
        assert_eq!(legacy_node.pause_reason, None);
    }

    #[test]
    fn local_infer_control_helpers_handle_pause_resume_unload_busy_unsupported_and_auth() {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let base_url = format!("http://{addr}");
        let mode = Arc::new(AtomicUsize::new(0));
        let seen_requests = Arc::new(Mutex::new(Vec::<(String, String)>::new()));

        let mode_srv = Arc::clone(&mode);
        let seen_srv = Arc::clone(&seen_requests);
        let srv = thread::spawn(move || {
            for _ in 0..7 {
                let Ok((mut stream, _)) = listener.accept() else {
                    break;
                };
                let mut reader = BufReader::new(stream.try_clone().unwrap());
                let mut req_line = String::new();
                if reader.read_line(&mut req_line).unwrap_or(0) == 0 {
                    continue;
                }
                let mut parts = req_line.split_whitespace();
                let method = parts.next().unwrap_or("").to_owned();
                let path = parts.next().unwrap_or("").to_owned();
                let mut auth = String::new();
                let mut content_len = 0usize;
                loop {
                    let mut line = String::new();
                    if reader.read_line(&mut line).unwrap_or(0) == 0 || line == "\r\n" {
                        break;
                    }
                    if let Some((k, v)) = line.split_once(':') {
                        if k.trim().eq_ignore_ascii_case("authorization") {
                            auth = v.trim().to_owned();
                        } else if k.trim().eq_ignore_ascii_case("content-length") {
                            content_len = v.trim().parse().unwrap_or(0);
                        }
                    }
                }
                let mut body_buf = vec![0u8; content_len];
                if content_len > 0 {
                    let _ = reader.read_exact(&mut body_buf);
                }
                let req_body = String::from_utf8_lossy(&body_buf).into_owned();
                seen_srv
                    .lock()
                    .unwrap()
                    .push((format!("{method} {path}"), req_body));

                let cur_mode = mode_srv.load(Ordering::SeqCst);
                let (status, extra_hdr, resp_body) = if auth != "Bearer ops-tok" {
                    (
                        "401 Unauthorized",
                        "",
                        r#"{"error":"unauthorized"}"#.to_owned(),
                    )
                } else {
                    match (cur_mode, path.as_str()) {
                        (0, "/api/v1/ops/local-infer/pause") => (
                            "200 OK",
                            "",
                            r#"{"status":"ok","paused":true,"aborted_jobs":1,"local_infer":{"configured":true,"active":true,"online":true,"device":"metal","asr_backend":"mlx/vibevoice/VibeVoice-ASR-8bit","diarizer_backend":"mlx/native","aligner_backend":"mlx/Qwen3-ForcedAligner-0.6B-bf16","models_loaded":false,"paused":true,"pause_reason":"释放 Mac GPU"}}"#
                                .to_owned(),
                        ),
                        (0, "/api/v1/ops/local-infer/resume") => (
                            "200 OK",
                            "",
                            r#"{"status":"ok","paused":false,"woken_jobs":2,"local_infer":{"configured":true,"active":true,"online":true,"device":"metal","asr_backend":"mlx/vibevoice/VibeVoice-ASR-8bit","diarizer_backend":"mlx/native","paused":false}}"#
                                .to_owned(),
                        ),
                        (0, "/api/v1/ops/local-infer/unload") => (
                            "200 OK",
                            "",
                            r#"{"status":"ok","unloaded":true}"#.to_owned(),
                        ),
                        (1, "/api/v1/ops/local-infer/unload") => (
                            "409 Conflict",
                            "",
                            r#"{"error":"active job running"}"#.to_owned(),
                        ),
                        (2, _) => ("404 Not Found", "", "not found".to_owned()),
                        (3, _) => (
                            "302 Found",
                            "Location: http://127.0.0.1:9/evil\r\n",
                            String::new(),
                        ),
                        _ => ("500 Internal Server Error", "", "boom".to_owned()),
                    }
                };
                let resp = format!(
                    "HTTP/1.1 {status}\r\n{extra_hdr}Content-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{resp_body}",
                    resp_body.len()
                );
                let _ = stream.write_all(resp.as_bytes());
            }
        });

        // Invalid config fails fast without network I/O.
        let bad_cfg = UploaderConfig::new("ftp://invalid", "ops-tok");
        assert!(matches!(
            pause_local_infer(&bad_cfg, true),
            LocalInferControlOutcome::InvalidConfig { .. }
        ));

        let cfg = UploaderConfig::new(&base_url, "ops-tok");

        // 1. Pause with abort_in_flight=true.
        match pause_local_infer(&cfg, true) {
            LocalInferControlOutcome::Ok {
                paused,
                aborted_jobs,
                local_infer,
                ..
            } => {
                assert_eq!(paused, Some(true));
                assert_eq!(aborted_jobs, Some(1));
                let li = local_infer.expect("returned local_infer snapshot");
                assert!(li.paused);
                assert_eq!(li.pause_reason.as_deref(), Some("释放 Mac GPU"));
                assert_eq!(
                    li.aligner_backend.as_deref(),
                    Some("mlx/Qwen3-ForcedAligner-0.6B-bf16")
                );
            }
            other => panic!("expected Ok on pause, got {other:?}"),
        }

        // 2. Resume.
        match resume_local_infer(&cfg) {
            LocalInferControlOutcome::Ok {
                paused,
                woken_jobs,
                local_infer,
                ..
            } => {
                assert_eq!(paused, Some(false));
                assert_eq!(woken_jobs, Some(2));
                assert!(!local_infer.expect("local_infer").paused);
            }
            other => panic!("expected Ok on resume, got {other:?}"),
        }

        // 3. Unload (200 OK).
        match unload_local_infer(&cfg) {
            LocalInferControlOutcome::Ok { unloaded, .. } => {
                assert_eq!(unloaded, Some(true));
            }
            other => panic!("expected Ok on unload, got {other:?}"),
        }

        // 4. Unload when busy (409 Conflict).
        mode.store(1, Ordering::SeqCst);
        assert_eq!(unload_local_infer(&cfg), LocalInferControlOutcome::Busy);

        // 5. Legacy server returning 404 -> Unsupported.
        mode.store(2, Ordering::SeqCst);
        assert_eq!(
            pause_local_infer(&cfg, true),
            LocalInferControlOutcome::Unsupported { status: 404 }
        );

        // 6. Auth failure (401).
        let wrong_cfg = UploaderConfig::new(&base_url, "wrong-tok");
        assert_eq!(
            resume_local_infer(&wrong_cfg),
            LocalInferControlOutcome::AuthFailed { status: 401 }
        );

        // 7. Redirect is never followed (protects Bearer token).
        mode.store(3, Ordering::SeqCst);
        assert!(matches!(
            unload_local_infer(&cfg),
            LocalInferControlOutcome::ServerError {
                status: Some(302),
                ..
            }
        ));

        drop(srv);
        let reqs = seen_requests.lock().unwrap();
        assert_eq!(reqs[0].0, "POST /api/v1/ops/local-infer/pause");
        assert_eq!(
            serde_json::from_str::<serde_json::Value>(&reqs[0].1).unwrap(),
            serde_json::json!({"abort_in_flight": true})
        );
        assert_eq!(reqs[1].0, "POST /api/v1/ops/local-infer/resume");
        assert_eq!(reqs[1].1, "{}");
        assert_eq!(reqs[2].0, "POST /api/v1/ops/local-infer/unload");
        assert_eq!(reqs[2].1, "{}");
    }

    #[test]
    fn fetch_server_ops_status_handles_modern_capabilities_fallback_and_legacy_degradation() {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let base_url = format!("http://{addr}");
        let mode = Arc::new(AtomicUsize::new(0));
        let seen_paths = Arc::new(Mutex::new(Vec::<String>::new()));

        let mode_srv = Arc::clone(&mode);
        let seen_srv = Arc::clone(&seen_paths);
        let srv = thread::spawn(move || {
            for _ in 0..8 {
                let Ok((mut stream, _)) = listener.accept() else {
                    break;
                };
                let mut reader = BufReader::new(stream.try_clone().unwrap());
                let mut req_line = String::new();
                if reader.read_line(&mut req_line).unwrap_or(0) == 0 {
                    continue;
                }
                let path = req_line
                    .split_whitespace()
                    .nth(1)
                    .unwrap_or("")
                    .to_owned();
                let mut auth = String::new();
                loop {
                    let mut line = String::new();
                    if reader.read_line(&mut line).unwrap_or(0) == 0 || line == "\r\n" {
                        break;
                    }
                    if let Some((k, v)) = line.split_once(':')
                        && k.trim().eq_ignore_ascii_case("authorization")
                    {
                        auth = v.trim().to_owned();
                    }
                }
                seen_srv.lock().unwrap().push(path.clone());

                let cur_mode = mode_srv.load(Ordering::SeqCst);
                let (status, body) = if path == "/healthz" {
                    ("200 OK", r#"{"status":"ok"}"#.to_owned())
                } else if auth != "Bearer ops-tok" {
                    ("401 Unauthorized", r#"{"error":"unauthorized"}"#.to_owned())
                } else {
                    match (cur_mode, path.as_str()) {
                        // Mode 0: modern server supporting /api/v1/ops/status(?probe=1)
                        (0, "/api/v1/ops/status" | "/api/v1/ops/status?probe=1") => (
                            "200 OK",
                            r#"{"asr_configured":true,"asr_backend":"local_infer","voiceprint_enabled":true,"local_infer":{"configured":false,"discovered":true,"active":true,"online":true,"url":"http://127.0.0.1:8090","device":"metal","models_loaded":false,"active_jobs":0,"queued_jobs":0,"max_queue_size":1}}"#
                                .to_owned(),
                        ),
                        // Mode 1: semi-old server (404 on ops/status, 200 on capabilities)
                        (1, "/api/v1/ops/status") => ("404 Not Found", "not found".to_owned()),
                        (1, "/api/v1/capabilities") => (
                            "200 OK",
                            r#"{"version":"0.1.1","max_upload_bytes":10485760,"asr_configured":true,"asr_backend":"openai_compat","local_infer_active":false,"local_infer_online":false}"#
                                .to_owned(),
                        ),
                        // Mode 2: very old server (404 on ops/status & capabilities, 200 on hotwords)
                        (2, "/api/v1/ops/status" | "/api/v1/capabilities") => {
                            ("404 Not Found", "not found".to_owned())
                        }
                        (2, "/api/v1/hotwords") => ("200 OK", r#"{"hotwords":[]}"#.to_owned()),
                        _ => ("404 Not Found", "not found".to_owned()),
                    }
                };
                let resp = format!(
                    "HTTP/1.1 {status}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                    body.len()
                );
                let _ = stream.write_all(resp.as_bytes());
            }
        });

        // 1. Modern server with force_probe=true hits /api/v1/ops/status?probe=1 in 1 roundtrip.
        let r0 = fetch_server_ops_status(&base_url, Some("ops-tok"), true);
        match r0.outcome {
            ServerOpsOutcome::Available { status } => {
                assert_eq!(status.asr_backend, "local_infer");
                let li = status.local_infer.expect("local_infer");
                assert!(li.discovered && li.active && li.online && !li.models_loaded);
                assert_eq!(li.device.as_deref(), Some("metal"));
            }
            other => panic!("expected Available, got {other:?}"),
        }

        // 2. Wrong token returns AuthFailed(401).
        let r_auth = fetch_server_ops_status(&base_url, Some("wrong-tok"), false);
        assert_eq!(
            r_auth.outcome,
            ServerOpsOutcome::AuthFailed { status: 401 }
        );

        // 3. Semi-old server falls back from 404 /ops/status to /capabilities.
        mode.store(1, Ordering::SeqCst);
        let r1 = fetch_server_ops_status(&base_url, Some("ops-tok"), false);
        match r1.outcome {
            ServerOpsOutcome::Available { status } => {
                assert!(status.asr_configured);
                assert_eq!(status.asr_backend, "openai_compat");
                assert!(status.local_infer.is_none());
            }
            other => panic!("expected Available via capabilities fallback, got {other:?}"),
        }

        // 4. Pre-capabilities legacy server degrades cleanly to LegacyServer.
        mode.store(2, Ordering::SeqCst);
        let r2 = fetch_server_ops_status(&base_url, Some("ops-tok"), false);
        assert_eq!(r2.outcome, ServerOpsOutcome::LegacyServer);

        drop(srv);
        assert!(
            seen_paths
                .lock()
                .unwrap()
                .contains(&"/api/v1/ops/status?probe=1".to_owned())
        );
    }
}
