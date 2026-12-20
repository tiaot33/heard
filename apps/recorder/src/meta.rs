use anyhow::{Context, Result, bail};
use serde::{Deserialize, Serialize};
#[cfg(unix)]
use std::fs::{self, File, OpenOptions};
#[cfg(not(unix))]
use std::fs::{self, OpenOptions};
use std::io::Write;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use time::OffsetDateTime;
use time::format_description::well_known::Rfc3339;

pub const SCHEMA_VERSION: &str = "1.0";
pub const CHANNEL_LAYOUT_DUAL_ME_REMOTE: &str = "dual_me_remote";
pub const CODEC_OGG_OPUS: &str = "ogg_opus";

const VALID_SOURCE_TYPES: &[&str] = &[
    "desktop_macos",
    "desktop_windows",
    "offline_bean",
    "phone_memo",
    "phone_call",
    "manual_import",
];

const VALID_CHANNEL_LAYOUTS: &[&str] = &["dual_me_remote", "mono_mixed", "stereo_mixed"];

const VALID_CODECS: &[&str] = &["wav", "opus", "ogg_opus", "m4a", "mp3", "flac"];

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct IngestMeta {
    pub schema_version: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub session_client_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub chunk_index: Option<u32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub is_final_chunk: Option<bool>,
    pub source_type: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub source_app: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub device_name: Option<String>,
    pub channel_layout: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub sample_rate_hz: Option<u32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub codec: Option<String>,
    pub started_at: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub ended_at: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub duration_ms: Option<u64>,
    pub sha256: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub title_hint: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub tags: Option<Vec<String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub external_source: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub external_id: Option<String>,
}

pub struct SealedSessionMetaParams {
    pub session_client_id: String,
    pub source_app: String,
    pub sample_rate_hz: u32,
    pub started_at: OffsetDateTime,
    pub ended_at: OffsetDateTime,
    pub duration_ms: u64,
    pub sha256: String,
    pub title_hint: Option<String>,
    pub tags: Vec<String>,
}

impl IngestMeta {
    pub fn for_sealed_desktop_session(params: SealedSessionMetaParams) -> Result<Self> {
        let ended_at = if params.ended_at < params.started_at {
            params.started_at
        } else {
            params.ended_at
        };

        let source_app = normalize_source_app(&params.source_app);
        let device_name = current_hostname();
        let title_hint = params
            .title_hint
            .map(|s| s.trim().to_owned())
            .filter(|s| !s.is_empty());
        let cleaned_tags: Vec<String> = params
            .tags
            .into_iter()
            .map(|t| t.trim().to_owned())
            .filter(|t| !t.is_empty())
            .collect();
        let tags = if cleaned_tags.is_empty() {
            None
        } else {
            Some(cleaned_tags)
        };

        let meta = Self {
            schema_version: SCHEMA_VERSION.to_owned(),
            session_client_id: Some(params.session_client_id),
            chunk_index: Some(0),
            is_final_chunk: Some(true),
            source_type: current_source_type().to_owned(),
            source_app: Some(source_app),
            device_name: (!device_name.is_empty()).then_some(device_name),
            channel_layout: CHANNEL_LAYOUT_DUAL_ME_REMOTE.to_owned(),
            sample_rate_hz: Some(params.sample_rate_hz),
            codec: Some(CODEC_OGG_OPUS.to_owned()),
            started_at: format_rfc3339_utc(params.started_at)?,
            ended_at: Some(format_rfc3339_utc(ended_at)?),
            duration_ms: Some(params.duration_ms),
            sha256: params.sha256,
            title_hint,
            tags,
            external_source: None,
            external_id: None,
        };
        meta.validate()?;
        Ok(meta)
    }

