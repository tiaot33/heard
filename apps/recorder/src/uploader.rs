use crate::meta::now_utc;
use crate::outbox::{Outbox, OutboxEntry};
use anyhow::{Context, Result, bail};
use serde::{Deserialize, Serialize};
use std::fs::File;
use std::io::{self, Cursor, Read};
use std::path::Path;
use std::time::Duration;
use ureq::tls::{RootCerts, TlsConfig, TlsProvider};
use uuid::Uuid;

pub const DEFAULT_CONNECT_TIMEOUT: Duration = Duration::from_secs(10);
pub const DEFAULT_REQUEST_TIMEOUT: Duration = Duration::from_secs(300);
pub const DEFAULT_BASE_BACKOFF: Duration = Duration::from_secs(5);
pub const DEFAULT_MAX_BACKOFF: Duration = Duration::from_secs(300);
const MAX_ERROR_BODY_BYTES: usize = 4 * 1024;

#[derive(Debug, Clone)]
pub struct UploaderConfig {
    pub server_url: String,
    pub auth_token: String,
    pub retain_uploaded: bool,
    pub connect_timeout: Duration,
    pub request_timeout: Duration,
    pub base_backoff: Duration,
    pub max_backoff: Duration,
}

impl UploaderConfig {
    pub fn new(server_url: impl Into<String>, auth_token: impl Into<String>) -> Self {
        Self {
            server_url: server_url.into(),
            auth_token: auth_token.into(),
            retain_uploaded: false,
            connect_timeout: DEFAULT_CONNECT_TIMEOUT,
            request_timeout: DEFAULT_REQUEST_TIMEOUT,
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
}

#[derive(Debug, Clone, Deserialize, Serialize)]
pub struct UploadSuccessResponse {
    pub session_id: String,
    pub job_id: String,
    #[serde(default)]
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
        http_status: u16,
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
}

enum MultipartStage {
    Prefix(Cursor<Vec<u8>>),
    Audio { file: File, remaining: u64 },
    Suffix(Cursor<Vec<u8>>),
    Done,
}

pub struct MultipartUploadReader {
    boundary: String,
    total_len: u64,
    stage: MultipartStage,
    audio_file: Option<(File, u64)>,
    suffix_bytes: Option<Vec<u8>>,
}

impl MultipartUploadReader {
    pub fn new(meta_json_bytes: &[u8], audio_path: &Path) -> Result<Self> {
        let audio_file = File::open(audio_path)
            .with_context(|| format!("failed to open audio file {}", audio_path.display()))?;
        let audio_len = audio_file
            .metadata()
            .with_context(|| format!("failed to stat audio file {}", audio_path.display()))?
            .len();

        let boundary = format!("heard-boundary-{}", Uuid::new_v4().simple());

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
            b"Content-Disposition: form-data; name=\"audio\"; filename=\"audio.wav\"\r\n",
        );
        prefix.extend_from_slice(b"Content-Type: audio/wav\r\n\r\n");

        let mut suffix = Vec::with_capacity(boundary.len() + 16);
        suffix.extend_from_slice(b"\r\n--");
        suffix.extend_from_slice(boundary.as_bytes());
        suffix.extend_from_slice(b"--\r\n");

        let total_len = (prefix.len() as u64)
            .checked_add(audio_len)
            .and_then(|v| v.checked_add(suffix.len() as u64))
            .context("multipart body length overflow")?;

        Ok(Self {
            boundary,
            total_len,
            stage: MultipartStage::Prefix(Cursor::new(prefix)),
            audio_file: Some((audio_file, audio_len)),
            suffix_bytes: Some(suffix),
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
                    return Ok(n);
                }
                MultipartStage::Suffix(cursor) => {
                    let n = cursor.read(buf)?;
                    if n > 0 {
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
}

impl Uploader {
    pub fn new(config: UploaderConfig) -> Result<Self> {
        if config.server_url.trim().is_empty() {
            bail!("server_url must not be empty");
        }
        let tls = TlsConfig::builder()
            .provider(TlsProvider::NativeTls)
            .root_certs(RootCerts::PlatformVerifier)
            .build();
        let agent_cfg = ureq::Agent::config_builder()
            .tls_config(tls)
            .http_status_as_error(false)
            .timeout_connect(Some(config.connect_timeout))
            .timeout_global(Some(config.request_timeout))
            .build();
        let agent = ureq::Agent::new_with_config(agent_cfg);
        Ok(Self { config, agent })
    }

    pub fn upload_entry(&self, entry: &OutboxEntry) -> Result<UploadAttemptOutcome> {
        let meta_bytes = entry
            .meta
            .to_validated_json_bytes()
            .context("outbox entry failed metadata schema validation before upload")?;
        let reader = MultipartUploadReader::new(&meta_bytes, &entry.audio_path)?;
        let content_type = reader.content_type();
        let content_length = reader.content_length().to_string();
        let url = self.config.upload_endpoint();

        let mut req = self
            .agent
            .post(&url)
            .header("Content-Type", &content_type)
            .header("Content-Length", &content_length);
        if !self.config.auth_token.is_empty() {
            req = req.header("Authorization", &format!("Bearer {}", self.config.auth_token));
        }

        let response = match req.send(ureq::SendBody::from_owned_reader(reader)) {
            Ok(resp) => resp,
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
        let body_text = String::from_utf8_lossy(&body_bytes).trim().to_owned();

        match status {
            200 | 201 => match serde_json::from_slice::<UploadSuccessResponse>(&body_bytes) {
                Ok(parsed)
                    if !parsed.session_id.trim().is_empty()
                        && !parsed.job_id.trim().is_empty() =>
                {
                    Ok(UploadAttemptOutcome::Uploaded(parsed))
                }
                Ok(_) => Ok(UploadAttemptOutcome::RetryableError {
                    http_status: Some(status),
                    message: format!(
                        "server returned HTTP {status} without required session_id/job_id: {body_text}"
                    ),
                }),
                Err(err) => Ok(UploadAttemptOutcome::RetryableError {
                    http_status: Some(status),
                    message: format!(
                        "server returned HTTP {status} with unparseable JSON ({err}): {body_text}"
                    ),
                }),
            },
            400 | 413 | 422 => Ok(UploadAttemptOutcome::PermanentError {
                http_status: status,
                message: format!("HTTP {status}: {body_text}"),
            }),
            401 | 403 => Ok(UploadAttemptOutcome::RetryableError {
                http_status: Some(status),
                message: format!(
                    "authentication error (HTTP {status}): verify --auth-token; audio preserved in outbox ({body_text})"
                ),
            }),
            408 | 429 | 500..=599 => Ok(UploadAttemptOutcome::RetryableError {
                http_status: Some(status),
                message: format!("HTTP {status}: {body_text}"),
            }),
            other => Ok(UploadAttemptOutcome::RetryableError {
                http_status: Some(other),
                message: format!("unexpected HTTP {other}: {body_text}"),
            }),
        }
    }

    pub fn flush_outbox(&self, outbox: &Outbox, ignore_backoff: bool) -> Result<FlushReport> {
        let due = outbox.due_entries(now_utc(), ignore_backoff)?;
        let mut report = FlushReport::default();

        for entry in due {
            report.attempted += 1;
            match self.upload_entry(&entry)? {
                UploadAttemptOutcome::Uploaded(resp) => {
                    outbox.complete_upload(&entry, self.config.retain_uploaded)?;
                    report.uploaded += 1;
                    if resp.deduplicated {
                        report.deduplicated += 1;
                    }
                    eprintln!(
                        "uploader: uploaded session_client_id={} -> session_id={} job_id={} deduplicated={}",
                        entry.session_client_id, resp.session_id, resp.job_id, resp.deduplicated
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
                    outbox.save_state(&entry, &next_state)?;
                    report.retryable_failed += 1;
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
                    outbox.save_state(&entry, &next_state)?;
                    report.permanent_failed += 1;
                    eprintln!(
                        "uploader: permanent failure for {} (status={http_status}): {}",
                        entry.session_client_id, message
                    );
                }
            }
        }

        report.remaining_pending = outbox.summary()?.pending;
        Ok(report)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::chunker::{ChunkedSessionConfig, ChunkedSessionWriter, encode_stereo_pcm16_wav_header};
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

        let mut limited = reader.take(content_length);

        // Read first boundary + meta part headers + meta payload + audio part headers (small prefix).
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

        // Stream the audio part directly into SHA-256 without buffering the file in RAM!
        // Keep a tiny rolling tail window of `end_delim.len()` bytes so we exclude the closing boundary.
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

        // 1. Offline / refused port queues with backoff and preserves outbox entry.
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

        // Backoff is respected when ignore_backoff = false.
        let report_skipped = offline_uploader.flush_outbox(&outbox, false).unwrap();
        assert_eq!(report_skipped.attempted, 0);

        // 2. Mock server returns 503 -> 401 -> 201 Created, then second session gets 200 OK deduplicated.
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

        // 503 -> retryable
        let r503 = uploader.flush_outbox(&outbox, true).unwrap();
        assert_eq!(r503.retryable_failed, 1);
        assert_eq!(r503.remaining_pending, 1);

        // 401 -> retryable with clear auth message (not permanent!)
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

        // 201 -> success and outbox cleaned up!
        let r201 = uploader.flush_outbox(&outbox, true).unwrap();
        assert_eq!(r201.uploaded, 1);
        assert_eq!(r201.deduplicated, 0);
        assert_eq!(r201.remaining_pending, 0);
        assert!(outbox.list().unwrap().is_empty());

        // Seed second session -> 200 OK deduplicated cleans up outbox cleanly!
        let _sid2 = seed_small_outbox_session(&data_dir, "feishu");
        let r200 = uploader.flush_outbox(&outbox, true).unwrap();
        assert_eq!(r200.uploaded, 1);
        assert_eq!(r200.deduplicated, 1);
        assert!(outbox.list().unwrap().is_empty());

        // Seed third session -> 422 marks failed_permanent without spinning!
        let _sid3 = seed_small_outbox_session(&data_dir, "teams");
        let r422 = uploader.flush_outbox(&outbox, true).unwrap();
        assert_eq!(r422.permanent_failed, 1);
        assert_eq!(r422.remaining_pending, 0);
        let summary = outbox.summary().unwrap();
        assert_eq!(summary.failed_permanent, 1);
        assert_eq!(summary.pending, 0);
        // Subsequent flush skips failed_permanent without sending HTTP request.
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
    fn thirty_minute_wav_streaming_upload_matches_sha256_and_stays_under_100mb_rss() {
        let data_dir = temp_dir("large-30min-stream");
        let outbox = Outbox::new(data_dir.clone());
        let session_id = Uuid::new_v4().to_string();
        let entry_dir = outbox.root().join(&session_id);
        fs::create_dir_all(&entry_dir).unwrap();

        // Synthesize a full 30-minute 48 kHz stereo 16-bit WAV (~345.6 MB) using a fixed 64 KiB buffer.
        let sample_rate = 48_000u32;
        let duration_secs = 30u64 * 60;
        let total_frames = u64::from(sample_rate) * duration_secs; // 86,400,000 frames
        let data_bytes = total_frames * 4; // 345,600,000 bytes (~329.6 MiB)
        let audio_path = entry_dir.join("audio.wav");

        let mut hasher = Sha256::new();
        {
            let mut f = File::create(&audio_path).unwrap();
            let header = encode_stereo_pcm16_wav_header(sample_rate, data_bytes as u32);
            hasher.update(header);
            f.write_all(&header).unwrap();

            // Deterministic 64 KiB pattern buffer (constant RAM).
            let mut pattern = vec![0u8; 64 * 1024];
            for (idx, chunk) in pattern.as_chunks_mut::<4>().0.iter_mut().enumerate() {
                let l = ((idx % 1024) as i16).wrapping_mul(17);
                let r = -l;
                chunk[0..2].copy_from_slice(&l.to_le_bytes());
                chunk[2..4].copy_from_slice(&r.to_le_bytes());
            }

            let mut remaining = data_bytes;
            while remaining > 0 {
                let to_write = (remaining as usize).min(pattern.len());
                hasher.update(&pattern[..to_write]);
                f.write_all(&pattern[..to_write]).unwrap();
                remaining -= to_write as u64;
            }
            f.sync_all().unwrap();
        }
        let expected_sha = hex_encode_lower(&hasher.finalize());
        let expected_file_len = 44 + data_bytes;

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
            title_hint: Some("30-Minute Streaming Benchmark".to_owned()),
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
            "benchmark: 30-min WAV ({:.1} MiB) streamed upload verified; process RSS = {:.2} MB",
            expected_file_len as f64 / (1024.0 * 1024.0),
            rss_mb
        );

        assert_eq!(report.uploaded, 1);
        assert!(outbox.list().unwrap().is_empty());

        let captured = received.lock().unwrap();
        assert_eq!(captured.len(), 1);
        assert_eq!(captured[0].audio_bytes, expected_file_len);
        assert_eq!(captured[0].audio_sha256, expected_sha);
        assert!(
            rss_mb < 100.0,
            "expected peak RSS < 100 MB during 345 MB streaming upload, got {rss_mb:.2} MB"
        );

        let _ = fs::remove_dir_all(&data_dir);
    }
}
