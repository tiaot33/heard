use crate::i18n::{Locale, parse_locale_tag, resolve_locale_from_tags};
use anyhow::{Context, Result};
use heard_recorder::cli::validate_server_url;
use heard_recorder::detect::rules::{is_windows_shell_boundary, normalize_process_identifier};
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
use std::path::Path;
#[cfg(target_os = "macos")]
use std::path::PathBuf;
use std::process::Command;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum InstalledAppSource {
    MacosApplications,
    WindowsRegistry,
    WindowsRunningProcess,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct InstalledApp {
    pub display_name: String,
    pub identifier: String,
    pub source: InstalledAppSource,
}

const SELF_APP_IDENTIFIERS: &[&str] = &[
    "app.heard.desktop",
    "app.heard.recorder",
    "heard-desktop.exe",
    "heard-recorder.exe",
];

const IGNORED_WINDOWS_EXES: &[&str] = &[
    "unins000.exe",
    "unins001.exe",
    "uninstall.exe",
    "uninst.exe",
    "msiexec.exe",
    "setup.exe",
    "update.exe",
    "squirrel.exe",
    "crashpad_handler.exe",
    "system",
    "registry",
    "smss.exe",
    "csrss.exe",
    "lsass.exe",
    "dwm.exe",
    "fontdrvhost.exe",
    "spoolsv.exe",
    "taskhostw.exe",
    "searchhost.exe",
    "searchindexer.exe",
    "startmenuexperiencehost.exe",
    "shellexperiencehost.exe",
    "applicationframehost.exe",
    "textinputhost.exe",
    "ctfmon.exe",
    "audiodg.exe",
    "dllhost.exe",
    "wmiprvse.exe",
    "msmpeng.exe",
    "securityhealthservice.exe",
    "smartscreen.exe",
    "rundll32.exe",
    "regsvr32.exe",
    "taskmgr.exe",
    "mmc.exe",
    "msiexec.exe",
];

pub fn is_ignored_windows_exe(exe_name: &str) -> bool {
    let norm = normalize_process_identifier(exe_name);
    norm.is_empty()
        || !norm.ends_with(".exe")
        || SELF_APP_IDENTIFIERS.contains(&norm.as_str())
        || is_windows_shell_boundary(&norm)
        || IGNORED_WINDOWS_EXES.contains(&norm.as_str())
        || norm.starts_with("unins")
}

/// Extracts a normalized `.exe` basename from a Windows Uninstall registry `DisplayIcon` value
/// (e.g. `"C:\Program Files\Zoom\bin\Zoom.exe",0` -> `Some("zoom.exe")`).
pub fn extract_windows_exe_from_display_icon(raw: &str) -> Option<String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return None;
    }
    let path_part = if let Some(after_quote) = trimmed.strip_prefix('"') {
        after_quote.split('"').next().unwrap_or("")
    } else {
        match trimmed.rsplit_once(',') {
            Some((prefix, idx))
                if !idx.trim().is_empty()
                    && idx
                        .trim()
                        .trim_start_matches('-')
                        .bytes()
                        .all(|b| b.is_ascii_digit()) =>
            {
                prefix
            }
            _ => trimmed,
        }
    };
    let norm = normalize_process_identifier(path_part);
    if is_ignored_windows_exe(&norm) {
        None
    } else {
        Some(norm)
    }
}

pub fn dedup_and_sort_installed_apps(apps: Vec<InstalledApp>) -> Vec<InstalledApp> {
    fn source_priority(source: InstalledAppSource) -> u8 {
        match source {
            InstalledAppSource::MacosApplications | InstalledAppSource::WindowsRegistry => 0,
            InstalledAppSource::WindowsRunningProcess => 1,
        }
    }

    let mut by_id: BTreeMap<String, InstalledApp> = BTreeMap::new();
    for mut app in apps {
        let id = normalize_process_identifier(&app.identifier);
        if id.is_empty() || SELF_APP_IDENTIFIERS.contains(&id.as_str()) {
            continue;
        }
        let name = app.display_name.trim().to_owned();
        app.display_name = if name.is_empty() { id.clone() } else { name };
        app.identifier = id.clone();

        match by_id.get_mut(&id) {
            Some(existing) => {
                if source_priority(app.source) < source_priority(existing.source) {
                    *existing = app;
                }
            }
            None => {
                by_id.insert(id, app);
            }
        }
    }

    let mut result: Vec<InstalledApp> = by_id.into_values().collect();
    result.sort_by(|a, b| {
        a.display_name
            .to_ascii_lowercase()
            .cmp(&b.display_name.to_ascii_lowercase())
            .then_with(|| a.identifier.cmp(&b.identifier))
    });
    result
}

#[cfg(target_os = "macos")]
const MAX_MACOS_APP_SCAN_DEPTH: usize = 2;
#[cfg(target_os = "macos")]
const MAX_MACOS_APP_SCAN_ENTRIES: usize = 2_000;

#[cfg(target_os = "macos")]
pub fn discover_macos_apps_in_dirs(roots: &[PathBuf]) -> Vec<InstalledApp> {
    use heard_recorder::detect::macos_procs::read_app_bundle_info_from_disk;

    fn scan_dir(dir: &Path, depth: usize, scanned: &mut usize, out: &mut Vec<InstalledApp>) {
        if depth > MAX_MACOS_APP_SCAN_DEPTH || *scanned >= MAX_MACOS_APP_SCAN_ENTRIES {
            return;
        }
        let Ok(entries) = std::fs::read_dir(dir) else {
            return;
        };
        for entry in entries.flatten() {
            if *scanned >= MAX_MACOS_APP_SCAN_ENTRIES {
                break;
            }
            *scanned += 1;
            let path = entry.path();
            let Ok(meta) = std::fs::symlink_metadata(&path) else {
                continue;
            };
            let ft = meta.file_type();
            if ft.is_symlink() || !ft.is_dir() {
                continue;
            }
            let is_app = path
                .extension()
                .and_then(|e| e.to_str())
                .is_some_and(|e| e.eq_ignore_ascii_case("app"));
            if is_app {
                if let Some(info) = read_app_bundle_info_from_disk(&path) {
                    out.push(InstalledApp {
                        display_name: info.app_name,
                        identifier: info.bundle_id,
                        source: InstalledAppSource::MacosApplications,
                    });
                }
                continue;
            }
            if depth < MAX_MACOS_APP_SCAN_DEPTH {
                scan_dir(&path, depth + 1, scanned, out);
            }
        }
    }

    let mut found = Vec::new();
    let mut scanned = 0usize;
    for root in roots {
        if scanned >= MAX_MACOS_APP_SCAN_ENTRIES {
            break;
        }
        let is_real_dir = std::fs::symlink_metadata(root)
            .map(|m| m.file_type().is_dir() && !m.file_type().is_symlink())
            .unwrap_or(false);
        if is_real_dir {
            scan_dir(root, 1, &mut scanned, &mut found);
        }
    }
    dedup_and_sort_installed_apps(found)
}

#[cfg(target_os = "windows")]
mod windows_apps {
    use super::{
        InstalledApp, InstalledAppSource, dedup_and_sort_installed_apps,
        extract_windows_exe_from_display_icon, is_ignored_windows_exe,
    };
    use heard_recorder::detect::rules::normalize_process_identifier;
    use std::ffi::OsStr;
    use std::mem::size_of;
    use std::os::windows::ffi::OsStrExt;
    use std::path::Path;
    use windows::Win32::Foundation::{
        CloseHandle, ERROR_MORE_DATA, ERROR_NO_MORE_ITEMS, ERROR_SUCCESS, HANDLE,
        INVALID_HANDLE_VALUE,
    };
    use windows::Win32::System::Diagnostics::ToolHelp::{
        CreateToolhelp32Snapshot, PROCESSENTRY32W, Process32FirstW, Process32NextW,
        TH32CS_SNAPPROCESS,
    };
    use windows::Win32::System::Registry::{
        HKEY, HKEY_CURRENT_USER, HKEY_LOCAL_MACHINE, KEY_READ, REG_EXPAND_SZ, REG_SZ,
        REG_VALUE_TYPE, RegCloseKey, RegEnumKeyExW, RegOpenKeyExW, RegQueryValueExW,
    };
    use windows_core::{PCWSTR, PWSTR};