    pub fn validate(&self) -> Result<()> {
        if self.schema_version != SCHEMA_VERSION {
            bail!(
                "schema_version must be {:?}, got {:?}",
                SCHEMA_VERSION,
                self.schema_version
            );
        }
        if !VALID_SOURCE_TYPES.contains(&self.source_type.as_str()) {
            bail!("invalid source_type {:?}", self.source_type);
        }
        if !VALID_CHANNEL_LAYOUTS.contains(&self.channel_layout.as_str()) {
            bail!("invalid channel_layout {:?}", self.channel_layout);
        }
        if let Some(ref codec) = self.codec
            && !VALID_CODECS.contains(&codec.as_str())
        {
            bail!("invalid codec {:?}", codec);
        }
        if let Some(rate) = self.sample_rate_hz
            && rate < 8_000
        {
            bail!("sample_rate_hz must be >= 8000, got {rate}");
        }
        if let Some(ref sid) = self.session_client_id
            && sid.trim().is_empty()
        {
            bail!("session_client_id must not be empty when present");
        }
        if let Some(ref title) = self.title_hint
            && title.trim().is_empty()
        {
            bail!("title_hint must be omitted instead of empty");
        }
        if let Some(ref ext_id) = self.external_id
            && !ext_id.is_empty()
        {
            let has_non_blank_source = self
                .external_source
                .as_deref()
                .is_some_and(|src| !src.trim().is_empty());
            if !has_non_blank_source {
                bail!("external_source must be non-empty when external_id is present");
            }
        }

        let start = parse_strict_rfc3339(&self.started_at)
            .with_context(|| format!("invalid started_at {:?}", self.started_at))?;
        if let Some(ref ended_str) = self.ended_at {
            let end = parse_strict_rfc3339(ended_str)
                .with_context(|| format!("invalid ended_at {:?}", ended_str))?;
            if end < start {
                bail!(
                    "ended_at ({}) must be >= started_at ({})",
                    ended_str,
                    self.started_at
                );
            }
        }

        if !is_valid_sha256_hex(&self.sha256) {
            bail!(
                "sha256 must be 64 lowercase hex characters, got {:?}",
                self.sha256
            );
        }

        Ok(())
    }

    pub fn validate_desktop_outbox_invariants(&self) -> Result<()> {
        self.validate()?;
        if self.chunk_index != Some(0) {
            bail!(
                "desktop outbox metadata must have chunk_index=0, got {:?}",
                self.chunk_index
            );
        }
        if self.is_final_chunk != Some(true) {
            bail!(
                "desktop outbox metadata must have is_final_chunk=true, got {:?}",
                self.is_final_chunk
            );
        }
        if self.channel_layout != CHANNEL_LAYOUT_DUAL_ME_REMOTE {
            bail!(
                "desktop outbox metadata must have channel_layout={:?}, got {:?}",
                CHANNEL_LAYOUT_DUAL_ME_REMOTE,
                self.channel_layout
            );
        }
        if self.codec.as_deref() != Some(CODEC_OGG_OPUS) {
            bail!(
                "desktop outbox metadata must have codec {:?}, got {:?}",
                CODEC_OGG_OPUS,
                self.codec
            );
        }
        Ok(())
    }

    pub fn from_json_strict(bytes: &[u8]) -> Result<Self> {
        let value: serde_json::Value =
            serde_json::from_slice(bytes).context("invalid meta JSON")?;
        if !value.is_object() {
            bail!("meta JSON must be an object");
        }
        if json_contains_null(&value) {
            bail!("meta JSON must not contain null values");
        }
        let meta: Self =
            serde_json::from_slice(bytes).context("meta JSON failed schema deserialization")?;
        meta.validate()?;
        Ok(meta)
    }

    pub fn to_validated_json_bytes(&self) -> Result<Vec<u8>> {
        self.validate()?;
        let bytes = serde_json::to_vec_pretty(self).context("failed to serialize meta JSON")?;
        let _ = Self::from_json_strict(&bytes)?;
        Ok(bytes)
    }
}

fn json_contains_null(value: &serde_json::Value) -> bool {
    match value {
        serde_json::Value::Null => true,
        serde_json::Value::Array(items) => items.iter().any(json_contains_null),
        serde_json::Value::Object(map) => map.values().any(json_contains_null),
        _ => false,
    }
}

pub fn current_source_type() -> &'static str {
    #[cfg(target_os = "macos")]
    {
        "desktop_macos"
    }
    #[cfg(target_os = "windows")]
    {
        "desktop_windows"
    }
    #[cfg(not(any(target_os = "macos", target_os = "windows")))]
    {
        "manual_import"
    }
}

pub fn normalize_source_app(raw: &str) -> String {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        "unknown".to_owned()
    } else {
        trimmed.to_owned()
    }
}

pub fn now_utc() -> OffsetDateTime {
    OffsetDateTime::now_utc()
}

pub fn format_rfc3339_utc(dt: OffsetDateTime) -> Result<String> {
    let utc = dt.to_offset(time::UtcOffset::UTC);
    let truncated = utc
        .replace_nanosecond((utc.nanosecond() / 1_000_000) * 1_000_000)
        .context("failed to truncate timestamp precision")?;
    truncated
        .format(&Rfc3339)
        .context("failed to format RFC 3339 UTC timestamp")
}

