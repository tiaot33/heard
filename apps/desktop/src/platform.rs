use anyhow::{Context, Result};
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
}