    struct OwnedRegKey(HKEY);

    impl Drop for OwnedRegKey {
        fn drop(&mut self) {
            // SAFETY: `self.0` is a valid opened registry key handle owned by this guard.
            let _ = unsafe { RegCloseKey(self.0) };
        }
    }

    struct OwnedHandle(HANDLE);

    impl Drop for OwnedHandle {
        fn drop(&mut self) {
            // SAFETY: `self.0` is a valid Win32 handle owned by this guard.
            let _ = unsafe { CloseHandle(self.0) };
        }
    }

    fn wide_nul(s: &str) -> Vec<u16> {
        OsStr::new(s).encode_wide().chain(std::iter::once(0)).collect()
    }

    fn read_reg_string(hkey: HKEY, name: &str) -> Option<String> {
        let name_wide = wide_nul(name);
        let mut reg_type = REG_VALUE_TYPE(0);
        let mut byte_len = 0u32;
        // SAFETY: Querying value size with `None` buffer on an open read-only registry handle.
        let status = unsafe {
            RegQueryValueExW(
                hkey,
                PCWSTR(name_wide.as_ptr()),
                None,
                Some(&mut reg_type),
                None,
                Some(&mut byte_len),
            )
        };
        if status != ERROR_SUCCESS
            || byte_len == 0
            || byte_len > 32_768
            || (reg_type != REG_SZ && reg_type != REG_EXPAND_SZ)
        {
            return None;
        }
        let mut buf = vec![0u8; byte_len as usize];
        // SAFETY: `buf` has `byte_len` writable bytes matching the queried registry value size.
        let status2 = unsafe {
            RegQueryValueExW(
                hkey,
                PCWSTR(name_wide.as_ptr()),
                None,
                Some(&mut reg_type),
                Some(buf.as_mut_ptr()),
                Some(&mut byte_len),
            )
        };
        if status2 != ERROR_SUCCESS {
            return None;
        }
        let u16_count = (byte_len as usize) / 2;
        let mut wide = Vec::with_capacity(u16_count);
        for &[lo, hi] in buf[..u16_count * 2].as_chunks::<2>().0 {
            let unit = u16::from_le_bytes([lo, hi]);
            if unit == 0 {
                break;
            }
            wide.push(unit);
        }
        let s = String::from_utf16_lossy(&wide).trim().to_owned();
        (!s.is_empty()).then_some(s)
    }

    fn find_exe_in_install_dir(install_location: &str) -> Option<String> {
        let dir = Path::new(install_location.trim().trim_matches('"'));
        let Ok(entries) = std::fs::read_dir(dir) else {
            return None;
        };
        for entry in entries.flatten().take(32) {
            let path = entry.path();
            if path
                .extension()
                .and_then(|e| e.to_str())
                .is_some_and(|e| e.eq_ignore_ascii_case("exe"))
                && let Some(file_name) = path.file_name().and_then(|n| n.to_str())
            {
                let norm = normalize_process_identifier(file_name);
                if !is_ignored_windows_exe(&norm) {
                    return Some(norm);
                }
            }
        }
        None
    }

    fn scan_uninstall_root(root: HKEY, subkey: &str, out: &mut Vec<InstalledApp>) {
        let subkey_wide = wide_nul(subkey);
        let mut parent_raw = HKEY::default();
        // SAFETY: Opening a standard Uninstall registry key with read-only `KEY_READ`.
        if unsafe {
            RegOpenKeyExW(
                root,
                PCWSTR(subkey_wide.as_ptr()),
                Some(0),
                KEY_READ,
                &mut parent_raw,
            )
        } != ERROR_SUCCESS
        {
            return;
        }
        let parent = OwnedRegKey(parent_raw);

        const MAX_WINDOWS_UNINSTALL_KEYS: u32 = 4_096;
        const MAX_CONSECUTIVE_MORE_DATA: u32 = 16;

        let mut index = 0u32;
        let mut consecutive_more_data = 0u32;
        let mut name_buf = [0u16; 256];
        while index < MAX_WINDOWS_UNINSTALL_KEYS {
            let mut name_len = name_buf.len() as u32;
            // SAFETY: Enumerating subkeys into `name_buf` with `name_len` initialized to capacity.
            let status = unsafe {
                RegEnumKeyExW(
                    parent.0,
                    index,
                    Some(PWSTR(name_buf.as_mut_ptr())),
                    &mut name_len,
                    None,
                    None,
                    None,
                    None,
                )
            };
            index = index.saturating_add(1);
            if status == ERROR_NO_MORE_ITEMS {
                break;
            }
            if status == ERROR_MORE_DATA {
                consecutive_more_data += 1;
                if consecutive_more_data >= MAX_CONSECUTIVE_MORE_DATA {
                    break;
                }
                continue;
            }
            if status != ERROR_SUCCESS {
                // Abort cleanly on unrecoverable registry errors (e.g. ERROR_KEY_DELETED,
                // ERROR_ACCESS_DENIED, ERROR_INVALID_HANDLE) instead of looping forever.
                break;
            }
            consecutive_more_data = 0;
            if name_len == 0 {
                continue;
            }
            let child_name = String::from_utf16_lossy(&name_buf[..name_len as usize]);
            let child_wide = wide_nul(&child_name);
            let mut child_raw = HKEY::default();
            // SAFETY: Opening enumerated subkey read-only.
            if unsafe {
                RegOpenKeyExW(
                    parent.0,
                    PCWSTR(child_wide.as_ptr()),
                    Some(0),
                    KEY_READ,
                    &mut child_raw,
                )
            } != ERROR_SUCCESS
            {
                continue;
            }
            let child = OwnedRegKey(child_raw);
            let Some(display_name) = read_reg_string(child.0, "DisplayName") else {
                continue;
            };
            let exe = read_reg_string(child.0, "DisplayIcon")
                .as_deref()
                .and_then(extract_windows_exe_from_display_icon)
                .or_else(|| {
                    read_reg_string(child.0, "InstallLocation")
                        .as_deref()
                        .and_then(find_exe_in_install_dir)
                });
            if let Some(identifier) = exe {
                out.push(InstalledApp {
                    display_name,
                    identifier,
                    source: InstalledAppSource::WindowsRegistry,
                });
            }
        }
    }

    fn scan_running_processes(out: &mut Vec<InstalledApp>) {
        // SAFETY: `CreateToolhelp32Snapshot(TH32CS_SNAPPROCESS, 0)` returns a new snapshot handle.
        let Ok(raw) = (unsafe { CreateToolhelp32Snapshot(TH32CS_SNAPPROCESS, 0) }) else {
            return;
        };
        if raw.is_invalid() || raw == INVALID_HANDLE_VALUE {
            return;
        }
        let snap = OwnedHandle(raw);
        let mut entry = PROCESSENTRY32W {
            dwSize: size_of::<PROCESSENTRY32W>() as u32,
            ..Default::default()
        };
        // SAFETY: `snap.0` is valid and `entry.dwSize` is initialized.
        if unsafe { Process32FirstW(snap.0, &mut entry) }.is_err() {
            return;
        }
        loop {
            let len = entry
                .szExeFile
                .iter()
                .position(|&c| c == 0)
                .unwrap_or(entry.szExeFile.len());
            let raw_exe = String::from_utf16_lossy(&entry.szExeFile[..len]);
            let norm = normalize_process_identifier(&raw_exe);
            if !is_ignored_windows_exe(&norm) {
                let display = raw_exe
                    .strip_suffix(".exe")
                    .or_else(|| raw_exe.strip_suffix(".EXE"))
                    .unwrap_or(&raw_exe)
                    .to_owned();
                out.push(InstalledApp {
                    display_name: display,
                    identifier: norm,
                    source: InstalledAppSource::WindowsRunningProcess,
                });
            }
            // SAFETY: `snap.0` is valid and `entry.dwSize` is set.
            if unsafe { Process32NextW(snap.0, &mut entry) }.is_err() {
                break;
            }
        }
    }