pub fn parse_strict_rfc3339(s: &str) -> Result<OffsetDateTime> {
    let bytes = s.as_bytes();
    if bytes.len() < 20 {
        bail!("timestamp too short");
    }
    if !is_ascii_digits(&bytes[0..4])
        || bytes[4] != b'-'
        || !is_ascii_digits(&bytes[5..7])
        || bytes[7] != b'-'
        || !is_ascii_digits(&bytes[8..10])
        || (bytes[10] != b'T' && bytes[10] != b't')
        || !is_ascii_digits(&bytes[11..13])
        || bytes[13] != b':'
        || !is_ascii_digits(&bytes[14..16])
        || bytes[16] != b':'
        || !is_ascii_digits(&bytes[17..19])
    {
        bail!("malformed RFC 3339 timestamp");
    }

    let mut pos = 19usize;
    if pos < bytes.len() && bytes[pos] == b'.' {
        pos += 1;
        let frac_start = pos;
        while pos < bytes.len() && bytes[pos].is_ascii_digit() {
            pos += 1;
        }
        if pos == frac_start {
            bail!("empty fractional seconds");
        }
    }

    let tz = &bytes[pos..];
    match tz.len() {
        1 => {
            if tz[0] != b'Z' && tz[0] != b'z' {
                bail!("invalid timezone designator");
            }
        }
        6 => {
            if (tz[0] != b'+' && tz[0] != b'-')
                || !is_ascii_digits(&tz[1..3])
                || tz[3] != b':'
                || !is_ascii_digits(&tz[4..6])
            {
                bail!("invalid timezone offset");
            }
        }
        _ => bail!("invalid timezone offset"),
    }

    OffsetDateTime::parse(s, &Rfc3339).context("RFC 3339 parse failed")
}

fn is_ascii_digits(bytes: &[u8]) -> bool {
    !bytes.is_empty() && bytes.iter().all(u8::is_ascii_digit)
}

pub fn is_valid_sha256_hex(s: &str) -> bool {
    s.len() == 64 && s.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
}

pub fn hex_encode_lower(bytes: &[u8]) -> String {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    let mut out = String::with_capacity(bytes.len() * 2);
    for &b in bytes {
        out.push(HEX[(b >> 4) as usize] as char);
        out.push(HEX[(b & 0x0f) as usize] as char);
    }
    out
}

pub fn current_hostname() -> String {
    #[cfg(unix)]
    {
        let mut buf = [0u8; 256];
        // SAFETY: `buf` is a valid writable buffer of `buf.len()` bytes for `gethostname`.
        let rc = unsafe { libc::gethostname(buf.as_mut_ptr().cast::<libc::c_char>(), buf.len()) };
        if rc == 0 {
            let len = buf.iter().position(|&b| b == 0).unwrap_or(buf.len());
            if let Ok(name) = std::str::from_utf8(&buf[..len]) {
                let trimmed = name.trim();
                if !trimmed.is_empty() {
                    return trimmed.to_owned();
                }
            }
        }
        std::env::var("HOSTNAME").unwrap_or_default()
    }
    #[cfg(not(unix))]
    {
        std::env::var("COMPUTERNAME")
            .or_else(|_| std::env::var("HOSTNAME"))
            .unwrap_or_default()
    }
}

pub fn resolve_windows_data_dir(
    appdata: Option<&str>,
    local_appdata: Option<&str>,
    userprofile: Option<&str>,
    temp_dir: &Path,
) -> PathBuf {
    if let Some(dir) = appdata.map(str::trim).filter(|s| !s.is_empty()) {
        return PathBuf::from(dir).join("heard-recorder");
    }
    if let Some(dir) = local_appdata.map(str::trim).filter(|s| !s.is_empty()) {
        return PathBuf::from(dir).join("heard-recorder");
    }
    if let Some(profile) = userprofile.map(str::trim).filter(|s| !s.is_empty()) {
        return PathBuf::from(profile)
            .join("AppData")
            .join("Roaming")
            .join("heard-recorder");
    }
    temp_dir.join("heard-recorder")
}

