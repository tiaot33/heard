use crate::chunker::{
    DEFAULT_CHUNK_SECS, DEFAULT_SAMPLE_RATE_HZ, max_chunk_secs_for_sample_rate,
    recover_incomplete_sessions,
};
use crate::detect::rules::{
    BUILTIN_MEETING_APPS, BlacklistConfig, DEFAULT_END_GRACE_PERIOD,
    DEFAULT_ENTERTAINMENT_BLACKLIST, DEFAULT_WHITELIST_TRIGGER_HOLD_SECS, DetectorConfig,
    MAX_WHITELIST_TRIGGER_HOLD_SECS, builtin_meeting_app_keys, normalize_process_identifier,
};
use crate::meta::{
    default_data_dir, hex_encode_lower, read_file_retry_windows, write_atomic_file_with_mode,
};
use crate::outbox::{Outbox, RecentUploadsStore};
use crate::preroll::DEFAULT_PREROLL_SECS;
use crate::uploader::{
    ActiveUploadProgress, FlushReport, Uploader, UploaderConfig, classify_safe_error_summary,
};
use anyhow::{Context, Result, bail};
use clap::{ArgAction, Parser, Subcommand};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::collections::BTreeSet;
use std::fmt;
use std::fs;
#[cfg(unix)]
use std::io::{self, BufRead, BufReader, Read, Write};
#[cfg(not(unix))]
use std::io::{self, Read, Write};
use std::path::{Path, PathBuf};
#[cfg(any(unix, windows))]
use std::sync::Arc;
#[cfg(any(unix, windows))]
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
#[cfg(any(unix, windows))]
use std::sync::mpsc;
#[cfg(unix)]
use std::thread;
#[cfg(any(unix, windows))]
use std::thread::JoinHandle;
use std::time::{Duration, Instant};

#[cfg(unix)]
use std::os::unix::fs::PermissionsExt;
#[cfg(unix)]
use std::os::unix::net::{UnixListener, UnixStream};

const CONFIG_FILE_NAME: &str = "config.json";
const CONFIG_LOCK_FILE_NAME: &str = ".config.lock";
#[cfg(unix)]
const CONTROL_LOCK_FILE_NAME: &str = ".control.lock";
const CONTROL_SOCKET_NAME: &str = "control.sock";
pub const MAX_IPC_MESSAGE_BYTES: usize = 1024 * 1024;
/// Safe upper bound for serialized `ConfigGet` / `ConfigSet` IPC responses so combined
/// whitelist + blacklist payloads leave comfortable headroom under `MAX_IPC_MESSAGE_BYTES`.
pub const MAX_IPC_CONFIG_RESPONSE_BYTES: usize = 768 * 1024;
pub const MAX_SERVER_URL_BYTES: usize = 2048;
pub const MAX_BLACKLIST_ENTRY_BYTES: usize = 256;
pub const MAX_CHUNK_SECS: u32 = 22_369;
#[cfg(any(unix, windows))]
const IPC_IO_TIMEOUT: Duration = Duration::from_secs(5);
const OFFLINE_IPC_RETRY_ATTEMPTS: usize = 3;
#[cfg(any(unix, windows))]
const MAX_CONCURRENT_IPC_CLIENTS: usize = 32;
#[cfg(any(unix, windows))]
const IPC_QUEUE_CAPACITY: usize = 64;

pub const MAX_PREROLL_SECS: u32 = 60;
pub const DEFAULT_END_GRACE_SECS: f64 = DEFAULT_END_GRACE_PERIOD.as_secs_f64();
pub const DEFAULT_SERVER_URL: &str = "http://127.0.0.1:8080";
const LOOPBACK_TOKEN_FILE_NAME: &str = "auth_token";
const MAX_LOOPBACK_TOKEN_FILE_BYTES: usize = 4096;

fn default_true() -> bool {
    true
}

fn default_server_url() -> Option<String> {
    Some(DEFAULT_SERVER_URL.to_owned())
}

fn default_preroll_secs() -> u32 {
    DEFAULT_PREROLL_SECS
}

fn default_end_grace_secs() -> f64 {
    DEFAULT_END_GRACE_SECS
}

fn default_chunk_secs() -> u32 {
    DEFAULT_CHUNK_SECS
}

fn default_whitelist_trigger_hold_secs() -> u64 {
    DEFAULT_WHITELIST_TRIGGER_HOLD_SECS
}

fn is_false(v: &bool) -> bool {
    !*v
}

fn parse_url_port(port_str: &str) -> Result<u16> {
    if port_str.is_empty() || !port_str.bytes().all(|b| b.is_ascii_digit()) {
        bail!("server_url port must be a valid integer between 1 and 65535");
    }
    let port: u16 = port_str
        .parse()
        .map_err(|_| anyhow::anyhow!("server_url port must be between 1 and 65535"))?;
    if port == 0 {
        bail!("server_url port must be between 1 and 65535");
    }
    Ok(port)
}

pub fn normalize_server_url(raw: &str) -> Result<String> {
    if raw.chars().any(char::is_control) {
        bail!("server_url must not contain whitespace or control characters");
    }
    let trimmed = raw.trim();
    validate_server_url(trimmed)?;
    Ok(normalized_server_url_key(trimmed))
}

pub fn validate_server_url(raw: &str) -> Result<()> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        bail!("server_url must start with http:// or https://");
    }
    if trimmed.len() > MAX_SERVER_URL_BYTES {
        bail!("server_url exceeds maximum allowed length of {MAX_SERVER_URL_BYTES} bytes");
    }
    if trimmed
        .chars()
        .any(|c| c.is_whitespace() || c.is_control())
    {
        bail!("server_url must not contain whitespace or control characters");
    }
    let Some((scheme, rest)) = trimmed.split_once("://") else {
        bail!("server_url must start with http:// or https://");
    };
    if !scheme.eq_ignore_ascii_case("http") && !scheme.eq_ignore_ascii_case("https") {
        bail!("server_url must start with http:// or https://");
    }
    if rest.contains('?') {
        bail!("server_url must not contain a query string");
    }
    if rest.contains('#') {
        bail!("server_url must not contain a URL fragment");
    }
    let authority = rest.split('/').next().unwrap_or("");
    if authority.is_empty() {
        bail!("server_url must include a non-empty host");
    }
    if authority.contains('@') {
        bail!("server_url must not contain embedded credentials");
    }
    if let Some(after_open) = authority.strip_prefix('[') {
        let Some((ipv6_host, after_close)) = after_open.split_once(']') else {
            bail!("server_url has an unterminated IPv6 host bracket");
        };
        if ipv6_host.parse::<std::net::Ipv6Addr>().is_err() {
            bail!("server_url contains an invalid IPv6 host");
        }
        if !after_close.is_empty() {
            let Some(port_str) = after_close.strip_prefix(':') else {
                bail!("server_url has unexpected characters after IPv6 host");
            };
            let _ = parse_url_port(port_str)?;
        }
    } else {
        if authority.contains('[') || authority.contains(']') {
            bail!("server_url contains unexpected brackets in host");
        }
        match authority.split_once(':') {
            Some((host, port_str)) => {
                if host.is_empty() {
                    bail!("server_url must include a non-empty host");
                }
                if port_str.contains(':') {
                    bail!("server_url contains an invalid host:port authority");
                }
                let _ = parse_url_port(port_str)?;
            }
            None => {
                if authority.is_empty() {
                    bail!("server_url must include a non-empty host");
                }
            }
        }
    }
    Ok(())
}

/// Returns true when `raw` is a valid HTTP(S) `server_url` whose host targets loopback
/// (`127.0.0.0/8`, `::1`, or `localhost`).
pub fn is_loopback_server_url(raw: &str) -> bool {
    let trimmed = raw.trim();
    if validate_server_url(trimmed).is_err() {
        return false;
    }
    let Some((_, rest)) = trimmed.split_once("://") else {
        return false;
    };
    let authority = rest.split('/').next().unwrap_or("");
    if let Some(after_open) = authority.strip_prefix('[') {
        let Some((ipv6_host, _)) = after_open.split_once(']') else {
            return false;
        };
        return ipv6_host
            .parse::<std::net::Ipv6Addr>()
            .is_ok_and(|ip| ip.is_loopback());
    }
    let host = match authority.split_once(':') {
        Some((h, _)) => h,
        None => authority,
    };
    if host.eq_ignore_ascii_case("localhost") {
        return true;
    }
    host.parse::<std::net::Ipv4Addr>()
        .is_ok_and(|ip| ip.is_loopback())
}

/// Reads and validates a local `apps/server` loopback `auth_token` file without following
/// symlinks. On Unix, requires a regular file owned by the current effective UID with no
/// group or world permission bits (`mode & 0o077 == 0`, e.g. `0600`).
pub fn read_verified_loopback_token_file(path: &Path) -> Option<String> {
    #[cfg(unix)]
    let file = {
        use std::os::unix::fs::{MetadataExt, OpenOptionsExt};

        let mut opts = fs::OpenOptions::new();
        opts.read(true)
            .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK);
        let file = opts.open(path).ok()?;
        let meta = file.metadata().ok()?;
        if !meta.is_file() || meta.len() > MAX_LOOPBACK_TOKEN_FILE_BYTES as u64 {
            return None;
        }
        // SAFETY: `geteuid` is an always-safe POSIX syscall with no pointer arguments.
        let my_uid = unsafe { libc::geteuid() };
        if meta.uid() != my_uid {
            return None;
        }
        if (meta.mode() & 0o077) != 0 {
            return None;
        }
        file
    };

    #[cfg(windows)]
    let file = {
        use std::os::windows::fs::{MetadataExt, OpenOptionsExt};
        const FILE_FLAG_OPEN_REPARSE_POINT: u32 = 0x0020_0000;
        const FILE_ATTRIBUTE_REPARSE_POINT: u32 = 0x0400;

        let mut opts = fs::OpenOptions::new();
        opts.read(true).custom_flags(FILE_FLAG_OPEN_REPARSE_POINT);
        let file = opts.open(path).ok()?;
        let meta = file.metadata().ok()?;
        if !meta.is_file()
            || (meta.file_attributes() & FILE_ATTRIBUTE_REPARSE_POINT) != 0
            || meta.len() > MAX_LOOPBACK_TOKEN_FILE_BYTES as u64
        {
            return None;
        }
        file
    };

    #[cfg(not(any(unix, windows)))]
    let file = {
        let link_meta = fs::symlink_metadata(path).ok()?;
        if link_meta.file_type().is_symlink()
            || !link_meta.file_type().is_file()
            || link_meta.len() > MAX_LOOPBACK_TOKEN_FILE_BYTES as u64
        {
            return None;
        }
        fs::File::open(path).ok()?
    };

    let mut raw = Vec::new();
    file.take((MAX_LOOPBACK_TOKEN_FILE_BYTES + 1) as u64)
        .read_to_end(&mut raw)
        .ok()?;
    if raw.len() > MAX_LOOPBACK_TOKEN_FILE_BYTES {
        return None;
    }
    let text = String::from_utf8(raw).ok()?;
    let trimmed = text.trim();
    if trimmed.is_empty()
        || trimmed
            .chars()
            .any(|c| c.is_whitespace() || c.is_control())
    {
        return None;
    }
    Some(trimmed.to_owned())
}

fn default_local_server_data_dir<F>(env_lookup: &F) -> Option<PathBuf>
where
    F: Fn(&str) -> Option<String>,
{
    #[cfg(target_os = "macos")]
    {
        env_lookup("HOME")
            .filter(|v| !v.trim().is_empty())
            .map(|home| PathBuf::from(home).join("Library/Application Support/heard"))
    }
    #[cfg(target_os = "windows")]
    {
        for key in ["APPDATA", "LOCALAPPDATA"] {
            if let Some(val) = env_lookup(key)
                && !val.trim().is_empty()
            {
                return Some(PathBuf::from(val).join("heard"));
            }
        }
        env_lookup("USERPROFILE")
            .filter(|v| !v.trim().is_empty())
            .map(|p| PathBuf::from(p).join("AppData/Roaming/heard"))
    }
    #[cfg(not(any(target_os = "macos", target_os = "windows")))]
    {
        env_lookup("HOME")
            .filter(|v| !v.trim().is_empty())
            .map(|home| PathBuf::from(home).join(".local/share/heard"))
    }
}

fn default_recorder_data_dir_with_env<F>(env_lookup: &F) -> Option<PathBuf>
where
    F: Fn(&str) -> Option<String>,
{
    if let Some(dir) = env_lookup("HEARD_RECORDER_DATA_DIR")
        && !dir.trim().is_empty()
    {
        return Some(PathBuf::from(dir.trim()));
    }
    #[cfg(target_os = "macos")]
    {
        env_lookup("HOME")
            .filter(|v| !v.trim().is_empty())
            .map(|home| PathBuf::from(home).join("Library/Application Support/heard-recorder"))
    }
    #[cfg(target_os = "windows")]
    {
        for key in ["APPDATA", "LOCALAPPDATA"] {
            if let Some(val) = env_lookup(key)
                && !val.trim().is_empty()
            {
                return Some(PathBuf::from(val).join("heard-recorder"));
            }
        }
        env_lookup("USERPROFILE")
            .filter(|v| !v.trim().is_empty())
            .map(|p| PathBuf::from(p).join("AppData/Roaming/heard-recorder"))
    }
    #[cfg(not(any(target_os = "macos", target_os = "windows")))]
    {
        env_lookup("HOME")
            .filter(|v| !v.trim().is_empty())
            .map(|home| PathBuf::from(home).join(".local/share/heard-recorder"))
    }
}

/// Discovers an auto-generated loopback `0600` Bearer token file for `server_url`.
/// Returns `None` immediately for non-loopback URLs.
pub fn discover_loopback_auth_token(server_url: &str, recorder_data_dir: &Path) -> Option<String> {
    discover_loopback_auth_token_with_env(server_url, recorder_data_dir, |k| std::env::var(k).ok())
}

pub fn discover_loopback_auth_token_with_env<F>(
    server_url: &str,
    recorder_data_dir: &Path,
    env_lookup: F,
) -> Option<String>
where
    F: Fn(&str) -> Option<String>,
{
    if !is_loopback_server_url(server_url) {
        return None;
    }
    let mut candidates = Vec::new();
    if let Some(server_dir) = env_lookup("HEARD_DATA_DIR")
        && !server_dir.trim().is_empty()
    {
        candidates.push(PathBuf::from(server_dir.trim()).join(LOOPBACK_TOKEN_FILE_NAME));
    }
    candidates.push(recorder_data_dir.join(LOOPBACK_TOKEN_FILE_NAME));

    // Only consult ambient working-directory and platform-wide server paths when running with
    // the default recorder data directory so isolated `--data-dir` instances and tests stay hermetic.
    if default_recorder_data_dir_with_env(&env_lookup)
        .is_some_and(|default_dir| recorder_data_dir == default_dir)
    {
        candidates.push(PathBuf::from("data").join(LOOPBACK_TOKEN_FILE_NAME));
        if let Some(sys_server_dir) = default_local_server_data_dir(&env_lookup) {
            candidates.push(sys_server_dir.join(LOOPBACK_TOKEN_FILE_NAME));
        }
    }

    for candidate in candidates {
        if let Some(token) = read_verified_loopback_token_file(&candidate) {
            return Some(token);
        }
    }
    None
}

fn validate_end_grace_secs(secs: f64) -> Result<Duration> {
    if !secs.is_finite() || secs <= 0.0 {
        bail!("end_grace_secs must be a positive finite number of seconds");
    }
    let dur = Duration::try_from_secs_f64(secs).context("end_grace_secs is out of range")?;
    if Instant::now().checked_add(dur).is_none() {
        bail!("end_grace_secs exceeds representable timer range");
    }
    Ok(dur)
}

#[derive(Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RecorderConfig {
    #[serde(default = "default_true")]
    pub use_default_blacklist: bool,
    #[serde(default)]
    pub disabled_builtin_blacklist: Vec<String>,
    #[serde(default)]
    pub custom_blacklist: Vec<String>,
    #[serde(default = "default_true")]
    pub use_builtin_meeting_apps: bool,
    #[serde(default)]
    pub disabled_builtin_meeting_apps: Vec<String>,
    #[serde(default)]
    pub meeting_whitelist: Vec<String>,
    #[serde(default = "default_whitelist_trigger_hold_secs")]
    pub whitelist_trigger_hold_secs: u64,
    #[serde(default = "default_server_url")]
    pub server_url: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub auth_token: Option<String>,
    #[serde(default)]
    pub retain_uploaded: bool,
    #[serde(default = "default_true")]
    pub auto_detect: bool,
    #[serde(default = "default_preroll_secs")]
    pub preroll_secs: u32,
    #[serde(default = "default_end_grace_secs")]
    pub end_grace_secs: f64,
    #[serde(default = "default_chunk_secs")]
    pub chunk_secs: u32,
    #[serde(default)]
    pub capture_meeting_window_title: bool,
}

impl fmt::Debug for RecorderConfig {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("RecorderConfig")
            .field("use_default_blacklist", &self.use_default_blacklist)
            .field(
                "disabled_builtin_blacklist",
                &self.disabled_builtin_blacklist,
            )
            .field("custom_blacklist", &self.custom_blacklist)
            .field("use_builtin_meeting_apps", &self.use_builtin_meeting_apps)
            .field(
                "disabled_builtin_meeting_apps",
                &self.disabled_builtin_meeting_apps,
            )
            .field("meeting_whitelist", &self.meeting_whitelist)
            .field(
                "whitelist_trigger_hold_secs",
                &self.whitelist_trigger_hold_secs,
            )
            .field("server_url", &self.server_url)
            .field("auth_token", &self.auth_token.as_ref().map(|_| "[REDACTED]"))
            .field("retain_uploaded", &self.retain_uploaded)
            .field("auto_detect", &self.auto_detect)
            .field("preroll_secs", &self.preroll_secs)
            .field("end_grace_secs", &self.end_grace_secs)
            .field("chunk_secs", &self.chunk_secs)
            .field(
                "capture_meeting_window_title",
                &self.capture_meeting_window_title,
            )
            .finish()
    }
}

impl Default for RecorderConfig {
    fn default() -> Self {
        Self {
            use_default_blacklist: true,
            disabled_builtin_blacklist: Vec::new(),
            custom_blacklist: Vec::new(),
            use_builtin_meeting_apps: true,
            disabled_builtin_meeting_apps: Vec::new(),
            meeting_whitelist: Vec::new(),
            whitelist_trigger_hold_secs: DEFAULT_WHITELIST_TRIGGER_HOLD_SECS,
            server_url: Some(DEFAULT_SERVER_URL.to_owned()),
            auth_token: None,
            retain_uploaded: false,
            auto_detect: true,
            preroll_secs: DEFAULT_PREROLL_SECS,
            end_grace_secs: DEFAULT_END_GRACE_SECS,
            chunk_secs: DEFAULT_CHUNK_SECS,
            capture_meeting_window_title: false,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ConfigSnapshot {
    pub use_default_blacklist: bool,
    #[serde(default)]
    pub disabled_builtin_blacklist: Vec<String>,
    pub custom_blacklist: Vec<String>,
    #[serde(default = "default_true")]
    pub use_builtin_meeting_apps: bool,
    #[serde(default)]
    pub disabled_builtin_meeting_apps: Vec<String>,
    #[serde(default)]
    pub meeting_whitelist: Vec<String>,
    #[serde(default = "default_whitelist_trigger_hold_secs")]
    pub whitelist_trigger_hold_secs: u64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub server_url: Option<String>,
    pub auth_token_configured: bool,
    pub retain_uploaded: bool,
    pub auto_detect: bool,
    pub preroll_secs: u32,
    pub end_grace_secs: f64,
    pub chunk_secs: u32,
    #[serde(default)]
    pub capture_meeting_window_title: bool,
}

#[derive(Clone, Default, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ConfigPatch {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub server_url: Option<String>,
    #[serde(default, skip_serializing_if = "is_false")]
    pub clear_server_url: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub auth_token: Option<String>,
    #[serde(default, skip_serializing_if = "is_false")]
    pub clear_auth_token: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub retain_uploaded: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub auto_detect: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub preroll_secs: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub end_grace_secs: Option<f64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub chunk_secs: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub use_builtin_meeting_apps: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub whitelist_trigger_hold_secs: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub capture_meeting_window_title: Option<bool>,
}

impl fmt::Debug for ConfigPatch {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("ConfigPatch")
            .field("server_url", &self.server_url)
            .field("clear_server_url", &self.clear_server_url)
            .field("auth_token", &self.auth_token.as_ref().map(|_| "[REDACTED]"))
            .field("clear_auth_token", &self.clear_auth_token)
            .field("retain_uploaded", &self.retain_uploaded)
            .field("auto_detect", &self.auto_detect)
            .field("preroll_secs", &self.preroll_secs)
            .field("end_grace_secs", &self.end_grace_secs)
            .field("chunk_secs", &self.chunk_secs)
            .field("use_builtin_meeting_apps", &self.use_builtin_meeting_apps)
            .field(
                "whitelist_trigger_hold_secs",
                &self.whitelist_trigger_hold_secs,
            )
            .field(
                "capture_meeting_window_title",
                &self.capture_meeting_window_title,
            )
            .finish()
    }
}

impl ConfigPatch {
    pub fn is_empty(&self) -> bool {
        self.server_url.is_none()
            && !self.clear_server_url
            && self.auth_token.is_none()
            && !self.clear_auth_token
            && self.retain_uploaded.is_none()
            && self.auto_detect.is_none()
            && self.preroll_secs.is_none()
            && self.end_grace_secs.is_none()
            && self.chunk_secs.is_none()
            && self.use_builtin_meeting_apps.is_none()
            && self.whitelist_trigger_hold_secs.is_none()
            && self.capture_meeting_window_title.is_none()
    }

    pub fn validate(&self) -> Result<()> {
        if self.server_url.is_some() && self.clear_server_url {
            bail!("cannot combine --server-url with --clear-server-url");
        }
        if self.auth_token.is_some() && self.clear_auth_token {
            bail!("cannot combine --auth-token with --clear-auth-token");
        }
        if self.clear_server_url && self.auth_token.is_some() {
            bail!("cannot set --auth-token while clearing server_url");
        }
        if let Some(ref url) = self.server_url {
            validate_server_url(url)?;
        }
        if let Some(ref token) = self.auth_token
            && token.trim().is_empty()
        {
            bail!("auth_token must not be empty; use --clear-auth-token to clear");
        }
        if let Some(chunk_secs) = self.chunk_secs {
            let max_secs = max_chunk_secs_for_sample_rate(DEFAULT_SAMPLE_RATE_HZ);
            if chunk_secs == 0 || chunk_secs > max_secs {
                bail!(
                    "chunk_secs must be between 1 and {max_secs} seconds for 48 kHz RIFF WAV limit (got {chunk_secs})"
                );
            }
        }
        if let Some(preroll_secs) = self.preroll_secs
            && preroll_secs > MAX_PREROLL_SECS
        {
            bail!("preroll_secs must be <= {MAX_PREROLL_SECS} (got {preroll_secs})");
        }
        if let Some(end_grace_secs) = self.end_grace_secs {
            let _ = validate_end_grace_secs(end_grace_secs)?;
        }
        if let Some(hold_secs) = self.whitelist_trigger_hold_secs
            && hold_secs > MAX_WHITELIST_TRIGGER_HOLD_SECS
        {
            bail!(
                "whitelist_trigger_hold_secs must be <= {MAX_WHITELIST_TRIGGER_HOLD_SECS} (got {hold_secs})"
            );
        }
        Ok(())
    }
}

pub struct ConfigDirLock {
    _file: fs::File,
}

impl ConfigDirLock {
    pub fn acquire(data_dir: &Path) -> Result<Self> {
        Self::acquire_internal(data_dir, None, None, None)
    }

    pub fn acquire_cancellable(
        data_dir: &Path,
        deadline: Instant,
        stop_requested: &AtomicBool,
        cancelled: Option<&AtomicBool>,
    ) -> Result<Self> {
        Self::acquire_internal(data_dir, Some(deadline), Some(stop_requested), cancelled)
    }

    fn acquire_internal(
        data_dir: &Path,
        deadline: Option<Instant>,
        stop_requested: Option<&AtomicBool>,
        cancelled: Option<&AtomicBool>,
    ) -> Result<Self> {
        fs::create_dir_all(data_dir)
            .with_context(|| format!("failed to create data dir {}", data_dir.display()))?;
        #[cfg(unix)]
        let _ = fs::set_permissions(data_dir, fs::Permissions::from_mode(0o700));

        let lock_path = data_dir.join(CONFIG_LOCK_FILE_NAME);
        let mut opts = fs::OpenOptions::new();
        opts.create(true).read(true).write(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            opts.mode(0o600);
        }
        let file = opts
            .open(&lock_path)
            .with_context(|| format!("failed to open config lock {}", lock_path.display()))?;

        #[cfg(unix)]
        {
            use std::os::unix::io::AsRawFd;
            let nonblocking = deadline.is_some() || stop_requested.is_some() || cancelled.is_some();
            let flags = if nonblocking {
                libc::LOCK_EX | libc::LOCK_NB
            } else {
                libc::LOCK_EX
            };
            loop {
                if stop_requested.is_some_and(|s| s.load(Ordering::Acquire)) {
                    bail!("aborted config lock acquisition during shutdown");
                }
                if cancelled.is_some_and(|c| c.load(Ordering::Acquire)) {
                    bail!("config lock acquisition cancelled");
                }
                if deadline.is_some_and(|d| Instant::now() >= d) {
                    bail!("timed out waiting for exclusive config lock");
                }
                // SAFETY: `file.as_raw_fd()` is a valid open file descriptor owned by `file`.
                let rc = unsafe { libc::flock(file.as_raw_fd(), flags) };
                if rc == 0 {
                    break;
                }
                let err = io::Error::last_os_error();
                if err.kind() == io::ErrorKind::Interrupted {
                    continue;
                }
                if nonblocking && err.kind() == io::ErrorKind::WouldBlock {
                    thread::sleep(Duration::from_millis(10));
                    continue;
                }
                return Err(err).with_context(|| {
                    format!("failed to acquire exclusive lock on {}", lock_path.display())
                });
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

            let nonblocking = deadline.is_some() || stop_requested.is_some() || cancelled.is_some();
            let flags = if nonblocking {
                LOCKFILE_EXCLUSIVE_LOCK | LOCKFILE_FAIL_IMMEDIATELY
            } else {
                LOCKFILE_EXCLUSIVE_LOCK
            };
            loop {
                if stop_requested.is_some_and(|s| s.load(Ordering::Acquire)) {
                    bail!("aborted config lock acquisition during shutdown");
                }
                if cancelled.is_some_and(|c| c.load(Ordering::Acquire)) {
                    bail!("config lock acquisition cancelled");
                }
                if deadline.is_some_and(|d| Instant::now() >= d) {
                    bail!("timed out waiting for exclusive config lock");
                }
                let mut overlapped = OVERLAPPED::default();
                // SAFETY: `file.as_raw_handle()` is a valid open Win32 file handle owned by `file`,
                // and `overlapped` is zero-initialized on the stack.
                let res = unsafe {
                    LockFileEx(
                        HANDLE(file.as_raw_handle()),
                        flags,
                        Some(0),
                        1,
                        0,
                        &mut overlapped,
                    )
                };
                match res {
                    Ok(()) => break,
                    Err(err)
                        if nonblocking && err.code() == ERROR_LOCK_VIOLATION.to_hresult() =>
                    {
                        std::thread::sleep(Duration::from_millis(10));
                        continue;
                    }
                    Err(err) => {
                        return Err(err).with_context(|| {
                            format!("failed to acquire exclusive lock on {}", lock_path.display())
                        });
                    }
                }
            }
        }

        Ok(Self { _file: file })
    }
}

#[derive(Debug, Clone, Default)]
pub struct DaemonCliOverrides {
    pub chunk_secs: Option<u32>,
    pub auto_detect: Option<bool>,
    pub preroll_secs: Option<u32>,
    pub end_grace_secs: Option<f64>,
    pub retain_uploaded: Option<bool>,
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct ConfigReloadEffects {
    pub uploader_changed: bool,
    pub detector_changed: bool,
    pub standby_changed: bool,
    pub blacklist_changed: bool,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct BlacklistDelta {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub use_default_blacklist: Option<bool>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub added_apps: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub removed_apps: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub disabled_builtin_added: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub disabled_builtin_removed: Vec<String>,
}

impl BlacklistDelta {
    pub fn is_empty(&self) -> bool {
        self.use_default_blacklist.is_none()
            && self.added_apps.is_empty()
            && self.removed_apps.is_empty()
            && self.disabled_builtin_added.is_empty()
            && self.disabled_builtin_removed.is_empty()
    }
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct WhitelistDelta {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub use_builtin_meeting_apps: Option<bool>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub added_apps: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub removed_apps: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub disabled_builtin_added: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub disabled_builtin_removed: Vec<String>,
}

impl WhitelistDelta {
    pub fn is_empty(&self) -> bool {
        self.use_builtin_meeting_apps.is_none()
            && self.added_apps.is_empty()
            && self.removed_apps.is_empty()
            && self.disabled_builtin_added.is_empty()
            && self.disabled_builtin_removed.is_empty()
    }
}

/// Returns a SHA-256 hex digest of the normalized `server_url` and `auth_token` pair
/// so concurrent credential edits (including same-URL token rotation) can be detected
/// without exposing the raw token.
pub fn credential_fingerprint(cfg: &RecorderConfig) -> String {
    let mut hasher = Sha256::new();
    if let Some(url) = cfg
        .server_url
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        hasher.update(normalized_server_url_key(url).as_bytes());
    }
    hasher.update(b"\0");
    if let Some(tok) = cfg
        .auth_token
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        hasher.update(tok.as_bytes());
    }
    hex_encode_lower(&hasher.finalize())
}

#[derive(Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct SettingsSaveDelta {
    pub patch: ConfigPatch,
    pub blacklist: BlacklistDelta,
    #[serde(default)]
    pub whitelist: WhitelistDelta,
    /// Expected `credential_fingerprint` of disk `config.json` observed when the form was loaded.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub expected_credential_fingerprint: Option<String>,
}

impl fmt::Debug for SettingsSaveDelta {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("SettingsSaveDelta")
            .field("patch", &self.patch)
            .field("blacklist", &self.blacklist)
            .field("whitelist", &self.whitelist)
            .field(
                "expected_credential_fingerprint",
                &self.expected_credential_fingerprint,
            )
            .finish()
    }
}

impl SettingsSaveDelta {
    pub fn is_empty(&self) -> bool {
        self.patch.is_empty() && self.blacklist.is_empty() && self.whitelist.is_empty()
    }

