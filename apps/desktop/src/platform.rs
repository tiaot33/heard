use anyhow::{Context, Result};
use heard_recorder::cli::validate_server_url;
use std::path::Path;
use std::process::Command;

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

    #[cfg(target_os = "macos")]
    {
        Command::new("/usr/bin/open")
            .arg(&normalized)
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

        let wide_url: Vec<u16> = OsStr::new(&normalized)
            .encode_wide()
            .chain(std::iter::once(0))
            .collect();
        // SAFETY: `w!("open")` and `wide_url` are valid NUL-terminated UTF-16 strings
        // that outlive `ShellExecuteW`, and `normalized` has been validated as http(s) only.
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
        let _ = normalized;
        Err("opening browser URLs is unsupported on this platform".to_owned())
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
}