pub fn default_data_dir() -> PathBuf {
    if let Ok(dir) = std::env::var("HEARD_RECORDER_DATA_DIR")
        && !dir.trim().is_empty()
    {
        return PathBuf::from(dir);
    }
    #[cfg(target_os = "macos")]
    {
        if let Ok(home) = std::env::var("HOME")
            && !home.trim().is_empty()
        {
            return PathBuf::from(home)
                .join("Library")
                .join("Application Support")
                .join("heard-recorder");
        }
    }
    #[cfg(target_os = "windows")]
    {
        let appdata = std::env::var("APPDATA").ok();
        let local_appdata = std::env::var("LOCALAPPDATA").ok();
        let userprofile = std::env::var("USERPROFILE").ok();
        resolve_windows_data_dir(
            appdata.as_deref(),
            local_appdata.as_deref(),
            userprofile.as_deref(),
            &std::env::temp_dir(),
        )
    }
    #[cfg(not(target_os = "windows"))]
    {
        if let Ok(home) = std::env::var("HOME")
            && !home.trim().is_empty()
        {
            return PathBuf::from(home)
                .join(".local")
                .join("share")
                .join("heard-recorder");
        }
        std::env::temp_dir().join("heard-recorder")
    }
}

#[cfg(windows)]
mod windows_acl {
    use anyhow::{Context, Result, bail};
    use std::ffi::{OsStr, c_void};
    use std::fs::File;
    use std::mem::size_of;
    use std::os::windows::ffi::OsStrExt;
    use std::os::windows::io::FromRawHandle;
    use std::path::Path;
    use windows::Win32::Foundation::{
        CloseHandle, ERROR_INSUFFICIENT_BUFFER, GENERIC_WRITE, HANDLE, HLOCAL,
        INVALID_HANDLE_VALUE, LocalFree,
    };
    use windows::Win32::Security::Authorization::{
        ConvertSidToStringSidW, ConvertStringSecurityDescriptorToSecurityDescriptorW,
        SDDL_REVISION_1,
    };
    use windows::Win32::Security::{
        GetTokenInformation, PSECURITY_DESCRIPTOR, PSID, SECURITY_ATTRIBUTES, TOKEN_QUERY,
        TOKEN_USER, TokenUser,
    };
    use windows::Win32::Storage::FileSystem::{
        CREATE_NEW, CreateFileW, FILE_ATTRIBUTE_NORMAL, FILE_SHARE_NONE,
    };
    use windows::Win32::System::Threading::{GetCurrentProcess, OpenProcessToken};
    use windows_core::{PCWSTR, PWSTR};

    struct OwnedHandle(HANDLE);
    impl Drop for OwnedHandle {
        fn drop(&mut self) {
            if !self.0.is_invalid() && self.0 != INVALID_HANDLE_VALUE {
                // SAFETY: `self.0` is an owned Win32 kernel handle.
                let _ = unsafe { CloseHandle(self.0) };
            }
        }
    }

    struct OwnedLocalMem(*mut c_void);
    impl Drop for OwnedLocalMem {
        fn drop(&mut self) {
            if !self.0.is_null() {
                // SAFETY: `self.0` was allocated by a Win32 API requiring `LocalFree`.
                let _ = unsafe { LocalFree(Some(HLOCAL(self.0))) };
            }
        }
    }

    fn wide_nul(s: &OsStr) -> Vec<u16> {
        s.encode_wide().chain(std::iter::once(0)).collect()
    }

    fn current_user_sid_string() -> Result<String> {
        let mut raw_token = HANDLE::default();
        // SAFETY: `GetCurrentProcess()` returns the current process pseudo-handle and
        // `OpenProcessToken` opens a read-only `TOKEN_QUERY` handle into `raw_token`.
        unsafe { OpenProcessToken(GetCurrentProcess(), TOKEN_QUERY, &mut raw_token) }
            .context("OpenProcessToken(TOKEN_QUERY) failed")?;
        if raw_token.is_invalid() || raw_token == INVALID_HANDLE_VALUE {
            bail!("OpenProcessToken returned invalid handle");
        }
        let token = OwnedHandle(raw_token);

        let mut needed = 0u32;
        // SAFETY: First call queries required buffer size for `TokenUser`.
        let first = unsafe { GetTokenInformation(token.0, TokenUser, None, 0, &mut needed) };
        if let Err(err) = first
            && err.code() != ERROR_INSUFFICIENT_BUFFER.to_hresult()
        {
            return Err(err).context("GetTokenInformation(TokenUser) size query failed");
        }
        if needed < size_of::<TOKEN_USER>() as u32 {
            bail!("GetTokenInformation(TokenUser) returned invalid length {needed}");
        }
        let mut buf = vec![0u8; needed as usize];
        // SAFETY: `buf` has `needed` writable bytes for `TOKEN_USER` + backing SID bytes.
        unsafe {
            GetTokenInformation(
                token.0,
                TokenUser,
                Some(buf.as_mut_ptr().cast()),
                needed,
                &mut needed,
            )
        }
        .context("GetTokenInformation(TokenUser) failed")?;

        // SAFETY: `buf` was populated by `GetTokenInformation(TokenUser)` and is at least
        // `size_of::<TOKEN_USER>()` bytes long.
        let sid: PSID = unsafe { (*(buf.as_ptr().cast::<TOKEN_USER>())).User.Sid };
        let mut raw_str = PWSTR::null();
        // SAFETY: `sid` is a valid SID backed by `buf`; `ConvertSidToStringSidW` allocates a
        // UTF-16 string with `LocalAlloc` freed by `OwnedLocalMem`.
        unsafe { ConvertSidToStringSidW(sid, &mut raw_str) }
            .context("ConvertSidToStringSidW failed")?;
        let _guard = OwnedLocalMem(raw_str.0.cast());
        // SAFETY: `raw_str` is a valid NUL-terminated UTF-16 string from `ConvertSidToStringSidW`.
        let sid_str = unsafe { raw_str.to_string() }.context("failed to decode user SID string")?;
        if sid_str.trim().is_empty() {
            bail!("current Windows user SID is empty");
        }
        Ok(sid_str)
    }