    pub fn discover_windows_apps() -> Vec<InstalledApp> {
        let mut found = Vec::new();
        scan_uninstall_root(
            HKEY_LOCAL_MACHINE,
            r"SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall",
            &mut found,
        );
        scan_uninstall_root(
            HKEY_LOCAL_MACHINE,
            r"SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall",
            &mut found,
        );
        scan_uninstall_root(
            HKEY_CURRENT_USER,
            r"SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall",
            &mut found,
        );
        scan_running_processes(&mut found);
        dedup_and_sort_installed_apps(found)
    }
}

pub fn discover_installed_apps() -> Vec<InstalledApp> {
    #[cfg(target_os = "macos")]
    {
        let mut roots = vec![
            PathBuf::from("/Applications"),
            PathBuf::from("/System/Applications"),
        ];
        if let Ok(home) = std::env::var("HOME") {
            let trimmed = home.trim();
            if !trimmed.is_empty() {
                roots.push(PathBuf::from(trimmed).join("Applications"));
            }
        }
        discover_macos_apps_in_dirs(&roots)
    }
    #[cfg(target_os = "windows")]
    {
        windows_apps::discover_windows_apps()
    }
    #[cfg(not(any(target_os = "macos", target_os = "windows")))]
    {
        Vec::new()
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SystemSettingsPane {
    Microphone,
    SystemAudioRecording,
}

pub fn macos_privacy_uri(pane: SystemSettingsPane) -> &'static str {
    match pane {
        SystemSettingsPane::Microphone => {
            "x-apple.systempreferences:com.apple.preference.security?Privacy_Microphone"
        }
        SystemSettingsPane::SystemAudioRecording => {
            "x-apple.systempreferences:com.apple.preference.security?Privacy_AudioCapture"
        }
    }
}

pub fn windows_settings_uri(pane: SystemSettingsPane) -> &'static str {
    match pane {
        SystemSettingsPane::Microphone => "ms-settings:privacy-microphone",
        SystemSettingsPane::SystemAudioRecording => "ms-settings:sound",
    }
}

pub fn open_system_settings(pane: SystemSettingsPane) -> Result<()> {
    #[cfg(target_os = "macos")]
    {
        let uri = macos_privacy_uri(pane);
        Command::new("open")
            .arg(uri)
            .spawn()
            .with_context(|| format!("failed to open macOS System Settings pane {uri}"))?;
        Ok(())
    }
    #[cfg(target_os = "windows")]
    {
        let uri = windows_settings_uri(pane);
        Command::new("cmd")
            .args(["/C", "start", "", uri])
            .spawn()
            .with_context(|| format!("failed to open Windows Settings pane {uri}"))?;
        Ok(())
    }
    #[cfg(not(any(target_os = "macos", target_os = "windows")))]
    {
        let _ = pane;
        Ok(())
    }
}

/// Shows the system microphone prompt when access was never asked for; `on_done` runs on an
/// arbitrary thread with whether access is granted. Elsewhere it reports `false` at once so the
/// caller falls back to opening System Settings.
pub fn request_microphone_access(on_done: impl FnOnce(bool) + Send + 'static) {
    #[cfg(target_os = "macos")]
    {
        use cidre::{av, blocks};
        let mut on_done = Some(on_done);
        let mut block = blocks::SendBlock::new1(move |granted: bool| {
            if let Some(f) = on_done.take() {
                f(granted);
            }
        });
        let _ = av::CaptureDevice::request_access_for_media_type_ch(
            av::MediaType::audio(),
            &mut block,
        );
    }
    #[cfg(not(target_os = "macos"))]
    on_done(false);
}

pub fn open_directory(path: &Path) -> Result<()> {
    #[cfg(target_os = "macos")]
    {
        Command::new("open")
            .arg(path)
            .spawn()
            .with_context(|| format!("failed to open directory {}", path.display()))?;
        Ok(())
    }
    #[cfg(target_os = "windows")]
    {
        Command::new("explorer")
            .arg(path)
            .spawn()
            .with_context(|| format!("failed to open directory {}", path.display()))?;
        Ok(())
    }
    #[cfg(not(any(target_os = "macos", target_os = "windows")))]
    {
        let _ = path;
        Ok(())
    }
}

/// Strictly validates an HTTP(S) URL for launching in the system browser:
/// - Rejects any whitespace or control characters (including leading/trailing `\r`, `\n`, `\0`, spaces).
/// - Allows only `http://` or `https://` schemes with a valid non-empty host.
/// - Rejects embedded credentials (`user:pass@host`), query strings, fragments, and shell/URI metacharacters.
/// - Returns a normalized URL (`scheme://host[:port][path]` with trailing `/` stripped).
pub fn validate_http_url(url: &str) -> std::result::Result<String, String> {
    if url.is_empty() {
        return Err("URL must not be empty".to_owned());
    }
    if url.chars().any(|c| c.is_whitespace() || c.is_control()) {
        return Err("URL must not contain whitespace or control characters".to_owned());
    }
    validate_server_url(url).map_err(|e| e.to_string())?;

    let (scheme, rest) = url
        .split_once("://")
        .ok_or_else(|| "URL must start with http:// or https://".to_owned())?;
    let (authority, path) = match rest.find('/') {
        Some(idx) => (&rest[..idx], &rest[idx..]),
        None => (rest, ""),
    };

    if let Some(after_open) = authority.strip_prefix('[') {
        let Some((ipv6_host, _)) = after_open.split_once(']') else {
            return Err("URL has an unterminated IPv6 host bracket".to_owned());
        };
        if ipv6_host.parse::<std::net::Ipv6Addr>().is_err() {
            return Err("URL contains an invalid IPv6 host".to_owned());
        }
    } else {
        let host = authority.split_once(':').map_or(authority, |(h, _)| h);
        if host.is_empty()
            || !host
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'.' | b'_'))
            || !host.bytes().any(|b| b.is_ascii_alphanumeric())
        {
            return Err("URL contains an invalid host".to_owned());
        }
    }

    if path
        .chars()
        .any(|c| matches!(c, '"' | '\'' | '`' | '\\' | '<' | '>' | '{' | '}' | '|' | '^'))
    {
        return Err("URL path contains disallowed characters".to_owned());
    }

    let trimmed_path = path.trim_end_matches('/');
    Ok(format!(
        "{}://{}{}",
        scheme.to_ascii_lowercase(),
        authority.to_ascii_lowercase(),
        trimmed_path
    ))
}

/// Trims leading/trailing ASCII spaces from user form input (while still rejecting any control
/// characters or internal whitespace) and validates it as an HTTP(S) URL.
pub fn normalize_user_http_url(raw: &str) -> std::result::Result<String, String> {
    if raw.chars().any(char::is_control) {
        return Err("URL must not contain whitespace or control characters".to_owned());
    }
    validate_http_url(raw.trim_matches(' '))
}

/// Opens a validated `http://` or `https://` URL in the user's default browser without
/// invoking a shell or appending credentials.
pub fn open_http_url(url: &str) -> std::result::Result<(), String> {
    let normalized = validate_http_url(url)?;
    launch_validated_browser_url(&normalized)
}

/// Builds and validates a canonical Web detail URL (`{server_url}/#session={session_id}`)
/// without allowing shell metacharacters, credentials, or invalid session IDs.
pub fn build_session_detail_url(
    server_url: &str,
    session_id: &str,
) -> std::result::Result<String, String> {
    let base = validate_http_url(server_url)?;
    let clean_sid = session_id.trim();
    if clean_sid.is_empty()
        || clean_sid.len() > 128
        || !clean_sid
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_' | b'.'))
    {
        return Err("invalid session_id".to_owned());
    }
    Ok(format!("{base}/#session={clean_sid}"))
}

/// Opens a validated session detail URL (`{server_url}/#session={session_id}`) in the default
/// browser without invoking a shell or appending credentials.
pub fn open_session_detail_url(server_url: &str, session_id: &str) -> std::result::Result<(), String> {
    let url = build_session_detail_url(server_url, session_id)?;
    launch_validated_browser_url(&url)
}