    pub fn touches_credentials(&self) -> bool {
        self.patch.server_url.is_some()
            || self.patch.clear_server_url
            || self.patch.auth_token.is_some()
            || self.patch.clear_auth_token
    }
}

#[derive(Debug, Clone)]
pub struct PreparedConfigReload {
    pub disk_cfg: RecorderConfig,
    pub next_effective: RecorderConfig,
    pub effects: ConfigReloadEffects,
    pub next_server_url_override: bool,
    pub next_auth_token_override: bool,
}

#[derive(Debug, Clone)]
pub struct DaemonRuntimeConfig {
    pub persisted: RecorderConfig,
    pub effective: RecorderConfig,
    pub server_url_override_active: bool,
    pub auth_token_override_active: bool,
    pub auth_token_revision: u64,
    pub startup_bound_server_url: Option<String>,
}

impl DaemonRuntimeConfig {
    pub fn from_runtime(
        runtime: &ResolvedRuntimeArgs,
        overrides: DaemonCliOverrides,
    ) -> Result<Self> {
        let mut effective = runtime.persisted_config.clone();
        effective.server_url = runtime.server_url.clone();
        effective.auth_token = runtime.auth_token.clone();
        if let Some(chunk_secs) = overrides.chunk_secs {
            effective.chunk_secs = chunk_secs;
        }
        if let Some(auto_detect) = overrides.auto_detect {
            effective.auto_detect = auto_detect;
        }
        if let Some(preroll_secs) = overrides.preroll_secs {
            effective.preroll_secs = preroll_secs;
        }
        if let Some(end_grace_secs) = overrides.end_grace_secs {
            effective.end_grace_secs = end_grace_secs;
        }
        if let Some(retain_uploaded) = overrides.retain_uploaded {
            effective.retain_uploaded = retain_uploaded;
        }
        effective.normalize();
        effective.validate()?;
        let server_url_override_active = runtime.server_url_from_startup;
        let auth_token_override_active = runtime.auth_token_from_startup;
        let startup_bound_server_url = effective.server_url.clone();
        let auth_token_revision = u64::from(effective.auth_token.is_some());
        Ok(Self {
            persisted: runtime.persisted_config.clone(),
            effective,
            server_url_override_active,
            auth_token_override_active,
            auth_token_revision,
            startup_bound_server_url,
        })
    }

    pub fn snapshot(&self) -> ConfigSnapshot {
        self.effective.snapshot()
    }

    pub fn snapshot_with_blacklist_overrides(
        &self,
        extra_apps: &[String],
        no_default_blacklist: bool,
    ) -> ConfigSnapshot {
        self.effective
            .snapshot_with_blacklist_overrides(extra_apps, no_default_blacklist)
    }

    pub fn sync_blacklist(&mut self, updated: &RecorderConfig) {
        self.persisted.use_default_blacklist = updated.use_default_blacklist;
        self.persisted.disabled_builtin_blacklist = updated.disabled_builtin_blacklist.clone();
        self.persisted.custom_blacklist = updated.custom_blacklist.clone();
        self.effective.use_default_blacklist = updated.use_default_blacklist;
        self.effective.disabled_builtin_blacklist = updated.disabled_builtin_blacklist.clone();
        self.effective.custom_blacklist = updated.custom_blacklist.clone();
    }

    pub fn sync_whitelist(&mut self, updated: &RecorderConfig) {
        self.persisted.use_builtin_meeting_apps = updated.use_builtin_meeting_apps;
        self.persisted.disabled_builtin_meeting_apps =
            updated.disabled_builtin_meeting_apps.clone();
        self.persisted.meeting_whitelist = updated.meeting_whitelist.clone();
        self.persisted.whitelist_trigger_hold_secs = updated.whitelist_trigger_hold_secs;
        self.effective.use_builtin_meeting_apps = updated.use_builtin_meeting_apps;
        self.effective.disabled_builtin_meeting_apps =
            updated.disabled_builtin_meeting_apps.clone();
        self.effective.meeting_whitelist = updated.meeting_whitelist.clone();
        self.effective.whitelist_trigger_hold_secs = updated.whitelist_trigger_hold_secs;
    }

    pub fn prepare_live_patch(
        &self,
        data_dir: &Path,
        patch: &ConfigPatch,
        extra_exclude_apps: &[String],
        no_default_blacklist: bool,
    ) -> Result<PreparedConfigReload> {
        patch.validate()?;
        let mut disk_cfg = RecorderConfig::load_unvalidated(data_dir)?;

        if patch.auth_token.is_some() && patch.server_url.is_none() && !patch.clear_server_url {
            let disk_key = disk_cfg.server_url.as_deref().map(normalized_server_url_key);
            let live_key = self
                .effective
                .server_url
                .as_deref()
                .map(normalized_server_url_key);
            if disk_key != live_key {
                bail!(
                    "refusing to apply token-only update while daemon runtime server_url differs from persisted config.json server_url; pass --server-url explicitly"
                );
            }
        }

        disk_cfg.apply_patch(patch)?;

        let mut next_effective = self.effective.clone();
        next_effective.apply_patch(patch)?;
        let blacklist_changed = self.effective.use_default_blacklist
            != disk_cfg.use_default_blacklist
            || self.effective.disabled_builtin_blacklist != disk_cfg.disabled_builtin_blacklist
            || self.effective.custom_blacklist != disk_cfg.custom_blacklist;
        next_effective.use_default_blacklist = disk_cfg.use_default_blacklist;
        next_effective.disabled_builtin_blacklist = disk_cfg.disabled_builtin_blacklist.clone();
        next_effective.custom_blacklist = disk_cfg.custom_blacklist.clone();
        next_effective.use_builtin_meeting_apps = disk_cfg.use_builtin_meeting_apps;
        next_effective.disabled_builtin_meeting_apps =
            disk_cfg.disabled_builtin_meeting_apps.clone();
        next_effective.meeting_whitelist = disk_cfg.meeting_whitelist.clone();
        next_effective.whitelist_trigger_hold_secs = disk_cfg.whitelist_trigger_hold_secs;

        validate_combined_config_ipc_bounds(
            &next_effective,
            extra_exclude_apps,
            no_default_blacklist,
        )?;
        validate_combined_config_ipc_bounds(&disk_cfg, extra_exclude_apps, no_default_blacklist)?;

        let detector_rules_changed = self.effective.end_grace_secs.to_bits()
            != next_effective.end_grace_secs.to_bits()
            || self.effective.use_builtin_meeting_apps != next_effective.use_builtin_meeting_apps
            || self.effective.disabled_builtin_meeting_apps
                != next_effective.disabled_builtin_meeting_apps
            || self.effective.meeting_whitelist != next_effective.meeting_whitelist
            || self.effective.whitelist_trigger_hold_secs
                != next_effective.whitelist_trigger_hold_secs;

        let effects = ConfigReloadEffects {
            uploader_changed: self.effective.server_url != next_effective.server_url
                || self.effective.auth_token != next_effective.auth_token
                || self.effective.retain_uploaded != next_effective.retain_uploaded,
            detector_changed: detector_rules_changed || blacklist_changed,
            standby_changed: self.effective.auto_detect != next_effective.auto_detect
                || self.effective.preroll_secs != next_effective.preroll_secs,
            blacklist_changed,
        };

        let next_server_url_override = if patch.server_url.is_some() || patch.clear_server_url {
            false
        } else {
            self.server_url_override_active
        };
        let next_auth_token_override =
            if patch.auth_token.is_some() || patch.clear_auth_token || patch.clear_server_url {
                false
            } else {
                self.auth_token_override_active
            };

        Ok(PreparedConfigReload {
            disk_cfg,
            next_effective,
            effects,
            next_server_url_override,
            next_auth_token_override,
        })
    }

    pub fn prepare_settings_delta(
        &self,
        data_dir: &Path,
        delta: &SettingsSaveDelta,
        extra_exclude_apps: &[String],
        no_default_blacklist: bool,
    ) -> Result<PreparedConfigReload> {
        delta.patch.validate()?;
        for app in delta
            .blacklist
            .added_apps
            .iter()
            .chain(delta.blacklist.disabled_builtin_added.iter())
            .chain(delta.whitelist.added_apps.iter())
            .chain(delta.whitelist.disabled_builtin_added.iter())
        {
            let norm = normalize_process_identifier(app);
            if norm.len() > MAX_BLACKLIST_ENTRY_BYTES {
                bail!(
                    "app rule entry exceeds maximum length of {MAX_BLACKLIST_ENTRY_BYTES} bytes"
                );
            }
        }

        let mut disk_cfg = RecorderConfig::load_unvalidated(data_dir)?;

        if delta.touches_credentials()
            && let Some(ref expected_fp) = delta.expected_credential_fingerprint
        {
            let current_fp = credential_fingerprint(&disk_cfg);
            if current_fp != *expected_fp {
                bail!(
                    "server credentials were modified externally since settings were opened; reload settings before saving credential changes"
                );
            }
        }

        if let Some(ref new_url) = delta.patch.server_url
            && delta.patch.auth_token.is_none()
            && !delta.patch.clear_auth_token
            && self.auth_token_override_active
        {
            let bound_key = self
                .startup_bound_server_url
                .as_deref()
                .map(normalized_server_url_key);
            let next_key = Some(normalized_server_url_key(new_url));
            if bound_key != next_key {
                bail!(
                    "refusing to forward startup auth_token override to a different server_url; set or clear auth_token explicitly"
                );
            }
        }

        if delta.patch.auth_token.is_some()
            && delta.patch.server_url.is_none()
            && !delta.patch.clear_server_url
        {
            let disk_key = disk_cfg.server_url.as_deref().map(normalized_server_url_key);
            let live_key = self
                .effective
                .server_url
                .as_deref()
                .map(normalized_server_url_key);
            if disk_key != live_key {
                bail!(
                    "refusing to apply token-only update while runtime server_url override differs from persisted config.json server_url; update server_url explicitly"
                );
            }
        }

        disk_cfg.apply_patch(&delta.patch)?;
        disk_cfg.apply_blacklist_delta(&delta.blacklist)?;
        disk_cfg.apply_whitelist_delta(&delta.whitelist)?;

        let mut next_effective = self.effective.clone();
        next_effective.apply_patch(&delta.patch)?;
        let blacklist_changed = self.effective.use_default_blacklist
            != disk_cfg.use_default_blacklist
            || self.effective.disabled_builtin_blacklist != disk_cfg.disabled_builtin_blacklist
            || self.effective.custom_blacklist != disk_cfg.custom_blacklist;
        next_effective.use_default_blacklist = disk_cfg.use_default_blacklist;
        next_effective.disabled_builtin_blacklist = disk_cfg.disabled_builtin_blacklist.clone();
        next_effective.custom_blacklist = disk_cfg.custom_blacklist.clone();
        next_effective.use_builtin_meeting_apps = disk_cfg.use_builtin_meeting_apps;
        next_effective.disabled_builtin_meeting_apps =
            disk_cfg.disabled_builtin_meeting_apps.clone();
        next_effective.meeting_whitelist = disk_cfg.meeting_whitelist.clone();
        next_effective.whitelist_trigger_hold_secs = disk_cfg.whitelist_trigger_hold_secs;

        validate_combined_config_ipc_bounds(
            &next_effective,
            extra_exclude_apps,
            no_default_blacklist,
        )?;
        validate_combined_config_ipc_bounds(&disk_cfg, extra_exclude_apps, no_default_blacklist)?;

        let detector_rules_changed = self.effective.end_grace_secs.to_bits()
            != next_effective.end_grace_secs.to_bits()
            || self.effective.use_builtin_meeting_apps != next_effective.use_builtin_meeting_apps
            || self.effective.disabled_builtin_meeting_apps
                != next_effective.disabled_builtin_meeting_apps
            || self.effective.meeting_whitelist != next_effective.meeting_whitelist
            || self.effective.whitelist_trigger_hold_secs
                != next_effective.whitelist_trigger_hold_secs;

        let effects = ConfigReloadEffects {
            uploader_changed: self.effective.server_url != next_effective.server_url
                || self.effective.auth_token != next_effective.auth_token
                || self.effective.retain_uploaded != next_effective.retain_uploaded,
            detector_changed: detector_rules_changed || blacklist_changed,
            standby_changed: self.effective.auto_detect != next_effective.auto_detect
                || self.effective.preroll_secs != next_effective.preroll_secs,
            blacklist_changed,
        };

        let next_server_url_override =
            if delta.patch.server_url.is_some() || delta.patch.clear_server_url {
                false
            } else {
                self.server_url_override_active
            };
        let next_auth_token_override = if delta.patch.auth_token.is_some()
            || delta.patch.clear_auth_token
            || delta.patch.clear_server_url
        {
            false
        } else {
            self.auth_token_override_active
        };

        Ok(PreparedConfigReload {
            disk_cfg,
            next_effective,
            effects,
            next_server_url_override,
            next_auth_token_override,
        })
    }

    pub fn commit_live_patch(
        &mut self,
        data_dir: &Path,
        prepared: PreparedConfigReload,
    ) -> Result<ConfigReloadEffects> {
        prepared.disk_cfg.save(data_dir)?;
        Ok(self.apply_prepared_in_memory(prepared))
    }

    pub fn apply_live_patch(
        &mut self,
        data_dir: &Path,
        patch: &ConfigPatch,
    ) -> Result<ConfigReloadEffects> {
        let prepared = self.prepare_live_patch(data_dir, patch, &[], false)?;
        self.commit_live_patch(data_dir, prepared)
    }

    pub fn prepare_disk_reload(
        &self,
        data_dir: &Path,
        extra_exclude_apps: &[String],
        no_default_blacklist: bool,
    ) -> Result<PreparedConfigReload> {
        let disk_cfg = RecorderConfig::load(data_dir)?;
        let mut next_effective = disk_cfg.clone();
        if self.server_url_override_active {
            next_effective.server_url = self.effective.server_url.clone();
        }
        if self.auth_token_override_active {
            let bound_key = self
                .startup_bound_server_url
                .as_deref()
                .map(normalized_server_url_key);
            let next_key = next_effective
                .server_url
                .as_deref()
                .map(normalized_server_url_key);
            if bound_key != next_key {
                bail!(
                    "refusing to reload disk server_url change while a startup auth_token override is bound to a different server"
                );
            }
            next_effective.auth_token = self.effective.auth_token.clone();
        }
        next_effective.normalize();
        next_effective.validate()?;

        let response_snapshot = next_effective
            .snapshot_with_blacklist_overrides(extra_exclude_apps, no_default_blacklist);
        validate_config_ipc_bounds(&response_snapshot)?;
        let blacklist_snapshot =
            disk_cfg.blacklist_snapshot_with_overrides(extra_exclude_apps, no_default_blacklist);
        validate_blacklist_snapshot_ipc_bounds(&blacklist_snapshot)?;
        validate_whitelist_snapshot_ipc_bounds(&disk_cfg.whitelist_snapshot())?;

        let blacklist_changed = self.effective.use_default_blacklist
            != next_effective.use_default_blacklist
            || self.effective.disabled_builtin_blacklist
                != next_effective.disabled_builtin_blacklist
            || self.effective.custom_blacklist != next_effective.custom_blacklist;
        let detector_rules_changed = self.effective.end_grace_secs.to_bits()
            != next_effective.end_grace_secs.to_bits()
            || self.effective.use_builtin_meeting_apps != next_effective.use_builtin_meeting_apps
            || self.effective.disabled_builtin_meeting_apps
                != next_effective.disabled_builtin_meeting_apps
            || self.effective.meeting_whitelist != next_effective.meeting_whitelist
            || self.effective.whitelist_trigger_hold_secs
                != next_effective.whitelist_trigger_hold_secs;

        let effects = ConfigReloadEffects {
            uploader_changed: self.effective.server_url != next_effective.server_url
                || self.effective.auth_token != next_effective.auth_token
                || self.effective.retain_uploaded != next_effective.retain_uploaded,
            detector_changed: detector_rules_changed || blacklist_changed,
            standby_changed: self.effective.auto_detect != next_effective.auto_detect
                || self.effective.preroll_secs != next_effective.preroll_secs,
            blacklist_changed,
        };

        Ok(PreparedConfigReload {
            disk_cfg,
            next_effective,
            effects,
            next_server_url_override: self.server_url_override_active,
            next_auth_token_override: self.auth_token_override_active,
        })
    }

    pub fn apply_prepared_in_memory(&mut self, prepared: PreparedConfigReload) -> ConfigReloadEffects {
        if self.effective.auth_token != prepared.next_effective.auth_token {
            self.auth_token_revision = self.auth_token_revision.wrapping_add(1);
        }
        self.persisted = prepared.disk_cfg;
        self.effective = prepared.next_effective;
        self.server_url_override_active = prepared.next_server_url_override;
        self.auth_token_override_active = prepared.next_auth_token_override;
        prepared.effects
    }
}

fn apply_set_delta(target: &mut Vec<String>, added: &[String], removed: &[String]) {
    if added.is_empty() && removed.is_empty() {
        return;
    }
    let mut set: BTreeSet<String> = target.iter().cloned().collect();
    for app in removed {
        let norm = normalize_process_identifier(app);
        set.remove(&norm);
    }
    for app in added {
        let norm = normalize_process_identifier(app);
        if !norm.is_empty() {
            set.insert(norm);
        }
    }
    *target = set.into_iter().collect();
}

fn normalize_identifier_list(items: &[String]) -> Vec<String> {
    items
        .iter()
        .map(|id| normalize_process_identifier(id))
        .filter(|id| !id.is_empty())
        .collect::<BTreeSet<String>>()
        .into_iter()
        .collect()
}

pub fn validate_builtin_meeting_keys(keys: &[String]) -> Result<Vec<String>> {
    let mut out = BTreeSet::new();
    for raw in keys {
        let norm = normalize_process_identifier(raw);
        if norm.is_empty() {
            bail!("built-in meeting app key cannot be empty");
        }
        if !BUILTIN_MEETING_APPS.iter().any(|spec| spec.key == norm) {
            let valid: Vec<&str> = BUILTIN_MEETING_APPS.iter().map(|s| s.key).collect();
            bail!(
                "unknown built-in meeting app key '{raw}'; valid keys are: {}",
                valid.join(", ")
            );
        }
        out.insert(norm);
    }
    Ok(out.into_iter().collect())
}

pub fn validate_builtin_blacklist_keys(keys: &[String]) -> Result<Vec<String>> {
    let mut out = BTreeSet::new();
    for raw in keys {
        let norm = normalize_process_identifier(raw);
        if norm.is_empty() {
            bail!("built-in exclusion app identifier cannot be empty");
        }
        if !DEFAULT_ENTERTAINMENT_BLACKLIST.contains(&norm.as_str()) {
            bail!(
                "unknown built-in exclusion app identifier '{raw}'; run `heard-recorder blacklist get` to inspect built-in entries"
            );
        }
        out.insert(norm);
    }
    Ok(out.into_iter().collect())
}

impl RecorderConfig {
    pub fn load_unvalidated(data_dir: &Path) -> Result<Self> {
        let path = config_file_path(data_dir);
        let bytes = match read_file_retry_windows(&path) {
            Ok(b) => b,
            Err(err) if err.kind() == io::ErrorKind::NotFound => return Ok(Self::default()),
            Err(err) => {
                return Err(err).with_context(|| format!("failed to read {}", path.display()));
            }
        };
        let mut cfg: Self = serde_json::from_slice(&bytes)
            .with_context(|| format!("failed to parse {}", path.display()))?;
        cfg.normalize();
        Ok(cfg)
    }

    pub fn load(data_dir: &Path) -> Result<Self> {
        let path = config_file_path(data_dir);
        let cfg = Self::load_unvalidated(data_dir)?;
        cfg.validate()
            .with_context(|| format!("invalid configuration in {}", path.display()))?;
        Ok(cfg)
    }

    /// Acquires `ConfigDirLock` before reading `config.json` so concurrent atomic renames
    /// (`MoveFileExW` on Windows or `rename` on Unix) from external CLI or runtime saves never
    /// race with callers that do not already hold `ConfigDirLock`.
    pub fn load_locked(data_dir: &Path) -> Result<Self> {
        let _lock = ConfigDirLock::acquire(data_dir)?;
        Self::load(data_dir)
    }

    pub fn save(&self, data_dir: &Path) -> Result<()> {
        let mut normalized = self.clone();
        normalized.normalize();
        normalized.validate()?;
        let bytes = serde_json::to_vec_pretty(&normalized)
            .context("failed to serialize recorder config")?;
        let path = config_file_path(data_dir);
        write_atomic_file_with_mode(&path, &bytes, Some(0o600))?;
        Ok(())
    }

    pub fn validate(&self) -> Result<()> {
        let max_secs = max_chunk_secs_for_sample_rate(DEFAULT_SAMPLE_RATE_HZ);
        if self.chunk_secs == 0 || self.chunk_secs > max_secs {
            bail!(
                "chunk_secs must be between 1 and {max_secs} seconds for 48 kHz RIFF WAV limit (got {})",
                self.chunk_secs
            );
        }
        if self.preroll_secs > MAX_PREROLL_SECS {
            bail!(
                "preroll_secs must be <= {MAX_PREROLL_SECS} (got {})",
                self.preroll_secs
            );
        }
        let _ = validate_end_grace_secs(self.end_grace_secs)?;
        if self.whitelist_trigger_hold_secs > MAX_WHITELIST_TRIGGER_HOLD_SECS {
            bail!(
                "whitelist_trigger_hold_secs must be <= {MAX_WHITELIST_TRIGGER_HOLD_SECS} (got {})",
                self.whitelist_trigger_hold_secs
            );
        }
        if let Some(ref url) = self.server_url {
            validate_server_url(url)?;
        }
        for app in &self.custom_blacklist {
            if app.len() > MAX_BLACKLIST_ENTRY_BYTES {
                bail!(
                    "custom_blacklist entry exceeds maximum length of {MAX_BLACKLIST_ENTRY_BYTES} bytes"
                );
            }
        }
        for app in &self.disabled_builtin_blacklist {
            if app.len() > MAX_BLACKLIST_ENTRY_BYTES {
                bail!(
                    "disabled_builtin_blacklist entry exceeds maximum length of {MAX_BLACKLIST_ENTRY_BYTES} bytes"
                );
            }
        }
        for app in &self.meeting_whitelist {
            if app.len() > MAX_BLACKLIST_ENTRY_BYTES {
                bail!(
                    "meeting_whitelist entry exceeds maximum length of {MAX_BLACKLIST_ENTRY_BYTES} bytes"
                );
            }
        }
        for app in &self.disabled_builtin_meeting_apps {
            if app.len() > MAX_BLACKLIST_ENTRY_BYTES {
                bail!(
                    "disabled_builtin_meeting_apps entry exceeds maximum length of {MAX_BLACKLIST_ENTRY_BYTES} bytes"
                );
            }
        }
        Ok(())
    }

    pub fn normalize(&mut self) {
        self.custom_blacklist = normalize_identifier_list(&self.custom_blacklist);
        self.disabled_builtin_blacklist =
            normalize_identifier_list(&self.disabled_builtin_blacklist);
        self.meeting_whitelist = normalize_identifier_list(&self.meeting_whitelist);
        self.disabled_builtin_meeting_apps =
            normalize_identifier_list(&self.disabled_builtin_meeting_apps);
        if let Some(ref url) = self.server_url {
            let trimmed = url.trim();
            if trimmed.is_empty() {
                self.server_url = None;
            } else if trimmed.len() != url.len() {
                self.server_url = Some(trimmed.to_owned());
            }
        }
        if let Some(ref token) = self.auth_token {
            let trimmed = token.trim();
            if trimmed.is_empty() {
                self.auth_token = None;
            } else if trimmed.len() != token.len() {
                self.auth_token = Some(trimmed.to_owned());
            }
        }
    }

    pub fn apply_patch(&mut self, patch: &ConfigPatch) -> Result<()> {
        patch.validate()?;
        let has_existing_token = self
            .auth_token
            .as_deref()
            .is_some_and(|t| !t.trim().is_empty());
        if let Some(ref new_url) = patch.server_url
            && has_existing_token
            && patch.auth_token.is_none()
            && !patch.clear_auth_token
        {
            let existing_key = self.server_url.as_deref().map(normalized_server_url_key);
            let new_key = Some(normalized_server_url_key(new_url));
            if existing_key != new_key {
                bail!(
                    "refusing to reuse existing auth_token for a different server_url; pass --auth-token or --clear-auth-token explicitly"
                );
            }
        }

        let mut candidate = self.clone();
        if patch.clear_server_url {
            candidate.server_url = None;
            candidate.auth_token = None;
        } else if let Some(ref url) = patch.server_url {
            candidate.server_url = Some(url.trim().to_owned());
        }
        if patch.clear_auth_token {
            candidate.auth_token = None;
        } else if let Some(ref token) = patch.auth_token {
            candidate.auth_token = Some(token.trim().to_owned());
        }
        if let Some(retain_uploaded) = patch.retain_uploaded {
            candidate.retain_uploaded = retain_uploaded;
        }
        if let Some(auto_detect) = patch.auto_detect {
            candidate.auto_detect = auto_detect;
        }
        if let Some(preroll_secs) = patch.preroll_secs {
            candidate.preroll_secs = preroll_secs;
        }
        if let Some(end_grace_secs) = patch.end_grace_secs {
            candidate.end_grace_secs = end_grace_secs;
        }
        if let Some(chunk_secs) = patch.chunk_secs {
            candidate.chunk_secs = chunk_secs;
        }
        if let Some(use_builtin_meeting_apps) = patch.use_builtin_meeting_apps {
            candidate.use_builtin_meeting_apps = use_builtin_meeting_apps;
        }
        if let Some(whitelist_trigger_hold_secs) = patch.whitelist_trigger_hold_secs {
            candidate.whitelist_trigger_hold_secs = whitelist_trigger_hold_secs;
        }
        if let Some(capture_meeting_window_title) = patch.capture_meeting_window_title {
            candidate.capture_meeting_window_title = capture_meeting_window_title;
        }
        candidate.normalize();
        candidate.validate()?;
        *self = candidate;
        Ok(())
    }

    pub fn apply_blacklist_delta(&mut self, delta: &BlacklistDelta) -> Result<()> {
        let disabled_added = validate_builtin_blacklist_keys(&delta.disabled_builtin_added)?;
        let disabled_removed = validate_builtin_blacklist_keys(&delta.disabled_builtin_removed)?;
        for app in &delta.added_apps {
            let norm = normalize_process_identifier(app);
            if norm.len() > MAX_BLACKLIST_ENTRY_BYTES {
                bail!(
                    "custom_blacklist entry exceeds maximum length of {MAX_BLACKLIST_ENTRY_BYTES} bytes"
                );
            }
        }
        let mut candidate = self.clone();
        if let Some(use_def) = delta.use_default_blacklist {
            candidate.use_default_blacklist = use_def;
        }
        apply_set_delta(
            &mut candidate.custom_blacklist,
            &delta.added_apps,
            &delta.removed_apps,
        );
        apply_set_delta(
            &mut candidate.disabled_builtin_blacklist,
            &disabled_added,
            &disabled_removed,
        );
        candidate.normalize();
        candidate.validate()?;
        *self = candidate;
        Ok(())
    }

    pub fn apply_whitelist_delta(&mut self, delta: &WhitelistDelta) -> Result<()> {
        let disabled_added = validate_builtin_meeting_keys(&delta.disabled_builtin_added)?;
        let disabled_removed = validate_builtin_meeting_keys(&delta.disabled_builtin_removed)?;
        for app in &delta.added_apps {
            let norm = normalize_process_identifier(app);
            if norm.len() > MAX_BLACKLIST_ENTRY_BYTES {
                bail!(
                    "meeting_whitelist entry exceeds maximum length of {MAX_BLACKLIST_ENTRY_BYTES} bytes"
                );
            }
        }
        let mut candidate = self.clone();
        if let Some(use_builtin) = delta.use_builtin_meeting_apps {
            candidate.use_builtin_meeting_apps = use_builtin;
        }
        apply_set_delta(
            &mut candidate.meeting_whitelist,
            &delta.added_apps,
            &delta.removed_apps,
        );
        apply_set_delta(
            &mut candidate.disabled_builtin_meeting_apps,
            &disabled_added,
            &disabled_removed,
        );
        candidate.normalize();
        candidate.validate()?;
        *self = candidate;
        Ok(())
    }

    pub fn snapshot(&self) -> ConfigSnapshot {
        self.snapshot_with_blacklist_overrides(&[], false)
    }

    pub fn snapshot_with_blacklist_overrides(
        &self,
        extra_apps: &[String],
        no_default_blacklist: bool,
    ) -> ConfigSnapshot {
        let mut custom: BTreeSet<String> = self.custom_blacklist.iter().cloned().collect();
        for app in extra_apps {
            let norm = normalize_process_identifier(app);
            if !norm.is_empty() {
                custom.insert(norm);
            }
        }
        ConfigSnapshot {
            use_default_blacklist: self.use_default_blacklist && !no_default_blacklist,
            disabled_builtin_blacklist: self.disabled_builtin_blacklist.clone(),
            custom_blacklist: custom.into_iter().collect(),
            use_builtin_meeting_apps: self.use_builtin_meeting_apps,
            disabled_builtin_meeting_apps: self.disabled_builtin_meeting_apps.clone(),
            meeting_whitelist: self.meeting_whitelist.clone(),
            whitelist_trigger_hold_secs: self.whitelist_trigger_hold_secs,
            server_url: self.server_url.clone(),
            auth_token_configured: self
                .auth_token
                .as_deref()
                .is_some_and(|t| !t.trim().is_empty()),
            retain_uploaded: self.retain_uploaded,
            auto_detect: self.auto_detect,
            preroll_secs: self.preroll_secs,
            end_grace_secs: self.end_grace_secs,
            chunk_secs: self.chunk_secs,
            capture_meeting_window_title: self.capture_meeting_window_title,
        }
    }

    pub fn to_blacklist_config(
        &self,
        extra_apps: &[String],
        no_default_blacklist: bool,
    ) -> BlacklistConfig {
        let include_defaults = self.use_default_blacklist && !no_default_blacklist;
        let combined = self
            .custom_blacklist
            .iter()
            .chain(extra_apps.iter())
            .cloned();
        BlacklistConfig::with_disabled_builtins(
            include_defaults,
            self.disabled_builtin_blacklist.iter().cloned(),
            combined,
        )
    }

    pub fn to_detector_config(
        &self,
        end_grace_period: Duration,
        blacklist: &BlacklistConfig,
    ) -> DetectorConfig {
        DetectorConfig {
            end_grace_period,
            whitelist_trigger_hold: Duration::from_secs(self.whitelist_trigger_hold_secs),
            use_builtin_meeting_apps: self.use_builtin_meeting_apps,
            disabled_builtin_meeting_apps: self
                .disabled_builtin_meeting_apps
                .iter()
                .map(|k| normalize_process_identifier(k))
                .filter(|k| !k.is_empty())
                .collect(),
            custom_meeting_whitelist: self.meeting_whitelist.clone(),
            excluded_blacklist: blacklist.clone(),
            ..DetectorConfig::default()
        }
    }

    pub fn blacklist_snapshot(&self) -> BlacklistSnapshot {
        self.blacklist_snapshot_with_overrides(&[], false)
    }

    pub fn blacklist_snapshot_with_overrides(
        &self,
        extra_apps: &[String],
        no_default_blacklist: bool,
    ) -> BlacklistSnapshot {
        let default_apps: Vec<String> = DEFAULT_ENTERTAINMENT_BLACKLIST
            .iter()
            .map(|s| (*s).to_owned())
            .collect();
        let disabled_set: BTreeSet<String> = self
            .disabled_builtin_blacklist
            .iter()
            .map(|s| normalize_process_identifier(s))
            .filter(|s| !s.is_empty())
            .collect();
        let effective_use_defaults = self.use_default_blacklist && !no_default_blacklist;
        let mut effective: BTreeSet<String> = BTreeSet::new();
        if effective_use_defaults {
            for app in &default_apps {
                if !disabled_set.contains(app) {
                    effective.insert(app.clone());
                }
            }
        }
        effective.extend(self.custom_blacklist.iter().cloned());
        for app in extra_apps {
            let norm = normalize_process_identifier(app);
            if !norm.is_empty() {
                effective.insert(norm);
            }
        }
        BlacklistSnapshot {
            use_default_blacklist: effective_use_defaults,
            disabled_builtin_apps: disabled_set.into_iter().collect(),
            custom_apps: self.custom_blacklist.clone(),
            default_apps,
            effective_apps: effective.into_iter().collect(),
        }
    }