    pub fn create_owner_only_temp_file(path: &Path) -> Result<File> {
        let user_sid = current_user_sid_string()?;
        // Protected DACL (P blocks inherited ACEs) granting FILE_ALL_ACCESS (FA)
        // exclusively to the current user SID (matching server auth_token_windows.go).
        let sddl = format!("D:P(A;;FA;;;{user_sid})");
        let sddl_wide = wide_nul(OsStr::new(&sddl));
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
        .context("ConvertStringSecurityDescriptorToSecurityDescriptorW failed for owner-only file DACL")?;
        let _sd_guard = OwnedLocalMem(sd.0);

        let sa = SECURITY_ATTRIBUTES {
            nLength: size_of::<SECURITY_ATTRIBUTES>() as u32,
            lpSecurityDescriptor: sd.0,
            bInheritHandle: false.into(),
        };
        let path_wide = wide_nul(path.as_os_str());
        // SAFETY: `path_wide` is NUL-terminated UTF-16 and `sa` points to the live `sd` guard.
        let handle = unsafe {
            CreateFileW(
                PCWSTR(path_wide.as_ptr()),
                GENERIC_WRITE.0,
                FILE_SHARE_NONE,
                Some(&sa),
                CREATE_NEW,
                FILE_ATTRIBUTE_NORMAL,
                None,
            )
        }
        .with_context(|| format!("failed to create owner-only temp file {}", path.display()))?;
        // SAFETY: `handle` is a newly created valid Win32 file handle owned exclusively here.
        Ok(unsafe { File::from_raw_handle(handle.0) })
    }
}

/// Reads a file with bounded retries on Windows when concurrent `MoveFileExW` atomic renames
/// briefly trigger `ERROR_SHARING_VIOLATION` (32) / `ERROR_ACCESS_DENIED` (5).
pub fn read_file_retry_windows(path: &Path) -> std::io::Result<Vec<u8>> {
    #[cfg(windows)]
    {
        const MAX_ATTEMPTS: usize = 12;
        for attempt in 0..MAX_ATTEMPTS {
            match fs::read(path) {
                Ok(bytes) => return Ok(bytes),
                Err(err)
                    if attempt + 1 < MAX_ATTEMPTS
                        && matches!(
                            err.raw_os_error(),
                            Some(5 | 32 | 33) // ERROR_ACCESS_DENIED | ERROR_SHARING_VIOLATION | ERROR_LOCK_VIOLATION
                        ) =>
                {
                    std::thread::sleep(std::time::Duration::from_millis(10 * (attempt as u64 + 1)));
                }
                Err(err) => return Err(err),
            }
        }
        fs::read(path)
    }
    #[cfg(not(windows))]
    {
        fs::read(path)
    }
}

pub fn write_atomic_file(path: &Path, bytes: &[u8]) -> Result<()> {
    write_atomic_file_with_mode(path, bytes, None)
}