fn launch_validated_browser_url(url: &str) -> std::result::Result<(), String> {
    #[cfg(target_os = "macos")]
    {
        Command::new("/usr/bin/open")
            .arg(url)
            .spawn()
            .map_err(|err| format!("failed to launch browser via /usr/bin/open: {err}"))?;
        Ok(())
    }
    #[cfg(target_os = "windows")]
    {
        use std::ffi::OsStr;
        use std::os::windows::ffi::OsStrExt;
        use windows::Win32::UI::Shell::ShellExecuteW;
        use windows::Win32::UI::WindowsAndMessaging::SW_SHOWNORMAL;
        use windows_core::{PCWSTR, w};

        let wide_url: Vec<u16> = OsStr::new(url)
            .encode_wide()
            .chain(std::iter::once(0))
            .collect();
        // SAFETY: `w!("open")` and `wide_url` are valid NUL-terminated UTF-16 strings
        // that outlive `ShellExecuteW`, and `url` has been validated as http(s) only.
        let res = unsafe {
            ShellExecuteW(
                None,
                w!("open"),
                PCWSTR(wide_url.as_ptr()),
                PCWSTR::null(),
                PCWSTR::null(),
                SW_SHOWNORMAL,
            )
        };
        if (res.0 as usize) <= 32 {
            return Err(format!(
                "failed to open URL in default browser (ShellExecuteW code {})",
                res.0 as usize
            ));
        }
        Ok(())
    }
    #[cfg(not(any(target_os = "macos", target_os = "windows")))]
    {
        let _ = url;
        Err("opening browser URLs is unsupported on this platform".to_owned())
    }
}

/// Displays a native informational dialog for early startup notices (such as duplicate launch
/// conflicts) without requiring an active nsh window. Skipped when `HEARD_DESKTOP_NO_DIALOG=1`.
pub fn show_native_notice_dialog(title: &str, message: &str) {
    if std::env::var("HEARD_DESKTOP_NO_DIALOG")
        .is_ok_and(|v| v == "1" || v.eq_ignore_ascii_case("true"))
    {
        return;
    }

    #[cfg(target_os = "macos")]
    {
        use std::ffi::{CString, c_char, c_void};

        const K_CF_STRING_ENCODING_UTF8: u32 = 0x0800_0100;
        const K_CF_USER_NOTIFICATION_NOTE_ALERT_LEVEL: usize = 1;

        #[link(name = "CoreFoundation", kind = "framework")]
        unsafe extern "C" {
            fn CFStringCreateWithCString(
                alloc: *const c_void,
                c_str: *const c_char,
                encoding: u32,
            ) -> *const c_void;
            fn CFUserNotificationDisplayAlert(
                timeout: f64,
                flags: usize,
                icon_url: *const c_void,
                sound_url: *const c_void,
                localization_url: *const c_void,
                alert_header: *const c_void,
                alert_message: *const c_void,
                default_button_title: *const c_void,
                alternate_button_title: *const c_void,
                other_button_title: *const c_void,
                response_flags: *mut usize,
            ) -> i32;
            fn CFRelease(cf: *const c_void);
        }

        let Ok(c_title) = CString::new(title) else {
            return;
        };
        let Ok(c_msg) = CString::new(message) else {
            return;
        };
        // SAFETY: `c_title` and `c_msg` are valid NUL-terminated UTF-8 strings; both CFStrings
        // are released immediately after `CFUserNotificationDisplayAlert` returns.
        unsafe {
            let cf_title = CFStringCreateWithCString(
                std::ptr::null(),
                c_title.as_ptr(),
                K_CF_STRING_ENCODING_UTF8,
            );
            let cf_msg = CFStringCreateWithCString(
                std::ptr::null(),
                c_msg.as_ptr(),
                K_CF_STRING_ENCODING_UTF8,
            );
            if !cf_title.is_null() && !cf_msg.is_null() {
                let mut flags: usize = 0;
                let _ = CFUserNotificationDisplayAlert(
                    30.0,
                    K_CF_USER_NOTIFICATION_NOTE_ALERT_LEVEL,
                    std::ptr::null(),
                    std::ptr::null(),
                    std::ptr::null(),
                    cf_title,
                    cf_msg,
                    std::ptr::null(),
                    std::ptr::null(),
                    std::ptr::null(),
                    &mut flags,
                );
            }
            if !cf_title.is_null() {
                CFRelease(cf_title);
            }
            if !cf_msg.is_null() {
                CFRelease(cf_msg);
            }
        }
    }

    #[cfg(target_os = "windows")]
    {
        use std::ffi::OsStr;
        use std::os::windows::ffi::OsStrExt;
        use windows::Win32::UI::WindowsAndMessaging::{MB_ICONINFORMATION, MB_OK, MessageBoxW};
        use windows_core::PCWSTR;

        let wide_title: Vec<u16> = OsStr::new(title)
            .encode_wide()
            .chain(std::iter::once(0))
            .collect();
        let wide_msg: Vec<u16> = OsStr::new(message)
            .encode_wide()
            .chain(std::iter::once(0))
            .collect();
        // SAFETY: `wide_title` and `wide_msg` are valid NUL-terminated UTF-16 strings that
        // outlive `MessageBoxW`.
        unsafe {
            let _ = MessageBoxW(
                None,
                PCWSTR(wide_msg.as_ptr()),
                PCWSTR(wide_title.as_ptr()),
                MB_OK | MB_ICONINFORMATION,
            );
        }
    }

    #[cfg(not(any(target_os = "macos", target_os = "windows")))]
    {
        let _ = (title, message);
    }
}

pub fn detect_locale_from_env_vars(
    lc_all: Option<&str>,
    lc_messages: Option<&str>,
    lang: Option<&str>,
) -> Locale {
    resolve_locale_from_tags([lc_all, lc_messages, lang].into_iter().flatten())
}

fn detect_env_locale() -> Locale {
    let lc_all = std::env::var("LC_ALL").ok();
    let lc_messages = std::env::var("LC_MESSAGES").ok();
    let lang = std::env::var("LANG").ok();
    detect_locale_from_env_vars(lc_all.as_deref(), lc_messages.as_deref(), lang.as_deref())
}

#[cfg(target_os = "macos")]
fn detect_macos_preferred_languages() -> Vec<String> {
    use std::ffi::{CStr, c_char, c_void};

    const K_CF_STRING_ENCODING_UTF8: u32 = 0x0800_0100;

    #[link(name = "CoreFoundation", kind = "framework")]
    unsafe extern "C" {
        fn CFLocaleCopyPreferredLanguages() -> *const c_void;
        fn CFArrayGetCount(the_array: *const c_void) -> isize;
        fn CFArrayGetValueAtIndex(the_array: *const c_void, idx: isize) -> *const c_void;
        fn CFStringGetCString(
            the_string: *const c_void,
            buffer: *mut c_char,
            buffer_size: isize,
            encoding: u32,
        ) -> u8;
        fn CFRelease(cf: *const c_void);
    }

    struct CfOwned(*const c_void);
    impl Drop for CfOwned {
        fn drop(&mut self) {
            if !self.0.is_null() {
                // SAFETY: `self.0` was created by `CFLocaleCopyPreferredLanguages` and is owned here.
                unsafe { CFRelease(self.0) };
            }
        }
    }

    // SAFETY: `CFLocaleCopyPreferredLanguages` returns an owned CFArrayRef of CFStringRef (or null).
    let arr = CfOwned(unsafe { CFLocaleCopyPreferredLanguages() });
    if arr.0.is_null() {
        return Vec::new();
    }
    // SAFETY: `arr.0` is a valid non-null CFArrayRef.
    let count = unsafe { CFArrayGetCount(arr.0) }.clamp(0, 16);
    let mut tags = Vec::with_capacity(count as usize);
    for idx in 0..count {
        // SAFETY: `idx` is within `0..count` on valid CFArrayRef `arr.0`.
        let cf_str = unsafe { CFArrayGetValueAtIndex(arr.0, idx) };
        if cf_str.is_null() {
            continue;
        }
        let mut buf = [0 as c_char; 128];
        // SAFETY: `cf_str` is a valid CFStringRef element from `CFLocaleCopyPreferredLanguages`;
        // `buf` is a writable stack buffer of length `buf.len()`.
        let ok = unsafe {
            CFStringGetCString(
                cf_str,
                buf.as_mut_ptr(),
                buf.len() as isize,
                K_CF_STRING_ENCODING_UTF8,
            )
        };
        if ok != 0 {
            // SAFETY: `CFStringGetCString` guarantees NUL-termination when returning non-zero.
            if let Ok(s) = unsafe { CStr::from_ptr(buf.as_ptr()) }.to_str() {
                let trimmed = s.trim();
                if !trimmed.is_empty() {
                    tags.push(trimmed.to_owned());
                }
            }
        }
    }
    tags
}