    pub fn whitelist_snapshot(&self) -> WhitelistSnapshot {
        let builtin_apps = builtin_meeting_app_keys();
        let disabled_set: BTreeSet<String> = self
            .disabled_builtin_meeting_apps
            .iter()
            .map(|s| normalize_process_identifier(s))
            .filter(|s| !s.is_empty())
            .collect();
        let effective_builtin_apps = if self.use_builtin_meeting_apps {
            BUILTIN_MEETING_APPS
                .iter()
                .filter(|spec| !disabled_set.contains(spec.key))
                .map(|spec| spec.key.to_owned())
                .collect()
        } else {
            Vec::new()
        };
        WhitelistSnapshot {
            use_builtin_meeting_apps: self.use_builtin_meeting_apps,
            whitelist_trigger_hold_secs: self.whitelist_trigger_hold_secs,
            custom_apps: self.meeting_whitelist.clone(),
            builtin_apps,
            disabled_builtin_apps: disabled_set.into_iter().collect(),
            effective_builtin_apps,
        }
    }
}

pub fn config_file_path(data_dir: &Path) -> PathBuf {
    data_dir.join(CONFIG_FILE_NAME)
}

pub fn control_socket_path(data_dir: &Path) -> PathBuf {
    data_dir.join(CONTROL_SOCKET_NAME)
}

/// Derives a deterministic, per-data-dir Windows Named Pipe path (`\\.\pipe\heard-recorder-<hash>`).
/// Hashing the normalized path avoids Win32 pipe character/length limits while isolating instances.
pub fn control_pipe_name(data_dir: &Path) -> String {
    let resolved = fs::canonicalize(data_dir).unwrap_or_else(|_| data_dir.to_path_buf());
    let raw = resolved.to_string_lossy();
    let trimmed = raw
        .strip_prefix(r"\\?\")
        .unwrap_or(&raw)
        .trim()
        .trim_end_matches(['\\', '/']);
    let mut normalized = String::with_capacity(trimmed.len());
    for ch in trimmed.chars() {
        if ch == '/' {
            normalized.push('\\');
        } else {
            normalized.push(ch.to_ascii_lowercase());
        }
    }
    let digest = Sha256::digest(normalized.as_bytes());
    let short_hex = hex_encode_lower(&digest[..16]);
    format!(r"\\.\pipe\heard-recorder-{short_hex}")
}

pub fn control_endpoint_display(data_dir: &Path) -> String {
    #[cfg(windows)]
    {
        control_pipe_name(data_dir)
    }
    #[cfg(not(windows))]
    {
        control_socket_path(data_dir).display().to_string()
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct BlacklistSnapshot {
    pub use_default_blacklist: bool,
    #[serde(default)]
    pub disabled_builtin_apps: Vec<String>,
    pub custom_apps: Vec<String>,
    pub default_apps: Vec<String>,
    pub effective_apps: Vec<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct WhitelistSnapshot {
    pub use_builtin_meeting_apps: bool,
    #[serde(default = "default_whitelist_trigger_hold_secs")]
    pub whitelist_trigger_hold_secs: u64,
    pub custom_apps: Vec<String>,
    pub builtin_apps: Vec<String>,
    #[serde(default)]
    pub disabled_builtin_apps: Vec<String>,
    pub effective_builtin_apps: Vec<String>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct RecorderStatus {
    pub state: String,
    pub active_meeting_app: Option<String>,
    pub recording_duration_sec: f64,
    pub outbox_pending: usize,
    pub outbox_failed: usize,
    pub server_configured: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub active_upload: Option<ActiveUploadProgress>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub outbox_last_error: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_uploaded_session_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_uploaded_job_id: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "cmd", rename_all = "snake_case")]
pub enum ControlRequest {
    Status,
    Start {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        title_hint: Option<String>,
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        tags: Vec<String>,
    },
    Stop,
    FocusSettings,
    RetryFailedOutbox,
    UpdateSessionMetadata {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        session_client_id: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        title_hint: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        tags: Option<Vec<String>>,
    },
    BlacklistGet,
    BlacklistSet {
        apps: Vec<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        use_default_blacklist: Option<bool>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        disabled_builtin_apps: Option<Vec<String>>,
    },
    BlacklistPatch(BlacklistDelta),
    WhitelistGet,
    WhitelistSet {
        apps: Vec<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        use_builtin_meeting_apps: Option<bool>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        disabled_builtin_apps: Option<Vec<String>>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        whitelist_trigger_hold_secs: Option<u64>,
    },
    WhitelistPatch(WhitelistDelta),
    ConfigGet,
    ConfigSet(ConfigPatch),
}

pub fn is_already_running_error(err: &anyhow::Error) -> bool {
    let text = format!("{err:#}");
    text.contains("another heard-recorder daemon is already listening")
}

pub fn is_mutating_control_request(req: &ControlRequest) -> bool {
    matches!(
        req,
        ControlRequest::Start { .. }
            | ControlRequest::RetryFailedOutbox
            | ControlRequest::UpdateSessionMetadata { .. }
            | ControlRequest::ConfigSet(_)
            | ControlRequest::BlacklistSet { .. }
            | ControlRequest::BlacklistPatch(_)
            | ControlRequest::WhitelistSet { .. }
            | ControlRequest::WhitelistPatch(_)
    )
}

pub(crate) const CONFIG_UPDATED_MESSAGE: &str = "config updated";

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ControlResponse {
    pub ok: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub error: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub status: Option<RecorderStatus>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub blacklist: Option<BlacklistSnapshot>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub whitelist: Option<WhitelistSnapshot>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub config: Option<ConfigSnapshot>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub session_client_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub message: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub warnings: Vec<String>,
}

impl ControlResponse {
    pub fn err(message: impl Into<String>) -> Self {
        Self {
            ok: false,
            error: Some(message.into()),
            status: None,
            blacklist: None,
            whitelist: None,
            config: None,
            session_client_id: None,
            message: None,
            warnings: Vec::new(),
        }
    }
}

#[cfg(any(unix, windows))]
pub struct ControlRequestMeta {
    pub deadline: Instant,
    pub cancelled: Arc<AtomicBool>,
    #[cfg(unix)]
    peer_stream: Option<UnixStream>,
}

#[cfg(any(unix, windows))]
impl ControlRequestMeta {
    pub fn is_expired_or_cancelled(&self) -> bool {
        let expired = self.cancelled.load(Ordering::Acquire) || Instant::now() >= self.deadline;
        #[cfg(unix)]
        {
            expired
                || self
                    .peer_stream
                    .as_ref()
                    .is_some_and(is_unix_peer_disconnected)
        }
        #[cfg(not(unix))]
        {
            expired
        }
    }
}

#[cfg(any(unix, windows))]
struct PendingControlRequest {
    request: ControlRequest,
    resp_tx: mpsc::SyncSender<ControlResponse>,
    meta: ControlRequestMeta,
}

#[cfg(any(unix, windows))]
impl PendingControlRequest {
    fn is_expired_or_disconnected(&self) -> bool {
        self.meta.is_expired_or_cancelled()
    }
}

#[cfg(any(unix, windows))]
struct ActiveClientGuard {
    counter: Arc<AtomicUsize>,
}

#[cfg(any(unix, windows))]
impl Drop for ActiveClientGuard {
    fn drop(&mut self) {
        self.counter.fetch_sub(1, Ordering::AcqRel);
    }
}

#[cfg(any(unix, windows))]
pub struct ControlServer {
    socket_path: PathBuf,
    req_rx: mpsc::Receiver<PendingControlRequest>,
    shutdown: Arc<AtomicBool>,
    accept_handle: Option<JoinHandle<()>>,
    /// Held for the entire lifetime of `ControlServer` (dropped AFTER `Drop::drop` removes
    /// `socket_path`) to eliminate any TOCTOU race between two daemons binding `control.sock`.
    #[cfg(unix)]
    _lock_file: fs::File,
}

#[cfg(unix)]
impl ControlServer {
    pub fn bind(data_dir: &Path) -> Result<Self> {
        use std::os::unix::fs::OpenOptionsExt;
        use std::os::unix::io::AsRawFd;

        fs::create_dir_all(data_dir)
            .with_context(|| format!("failed to create data dir {}", data_dir.display()))?;
        let _ = fs::set_permissions(data_dir, fs::Permissions::from_mode(0o700));

        let socket_path = control_socket_path(data_dir);
        let lock_path = data_dir.join(CONTROL_LOCK_FILE_NAME);
        let lock_file = fs::OpenOptions::new()
            .create(true)
            .read(true)
            .write(true)
            .truncate(false)
            .mode(0o600)
            .open(&lock_path)
            .with_context(|| format!("failed to open control lock {}", lock_path.display()))?;
        // SAFETY: `lock_file.as_raw_fd()` is a valid open file descriptor owned by `lock_file`.
        let flock_rc = unsafe { libc::flock(lock_file.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) };
        if flock_rc != 0 {
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::WouldBlock
                || err.raw_os_error() == Some(libc::EWOULDBLOCK)
                || err.raw_os_error() == Some(libc::EAGAIN)
            {
                bail!(
                    "another heard-recorder daemon is already listening on {}",
                    socket_path.display()
                );
            }
            return Err(err).with_context(|| {
                format!("failed to acquire exclusive control lock {}", lock_path.display())
            });
        }

        if socket_path.exists() {
            match UnixStream::connect(&socket_path) {
                Ok(_) => {
                    bail!(
                        "another heard-recorder daemon is already listening on {}",
                        socket_path.display()
                    );
                }
                Err(_) => {
                    let _ = fs::remove_file(&socket_path);
                }
            }
        }

        let listener = UnixListener::bind(&socket_path).with_context(|| {
            format!(
                "failed to bind control Unix socket at {}",
                socket_path.display()
            )
        })?;
        fs::set_permissions(&socket_path, fs::Permissions::from_mode(0o600)).with_context(|| {
            format!(
                "failed to set 0600 permissions on {}",
                socket_path.display()
            )
        })?;
        listener
            .set_nonblocking(true)
            .context("failed to set control socket non-blocking")?;

        let (req_tx, req_rx) = mpsc::sync_channel::<PendingControlRequest>(IPC_QUEUE_CAPACITY);
        let shutdown = Arc::new(AtomicBool::new(false));
        let shutdown_bg = Arc::clone(&shutdown);
        let active_clients = Arc::new(AtomicUsize::new(0));

        let accept_handle = thread::Builder::new()
            .name("heard-ipc-accept".to_owned())
            .spawn(move || {
                use std::os::unix::io::AsRawFd;

                while !shutdown_bg.load(Ordering::Acquire) {
                    let mut pfd = libc::pollfd {
                        fd: listener.as_raw_fd(),
                        events: libc::POLLIN,
                        revents: 0,
                    };
                    // SAFETY: `pfd` points to a single valid `libc::pollfd` holding `listener`'s open fd.
                    let rc = unsafe { libc::poll(&mut pfd, 1, 50) };
                    if rc <= 0 {
                        continue;
                    }
                    loop {
                        match listener.accept() {
                            Ok((stream, _addr)) => {
                                let prev = active_clients.fetch_add(1, Ordering::AcqRel);
                                if prev >= MAX_CONCURRENT_IPC_CLIENTS {
                                    active_clients.fetch_sub(1, Ordering::AcqRel);
                                    write_ipc_response_best_effort(
                                        stream,
                                        &ControlResponse::err("too many concurrent IPC clients"),
                                    );
                                    continue;
                                }
                                let guard = ActiveClientGuard {
                                    counter: Arc::clone(&active_clients),
                                };
                                let tx = req_tx.clone();
                                let spawn_res = thread::Builder::new()
                                    .name("heard-ipc-client".to_owned())
                                    .spawn(move || {
                                        let _guard = guard;
                                        serve_ipc_client_thread(stream, tx);
                                    });
                                if let Err(err) = spawn_res {
                                    eprintln!("ipc: warning: failed to spawn client thread: {err}");
                                }
                            }
                            Err(err) if err.kind() == io::ErrorKind::WouldBlock => break,
                            Err(err) => {
                                eprintln!("ipc: warning: accept error on control socket: {err}");
                                break;
                            }
                        }
                    }
                }
            })
            .context("failed to spawn IPC accept thread")?;

        Ok(Self {
            socket_path,
            req_rx,
            shutdown,
            accept_handle: Some(accept_handle),
            _lock_file: lock_file,
        })
    }
}

#[cfg(any(unix, windows))]
impl ControlServer {
    pub fn poll_once<F>(&self, mut handler: F)
    where
        F: FnMut(ControlRequest) -> ControlResponse,
    {
        self.poll_once_with_meta(|req, _meta| handler(req));
    }

    pub fn poll_once_with_meta<F>(&self, mut handler: F)
    where
        F: FnMut(ControlRequest, ControlRequestMeta) -> ControlResponse,
    {
        while let Ok(pending) = self.req_rx.try_recv() {
            if pending.is_expired_or_disconnected() {
                continue;
            }
            let response = handler(pending.request, pending.meta);
            let _ = pending.resp_tx.send(response);
        }
    }

    pub fn poll_wait<F>(&self, timeout: Duration, mut handler: F) -> bool
    where
        F: FnMut(ControlRequest) -> ControlResponse,
    {
        let mut handled = false;
        match self.req_rx.recv_timeout(timeout) {
            Ok(pending) => {
                if !pending.is_expired_or_disconnected() {
                    let response = handler(pending.request);
                    let _ = pending.resp_tx.send(response);
                    handled = true;
                }
                while let Ok(next) = self.req_rx.try_recv() {
                    if next.is_expired_or_disconnected() {
                        continue;
                    }
                    let response = handler(next.request);
                    let _ = next.resp_tx.send(response);
                    handled = true;
                }
            }
            Err(mpsc::RecvTimeoutError::Timeout | mpsc::RecvTimeoutError::Disconnected) => {}
        }
        handled
    }

    pub fn poll_wait_cancellable<F>(
        &self,
        timeout: Duration,
        stop_requested: &AtomicBool,
        mut handler: F,
    ) -> bool
    where
        F: FnMut(ControlRequest) -> ControlResponse,
    {
        self.poll_wait_cancellable_with_meta(timeout, stop_requested, |req, _meta| handler(req))
    }

    pub fn poll_wait_cancellable_with_meta<F>(
        &self,
        timeout: Duration,
        stop_requested: &AtomicBool,
        mut handler: F,
    ) -> bool
    where
        F: FnMut(ControlRequest, ControlRequestMeta) -> ControlResponse,
    {
        if stop_requested.load(Ordering::Acquire) {
            return false;
        }
        let mut handled = false;
        match self.req_rx.recv_timeout(timeout) {
            Ok(pending) => {
                if !pending.is_expired_or_disconnected() {
                    let response = if stop_requested.load(Ordering::Acquire)
                        && is_mutating_control_request(&pending.request)
                    {
                        ControlResponse::err("daemon is shutting down")
                    } else {
                        handler(pending.request, pending.meta)
                    };
                    let _ = pending.resp_tx.send(response);
                    handled = true;
                }
                while let Ok(next) = self.req_rx.try_recv() {
                    if next.is_expired_or_disconnected() {
                        continue;
                    }
                    let response = if stop_requested.load(Ordering::Acquire)
                        && is_mutating_control_request(&next.request)
                    {
                        ControlResponse::err("daemon is shutting down")
                    } else {
                        handler(next.request, next.meta)
                    };
                    let _ = next.resp_tx.send(response);
                    handled = true;
                }
            }
            Err(mpsc::RecvTimeoutError::Timeout | mpsc::RecvTimeoutError::Disconnected) => {}
        }
        handled
    }

    pub fn socket_path(&self) -> &Path {
        &self.socket_path
    }
}

#[cfg(unix)]
impl Drop for ControlServer {
    fn drop(&mut self) {
        self.shutdown.store(true, Ordering::Release);
        if let Some(handle) = self.accept_handle.take() {
            let _ = handle.join();
        }
        let _ = fs::remove_file(&self.socket_path);
    }
}

#[cfg(unix)]
fn is_unix_peer_disconnected(stream: &UnixStream) -> bool {
    use std::os::unix::io::AsRawFd;

    let mut pfd = libc::pollfd {
        fd: stream.as_raw_fd(),
        events: libc::POLLHUP | libc::POLLERR,
        revents: 0,
    };
    // SAFETY: `pfd` points to a single valid `libc::pollfd` holding `stream`'s open socket fd.
    let rc = unsafe { libc::poll(&mut pfd, 1, 0) };
    if rc <= 0 {
        return false;
    }
    (pfd.revents & (libc::POLLHUP | libc::POLLERR | libc::POLLNVAL)) != 0
}

#[cfg(unix)]
fn write_ipc_response_best_effort(mut stream: UnixStream, response: &ControlResponse) {
    let _ = stream.set_nonblocking(false);
    let _ = stream.set_write_timeout(Some(IPC_IO_TIMEOUT));
    let mut bytes = match serde_json::to_vec(response) {
        Ok(b) if b.len() < MAX_IPC_MESSAGE_BYTES => b,
        Ok(_) => serde_json::to_vec(&ControlResponse::err(format!(
            "IPC response exceeded maximum allowed size ({MAX_IPC_MESSAGE_BYTES} bytes)"
        )))
        .unwrap_or_default(),
        Err(_) => return,
    };
    if bytes.is_empty() {
        return;
    }
    bytes.push(b'\n');
    let _ = stream.write_all(&bytes);
    let _ = stream.flush();
}

#[cfg(unix)]
fn serve_ipc_client_thread(stream: UnixStream, req_tx: mpsc::SyncSender<PendingControlRequest>) {
    let deadline = Instant::now() + IPC_IO_TIMEOUT;
    let _ = stream.set_nonblocking(false);
    let _ = stream.set_read_timeout(Some(IPC_IO_TIMEOUT));
    let _ = stream.set_write_timeout(Some(IPC_IO_TIMEOUT));

    let request = match read_ipc_request(&stream) {
        Ok(req) => req,
        Err(err) => {
            write_ipc_response_best_effort(
                stream,
                &ControlResponse::err(format!("invalid IPC request: {err:#}")),
            );
            return;
        }
    };

    if Instant::now() >= deadline || is_unix_peer_disconnected(&stream) {
        return;
    }

    let (resp_tx, resp_rx) = mpsc::sync_channel(1);
    let cancelled = Arc::new(AtomicBool::new(false));
    let pending = PendingControlRequest {
        request,
        resp_tx,
        meta: ControlRequestMeta {
            deadline,
            cancelled: Arc::clone(&cancelled),
            peer_stream: stream.try_clone().ok(),
        },
    };

    if req_tx.try_send(pending).is_err() {
        write_ipc_response_best_effort(
            stream,
            &ControlResponse::err("daemon IPC queue is busy; retry shortly"),
        );
        return;
    }

    let remaining = deadline.saturating_duration_since(Instant::now());
    match resp_rx.recv_timeout(remaining) {
        Ok(resp) => {
            write_ipc_response_best_effort(stream, &resp);
        }
        Err(_) => {
            cancelled.store(true, Ordering::Release);
        }
    }
}

#[cfg(unix)]
fn read_ipc_line_bounded(stream: &UnixStream, max_bytes: usize) -> Result<String> {
    let mut reader = BufReader::new(stream.take((max_bytes as u64) + 1));
    let mut line = String::new();
    let n = reader
        .read_line(&mut line)
        .context("failed to read IPC line")?;
    if n == 0 {
        bail!("empty IPC message");
    }
    if line.len() > max_bytes || (line.len() == max_bytes && !line.ends_with('\n')) {
        bail!("IPC message exceeded maximum allowed size ({max_bytes} bytes)");
    }
    Ok(line)
}

#[cfg(unix)]
fn read_ipc_request(stream: &UnixStream) -> Result<ControlRequest> {
    let line = read_ipc_line_bounded(stream, MAX_IPC_MESSAGE_BYTES)
        .context("failed to read request line")?;
    serde_json::from_str(line.trim()).context("failed to parse JSON request")
}

#[cfg(unix)]
pub fn try_send_control_request(
    data_dir: &Path,
    req: &ControlRequest,
) -> Result<Option<ControlResponse>> {
    let mut payload = serde_json::to_vec(req).context("failed to serialize IPC request")?;
    payload.push(b'\n');
    if payload.len() > MAX_IPC_MESSAGE_BYTES {
        bail!(
            "IPC request size ({} bytes) exceeds maximum allowed size ({MAX_IPC_MESSAGE_BYTES} bytes)",
            payload.len()
        );
    }

    let socket_path = control_socket_path(data_dir);
    if !socket_path.exists() {
        return Ok(None);
    }
    let mut stream = match UnixStream::connect(&socket_path) {
        Ok(s) => s,
        Err(err)
            if matches!(
                err.kind(),
                io::ErrorKind::NotFound | io::ErrorKind::ConnectionRefused
            ) =>
        {
            return Ok(None);
        }
        Err(err) => {
            return Err(err).with_context(|| {
                format!(
                    "failed to connect to daemon control socket {}",
                    socket_path.display()
                )
            });
        }
    };

    stream.set_read_timeout(Some(IPC_IO_TIMEOUT))?;
    stream.set_write_timeout(Some(IPC_IO_TIMEOUT))?;

    stream
        .write_all(&payload)
        .context("failed to write IPC request")?;
    stream.flush()?;

    let line = match read_ipc_line_bounded(&stream, MAX_IPC_MESSAGE_BYTES) {
        Ok(line) => line,
        Err(err) => {
            if let Some(io_err) = err.chain().find_map(|e| e.downcast_ref::<io::Error>())
                && matches!(
                    io_err.kind(),
                    io::ErrorKind::WouldBlock | io::ErrorKind::TimedOut
                )
            {
                return Err(err).context(
                    "failed to read IPC response (timed out; run 'heard-recorder status' to verify daemon state)",
                );
            }
            return Err(err).context("failed to read IPC response");
        }
    };
    let resp: ControlResponse =
        serde_json::from_str(line.trim()).context("failed to parse daemon IPC response")?;
    Ok(Some(resp))
}

#[cfg(windows)]
mod windows_pipe_ipc {
    use super::{
        ActiveClientGuard, ControlRequest, ControlResponse, ControlServer, IPC_IO_TIMEOUT,
        IPC_QUEUE_CAPACITY, MAX_CONCURRENT_IPC_CLIENTS, MAX_IPC_MESSAGE_BYTES,
        PendingControlRequest, control_pipe_name,
    };
    use anyhow::{Context, Result, bail};
    use std::fs;
    use std::mem::size_of;
    use std::path::{Path, PathBuf};
    use std::sync::Arc;
    use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
    use std::sync::mpsc;
    use std::thread;
    use std::time::{Duration, Instant};
    use windows::Win32::Foundation::{
        CloseHandle, ERROR_ACCESS_DENIED, ERROR_BROKEN_PIPE, ERROR_FILE_NOT_FOUND,
        ERROR_INSUFFICIENT_BUFFER, ERROR_IO_PENDING, ERROR_MORE_DATA, ERROR_NO_DATA,
        ERROR_PIPE_BUSY, ERROR_PIPE_CONNECTED, ERROR_SEM_TIMEOUT, ERROR_SUCCESS, GENERIC_READ,
        GENERIC_WRITE, HANDLE, HLOCAL, INVALID_HANDLE_VALUE, LocalFree, WAIT_OBJECT_0,
        WAIT_TIMEOUT,
    };
    use windows::Win32::Security::Authorization::{
        ConvertSidToStringSidW, ConvertStringSecurityDescriptorToSecurityDescriptorW,
        GetSecurityInfo, SDDL_REVISION_1, SE_KERNEL_OBJECT,
    };
    use windows::Win32::Security::{
        EqualSid, GetTokenInformation, OWNER_SECURITY_INFORMATION, PSECURITY_DESCRIPTOR, PSID,
        SECURITY_ATTRIBUTES, TOKEN_QUERY, TOKEN_USER, TokenUser,
    };
    use windows::Win32::Storage::FileSystem::{
        CreateFileW, FILE_FLAG_FIRST_PIPE_INSTANCE, FILE_FLAG_OVERLAPPED, FILE_SHARE_NONE,
        OPEN_EXISTING, PIPE_ACCESS_DUPLEX, ReadFile, SECURITY_ANONYMOUS, SECURITY_SQOS_PRESENT,
        WriteFile,
    };
    use windows::Win32::System::IO::{CancelIoEx, GetOverlappedResult, OVERLAPPED};
    use windows::Win32::System::Pipes::{
        ConnectNamedPipe, CreateNamedPipeW, DisconnectNamedPipe, PIPE_READMODE_BYTE,
        PIPE_REJECT_REMOTE_CLIENTS, PIPE_TYPE_BYTE, PIPE_UNLIMITED_INSTANCES, PIPE_WAIT,
        WaitNamedPipeW,
    };
    use windows::Win32::System::Threading::{
        CreateEventW, GetCurrentProcess, OpenProcessToken, ResetEvent, WaitForSingleObject,
    };
    use windows_core::{PCWSTR, PWSTR};

    const PIPE_BUFFER_BYTES: u32 = 65_536;
    const ACCEPT_POLL_MS: u32 = 50;
    const MAX_DRAIN_WAIT: Duration = Duration::from_millis(500);

    struct OwnedWinHandle(HANDLE);

    // SAFETY: Win32 kernel handles (`HANDLE`) returned by `CreateNamedPipeW`, `CreateFileW`, and
    // `CreateEventW` are process-wide kernel object handles safe to transfer across threads.
    unsafe impl Send for OwnedWinHandle {}

    impl OwnedWinHandle {
        fn new(handle: HANDLE) -> Option<Self> {
            if handle.is_invalid() || handle == INVALID_HANDLE_VALUE {
                None
            } else {
                Some(Self(handle))
            }
        }

        fn raw(&self) -> HANDLE {
            self.0
        }
    }

    impl Drop for OwnedWinHandle {
        fn drop(&mut self) {
            // SAFETY: `self.0` is an exclusively owned valid Win32 handle.
            let _ = unsafe { CloseHandle(self.0) };
        }
    }

    struct OwnedLocalMem(*mut core::ffi::c_void);

    impl Drop for OwnedLocalMem {
        fn drop(&mut self) {
            if !self.0.is_null() {
                // SAFETY: `self.0` was allocated by a Win32 API that requires `LocalFree`.
                let _ = unsafe { LocalFree(Some(HLOCAL(self.0))) };
            }
        }
    }

    struct CurrentUserTokenInfo {
        buffer: Vec<u8>,
    }

    impl CurrentUserTokenInfo {
        fn query() -> Result<Self> {
            let mut raw_token = HANDLE::default();
            // SAFETY: `GetCurrentProcess()` returns the current process pseudo-handle and
            // `OpenProcessToken` opens a read-only `TOKEN_QUERY` handle into `raw_token`.
            unsafe { OpenProcessToken(GetCurrentProcess(), TOKEN_QUERY, &mut raw_token) }
                .context("OpenProcessToken(TOKEN_QUERY) failed")?;
            let token = OwnedWinHandle::new(raw_token)
                .context("OpenProcessToken returned invalid handle")?;

            let mut needed = 0u32;
            // SAFETY: First call with `None` buffer queries required byte length for `TokenUser`.
            let first = unsafe { GetTokenInformation(token.raw(), TokenUser, None, 0, &mut needed) };
            if let Err(err) = first
                && err.code() != ERROR_INSUFFICIENT_BUFFER.to_hresult()
            {
                return Err(err).context("GetTokenInformation(TokenUser) size query failed");
            }
            if needed < size_of::<TOKEN_USER>() as u32 {
                bail!("GetTokenInformation(TokenUser) returned invalid length {needed}");
            }

            let mut buffer = vec![0u8; needed as usize];
            // SAFETY: `buffer` has `needed` writable bytes for `TOKEN_USER` + backing SID bytes.
            unsafe {
                GetTokenInformation(
                    token.raw(),
                    TokenUser,
                    Some(buffer.as_mut_ptr().cast()),
                    needed,
                    &mut needed,
                )
            }
            .context("GetTokenInformation(TokenUser) failed")?;
            Ok(Self { buffer })
        }

        fn sid(&self) -> PSID {
            // SAFETY: `buffer` was populated by `GetTokenInformation(TokenUser)` and is at least
            // `size_of::<TOKEN_USER>()` bytes long.
            let token_user = unsafe { &*(self.buffer.as_ptr().cast::<TOKEN_USER>()) };
            token_user.User.Sid
        }

        fn sid_string(&self) -> Result<String> {
            let mut raw_str = PWSTR::null();
            // SAFETY: `self.sid()` is a valid SID owned by `self.buffer`; `ConvertSidToStringSidW`
            // allocates a UTF-16 string with `LocalAlloc` that we wrap in `OwnedLocalMem`.
            unsafe { ConvertSidToStringSidW(self.sid(), &mut raw_str) }
                .context("ConvertSidToStringSidW failed")?;
            let _guard = OwnedLocalMem(raw_str.0.cast());
            // SAFETY: `raw_str` is a valid NUL-terminated UTF-16 string from `ConvertSidToStringSidW`.
            unsafe { raw_str.to_string() }.context("failed to decode current user SID string")
        }
    }

    /// Builds a protected DACL granting `GENERIC_ALL` exclusively to the current user SID and `SYSTEM`.
    fn build_owner_only_pipe_sd() -> Result<OwnedLocalMem> {
        let user_sid = CurrentUserTokenInfo::query()?.sid_string()?;
        let sddl = format!("D:P(A;;GA;;;{user_sid})(A;;GA;;;SY)");
        let sddl_wide = encode_wide_nul(&sddl);
        let mut sd = PSECURITY_DESCRIPTOR::default();
        // SAFETY: `sddl_wide` is NUL-terminated UTF-16 SDDL; returned descriptor is `LocalAlloc`'d.
        unsafe {
            ConvertStringSecurityDescriptorToSecurityDescriptorW(
                PCWSTR(sddl_wide.as_ptr()),
                SDDL_REVISION_1,
                &mut sd,
                None,
            )
        }
        .context("ConvertStringSecurityDescriptorToSecurityDescriptorW failed for pipe DACL")?;
        Ok(OwnedLocalMem(sd.0))
    }

    fn verify_pipe_owned_by_current_user(handle: HANDLE) -> Result<()> {
        let current_user = CurrentUserTokenInfo::query()?;
        let mut owner_sid = PSID::default();
        let mut sd = PSECURITY_DESCRIPTOR::default();
        // SAFETY: `handle` is an open kernel object handle; `GetSecurityInfo` writes the owner
        // SID pointer referencing the `LocalAlloc`'d security descriptor `sd`.
        let status = unsafe {
            GetSecurityInfo(
                handle,
                SE_KERNEL_OBJECT,
                OWNER_SECURITY_INFORMATION,
                Some(&mut owner_sid),
                None,
                None,
                None,
                Some(&mut sd),
            )
        };
        let _sd_guard = OwnedLocalMem(sd.0);
        if status != ERROR_SUCCESS {
            bail!(
                "GetSecurityInfo failed while verifying daemon pipe owner (error={})",
                status.0
            );
        }
        if owner_sid.is_invalid() {
            bail!("daemon control pipe returned an invalid owner SID");
        }
        // SAFETY: Both `owner_sid` (backed by `_sd_guard`) and `current_user.sid()` are valid SIDs.
        let is_owner = unsafe { EqualSid(owner_sid, current_user.sid()) }.is_ok();
        if !is_owner {
            bail!(
                "refusing to connect to daemon control pipe owned by a different Windows user"
            );
        }
        Ok(())
    }

    struct ServerPipeHandle {
        handle: OwnedWinHandle,
        connected: bool,
    }

    impl ServerPipeHandle {
        fn raw(&self) -> HANDLE {
            self.handle.raw()
        }
    }

    impl Drop for ServerPipeHandle {
        fn drop(&mut self) {
            if self.connected {
                // SAFETY: `self.handle` is an open server-side named pipe handle.
                let _ = unsafe { DisconnectNamedPipe(self.handle.raw()) };
            }
        }
    }

    fn encode_wide_nul(s: &str) -> Vec<u16> {
        s.encode_utf16().chain(std::iter::once(0)).collect()
    }

    fn create_manual_reset_event() -> Result<OwnedWinHandle> {
        // SAFETY: `CreateEventW` with manual-reset=true, initial=false, unnamed creates a valid event.
        let handle = unsafe { CreateEventW(None, true, false, PCWSTR::null()) }
            .context("CreateEventW failed for named pipe overlapped I/O")?;
        OwnedWinHandle::new(handle)
            .context("CreateEventW returned invalid handle for named pipe I/O")
    }

    fn create_pipe_instance(
        pipe_wide: &[u16],
        first_instance: bool,
    ) -> Result<OwnedWinHandle> {
        let sd = build_owner_only_pipe_sd()?;
        let sa = SECURITY_ATTRIBUTES {
            nLength: size_of::<SECURITY_ATTRIBUTES>() as u32,
            lpSecurityDescriptor: sd.0,
            bInheritHandle: false.into(),
        };
        let mut open_mode = PIPE_ACCESS_DUPLEX | FILE_FLAG_OVERLAPPED;
        if first_instance {
            open_mode |= FILE_FLAG_FIRST_PIPE_INSTANCE;
        }
        let pipe_mode =
            PIPE_TYPE_BYTE | PIPE_READMODE_BYTE | PIPE_WAIT | PIPE_REJECT_REMOTE_CLIENTS;
        // SAFETY: `pipe_wide` is NUL-terminated UTF-16 and `sa` points to the valid owner-only
        // `SECURITY_DESCRIPTOR` kept alive by `sd` for the duration of `CreateNamedPipeW`.
        let raw = unsafe {
            CreateNamedPipeW(
                PCWSTR(pipe_wide.as_ptr()),
                open_mode,
                pipe_mode,
                PIPE_UNLIMITED_INSTANCES,
                PIPE_BUFFER_BYTES,
                PIPE_BUFFER_BYTES,
                IPC_IO_TIMEOUT.as_millis() as u32,
                Some(&sa),
            )
        };
        if raw == INVALID_HANDLE_VALUE {
            return Err(windows_core::Error::from_thread().into());
        }
        OwnedWinHandle::new(raw).ok_or_else(|| windows_core::Error::from_thread().into())
    }

    fn wait_overlapped_result(
        handle: HANDLE,
        overlapped: &mut OVERLAPPED,
        event: HANDLE,
        deadline: Instant,
    ) -> Result<u32> {
        let remaining = deadline.saturating_duration_since(Instant::now());
        if remaining.is_zero() {
            // SAFETY: Canceling pending I/O on a valid open handle before `overlapped` drops.
            let _ = unsafe { CancelIoEx(handle, Some(overlapped)) };
            let mut transferred = 0u32;
            // SAFETY: Wait until kernel releases `overlapped` reference before returning.
            let _ = unsafe { GetOverlappedResult(handle, overlapped, &mut transferred, true) };
            bail!("named pipe I/O timed out");
        }
        let wait_ms = remaining.as_millis().min(u128::from(u32::MAX - 1)) as u32;
        // SAFETY: `event` is a valid Win32 event handle.
        let wait = unsafe { WaitForSingleObject(event, wait_ms) };
        if wait != WAIT_OBJECT_0 {
            // SAFETY: Cancel pending overlapped I/O so kernel will not write to dropped stack memory.
            let _ = unsafe { CancelIoEx(handle, Some(overlapped)) };
            let mut transferred = 0u32;
            // SAFETY: Synchronize cancellation completion before stack `overlapped` is dropped.
            let _ = unsafe { GetOverlappedResult(handle, overlapped, &mut transferred, true) };
            if wait == WAIT_TIMEOUT {
                bail!("named pipe I/O timed out");
            }
            bail!("WaitForSingleObject failed on named pipe I/O (code={})", wait.0);
        }

        let mut transferred = 0u32;
        // SAFETY: `overlapped` is signaled complete and `transferred` is a valid stack slot.
        unsafe { GetOverlappedResult(handle, overlapped, &mut transferred, false) }
            .context("GetOverlappedResult failed on named pipe I/O")?;
        Ok(transferred)
    }

    fn read_pipe_line_bounded(handle: HANDLE, max_bytes: usize, deadline: Instant) -> Result<String> {
        let event = create_manual_reset_event()?;
        let mut line_bytes = Vec::with_capacity(256);
        let mut chunk = [0u8; 4096];

        loop {
            // SAFETY: Resetting our owned manual-reset event before each overlapped `ReadFile`.
            let _ = unsafe { ResetEvent(event.raw()) };
            let mut overlapped = OVERLAPPED {
                hEvent: event.raw(),
                ..Default::default()
            };
            let mut read_now = 0u32;
            // SAFETY: `handle` is an open overlapped pipe handle, `chunk` is writable, and
            // `overlapped` stays alive until synchronous completion or `wait_overlapped_result`.
            let res = unsafe {
                ReadFile(
                    handle,
                    Some(&mut chunk[..]),
                    Some(&mut read_now),
                    Some(&mut overlapped),
                )
            };
            let bytes_read = match res {
                Ok(()) => read_now as usize,
                Err(err) if err.code() == ERROR_IO_PENDING.to_hresult() => {
                    wait_overlapped_result(handle, &mut overlapped, event.raw(), deadline)? as usize
                }
                Err(err) if err.code() == ERROR_MORE_DATA.to_hresult() => read_now as usize,
                Err(err)
                    if err.code() == ERROR_BROKEN_PIPE.to_hresult()
                        || err.code() == ERROR_NO_DATA.to_hresult() =>
                {
                    break;
                }
                Err(err) => return Err(err).context("ReadFile failed on named pipe"),
            };

            if bytes_read == 0 {
                break;
            }

            let slice = &chunk[..bytes_read];
            if let Some(nl_pos) = slice.iter().position(|&b| b == b'\n') {
                let take = nl_pos + 1;
                if line_bytes.len() + take > max_bytes {
                    bail!("IPC message exceeded maximum allowed size ({max_bytes} bytes)");
                }
                line_bytes.extend_from_slice(&slice[..take]);
                break;
            }

            if line_bytes.len() + bytes_read >= max_bytes {
                bail!("IPC message exceeded maximum allowed size ({max_bytes} bytes)");
            }
            line_bytes.extend_from_slice(slice);
        }

        if line_bytes.is_empty() {
            bail!("empty IPC message");
        }
        String::from_utf8(line_bytes).context("IPC message was not valid UTF-8")
    }

    fn write_pipe_all_bounded(handle: HANDLE, data: &[u8], deadline: Instant) -> Result<()> {
        let event = create_manual_reset_event()?;
        let mut offset = 0usize;

        while offset < data.len() {
            // SAFETY: Resetting our owned manual-reset event before each overlapped `WriteFile`.
            let _ = unsafe { ResetEvent(event.raw()) };
            let mut overlapped = OVERLAPPED {
                hEvent: event.raw(),
                ..Default::default()
            };
            let mut written_now = 0u32;
            // SAFETY: `handle` is an open overlapped pipe handle and `data[offset..]` stays valid
            // until synchronous completion or `wait_overlapped_result` finishes.
            let res = unsafe {
                WriteFile(
                    handle,
                    Some(&data[offset..]),
                    Some(&mut written_now),
                    Some(&mut overlapped),
                )
            };
            let n = match res {
                Ok(()) => written_now as usize,
                Err(err) if err.code() == ERROR_IO_PENDING.to_hresult() => {
                    wait_overlapped_result(handle, &mut overlapped, event.raw(), deadline)? as usize
                }
                Err(err) => return Err(err).context("WriteFile failed on named pipe"),
            };
            if n == 0 {
                bail!("named pipe WriteFile wrote 0 bytes");
            }
            offset += n;
        }

        // Note: We intentionally do NOT call `FlushFileBuffers(handle)` because on Win32 Named
        // Pipes it ignores `FILE_FLAG_OVERLAPPED` and blocks indefinitely if a peer never reads.
        Ok(())
    }

    /// Bounded overlapped wait for the client to finish reading the response and close its handle,
    /// so `DisconnectNamedPipe` in `ServerPipeHandle::drop` does not discard in-flight response
    /// bytes while still guaranteeing we never block past `deadline`.
    fn wait_pipe_client_eof_bounded(handle: HANDLE, deadline: Instant) {
        let drain_deadline = deadline.min(Instant::now() + MAX_DRAIN_WAIT);
        if Instant::now() >= drain_deadline {
            return;
        }
        let Ok(event) = create_manual_reset_event() else {
            return;
        };
        let mut byte = [0u8; 1];
        let mut overlapped = OVERLAPPED {
            hEvent: event.raw(),
            ..Default::default()
        };
        let mut read_now = 0u32;
        // SAFETY: `handle` is an open overlapped pipe handle and `byte` / `overlapped` remain live
        // until synchronous completion or `wait_overlapped_result` cancels and synchronizes I/O.
        let res = unsafe {
            ReadFile(
                handle,
                Some(&mut byte[..]),
                Some(&mut read_now),
                Some(&mut overlapped),
            )
        };
        if let Err(err) = res
            && err.code() == ERROR_IO_PENDING.to_hresult()
        {
            let _ = wait_overlapped_result(handle, &mut overlapped, event.raw(), drain_deadline);
        }
    }

    fn write_pipe_response_best_effort(
        handle: HANDLE,
        response: &ControlResponse,
        deadline: Instant,
    ) {
        let mut bytes = match serde_json::to_vec(response) {
            Ok(b) if b.len() < MAX_IPC_MESSAGE_BYTES => b,
            Ok(_) => serde_json::to_vec(&ControlResponse::err(format!(
                "IPC response exceeded maximum allowed size ({MAX_IPC_MESSAGE_BYTES} bytes)"
            )))
            .unwrap_or_default(),
            Err(_) => return,
        };
        if bytes.is_empty() {
            return;
        }
        bytes.push(b'\n');
        if write_pipe_all_bounded(handle, &bytes, deadline).is_ok() {
            wait_pipe_client_eof_bounded(handle, deadline);
        }
    }

    fn serve_pipe_client_thread(
        pipe: ServerPipeHandle,
        req_tx: mpsc::SyncSender<PendingControlRequest>,
    ) {
        let deadline = Instant::now() + IPC_IO_TIMEOUT;
        let line = match read_pipe_line_bounded(pipe.raw(), MAX_IPC_MESSAGE_BYTES, deadline) {
            Ok(line) => line,
            Err(err) => {
                write_pipe_response_best_effort(
                    pipe.raw(),
                    &ControlResponse::err(format!("invalid IPC request: {err:#}")),
                    deadline,
                );
                return;
            }
        };

        let request: ControlRequest = match serde_json::from_str(line.trim()) {
            Ok(req) => req,
            Err(err) => {
                write_pipe_response_best_effort(
                    pipe.raw(),
                    &ControlResponse::err(format!("invalid IPC request JSON: {err}")),
                    deadline,
                );
                return;
            }
        };

        if Instant::now() >= deadline {
            return;
        }

        let (resp_tx, resp_rx) = mpsc::sync_channel(1);
        let cancelled = Arc::new(AtomicBool::new(false));
        let pending = PendingControlRequest {
            request,
            resp_tx,
            meta: super::ControlRequestMeta {
                deadline,
                cancelled: Arc::clone(&cancelled),
            },
        };

        if req_tx.try_send(pending).is_err() {
            write_pipe_response_best_effort(
                pipe.raw(),
                &ControlResponse::err("daemon IPC queue is busy; retry shortly"),
                deadline,
            );
            return;
        }

        let remaining = deadline.saturating_duration_since(Instant::now());
        match resp_rx.recv_timeout(remaining) {
            Ok(resp) => write_pipe_response_best_effort(pipe.raw(), &resp, deadline),
            Err(_) => cancelled.store(true, Ordering::Release),
        }
    }

    impl ControlServer {
        pub fn bind(data_dir: &Path) -> Result<Self> {
            fs::create_dir_all(data_dir)
                .with_context(|| format!("failed to create data dir {}", data_dir.display()))?;

            let pipe_name = control_pipe_name(data_dir);
            let pipe_wide = encode_wide_nul(&pipe_name);
            let initial_pipe = match create_pipe_instance(&pipe_wide, true) {
                Ok(h) => h,
                Err(err) => {
                    if let Some(win_err) = err.downcast_ref::<windows_core::Error>()
                        && win_err.code() == ERROR_ACCESS_DENIED.to_hresult()
                    {
                        bail!("another heard-recorder daemon is already listening on {pipe_name}");
                    }
                    return Err(err)
                        .with_context(|| format!("failed to create control named pipe {pipe_name}"));
                }
            };

            let (req_tx, req_rx) = mpsc::sync_channel::<PendingControlRequest>(IPC_QUEUE_CAPACITY);
            let shutdown = Arc::new(AtomicBool::new(false));
            let shutdown_bg = Arc::clone(&shutdown);
            let active_clients = Arc::new(AtomicUsize::new(0));

            let accept_handle = thread::Builder::new()
                .name("heard-ipc-accept".to_owned())
                .spawn(move || {
                    let Ok(connect_event) = create_manual_reset_event() else {
                        return;
                    };
                    let mut current_pipe = Some(initial_pipe);

                    while !shutdown_bg.load(Ordering::Acquire) {
                        let pipe = match current_pipe.take() {
                            Some(p) => p,
                            None => match create_pipe_instance(&pipe_wide, false) {
                                Ok(p) => p,
                                Err(err) => {
                                    eprintln!("ipc: warning: CreateNamedPipeW failed: {err:#}");
                                    thread::sleep(Duration::from_millis(ACCEPT_POLL_MS as u64));
                                    continue;
                                }
                            },
                        };

                        // SAFETY: `connect_event` is our owned manual-reset event; resetting
                        // before `ConnectNamedPipe` guarantees no stale signal from prior client.
                        let _ = unsafe { ResetEvent(connect_event.raw()) };
                        let mut overlapped = OVERLAPPED {
                            hEvent: connect_event.raw(),
                            ..Default::default()
                        };
                        // SAFETY: `pipe.raw()` is an open overlapped pipe handle and `overlapped`
                        // remains live until `ConnectNamedPipe` finishes or is canceled below.
                        let connected = match unsafe { ConnectNamedPipe(pipe.raw(), Some(&mut overlapped)) } {
                            Ok(()) => true,
                            Err(err) if err.code() == ERROR_PIPE_CONNECTED.to_hresult() => true,
                            Err(err) if err.code() == ERROR_IO_PENDING.to_hresult() => {
                                let mut got_client = false;
                                while !shutdown_bg.load(Ordering::Acquire) {
                                    // SAFETY: `connect_event.raw()` is a valid event handle.
                                    let wait = unsafe {
                                        WaitForSingleObject(connect_event.raw(), ACCEPT_POLL_MS)
                                    };
                                    if wait == WAIT_OBJECT_0 {
                                        let mut dummy = 0u32;
                                        // SAFETY: Overlapped connect event signaled complete.
                                        got_client = unsafe {
                                            GetOverlappedResult(
                                                pipe.raw(),
                                                &overlapped,
                                                &mut dummy,
                                                false,
                                            )
                                        }
                                        .is_ok();
                                        break;
                                    }
                                }
                                if !got_client {
                                    // SAFETY: Cancel pending connect before dropping `overlapped`.
                                    let _ = unsafe { CancelIoEx(pipe.raw(), Some(&overlapped)) };
                                    let mut dummy = 0u32;
                                    // SAFETY: Synchronize cancel completion before stack unwind.
                                    let _ = unsafe {
                                        GetOverlappedResult(pipe.raw(), &overlapped, &mut dummy, true)
                                    };
                                }
                                got_client
                            }
                            Err(err) => {
                                eprintln!("ipc: warning: ConnectNamedPipe error: {err}");
                                false
                            }
                        };

                        if !connected {
                            continue;
                        }

                        let server_pipe = ServerPipeHandle {
                            handle: pipe,
                            connected: true,
                        };
                        let prev = active_clients.fetch_add(1, Ordering::AcqRel);
                        if prev >= MAX_CONCURRENT_IPC_CLIENTS {
                            active_clients.fetch_sub(1, Ordering::AcqRel);
                            drop(server_pipe);
                            continue;
                        }

                        let guard = ActiveClientGuard {
                            counter: Arc::clone(&active_clients),
                        };
                        let tx = req_tx.clone();
                        let spawn_res = thread::Builder::new()
                            .name("heard-ipc-client".to_owned())
                            .spawn(move || {
                                let _guard = guard;
                                serve_pipe_client_thread(server_pipe, tx);
                            });
                        if let Err(err) = spawn_res {
                            eprintln!("ipc: warning: failed to spawn pipe client thread: {err}");
                        }
                    }
                })
                .context("failed to spawn Windows named pipe accept thread")?;

            Ok(Self {
                socket_path: PathBuf::from(pipe_name),
                req_rx,
                shutdown,
                accept_handle: Some(accept_handle),
            })
        }
    }

    impl Drop for ControlServer {
        fn drop(&mut self) {
            self.shutdown.store(true, Ordering::Release);
            if let Some(handle) = self.accept_handle.take() {
                let _ = handle.join();
            }
        }
    }

    pub fn try_send_control_request(
        data_dir: &Path,
        req: &ControlRequest,
    ) -> Result<Option<ControlResponse>> {
        let mut payload = serde_json::to_vec(req).context("failed to serialize IPC request")?;
        payload.push(b'\n');
        if payload.len() > MAX_IPC_MESSAGE_BYTES {
            bail!(
                "IPC request size ({} bytes) exceeds maximum allowed size ({MAX_IPC_MESSAGE_BYTES} bytes)",
                payload.len()
            );
        }

        let pipe_name = control_pipe_name(data_dir);
        let pipe_wide = encode_wide_nul(&pipe_name);
        let deadline = Instant::now() + IPC_IO_TIMEOUT;

        let handle = loop {
            // SAFETY: `pipe_wide` is NUL-terminated UTF-16. `SECURITY_SQOS_PRESENT | SECURITY_ANONYMOUS`
            // prevents a squatting server from impersonating the client's security token.
            match unsafe {
                CreateFileW(
                    PCWSTR(pipe_wide.as_ptr()),
                    GENERIC_READ.0 | GENERIC_WRITE.0,
                    FILE_SHARE_NONE,
                    None,
                    OPEN_EXISTING,
                    FILE_FLAG_OVERLAPPED | SECURITY_SQOS_PRESENT | SECURITY_ANONYMOUS,
                    None,
                )
            } {
                Ok(raw) => {
                    break OwnedWinHandle::new(raw)
                        .with_context(|| format!("CreateFileW returned invalid handle for {pipe_name}"))?;
                }
                Err(err) if err.code() == ERROR_FILE_NOT_FOUND.to_hresult() => {
                    return Ok(None);
                }
                Err(err) if err.code() == ERROR_PIPE_BUSY.to_hresult() => {
                    let remaining = deadline.saturating_duration_since(Instant::now());
                    if remaining.is_zero() {
                        bail!(
                            "timed out waiting for busy daemon control pipe {pipe_name}"
                        );
                    }
                    let wait_ms = remaining.as_millis().min(250) as u32;
                    // SAFETY: `pipe_wide` is NUL-terminated UTF-16.
                    let _ = unsafe { WaitNamedPipeW(PCWSTR(pipe_wide.as_ptr()), wait_ms) };
                }
                Err(err) => {
                    return Err(err).with_context(|| {
                        format!("failed to connect to daemon control pipe {pipe_name}")
                    });
                }
            }
        };

        verify_pipe_owned_by_current_user(handle.raw())?;

        write_pipe_all_bounded(handle.raw(), &payload, deadline)
            .context("failed to write IPC request to named pipe")?;
        let line = read_pipe_line_bounded(handle.raw(), MAX_IPC_MESSAGE_BYTES, deadline)
            .context("failed to read IPC response from named pipe")?;
        let resp: ControlResponse =
            serde_json::from_str(line.trim()).context("failed to parse daemon IPC response")?;
        Ok(Some(resp))
    }

    pub fn is_control_server_listening(data_dir: &Path) -> bool {
        let pipe_name = control_pipe_name(data_dir);
        let pipe_wide = encode_wide_nul(&pipe_name);
        // SAFETY: `pipe_wide` is a NUL-terminated UTF-16 pipe name; `WaitNamedPipeW` probes
        // existence without consuming a server pipe instance.
        if unsafe { WaitNamedPipeW(PCWSTR(pipe_wide.as_ptr()), 50) }.as_bool() {
            return true;
        }
        windows_core::Error::from_thread().code() == ERROR_SEM_TIMEOUT.to_hresult()
    }
}

#[cfg(windows)]
pub fn try_send_control_request(
    data_dir: &Path,
    req: &ControlRequest,
) -> Result<Option<ControlResponse>> {
    windows_pipe_ipc::try_send_control_request(data_dir, req)
}

#[cfg(not(any(unix, windows)))]
pub fn try_send_control_request(
    _data_dir: &Path,
    _req: &ControlRequest,
) -> Result<Option<ControlResponse>> {
    Ok(None)
}

pub fn send_control_request(data_dir: &Path, req: &ControlRequest) -> Result<ControlResponse> {
    let Some(resp) = try_send_control_request(data_dir, req)? else {
        bail!(
            "heard-recorder daemon is not running (no active control endpoint at {})",
            control_endpoint_display(data_dir)
        );
    };
    if !resp.ok {
        bail!(
            "{}",
            resp.error
                .unwrap_or_else(|| "daemon returned unspecified error".to_owned())
        );
    }
    Ok(resp)
}

#[derive(Debug, Parser)]
#[command(
    name = "heard-recorder",
    version,
    about = "Minimal dual-track desktop meeting audio recorder for heard"
)]
pub struct Cli {
    /// Output machine-readable JSON where supported.
    #[arg(long, global = true, default_value_t = false)]
    pub json: bool,

    /// Recorder state directory (staging/, outbox/, config.json, control.sock).
    #[arg(long, global = true)]
    pub data_dir: Option<PathBuf>,

    /// Target heard server base URL (e.g. http://127.0.0.1:8080).
    #[arg(long, global = true)]
    pub server_url: Option<String>,

    /// Bearer authentication token for heard server ingest API.
    #[arg(long, global = true)]
    pub auth_token: Option<String>,

    #[command(subcommand)]
    pub command: Commands,
}

#[derive(Debug, Subcommand)]
pub enum Commands {
    /// List default and available input/output audio devices.
    Devices,
    /// Inspect attributed CoreAudio processes, blacklist matches, and meeting detector scores (zero TCC).
    Detect {
        /// Continuously watch CoreAudio HAL process events until SIGINT/SIGTERM.
        #[arg(long, default_value_t = false)]
        watch: bool,
        /// HAL callback storm debounce window in milliseconds (clamped to 50..=300 ms).
        #[arg(long, default_value_t = crate::detect::DEFAULT_HAL_DEBOUNCE.as_millis() as u64)]
        debounce_ms: u64,
        /// Additional bundle IDs to exclude via entertainment blacklist (repeatable).
        #[arg(long = "exclude-app")]
        exclude_apps: Vec<String>,
        /// Disable the built-in entertainment app blacklist.
        #[arg(long, default_value_t = false)]
        no_default_blacklist: bool,
        /// Seconds of silence after meeting audio stops before emitting MeetingEnded.
        #[arg(long, default_value_t = DEFAULT_END_GRACE_PERIOD.as_secs_f64())]
        end_grace_secs: f64,
    },
    /// Record dual-track stereo audio (single-file debug WAV via -o/--output or crash-safe 60s chunks sealed as Ogg Opus into outbox).
    Record {
        /// Single-file debug WAV output path (omit to record crash-safe 60s chunks sealed as Ogg Opus into <data_dir>/outbox).
        #[arg(short, long, conflicts_with_all = ["chunk_secs", "outbox_dir"])]
        output: Option<PathBuf>,
        /// Optional recording duration in seconds (omit to record until SIGINT/SIGTERM or meeting end).
        #[arg(short, long)]
        duration: Option<f64>,
        /// Target output sample rate in Hz.
        #[arg(long, default_value_t = 48_000)]
        sample_rate: u32,
        /// Enable or disable CoreAudio kAudioSubTapDriftCompensationKey (default: false).
        #[arg(long, default_value_t = false, action = ArgAction::Set)]
        drift_compensation: bool,
        /// Seconds without Tap callbacks before triggering Watchdog debounce.
        #[arg(long, default_value_t = crate::capture::watchdog::DEFAULT_STALL_TIMEOUT.as_secs_f64())]
        stall_timeout_secs: f64,
        /// Seconds of all-zero Tap audio while mic is active before triggering Watchdog debounce.
        #[arg(long, default_value_t = crate::capture::watchdog::DEFAULT_ZERO_TIMEOUT.as_secs_f64())]
        zero_timeout_secs: f64,
        /// Watchdog debounce window in seconds before tearing down and rebuilding Tap.
        #[arg(long, default_value_t = crate::capture::watchdog::DEFAULT_DEBOUNCE_DURATION.as_secs_f64())]
        debounce_secs: f64,
        /// Additional bundle IDs to exclude from system capture (repeatable).
        #[arg(long = "exclude-app")]
        exclude_apps: Vec<String>,
        /// Disable the built-in entertainment app blacklist.
        #[arg(long, default_value_t = false)]
        no_default_blacklist: bool,
        /// Start in StandbyPreRoll mode, flushing in-memory pre-roll to disk only when a meeting is detected.
        #[arg(long, default_value_t = false)]
        auto_detect: bool,
        /// In-memory pre-roll ring duration in seconds for --auto-detect (capped at 4 MB).
        #[arg(long, default_value_t = DEFAULT_PREROLL_SECS)]
        preroll_secs: u32,
        /// Seconds of silence after meeting audio stops before ending --auto-detect recording.
        #[arg(long, default_value_t = DEFAULT_END_GRACE_PERIOD.as_secs_f64())]
        end_grace_secs: f64,
        /// Chunk rotation duration in seconds for crash-safe staging -> outbox mode.
        #[arg(long)]
        chunk_secs: Option<u32>,
        /// Override data directory for staging/outbox (alias for --data-dir).
        #[arg(long)]
        outbox_dir: Option<PathBuf>,
        /// Optional meeting title hint written to meta.json.
        #[arg(long)]
        title_hint: Option<String>,
        /// Optional tags written to meta.json (repeatable).
        #[arg(long = "tag")]
        tags: Vec<String>,
        /// Retain uploaded sessions under <data_dir>/uploaded instead of deleting after upload.
        #[arg(long, default_value_t = false)]
        retain_uploaded: bool,
    },
    /// Query recorder status from running daemon or offline outbox state on disk.
    Status,
    /// Trigger manual recording on the running daemon.
    Start {
        /// Optional meeting title hint for this recording session.
        #[arg(long)]
        title_hint: Option<String>,
        /// Optional tags for this recording session (repeatable).
        #[arg(long = "tag")]
        tags: Vec<String>,
    },
    /// Stop active recording on the running daemon, seal to outbox, and trigger upload.
    Stop,
    /// View or modify persisted entertainment-app exclusion blacklist.
    Blacklist {
        #[command(subcommand)]
        action: BlacklistAction,
    },
    /// View or modify persisted meeting auto-detection whitelist.
    Whitelist {
        #[command(subcommand)]
        action: WhitelistAction,
    },
    /// View or modify persisted (or live daemon) recorder configuration.
    Config {
        #[command(subcommand)]
        action: ConfigAction,
    },
    /// Inspect or manually flush pending outbox recordings to the heard server.
    Outbox {
        #[command(subcommand)]
        action: OutboxAction,
    },
    /// Run background recorder controller serving control.sock, auto-detect, chunk staging, and outbox uploads.
    Daemon {
        /// Chunk rotation duration in seconds (falls back to persisted config, default: 60).
        #[arg(long)]
        chunk_secs: Option<u32>,
        /// Target output sample rate in Hz.
        #[arg(long, default_value_t = 48_000)]
        sample_rate: u32,
        /// Enable or disable CoreAudio kAudioSubTapDriftCompensationKey (default: false).
        #[arg(long, default_value_t = false, action = ArgAction::Set)]
        drift_compensation: bool,
        /// Seconds without Tap callbacks before triggering Watchdog debounce.
        #[arg(long, default_value_t = crate::capture::watchdog::DEFAULT_STALL_TIMEOUT.as_secs_f64())]
        stall_timeout_secs: f64,
        /// Seconds of all-zero Tap audio while mic is active before triggering Watchdog debounce.
        #[arg(long, default_value_t = crate::capture::watchdog::DEFAULT_ZERO_TIMEOUT.as_secs_f64())]
        zero_timeout_secs: f64,
        /// Watchdog debounce window in seconds before tearing down and rebuilding Tap.
        #[arg(long, default_value_t = crate::capture::watchdog::DEFAULT_DEBOUNCE_DURATION.as_secs_f64())]
        debounce_secs: f64,
        /// Additional bundle IDs to exclude from system capture (repeatable).
        #[arg(long = "exclude-app")]
        exclude_apps: Vec<String>,
        /// Disable the built-in entertainment app blacklist.
        #[arg(long, default_value_t = false)]
        no_default_blacklist: bool,
        /// Automatically detect meetings and record with pre-roll (falls back to persisted config).
        #[arg(long, num_args = 0..=1, default_missing_value = "true")]
        auto_detect: Option<bool>,
        /// In-memory pre-roll ring duration in seconds when auto-detect is enabled (0..=60).
        #[arg(long)]
        preroll_secs: Option<u32>,
        /// Seconds of silence after meeting audio stops before sealing an auto-detected recording.
        #[arg(long)]
        end_grace_secs: Option<f64>,
        /// Retain uploaded sessions under <data_dir>/uploaded instead of deleting after upload.
        #[arg(long, num_args = 0..=1, default_missing_value = "true")]
        retain_uploaded: Option<bool>,
    },
}

#[derive(Debug, Subcommand)]
pub enum ConfigAction {
    /// Print current persisted (or live daemon) recorder configuration (auth token redacted).
    Get,
    /// Update recorder configuration (persists to config.json and hot-reloads running daemon).
    Set {
        /// Clear configured server_url.
        #[arg(long, default_value_t = false)]
        clear_server_url: bool,
        /// Clear configured auth_token.
        #[arg(long, default_value_t = false)]
        clear_auth_token: bool,
        /// Retain uploaded sessions under <data_dir>/uploaded instead of deleting after upload.
        #[arg(long)]
        retain_uploaded: Option<bool>,
        /// Enable or disable automatic meeting detection.
        #[arg(long)]
        auto_detect: Option<bool>,
        /// In-memory pre-roll duration in seconds (0..=60).
        #[arg(long)]
        preroll_secs: Option<u32>,
        /// Seconds of silence after meeting audio stops before sealing recording (> 0).
        #[arg(long)]
        end_grace_secs: Option<f64>,
        /// Chunk rotation duration in seconds (>= 1).
        #[arg(long)]
        chunk_secs: Option<u32>,
        /// Enable or disable built-in meeting app auto-detection rules.
        #[arg(long)]
        use_builtin_meeting_apps: Option<bool>,
        /// Hold duration in seconds before a custom whitelisted app triggers auto-recording (0..=60).
        #[arg(long)]
        whitelist_hold_secs: Option<u64>,
        /// Optional zero-OAuth capture of active meeting window title as title_hint.
        #[arg(long)]
        capture_meeting_window_title: Option<bool>,
    },
}

#[derive(Debug, Subcommand)]
pub enum BlacklistAction {
    /// Print current persisted (or live daemon) blacklist configuration.
    Get,
    /// Replace custom excluded bundle IDs with the provided list.
    Set {
        /// Bundle IDs to exclude (pass none to clear custom list).
        apps: Vec<String>,
        /// Disable built-in default entertainment blacklist.
        #[arg(long, default_value_t = false)]
        no_default_blacklist: bool,
        /// Re-enable built-in default entertainment blacklist.
        #[arg(long, default_value_t = false)]
        use_default_blacklist: bool,
    },
    /// Add one or more bundle IDs to the custom exclusion blacklist.
    Add {
        /// Bundle IDs to add.
        #[arg(required = true)]
        apps: Vec<String>,
    },
    /// Remove one or more bundle IDs from the custom exclusion blacklist.
    Remove {
        /// Bundle IDs to remove.
        #[arg(required = true)]
        apps: Vec<String>,
    },
    /// Disable one or more built-in entertainment blacklist entries individually.
    DisableBuiltin {
        /// Built-in identifiers to disable (e.g. com.spotify.client).
        #[arg(required = true)]
        apps: Vec<String>,
    },
    /// Re-enable one or more previously disabled built-in blacklist entries.
    EnableBuiltin {
        /// Built-in identifiers to re-enable.
        #[arg(required = true)]
        apps: Vec<String>,
    },
}

#[derive(Debug, Subcommand)]
pub enum WhitelistAction {
    /// Print current persisted (or live daemon) meeting auto-detection whitelist.
    Get,
    /// Replace custom meeting whitelist identifiers with the provided list.
    Set {
        /// Bundle IDs or executable names to treat as meeting apps (pass none to clear custom list).
        apps: Vec<String>,
        /// Disable built-in meeting app auto-detection rules.
        #[arg(long, default_value_t = false)]
        no_builtin_meeting_apps: bool,
        /// Re-enable built-in meeting app auto-detection rules.
        #[arg(long, default_value_t = false)]
        use_builtin_meeting_apps: bool,
        /// Optional trigger hold duration in seconds for custom whitelisted apps (0..=60).
        #[arg(long)]
        hold_secs: Option<u64>,
    },
    /// Add one or more bundle IDs or executable names to the custom meeting whitelist.
    Add {
        /// Identifiers to add.
        #[arg(required = true)]
        apps: Vec<String>,
    },
    /// Remove one or more identifiers from the custom meeting whitelist.
    Remove {
        /// Identifiers to remove.
        #[arg(required = true)]
        apps: Vec<String>,
    },
    /// Disable one or more built-in meeting app families individually (e.g. discord, wechat, browser).
    DisableBuiltin {
        /// Built-in family keys to disable.
        #[arg(required = true)]
        apps: Vec<String>,
    },
    /// Re-enable one or more previously disabled built-in meeting app families.
    EnableBuiltin {
        /// Built-in family keys to re-enable.
        #[arg(required = true)]
        apps: Vec<String>,
    },
}

#[derive(Debug, Subcommand)]
pub enum OutboxAction {
    /// List queued and permanently failed sessions in the outbox.
    List,
    /// Recover any unsealed crashed staging sessions and upload pending outbox entries.
    Flush {
        /// Retain uploaded sessions under <data_dir>/uploaded instead of deleting them.
        #[arg(long, default_value_t = false)]
        retain_uploaded: bool,
        /// Respect next_retry_at backoff timestamps instead of retrying immediately.
        #[arg(long, default_value_t = false)]
        respect_backoff: bool,
    },
    /// Reset FailedPermanent outbox entries back to Pending and trigger upload retry.
    RetryFailed {
        /// Retain uploaded sessions under <data_dir>/uploaded instead of deleting them.
        #[arg(long, default_value_t = false)]
        retain_uploaded: bool,
        /// Only reset FailedPermanent entries to Pending without immediately flushing.
        #[arg(long, default_value_t = false)]
        no_flush: bool,
    },
}

#[derive(Clone)]
pub struct ResolvedRuntimeArgs {
    pub data_dir: PathBuf,
    pub server_url: Option<String>,
    pub auth_token: Option<String>,
    pub server_url_from_startup: bool,
    pub auth_token_from_startup: bool,
    pub persisted_config: RecorderConfig,
    pub json: bool,
}

impl fmt::Debug for ResolvedRuntimeArgs {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("ResolvedRuntimeArgs")
            .field("data_dir", &self.data_dir)
            .field("server_url", &self.server_url)
            .field("auth_token", &self.auth_token.as_ref().map(|_| "[REDACTED]"))
            .field("persisted_config", &self.persisted_config)
            .field("json", &self.json)
            .finish()
    }
}

pub(crate) fn normalized_server_url_key(raw: &str) -> String {
    let trimmed = raw.trim().trim_end_matches('/');
    if let Some((scheme, rest)) = trimmed.split_once("://") {
        let (authority, path) = match rest.find('/') {
            Some(idx) => (&rest[..idx], &rest[idx..]),
            None => (rest, ""),
        };
        format!(
            "{}://{}{}",
            scheme.to_ascii_lowercase(),
            authority.to_ascii_lowercase(),
            path
        )
    } else {
        trimmed.to_owned()
    }
}

impl ResolvedRuntimeArgs {
    pub fn from_cli(
        data_dir: Option<PathBuf>,
        server_url: Option<String>,
        auth_token: Option<String>,
        json: bool,
    ) -> Result<Self> {
        Self::from_cli_with_env(data_dir, server_url, auth_token, json, |k| {
            std::env::var(k).ok()
        })
    }

    pub fn from_cli_with_env<F>(
        data_dir: Option<PathBuf>,
        server_url: Option<String>,
        auth_token: Option<String>,
        json: bool,
        env_lookup: F,
    ) -> Result<Self>
    where
        F: Fn(&str) -> Option<String>,
    {
        let data_dir = data_dir.unwrap_or_else(default_data_dir);
        let persisted = RecorderConfig::load(&data_dir)?;

        let explicit_server_url = server_url
            .or_else(|| env_lookup("HEARD_SERVER_URL"))
            .map(|s| s.trim().to_owned())
            .filter(|s| !s.is_empty());
        let explicit_auth_token = auth_token
            .or_else(|| env_lookup("HEARD_AUTH_TOKEN"))
            .map(|s| s.trim().to_owned())
            .filter(|s| !s.is_empty());

        let persisted_server_url = persisted
            .server_url
            .clone()
            .map(|s| s.trim().to_owned())
            .filter(|s| !s.is_empty());
        let persisted_auth_token = persisted
            .auth_token
            .clone()
            .map(|s| s.trim().to_owned())
            .filter(|s| !s.is_empty());

        let server_url_from_startup = explicit_server_url.is_some();
        let auth_token_from_startup = explicit_auth_token.is_some();
        let resolved_server_url = explicit_server_url
            .clone()
            .or_else(|| persisted_server_url.clone());

        let resolved_auth_token = match (explicit_auth_token, persisted_auth_token) {
            (Some(tok), _) => Some(tok),
            (None, None) => None,
            (None, Some(pers_tok)) => match (&explicit_server_url, &persisted_server_url) {
                (None, _) => Some(pers_tok),
                (Some(exp_url), Some(pers_url))
                    if normalized_server_url_key(exp_url)
                        == normalized_server_url_key(pers_url) =>
                {
                    Some(pers_tok)
                }
                (Some(exp_url), other_pers_url) => {
                    bail!(
                        "refusing to reuse persisted auth_token bound to {:?} for overridden server_url {:?}; pass --auth-token or HEARD_AUTH_TOKEN explicitly",
                        other_pers_url,
                        exp_url
                    );
                }
            },
        };

        Ok(Self {
            data_dir,
            server_url: resolved_server_url,
            auth_token: resolved_auth_token,
            server_url_from_startup,
            auth_token_from_startup,
            persisted_config: persisted,
            json,
        })
    }
}

pub fn cmd_status(runtime: &ResolvedRuntimeArgs) -> Result<()> {
    let status = resolve_status(runtime)?;
    if runtime.json {
        println!("{}", serde_json::to_string_pretty(&status)?);
    } else {
        println!("state: {}", status.state);
        println!(
            "active_meeting_app: {}",
            status.active_meeting_app.as_deref().unwrap_or("-")
        );
        println!(
            "recording_duration_sec: {:.2}",
            status.recording_duration_sec
        );
        println!("outbox_pending: {}", status.outbox_pending);
        println!("outbox_failed: {}", status.outbox_failed);
        println!("server_configured: {}", status.server_configured);
        if let Some(ref up) = status.active_upload {
            println!(
                "active_upload: {} ({}/{} bytes, {}%)",
                up.file_name, up.bytes_sent, up.total_bytes, up.percent
            );
        }
        if let Some(ref err) = status.outbox_last_error {
            println!("outbox_last_error: {err}");
        }
        if let Some(ref sid) = status.last_uploaded_session_id {
            println!("last_uploaded_session_id: {sid}");
        }
        if let Some(ref jid) = status.last_uploaded_job_id {
            println!("last_uploaded_job_id: {jid}");
        }
    }
    Ok(())
}

pub fn resolve_status(runtime: &ResolvedRuntimeArgs) -> Result<RecorderStatus> {
    if let Some(resp) = try_send_control_request(&runtime.data_dir, &ControlRequest::Status)? {
        if !resp.ok {
            bail!(
                "{}",
                resp.error
                    .unwrap_or_else(|| "daemon status request failed".to_owned())
            );
        }
        if let Some(status) = resp.status {
            return Ok(status);
        }
    }

    let outbox = Outbox::new(runtime.data_dir.clone());
    let summary = outbox.summary()?;
    let latest_upload = RecentUploadsStore::new(&runtime.data_dir)
        .load()
        .into_iter()
        .next();
    Ok(RecorderStatus {
        state: "stopped".to_owned(),
        active_meeting_app: None,
        recording_duration_sec: 0.0,
        outbox_pending: summary.pending,
        outbox_failed: summary.failed_permanent,
        server_configured: runtime.server_url.is_some(),
        active_upload: None,
        outbox_last_error: summary.last_error,
        last_uploaded_session_id: latest_upload.as_ref().map(|r| r.session_id.clone()),
        last_uploaded_job_id: latest_upload.map(|r| r.job_id),
    })
}

pub fn cmd_start(
    runtime: &ResolvedRuntimeArgs,
    title_hint: Option<String>,
    tags: Vec<String>,
) -> Result<()> {
    let resp = send_control_request(
        &runtime.data_dir,
        &ControlRequest::Start { title_hint, tags },
    )?;
    if runtime.json {
        println!("{}", serde_json::to_string_pretty(&resp)?);
    } else {
        println!(
            "started: {}",
            resp.message.as_deref().unwrap_or("recording started")
        );
        if let Some(ref sid) = resp.session_client_id {
            println!("session_client_id: {sid}");
        }
    }
    Ok(())
}

pub fn cmd_stop(runtime: &ResolvedRuntimeArgs) -> Result<()> {
    let resp = send_control_request(&runtime.data_dir, &ControlRequest::Stop)?;
    if runtime.json {
        println!("{}", serde_json::to_string_pretty(&resp)?);
    } else {
        println!(
            "stopped: {}",
            resp.message.as_deref().unwrap_or("recording stopped")
        );
        if let Some(ref sid) = resp.session_client_id {
            println!("session_client_id: {sid}");
        }
    }
    Ok(())
}

fn is_control_server_listening(data_dir: &Path) -> bool {
    #[cfg(unix)]
    {
        let socket_path = control_socket_path(data_dir);
        socket_path.exists() && UnixStream::connect(&socket_path).is_ok()
    }
    #[cfg(windows)]
    {
        windows_pipe_ipc::is_control_server_listening(data_dir)
    }
    #[cfg(not(any(unix, windows)))]
    {
        let _ = data_dir;
        false
    }
}

pub fn validate_config_ipc_bounds(snapshot: &ConfigSnapshot) -> Result<()> {
    let snapshot_resp = ControlResponse {
        ok: true,
        error: None,
        status: None,
        blacklist: None,
        whitelist: None,
        config: Some(snapshot.clone()),
        session_client_id: None,
        message: Some("config updated".to_owned()),
        warnings: Vec::new(),
    };
    let resp_bytes = serde_json::to_vec(&snapshot_resp)
        .context("failed to serialize config snapshot size check")?;
    if resp_bytes.len() >= MAX_IPC_CONFIG_RESPONSE_BYTES {
        bail!(
            "config IPC response size ({} bytes) exceeds maximum allowed size ({MAX_IPC_CONFIG_RESPONSE_BYTES} bytes); configuration unchanged",
            resp_bytes.len() + 1
        );
    }
    Ok(())
}

pub fn validate_combined_config_ipc_bounds(
    cfg: &RecorderConfig,
    extra_exclude_apps: &[String],
    no_default_blacklist: bool,
) -> Result<()> {
    validate_config_ipc_bounds(
        &cfg.snapshot_with_blacklist_overrides(extra_exclude_apps, no_default_blacklist),
    )?;
    validate_blacklist_snapshot_ipc_bounds(
        &cfg.blacklist_snapshot_with_overrides(extra_exclude_apps, no_default_blacklist),
    )?;
    validate_whitelist_snapshot_ipc_bounds(&cfg.whitelist_snapshot())?;
    Ok(())
}

pub fn validate_blacklist_snapshot_ipc_bounds(snapshot: &BlacklistSnapshot) -> Result<()> {
    let snapshot_resp = ControlResponse {
        ok: true,
        error: None,
        status: None,
        blacklist: Some(snapshot.clone()),
        whitelist: None,
        config: None,
        session_client_id: None,
        message: Some("blacklist updated".to_owned()),
        warnings: Vec::new(),
    };
    let resp_bytes = serde_json::to_vec(&snapshot_resp)
        .context("failed to serialize blacklist snapshot size check")?;
    if resp_bytes.len() >= MAX_IPC_MESSAGE_BYTES {
        bail!(
            "blacklist IPC response size ({} bytes) exceeds maximum allowed size ({MAX_IPC_MESSAGE_BYTES} bytes); configuration unchanged",
            resp_bytes.len() + 1
        );
    }
    Ok(())
}

pub fn validate_whitelist_snapshot_ipc_bounds(snapshot: &WhitelistSnapshot) -> Result<()> {
    let snapshot_resp = ControlResponse {
        ok: true,
        error: None,
        status: None,
        blacklist: None,
        whitelist: Some(snapshot.clone()),
        config: None,
        session_client_id: None,
        message: Some("whitelist updated".to_owned()),
        warnings: Vec::new(),
    };
    let resp_bytes = serde_json::to_vec(&snapshot_resp)
        .context("failed to serialize whitelist snapshot size check")?;
    if resp_bytes.len() >= MAX_IPC_MESSAGE_BYTES {
        bail!(
            "whitelist IPC response size ({} bytes) exceeds maximum allowed size ({MAX_IPC_MESSAGE_BYTES} bytes); configuration unchanged",
            resp_bytes.len() + 1
        );
    }
    Ok(())
}

fn validate_ipc_request_bounds(req: &ControlRequest, label: &str) -> Result<()> {
    let req_bytes = serde_json::to_vec(req)
        .with_context(|| format!("failed to serialize {label} IPC request"))?;
    if req_bytes.len() >= MAX_IPC_MESSAGE_BYTES {
        bail!(
            "{label} IPC request size ({} bytes) exceeds maximum allowed size ({MAX_IPC_MESSAGE_BYTES} bytes); configuration unchanged",
            req_bytes.len() + 1
        );
    }
    Ok(())
}

fn apply_blacklist_request_locked<F>(
    data_dir: &Path,
    req: ControlRequest,
    mut apply_offline: F,
) -> Result<BlacklistSnapshot>
where
    F: FnMut(&mut RecorderConfig) -> Result<()>,
{
    validate_ipc_request_bounds(&req, "blacklist")?;
    for _ in 0..OFFLINE_IPC_RETRY_ATTEMPTS {
        if let Some(resp) = try_send_control_request(data_dir, &req)? {
            if !resp.ok {
                bail!(
                    "{}",
                    resp.error
                        .unwrap_or_else(|| "daemon blacklist update failed".to_owned())
                );
            }
            if let Some(snapshot) = resp.blacklist {
                return Ok(snapshot);
            }
        }

        let lock = ConfigDirLock::acquire(data_dir)?;
        if is_control_server_listening(data_dir) {
            drop(lock);
            continue;
        }
        let mut latest = RecorderConfig::load(data_dir)?;
        apply_offline(&mut latest)?;
        latest.normalize();
        latest.validate()?;
        validate_combined_config_ipc_bounds(&latest, &[], false)?;
        latest.save(data_dir)?;
        return Ok(latest.blacklist_snapshot());
    }
    bail!("failed to update blacklist: daemon state changed concurrently; retry")
}

pub fn apply_blacklist_action(
    data_dir: &Path,
    action: BlacklistAction,
) -> Result<BlacklistSnapshot> {
    match action {
        BlacklistAction::Get => {
            if let Some(resp) = try_send_control_request(data_dir, &ControlRequest::BlacklistGet)? {
                if !resp.ok {
                    bail!(
                        "{}",
                        resp.error
                            .unwrap_or_else(|| "daemon blacklist get failed".to_owned())
                    );
                }
                if let Some(snapshot) = resp.blacklist {
                    return Ok(snapshot);
                }
            }
            let cfg = RecorderConfig::load(data_dir)?;
            Ok(cfg.blacklist_snapshot())
        }
        BlacklistAction::Set {
            apps,
            no_default_blacklist,
            use_default_blacklist,
        } => {
            if no_default_blacklist && use_default_blacklist {
                bail!("cannot pass both --no-default-blacklist and --use-default-blacklist");
            }
            let normalized_apps = normalize_identifier_list(&apps);
            for app in &normalized_apps {
                if app.len() > MAX_BLACKLIST_ENTRY_BYTES {
                    bail!(
                        "custom_blacklist entry exceeds maximum length of {MAX_BLACKLIST_ENTRY_BYTES} bytes"
                    );
                }
            }
            let use_defaults_opt = if no_default_blacklist {
                Some(false)
            } else if use_default_blacklist {
                Some(true)
            } else {
                None
            };
            let req = ControlRequest::BlacklistSet {
                apps: normalized_apps.clone(),
                use_default_blacklist: use_defaults_opt,
                disabled_builtin_apps: None,
            };
            apply_blacklist_request_locked(data_dir, req, |cfg| {
                cfg.custom_blacklist = normalized_apps.clone();
                if let Some(use_def) = use_defaults_opt {
                    cfg.use_default_blacklist = use_def;
                }
                Ok(())
            })
        }
        BlacklistAction::Add { apps } => {
            let normalized_apps = normalize_identifier_list(&apps);
            for app in &normalized_apps {
                if app.len() > MAX_BLACKLIST_ENTRY_BYTES {
                    bail!(
                        "custom_blacklist entry exceeds maximum length of {MAX_BLACKLIST_ENTRY_BYTES} bytes"
                    );
                }
            }
            let delta = BlacklistDelta {
                added_apps: normalized_apps,
                ..BlacklistDelta::default()
            };
            apply_blacklist_request_locked(
                data_dir,
                ControlRequest::BlacklistPatch(delta.clone()),
                |cfg| cfg.apply_blacklist_delta(&delta),
            )
        }
        BlacklistAction::Remove { apps } => {
            let delta = BlacklistDelta {
                removed_apps: normalize_identifier_list(&apps),
                ..BlacklistDelta::default()
            };
            apply_blacklist_request_locked(
                data_dir,
                ControlRequest::BlacklistPatch(delta.clone()),
                |cfg| cfg.apply_blacklist_delta(&delta),
            )
        }
        BlacklistAction::DisableBuiltin { apps } => {
            let validated = validate_builtin_blacklist_keys(&apps)?;
            let delta = BlacklistDelta {
                disabled_builtin_added: validated,
                ..BlacklistDelta::default()
            };
            apply_blacklist_request_locked(
                data_dir,
                ControlRequest::BlacklistPatch(delta.clone()),
                |cfg| cfg.apply_blacklist_delta(&delta),
            )
        }
        BlacklistAction::EnableBuiltin { apps } => {
            let validated = validate_builtin_blacklist_keys(&apps)?;
            let delta = BlacklistDelta {
                disabled_builtin_removed: validated,
                ..BlacklistDelta::default()
            };
            apply_blacklist_request_locked(
                data_dir,
                ControlRequest::BlacklistPatch(delta.clone()),
                |cfg| cfg.apply_blacklist_delta(&delta),
            )
        }
    }
}

pub fn cmd_blacklist(runtime: &ResolvedRuntimeArgs, action: BlacklistAction) -> Result<()> {
    let snapshot = apply_blacklist_action(&runtime.data_dir, action)?;
    if runtime.json {
        println!("{}", serde_json::to_string_pretty(&snapshot)?);
    } else {
        println!("use_default_blacklist: {}", snapshot.use_default_blacklist);
        if !snapshot.disabled_builtin_apps.is_empty() {
            println!(
                "disabled_builtin_apps ({}):",
                snapshot.disabled_builtin_apps.len()
            );
            for app in &snapshot.disabled_builtin_apps {
                println!("  - {app}");
            }
        }
        println!("custom_apps ({}):", snapshot.custom_apps.len());
        for app in &snapshot.custom_apps {
            println!("  - {app}");
        }
        println!("effective_apps ({}):", snapshot.effective_apps.len());
        for app in &snapshot.effective_apps {
            println!("  - {app}");
        }
    }
    Ok(())
}

fn apply_whitelist_request_locked<F>(
    data_dir: &Path,
    req: ControlRequest,
    mut apply_offline: F,
) -> Result<WhitelistSnapshot>
where
    F: FnMut(&mut RecorderConfig) -> Result<()>,
{
    validate_ipc_request_bounds(&req, "whitelist")?;
    for _ in 0..OFFLINE_IPC_RETRY_ATTEMPTS {
        if let Some(resp) = try_send_control_request(data_dir, &req)? {
            if !resp.ok {
                bail!(
                    "{}",
                    resp.error
                        .unwrap_or_else(|| "daemon whitelist update failed".to_owned())
                );
            }
            if let Some(snapshot) = resp.whitelist {
                return Ok(snapshot);
            }
        }

        let lock = ConfigDirLock::acquire(data_dir)?;
        if is_control_server_listening(data_dir) {
            drop(lock);
            continue;
        }
        let mut latest = RecorderConfig::load(data_dir)?;
        apply_offline(&mut latest)?;
        latest.normalize();
        latest.validate()?;
        validate_combined_config_ipc_bounds(&latest, &[], false)?;
        latest.save(data_dir)?;
        return Ok(latest.whitelist_snapshot());
    }
    bail!("failed to update whitelist: daemon state changed concurrently; retry")
}

pub fn apply_whitelist_action(
    data_dir: &Path,
    action: WhitelistAction,
) -> Result<WhitelistSnapshot> {
    match action {
        WhitelistAction::Get => {
            if let Some(resp) = try_send_control_request(data_dir, &ControlRequest::WhitelistGet)? {
                if !resp.ok {
                    bail!(
                        "{}",
                        resp.error
                            .unwrap_or_else(|| "daemon whitelist get failed".to_owned())
                    );
                }
                if let Some(snapshot) = resp.whitelist {
                    return Ok(snapshot);
                }
            }
            let cfg = RecorderConfig::load(data_dir)?;
            Ok(cfg.whitelist_snapshot())
        }
        WhitelistAction::Set {
            apps,
            no_builtin_meeting_apps,
            use_builtin_meeting_apps,
            hold_secs,
        } => {
            if no_builtin_meeting_apps && use_builtin_meeting_apps {
                bail!("cannot pass both --no-builtin-meeting-apps and --use-builtin-meeting-apps");
            }
            let normalized_apps = normalize_identifier_list(&apps);
            for app in &normalized_apps {
                if app.len() > MAX_BLACKLIST_ENTRY_BYTES {
                    bail!(
                        "meeting_whitelist entry exceeds maximum length of {MAX_BLACKLIST_ENTRY_BYTES} bytes"
                    );
                }
            }
            if let Some(hold) = hold_secs
                && hold > MAX_WHITELIST_TRIGGER_HOLD_SECS
            {
                bail!(
                    "whitelist_trigger_hold_secs must be <= {MAX_WHITELIST_TRIGGER_HOLD_SECS} (got {hold})"
                );
            }
            let use_builtin_opt = if no_builtin_meeting_apps {
                Some(false)
            } else if use_builtin_meeting_apps {
                Some(true)
            } else {
                None
            };
            let req = ControlRequest::WhitelistSet {
                apps: normalized_apps.clone(),
                use_builtin_meeting_apps: use_builtin_opt,
                disabled_builtin_apps: None,
                whitelist_trigger_hold_secs: hold_secs,
            };
            apply_whitelist_request_locked(data_dir, req, |cfg| {
                cfg.meeting_whitelist = normalized_apps.clone();
                if let Some(use_builtin) = use_builtin_opt {
                    cfg.use_builtin_meeting_apps = use_builtin;
                }
                if let Some(hold) = hold_secs {
                    cfg.whitelist_trigger_hold_secs = hold;
                }
                Ok(())
            })
        }
        WhitelistAction::Add { apps } => {
            let normalized_apps = normalize_identifier_list(&apps);
            for app in &normalized_apps {
                if app.len() > MAX_BLACKLIST_ENTRY_BYTES {
                    bail!(
                        "meeting_whitelist entry exceeds maximum length of {MAX_BLACKLIST_ENTRY_BYTES} bytes"
                    );
                }
            }
            let delta = WhitelistDelta {
                added_apps: normalized_apps,
                ..WhitelistDelta::default()
            };
            apply_whitelist_request_locked(
                data_dir,
                ControlRequest::WhitelistPatch(delta.clone()),
                |cfg| cfg.apply_whitelist_delta(&delta),
            )
        }
        WhitelistAction::Remove { apps } => {
            let delta = WhitelistDelta {
                removed_apps: normalize_identifier_list(&apps),
                ..WhitelistDelta::default()
            };
            apply_whitelist_request_locked(
                data_dir,
                ControlRequest::WhitelistPatch(delta.clone()),
                |cfg| cfg.apply_whitelist_delta(&delta),
            )
        }
        WhitelistAction::DisableBuiltin { apps } => {
            let validated = validate_builtin_meeting_keys(&apps)?;
            let delta = WhitelistDelta {
                disabled_builtin_added: validated,
                ..WhitelistDelta::default()
            };
            apply_whitelist_request_locked(
                data_dir,
                ControlRequest::WhitelistPatch(delta.clone()),
                |cfg| cfg.apply_whitelist_delta(&delta),
            )
        }
        WhitelistAction::EnableBuiltin { apps } => {
            let validated = validate_builtin_meeting_keys(&apps)?;
            let delta = WhitelistDelta {
                disabled_builtin_removed: validated,
                ..WhitelistDelta::default()
            };
            apply_whitelist_request_locked(
                data_dir,
                ControlRequest::WhitelistPatch(delta.clone()),
                |cfg| cfg.apply_whitelist_delta(&delta),
            )
        }
    }
}

pub fn cmd_whitelist(runtime: &ResolvedRuntimeArgs, action: WhitelistAction) -> Result<()> {
    let snapshot = apply_whitelist_action(&runtime.data_dir, action)?;
    if runtime.json {
        println!("{}", serde_json::to_string_pretty(&snapshot)?);
    } else {
        println!(
            "use_builtin_meeting_apps: {}",
            snapshot.use_builtin_meeting_apps
        );
        println!(
            "whitelist_trigger_hold_secs: {}",
            snapshot.whitelist_trigger_hold_secs
        );
        println!(
            "effective_builtin_apps ({}):",
            snapshot.effective_builtin_apps.len()
        );
        for app in &snapshot.effective_builtin_apps {
            println!("  - {app}");
        }
        if !snapshot.disabled_builtin_apps.is_empty() {
            println!(
                "disabled_builtin_apps ({}):",
                snapshot.disabled_builtin_apps.len()
            );
            for app in &snapshot.disabled_builtin_apps {
                println!("  - {app}");
            }
        }
        println!("custom_apps ({}):", snapshot.custom_apps.len());
        for app in &snapshot.custom_apps {
            println!("  - {app}");
        }
    }
    Ok(())
}

pub fn apply_config_get(data_dir: &Path) -> Result<ConfigSnapshot> {
    if let Some(resp) = try_send_control_request(data_dir, &ControlRequest::ConfigGet)? {
        if !resp.ok {
            bail!(
                "{}",
                resp.error
                    .unwrap_or_else(|| "daemon config get failed".to_owned())
            );
        }
        if let Some(snapshot) = resp.config {
            return Ok(snapshot);
        }
    }
    let cfg = RecorderConfig::load(data_dir)?;
    Ok(cfg.snapshot())
}

pub fn apply_config_set(data_dir: &Path, patch: ConfigPatch) -> Result<ConfigSnapshot> {
    let (snapshot, _warning) = apply_config_set_with_warning(data_dir, patch)?;
    Ok(snapshot)
}

pub fn apply_config_set_with_warning(
    data_dir: &Path,
    patch: ConfigPatch,
) -> Result<(ConfigSnapshot, Option<String>)> {
    patch.validate()?;
    let req = ControlRequest::ConfigSet(patch.clone());
    for _ in 0..OFFLINE_IPC_RETRY_ATTEMPTS {
        if let Some(resp) = try_send_control_request(data_dir, &req)? {
            if !resp.ok {
                bail!(
                    "{}",
                    resp.error
                        .unwrap_or_else(|| "daemon config set failed".to_owned())
                );
            }
            if let Some(snapshot) = resp.config {
                let warning = (!resp.warnings.is_empty()).then(|| {
                    format!("{CONFIG_UPDATED_MESSAGE}, but {}", resp.warnings.join("; "))
                });
                return Ok((snapshot, warning));
            }
        }

        let lock = ConfigDirLock::acquire(data_dir)?;
        if is_control_server_listening(data_dir) {
            drop(lock);
            continue;
        }
        let mut cfg = RecorderConfig::load_unvalidated(data_dir)?;
        cfg.apply_patch(&patch)?;
        let snapshot = cfg.snapshot();
        validate_combined_config_ipc_bounds(&cfg, &[], false)?;
        cfg.save(data_dir)?;
        return Ok((snapshot, None));
    }
    bail!("failed to update config: daemon state changed concurrently; retry")
}

pub fn cmd_config(
    data_dir: &Path,
    action: ConfigAction,
    server_url: Option<String>,
    auth_token: Option<String>,
    json: bool,
) -> Result<()> {
    cmd_config_with_writers(
        data_dir,
        action,
        server_url,
        auth_token,
        json,
        &mut io::stdout(),
        &mut io::stderr(),
    )
}

fn cmd_config_with_writers<WOut: Write, WErr: Write>(
    data_dir: &Path,
    action: ConfigAction,
    server_url: Option<String>,
    auth_token: Option<String>,
    json: bool,
    out: &mut WOut,
    err: &mut WErr,
) -> Result<()> {
    let (snapshot, warning) = match action {
        ConfigAction::Get => (apply_config_get(data_dir)?, None),
        ConfigAction::Set {
            clear_server_url,
            clear_auth_token,
            retain_uploaded,
            auto_detect,
            preroll_secs,
            end_grace_secs,
            chunk_secs,
            use_builtin_meeting_apps,
            whitelist_hold_secs,
            capture_meeting_window_title,
        } => {
            let patch = ConfigPatch {
                server_url,
                clear_server_url,
                auth_token,
                clear_auth_token,
                retain_uploaded,
                auto_detect,
                preroll_secs,
                end_grace_secs,
                chunk_secs,
                use_builtin_meeting_apps,
                whitelist_trigger_hold_secs: whitelist_hold_secs,
                capture_meeting_window_title,
            };
            if patch.is_empty() {
                bail!("no configuration options provided; pass at least one flag to update");
            }
            apply_config_set_with_warning(data_dir, patch)?
        }
    };

    if let Some(warning) = warning {
        writeln!(err, "warning: {warning}")?;
    }

    if json {
        writeln!(out, "{}", serde_json::to_string_pretty(&snapshot)?)?;
    } else {
        writeln!(
            out,
            "server_url: {}",
            snapshot.server_url.as_deref().unwrap_or("-")
        )?;
        writeln!(
            out,
            "auth_token_configured: {}",
            snapshot.auth_token_configured
        )?;
        writeln!(out, "retain_uploaded: {}", snapshot.retain_uploaded)?;
        writeln!(out, "auto_detect: {}", snapshot.auto_detect)?;
        writeln!(out, "preroll_secs: {}", snapshot.preroll_secs)?;
        writeln!(out, "end_grace_secs: {}", snapshot.end_grace_secs)?;
        writeln!(out, "chunk_secs: {}", snapshot.chunk_secs)?;
        writeln!(
            out,
            "use_default_blacklist: {}",
            snapshot.use_default_blacklist
        )?;
        writeln!(
            out,
            "disabled_builtin_blacklist_count: {}",
            snapshot.disabled_builtin_blacklist.len()
        )?;
        writeln!(
            out,
            "custom_blacklist_count: {}",
            snapshot.custom_blacklist.len()
        )?;
        writeln!(
            out,
            "use_builtin_meeting_apps: {}",
            snapshot.use_builtin_meeting_apps
        )?;
        writeln!(
            out,
            "disabled_builtin_meeting_apps_count: {}",
            snapshot.disabled_builtin_meeting_apps.len()
        )?;
        writeln!(
            out,
            "meeting_whitelist_count: {}",
            snapshot.meeting_whitelist.len()
        )?;
        writeln!(
            out,
            "whitelist_trigger_hold_secs: {}",
            snapshot.whitelist_trigger_hold_secs
        )?;
        writeln!(
            out,
            "capture_meeting_window_title: {}",
            snapshot.capture_meeting_window_title
        )?;
    }
    Ok(())
}

#[derive(Debug, Serialize)]
struct OutboxFlushOutput {
    recovered_from_staging: usize,
    flush: FlushReport,
}

#[derive(Debug, Serialize)]
struct OutboxRetryFailedOutput {
    reset_count: usize,
    delegated_to_daemon: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    message: Option<String>,
    flush: Option<FlushReport>,
}

fn parse_daemon_requeued_count(msg: Option<&str>) -> usize {
    msg.and_then(|m| {
        m.split_whitespace()
            .skip_while(|tok| *tok != "requeued")
            .nth(1)
            .and_then(|n| n.parse::<usize>().ok())
    })
    .unwrap_or(0)
}

fn execute_outbox_retry_failed(
    runtime: &ResolvedRuntimeArgs,
    outbox: &Outbox,
    retain_uploaded: bool,
    no_flush: bool,
) -> Result<OutboxRetryFailedOutput> {
    let has_cli_override =
        retain_uploaded || runtime.server_url_from_startup || runtime.auth_token_from_startup;

    if !no_flush
        && !has_cli_override
        && let Some(resp) =
            try_send_control_request(&runtime.data_dir, &ControlRequest::RetryFailedOutbox)?
    {
        if !resp.ok {
            bail!(
                "{}",
                resp.error
                    .unwrap_or_else(|| "daemon retry_failed_outbox failed".to_owned())
            );
        }
        let reset_count = parse_daemon_requeued_count(resp.message.as_deref());
        return Ok(OutboxRetryFailedOutput {
            reset_count,
            delegated_to_daemon: true,
            message: resp.message,
            flush: None,
        });
    }

    if !no_flush && let Some(server_url) = runtime.server_url.clone() {
        let auth_token = runtime.auth_token.clone().unwrap_or_default();
        let mut cfg = UploaderConfig::new(server_url, auth_token);
        cfg.retain_uploaded = retain_uploaded || runtime.persisted_config.retain_uploaded;
        cfg.loopback_token_data_dir = Some(runtime.data_dir.clone());
        let uploader = Uploader::new(cfg)?;
        let (reset_count, flush) = if has_cli_override {
            // Keep per-session locks across reset + upload so a running daemon with different
            // `retain_uploaded` / server settings cannot race to steal and delete retried entries.
            uploader.retry_failed_permanent_outbox(outbox)?
        } else {
            let count = outbox.reset_failed_permanent()?;
            let report = uploader.flush_outbox(outbox, true)?;
            (count, report)
        };
        return Ok(OutboxRetryFailedOutput {
            reset_count,
            delegated_to_daemon: false,
            message: None,
            flush: Some(flush),
        });
    }

    let reset_count = outbox.reset_failed_permanent()?;
    Ok(OutboxRetryFailedOutput {
        reset_count,
        delegated_to_daemon: false,
        message: None,
        flush: None,
    })
}

pub fn cmd_outbox(runtime: &ResolvedRuntimeArgs, action: OutboxAction) -> Result<()> {
    let outbox = Outbox::new(runtime.data_dir.clone());
    match action {
        OutboxAction::List => {
            let entries = outbox.list()?;
            let infos: Vec<_> = entries
                .iter()
                .map(|e| {
                    let mut info = e.info();
                    info.last_error = info
                        .last_error
                        .as_deref()
                        .map(classify_safe_error_summary);
                    info
                })
                .collect();
            if runtime.json {
                println!("{}", serde_json::to_string_pretty(&infos)?);
            } else if infos.is_empty() {
                println!("outbox is empty");
            } else {
                println!("outbox ({}):", infos.len());
                for info in infos {
                    println!(
                        "  - id={} app={} status={:?} attempts={} bytes={} duration_ms={} next_retry={}",
                        info.session_client_id,
                        info.source_app,
                        info.status,
                        info.attempts,
                        info.audio_size_bytes,
                        info.duration_ms
                            .map(|d| d.to_string())
                            .unwrap_or_else(|| "-".to_owned()),
                        info.next_retry_at.as_deref().unwrap_or("-"),
                    );
                    if let Some(ref err) = info.last_error {
                        println!("    last_error: {err}");
                    }
                }
            }
            Ok(())
        }
        OutboxAction::Flush {
            retain_uploaded,
            respect_backoff,
        } => {
            let server_url = runtime.server_url.clone().ok_or_else(|| {
                anyhow::anyhow!(
                    "missing --server-url (or HEARD_SERVER_URL / config.json server_url)"
                )
            })?;
            let auth_token = runtime.auth_token.clone().unwrap_or_default();

            let recovery = recover_incomplete_sessions(&runtime.data_dir)?;
            let mut cfg = UploaderConfig::new(server_url, auth_token);
            cfg.retain_uploaded = retain_uploaded || runtime.persisted_config.retain_uploaded;
            cfg.loopback_token_data_dir = Some(runtime.data_dir.clone());
            let uploader = Uploader::new(cfg)?;
            let flush = uploader.flush_outbox(&outbox, !respect_backoff)?;

            if runtime.json {
                println!(
                    "{}",
                    serde_json::to_string_pretty(&OutboxFlushOutput {
                        recovered_from_staging: recovery.recovered.len(),
                        flush,
                    })?
                );
            } else {
                println!("recovered_from_staging: {}", recovery.recovered.len());
                println!("attempted: {}", flush.attempted);
                println!("uploaded: {}", flush.uploaded);
                println!("deduplicated: {}", flush.deduplicated);
                println!("retryable_failed: {}", flush.retryable_failed);
                println!("permanent_failed: {}", flush.permanent_failed);
                println!("remaining_pending: {}", flush.remaining_pending);
            }
            Ok(())
        }
        OutboxAction::RetryFailed {
            retain_uploaded,
            no_flush,
        } => {
            let output =
                execute_outbox_retry_failed(runtime, &outbox, retain_uploaded, no_flush)?;

            if runtime.json {
                println!("{}", serde_json::to_string_pretty(&output)?);
            } else if output.delegated_to_daemon {
                println!(
                    "{}",
                    output
                        .message
                        .as_deref()
                        .unwrap_or("requeued permanently failed outbox entries")
                );
            } else {
                println!("reset_failed_permanent: {}", output.reset_count);
                if let Some(ref f) = output.flush {
                    println!("attempted: {}", f.attempted);
                    println!("uploaded: {}", f.uploaded);
                    println!("retryable_failed: {}", f.retryable_failed);
                    println!("permanent_failed: {}", f.permanent_failed);
                    println!("remaining_pending: {}", f.remaining_pending);
                }
            }
            Ok(())
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::chunker::{ChunkedSessionConfig, ChunkedSessionWriter};
    #[cfg(unix)]
    use std::sync::Arc;
    #[cfg(unix)]
    use std::sync::atomic::AtomicBool;
    use std::sync::atomic::{AtomicU64, Ordering};
    use std::thread;

    fn temp_data_dir(label: &str) -> PathBuf {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "heard-cli-test-{}-{}-{id}",
            std::process::id(),
            label
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn blacklist_cli_actions_persist_get_set_add_remove() {
        let data_dir = temp_data_dir("blacklist");

        let initial = apply_blacklist_action(&data_dir, BlacklistAction::Get).unwrap();
        assert!(initial.use_default_blacklist);
        assert!(initial.custom_apps.is_empty());
        assert!(!initial.effective_apps.is_empty());

        let after_add = apply_blacklist_action(
            &data_dir,
            BlacklistAction::Add {
                apps: vec![
                    "com.Example.Player".to_owned(),
                    "com.other.music".to_owned(),
                ],
            },
        )
        .unwrap();
        assert_eq!(
            after_add.custom_apps,
            vec!["com.example.player", "com.other.music"]
        );

        let after_remove = apply_blacklist_action(
            &data_dir,
            BlacklistAction::Remove {
                apps: vec!["COM.EXAMPLE.PLAYER".to_owned()],
            },
        )
        .unwrap();
        assert_eq!(after_remove.custom_apps, vec!["com.other.music"]);

        let after_set = apply_blacklist_action(
            &data_dir,
            BlacklistAction::Set {
                apps: vec!["com.custom.app".to_owned()],
                no_default_blacklist: true,
                use_default_blacklist: false,
            },
        )
        .unwrap();
        assert!(!after_set.use_default_blacklist);
        assert_eq!(after_set.custom_apps, vec!["com.custom.app"]);
        assert_eq!(after_set.effective_apps, vec!["com.custom.app"]);

        let reloaded = RecorderConfig::load(&data_dir).unwrap();
        assert!(!reloaded.use_default_blacklist);
        assert_eq!(reloaded.custom_blacklist, vec!["com.custom.app"]);

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn offline_status_reports_stopped_and_real_disk_outbox_counts() {
        let data_dir = temp_data_dir("offline-status");

        let cfg1 = ChunkedSessionConfig::new(data_dir.clone(), "zoom", 8_000, 60);
        let mut w1 = ChunkedSessionWriter::create(cfg1).unwrap();
        w1.write_frame(10, -10).unwrap();
        w1.finish_and_seal().unwrap();

        let cfg2 = ChunkedSessionConfig::new(data_dir.clone(), "feishu", 8_000, 60);
        let mut w2 = ChunkedSessionWriter::create(cfg2).unwrap();
        w2.write_frame(20, -20).unwrap();
        w2.finish_and_seal().unwrap();

        let outbox = Outbox::new(data_dir.clone());
        let entries = outbox.list().unwrap();
        assert_eq!(entries.len(), 2);
        let mut failed_state = entries[0].state.clone();
        failed_state.record_permanent_failure("HTTP 400");
        outbox.save_state(&entries[0], &failed_state).unwrap();

        let runtime = ResolvedRuntimeArgs {
            data_dir: data_dir.clone(),
            server_url: Some("http://127.0.0.1:8080".to_owned()),
            auth_token: None,
            server_url_from_startup: true,
            auth_token_from_startup: false,
            persisted_config: RecorderConfig::default(),
            json: true,
        };
        let status = resolve_status(&runtime).unwrap();
        assert_eq!(status.state, "stopped");
        assert_eq!(status.outbox_pending, 1);
        assert_eq!(status.outbox_failed, 1);
        assert!(status.server_configured);
        assert_eq!(status.recording_duration_sec, 0.0);

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[cfg(unix)]
    #[test]
    fn unix_socket_ipc_supports_status_start_stop_blacklist_and_stale_cleanup() {
        let data_dir = temp_data_dir("ipc-socket");
        let sock_path = control_socket_path(&data_dir);

        fs::write(&sock_path, b"stale").unwrap();

        let server = ControlServer::bind(&data_dir).unwrap();
        let mode = fs::metadata(server.socket_path())
            .unwrap()
            .permissions()
            .mode()
            & 0o777;
        assert_eq!(mode, 0o600, "control.sock must have 0600 permissions");

        let done = Arc::new(AtomicBool::new(false));
        let done_bg = Arc::clone(&done);
        let dir_bg = data_dir.clone();

        let server_thread = thread::spawn(move || {
            let mut recording = false;
            let mut active_session: Option<String> = None;
            let mut cfg = RecorderConfig::load(&dir_bg).unwrap_or_default();

            while !done_bg.load(Ordering::Acquire) {
                server.poll_once(|req| match req {
                    ControlRequest::Status => ControlResponse {
                        ok: true,
                        error: None,
                        status: Some(RecorderStatus {
                            state: if recording { "recording" } else { "idle" }.to_owned(),
                            active_meeting_app: if recording {
                                Some("manual".to_owned())
                            } else {
                                None
                            },
                            recording_duration_sec: if recording { 12.5 } else { 0.0 },
                            outbox_pending: 0,
                            outbox_failed: 0,
                            server_configured: true,
                            active_upload: None,
                            outbox_last_error: None,
                            last_uploaded_session_id: None,
                            last_uploaded_job_id: None,
                        }),
                        blacklist: None,
                        whitelist: None,
                        config: None,
                        session_client_id: None,
                        message: None,
                        warnings: Vec::new(),
                    },
                    ControlRequest::Start { title_hint, .. } => {
                        recording = true;
                        let sid = "test-session-123".to_owned();
                        active_session = Some(sid.clone());
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: None,
                            whitelist: None,
                            config: None,
                            session_client_id: Some(sid),
                            message: Some(format!("started ({title_hint:?})")),
                            warnings: Vec::new(),
                        }
                    }
                    ControlRequest::Stop => {
                        recording = false;
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: None,
                            whitelist: None,
                            config: None,
                            session_client_id: active_session.take(),
                            message: Some("sealed".to_owned()),
                            warnings: Vec::new(),
                        }
                    }
                    ControlRequest::BlacklistGet => ControlResponse {
                        ok: true,
                        error: None,
                        status: None,
                        blacklist: Some(cfg.blacklist_snapshot()),
                        whitelist: None,
                        config: None,
                        session_client_id: None,
                        message: None,
                        warnings: Vec::new(),
                    },
                    ControlRequest::BlacklistSet {
                        apps,
                        use_default_blacklist,
                        disabled_builtin_apps,
                    } => {
                        cfg.custom_blacklist = apps;
                        if let Some(use_def) = use_default_blacklist {
                            cfg.use_default_blacklist = use_def;
                        }
                        if let Some(disabled) = disabled_builtin_apps {
                            cfg.disabled_builtin_blacklist = disabled;
                        }
                        cfg.normalize();
                        let _ = cfg.save(&dir_bg);
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: Some(cfg.blacklist_snapshot()),
                            whitelist: None,
                            config: None,
                            session_client_id: None,
                            message: Some("updated".to_owned()),
                            warnings: Vec::new(),
                        }
                    }
                    ControlRequest::BlacklistPatch(delta) => {
                        if let Err(err) = cfg.apply_blacklist_delta(&delta) {
                            return ControlResponse::err(format!("{err:#}"));
                        }
                        let _ = cfg.save(&dir_bg);
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: Some(cfg.blacklist_snapshot()),
                            whitelist: None,
                            config: None,
                            session_client_id: None,
                            message: Some("updated".to_owned()),
                            warnings: Vec::new(),
                        }
                    }
                    ControlRequest::WhitelistGet => ControlResponse {
                        ok: true,
                        error: None,
                        status: None,
                        blacklist: None,
                        whitelist: Some(cfg.whitelist_snapshot()),
                        config: None,
                        session_client_id: None,
                        message: None,
                        warnings: Vec::new(),
                    },
                    ControlRequest::WhitelistSet {
                        apps,
                        use_builtin_meeting_apps,
                        disabled_builtin_apps,
                        whitelist_trigger_hold_secs,
                    } => {
                        cfg.meeting_whitelist = apps;
                        if let Some(use_builtin) = use_builtin_meeting_apps {
                            cfg.use_builtin_meeting_apps = use_builtin;
                        }
                        if let Some(disabled) = disabled_builtin_apps {
                            cfg.disabled_builtin_meeting_apps = disabled;
                        }
                        if let Some(hold) = whitelist_trigger_hold_secs {
                            cfg.whitelist_trigger_hold_secs = hold;
                        }
                        cfg.normalize();
                        let _ = cfg.save(&dir_bg);
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: None,
                            whitelist: Some(cfg.whitelist_snapshot()),
                            config: None,
                            session_client_id: None,
                            message: Some("updated".to_owned()),
                            warnings: Vec::new(),
                        }
                    }
                    ControlRequest::WhitelistPatch(delta) => {
                        if let Err(err) = cfg.apply_whitelist_delta(&delta) {
                            return ControlResponse::err(format!("{err:#}"));
                        }
                        let _ = cfg.save(&dir_bg);
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: None,
                            whitelist: Some(cfg.whitelist_snapshot()),
                            config: None,
                            session_client_id: None,
                            message: Some("updated".to_owned()),
                            warnings: Vec::new(),
                        }
                    }
                    ControlRequest::ConfigGet => ControlResponse {
                        ok: true,
                        error: None,
                        status: None,
                        blacklist: None,
                        whitelist: None,
                        config: Some(cfg.snapshot()),
                        session_client_id: None,
                        message: None,
                        warnings: Vec::new(),
                    },
                    ControlRequest::ConfigSet(patch) => match cfg.apply_patch(&patch) {
                        Ok(()) => {
                            let _ = cfg.save(&dir_bg);
                            ControlResponse {
                                ok: true,
                                error: None,
                                status: None,
                                blacklist: None,
                                whitelist: None,
                                config: Some(cfg.snapshot()),
                                session_client_id: None,
                                message: Some("config updated".to_owned()),
                                warnings: Vec::new(),
                            }
                        }
                        Err(err) => ControlResponse::err(format!("{err:#}")),
                    },
                    ControlRequest::FocusSettings
                    | ControlRequest::RetryFailedOutbox
                    | ControlRequest::UpdateSessionMetadata { .. } => {
                        ControlResponse::err("unsupported in mock test server")
                    }
                });
                thread::sleep(Duration::from_millis(5));
            }
        });

        let st1 = send_control_request(&data_dir, &ControlRequest::Status)
            .unwrap()
            .status
            .unwrap();
        assert_eq!(st1.state, "idle");

        let start_resp = send_control_request(
            &data_dir,
            &ControlRequest::Start {
                title_hint: Some("Design Review".to_owned()),
                tags: vec!["eng".to_owned()],
            },
        )
        .unwrap();
        assert_eq!(
            start_resp.session_client_id.as_deref(),
            Some("test-session-123")
        );

        let st2 = send_control_request(&data_dir, &ControlRequest::Status)
            .unwrap()
            .status
            .unwrap();
        assert_eq!(st2.state, "recording");
        assert_eq!(st2.recording_duration_sec, 12.5);

        let bl = apply_blacklist_action(
            &data_dir,
            BlacklistAction::Add {
                apps: vec!["com.live.music".to_owned()],
            },
        )
        .unwrap();
        assert_eq!(bl.custom_apps, vec!["com.live.music"]);

        let stop_resp = send_control_request(&data_dir, &ControlRequest::Stop).unwrap();
        assert_eq!(
            stop_resp.session_client_id.as_deref(),
            Some("test-session-123")
        );

        let st3 = send_control_request(&data_dir, &ControlRequest::Status)
            .unwrap()
            .status
            .unwrap();
        assert_eq!(st3.state, "idle");

        done.store(true, Ordering::Release);
        server_thread.join().unwrap();
        assert!(
            !sock_path.exists(),
            "control.sock must be removed cleanly on ControlServer drop"
        );

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn cli_parses_new_subcommands_and_global_flags() {
        let status_cli =
            Cli::try_parse_from(["heard-recorder", "status", "--json", "--data-dir", "/tmp/d"])
                .unwrap();
        assert!(status_cli.json);
        assert_eq!(status_cli.data_dir, Some(PathBuf::from("/tmp/d")));
        assert!(matches!(status_cli.command, Commands::Status));

        let start_cli = Cli::try_parse_from([
            "heard-recorder",
            "start",
            "--title-hint",
            "Standup",
            "--tag",
            "daily",
            "--tag",
            "eng",
            "--json",
        ])
        .unwrap();
        assert!(start_cli.json);
        match start_cli.command {
            Commands::Start { title_hint, tags } => {
                assert_eq!(title_hint.as_deref(), Some("Standup"));
                assert_eq!(tags, vec!["daily", "eng"]);
            }
            _ => panic!("expected Start"),
        }

        let flush_cli = Cli::try_parse_from([
            "heard-recorder",
            "outbox",
            "flush",
            "--server-url",
            "http://127.0.0.1:8080",
            "--auth-token",
            "tok",
            "--json",
        ])
        .unwrap();
        assert_eq!(
            flush_cli.server_url.as_deref(),
            Some("http://127.0.0.1:8080")
        );
        assert_eq!(flush_cli.auth_token.as_deref(), Some("tok"));
        assert!(matches!(
            flush_cli.command,
            Commands::Outbox {
                action: OutboxAction::Flush { .. }
            }
        ));

        let daemon_cli = Cli::try_parse_from([
            "heard-recorder",
            "daemon",
            "--chunk-secs",
            "60",
            "--auto-detect",
            "--preroll-secs",
            "10",
            "--server-url",
            "http://127.0.0.1:8080",
        ])
        .unwrap();
        match daemon_cli.command {
            Commands::Daemon {
                chunk_secs,
                auto_detect,
                preroll_secs,
                ..
            } => {
                assert_eq!(chunk_secs, Some(60));
                assert_eq!(auto_detect, Some(true));
                assert_eq!(preroll_secs, Some(10));
            }
            _ => panic!("expected Daemon"),
        }
    }

    #[test]
    fn corrupted_config_json_returns_parse_error_instead_of_falling_back_to_defaults() {
        let data_dir = temp_data_dir("corrupt-config");
        fs::write(
            config_file_path(&data_dir),
            br#"{"retain_uploaded": true, "custom_blacklist": ["com.music"],}"#,
        )
        .unwrap();

        let err = RecorderConfig::load(&data_dir).expect_err("malformed JSON must error");
        assert!(err.to_string().contains("failed to parse"));

        let runtime_err = ResolvedRuntimeArgs::from_cli(Some(data_dir.clone()), None, None, false)
            .expect_err("ResolvedRuntimeArgs must not swallow malformed config.json");
        assert!(runtime_err.to_string().contains("failed to parse"));

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn overriding_server_url_does_not_leak_persisted_auth_token_to_different_origin() {
        let data_dir = temp_data_dir("cross-origin-token");
        let cfg = RecorderConfig {
            server_url: Some("http://127.0.0.1:8080".to_owned()),
            auth_token: Some("secret-token-A".to_owned()),
            retain_uploaded: true,
            ..RecorderConfig::default()
        };
        cfg.save(&data_dir).unwrap();

        let r_default =
            ResolvedRuntimeArgs::from_cli(Some(data_dir.clone()), None, None, false).unwrap();
        assert_eq!(r_default.server_url.as_deref(), Some("http://127.0.0.1:8080"));
        assert_eq!(r_default.auth_token.as_deref(), Some("secret-token-A"));

        let r_same = ResolvedRuntimeArgs::from_cli(
            Some(data_dir.clone()),
            Some("http://127.0.0.1:8080/".to_owned()),
            None,
            false,
        )
        .unwrap();
        assert_eq!(r_same.auth_token.as_deref(), Some("secret-token-A"));

        let err = ResolvedRuntimeArgs::from_cli(
            Some(data_dir.clone()),
            Some("http://127.0.0.1:9090".to_owned()),
            None,
            false,
        )
        .expect_err("cross-origin server override without explicit token must fail");
        assert!(
            err.to_string().contains("refusing to reuse persisted auth_token"),
            "unexpected error: {err}"
        );

        let r_b = ResolvedRuntimeArgs::from_cli(
            Some(data_dir.clone()),
            Some("http://127.0.0.1:9090".to_owned()),
            Some("secret-token-B".to_owned()),
            false,
        )
        .unwrap();
        assert_eq!(r_b.server_url.as_deref(), Some("http://127.0.0.1:9090"));
        assert_eq!(r_b.auth_token.as_deref(), Some("secret-token-B"));

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn record_rejects_conflicting_output_with_chunk_secs_or_outbox_dir() {
        assert!(
            Cli::try_parse_from([
                "heard-recorder",
                "record",
                "-o",
                "out.wav",
                "--chunk-secs",
                "60",
            ])
            .is_err()
        );
        assert!(
            Cli::try_parse_from([
                "heard-recorder",
                "record",
                "-o",
                "out.wav",
                "--outbox-dir",
                "/tmp/alt",
            ])
            .is_err()
        );
        assert!(Cli::try_parse_from(["heard-recorder", "record", "-o", "out.wav"]).is_ok());
        assert!(
            Cli::try_parse_from([
                "heard-recorder",
                "record",
                "--chunk-secs",
                "60",
                "--outbox-dir",
                "/tmp/alt",
            ])
            .is_ok()
        );
    }

    #[test]
    fn blacklist_snapshot_with_overrides_incorporates_daemon_cli_flags() {
        let cfg = RecorderConfig {
            use_default_blacklist: true,
            custom_blacklist: vec!["com.custom.one".to_owned()],
            ..RecorderConfig::default()
        };

        let snap = cfg.blacklist_snapshot_with_overrides(
            &["com.cli.extra".to_owned()],
            true,
        );
        assert!(!snap.use_default_blacklist);
        assert!(snap.effective_apps.contains(&"com.custom.one".to_owned()));
        assert!(snap.effective_apps.contains(&"com.cli.extra".to_owned()));
        assert!(
            !snap.effective_apps.contains(&"com.apple.music".to_owned()),
            "default entertainment app must be excluded when --no-default-blacklist is active"
        );
    }

    #[cfg(unix)]
    #[test]
    fn idle_slow_clients_do_not_block_ipc_and_disconnected_start_is_dropped() {
        let data_dir = temp_data_dir("nonblocking-ipc");
        let server = ControlServer::bind(&data_dir).unwrap();
        let sock_path = server.socket_path().to_path_buf();

        let done = Arc::new(AtomicBool::new(false));
        let done_bg = Arc::clone(&done);
        let server_thread = thread::spawn(move || {
            while !done_bg.load(Ordering::Acquire) {
                server.poll_once(|req| match req {
                    ControlRequest::Status => ControlResponse {
                        ok: true,
                        error: None,
                        status: Some(RecorderStatus {
                            state: "idle".to_owned(),
                            active_meeting_app: None,
                            recording_duration_sec: 0.0,
                            outbox_pending: 0,
                            outbox_failed: 0,
                            server_configured: false,
                            active_upload: None,
                            outbox_last_error: None,
                            last_uploaded_session_id: None,
                            last_uploaded_job_id: None,
                        }),
                        blacklist: None,
                        whitelist: None,
                        config: None,
                        session_client_id: None,
                        message: None,
                        warnings: Vec::new(),
                    },
                    _ => ControlResponse::err("unexpected"),
                });
                thread::sleep(Duration::from_millis(5));
            }
        });

        let _idle1 = UnixStream::connect(&sock_path).unwrap();
        let _idle2 = UnixStream::connect(&sock_path).unwrap();

        let t0 = Instant::now();
        let resp = send_control_request(&data_dir, &ControlRequest::Status).unwrap();
        assert_eq!(resp.status.unwrap().state, "idle");
        assert!(
            t0.elapsed() < Duration::from_secs(1),
            "slow idle clients must not block Status IPC (took {:?})",
            t0.elapsed()
        );

        done.store(true, Ordering::Release);
        server_thread.join().unwrap();

        let server2 = ControlServer::bind(&data_dir).unwrap();
        let sock_path2 = server2.socket_path().to_path_buf();
        {
            let mut client = UnixStream::connect(&sock_path2).unwrap();
            let payload =
                serde_json::to_vec(&ControlRequest::Start {
                    title_hint: Some("ghost".to_owned()),
                    tags: vec![],
                })
                .unwrap();
            client.write_all(&payload).unwrap();
            client.write_all(b"\n").unwrap();
            client.flush().unwrap();
            thread::sleep(Duration::from_millis(40));
            drop(client);
        }
        thread::sleep(Duration::from_millis(40));

        let mut executed_starts = 0usize;
        server2.poll_once(|req| {
            if matches!(req, ControlRequest::Start { .. }) {
                executed_starts += 1;
            }
            ControlResponse::err("should not run")
        });
        assert_eq!(
            executed_starts, 0,
            "disconnected/timed-out Start request must be dropped without executing side effects"
        );

        drop(server2);
        let _ = fs::remove_dir_all(&data_dir);
    }

    #[cfg(unix)]
    #[test]
    fn large_blacklist_roundtrips_over_ipc_and_oversized_rejects_without_desyncing_disk() {
        let data_dir = temp_data_dir("big-bl");
        let initial_disk = RecorderConfig {
            server_url: Some("https://heard.example.com".to_owned()),
            auth_token: Some("keep-me".to_owned()),
            retain_uploaded: true,
            ..RecorderConfig::default()
        };
        initial_disk.save(&data_dir).unwrap();

        let server = ControlServer::bind(&data_dir).unwrap();
        let done = Arc::new(AtomicBool::new(false));
        let done_bg = Arc::clone(&done);
        let dir_bg = data_dir.clone();

        let server_thread = thread::spawn(move || {
            let mut live_cfg = RecorderConfig::default();
            while !done_bg.load(Ordering::Acquire) {
                server.poll_once(|req| match req {
                    ControlRequest::BlacklistGet => ControlResponse {
                        ok: true,
                        error: None,
                        status: None,
                        blacklist: Some(live_cfg.blacklist_snapshot()),
                        whitelist: None,
                        config: None,
                        session_client_id: None,
                        message: None,
                        warnings: Vec::new(),
                    },
                    ControlRequest::BlacklistSet {
                        apps,
                        use_default_blacklist,
                        disabled_builtin_apps,
                    } => {
                        let mut disk = RecorderConfig::load(&dir_bg).unwrap();
                        disk.custom_blacklist = apps;
                        if let Some(use_def) = use_default_blacklist {
                            disk.use_default_blacklist = use_def;
                        }
                        if let Some(disabled) = disabled_builtin_apps {
                            disk.disabled_builtin_blacklist = disabled;
                        }
                        disk.normalize();
                        disk.save(&dir_bg).unwrap();
                        live_cfg = disk;
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: Some(live_cfg.blacklist_snapshot()),
                            whitelist: None,
                            config: None,
                            session_client_id: None,
                            message: Some("updated".to_owned()),
                            warnings: Vec::new(),
                        }
                    }
                    _ => ControlResponse::err("unexpected"),
                });
                thread::sleep(Duration::from_millis(5));
            }
        });

        let apps_1500: Vec<String> = (0..1500)
            .map(|i| format!("com.example.entertainment.app{i:04}"))
            .collect();
        let snap = apply_blacklist_action(
            &data_dir,
            BlacklistAction::Set {
                apps: apps_1500.clone(),
                no_default_blacklist: false,
                use_default_blacklist: false,
            },
        )
        .unwrap();
        assert_eq!(snap.custom_apps.len(), 1500);

        let snap_get = apply_blacklist_action(&data_dir, BlacklistAction::Get).unwrap();
        assert_eq!(snap_get.custom_apps.len(), 1500);

        let disk_after_1500 = RecorderConfig::load(&data_dir).unwrap();
        assert_eq!(
            disk_after_1500.server_url.as_deref(),
            Some("https://heard.example.com")
        );
        assert_eq!(disk_after_1500.auth_token.as_deref(), Some("keep-me"));
        assert!(disk_after_1500.retain_uploaded);

        let huge_apps: Vec<String> = (0..25_000)
            .map(|i| format!("com.example.very.long.bundle.identifier.entry{i:06}"))
            .collect();
        let err = apply_blacklist_action(
            &data_dir,
            BlacklistAction::Set {
                apps: huge_apps,
                no_default_blacklist: false,
                use_default_blacklist: false,
            },
        )
        .expect_err("oversized blacklist must be rejected before writing disk");
        assert!(
            err.to_string().contains("exceeds maximum allowed size"),
            "unexpected error: {err}"
        );

        let disk_after_huge = RecorderConfig::load(&data_dir).unwrap();
        assert_eq!(disk_after_huge.custom_blacklist.len(), 1500);
        let live_after_huge = apply_blacklist_action(&data_dir, BlacklistAction::Get).unwrap();
        assert_eq!(live_after_huge.custom_apps.len(), 1500);

        done.store(true, Ordering::Release);
        server_thread.join().unwrap();
        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn legacy_five_field_config_json_migrates_with_backward_compatible_defaults() {
        let data_dir = temp_data_dir("legacy-5-field");
        let legacy_json = br#"{
            "use_default_blacklist": false,
            "custom_blacklist": ["com.Example.Music"],
            "server_url": "https://heard.example.com",
            "auth_token": "legacy-secret-token",
            "retain_uploaded": true
        }"#;
        fs::write(config_file_path(&data_dir), legacy_json).unwrap();

        let loaded = RecorderConfig::load(&data_dir).unwrap();
        assert!(!loaded.use_default_blacklist);
        assert_eq!(loaded.custom_blacklist, vec!["com.example.music"]);
        assert_eq!(
            loaded.server_url.as_deref(),
            Some("https://heard.example.com")
        );
        assert_eq!(loaded.auth_token.as_deref(), Some("legacy-secret-token"));
        assert!(loaded.retain_uploaded);
        assert!(loaded.auto_detect);
        assert_eq!(loaded.preroll_secs, DEFAULT_PREROLL_SECS);
        assert_eq!(loaded.end_grace_secs, DEFAULT_END_GRACE_SECS);
        assert_eq!(loaded.chunk_secs, DEFAULT_CHUNK_SECS);

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn zero_choice_defaults_and_clear_server_url_roundtrip() {
        let data_dir = temp_data_dir("zero-choice-defaults");
        let missing = RecorderConfig::load(&data_dir).unwrap();
        assert_eq!(missing.server_url.as_deref(), Some(DEFAULT_SERVER_URL));
        assert!(missing.auto_detect);
        assert_eq!(missing.auth_token, None);

        // Empty JSON object inherits zero-choice defaults.
        fs::write(config_file_path(&data_dir), b"{}").unwrap();
        let from_empty = RecorderConfig::load(&data_dir).unwrap();
        assert_eq!(from_empty.server_url.as_deref(), Some(DEFAULT_SERVER_URL));
        assert!(from_empty.auto_detect);

        // Explicit clear_server_url persists null and reloads as None (never reverts to default).
        let mut cleared = from_empty;
        cleared
            .apply_patch(&ConfigPatch {
                clear_server_url: true,
                auto_detect: Some(false),
                ..ConfigPatch::default()
            })
            .unwrap();
        cleared.save(&data_dir).unwrap();
        let reloaded = RecorderConfig::load(&data_dir).unwrap();
        assert_eq!(reloaded.server_url, None);
        assert!(!reloaded.auto_detect);

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn loopback_url_classification_and_token_file_security_checks() {
        for ok in [
            "http://127.0.0.1:8080",
            "http://127.0.0.1",
            "https://127.0.1.1:8443/prefix",
            "http://[::1]:8080",
            "http://localhost:8080",
            "https://LOCALHOST:9000/",
        ] {
            assert!(is_loopback_server_url(ok), "expected loopback for {ok}");
        }
        for bad in [
            "",
            "https://heard.example.com",
            "http://10.0.0.1:8080",
            "http://192.168.1.2:8080",
            "http://100.64.0.5:8080",
            "http://[::2]:8080",
            "http://localhost.evil.com:8080",
            "http://user:pass@127.0.0.1:8080",
        ] {
            assert!(
                !is_loopback_server_url(bad),
                "expected non-loopback for {bad}"
            );
        }

        let dir = temp_data_dir("loopback-token-sec");
        let server_dir = dir.join("server-data");
        let recorder_dir = dir.join("recorder-data");
        fs::create_dir_all(&server_dir).unwrap();
        fs::create_dir_all(&recorder_dir).unwrap();

        let tok_path = server_dir.join(LOOPBACK_TOKEN_FILE_NAME);
        write_atomic_file_with_mode(&tok_path, b"loopback-secret-hex-0123456789\n", Some(0o600))
            .unwrap();

        let env_server = server_dir.display().to_string();
        assert_eq!(
            discover_loopback_auth_token_with_env("http://127.0.0.1:8080", &recorder_dir, |k| {
                (k == "HEARD_DATA_DIR").then(|| env_server.clone())
            })
            .as_deref(),
            Some("loopback-secret-hex-0123456789")
        );

        // Non-loopback URL must NEVER receive a discovered loopback token.
        assert_eq!(
            discover_loopback_auth_token_with_env(
                "https://heard.example.com",
                &recorder_dir,
                |k| (k == "HEARD_DATA_DIR").then(|| env_server.clone()),
            ),
            None
        );

        // Token in recorder_data_dir works without HEARD_DATA_DIR.
        let shared_tok = recorder_dir.join(LOOPBACK_TOKEN_FILE_NAME);
        write_atomic_file_with_mode(&shared_tok, b"shared-dir-token\n", Some(0o600)).unwrap();
        assert_eq!(
            discover_loopback_auth_token_with_env("http://localhost:8080", &recorder_dir, |_| None)
                .as_deref(),
            Some("shared-dir-token")
        );

        // Hermetic discovery via injected env_lookup: default recorder dir discovers
        // default_local_server_data_dir, whereas an isolated recorder_data_dir does not.
        let fake_home = dir.join("fake-home");
        let env_fn = |k: &str| match k {
            "HOME" | "APPDATA" | "USERPROFILE" => Some(fake_home.display().to_string()),
            _ => None,
        };
        let injected_recorder_dir =
            default_recorder_data_dir_with_env(&env_fn).expect("injected recorder dir");
        let injected_server_dir =
            default_local_server_data_dir(&env_fn).expect("injected server dir");
        fs::create_dir_all(&injected_recorder_dir).unwrap();
        fs::create_dir_all(&injected_server_dir).unwrap();
        write_atomic_file_with_mode(
            &injected_server_dir.join(LOOPBACK_TOKEN_FILE_NAME),
            b"hermetic-default-server-tok\n",
            Some(0o600),
        )
        .unwrap();
        assert_eq!(
            discover_loopback_auth_token_with_env(
                "http://127.0.0.1:8080",
                &injected_recorder_dir,
                env_fn,
            )
            .as_deref(),
            Some("hermetic-default-server-tok")
        );
        let isolated_dir = dir.join("isolated-recorder");
        fs::create_dir_all(&isolated_dir).unwrap();
        assert_eq!(
            discover_loopback_auth_token_with_env(
                "http://127.0.0.1:8080",
                &isolated_dir,
                env_fn,
            ),
            None,
            "isolated recorder data dir must not fall back to system default server dir"
        );

        // Reject token containing internal whitespace or control characters.
        write_atomic_file_with_mode(&shared_tok, b"bad token with space\n", Some(0o600)).unwrap();
        assert_eq!(read_verified_loopback_token_file(&shared_tok), None);

        #[cfg(unix)]
        {
            // Reject overly permissive mode (0644).
            write_atomic_file_with_mode(&shared_tok, b"world-readable-tok\n", Some(0o600)).unwrap();
            fs::set_permissions(&shared_tok, fs::Permissions::from_mode(0o644)).unwrap();
            assert_eq!(
                read_verified_loopback_token_file(&shared_tok),
                None,
                "0644 token file must be rejected"
            );

            // Reject symlinks even if target is 0600.
            let link_path = dir.join("link_token");
            std::os::unix::fs::symlink(&tok_path, &link_path).unwrap();
            assert_eq!(
                read_verified_loopback_token_file(&link_path),
                None,
                "symlink token file must be rejected"
            );

            // Reject a writerless FIFO immediately (< 200ms) without blocking.
            let fifo_dir = dir.join("fifo-server-data");
            fs::create_dir_all(&fifo_dir).unwrap();
            let fifo_path = fifo_dir.join(LOOPBACK_TOKEN_FILE_NAME);
            let fifo_cstr = std::ffi::CString::new(fifo_path.as_os_str().as_encoded_bytes())
                .expect("fifo path without interior NUL");
            // SAFETY: `fifo_cstr` is a valid NUL-terminated path for POSIX `mkfifo`.
            let rc = unsafe { libc::mkfifo(fifo_cstr.as_ptr(), 0o600) };
            assert_eq!(
                rc,
                0,
                "mkfifo failed: {}",
                io::Error::last_os_error()
            );

            let t0 = Instant::now();
            assert_eq!(
                read_verified_loopback_token_file(&fifo_path),
                None,
                "FIFO token file must be rejected"
            );
            assert!(
                t0.elapsed() < Duration::from_millis(200),
                "read_verified_loopback_token_file blocked on FIFO for {:?}",
                t0.elapsed()
            );

            // Ensure discovery skips a FIFO candidate and falls through to a valid token immediately.
            let fifo_env = fifo_dir.display().to_string();
            let fallback_recorder_dir = dir.join("fifo-fallback-recorder");
            fs::create_dir_all(&fallback_recorder_dir).unwrap();
            write_atomic_file_with_mode(
                &fallback_recorder_dir.join(LOOPBACK_TOKEN_FILE_NAME),
                b"fallback-after-fifo-tok\n",
                Some(0o600),
            )
            .unwrap();
            let t1 = Instant::now();
            assert_eq!(
                discover_loopback_auth_token_with_env(
                    "http://127.0.0.1:8080",
                    &fallback_recorder_dir,
                    |k| (k == "HEARD_DATA_DIR").then(|| fifo_env.clone()),
                )
                .as_deref(),
                Some("fallback-after-fifo-tok")
            );
            assert!(
                t1.elapsed() < Duration::from_millis(200),
                "discover_loopback_auth_token_with_env blocked on FIFO for {:?}",
                t1.elapsed()
            );
        }

        // Cross-CWD discovery: server launched from another directory writes its own ./data/auth_token
        // and mirrors it to default_local_server_data_dir; recorder launched from a different CWD
        // (with no local ./data/auth_token) automatically discovers the mirrored token.
        let cross_home = dir.join("cross-cwd-home");
        let cross_server_cwd = dir.join("cross-server-cwd");
        fs::create_dir_all(cross_server_cwd.join("data")).unwrap();
        write_atomic_file_with_mode(
            &cross_server_cwd.join("data").join(LOOPBACK_TOKEN_FILE_NAME),
            b"cross-cwd-mirrored-token\n",
            Some(0o600),
        )
        .unwrap();
        let cross_env = |k: &str| match k {
            "HOME" | "APPDATA" | "USERPROFILE" => Some(cross_home.display().to_string()),
            _ => None,
        };
        let cross_recorder_dir =
            default_recorder_data_dir_with_env(&cross_env).expect("cross recorder dir");
        let cross_mirror_dir =
            default_local_server_data_dir(&cross_env).expect("cross mirror dir");
        fs::create_dir_all(&cross_recorder_dir).unwrap();
        fs::create_dir_all(&cross_mirror_dir).unwrap();
        write_atomic_file_with_mode(
            &cross_mirror_dir.join(LOOPBACK_TOKEN_FILE_NAME),
            b"cross-cwd-mirrored-token\n",
            Some(0o600),
        )
        .unwrap();
        assert_eq!(
            discover_loopback_auth_token_with_env(
                "http://127.0.0.1:8080",
                &cross_recorder_dir,
                cross_env,
            )
            .as_deref(),
            Some("cross-cwd-mirrored-token")
        );

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn config_validation_rejects_invalid_bounds_and_server_urls_on_load_save_and_patch() {
        let data_dir = temp_data_dir("invalid-config");

        let invalid_cases: Vec<RecorderConfig> = vec![
            RecorderConfig {
                chunk_secs: 0,
                ..RecorderConfig::default()
            },
            RecorderConfig {
                preroll_secs: MAX_PREROLL_SECS + 1,
                ..RecorderConfig::default()
            },
            RecorderConfig {
                end_grace_secs: 0.0,
                ..RecorderConfig::default()
            },
            RecorderConfig {
                end_grace_secs: -5.0,
                ..RecorderConfig::default()
            },
            RecorderConfig {
                end_grace_secs: f64::NAN,
                ..RecorderConfig::default()
            },
            RecorderConfig {
                end_grace_secs: f64::INFINITY,
                ..RecorderConfig::default()
            },
            RecorderConfig {
                server_url: Some("ftp://heard.example.com".to_owned()),
                ..RecorderConfig::default()
            },
            RecorderConfig {
                server_url: Some("http://".to_owned()),
                ..RecorderConfig::default()
            },
            RecorderConfig {
                server_url: Some("https:///only-path".to_owned()),
                ..RecorderConfig::default()
            },
            RecorderConfig {
                server_url: Some("http://:8080".to_owned()),
                ..RecorderConfig::default()
            },
            RecorderConfig {
                server_url: Some("http://bad host:8080".to_owned()),
                ..RecorderConfig::default()
            },
        ];

        for bad in invalid_cases {
            assert!(bad.validate().is_err(), "expected invalid config: {bad:?}");
            assert!(bad.save(&data_dir).is_err(), "save must reject: {bad:?}");
        }

        let valid = RecorderConfig {
            server_url: Some("http://[::1]:8080/base".to_owned()),
            auth_token: Some("super-secret".to_owned()),
            preroll_secs: MAX_PREROLL_SECS,
            chunk_secs: 1,
            end_grace_secs: 0.5,
            ..RecorderConfig::default()
        };
        valid.save(&data_dir).unwrap();
        #[cfg(unix)]
        {
            let mode = fs::metadata(config_file_path(&data_dir))
                .unwrap()
                .permissions()
                .mode()
                & 0o777;
            assert_eq!(mode, 0o600, "config.json must keep 0600 permissions");
        }

        fs::write(
            config_file_path(&data_dir),
            br#"{"chunk_secs": 0, "server_url": "http://127.0.0.1:8080"}"#,
        )
        .unwrap();
        assert!(RecorderConfig::load(&data_dir).is_err());

        let mut cfg = valid.clone();
        assert!(
            cfg.apply_patch(&ConfigPatch {
                server_url: Some("https://new.example.com".to_owned()),
                clear_server_url: true,
                ..ConfigPatch::default()
            })
            .is_err()
        );
        assert!(
            cfg.apply_patch(&ConfigPatch {
                auth_token: Some("tok".to_owned()),
                clear_auth_token: true,
                ..ConfigPatch::default()
            })
            .is_err()
        );
        assert!(
            cfg.apply_patch(&ConfigPatch {
                chunk_secs: Some(30),
                preroll_secs: Some(61),
                ..ConfigPatch::default()
            })
            .is_err()
        );
        assert_eq!(cfg, valid);

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn config_snapshot_redacts_auth_token() {
        let cfg = RecorderConfig {
            server_url: Some("https://heard.example.com".to_owned()),
            auth_token: Some("top-secret-bearer-token-xyz".to_owned()),
            auto_detect: true,
            preroll_secs: 12,
            end_grace_secs: 20.5,
            chunk_secs: 45,
            ..RecorderConfig::default()
        };

        let snap = cfg.snapshot();
        assert!(snap.auth_token_configured);
        let serialized = serde_json::to_string(&snap).unwrap();
        assert!(
            !serialized.contains("top-secret-bearer-token-xyz"),
            "ConfigSnapshot JSON must never leak raw auth_token"
        );
        assert!(serialized.contains("\"auth_token_configured\":true"));

        let no_token = RecorderConfig::default().snapshot();
        assert!(!no_token.auth_token_configured);
    }

    #[test]
    fn daemon_runtime_config_falls_back_to_persisted_and_tracks_hot_reload_effects() {
        let data_dir = temp_data_dir("daemon-runtime-cfg");
        let initial = RecorderConfig {
            server_url: Some("http://127.0.0.1:8080".to_owned()),
            auth_token: Some("tok-1".to_owned()),
            retain_uploaded: true,
            auto_detect: true,
            preroll_secs: 15,
            end_grace_secs: 25.0,
            chunk_secs: 90,
            ..RecorderConfig::default()
        };
        initial.save(&data_dir).unwrap();

        let runtime = ResolvedRuntimeArgs::from_cli_with_env(
            Some(data_dir.clone()),
            None,
            None,
            false,
            |_| None,
        )
        .unwrap();

        let cfg_default =
            DaemonRuntimeConfig::from_runtime(&runtime, DaemonCliOverrides::default()).unwrap();
        assert_eq!(cfg_default.effective, initial);

        let mut cfg_overridden = DaemonRuntimeConfig::from_runtime(
            &runtime,
            DaemonCliOverrides {
                chunk_secs: Some(30),
                auto_detect: Some(false),
                preroll_secs: Some(5),
                end_grace_secs: Some(8.0),
                retain_uploaded: Some(false),
            },
        )
        .unwrap();
        assert_eq!(cfg_overridden.effective.chunk_secs, 30);
        assert!(!cfg_overridden.effective.auto_detect);
        assert_eq!(cfg_overridden.effective.preroll_secs, 5);
        assert_eq!(cfg_overridden.effective.end_grace_secs, 8.0);
        assert!(!cfg_overridden.effective.retain_uploaded);

        let effects = cfg_overridden
            .apply_live_patch(
                &data_dir,
                &ConfigPatch {
                    clear_server_url: true,
                    auto_detect: Some(true),
                    end_grace_secs: Some(12.0),
                    ..ConfigPatch::default()
                },
            )
            .unwrap();
        assert!(effects.uploader_changed);
        assert!(effects.detector_changed);
        assert!(effects.standby_changed);
        assert_eq!(cfg_overridden.effective.server_url, None);
        assert_eq!(cfg_overridden.effective.auth_token, None);
        assert!(cfg_overridden.effective.auto_detect);
        assert_eq!(cfg_overridden.effective.end_grace_secs, 12.0);
        assert_eq!(cfg_overridden.effective.chunk_secs, 30);

        let reloaded_disk = RecorderConfig::load(&data_dir).unwrap();
        assert_eq!(reloaded_disk.server_url, None);
        assert_eq!(reloaded_disk.auth_token, None);
        assert!(reloaded_disk.auto_detect);
        assert_eq!(reloaded_disk.end_grace_secs, 12.0);
        assert_eq!(reloaded_disk.chunk_secs, 90);

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn cli_parses_config_subcommands_and_daemon_optional_overrides() {
        let get_cli = Cli::try_parse_from([
            "heard-recorder",
            "--data-dir",
            "/tmp/d",
            "config",
            "get",
            "--json",
        ])
        .unwrap();
        assert!(get_cli.json);
        assert!(matches!(
            get_cli.command,
            Commands::Config {
                action: ConfigAction::Get
            }
        ));

        let set_cli = Cli::try_parse_from([
            "heard-recorder",
            "config",
            "set",
            "--server-url",
            "https://heard.example.com",
            "--auth-token",
            "tok-secret",
            "--retain-uploaded",
            "true",
            "--auto-detect",
            "true",
            "--preroll-secs",
            "15",
            "--end-grace-secs",
            "20.5",
            "--chunk-secs",
            "45",
            "--json",
        ])
        .unwrap();
        assert_eq!(
            set_cli.server_url.as_deref(),
            Some("https://heard.example.com")
        );
        assert_eq!(set_cli.auth_token.as_deref(), Some("tok-secret"));
        match set_cli.command {
            Commands::Config {
                action:
                    ConfigAction::Set {
                        clear_server_url,
                        clear_auth_token,
                        retain_uploaded,
                        auto_detect,
                        preroll_secs,
                        end_grace_secs,
                        chunk_secs,
                        ..
                    },
            } => {
                assert!(!clear_server_url);
                assert!(!clear_auth_token);
                assert_eq!(retain_uploaded, Some(true));
                assert_eq!(auto_detect, Some(true));
                assert_eq!(preroll_secs, Some(15));
                assert_eq!(end_grace_secs, Some(20.5));
                assert_eq!(chunk_secs, Some(45));
            }
            _ => panic!("expected Config Set"),
        }

        let clear_cli = Cli::try_parse_from([
            "heard-recorder",
            "config",
            "set",
            "--clear-server-url",
            "--clear-auth-token",
        ])
        .unwrap();
        match clear_cli.command {
            Commands::Config {
                action:
                    ConfigAction::Set {
                        clear_server_url,
                        clear_auth_token,
                        ..
                    },
            } => {
                assert!(clear_server_url);
                assert!(clear_auth_token);
            }
            _ => panic!("expected Config Set"),
        }

        let daemon_bare = Cli::try_parse_from(["heard-recorder", "daemon"]).unwrap();
        match daemon_bare.command {
            Commands::Daemon {
                chunk_secs,
                auto_detect,
                preroll_secs,
                end_grace_secs,
                retain_uploaded,
                ..
            } => {
                assert_eq!(chunk_secs, None);
                assert_eq!(auto_detect, None);
                assert_eq!(preroll_secs, None);
                assert_eq!(end_grace_secs, None);
                assert_eq!(retain_uploaded, None);
            }
            _ => panic!("expected Daemon"),
        }

        let daemon_override = Cli::try_parse_from([
            "heard-recorder",
            "daemon",
            "--auto-detect=false",
            "--retain-uploaded=false",
            "--end-grace-secs",
            "12.5",
        ])
        .unwrap();
        match daemon_override.command {
            Commands::Daemon {
                auto_detect,
                retain_uploaded,
                end_grace_secs,
                ..
            } => {
                assert_eq!(auto_detect, Some(false));
                assert_eq!(retain_uploaded, Some(false));
                assert_eq!(end_grace_secs, Some(12.5));
            }
            _ => panic!("expected Daemon"),
        }
    }

    #[test]
    fn offline_config_get_and_set_persist_and_clear_fields() {
        let data_dir = temp_data_dir("offline-config");

        let initial = apply_config_get(&data_dir).unwrap();
        assert_eq!(initial.server_url.as_deref(), Some(DEFAULT_SERVER_URL));
        assert!(!initial.auth_token_configured);
        assert!(initial.auto_detect);
        assert_eq!(initial.preroll_secs, DEFAULT_PREROLL_SECS);
        assert_eq!(initial.end_grace_secs, DEFAULT_END_GRACE_SECS);
        assert_eq!(initial.chunk_secs, DEFAULT_CHUNK_SECS);

        let updated = apply_config_set(
            &data_dir,
            ConfigPatch {
                server_url: Some("http://127.0.0.1:8080".to_owned()),
                auth_token: Some("offline-secret".to_owned()),
                retain_uploaded: Some(true),
                auto_detect: Some(true),
                preroll_secs: Some(20),
                end_grace_secs: Some(30.0),
                chunk_secs: Some(45),
                ..ConfigPatch::default()
            },
        )
        .unwrap();
        assert_eq!(
            updated.server_url.as_deref(),
            Some("http://127.0.0.1:8080")
        );
        assert!(updated.auth_token_configured);
        assert!(updated.retain_uploaded);
        assert!(updated.auto_detect);
        assert_eq!(updated.preroll_secs, 20);
        assert_eq!(updated.end_grace_secs, 30.0);
        assert_eq!(updated.chunk_secs, 45);

        let cleared = apply_config_set(
            &data_dir,
            ConfigPatch {
                clear_server_url: true,
                clear_auth_token: true,
                ..ConfigPatch::default()
            },
        )
        .unwrap();
        assert_eq!(cleared.server_url, None);
        assert!(!cleared.auth_token_configured);
        assert_eq!(cleared.chunk_secs, 45);

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[cfg(unix)]
    #[test]
    fn live_config_ipc_roundtrips_hot_reloads_and_redacts_token_on_wire() {
        let data_dir = temp_data_dir("ipc-config");
        let server = ControlServer::bind(&data_dir).unwrap();
        let sock_path = server.socket_path().to_path_buf();

        let done = Arc::new(AtomicBool::new(false));
        let done_bg = Arc::clone(&done);
        let dir_bg = data_dir.clone();

        let server_thread = thread::spawn(move || {
            let runtime = ResolvedRuntimeArgs::from_cli_with_env(
                Some(dir_bg.clone()),
                None,
                None,
                false,
                |_| None,
            )
            .unwrap();
            let mut runtime_cfg =
                DaemonRuntimeConfig::from_runtime(&runtime, DaemonCliOverrides::default()).unwrap();
            let mut reload_count = 0usize;

            while !done_bg.load(Ordering::Acquire) {
                let _ = server.poll_wait(Duration::from_millis(20), |req| match req {
                    ControlRequest::Status => ControlResponse {
                        ok: true,
                        error: None,
                        status: Some(RecorderStatus {
                            state: "idle".to_owned(),
                            active_meeting_app: None,
                            recording_duration_sec: 0.0,
                            outbox_pending: 0,
                            outbox_failed: 0,
                            server_configured: runtime_cfg.effective.server_url.is_some(),
                            active_upload: None,
                            outbox_last_error: None,
                            last_uploaded_session_id: None,
                            last_uploaded_job_id: None,
                        }),
                        blacklist: None,
                        whitelist: None,
                        config: None,
                        session_client_id: None,
                        message: None,
                        warnings: Vec::new(),
                    },
                    ControlRequest::ConfigGet => ControlResponse {
                        ok: true,
                        error: None,
                        status: None,
                        blacklist: None,
                        whitelist: None,
                        config: Some(runtime_cfg.snapshot()),
                        session_client_id: None,
                        message: None,
                        warnings: Vec::new(),
                    },
                    ControlRequest::ConfigSet(patch) => {
                        match runtime_cfg.apply_live_patch(&dir_bg, &patch) {
                            Ok(effects) => {
                                if effects.uploader_changed
                                    || effects.detector_changed
                                    || effects.standby_changed
                                {
                                    reload_count += 1;
                                }
                                ControlResponse {
                                    ok: true,
                                    error: None,
                                    status: None,
                                    blacklist: None,
                                    whitelist: None,
                                    config: Some(runtime_cfg.snapshot()),
                                    session_client_id: None,
                                    message: Some(format!("reloaded:{reload_count}")),
                                    warnings: Vec::new(),
                                }
                            }
                            Err(err) => ControlResponse::err(format!("{err:#}")),
                        }
                    }
                    _ => ControlResponse::err("unexpected"),
                });
            }
            reload_count
        });

        let st_before = send_control_request(&data_dir, &ControlRequest::Status)
            .unwrap()
            .status
            .unwrap();
        assert!(st_before.server_configured);

        let snap = apply_config_set(
            &data_dir,
            ConfigPatch {
                server_url: Some("https://heard.live.test".to_owned()),
                auth_token: Some("live-wire-secret-999".to_owned()),
                auto_detect: Some(true),
                preroll_secs: Some(15),
                end_grace_secs: Some(18.0),
                chunk_secs: Some(30),
                retain_uploaded: Some(true),
                ..ConfigPatch::default()
            },
        )
        .unwrap();
        assert_eq!(snap.server_url.as_deref(), Some("https://heard.live.test"));
        assert!(snap.auth_token_configured);
        assert!(snap.auto_detect);
        assert_eq!(snap.preroll_secs, 15);
        assert_eq!(snap.end_grace_secs, 18.0);
        assert_eq!(snap.chunk_secs, 30);

        let mut raw_stream = UnixStream::connect(&sock_path).unwrap();
        raw_stream
            .write_all(b"{\"cmd\":\"config_get\"}\n")
            .unwrap();
        raw_stream.flush().unwrap();
        let raw_line = read_ipc_line_bounded(&raw_stream, MAX_IPC_MESSAGE_BYTES).unwrap();
        assert!(!raw_line.contains("live-wire-secret-999"));
        assert!(raw_line.contains("\"auth_token_configured\":true"));

        let st_after = send_control_request(&data_dir, &ControlRequest::Status)
            .unwrap()
            .status
            .unwrap();
        assert!(st_after.server_configured);

        let mut bad_stream = UnixStream::connect(&sock_path).unwrap();
        bad_stream
            .write_all(b"{\"cmd\":\"config_set\",\"chunk_secs\":0}\n")
            .unwrap();
        bad_stream.flush().unwrap();
        let bad_resp: ControlResponse =
            serde_json::from_str(read_ipc_line_bounded(&bad_stream, MAX_IPC_MESSAGE_BYTES).unwrap().trim())
                .unwrap();
        assert!(!bad_resp.ok);
        assert_eq!(apply_config_get(&data_dir).unwrap().chunk_secs, 30);

        done.store(true, Ordering::Release);
        let reloads = server_thread.join().unwrap();
        assert_eq!(reloads, 1);

        let persisted = RecorderConfig::load(&data_dir).unwrap();
        assert_eq!(
            persisted.server_url.as_deref(),
            Some("https://heard.live.test")
        );
        assert_eq!(
            persisted.auth_token.as_deref(),
            Some("live-wire-secret-999")
        );

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn cross_origin_auth_token_safety_rejects_reuse_and_clears_with_server_url() {
        let data_dir = temp_data_dir("cross-origin-config-set");
        let mut cfg = RecorderConfig {
            server_url: Some("http://127.0.0.1:8080".to_owned()),
            auth_token: Some("secret-token-a".to_owned()),
            ..RecorderConfig::default()
        };
        cfg.save(&data_dir).unwrap();

        assert!(
            cfg.apply_patch(&ConfigPatch {
                server_url: Some("http://127.0.0.1:9090".to_owned()),
                ..ConfigPatch::default()
            })
            .is_err(),
            "changing server_url without updating or clearing auth_token must fail"
        );
        assert_eq!(cfg.server_url.as_deref(), Some("http://127.0.0.1:8080"));
        assert_eq!(cfg.auth_token.as_deref(), Some("secret-token-a"));

        cfg.apply_patch(&ConfigPatch {
            server_url: Some("HTTP://127.0.0.1:8080/".to_owned()),
            ..ConfigPatch::default()
        })
        .unwrap();
        assert_eq!(cfg.auth_token.as_deref(), Some("secret-token-a"));

        assert!(
            cfg.apply_patch(&ConfigPatch {
                clear_server_url: true,
                auth_token: Some("orphan-token".to_owned()),
                ..ConfigPatch::default()
            })
            .is_err(),
            "cannot set auth_token while clearing server_url"
        );

        cfg.apply_patch(&ConfigPatch {
            clear_server_url: true,
            ..ConfigPatch::default()
        })
        .unwrap();
        assert_eq!(cfg.server_url, None);
        assert_eq!(
            cfg.auth_token, None,
            "clearing server_url must also clear auth_token"
        );

        cfg.apply_patch(&ConfigPatch {
            server_url: Some("https://server-b.example.com".to_owned()),
            ..ConfigPatch::default()
        })
        .unwrap();
        assert_eq!(cfg.auth_token, None);

        RecorderConfig {
            server_url: Some("http://disk-server.example.com:8080".to_owned()),
            auth_token: Some("disk-tok".to_owned()),
            ..RecorderConfig::default()
        }
        .save(&data_dir)
        .unwrap();

        let runtime_overridden = ResolvedRuntimeArgs::from_cli_with_env(
            Some(data_dir.clone()),
            Some("http://live-override.example.com:9090".to_owned()),
            Some("live-tok".to_owned()),
            false,
            |_| None,
        )
        .unwrap();
        let mut live_cfg =
            DaemonRuntimeConfig::from_runtime(&runtime_overridden, DaemonCliOverrides::default())
                .unwrap();

        let err = live_cfg
            .apply_live_patch(
                &data_dir,
                &ConfigPatch {
                    auth_token: Some("leaked-tok".to_owned()),
                    ..ConfigPatch::default()
                },
            )
            .expect_err("token-only update across divergent disk vs live server_url must fail");
        assert!(err.to_string().contains("token-only update"));

        live_cfg
            .apply_live_patch(
                &data_dir,
                &ConfigPatch {
                    server_url: Some("https://unified.example.com".to_owned()),
                    auth_token: Some("unified-tok".to_owned()),
                    ..ConfigPatch::default()
                },
            )
            .unwrap();
        assert_eq!(
            live_cfg.effective.server_url.as_deref(),
            Some("https://unified.example.com")
        );
        assert_eq!(live_cfg.effective.auth_token.as_deref(), Some("unified-tok"));

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn url_validation_handles_case_insensitive_scheme_and_rejects_unsafe_components() {
        for valid in [
            "http://127.0.0.1:8080",
            "HTTP://EXAMPLE.COM:8080/base",
            "HTTPS://[::1]:8443/api",
            "Https://heard.example.com",
        ] {
            validate_server_url(valid).unwrap_or_else(|e| panic!("expected valid {valid}: {e}"));
        }

        let long_url = format!("https://example.com/{}", "a".repeat(MAX_SERVER_URL_BYTES));
        for bad in [
            "http://user:superpass@example.com:8080",
            "https://example.com/ingest?api_key=secret123",
            "https://example.com/ingest#fragsecret",
            "http://example.com:0",
            "http://example.com:70000",
            "http://example.com:notaport",
            "http://[::1]:99999",
            "http://[bad",
            "http://foo]bar",
            "ftp://example.com",
            "http://example.com\nX-Injected: 1",
            long_url.as_str(),
        ] {
            let err = validate_server_url(bad).expect_err(&format!("expected invalid URL: {bad}"));
            let msg = err.to_string();
            assert!(!msg.contains("superpass"), "error must not echo raw URL: {msg}");
            assert!(!msg.contains("secret123"), "error must not echo raw URL: {msg}");
            assert!(!msg.contains("fragsecret"), "error must not echo raw URL: {msg}");
        }
    }

    #[test]
    fn offline_config_set_repairs_broken_config_and_serializes_concurrent_writers() {
        let data_dir = temp_data_dir("repair-and-lock");
        fs::write(
            config_file_path(&data_dir),
            br#"{"chunk_secs": 0, "server_url": "ftp://broken.invalid", "preroll_secs": 10}"#,
        )
        .unwrap();
        assert!(RecorderConfig::load(&data_dir).is_err());

        let repaired = apply_config_set(
            &data_dir,
            ConfigPatch {
                chunk_secs: Some(60),
                clear_server_url: true,
                ..ConfigPatch::default()
            },
        )
        .unwrap();
        assert_eq!(repaired.chunk_secs, 60);
        assert_eq!(repaired.server_url, None);
        assert!(RecorderConfig::load(&data_dir).is_ok());

        let handles: Vec<_> = (0..8)
            .map(|i| {
                let dir = data_dir.clone();
                thread::spawn(move || {
                    apply_blacklist_action(
                        &dir,
                        BlacklistAction::Add {
                            apps: vec![format!("com.concurrent.app{i}")],
                        },
                    )
                    .unwrap();
                })
            })
            .collect();
        for h in handles {
            h.join().unwrap();
        }
        let final_cfg = RecorderConfig::load(&data_dir).unwrap();
        assert_eq!(final_cfg.custom_blacklist.len(), 8);

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn debug_impls_redact_auth_token_and_snapshot_reflects_blacklist_overrides_and_ipc_bounds() {
        let secret = "ultra-secret-bearer-token-42";
        let cfg = RecorderConfig {
            server_url: Some("https://heard.example.com".to_owned()),
            auth_token: Some(secret.to_owned()),
            use_default_blacklist: true,
            custom_blacklist: vec!["com.disk.app".to_owned()],
            ..RecorderConfig::default()
        };
        let patch = ConfigPatch {
            auth_token: Some(secret.to_owned()),
            ..ConfigPatch::default()
        };
        let runtime = ResolvedRuntimeArgs {
            data_dir: PathBuf::from("/tmp/heard-debug"),
            server_url: cfg.server_url.clone(),
            auth_token: cfg.auth_token.clone(),
            server_url_from_startup: false,
            auth_token_from_startup: false,
            persisted_config: cfg.clone(),
            json: false,
        };

        for dbg in [format!("{cfg:?}"), format!("{patch:?}"), format!("{runtime:?}")] {
            assert!(!dbg.contains(secret), "Debug leaked auth_token: {dbg}");
            assert!(dbg.contains("[REDACTED]"), "Debug missing redaction marker: {dbg}");
        }

        let snap = cfg.snapshot_with_blacklist_overrides(&["com.cli.extra".to_owned()], true);
        assert!(!snap.use_default_blacklist);
        assert_eq!(
            snap.custom_blacklist,
            vec!["com.cli.extra".to_owned(), "com.disk.app".to_owned()]
        );

        let huge_cfg = RecorderConfig {
            custom_blacklist: (0..25_000)
                .map(|i| format!("com.example.oversized.bundle.identifier{i:06}"))
                .collect(),
            ..RecorderConfig::default()
        };
        assert!(
            validate_config_ipc_bounds(&huge_cfg.snapshot()).is_err(),
            "oversized ConfigSnapshot response must be rejected before committing"
        );
    }

    #[cfg(unix)]
    #[test]
    fn poll_wait_cancellable_rejects_mutating_requests_during_shutdown() {
        let data_dir = temp_data_dir("shutdown-reject");
        let server = ControlServer::bind(&data_dir).unwrap();
        let sock_path = server.socket_path().to_path_buf();

        let mut status_client = UnixStream::connect(&sock_path).unwrap();
        status_client.write_all(b"{\"cmd\":\"status\"}\n").unwrap();
        status_client.flush().unwrap();
        thread::sleep(Duration::from_millis(30));

        let mut mutating_client = UnixStream::connect(&sock_path).unwrap();
        let payload = serde_json::to_vec(&ControlRequest::ConfigSet(ConfigPatch {
            chunk_secs: Some(30),
            ..ConfigPatch::default()
        }))
        .unwrap();
        mutating_client.write_all(&payload).unwrap();
        mutating_client.write_all(b"\n").unwrap();
        mutating_client.flush().unwrap();
        thread::sleep(Duration::from_millis(30));

        let stop = AtomicBool::new(false);
        let mut config_set_handler_called = false;

        let handled = server.poll_wait_cancellable(Duration::from_millis(50), &stop, |req| {
            stop.store(true, Ordering::Release);
            match req {
                ControlRequest::ConfigSet(_) => {
                    config_set_handler_called = true;
                    ControlResponse::err("unexpected")
                }
                _ => ControlResponse {
                    ok: true,
                    error: None,
                    status: Some(RecorderStatus {
                        state: "idle".to_owned(),
                        active_meeting_app: None,
                        recording_duration_sec: 0.0,
                        outbox_pending: 0,
                        outbox_failed: 0,
                        server_configured: false,
                        active_upload: None,
                        outbox_last_error: None,
                        last_uploaded_session_id: None,
                        last_uploaded_job_id: None,
                    }),
                    blacklist: None,
                    whitelist: None,
                    config: None,
                    session_client_id: None,
                    message: None,
                    warnings: Vec::new(),
                },
            }
        });
        assert!(handled);
        assert!(
            !config_set_handler_called,
            "queued ConfigSet must be rejected once stop_requested becomes true"
        );

        let mut_line = read_ipc_line_bounded(&mutating_client, MAX_IPC_MESSAGE_BYTES).unwrap();
        let mut_resp: ControlResponse = serde_json::from_str(mut_line.trim()).unwrap();
        assert!(!mut_resp.ok);
        assert_eq!(mut_resp.error.as_deref(), Some("daemon is shutting down"));

        let mut start_handler_ran = false;
        let stop_true = AtomicBool::new(true);
        assert!(!server.poll_wait_cancellable(Duration::from_millis(10), &stop_true, |_| {
            start_handler_ran = true;
            ControlResponse::err("must not run")
        }));
        assert!(!start_handler_ran);

        drop(server);
        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn windows_control_pipe_name_is_deterministic_normalized_and_isolated() {
        let pipe_a = control_pipe_name(Path::new(r"C:\Users\Alice\AppData\Roaming\heard"));
        let pipe_a_alt = control_pipe_name(Path::new(r"c:/users/alice/appdata/roaming/heard/"));
        let pipe_a_ext = control_pipe_name(Path::new(r"\\?\C:\Users\Alice\AppData\Roaming\heard\"));
        let pipe_b = control_pipe_name(Path::new(r"C:\Users\Bob\AppData\Roaming\heard"));

        assert!(pipe_a.starts_with(r"\\.\pipe\heard-recorder-"));
        assert_eq!(pipe_a.len(), r"\\.\pipe\heard-recorder-".len() + 32);
        assert_eq!(pipe_a, pipe_a_alt);
        assert_eq!(pipe_a, pipe_a_ext);
        assert_ne!(pipe_a, pipe_b);
    }

    #[test]
    fn custom_windows_full_path_blacklist_normalizes_and_removes_consistently() {
        let data_dir = temp_data_dir("win-path-blacklist");
        let snap = apply_blacklist_action(
            &data_dir,
            BlacklistAction::Add {
                apps: vec![r"C:\Program Files\MyApp\MusicPlayer.exe".to_owned()],
            },
        )
        .unwrap();
        assert_eq!(snap.custom_apps, vec!["musicplayer.exe".to_owned()]);

        let cfg = RecorderConfig::load(&data_dir).unwrap();
        let bl = cfg.to_blacklist_config(&[], false);
        assert!(bl.is_blacklisted("MusicPlayer.exe"));
        assert!(bl.is_blacklisted(r"C:\Program Files\MyApp\MusicPlayer.exe"));

        let removed = apply_blacklist_action(
            &data_dir,
            BlacklistAction::Remove {
                apps: vec![r"D:\Other\MusicPlayer.exe".to_owned()],
            },
        )
        .unwrap();
        assert!(removed.custom_apps.is_empty());
        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn whitelist_and_builtin_override_cli_actions_persist_and_reload_cleanly() {
        let data_dir = temp_data_dir("whitelist-cli");

        let initial = apply_whitelist_action(&data_dir, WhitelistAction::Get).unwrap();
        assert!(initial.use_builtin_meeting_apps);
        assert_eq!(
            initial.whitelist_trigger_hold_secs,
            DEFAULT_WHITELIST_TRIGGER_HOLD_SECS
        );
        assert!(initial.builtin_apps.contains(&"discord".to_owned()));
        assert!(initial.builtin_apps.contains(&"welink".to_owned()));
        assert!(initial.builtin_apps.contains(&"jd_me".to_owned()));

        let added = apply_whitelist_action(
            &data_dir,
            WhitelistAction::Add {
                apps: vec!["com.Example.Meet".to_owned(), "CustomCall.exe".to_owned()],
            },
        )
        .unwrap();
        assert_eq!(added.custom_apps, vec!["com.example.meet", "customcall.exe"]);

        let disabled_wl = apply_whitelist_action(
            &data_dir,
            WhitelistAction::DisableBuiltin {
                apps: vec!["Discord".to_owned()],
            },
        )
        .unwrap();
        assert_eq!(disabled_wl.disabled_builtin_apps, vec!["discord"]);
        assert!(!disabled_wl.effective_builtin_apps.contains(&"discord".to_owned()));

        let reenabled_wl = apply_whitelist_action(
            &data_dir,
            WhitelistAction::EnableBuiltin {
                apps: vec!["discord".to_owned()],
            },
        )
        .unwrap();
        assert!(reenabled_wl.disabled_builtin_apps.is_empty());
        assert!(reenabled_wl.effective_builtin_apps.contains(&"discord".to_owned()));

        let after_set = apply_whitelist_action(
            &data_dir,
            WhitelistAction::Set {
                apps: vec!["com.only.one".to_owned()],
                no_builtin_meeting_apps: true,
                use_builtin_meeting_apps: false,
                hold_secs: Some(3),
            },
        )
        .unwrap();
        assert!(!after_set.use_builtin_meeting_apps);
        assert_eq!(after_set.whitelist_trigger_hold_secs, 3);
        assert_eq!(after_set.custom_apps, vec!["com.only.one"]);
        assert!(after_set.effective_builtin_apps.is_empty());

        let bl_dis = apply_blacklist_action(
            &data_dir,
            BlacklistAction::DisableBuiltin {
                apps: vec!["com.spotify.client".to_owned()],
            },
        )
        .unwrap();
        assert_eq!(bl_dis.disabled_builtin_apps, vec!["com.spotify.client"]);
        assert!(!bl_dis.effective_apps.contains(&"com.spotify.client".to_owned()));

        let bl_en = apply_blacklist_action(
            &data_dir,
            BlacklistAction::EnableBuiltin {
                apps: vec!["com.spotify.client".to_owned()],
            },
        )
        .unwrap();
        assert!(bl_en.disabled_builtin_apps.is_empty());
        assert!(bl_en.effective_apps.contains(&"com.spotify.client".to_owned()));

        let parsed = Cli::try_parse_from([
            "heard-recorder",
            "whitelist",
            "set",
            "com.example.meet",
            "--hold-secs",
            "2",
            "--no-builtin-meeting-apps",
        ])
        .unwrap();
        assert!(matches!(
            parsed.command,
            Commands::Whitelist {
                action: WhitelistAction::Set {
                    hold_secs: Some(2),
                    no_builtin_meeting_apps: true,
                    ..
                }
            }
        ));

        let parsed_cfg = Cli::try_parse_from([
            "heard-recorder",
            "config",
            "set",
            "--use-builtin-meeting-apps",
            "false",
            "--whitelist-hold-secs",
            "4",
        ])
        .unwrap();
        assert!(matches!(
            parsed_cfg.command,
            Commands::Config {
                action: ConfigAction::Set {
                    use_builtin_meeting_apps: Some(false),
                    whitelist_hold_secs: Some(4),
                    ..
                }
            }
        ));

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn unknown_builtin_keys_and_oversized_combined_lists_are_rejected_cleanly() {
        let data_dir = temp_data_dir("builtin-keys-and-combined-size");

        // Unknown built-in meeting keys (e.g. discord.exe instead of family key "discord") must error.
        let err = apply_whitelist_action(
            &data_dir,
            WhitelistAction::DisableBuiltin {
                apps: vec!["discord.exe".to_owned()],
            },
        )
        .unwrap_err();
        assert!(
            err.to_string().contains("unknown built-in meeting app key"),
            "unexpected error: {err:#}"
        );
        let err_en = apply_whitelist_action(
            &data_dir,
            WhitelistAction::EnableBuiltin {
                apps: vec!["discord.exe".to_owned()],
            },
        )
        .unwrap_err();
        assert!(err_en
            .to_string()
            .contains("unknown built-in meeting app key"));

        // Unknown built-in blacklist identifiers must also error cleanly.
        let bl_err = apply_blacklist_action(
            &data_dir,
            BlacklistAction::DisableBuiltin {
                apps: vec!["com.example.not_builtin".to_owned()],
            },
        )
        .unwrap_err();
        assert!(
            bl_err
                .to_string()
                .contains("unknown built-in exclusion app identifier"),
            "unexpected error: {bl_err:#}"
        );

        // Combined blacklist + whitelist exceeding ConfigGet IPC margin must be rejected before write.
        let big_blacklist: Vec<String> = (0..1_600)
            .map(|i| {
                format!(
                    "com.example.very.long.blacklist.identifier.{i:04}.{}",
                    "x".repeat(200)
                )
            })
            .collect();
        apply_blacklist_action(
            &data_dir,
            BlacklistAction::Set {
                apps: big_blacklist.clone(),
                no_default_blacklist: false,
                use_default_blacklist: false,
            },
        )
        .unwrap();

        let big_whitelist: Vec<String> = (0..2_200)
            .map(|i| {
                format!(
                    "com.example.very.long.whitelist.identifier.{i:04}.{}",
                    "y".repeat(200)
                )
            })
            .collect();
        let combined_err = apply_whitelist_action(
            &data_dir,
            WhitelistAction::Set {
                apps: big_whitelist,
                no_builtin_meeting_apps: false,
                use_builtin_meeting_apps: false,
                hold_secs: None,
            },
        )
        .unwrap_err();
        assert!(
            combined_err.to_string().contains("exceeds maximum allowed size"),
            "oversized combined config must fail cleanly: {combined_err:#}"
        );

        // Config on disk must remain intact and valid after rejection.
        let persisted = RecorderConfig::load(&data_dir).unwrap();
        assert_eq!(persisted.custom_blacklist.len(), 1_600);
        assert!(persisted.meeting_whitelist.is_empty());

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[cfg(unix)]
    #[test]
    fn apply_config_set_with_warning_preserves_snapshot_and_surfaces_runtime_warning() {
        let data_dir = temp_data_dir("cw");
        let server = ControlServer::bind(&data_dir).unwrap();
        let stop = Arc::new(AtomicBool::new(false));
        let stop_bg = Arc::clone(&stop);
        let dir_bg = data_dir.clone();

        let worker = thread::spawn(move || {
            let mut count = 0usize;
            while !stop_bg.load(Ordering::Acquire) {
                server.poll_once(|req| match req {
                    ControlRequest::ConfigSet(patch) => {
                        count += 1;
                        let mut cfg = RecorderConfig::load(&dir_bg).unwrap_or_default();
                        cfg.apply_patch(&patch).unwrap();
                        cfg.save(&dir_bg).unwrap();
                        let (message, warnings) = match count {
                            1 => (
                                CONFIG_UPDATED_MESSAGE.to_owned(),
                                vec![
                                    "failed to start standby pre-roll capture: mic denied"
                                        .to_owned(),
                                ],
                            ),
                            2 => (
                                "config updated, but ignored message text".to_owned(),
                                Vec::new(),
                            ),
                            _ => (
                                CONFIG_UPDATED_MESSAGE.to_owned(),
                                vec![
                                    "failed to reconfigure background uploader: boom".to_owned(),
                                    "failed to restart standby pre-roll capture: mic denied"
                                        .to_owned(),
                                ],
                            ),
                        };
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: None,
                            whitelist: None,
                            config: Some(cfg.snapshot()),
                            session_client_id: None,
                            message: Some(message),
                            warnings,
                        }
                    }
                    _ => ControlResponse::err("unexpected"),
                });
                thread::sleep(Duration::from_millis(5));
            }
        });

        let (snap1, warn1) = apply_config_set_with_warning(
            &data_dir,
            ConfigPatch {
                auto_detect: Some(true),
                ..ConfigPatch::default()
            },
        )
        .unwrap();
        assert!(snap1.auto_detect);
        assert_eq!(
            warn1.as_deref(),
            Some("config updated, but failed to start standby pre-roll capture: mic denied")
        );

        let (snap2, warn2) = apply_config_set_with_warning(
            &data_dir,
            ConfigPatch {
                chunk_secs: Some(75),
                ..ConfigPatch::default()
            },
        )
        .unwrap();
        assert_eq!(snap2.chunk_secs, 75);
        assert_eq!(warn2, None);

        let mut stdout = Vec::new();
        let mut stderr = Vec::new();
        cmd_config_with_writers(
            &data_dir,
            ConfigAction::Set {
                clear_server_url: false,
                clear_auth_token: false,
                retain_uploaded: None,
                auto_detect: None,
                preroll_secs: Some(15),
                end_grace_secs: None,
                chunk_secs: None,
                use_builtin_meeting_apps: None,
                whitelist_hold_secs: None,
                capture_meeting_window_title: None,
            },
            None,
            None,
            false,
            &mut stdout,
            &mut stderr,
        )
        .unwrap();
        assert_eq!(
            String::from_utf8(stderr).unwrap(),
            "warning: config updated, but failed to reconfigure background uploader: boom; failed to restart standby pre-roll capture: mic denied\n"
        );
        assert!(
            String::from_utf8(stdout)
                .unwrap()
                .contains("preroll_secs: 15\n")
        );

        let empty_json = serde_json::to_string(&ControlResponse::err("boom")).unwrap();
        assert!(!empty_json.contains("\"warnings\""));
        let decoded: ControlResponse = serde_json::from_str(&empty_json).unwrap();
        assert!(decoded.warnings.is_empty());

        stop.store(true, Ordering::Release);
        worker.join().unwrap();
        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn config_and_patch_reject_deprecated_and_unknown_fields() {
        let data_dir = temp_data_dir("deny-unknown-config");
        let legacy_key = ["audio", "codec"].join("_");

        let legacy_cfg_json = format!(r#"{{"{}": "wav"}}"#, legacy_key);
        let cfg_err = serde_json::from_str::<RecorderConfig>(&legacy_cfg_json).unwrap_err();
        assert!(
            cfg_err.to_string().contains("unknown field"),
            "expected unknown field error for deprecated key, got: {cfg_err}"
        );

        let unknown_cfg_err =
            serde_json::from_str::<RecorderConfig>(r#"{"unexpected_key": 123}"#).unwrap_err();
        assert!(
            unknown_cfg_err.to_string().contains("unknown field"),
            "expected unknown field error, got: {unknown_cfg_err}"
        );

        fs::write(config_file_path(&data_dir), legacy_cfg_json.as_bytes()).unwrap();
        let load_err = RecorderConfig::load(&data_dir).unwrap_err();
        assert!(
            format!("{load_err:#}").contains("unknown field"),
            "RecorderConfig::load must reject deprecated config key, got: {load_err:#}"
        );

        let legacy_patch_json = format!(r#"{{"{}": "wav"}}"#, legacy_key);
        let patch_err = serde_json::from_str::<ConfigPatch>(&legacy_patch_json).unwrap_err();
        assert!(
            patch_err.to_string().contains("unknown field"),
            "ConfigPatch must reject deprecated key, got: {patch_err}"
        );

        let unknown_patch_err =
            serde_json::from_str::<ConfigPatch>(r#"{"unknown_patch_key": true}"#).unwrap_err();
        assert!(
            unknown_patch_err.to_string().contains("unknown field"),
            "ConfigPatch must reject unknown keys, got: {unknown_patch_err}"
        );

        let legacy_ipc_json = format!(r#"{{"cmd":"config_set","{}":"wav"}}"#, legacy_key);
        let ipc_err = serde_json::from_str::<ControlRequest>(&legacy_ipc_json).unwrap_err();
        assert!(
            ipc_err.to_string().contains("unknown field"),
            "IPC config_set must reject deprecated key, got: {ipc_err}"
        );

        let valid_ipc: ControlRequest =
            serde_json::from_str(r#"{"cmd":"config_set","chunk_secs":45}"#).unwrap();
        assert!(matches!(
            valid_ipc,
            ControlRequest::ConfigSet(ConfigPatch {
                chunk_secs: Some(45),
                ..
            })
        ));

        let _ = fs::remove_dir_all(&data_dir);
    }

    #[cfg(unix)]
    #[test]
    fn unix_control_server_flock_prevents_double_bind_and_releases_on_drop() {
        let data_dir = temp_data_dir("control-flock");
        let server1 = ControlServer::bind(&data_dir).expect("first bind must succeed");
        let err = ControlServer::bind(&data_dir)
            .err()
            .expect("second concurrent bind must fail via flock");
        assert!(
            is_already_running_error(&err),
            "expected already-running error, got: {err:#}"
        );
        drop(server1);

        let server2 =
            ControlServer::bind(&data_dir).expect("re-bind after clean drop must succeed");
        drop(server2);
        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn capture_meeting_window_title_and_load_locked_roundtrip() {
        let data_dir = temp_data_dir("window-title-cfg");
        let initial = RecorderConfig::load_locked(&data_dir).unwrap();
        assert!(!initial.capture_meeting_window_title);

        let (snap, _warn) = apply_config_set_with_warning(
            &data_dir,
            ConfigPatch {
                capture_meeting_window_title: Some(true),
                ..ConfigPatch::default()
            },
        )
        .unwrap();
        assert!(snap.capture_meeting_window_title);

        let reloaded = RecorderConfig::load_locked(&data_dir).unwrap();
        assert!(reloaded.capture_meeting_window_title);
        let _ = fs::remove_dir_all(&data_dir);
    }

    #[test]
    fn outbox_retry_failed_honors_retain_uploaded_and_emits_consistent_json() {
        use crate::meta::{IngestMeta, SealedSessionMetaParams, now_utc};
        use crate::outbox::UploadState;
        use sha2::{Digest, Sha256};
        use std::io::{Read, Write};
        use std::net::TcpListener;
        use std::sync::Arc;
        use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
        use std::thread;

        let data_dir = temp_data_dir("rf");
        let outbox = Outbox::new(data_dir.clone());

        let seed_failed = |sid: &str| {
            let entry_dir = outbox.root().join(sid);
            fs::create_dir_all(&entry_dir).unwrap();
            let bytes = b"OggS-fake-retry-audio";
            let sha: String = Sha256::digest(bytes)
                .iter()
                .map(|b| format!("{b:02x}"))
                .collect();
            let now = now_utc();
            let meta = IngestMeta::for_sealed_desktop_session(SealedSessionMetaParams {
                session_client_id: sid.to_owned(),
                source_app: "zoom".to_owned(),
                sample_rate_hz: 48_000,
                started_at: now - time::Duration::seconds(10),
                ended_at: now,
                duration_ms: 10_000,
                sha256: sha,
                title_hint: None,
                tags: Vec::new(),
            })
            .unwrap();
            fs::write(entry_dir.join("audio.ogg"), bytes).unwrap();
            fs::write(
                entry_dir.join("meta.json"),
                meta.to_validated_json_bytes().unwrap(),
            )
            .unwrap();
            let entry = outbox.reload_entry(&entry_dir).unwrap().unwrap();
            let mut st = UploadState::new_pending();
            st.record_permanent_failure("HTTP 401");
            outbox.save_state(&entry, &st).unwrap();
        };

        // Start a mock ControlServer (simulating a running daemon).
        let control_server = ControlServer::bind(&data_dir).unwrap();
        let daemon_hits = Arc::new(AtomicUsize::new(0));
        let daemon_hits_bg = Arc::clone(&daemon_hits);
        let stop_daemon = Arc::new(AtomicBool::new(false));
        let stop_daemon_bg = Arc::clone(&stop_daemon);
        let daemon_thread = thread::spawn(move || {
            let deadline = std::time::Instant::now() + std::time::Duration::from_secs(5);
            while !stop_daemon_bg.load(Ordering::Acquire) && std::time::Instant::now() < deadline {
                control_server.poll_once(|req| match req {
                    ControlRequest::RetryFailedOutbox => {
                        daemon_hits_bg.fetch_add(1, Ordering::AcqRel);
                        ControlResponse {
                            ok: true,
                            error: None,
                            status: None,
                            blacklist: None,
                            whitelist: None,
                            config: None,
                            session_client_id: None,
                            message: Some("requeued 2 failed outbox entries".to_owned()),
                            warnings: Vec::new(),
                        }
                    }
                    _ => ControlResponse::err("unexpected"),
                });
                thread::sleep(std::time::Duration::from_millis(10));
            }
        });

        // Start a mock HTTP ingest server returning 201 Created.
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let http_thread = thread::spawn(move || {
            if let Ok((mut stream, _)) = listener.accept() {
                let _ = stream.set_read_timeout(Some(std::time::Duration::from_secs(2)));
                let mut hdr = Vec::new();
                let mut tmp = [0u8; 4096];
                let mut content_len = 0usize;
                let mut body_start = None;
                while body_start.is_none() {
                    let n = stream.read(&mut tmp).unwrap_or(0);
                    if n == 0 {
                        break;
                    }
                    hdr.extend_from_slice(&tmp[..n]);
                    if let Some(pos) = hdr.windows(4).position(|w| w == b"\r\n\r\n") {
                        let s = String::from_utf8_lossy(&hdr[..pos]);
                        for line in s.lines() {
                            if let Some(v) = line
                                .strip_prefix("Content-Length:")
                                .or_else(|| line.strip_prefix("content-length:"))
                            {
                                content_len = v.trim().parse().unwrap_or(0);
                            }
                        }
                        if s.to_ascii_lowercase().contains("expect: 100-continue") {
                            let _ = stream.write_all(b"HTTP/1.1 100 Continue\r\n\r\n");
                            let _ = stream.flush();
                        }
                        body_start = Some(pos + 4);
                    }
                }
                if let Some(start) = body_start {
                    let mut have = hdr.len().saturating_sub(start);
                    while have < content_len {
                        let n = stream.read(&mut tmp).unwrap_or(0);
                        if n == 0 {
                            break;
                        }
                        have += n;
                    }
                }
                let body = r#"{"session_id":"sess_ret","job_id":"job_ret","deduplicated":false,"status":"queued"}"#;
                let resp = format!(
                    "HTTP/1.1 201 Created\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                    body.len(),
                    body
                );
                let _ = stream.write_all(resp.as_bytes());
                let _ = stream.flush();
            }
        });

        let sid1 = "550e8400-e29b-41d4-a716-446655440811";
        seed_failed(sid1);

        let runtime_with_override = ResolvedRuntimeArgs {
            data_dir: data_dir.clone(),
            server_url: Some(format!("http://{addr}")),
            auth_token: Some("tok".to_owned()),
            server_url_from_startup: false,
            auth_token_from_startup: false,
            persisted_config: RecorderConfig::default(),
            json: true,
        };

        // 1. With `--retain-uploaded`, must NOT delegate to daemon and must retain uploaded copy!
        let out_direct =
            execute_outbox_retry_failed(&runtime_with_override, &outbox, true, false).unwrap();
        assert!(!out_direct.delegated_to_daemon);
        assert_eq!(out_direct.reset_count, 1);
        assert_eq!(out_direct.flush.as_ref().unwrap().uploaded, 1);
        assert_eq!(daemon_hits.load(Ordering::Acquire), 0);
        assert!(
            outbox.uploaded_root().join(sid1).join("audio.ogg").exists(),
            "--retain-uploaded must preserve the uploaded copy under uploaded/"
        );

        // 2. Without CLI overrides, delegates to running daemon and emits uniform JSON schema.
        let out_delegated =
            execute_outbox_retry_failed(&runtime_with_override, &outbox, false, false).unwrap();
        assert!(out_delegated.delegated_to_daemon);
        assert_eq!(out_delegated.reset_count, 2);
        assert!(out_delegated.flush.is_none());
        assert_eq!(daemon_hits.load(Ordering::Acquire), 1);

        let v_direct = serde_json::to_value(&out_direct).unwrap();
        let v_delegated = serde_json::to_value(&out_delegated).unwrap();
        assert!(v_direct.get("reset_count").is_some());
        assert!(v_direct.get("delegated_to_daemon").is_some());
        assert!(v_delegated.get("reset_count").is_some());
        assert!(v_delegated.get("delegated_to_daemon").is_some());

        stop_daemon.store(true, Ordering::Release);
        let _ = daemon_thread.join();
        let _ = http_thread.join();
        let _ = fs::remove_dir_all(&data_dir);
    }
}