pub fn write_atomic_file_with_mode(path: &Path, bytes: &[u8], unix_mode: Option<u32>) -> Result<()> {
    static TMP_COUNTER: AtomicU64 = AtomicU64::new(0);

    let parent = path
        .parent()
        .filter(|p| !p.as_os_str().is_empty())
        .unwrap_or_else(|| Path::new("."));
    fs::create_dir_all(parent)
        .with_context(|| format!("failed to create directory {}", parent.display()))?;

    let file_name = path
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or("file");
    let seq = TMP_COUNTER.fetch_add(1, Ordering::Relaxed);
    let tmp_path = parent.join(format!(".tmp-{file_name}-{}-{seq}", std::process::id()));

    let write_res = (|| -> Result<()> {
        #[cfg(windows)]
        let mut f = if unix_mode.is_some() {
            windows_acl::create_owner_only_temp_file(&tmp_path)?
        } else {
            OpenOptions::new()
                .create_new(true)
                .write(true)
                .open(&tmp_path)
                .with_context(|| format!("failed to create temp file {}", tmp_path.display()))?
        };
        #[cfg(not(windows))]
        let mut f = {
            let mut opts = OpenOptions::new();
            opts.create_new(true).write(true);
            #[cfg(unix)]
            if let Some(mode) = unix_mode {
                use std::os::unix::fs::OpenOptionsExt;
                opts.mode(mode);
            }
            #[cfg(not(unix))]
            let _ = unix_mode;

            let f = opts
                .open(&tmp_path)
                .with_context(|| format!("failed to create temp file {}", tmp_path.display()))?;
            #[cfg(unix)]
            if let Some(mode) = unix_mode {
                use std::os::unix::fs::PermissionsExt;
                f.set_permissions(fs::Permissions::from_mode(mode))
                    .with_context(|| {
                        format!(
                            "failed to set mode {:o} on temp file {}",
                            mode,
                            tmp_path.display()
                        )
                    })?;
            }
            f
        };
        f.write_all(bytes)
            .with_context(|| format!("failed to write temp file {}", tmp_path.display()))?;
        f.sync_all()
            .with_context(|| format!("failed to fsync temp file {}", tmp_path.display()))?;
        Ok(())
    })();

    if let Err(err) = write_res {
        let _ = fs::remove_file(&tmp_path);
        return Err(err);
    }

    #[cfg(windows)]
    let rename_res = {
        const MAX_RENAME_ATTEMPTS: usize = 12;
        let mut last_err = None;
        for attempt in 0..MAX_RENAME_ATTEMPTS {
            match fs::rename(&tmp_path, path) {
                Ok(()) => {
                    last_err = None;
                    break;
                }
                Err(err)
                    if attempt + 1 < MAX_RENAME_ATTEMPTS
                        && matches!(err.raw_os_error(), Some(5 | 32 | 33)) =>
                {
                    last_err = Some(err);
                    std::thread::sleep(std::time::Duration::from_millis(10 * (attempt as u64 + 1)));
                }
                Err(err) => {
                    last_err = Some(err);
                    break;
                }
            }
        }
        match last_err {
            None => Ok(()),
            Some(err) => Err(err),
        }
    };
    #[cfg(not(windows))]
    let rename_res = fs::rename(&tmp_path, path);

    if let Err(err) = rename_res {
        let _ = fs::remove_file(&tmp_path);
        return Err(err).with_context(|| {
            format!(
                "failed to atomically rename {} -> {}",
                tmp_path.display(),
                path.display()
            )
        });
    }

    sync_dir(parent);
    Ok(())
}