/// Parses a Windows double-NUL-terminated (`REG_MULTI_SZ`) UTF-16 language list into tags.
pub fn parse_windows_multi_sz_tags(buf: &[u16]) -> Vec<String> {
    let mut tags = Vec::new();
    let mut start = 0usize;
    while start < buf.len() {
        let Some(rel_end) = buf[start..].iter().position(|&c| c == 0) else {
            let tail = String::from_utf16_lossy(&buf[start..]).trim().to_owned();
            if !tail.is_empty() {
                tags.push(tail);
            }
            break;
        };
        if rel_end == 0 {
            break;
        }
        let item = String::from_utf16_lossy(&buf[start..start + rel_end])
            .trim()
            .to_owned();
        if !item.is_empty() {
            tags.push(item);
        }
        start += rel_end + 1;
    }
    tags
}

#[cfg(target_os = "windows")]
fn detect_windows_preferred_ui_languages() -> Vec<String> {
    use windows::Win32::Globalization::{GetUserPreferredUILanguages, MUI_LANGUAGE_NAME};
    use windows_core::PWSTR;

    const MAX_UI_LANG_BUFFER_UNITS: u32 = 4_096;

    let mut num_languages = 0u32;
    let mut buf_len = 0u32;
    // SAFETY: Passing `None` buffer queries required UTF-16 length in `buf_len`.
    if unsafe {
        GetUserPreferredUILanguages(MUI_LANGUAGE_NAME, &mut num_languages, None, &mut buf_len)
    }
    .is_err()
        || buf_len == 0
        || buf_len > MAX_UI_LANG_BUFFER_UNITS
    {
        return Vec::new();
    }

    let mut buf = vec![0u16; buf_len as usize];
    // SAFETY: `buf` has `buf_len` writable UTF-16 units matching the queried size.
    if unsafe {
        GetUserPreferredUILanguages(
            MUI_LANGUAGE_NAME,
            &mut num_languages,
            Some(PWSTR(buf.as_mut_ptr())),
            &mut buf_len,
        )
    }
    .is_err()
    {
        return Vec::new();
    }

    let used = (buf_len as usize).min(buf.len());
    parse_windows_multi_sz_tags(&buf[..used])
}

#[cfg(target_os = "windows")]
fn detect_windows_user_locale_name() -> Option<String> {
    use windows::Win32::Globalization::GetUserDefaultLocaleName;

    let mut buf = [0u16; 128];
    // SAFETY: `buf` is a valid writable UTF-16 buffer passed to `GetUserDefaultLocaleName`.
    let len = unsafe { GetUserDefaultLocaleName(&mut buf) };
    if len <= 1 {
        return None;
    }
    let slice_len = ((len as usize).saturating_sub(1)).min(buf.len());
    let actual_len = buf[..slice_len]
        .iter()
        .position(|&c| c == 0)
        .unwrap_or(slice_len);
    let tag = String::from_utf16_lossy(&buf[..actual_len]).trim().to_owned();
    (!tag.is_empty()).then_some(tag)
}

/// Applies Heard's native Retina menu bar icon (`22×16 pt` @2x) directly to the process's
/// `NSStatusBarButton` on macOS so idle state uses AppKit's native `isTemplate = true` tinting
/// (automatically matching dark/light wallpapers even in Light Mode) and recording state matches
/// the status bar button's actual `effectiveAppearance`.
#[cfg(target_os = "macos")]
pub fn sync_macos_tray_icon(recording: bool) {
    #[cfg(test)]
    {
        let _ = recording;
        return;
    }

    #[cfg(not(test))]
    macos_tray_icon::schedule_sync(recording);
}

#[cfg(not(target_os = "macos"))]
pub fn sync_macos_tray_icon(_recording: bool) {}

#[cfg(all(target_os = "macos", not(test)))]
mod macos_tray_icon {
    use crate::icons::{MACOS_TRAY_ICON_SIZE_PT, macos_tray_icon_png};
    use std::cell::Cell;
    use std::ffi::{c_char, c_void};
    use std::sync::atomic::{AtomicBool, Ordering};

    #[repr(C)]
    #[derive(Clone, Copy)]
    struct NsSize {
        width: f64,
        height: f64,
    }

    const DISPATCH_TIME_NOW: u64 = 0;
    const INITIAL_RETRIES: usize = 6;
    const RETRY_DELAY_NS: i64 = 50_000_000;

    static DESIRED_RECORDING: AtomicBool = AtomicBool::new(false);

    #[derive(Clone, Copy, PartialEq, Eq)]
    struct AppliedState {
        button_ptr: usize,
        image_ptr: usize,
        recording: bool,
        is_dark_menu_bar: bool,
    }

    thread_local! {
        static LAST_APPLIED: Cell<Option<AppliedState>> = const { Cell::new(None) };
    }

    #[link(name = "objc")]
    unsafe extern "C" {
        fn objc_getClass(name: *const c_char) -> *mut c_void;
        fn sel_registerName(name: *const c_char) -> *mut c_void;
        fn objc_msgSend();
        fn objc_autoreleasePoolPush() -> *mut c_void;
        fn objc_autoreleasePoolPop(pool: *mut c_void);
    }

    #[link(name = "System")]
    unsafe extern "C" {
        static _dispatch_main_q: u8;
        fn dispatch_async_f(
            queue: *mut c_void,
            context: *mut c_void,
            work: unsafe extern "C" fn(*mut c_void),
        );
        fn dispatch_after_f(
            when: u64,
            queue: *mut c_void,
            context: *mut c_void,
            work: unsafe extern "C" fn(*mut c_void),
        );
        fn dispatch_time(when: u64, delta: i64) -> u64;
    }

    #[link(name = "AppKit", kind = "framework")]
    unsafe extern "C" {
        static NSAppearanceNameAqua: *mut c_void;
        static NSAppearanceNameDarkAqua: *mut c_void;
    }

    struct AutoreleasePool(*mut c_void);
    impl AutoreleasePool {
        fn push() -> Self {
            // SAFETY: Paired with `objc_autoreleasePoolPop` in `Drop`.
            Self(unsafe { objc_autoreleasePoolPush() })
        }
    }
    impl Drop for AutoreleasePool {
        fn drop(&mut self) {
            if !self.0.is_null() {
                // SAFETY: `self.0` was returned by `objc_autoreleasePoolPush`.
                unsafe { objc_autoreleasePoolPop(self.0) };
            }
        }
    }

    unsafe fn msg_ptr0(obj: *mut c_void, sel: *mut c_void) -> *mut c_void {
        let f: unsafe extern "C" fn(*mut c_void, *mut c_void) -> *mut c_void =
            unsafe { std::mem::transmute(objc_msgSend as *const ()) };
        unsafe { f(obj, sel) }
    }

    unsafe fn msg_usize0(obj: *mut c_void, sel: *mut c_void) -> usize {
        let f: unsafe extern "C" fn(*mut c_void, *mut c_void) -> usize =
            unsafe { std::mem::transmute(objc_msgSend as *const ()) };
        unsafe { f(obj, sel) }
    }

    unsafe fn msg_ptr1_usize(obj: *mut c_void, sel: *mut c_void, idx: usize) -> *mut c_void {
        let f: unsafe extern "C" fn(*mut c_void, *mut c_void, usize) -> *mut c_void =
            unsafe { std::mem::transmute(objc_msgSend as *const ()) };
        unsafe { f(obj, sel, idx) }
    }