pub fn sync_dir(dir: &Path) {
    #[cfg(unix)]
    {
        if let Ok(d) = File::open(dir) {
            let _ = d.sync_all();
        }
    }
    #[cfg(not(unix))]
    {
        let _ = dir;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn valid_sha() -> String {
        "a".repeat(64)
    }

    #[test]
    fn sealed_desktop_meta_conforms_strictly_to_schema_and_omits_empty_optionals() {
        let start = parse_strict_rfc3339("2026-12-12T10:00:00Z").unwrap();
        let end = parse_strict_rfc3339("2026-12-12T10:03:00Z").unwrap();

        let meta = IngestMeta::for_sealed_desktop_session(SealedSessionMetaParams {
            session_client_id: "550e8400-e29b-41d4-a716-446655440000".to_owned(),
            source_app: "zoom".to_owned(),
            sample_rate_hz: 48_000,
            started_at: start,
            ended_at: end,
            duration_ms: 180_000,
            sha256: valid_sha(),
            title_hint: Some("   ".to_owned()),
            tags: vec!["".to_owned(), "  ".to_owned()],
        })
        .unwrap();

        assert_eq!(meta.schema_version, "1.0");
        assert_eq!(meta.chunk_index, Some(0));
        assert_eq!(meta.is_final_chunk, Some(true));
        assert_eq!(meta.channel_layout, "dual_me_remote");
        assert_eq!(meta.codec.as_deref(), Some("ogg_opus"));
        assert_eq!(meta.title_hint, None);
        assert_eq!(meta.tags, None);

        let bytes = meta.to_validated_json_bytes().unwrap();
        let text = String::from_utf8(bytes.clone()).unwrap();
        assert!(!text.contains("null"));
        assert!(!text.contains("title_hint"));
        assert!(!text.contains("tags"));

        let parsed = IngestMeta::from_json_strict(&bytes).unwrap();
        assert_eq!(parsed, meta);
    }

    #[test]
    fn strict_validator_rejects_unknown_fields_nulls_bad_sha_and_bad_timestamps() {
        let start = parse_strict_rfc3339("2026-12-12T10:00:00Z").unwrap();
        let end = parse_strict_rfc3339("2026-12-12T10:01:00Z").unwrap();

        let base = IngestMeta::for_sealed_desktop_session(SealedSessionMetaParams {
            session_client_id: "550e8400-e29b-41d4-a716-446655440001".to_owned(),
            source_app: "feishu".to_owned(),
            sample_rate_hz: 48_000,
            started_at: start,
            ended_at: end,
            duration_ms: 60_000,
            sha256: valid_sha(),
            title_hint: Some("Weekly Sync".to_owned()),
            tags: vec!["product".to_owned()],
        })
        .unwrap();

        let mut obj: serde_json::Map<String, serde_json::Value> =
            serde_json::from_slice(&base.to_validated_json_bytes().unwrap()).unwrap();
        obj.insert("extra_field".to_owned(), serde_json::json!(123));
        let with_unknown = serde_json::to_vec(&obj).unwrap();
        assert!(IngestMeta::from_json_strict(&with_unknown).is_err());

        let mut obj_null: serde_json::Map<String, serde_json::Value> =
            serde_json::from_slice(&base.to_validated_json_bytes().unwrap()).unwrap();
        obj_null.insert("title_hint".to_owned(), serde_json::Value::Null);
        let with_null = serde_json::to_vec(&obj_null).unwrap();
        assert!(IngestMeta::from_json_strict(&with_null).is_err());

        let mut bad_sha = base.clone();
        bad_sha.sha256 = "A".repeat(64);
        assert!(bad_sha.validate().is_err());

        let mut short_sha = base.clone();
        short_sha.sha256 = "a".repeat(63);
        assert!(short_sha.validate().is_err());

        let mut bad_order = base.clone();
        bad_order.ended_at = Some("2026-12-12T09:59:59Z".to_owned());
        assert!(bad_order.validate().is_err());

        let mut bad_tz = base.clone();
        bad_tz.started_at = "2026-12-12T10:00:00".to_owned();
        assert!(bad_tz.validate().is_err());

        let mut bad_rate = base.clone();
        bad_rate.sample_rate_hz = Some(4_000);
        assert!(bad_rate.validate().is_err());

        let mut bad_ver = base;
        bad_ver.schema_version = "2.0".to_owned();
        assert!(bad_ver.validate().is_err());
    }

    #[test]
    fn desktop_outbox_invariants_require_chunk0_final_and_dual_me_remote() {
        let start = parse_strict_rfc3339("2026-12-12T10:00:00Z").unwrap();
        let end = parse_strict_rfc3339("2026-12-12T10:01:00Z").unwrap();

        let base = IngestMeta::for_sealed_desktop_session(SealedSessionMetaParams {
            session_client_id: "550e8400-e29b-41d4-a716-446655440099".to_owned(),
            source_app: "zoom".to_owned(),
            sample_rate_hz: 48_000,
            started_at: start,
            ended_at: end,
            duration_ms: 60_000,
            sha256: valid_sha(),
            title_hint: None,
            tags: Vec::new(),
        })
        .unwrap();
        assert!(base.validate_desktop_outbox_invariants().is_ok());

        let mut bad_chunk = base.clone();
        bad_chunk.chunk_index = Some(3);
        assert!(bad_chunk.validate().is_ok());
        assert!(bad_chunk.validate_desktop_outbox_invariants().is_err());

        let mut bad_final = base.clone();
        bad_final.is_final_chunk = Some(false);
        assert!(bad_final.validate().is_ok());
        assert!(bad_final.validate_desktop_outbox_invariants().is_err());

        let mut bad_layout = base.clone();
        bad_layout.channel_layout = "mono_mixed".to_owned();
        assert!(bad_layout.validate().is_ok());
        assert!(bad_layout.validate_desktop_outbox_invariants().is_err());

        let mut bad_codec_wav = base.clone();
        bad_codec_wav.codec = Some("wav".to_owned());
        assert!(bad_codec_wav.validate().is_ok());
        assert!(bad_codec_wav.validate_desktop_outbox_invariants().is_err());

        let mut bad_codec_mp3 = base.clone();
        bad_codec_mp3.codec = Some("mp3".to_owned());
        assert!(bad_codec_mp3.validate().is_ok());
        assert!(bad_codec_mp3.validate_desktop_outbox_invariants().is_err());

        let mut missing_codec = base;
        missing_codec.codec = None;
        assert!(missing_codec.validate().is_ok());
        assert!(missing_codec.validate_desktop_outbox_invariants().is_err());
    }

    #[cfg(unix)]
    #[test]
    fn write_atomic_file_with_mode_creates_0600_file_atomically() {
        use std::os::unix::fs::PermissionsExt;

        let dir = std::env::temp_dir().join(format!("heard-meta-mode-test-{}", std::process::id()));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        let target = dir.join("secret.json");

        write_atomic_file_with_mode(&target, b"{\"token\":\"secret\"}", Some(0o600)).unwrap();
        let mode = fs::metadata(&target).unwrap().permissions().mode() & 0o777;
        assert_eq!(mode, 0o600);
        assert_eq!(fs::read(&target).unwrap(), b"{\"token\":\"secret\"}");

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn windows_default_data_dir_prefers_appdata_then_local_then_userprofile_over_temp() {
        let tmp = Path::new(r"C:\Temp");
        assert_eq!(
            resolve_windows_data_dir(
                Some(r"C:\Users\Alice\AppData\Roaming"),
                Some(r"C:\Users\Alice\AppData\Local"),
                Some(r"C:\Users\Alice"),
                tmp,
            ),
            PathBuf::from(r"C:\Users\Alice\AppData\Roaming").join("heard-recorder")
        );
        assert_eq!(
            resolve_windows_data_dir(
                Some("   "),
                Some(r"C:\Users\Alice\AppData\Local"),
                Some(r"C:\Users\Alice"),
                tmp,
            ),
            PathBuf::from(r"C:\Users\Alice\AppData\Local").join("heard-recorder")
        );
        assert_eq!(
            resolve_windows_data_dir(None, Some(""), Some(r"C:\Users\Alice"), tmp),
            PathBuf::from(r"C:\Users\Alice")
                .join("AppData")
                .join("Roaming")
                .join("heard-recorder")
        );
        assert_eq!(
            resolve_windows_data_dir(None, None, None, tmp),
            tmp.join("heard-recorder")
        );
    }

    #[test]
    fn ingest_meta_supports_external_source_id_and_empty_tags_matching_json_schema() {
        let valid_json = serde_json::json!({
            "schema_version": "1.0",
            "source_type": "offline_bean",
            "channel_layout": "mono_mixed",
            "started_at": "2026-12-12T10:00:00Z",
            "sha256": valid_sha(),
            "tags": [],
            "external_source": "plaud",
            "external_id": "plaud-rec-123"
        });
        let bytes = serde_json::to_vec(&valid_json).unwrap();
        let parsed = IngestMeta::from_json_strict(&bytes).unwrap();
        assert_eq!(parsed.tags, Some(Vec::new()));
        assert_eq!(parsed.external_source.as_deref(), Some("plaud"));
        assert_eq!(parsed.external_id.as_deref(), Some("plaud-rec-123"));

        // external_id without external_source must fail (matches schema if/then)
        let missing_source = serde_json::json!({
            "schema_version": "1.0",
            "source_type": "offline_bean",
            "channel_layout": "mono_mixed",
            "started_at": "2026-12-12T10:00:00Z",
            "sha256": valid_sha(),
            "external_id": "plaud-rec-123"
        });
        assert!(IngestMeta::from_json_strict(&serde_json::to_vec(&missing_source).unwrap()).is_err());

        // external_id with whitespace-only external_source must fail (matches pattern \S)
        let blank_source = serde_json::json!({
            "schema_version": "1.0",
            "source_type": "offline_bean",
            "channel_layout": "mono_mixed",
            "started_at": "2026-12-12T10:00:00Z",
            "sha256": valid_sha(),
            "external_source": "   ",
            "external_id": "plaud-rec-123"
        });
        assert!(IngestMeta::from_json_strict(&serde_json::to_vec(&blank_source).unwrap()).is_err());

        // external_source alone without external_id is valid
        let source_only = serde_json::json!({
            "schema_version": "1.0",
            "source_type": "offline_bean",
            "channel_layout": "mono_mixed",
            "started_at": "2026-12-12T10:00:00Z",
            "sha256": valid_sha(),
            "external_source": "anker_work"
        });
        assert!(IngestMeta::from_json_strict(&serde_json::to_vec(&source_only).unwrap()).is_ok());
    }
}