    unsafe fn msg_ptr1_ptr(obj: *mut c_void, sel: *mut c_void, arg: *mut c_void) -> *mut c_void {
        let f: unsafe extern "C" fn(*mut c_void, *mut c_void, *mut c_void) -> *mut c_void =
            unsafe { std::mem::transmute(objc_msgSend as *const ()) };
        unsafe { f(obj, sel, arg) }
    }

    unsafe fn msg_bool1_ptr(obj: *mut c_void, sel: *mut c_void, arg: *mut c_void) -> bool {
        let f: unsafe extern "C" fn(*mut c_void, *mut c_void, *mut c_void) -> i8 =
            unsafe { std::mem::transmute(objc_msgSend as *const ()) };
        unsafe { f(obj, sel, arg) != 0 }
    }

    unsafe fn msg_void0(obj: *mut c_void, sel: *mut c_void) {
        let f: unsafe extern "C" fn(*mut c_void, *mut c_void) =
            unsafe { std::mem::transmute(objc_msgSend as *const ()) };
        unsafe { f(obj, sel) }
    }

    unsafe fn msg_void1_ptr(obj: *mut c_void, sel: *mut c_void, arg: *mut c_void) {
        let f: unsafe extern "C" fn(*mut c_void, *mut c_void, *mut c_void) =
            unsafe { std::mem::transmute(objc_msgSend as *const ()) };
        unsafe { f(obj, sel, arg) }
    }

    unsafe fn msg_void1_bool(obj: *mut c_void, sel: *mut c_void, flag: bool) {
        let f: unsafe extern "C" fn(*mut c_void, *mut c_void, i8) =
            unsafe { std::mem::transmute(objc_msgSend as *const ()) };
        unsafe { f(obj, sel, i8::from(flag)) }
    }

    unsafe fn msg_void1_size(obj: *mut c_void, sel: *mut c_void, sz: NsSize) {
        let f: unsafe extern "C" fn(*mut c_void, *mut c_void, NsSize) =
            unsafe { std::mem::transmute(objc_msgSend as *const ()) };
        unsafe { f(obj, sel, sz) }
    }

    unsafe fn find_status_bar_button_in_view(
        view: *mut c_void,
        button_cls: *mut c_void,
        sel_is_kind: *mut c_void,
        sel_subviews: *mut c_void,
        sel_count: *mut c_void,
        sel_object_at: *mut c_void,
    ) -> *mut c_void {
        if view.is_null() {
            return std::ptr::null_mut();
        }
        if unsafe { msg_bool1_ptr(view, sel_is_kind, button_cls) } {
            return view;
        }
        let subviews = unsafe { msg_ptr0(view, sel_subviews) };
        if subviews.is_null() {
            return std::ptr::null_mut();
        }
        let count = unsafe { msg_usize0(subviews, sel_count) };
        for i in 0..count {
            let sub = unsafe { msg_ptr1_usize(subviews, sel_object_at, i) };
            let found = unsafe {
                find_status_bar_button_in_view(
                    sub,
                    button_cls,
                    sel_is_kind,
                    sel_subviews,
                    sel_count,
                    sel_object_at,
                )
            };
            if !found.is_null() {
                return found;
            }
        }
        std::ptr::null_mut()
    }

    unsafe fn find_status_bar_button() -> *mut c_void {
        let ns_app_cls = unsafe { objc_getClass(c"NSApplication".as_ptr()) };
        let button_cls = unsafe { objc_getClass(c"NSStatusBarButton".as_ptr()) };
        if ns_app_cls.is_null() || button_cls.is_null() {
            return std::ptr::null_mut();
        }
        let sel_shared = unsafe { sel_registerName(c"sharedApplication".as_ptr()) };
        let app = unsafe { msg_ptr0(ns_app_cls, sel_shared) };
        if app.is_null() {
            return std::ptr::null_mut();
        }
        let sel_windows = unsafe { sel_registerName(c"windows".as_ptr()) };
        let windows = unsafe { msg_ptr0(app, sel_windows) };
        if windows.is_null() {
            return std::ptr::null_mut();
        }
        let sel_count = unsafe { sel_registerName(c"count".as_ptr()) };
        let sel_object_at = unsafe { sel_registerName(c"objectAtIndex:".as_ptr()) };
        let sel_content_view = unsafe { sel_registerName(c"contentView".as_ptr()) };
        let sel_is_kind = unsafe { sel_registerName(c"isKindOfClass:".as_ptr()) };
        let sel_subviews = unsafe { sel_registerName(c"subviews".as_ptr()) };

        let count = unsafe { msg_usize0(windows, sel_count) };
        for i in 0..count {
            let win = unsafe { msg_ptr1_usize(windows, sel_object_at, i) };
            if win.is_null() {
                continue;
            }
            let content_view = unsafe { msg_ptr0(win, sel_content_view) };
            let found = unsafe {
                find_status_bar_button_in_view(
                    content_view,
                    button_cls,
                    sel_is_kind,
                    sel_subviews,
                    sel_count,
                    sel_object_at,
                )
            };
            if !found.is_null() {
                return found;
            }
        }
        std::ptr::null_mut()
    }

    unsafe fn button_uses_dark_menu_bar(button: *mut c_void) -> bool {
        let sel_effective = unsafe { sel_registerName(c"effectiveAppearance".as_ptr()) };
        let appearance = unsafe { msg_ptr0(button, sel_effective) };
        if appearance.is_null() {
            return false;
        }
        let ns_array_cls = unsafe { objc_getClass(c"NSArray".as_ptr()) };
        if ns_array_cls.is_null() {
            return false;
        }
        let aqua = unsafe { NSAppearanceNameAqua };
        let dark_aqua = unsafe { NSAppearanceNameDarkAqua };
        if aqua.is_null() || dark_aqua.is_null() {
            return false;
        }
        let names = [aqua, dark_aqua];
        let sel_array_with = unsafe { sel_registerName(c"arrayWithObjects:count:".as_ptr()) };
        let array_fn: unsafe extern "C" fn(
            *mut c_void,
            *mut c_void,
            *const *mut c_void,
            usize,
        ) -> *mut c_void = unsafe { std::mem::transmute(objc_msgSend as *const ()) };
        let arr = unsafe { array_fn(ns_array_cls, sel_array_with, names.as_ptr(), names.len()) };
        if arr.is_null() {
            return false;
        }
        let sel_best_match =
            unsafe { sel_registerName(c"bestMatchFromAppearancesWithNames:".as_ptr()) };
        let best = unsafe { msg_ptr1_ptr(appearance, sel_best_match, arr) };
        if best.is_null() {
            return false;
        }
        let sel_is_equal = unsafe { sel_registerName(c"isEqualToString:".as_ptr()) };
        unsafe { msg_bool1_ptr(best, sel_is_equal, dark_aqua) }
    }

    unsafe extern "C" fn apply_trampoline(ctx: *mut c_void) {
        let retries_left = ctx as usize;
        let _pool = AutoreleasePool::push();

        let button = unsafe { find_status_bar_button() };
        if button.is_null() {
            if retries_left > 0 {
                let main_q = (&raw const _dispatch_main_q).cast::<c_void>().cast_mut();
                let when = unsafe { dispatch_time(DISPATCH_TIME_NOW, RETRY_DELAY_NS) };
                unsafe {
                    dispatch_after_f(
                        when,
                        main_q,
                        (retries_left - 1) as *mut c_void,
                        apply_trampoline,
                    );
                }
            }
            return;
        }

        let recording = DESIRED_RECORDING.load(Ordering::Acquire);
        let is_dark_menu_bar = unsafe { button_uses_dark_menu_bar(button) };

        let sel_image = unsafe { sel_registerName(c"image".as_ptr()) };
        let cur_image = unsafe { msg_ptr0(button, sel_image) };
        if let Some(prev) = LAST_APPLIED.get()
            && prev.button_ptr == button as usize
            && prev.image_ptr == cur_image as usize
            && prev.recording == recording
            && (!recording || prev.is_dark_menu_bar == is_dark_menu_bar)
        {
            return;
        }

        let (png_bytes, is_template) = macos_tray_icon_png(is_dark_menu_bar, recording);
        let ns_data_cls = unsafe { objc_getClass(c"NSData".as_ptr()) };
        let ns_image_cls = unsafe { objc_getClass(c"NSImage".as_ptr()) };
        if ns_data_cls.is_null() || ns_image_cls.is_null() {
            return;
        }
        let sel_data_with = unsafe { sel_registerName(c"dataWithBytes:length:".as_ptr()) };
        let data_fn: unsafe extern "C" fn(
            *mut c_void,
            *mut c_void,
            *const c_void,
            usize,
        ) -> *mut c_void = unsafe { std::mem::transmute(objc_msgSend as *const ()) };
        let ns_data = unsafe {
            data_fn(
                ns_data_cls,
                sel_data_with,
                png_bytes.as_ptr().cast::<c_void>(),
                png_bytes.len(),
            )
        };
        if ns_data.is_null() {
            return;
        }

        let sel_alloc = unsafe { sel_registerName(c"alloc".as_ptr()) };
        let sel_init_with_data = unsafe { sel_registerName(c"initWithData:".as_ptr()) };
        let raw_img = unsafe { msg_ptr0(ns_image_cls, sel_alloc) };
        let ns_image = unsafe { msg_ptr1_ptr(raw_img, sel_init_with_data, ns_data) };
        if ns_image.is_null() {
            return;
        }

        let sel_set_size = unsafe { sel_registerName(c"setSize:".as_ptr()) };
        let sel_set_template = unsafe { sel_registerName(c"setTemplate:".as_ptr()) };
        let sel_set_image = unsafe { sel_registerName(c"setImage:".as_ptr()) };
        let sel_release = unsafe { sel_registerName(c"release".as_ptr()) };

        let (w, h) = MACOS_TRAY_ICON_SIZE_PT;
        unsafe {
            msg_void1_size(ns_image, sel_set_size, NsSize { width: w, height: h });
            msg_void1_bool(ns_image, sel_set_template, is_template);
            msg_void1_ptr(button, sel_set_image, ns_image);
            LAST_APPLIED.set(Some(AppliedState {
                button_ptr: button as usize,
                image_ptr: ns_image as usize,
                recording,
                is_dark_menu_bar,
            }));
            msg_void0(ns_image, sel_release);
        }
    }

    pub fn schedule_sync(recording: bool) {
        DESIRED_RECORDING.store(recording, Ordering::Release);
        let main_q = (&raw const _dispatch_main_q).cast::<c_void>().cast_mut();
        // SAFETY: `main_q` is libdispatch's static main serial queue and `apply_trampoline`
        // runs exclusively on the main thread with a small integer retry count encoded in `ctx`.
        unsafe {
            dispatch_async_f(main_q, INITIAL_RETRIES as *mut c_void, apply_trampoline);
        }
    }
}

/// Detects the OS preferred UI language, falling back to `LC_ALL` / `LC_MESSAGES` / `LANG`.
pub fn detect_system_locale() -> Locale {
    #[cfg(target_os = "macos")]
    {
        let langs = detect_macos_preferred_languages();
        if let Some(locale) = langs.iter().find_map(|tag| parse_locale_tag(tag)) {
            return locale;
        }
        detect_env_locale()
    }
    #[cfg(target_os = "windows")]
    {
        let ui_langs = detect_windows_preferred_ui_languages();
        if let Some(locale) = ui_langs.iter().find_map(|tag| parse_locale_tag(tag)) {
            return locale;
        }
        if let Some(tag) = detect_windows_user_locale_name()
            && let Some(locale) = parse_locale_tag(&tag)
        {
            return locale;
        }
        detect_env_locale()
    }
    #[cfg(not(any(target_os = "macos", target_os = "windows")))]
    {
        detect_env_locale()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn privacy_uris_match_platform_schemes() {
        assert_eq!(
            macos_privacy_uri(SystemSettingsPane::Microphone),
            "x-apple.systempreferences:com.apple.preference.security?Privacy_Microphone"
        );
        assert_eq!(
            macos_privacy_uri(SystemSettingsPane::SystemAudioRecording),
            "x-apple.systempreferences:com.apple.preference.security?Privacy_AudioCapture"
        );
        assert_eq!(
            windows_settings_uri(SystemSettingsPane::Microphone),
            "ms-settings:privacy-microphone"
        );
        assert_eq!(
            windows_settings_uri(SystemSettingsPane::SystemAudioRecording),
            "ms-settings:sound"
        );
    }

    #[test]
    fn validate_http_url_accepts_valid_http_and_https_urls() {
        assert_eq!(
            validate_http_url("http://127.0.0.1:8080").unwrap(),
            "http://127.0.0.1:8080"
        );
        assert_eq!(
            validate_http_url("https://heard.example.com/").unwrap(),
            "https://heard.example.com"
        );
        assert_eq!(
            validate_http_url("HTTPS://Heard.Example.COM:8443/Console/").unwrap(),
            "https://heard.example.com:8443/Console"
        );
        assert_eq!(
            validate_http_url("http://[::1]:8080/").unwrap(),
            "http://[::1]:8080"
        );
        assert_eq!(
            validate_http_url("https://[::1]:8080").unwrap(),
            "https://[::1]:8080"
        );
        assert_eq!(
            normalize_user_http_url("  https://heard.example.com/  ").unwrap(),
            "https://heard.example.com"
        );
    }

    #[test]
    fn validate_http_url_rejects_unsafe_schemes_whitespace_control_and_creds() {
        for bad in [
            "",
            "   ",
            "file:///etc/passwd",
            "javascript:alert(1)",
            "data:text/html,<script>alert(1)</script>",
            "ftp://example.com",
            "ms-settings:privacy-microphone",
            "heard.example.com",
            "http://",
            "https:///console",
            "https://:8080",
            "https://...",
            "https://[:::]",
            "https://[2001:db8:::1]:8080",
            "https://[]",
            " https://heard.example.com",
            "https://heard.example.com ",
            "https://heard.example.com/path with space",
            "https://heard.example.com\n",
            "https://heard.example.com\r\n",
            "https://heard.example.com\0",
            "https://user:pass@heard.example.com",
            "https://token@heard.example.com",
            "https://heard.example.com?token=secret",
            "https://heard.example.com#section",
            "https://heard.example.com:0",
            "https://heard.example.com:70000",
            "https://heard.example.com/\"bad\"",
        ] {
            assert!(
                validate_http_url(bad).is_err(),
                "expected validate_http_url({bad:?}) to fail"
            );
        }

        // open_http_url itself must reject invalid URLs before attempting to spawn anything.
        assert!(open_http_url("file:///etc/passwd").is_err());
        assert!(open_http_url("javascript:alert(1)").is_err());
        assert!(open_http_url("https://heard.example.com\n").is_err());
        assert!(normalize_user_http_url("https://heard.example.com\n").is_err());
    }

    #[test]
    fn windows_display_icon_extraction_and_dedup_sorting_work() {
        assert_eq!(
            extract_windows_exe_from_display_icon(r#""C:\Program Files\Zoom\bin\Zoom.exe",0"#)
                .as_deref(),
            Some("zoom.exe")
        );
        assert_eq!(
            extract_windows_exe_from_display_icon(r"C:\Apps\WeLink\WeLink.exe,-101").as_deref(),
            Some("welink.exe")
        );
        assert_eq!(
            extract_windows_exe_from_display_icon(r"C:\Apps\App\unins000.exe"),
            None
        );
        assert_eq!(
            extract_windows_exe_from_display_icon(r"C:\Windows\System32\svchost.exe"),
            None
        );
        assert_eq!(
            extract_windows_exe_from_display_icon(r"C:\Apps\Heard\heard-desktop.exe"),
            None
        );

        let deduped = dedup_and_sort_installed_apps(vec![
            InstalledApp {
                display_name: "discord".to_owned(),
                identifier: "Discord.exe".to_owned(),
                source: InstalledAppSource::WindowsRunningProcess,
            },
            InstalledApp {
                display_name: "Discord".to_owned(),
                identifier: "discord.exe".to_owned(),
                source: InstalledAppSource::WindowsRegistry,
            },
            InstalledApp {
                display_name: "Heard".to_owned(),
                identifier: "app.heard.desktop".to_owned(),
                source: InstalledAppSource::MacosApplications,
            },
            InstalledApp {
                display_name: "Alpha Meet".to_owned(),
                identifier: "com.alpha.meet".to_owned(),
                source: InstalledAppSource::MacosApplications,
            },
        ]);
        assert_eq!(deduped.len(), 2);
        assert_eq!(deduped[0].display_name, "Alpha Meet");
        assert_eq!(deduped[1].display_name, "Discord");
        assert_eq!(deduped[1].source, InstalledAppSource::WindowsRegistry);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn macos_app_discovery_parses_xml_and_binary_plists_and_respects_depth_limit() {
        use std::fs;
        use std::sync::atomic::{AtomicU64, Ordering};

        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let root = std::env::temp_dir().join(format!("hd-apps-{}-{id}", std::process::id()));
        let _ = fs::remove_dir_all(&root);

        let write_bundle = |bundle_path: &Path, bundle_id: &str, name: &str| {
            let contents = bundle_path.join("Contents");
            fs::create_dir_all(&contents).unwrap();
            let plist = format!(
                r#"<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>{bundle_id}</string>
<key>CFBundleDisplayName</key><string>{name}</string>
</dict></plist>"#
            );
            fs::write(contents.join("Info.plist"), plist).unwrap();
        };

        // Depth 1: XML plist
        write_bundle(&root.join("Discord.app"), "com.hnc.Discord", "Discord");
        // Depth 1: self app must be ignored
        write_bundle(&root.join("Heard.app"), "app.heard.desktop", "Heard");
        // Depth 2: binary plist inside subfolder
        let nested_app = root.join("Office").join("WeLink.app");
        write_bundle(&nested_app, "com.huawei.welink", "WeLink");
        let status = Command::new("/usr/bin/plutil")
            .args(["-convert", "binary1"])
            .arg(nested_app.join("Contents/Info.plist"))
            .status()
            .unwrap();
        assert!(status.success(), "plutil binary conversion failed");
        // Depth 3: exceeds MAX_MACOS_APP_SCAN_DEPTH (2), must be skipped
        write_bundle(
            &root.join("Deep").join("Sub").join("TooDeep.app"),
            "com.example.toodeep",
            "TooDeep",
        );

        let discovered = discover_macos_apps_in_dirs(std::slice::from_ref(&root));
        assert_eq!(discovered.len(), 2);
        assert_eq!(discovered[0].identifier, "com.hnc.discord");
        assert_eq!(discovered[0].display_name, "Discord");
        assert_eq!(discovered[1].identifier, "com.huawei.welink");
        assert_eq!(discovered[1].display_name, "WeLink");

        let _ = fs::remove_dir_all(&root);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn macos_app_discovery_skips_symlinks_fifos_and_oversized_plists_without_blocking() {
        use std::fs;
        use std::os::unix::fs::symlink;
        use std::process::Command;
        use std::time::{Duration, Instant};

        let root = std::env::temp_dir().join(format!(
            "heard-desktop-macos-safety-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&root);
        fs::create_dir_all(&root).unwrap();

        // 1. Valid normal bundle
        let valid_contents = root.join("Valid.app/Contents");
        fs::create_dir_all(&valid_contents).unwrap();
        fs::write(
            valid_contents.join("Info.plist"),
            r#"<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>com.example.valid</string>
<key>CFBundleDisplayName</key><string>Valid App</string>
</dict></plist>"#,
        )
        .unwrap();

        // 2. Symlinked .app bundle pointing at Valid.app (must be skipped)
        symlink(root.join("Valid.app"), root.join("LinkedBundle.app")).unwrap();

        // 3. Bundle whose Info.plist is a symlink (must be skipped)
        let sym_plist_contents = root.join("SymlinkPlist.app/Contents");
        fs::create_dir_all(&sym_plist_contents).unwrap();
        symlink(
            valid_contents.join("Info.plist"),
            sym_plist_contents.join("Info.plist"),
        )
        .unwrap();

        // 4. Bundle whose Info.plist is a real FIFO (would hang forever if opened blocking!)
        let fifo_contents = root.join("FifoApp.app/Contents");
        fs::create_dir_all(&fifo_contents).unwrap();
        let fifo_path = fifo_contents.join("Info.plist");
        let mkfifo_status = Command::new("/usr/bin/mkfifo")
            .arg(&fifo_path)
            .status()
            .unwrap();
        assert!(mkfifo_status.success(), "mkfifo failed");

        // 5. Oversized Info.plist > 256 KiB (must be skipped)
        let big_contents = root.join("HugePlist.app/Contents");
        fs::create_dir_all(&big_contents).unwrap();
        let padding = "a".repeat(300 * 1024);
        fs::write(
            big_contents.join("Info.plist"),
            format!(
                r#"<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>com.example.huge</string>
<key>CFBundleDisplayName</key><string>{padding}</string>
</dict></plist>"#
            ),
        )
        .unwrap();

        let started = Instant::now();
        let discovered = discover_macos_apps_in_dirs(std::slice::from_ref(&root));
        assert!(
            started.elapsed() < Duration::from_secs(2),
            "discovery must skip FIFO immediately without blocking"
        );
        assert_eq!(discovered.len(), 1);
        assert_eq!(discovered[0].identifier, "com.example.valid");
        assert_eq!(discovered[0].display_name, "Valid App");

        let _ = fs::remove_dir_all(&root);
    }

    #[test]
    fn detect_locale_from_env_vars_respects_precedence_and_defaults_to_english() {
        assert_eq!(
            detect_locale_from_env_vars(Some("zh_CN.UTF-8"), Some("en_US.UTF-8"), Some("en_US")),
            Locale::ZhCn
        );
        assert_eq!(
            detect_locale_from_env_vars(Some(""), Some("zh_CN.UTF-8"), Some("en_US")),
            Locale::ZhCn
        );
        assert_eq!(
            detect_locale_from_env_vars(None, None, Some("zh-Hans-CN")),
            Locale::ZhCn
        );
        assert_eq!(
            detect_locale_from_env_vars(Some("en_US.UTF-8"), Some("zh_CN.UTF-8"), None),
            Locale::En
        );
        assert_eq!(
            detect_locale_from_env_vars(Some("C"), None, Some("zh_CN.UTF-8")),
            Locale::En
        );
        assert_eq!(
            detect_locale_from_env_vars(Some("C.UTF-8"), None, Some("zh_CN.UTF-8")),
            Locale::En
        );
        assert_eq!(
            detect_locale_from_env_vars(Some(".UTF-8"), None, Some("zh_CN.UTF-8")),
            Locale::ZhCn
        );
        assert_eq!(
            detect_locale_from_env_vars(None, None, Some("ja_JP.UTF-8")),
            Locale::En
        );
        assert_eq!(detect_locale_from_env_vars(None, None, None), Locale::En);
    }

    #[test]
    fn parse_windows_multi_sz_tags_splits_double_nul_utf16_list() {
        let mut buf: Vec<u16> = "zh-Hans-CN\0en-US\0\0".encode_utf16().collect();
        assert_eq!(
            parse_windows_multi_sz_tags(&buf),
            vec!["zh-Hans-CN".to_owned(), "en-US".to_owned()]
        );
        assert_eq!(
            resolve_locale_from_tags(
                parse_windows_multi_sz_tags(&buf)
                    .iter()
                    .map(String::as_str)
            ),
            Locale::ZhCn
        );

        buf = "\0\0".encode_utf16().collect();
        assert!(parse_windows_multi_sz_tags(&buf).is_empty());
    }

    #[test]
    fn detect_system_locale_executes_without_panicking() {
        let locale = detect_system_locale();
        assert!(matches!(locale, Locale::ZhCn | Locale::En));
    }
}
