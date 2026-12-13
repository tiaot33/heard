use anyhow::{Context, Result};
use heard_recorder::meta::write_atomic_file_with_mode;
use serde::{
    Deserialize, Deserializer, Serialize, Serializer,
    de::{self, IgnoredAny, MapAccess, SeqAccess, Visitor},
};
use std::fmt;
use std::fs;
use std::path::{Path, PathBuf};

pub const DESKTOP_PREFS_FILE_NAME: &str = "desktop.json";

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum Locale {
    ZhCn,
    En,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Default)]
pub enum LanguagePreference {
    #[default]
    Auto,
    ZhCn,
    En,
}

impl LanguagePreference {
    pub const fn as_tag(self) -> &'static str {
        match self {
            Self::Auto => "auto",
            Self::ZhCn => "zh-CN",
            Self::En => "en",
        }
    }

    pub fn from_tag(raw: &str) -> Self {
        let trimmed = raw.trim();
        if trimmed.is_empty() || trimmed.eq_ignore_ascii_case("auto") {
            return Self::Auto;
        }
        let base = trimmed
            .split(['.', '@'])
            .next()
            .unwrap_or(trimmed)
            .to_ascii_lowercase()
            .replace('_', "-");
        if base == "zh" || base.starts_with("zh-") {
            Self::ZhCn
        } else if base == "en" || base.starts_with("en-") {
            Self::En
        } else {
            Self::Auto
        }
    }

    pub const fn resolve(self, system_locale: Locale) -> Locale {
        match self {
            Self::Auto => system_locale,
            Self::ZhCn => Locale::ZhCn,
            Self::En => Locale::En,
        }
    }
}

impl Serialize for LanguagePreference {
    fn serialize<S: Serializer>(&self, serializer: S) -> std::result::Result<S::Ok, S::Error> {
        serializer.serialize_str(self.as_tag())
    }
}

impl<'de> Deserialize<'de> for LanguagePreference {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> std::result::Result<Self, D::Error> {
        struct LanguagePreferenceVisitor;

        impl<'de> Visitor<'de> for LanguagePreferenceVisitor {
            type Value = LanguagePreference;

            fn expecting(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
                formatter.write_str("a language tag string (\"auto\", \"zh-CN\", or \"en\")")
            }

            fn visit_str<E: de::Error>(self, value: &str) -> std::result::Result<Self::Value, E> {
                Ok(LanguagePreference::from_tag(value))
            }

            fn visit_string<E: de::Error>(
                self,
                value: String,
            ) -> std::result::Result<Self::Value, E> {
                Ok(LanguagePreference::from_tag(&value))
            }

            fn visit_none<E: de::Error>(self) -> std::result::Result<Self::Value, E> {
                Ok(LanguagePreference::Auto)
            }

            fn visit_unit<E: de::Error>(self) -> std::result::Result<Self::Value, E> {
                Ok(LanguagePreference::Auto)
            }

            fn visit_bool<E: de::Error>(self, _: bool) -> std::result::Result<Self::Value, E> {
                Ok(LanguagePreference::Auto)
            }

            fn visit_i64<E: de::Error>(self, _: i64) -> std::result::Result<Self::Value, E> {
                Ok(LanguagePreference::Auto)
            }

            fn visit_u64<E: de::Error>(self, _: u64) -> std::result::Result<Self::Value, E> {
                Ok(LanguagePreference::Auto)
            }

            fn visit_f64<E: de::Error>(self, _: f64) -> std::result::Result<Self::Value, E> {
                Ok(LanguagePreference::Auto)
            }

            fn visit_seq<A: SeqAccess<'de>>(
                self,
                mut seq: A,
            ) -> std::result::Result<Self::Value, A::Error> {
                while seq.next_element::<IgnoredAny>()?.is_some() {}
                Ok(LanguagePreference::Auto)
            }

            fn visit_map<A: MapAccess<'de>>(
                self,
                mut map: A,
            ) -> std::result::Result<Self::Value, A::Error> {
                while map.next_entry::<IgnoredAny, IgnoredAny>()?.is_some() {}
                Ok(LanguagePreference::Auto)
            }
        }

        deserializer.deserialize_any(LanguagePreferenceVisitor)
    }
}

/// Parses a single BCP-47 / POSIX locale tag into an effective desktop `Locale`.
///
/// Matches `zh` / `zh-*` / `zh_*` (e.g. `zh-Hans-CN`, `zh_CN.UTF-8`, `zh-TW`) to `Locale::ZhCn`,
/// and maps any other non-empty tag to `Locale::En`. Empty tags return `None`.
pub fn parse_locale_tag(raw: &str) -> Option<Locale> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return None;
    }
    let base = trimmed
        .split(['.', '@'])
        .next()
        .unwrap_or(trimmed)
        .trim()
        .to_ascii_lowercase()
        .replace('_', "-");
    if base.is_empty() {
        return None;
    }
    if base == "zh" || base.starts_with("zh-") {
        Some(Locale::ZhCn)
    } else {
        Some(Locale::En)
    }
}

/// Resolves the first non-empty tag in preference order, defaulting to `Locale::En`.
pub fn resolve_locale_from_tags<'a>(tags: impl IntoIterator<Item = &'a str>) -> Locale {
    tags.into_iter()
        .find_map(parse_locale_tag)
        .unwrap_or(Locale::En)
}

#[derive(Debug, Clone, PartialEq, Eq, Default, Serialize, Deserialize)]
pub struct DesktopPrefs {
    #[serde(default)]
    pub language: LanguagePreference,
}

pub fn desktop_prefs_path(data_dir: &Path) -> PathBuf {
    data_dir.join(DESKTOP_PREFS_FILE_NAME)
}

impl DesktopPrefs {
    /// Loads `<data_dir>/desktop.json`, silently falling back to defaults when missing or corrupt.
    pub fn load_or_default(data_dir: &Path) -> Self {
        let path = desktop_prefs_path(data_dir);
        let Ok(bytes) = fs::read(&path) else {
            return Self::default();
        };
        serde_json::from_slice(&bytes).unwrap_or_default()
    }

    /// Atomically persists `<data_dir>/desktop.json`.
    pub fn save(&self, data_dir: &Path) -> Result<()> {
        let bytes =
            serde_json::to_vec_pretty(self).context("failed to serialize desktop preferences")?;
        let path = desktop_prefs_path(data_dir);
        write_atomic_file_with_mode(&path, &bytes, Some(0o600))?;
        Ok(())
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum IdentifierSetKind {
    Blacklist,
    DisabledBuiltinBlacklist,
    Whitelist,
    DisabledBuiltinMeetingApp,
}

#[derive(Debug, Clone, Copy)]
pub struct Strings {
    // Window & header
    pub window_title_settings: &'static str,
    pub window_title_quick_start: &'static str,
    pub settings_heading: &'static str,
    pub settings_subtitle: &'static str,

    // Language selector
    pub language_label: &'static str,
    pub language_auto: &'static str,
    pub language_zh_cn: &'static str,
    pub language_en: &'static str,

    // Tray menu & notifications
    pub tray_start_recording: &'static str,
    pub tray_stop_recording: &'static str,
    pub tray_start_stop_recording: &'static str,
    pub tray_start_with_title_tags: &'static str,
    pub tray_auto_detect_meetings: &'static str,
    pub tray_toggle_auto_detect_meetings: &'static str,
    pub tray_flush_outbox: &'static str,
    pub tray_open_web_console: &'static str,
    pub tray_hide_settings: &'static str,
    pub tray_settings: &'static str,
    pub tray_quit: &'static str,
    pub tray_windows_tooltip: &'static str,
    pub notification_tray_error_title: &'static str,

    // Tray status / badge
    pub tray_title_sealing: &'static str,
    pub tray_title_standby: &'static str,
    pub tray_status_standby: &'static str,
    pub tray_status_sealing: &'static str,
    pub tray_status_idle: &'static str,
    pub badge_attention_needed: &'static str,
    pub badge_standby: &'static str,
    pub badge_sealing: &'static str,
    pub badge_idle: &'static str,

    // Quick-start dialog
    pub quick_start_heading: &'static str,
    pub quick_start_desc: &'static str,
    pub meeting_title_optional: &'static str,
    pub meeting_title_placeholder: &'static str,
    pub tags_optional: &'static str,
    pub tags_placeholder: &'static str,
    pub cancel: &'static str,

    // Banners
    pub config_load_error_banner: &'static str,
    pub reload: &'static str,
    pub dismiss: &'static str,

    // Quick manual recording section
    pub section_quick_manual_recording: &'static str,
    pub quick_title_placeholder: &'static str,
    pub quick_tags_placeholder: &'static str,

    // Server & Upload section
    pub section_server_upload: &'static str,
    pub server_url: &'static str,
    pub server_url_cli_override: &'static str,
    pub clear_token: &'static str,
    pub undo_clear: &'static str,
    pub auth_token_placeholder: &'static str,
    pub retain_uploaded: &'static str,
    pub test_connection: &'static str,
    pub testing_short: &'static str,
    pub testing_connection: &'static str,
    pub open_web_console: &'static str,

    // Outbox & Runtime section
    pub section_outbox_runtime: &'static str,
    pub kv_recorder_state: &'static str,
    pub kv_active_app: &'static str,
    pub kv_outbox_pending: &'static str,
    pub kv_outbox_failed: &'static str,
    pub kv_background_sealing: &'static str,
    pub flush_outbox: &'static str,

    // Recording & Auto-Detect section
    pub section_recording_auto_detect: &'static str,
    pub auto_detect_meetings: &'static str,
    pub audio_codec: &'static str,
    pub preroll_secs: &'static str,
    pub chunk_secs: &'static str,
    pub end_grace_secs: &'static str,
    pub whitelist_hold_secs: &'static str,

    // App Picker section
    pub section_app_picker: &'static str,
    pub installed_apps_loading: &'static str,
    pub refresh: &'static str,
    pub picker_search_placeholder: &'static str,
    pub no_active_audio_apps: &'static str,
    pub scanning_installed_apps: &'static str,
    pub no_installed_apps: &'static str,
    pub btn_meeting_checked: &'static str,
    pub btn_add_meeting: &'static str,
    pub btn_excluded_checked: &'static str,
    pub btn_add_exclude: &'static str,
    pub badge_builtin_meeting: &'static str,
    pub badge_custom_meeting: &'static str,
    pub badge_builtin_excluded: &'static str,
    pub badge_custom_excluded: &'static str,
    pub badge_normal: &'static str,

    // Meeting Whitelist & Exclusion Blacklist sections
    pub section_meeting_whitelist: &'static str,
    pub section_exclusion_blacklist: &'static str,
    pub show: &'static str,
    pub hide: &'static str,
    pub filter_builtin_meeting_placeholder: &'static str,
    pub filter_builtin_blacklist_placeholder: &'static str,
    pub rule_group_off: &'static str,
    pub rule_enabled: &'static str,
    pub rule_disabled: &'static str,
    pub rule_excluded: &'static str,
    pub rule_allowed: &'static str,
    pub exclusion_precedence_note: &'static str,
    pub windows_loopback_exclusion_note: &'static str,
    pub whitelist_input_placeholder: &'static str,
    pub blacklist_input_placeholder: &'static str,
    pub add: &'static str,
    pub remove: &'static str,
    pub no_custom_meeting_apps: &'static str,
    pub no_custom_excluded_apps: &'static str,

    // Permissions & Platform Readiness section
    pub section_permissions_readiness: &'static str,
    pub btn_mic_privacy: &'static str,
    pub btn_sys_audio_privacy: &'static str,
    pub btn_recheck: &'static str,
    pub kv_mic_tcc: &'static str,
    pub kv_process_tap: &'static str,
    pub kv_sys_audio_tcc: &'static str,
    pub sys_audio_tcc_prompted: &'static str,
    pub sys_audio_note_supported: &'static str,
    pub sys_audio_note_unsupported: &'static str,
    pub tap_ready_bundle_filter: &'static str,
    pub tap_ready_pid_exclusion: &'static str,
    pub tap_unavailable: &'static str,
    pub kv_app_bundle_identity: &'static str,
    pub kv_active_audio_processes: &'static str,
    pub kv_capture_engine: &'static str,
    pub windows_capture_engine_value: &'static str,
    pub kv_active_loopback_mode: &'static str,
    pub kv_excluded_pid: &'static str,
    pub windows_excluded_pid_device_fallback: &'static str,
    pub kv_active_audio_sessions: &'static str,
    pub unknown: &'static str,
    pub unavailable: &'static str,

    // Advanced & Diagnostics section
    pub section_advanced_diagnostics: &'static str,
    pub kv_data_directory: &'static str,
    pub kv_ipc_endpoint: &'static str,
    pub kv_drift_compensation: &'static str,
    pub drift_enabled: &'static str,
    pub drift_disabled_default: &'static str,
    pub kv_watchdog_timeouts: &'static str,
    pub kv_process_rss: &'static str,
    pub btn_open_data_folder: &'static str,

    // Footer & feedback
    pub feedback_ready: &'static str,
    pub btn_revert: &'static str,
    pub btn_save_settings: &'static str,
    pub feedback_saving_settings: &'static str,
    pub feedback_reloaded_from_disk: &'static str,
    pub feedback_recording_stopped: &'static str,
    pub feedback_auto_detect_enabled: &'static str,
    pub feedback_auto_detect_disabled: &'static str,
    pub feedback_outbox_flush_triggered: &'static str,
    pub feedback_opened_web_console: &'static str,
    pub feedback_enter_server_url_before_test: &'static str,
    pub feedback_enter_valid_url_before_console: &'static str,
    pub feedback_configure_valid_url_before_console: &'static str,
    pub feedback_refreshing_installed_apps: &'static str,
    pub feedback_enabled_builtin_meeting: &'static str,
    pub feedback_disabled_builtin_meeting: &'static str,
    pub feedback_enabled_builtin_exclusion: &'static str,
    pub feedback_disabled_builtin_exclusion: &'static str,
    pub feedback_already_in_custom_whitelist: &'static str,
    pub feedback_already_in_custom_blacklist: &'static str,
    pub feedback_tcc_refreshed: &'static str,
    pub feedback_enter_blacklist_id: &'static str,
    pub feedback_enter_whitelist_id: &'static str,
    pub feedback_invalid_empty_app_id: &'static str,
    pub err_preroll_range: &'static str,
    pub err_end_grace_positive: &'static str,
    pub err_new_token_while_clearing_url: &'static str,
    pub err_reuse_token_on_url_change: &'static str,
}

const EN: Strings = Strings {
    window_title_settings: "Heard — Recorder Settings",
    window_title_quick_start: "Start Manual Recording",
    settings_heading: "Heard Recorder Settings",
    settings_subtitle: "Dual-track meeting capture & outbox upload — native Rust shell",

    language_label: "Language",
    language_auto: "Follow System",
    language_zh_cn: "简体中文",
    language_en: "English",

    tray_start_recording: "Start Recording",
    tray_stop_recording: "Stop Recording",
    tray_start_stop_recording: "Start / Stop Recording",
    tray_start_with_title_tags: "Start with Title / Tags...",
    tray_auto_detect_meetings: "Auto-Detect Meetings",
    tray_toggle_auto_detect_meetings: "Toggle Auto-Detect Meetings",
    tray_flush_outbox: "Flush Outbox",
    tray_open_web_console: "Open Web Console",
    tray_hide_settings: "Hide Settings",
    tray_settings: "Settings...",
    tray_quit: "Quit Heard",
    tray_windows_tooltip: "Heard — Meeting Recorder",
    notification_tray_error_title: "Heard Recorder Error",

    tray_title_sealing: "heard · Sealing",
    tray_title_standby: "heard · Standby",
    tray_status_standby: "Status: Standby (Auto-Detect)",
    tray_status_sealing: "Status: Sealing recording...",
    tray_status_idle: "Status: Idle",
    badge_attention_needed: "⚠ Attention Needed",
    badge_standby: "Standby · Auto-Detect",
    badge_sealing: "Sealing...",
    badge_idle: "Idle",

    quick_start_heading: "Start Manual Recording",
    quick_start_desc: "Optional title hint and tags are stored in meta.json for this session.",
    meeting_title_optional: "Meeting Title (optional)",
    meeting_title_placeholder: "e.g. Weekly Product Sync",
    tags_optional: "Tags (comma-separated, optional)",
    tags_placeholder: "e.g. product, roadmap, q4",
    cancel: "Cancel",

    config_load_error_banner: "⚠ Configuration failed to load — saving is disabled",
    reload: "Reload",
    dismiss: "Dismiss",

    section_quick_manual_recording: "QUICK MANUAL RECORDING",
    quick_title_placeholder: "Optional meeting title hint",
    quick_tags_placeholder: "Tags (comma-separated)",

    section_server_upload: "SERVER & UPLOAD",
    server_url: "Server URL",
    server_url_cli_override: "Server URL (CLI/env override active)",
    clear_token: "Clear Token",
    undo_clear: "Undo Clear",
    auth_token_placeholder: "Enter new token (leave blank to preserve)",
    retain_uploaded: "Retain local audio after upload",
    test_connection: "Test Connection",
    testing_short: "Testing...",
    testing_connection: "Testing connection...",
    open_web_console: "Open Web Console",

    section_outbox_runtime: "OUTBOX & RUNTIME",
    kv_recorder_state: "Recorder state",
    kv_active_app: "Active app",
    kv_outbox_pending: "Outbox pending",
    kv_outbox_failed: "Outbox failed",
    kv_background_sealing: "Background sealing",
    flush_outbox: "Flush Outbox",

    section_recording_auto_detect: "RECORDING & AUTO-DETECT",
    auto_detect_meetings: "Auto-detect meetings",
    audio_codec: "Audio Codec",
    preroll_secs: "Pre-roll (s)",
    chunk_secs: "Chunk (s)",
    end_grace_secs: "End Grace (s)",
    whitelist_hold_secs: "Whitelist Hold (s)",

    section_app_picker: "APP PICKER · ACTIVE AUDIO & INSTALLED APPS",
    installed_apps_loading: "Installed Apps (…)",
    refresh: "Refresh",
    picker_search_placeholder: "Search active or installed apps by name, bundle ID, or .exe...",
    no_active_audio_apps: "No matching active audio apps right now. Play audio / join a call, or switch to Installed Apps.",
    scanning_installed_apps: "Scanning installed applications...",
    no_installed_apps: "No matching installed apps found. You can also enter a bundle ID or .exe manually below.",
    btn_meeting_checked: "Meeting ✓",
    btn_add_meeting: "+ Meeting",
    btn_excluded_checked: "Excluded ✓",
    btn_add_exclude: "+ Exclude",
    badge_builtin_meeting: "Built-in Meeting",
    badge_custom_meeting: "Custom Meeting",
    badge_builtin_excluded: "Built-in Excluded",
    badge_custom_excluded: "Custom Excluded",
    badge_normal: "Normal",

    section_meeting_whitelist: "MEETING WHITELIST",
    section_exclusion_blacklist: "EXCLUSION BLACKLIST",
    show: "Show",
    hide: "Hide",
    filter_builtin_meeting_placeholder: "Filter built-in meeting apps...",
    filter_builtin_blacklist_placeholder: "Filter built-in media apps (name, id, macos/windows)...",
    rule_group_off: "Group Off",
    rule_enabled: "Enabled",
    rule_disabled: "Disabled",
    rule_excluded: "Excluded",
    rule_allowed: "Allowed",
    exclusion_precedence_note: "Exclusion blacklist takes precedence over meeting detection.",
    windows_loopback_exclusion_note: "Windows Process Loopback excludes one active blacklisted process tree at a time; Device Loopback fallback captures the full output mix.",
    whitelist_input_placeholder: "Bundle ID or exe (e.g. com.example.meet)",
    blacklist_input_placeholder: "Bundle ID or exe (e.g. com.spotify.client)",
    add: "Add",
    remove: "Remove",
    no_custom_meeting_apps: "No custom meeting apps.",
    no_custom_excluded_apps: "No custom excluded apps.",

    section_permissions_readiness: "PERMISSIONS & PLATFORM READINESS",
    btn_mic_privacy: "Microphone Privacy",
    btn_sys_audio_privacy: "System Audio Privacy",
    btn_recheck: "Re-check",
    kv_mic_tcc: "Microphone TCC",
    kv_process_tap: "CoreAudio Process Tap",
    kv_sys_audio_tcc: "System Audio TCC",
    sys_audio_tcc_prompted: "Prompted on first capture (no passive API)",
    sys_audio_note_supported: "macOS does not expose a passive System Audio TCC status API; grant permission in System Settings if remote audio is silent",
    sys_audio_note_unsupported: "CoreAudio Process Tap requires macOS 14.4 or newer",
    tap_ready_bundle_filter: "macOS 14.4+ ready (native bundle filter)",
    tap_ready_pid_exclusion: "macOS 14.4+ ready (PID exclusion)",
    tap_unavailable: "Unavailable (requires macOS 14.4+)",
    kv_app_bundle_identity: "App Bundle Identity",
    kv_active_audio_processes: "Active Audio Processes",
    kv_capture_engine: "Capture Engine",
    windows_capture_engine_value: "Windows WASAPI (Process Loopback + Auto Device Fallback)",
    kv_active_loopback_mode: "Active Loopback Mode",
    kv_excluded_pid: "Excluded Process PID",
    windows_excluded_pid_device_fallback: "None (Device Loopback captures full mix)",
    kv_active_audio_sessions: "Active Audio Sessions",
    unknown: "Unknown",
    unavailable: "Unavailable",

    section_advanced_diagnostics: "ADVANCED & DIAGNOSTICS",
    kv_data_directory: "Data Directory",
    kv_ipc_endpoint: "IPC Endpoint",
    kv_drift_compensation: "Drift Compensation",
    drift_enabled: "enabled",
    drift_disabled_default: "disabled (default)",
    kv_watchdog_timeouts: "Watchdog Timeouts",
    kv_process_rss: "Process RSS",
    btn_open_data_folder: "Open Data Folder",

    feedback_ready: "Ready",
    btn_revert: "Revert",
    btn_save_settings: "Save Settings",
    feedback_saving_settings: "Saving settings...",
    feedback_reloaded_from_disk: "Reloaded settings from disk",
    feedback_recording_stopped: "Recording stopped",
    feedback_auto_detect_enabled: "Auto-detect enabled",
    feedback_auto_detect_disabled: "Auto-detect disabled",
    feedback_outbox_flush_triggered: "Outbox flush triggered",
    feedback_opened_web_console: "Opened Web Console",
    feedback_enter_server_url_before_test: "Enter a Server URL before testing connection",
    feedback_enter_valid_url_before_console: "Enter a valid HTTP(S) Server URL before opening Web Console",
    feedback_configure_valid_url_before_console: "Configure a valid HTTP(S) Server URL before opening Web Console",
    feedback_refreshing_installed_apps: "Refreshing installed apps...",
    feedback_enabled_builtin_meeting: "Enabled built-in meeting app (click Save to persist)",
    feedback_disabled_builtin_meeting: "Disabled built-in meeting app (click Save to persist)",
    feedback_enabled_builtin_exclusion: "Re-enabled built-in exclusion (click Save to persist)",
    feedback_disabled_builtin_exclusion: "Disabled built-in exclusion (click Save to persist)",
    feedback_already_in_custom_whitelist: "App is already in custom meeting whitelist",
    feedback_already_in_custom_blacklist: "App is already in custom blacklist",
    feedback_tcc_refreshed: "macOS TCC readiness refreshed",
    feedback_enter_blacklist_id: "Enter an app bundle ID or process name (e.g. com.spotify.client)",
    feedback_enter_whitelist_id: "Enter an app bundle ID or process name (e.g. com.hnc.discord)",
    feedback_invalid_empty_app_id: "Invalid empty app identifier",
    err_preroll_range: "Pre-roll seconds must be a non-negative integer (0..=60)",
    err_end_grace_positive: "End grace seconds must be a positive number",
    err_new_token_while_clearing_url: "Cannot set a new auth token while clearing server_url; enter a Server URL or leave Auth Token blank",
    err_reuse_token_on_url_change: "Cannot reuse existing Auth Token for a different Server URL; enter a new token or click Clear Token",
};

const ZH_CN: Strings = Strings {
    window_title_settings: "Heard — 录音设置",
    window_title_quick_start: "手动开始录音",
    settings_heading: "Heard 录音设置",
    settings_subtitle: "双轨会议采集与待传队列上传 — 原生 Rust 桌面端",

    language_label: "界面语言",
    language_auto: "跟随系统",
    language_zh_cn: "简体中文",
    language_en: "English",

    tray_start_recording: "开始录音",
    tray_stop_recording: "停止录音",
    tray_start_stop_recording: "开始 / 停止录音",
    tray_start_with_title_tags: "带标题 / 标签开始录音…",
    tray_auto_detect_meetings: "自动检测会议",
    tray_toggle_auto_detect_meetings: "切换自动检测会议",
    tray_flush_outbox: "立即上传待传队列",
    tray_open_web_console: "打开 Web 管理台",
    tray_hide_settings: "隐藏设置",
    tray_settings: "设置…",
    tray_quit: "退出 Heard",
    tray_windows_tooltip: "Heard — 会议录音器",
    notification_tray_error_title: "Heard 录音错误",

    tray_title_sealing: "heard · 封存中",
    tray_title_standby: "heard · 待命",
    tray_status_standby: "状态：待命（自动检测）",
    tray_status_sealing: "状态：正在封存录音…",
    tray_status_idle: "状态：空闲",
    badge_attention_needed: "⚠ 需要关注",
    badge_standby: "待命 · 自动检测",
    badge_sealing: "封存中…",
    badge_idle: "空闲",

    quick_start_heading: "手动开始录音",
    quick_start_desc: "可选填写会议标题提示与标签，将保存在本次会话的 meta.json 中。",
    meeting_title_optional: "会议标题（可选）",
    meeting_title_placeholder: "例如：产品周会",
    tags_optional: "标签（逗号分隔，可选）",
    tags_placeholder: "例如：产品, 路线图, Q4",
    cancel: "取消",

    config_load_error_banner: "⚠ 配置加载失败 — 已禁用保存",
    reload: "重新加载",
    dismiss: "忽略",

    section_quick_manual_recording: "快速手动录音",
    quick_title_placeholder: "可选会议标题提示",
    quick_tags_placeholder: "标签（逗号分隔）",

    section_server_upload: "服务端与上传",
    server_url: "服务端 URL",
    server_url_cli_override: "服务端 URL（已由 CLI/环境变量覆盖）",
    clear_token: "清除 Token",
    undo_clear: "撤销清除",
    auth_token_placeholder: "输入新 Token（留空则保留现有）",
    retain_uploaded: "上传后保留本地音频",
    test_connection: "测试连接",
    testing_short: "测试中…",
    testing_connection: "正在测试连接…",
    open_web_console: "打开 Web 管理台",

    section_outbox_runtime: "待传队列与运行状态",
    kv_recorder_state: "录音器状态",
    kv_active_app: "活跃会议应用",
    kv_outbox_pending: "待传条数",
    kv_outbox_failed: "上传失败",
    kv_background_sealing: "后台封存中",
    flush_outbox: "立即上传待传队列",

    section_recording_auto_detect: "录音与自动检测",
    auto_detect_meetings: "自动检测会议",
    audio_codec: "音频编码",
    preroll_secs: "预录时长 (秒)",
    chunk_secs: "切片时长 (秒)",
    end_grace_secs: "结束缓冲 (秒)",
    whitelist_hold_secs: "白名单保持 (秒)",

    section_app_picker: "应用选择器 · 活跃音频与已安装应用",
    installed_apps_loading: "已安装应用 (…)",
    refresh: "刷新",
    picker_search_placeholder: "按应用名、Bundle ID 或 .exe 搜索活跃或已安装应用…",
    no_active_audio_apps: "当前没有匹配的活跃音频应用。播放音频或加入会议，或切换到「已安装应用」。",
    scanning_installed_apps: "正在扫描已安装应用…",
    no_installed_apps: "未找到匹配的已安装应用。也可以在下方手动输入 Bundle ID 或 .exe。",
    btn_meeting_checked: "会议 ✓",
    btn_add_meeting: "+ 会议",
    btn_excluded_checked: "已排除 ✓",
    btn_add_exclude: "+ 排除",
    badge_builtin_meeting: "内置会议",
    badge_custom_meeting: "自定义会议",
    badge_builtin_excluded: "内置排除",
    badge_custom_excluded: "自定义排除",
    badge_normal: "普通",

    section_meeting_whitelist: "会议白名单",
    section_exclusion_blacklist: "排除黑名单",
    show: "展开",
    hide: "收起",
    filter_builtin_meeting_placeholder: "筛选内置会议应用…",
    filter_builtin_blacklist_placeholder: "筛选内置娱乐应用（名称、ID、macos/windows）…",
    rule_group_off: "总开关已关",
    rule_enabled: "已启用",
    rule_disabled: "已禁用",
    rule_excluded: "已排除",
    rule_allowed: "已允许",
    exclusion_precedence_note: "排除黑名单优先级高于会议检测。",
    windows_loopback_exclusion_note: "Windows 进程内录同一时间仅支持排除一个活跃黑名单进程树；自动降级为设备级内录时将采集完整输出混音。",
    whitelist_input_placeholder: "Bundle ID 或 exe（如 com.example.meet）",
    blacklist_input_placeholder: "Bundle ID 或 exe（如 com.spotify.client）",
    add: "添加",
    remove: "移除",
    no_custom_meeting_apps: "暂无自定义会议应用。",
    no_custom_excluded_apps: "暂无自定义排除应用。",

    section_permissions_readiness: "权限与平台就绪状态",
    btn_mic_privacy: "麦克风权限",
    btn_sys_audio_privacy: "系统音频权限",
    btn_recheck: "重新检测",
    kv_mic_tcc: "麦克风权限 (TCC)",
    kv_process_tap: "CoreAudio Process Tap",
    kv_sys_audio_tcc: "系统音频权限 (TCC)",
    sys_audio_tcc_prompted: "首次采集时由系统弹窗授权（无被动查询 API）",
    sys_audio_note_supported: "macOS 未提供系统音频 TCC 状态的被动查询 API；若远端声音静音，请在「系统设置」中手动授权。",
    sys_audio_note_unsupported: "CoreAudio Process Tap 需要 macOS 14.4 或更高版本。",
    tap_ready_bundle_filter: "macOS 14.4+ 就绪（原生 Bundle 过滤）",
    tap_ready_pid_exclusion: "macOS 14.4+ 就绪（PID 排除模式）",
    tap_unavailable: "不可用（需要 macOS 14.4+）",
    kv_app_bundle_identity: "应用签名与 Bundle 标识",
    kv_active_audio_processes: "活跃音频进程",
    kv_capture_engine: "采集引擎",
    windows_capture_engine_value: "Windows WASAPI（进程内录 + 设备级自动降级）",
    kv_active_loopback_mode: "当前内录模式",
    kv_excluded_pid: "排除进程 PID",
    windows_excluded_pid_device_fallback: "无（设备级内录采集完整混音）",
    kv_active_audio_sessions: "活跃音频会话",
    unknown: "未知",
    unavailable: "不可用",

    section_advanced_diagnostics: "高级与诊断信息",
    kv_data_directory: "数据目录",
    kv_ipc_endpoint: "IPC 端点",
    kv_drift_compensation: "采样率漂移补偿",
    drift_enabled: "已启用",
    drift_disabled_default: "已禁用（默认）",
    kv_watchdog_timeouts: "看门狗超时配置",
    kv_process_rss: "进程内存占用 (RSS)",
    btn_open_data_folder: "打开数据目录",

    feedback_ready: "就绪",
    btn_revert: "还原",
    btn_save_settings: "保存设置",
    feedback_saving_settings: "正在保存设置…",
    feedback_reloaded_from_disk: "已从磁盘重新加载设置",
    feedback_recording_stopped: "录音已停止",
    feedback_auto_detect_enabled: "已开启自动检测会议",
    feedback_auto_detect_disabled: "已关闭自动检测会议",
    feedback_outbox_flush_triggered: "已触发待传队列上传",
    feedback_opened_web_console: "已打开 Web 管理台",
    feedback_enter_server_url_before_test: "请先填写服务端 URL 再测试连接",
    feedback_enter_valid_url_before_console: "请先填写有效的 HTTP(S) 服务端 URL 再打开 Web 管理台",
    feedback_configure_valid_url_before_console: "打开 Web 管理台前请先配置有效的 HTTP(S) 服务端 URL",
    feedback_refreshing_installed_apps: "正在刷新已安装应用列表…",
    feedback_enabled_builtin_meeting: "已启用内置会议应用（点击「保存设置」生效）",
    feedback_disabled_builtin_meeting: "已禁用内置会议应用（点击「保存设置」生效）",
    feedback_enabled_builtin_exclusion: "已重新启用内置排除规则（点击「保存设置」生效）",
    feedback_disabled_builtin_exclusion: "已禁用内置排除规则（点击「保存设置」生效）",
    feedback_already_in_custom_whitelist: "该应用已在自定义会议白名单中",
    feedback_already_in_custom_blacklist: "该应用已在自定义排除黑名单中",
    feedback_tcc_refreshed: "已刷新 macOS 权限状态",
    feedback_enter_blacklist_id: "请输入应用 Bundle ID 或进程名（例如 com.spotify.client）",
    feedback_enter_whitelist_id: "请输入应用 Bundle ID 或进程名（例如 com.hnc.discord）",
    feedback_invalid_empty_app_id: "应用标识不能为空",
    err_preroll_range: "预录时长须为非负整数（0..=60）",
    err_end_grace_positive: "结束缓冲时长须为正数",
    err_new_token_while_clearing_url: "清除服务端 URL 时不能同时设置新 Token；请填写服务端 URL 或留空 Token",
    err_reuse_token_on_url_change: "修改服务端 URL 时不能复用旧 Token；请输入新 Token 或先点击「清除 Token」",
};

impl Locale {
    pub const fn t(self) -> &'static Strings {
        match self {
            Self::ZhCn => &ZH_CN,
            Self::En => &EN,
        }
    }

    pub fn token_status_label(
        self,
        is_new: bool,
        is_clear: bool,
        configured: bool,
        override_active: bool,
    ) -> &'static str {
        match self {
            Self::En => match (is_new, is_clear, configured, override_active) {
                (true, _, _, true) => "Auth Token (new token · CLI override active)",
                (true, _, _, false) => "Auth Token (new token)",
                (false, true, _, true) => "Auth Token (clearing on save · CLI override active)",
                (false, true, _, false) => "Auth Token (clearing on save)",
                (false, false, true, true) => "Auth Token (configured · CLI override active)",
                (false, false, false, true) => "Auth Token (unset on disk · CLI override active)",
                (false, false, true, false) => "Auth Token (configured)",
                (false, false, false, false) => "Auth Token (unset)",
            },
            Self::ZhCn => match (is_new, is_clear, configured, override_active) {
                (true, _, _, true) => "Auth Token（新 Token · 已由 CLI 覆盖）",
                (true, _, _, false) => "Auth Token（新 Token）",
                (false, true, _, true) => "Auth Token（保存时清除 · 已由 CLI 覆盖）",
                (false, true, _, false) => "Auth Token（保存时清除）",
                (false, false, true, true) => "Auth Token（已配置 · 已由 CLI 覆盖）",
                (false, false, false, true) => "Auth Token（磁盘未配置 · 已由 CLI 覆盖）",
                (false, false, true, false) => "Auth Token（已配置）",
                (false, false, false, false) => "Auth Token（未配置）",
            },
        }
    }

    pub fn active_audio_io_tag(self, output: bool, input: bool) -> &'static str {
        match self {
            Self::En => match (output, input) {
                (true, true) => "OUT · MIC",
                (true, false) => "OUT",
                (false, true) => "MIC",
                (false, false) => "ACTIVE",
            },
            Self::ZhCn => match (output, input) {
                (true, true) => "输出 · 麦",
                (true, false) => "输出",
                (false, true) => "麦",
                (false, false) => "活跃",
            },
        }
    }

    pub fn fmt_tray_title_recording_windows(self, has_alert: bool) -> Vec<(String, Option<u32>)> {
        let label = match self {
            Self::En => "REC",
            Self::ZhCn => "录音",
        };
        if has_alert {
            vec![
                ("⚠ ".to_owned(), Some(crate::model::TRAY_AMBER_HEX)),
                (label.to_owned(), Some(crate::model::TRAY_RED_HEX)),
            ]
        } else {
            vec![(format!("● {label}"), Some(crate::model::TRAY_RED_HEX))]
        }
    }

    pub fn fmt_tray_title_recording_macos(
        self,
        elapsed: &str,
        has_alert: bool,
    ) -> Vec<(String, Option<u32>)> {
        let rec_elapsed = match self {
            Self::En => format!("REC {elapsed}"),
            Self::ZhCn => format!("录音 {elapsed}"),
        };
        if has_alert {
            vec![
                ("⚠ ".to_owned(), Some(crate::model::TRAY_AMBER_HEX)),
                ("● ".to_owned(), Some(crate::model::TRAY_RED_HEX)),
                (rec_elapsed, None),
            ]
        } else {
            vec![
                ("● ".to_owned(), Some(crate::model::TRAY_RED_HEX)),
                (rec_elapsed, None),
            ]
        }
    }

    pub fn fmt_active_meeting_app(self, app: &str) -> String {
        match (self, app) {
            (Self::ZhCn, "manual") => "手动录音".to_owned(),
            _ => app.to_owned(),
        }
    }

    pub fn fmt_tray_status_recording(
        self,
        recovering: bool,
        elapsed: &str,
        app: Option<&str>,
    ) -> String {
        match self {
            Self::En => {
                let prefix = if recovering { "Recovering" } else { "REC" };
                match app {
                    Some(a) if !a.is_empty() => format!("Status: ● {prefix} {elapsed} · {a}"),
                    _ => format!("Status: ● {prefix} {elapsed}"),
                }
            }
            Self::ZhCn => {
                let prefix = if recovering { "恢复中" } else { "录音中" };
                match app {
                    Some(a) if !a.is_empty() => {
                        let label = self.fmt_active_meeting_app(a);
                        format!("状态：● {prefix} {elapsed} · {label}")
                    }
                    _ => format!("状态：● {prefix} {elapsed}"),
                }
            }
        }
    }

    pub fn fmt_badge_recording(self, elapsed: &str, app: Option<&str>, has_alert: bool) -> String {
        let base = match self {
            Self::En => match app {
                Some(a) if !a.is_empty() => format!("● REC {elapsed} · {a}"),
                _ => format!("● REC {elapsed}"),
            },
            Self::ZhCn => match app {
                Some(a) if !a.is_empty() => {
                    let label = self.fmt_active_meeting_app(a);
                    format!("● 录音中 {elapsed} · {label}")
                }
                _ => format!("● 录音中 {elapsed}"),
            },
        };
        if has_alert {
            format!("⚠ {base}")
        } else {
            base
        }
    }

    pub fn fmt_tray_outbox(self, pending: usize, failed: usize, sealing: usize) -> String {
        match self {
            Self::En => {
                if sealing > 0 {
                    format!("Outbox: {pending} pending · {failed} failed ({sealing} sealing)")
                } else {
                    format!("Outbox: {pending} pending · {failed} failed")
                }
            }
            Self::ZhCn => {
                if sealing > 0 {
                    format!("待传队列：{pending} 待传 · {failed} 失败（{sealing} 封存中）")
                } else {
                    format!("待传队列：{pending} 待传 · {failed} 失败")
                }
            }
        }
    }

    pub fn fmt_tray_last_error(self, truncated_err: &str) -> String {
        match self {
            Self::En => format!("⚠ Last Error: {truncated_err}"),
            Self::ZhCn => format!("⚠ 最近错误：{truncated_err}"),
        }
    }

    pub fn fmt_tray_open_details(self, alert_label: &str) -> String {
        match self {
            Self::En => format!("{alert_label} — Open Details"),
            Self::ZhCn => format!("{alert_label} — 查看详情"),
        }
    }

    pub fn fmt_tray_dismiss_error(self, err_label: &str) -> String {
        match self {
            Self::En => format!("{err_label} — Dismiss"),
            Self::ZhCn => format!("{err_label} — 忽略"),
        }
    }

    pub fn fmt_tray_tooltip_status(self, status_menu_label: &str) -> String {
        let stripped = status_menu_label
            .strip_prefix("Status: ")
            .or_else(|| status_menu_label.strip_prefix("状态："))
            .unwrap_or(status_menu_label);
        format!("Heard — {stripped}")
    }

    pub fn fmt_tray_tooltip_warning(self, alert_title: &str) -> String {
        match self {
            Self::En => format!("Warning: {alert_title}"),
            Self::ZhCn => format!("警告：{alert_title}"),
        }
    }

    pub fn fmt_language_switched(self, pref: LanguagePreference) -> String {
        match self {
            Self::En => match pref {
                LanguagePreference::Auto => "Language set to Follow System".to_owned(),
                LanguagePreference::ZhCn => "Language switched to 简体中文".to_owned(),
                LanguagePreference::En => "Language switched to English".to_owned(),
            },
            Self::ZhCn => match pref {
                LanguagePreference::Auto => "界面语言已设为「跟随系统」".to_owned(),
                LanguagePreference::ZhCn => "界面语言已切换为「简体中文」".to_owned(),
                LanguagePreference::En => "界面语言已切换为「English」".to_owned(),
            },
        }
    }

    pub fn fmt_language_save_failed(self, err: &str) -> String {
        match self {
            Self::En => format!("Failed to save language preference: {err}"),
            Self::ZhCn => format!("保存语言偏好失败：{err}"),
        }
    }

    pub fn fmt_active_audio_tab(self, count: usize) -> String {
        match self {
            Self::En => format!("Active Audio ({count})"),
            Self::ZhCn => format!("活跃音频 ({count})"),
        }
    }

    pub fn fmt_installed_apps_tab(self, count: usize) -> String {
        match self {
            Self::En => format!("Installed Apps ({count})"),
            Self::ZhCn => format!("已安装应用 ({count})"),
        }
    }

    pub fn fmt_installed_apps_cap_hint(self, cap: usize, total: usize) -> String {
        match self {
            Self::En => format!(
                "Showing first {cap} of {total} installed apps — type in Search above to filter."
            ),
            Self::ZhCn => format!("当前显示前 {cap} / {total} 个已安装应用 — 可在上方搜索框筛选。"),
        }
    }

    pub fn fmt_builtin_meeting_switch(self, active: usize, total: usize) -> String {
        match self {
            Self::En => format!("Built-in meeting apps ({active}/{total} active)"),
            Self::ZhCn => format!("内置会议应用（已启用 {active}/{total}）"),
        }
    }

    pub fn fmt_inspect_builtin_meeting(self, arrow: &str, active: usize, total: usize) -> String {
        match self {
            Self::En => format!("{arrow} Inspect built-in meeting apps ({active}/{total})"),
            Self::ZhCn => format!("{arrow} 查看内置会议应用（{active}/{total}）"),
        }
    }

    pub fn fmt_builtin_blacklist_switch(self, active: usize, total: usize) -> String {
        match self {
            Self::En => format!("Exclude default media apps ({active}/{total} active)"),
            Self::ZhCn => format!("排除默认娱乐应用（已启用 {active}/{total}）"),
        }
    }

    pub fn fmt_inspect_builtin_blacklist(self, arrow: &str, active: usize, total: usize) -> String {
        match self {
            Self::En => format!("{arrow} Inspect built-in media apps ({active}/{total})"),
            Self::ZhCn => format!("{arrow} 查看内置娱乐应用（{active}/{total}）"),
        }
    }

    pub fn fmt_detected_count(self, count: usize) -> String {
        match self {
            Self::En => format!("{count} detected"),
            Self::ZhCn => format!("检测到 {count} 个"),
        }
    }

    pub fn fmt_bundle_identity(
        self,
        bundle_id: &str,
        signing_status: &str,
        usage_present: bool,
    ) -> String {
        match self {
            Self::En => format!(
                "{bundle_id} ({signing_status}, usage keys: {})",
                if usage_present { "present" } else { "missing" }
            ),
            Self::ZhCn => {
                let sign_zh = match signing_status {
                    "signed" => "已签名",
                    "adhoc-signed" => "本地临时签名",
                    "unsigned" => "未签名",
                    "unknown" => "未知",
                    other => other,
                };
                format!(
                    "{bundle_id}（{sign_zh}，权限声明：{}）",
                    if usage_present { "完整" } else { "缺失" }
                )
            }
        }
    }

    pub fn fmt_ipc_endpoint(self, endpoint: &str, listening: bool) -> String {
        match self {
            Self::En => format!(
                "{endpoint} ({})",
                if listening { "listening" } else { "stopped" }
            ),
            Self::ZhCn => format!(
                "{endpoint}（{}）",
                if listening { "监听中" } else { "已停止" }
            ),
        }
    }

    pub fn fmt_watchdog_timeouts(self, stall: f64, zero: f64, debounce: f64) -> String {
        match self {
            Self::En => format!("stall {stall:.1}s · zero {zero:.1}s · debounce {debounce:.1}s"),
            Self::ZhCn => format!("卡死 {stall:.1}s · 静音 {zero:.1}s · 防抖 {debounce:.1}s"),
        }
    }

    pub fn fmt_recorder_state(self, state: &str) -> String {
        match self {
            Self::En => state.to_owned(),
            Self::ZhCn => match state {
                "idle" => "空闲".to_owned(),
                "standby_preroll" => "待命预录".to_owned(),
                "recording" => "录音中".to_owned(),
                "recovering_tap" => "恢复采集中".to_owned(),
                "sealing" => "封存中".to_owned(),
                other => other.to_owned(),
            },
        }
    }

    pub fn fmt_macos_mic_status(self, status: &str) -> String {
        match self {
            Self::En => status.to_owned(),
            Self::ZhCn => match status {
                "Authorized" => "已授权".to_owned(),
                "Denied" => "已拒绝".to_owned(),
                "Restricted" => "受限".to_owned(),
                "Not Determined" => "未授权".to_owned(),
                "Unavailable" => "不可用".to_owned(),
                "Unknown" => "未知".to_owned(),
                other => other.to_owned(),
            },
        }
    }

    pub fn fmt_windows_loopback_mode(self, mode: Option<&str>) -> String {
        match (self, mode) {
            (Self::En, Some(m)) => m.to_owned(),
            (Self::En, None) => "idle".to_owned(),
            (Self::ZhCn, None | Some("idle")) => "空闲".to_owned(),
            (Self::ZhCn, Some("process_loopback")) => "进程内录 (Process Loopback)".to_owned(),
            (Self::ZhCn, Some("device_loopback")) => "设备级内录 (Device Loopback)".to_owned(),
            (Self::ZhCn, Some(other)) => other.to_owned(),
        }
    }

    pub fn fmt_saved_and_reloaded(self, codec: impl fmt::Display, auto_detect: bool) -> String {
        match self {
            Self::En => format!("Saved & reloaded (codec={codec}, auto_detect={auto_detect})"),
            Self::ZhCn => format!(
                "已保存并热重载（编码：{codec}，自动检测：{}）",
                if auto_detect { "开启" } else { "关闭" }
            ),
        }
    }

    pub fn fmt_save_failed(self, err: &str) -> String {
        match self {
            Self::En => format!("Save failed: {err}"),
            Self::ZhCn => format!("保存失败：{err}"),
        }
    }

    pub fn fmt_recording_started(self, sid: &str) -> String {
        match self {
            Self::En => format!("Recording started ({sid})"),
            Self::ZhCn => format!("已开始录音（{sid}）"),
        }
    }

    pub fn fmt_stopped_session(self, sid: &str) -> String {
        match self {
            Self::En => format!("Stopped session {sid}"),
            Self::ZhCn => format!("已停止会话 {sid}"),
        }
    }

    pub fn fmt_stopped_and_queued_seal(self, sid: &str) -> String {
        match self {
            Self::En => format!("Stopped & queued seal ({sid})"),
            Self::ZhCn => format!("已停止并加入封存队列（{sid}）"),
        }
    }

    pub fn fmt_start_failed(self, err: &str) -> String {
        match self {
            Self::En => format!("Start failed: {err}"),
            Self::ZhCn => format!("开始录音失败：{err}"),
        }
    }

    pub fn fmt_stop_failed(self, err: &str) -> String {
        match self {
            Self::En => format!("Stop failed: {err}"),
            Self::ZhCn => format!("停止录音失败：{err}"),
        }
    }

    pub fn fmt_toggle_auto_detect_failed(self, err: &str) -> String {
        match self {
            Self::En => format!("Failed to toggle auto-detect: {err}"),
            Self::ZhCn => format!("切换自动检测失败：{err}"),
        }
    }

    pub fn fmt_open_web_console_failed(self, err: &str) -> String {
        match self {
            Self::En => format!("Open Web Console failed: {err}"),
            Self::ZhCn => format!("打开 Web 管理台失败：{err}"),
        }
    }

    pub fn fmt_tcc_refresh_failed(self, err: &str) -> String {
        match self {
            Self::En => format!("TCC refresh failed: {err}"),
            Self::ZhCn => format!("刷新权限状态失败：{err}"),
        }
    }

    pub fn fmt_added_to_whitelist(self, app: &str) -> String {
        match self {
            Self::En => format!("Added '{app}' to meeting whitelist (click Save to persist)"),
            Self::ZhCn => format!("已将「{app}」添加到会议白名单（点击「保存设置」生效）"),
        }
    }

    pub fn fmt_added_to_blacklist(self, app: &str) -> String {
        match self {
            Self::En => format!("Added '{app}' to exclusion blacklist (click Save to persist)"),
            Self::ZhCn => format!("已将「{app}」添加到排除黑名单（点击「保存设置」生效）"),
        }
    }

    pub fn fmt_entry_exceeds_max_bytes(self, is_whitelist: bool, max_bytes: usize) -> String {
        match (self, is_whitelist) {
            (Self::En, true) => {
                format!("Whitelist entry exceeds maximum length of {max_bytes} bytes")
            }
            (Self::En, false) => {
                format!("Blacklist entry exceeds maximum length of {max_bytes} bytes")
            }
            (Self::ZhCn, true) => format!("白名单条目超出最大长度限制（{max_bytes} 字节）"),
            (Self::ZhCn, false) => format!("黑名单条目超出最大长度限制（{max_bytes} 字节）"),
        }
    }

    pub fn fmt_cannot_save_load_error(self, err: &str) -> String {
        match self {
            Self::En => format!(
                "Cannot save because config.json failed to load ({err}). Fix or click Reload first."
            ),
            Self::ZhCn => {
                format!("无法保存：config.json 加载失败（{err}）。请先修复或点击「重新加载」。")
            }
        }
    }

    pub fn fmt_chunk_secs_range(self, max_secs: u32) -> String {
        match self {
            Self::En => format!("Chunk seconds must be an integer between 1 and {max_secs}"),
            Self::ZhCn => format!("切片时长须为 1 到 {max_secs} 之间的整数"),
        }
    }

    pub fn fmt_whitelist_hold_range(self, max_secs: u64) -> String {
        match self {
            Self::En => format!("Whitelist hold seconds must be an integer (0..={max_secs})"),
            Self::ZhCn => format!("白名单触发保持时长须为整数（0..={max_secs}）"),
        }
    }

    pub fn fmt_diff_entry_exceeds_max_bytes(
        self,
        kind: IdentifierSetKind,
        max_bytes: usize,
    ) -> String {
        match self {
            Self::En => {
                let label = match kind {
                    IdentifierSetKind::Blacklist => "Blacklist",
                    IdentifierSetKind::DisabledBuiltinBlacklist => "Disabled built-in blacklist",
                    IdentifierSetKind::Whitelist => "Whitelist",
                    IdentifierSetKind::DisabledBuiltinMeetingApp => "Disabled built-in meeting app",
                };
                format!("{label} entry exceeds maximum length of {max_bytes} bytes")
            }
            Self::ZhCn => {
                let label = match kind {
                    IdentifierSetKind::Blacklist => "黑名单",
                    IdentifierSetKind::DisabledBuiltinBlacklist => "已禁用的内置黑名单",
                    IdentifierSetKind::Whitelist => "白名单",
                    IdentifierSetKind::DisabledBuiltinMeetingApp => "已禁用的内置会议应用",
                };
                format!("{label}条目超出最大长度限制（{max_bytes} 字节）")
            }
        }
    }

    pub fn fmt_picker_blocked_by_exclusion(
        self,
        norm: &str,
        is_custom: bool,
        blocking_rule: &str,
    ) -> String {
        match self {
            Self::En => {
                let kind_label = if is_custom {
                    "custom exclusion"
                } else {
                    "built-in exclusion"
                };
                format!(
                    "'{norm}' is still blocked by {kind_label} rule '{blocking_rule}'; remove or disable '{blocking_rule}' in Exclusion Blacklist first"
                )
            }
            Self::ZhCn => {
                let kind_label = if is_custom { "自定义排除" } else { "内置排除" };
                format!(
                    "「{norm}」仍被{kind_label}规则「{blocking_rule}」拦截；请先在「排除黑名单」中移除或禁用「{blocking_rule}」"
                )
            }
        }
    }

    pub fn fmt_picker_reenabled_builtin_meeting(self, key: &str) -> String {
        match self {
            Self::En => format!("Re-enabled built-in meeting rule '{key}' (click Save to persist)"),
            Self::ZhCn => format!("已重新启用内置会议规则「{key}」（点击「保存设置」生效）"),
        }
    }

    pub fn fmt_picker_already_covered_builtin_meeting(self, norm: &str, key: &str) -> String {
        match self {
            Self::En => format!("'{norm}' is already covered by built-in meeting rule '{key}'"),
            Self::ZhCn => format!("「{norm}」已被内置会议规则「{key}」覆盖"),
        }
    }

    pub fn fmt_picker_already_covered_custom_whitelist(
        self,
        norm: &str,
        covering: &str,
    ) -> String {
        match self {
            Self::En => format!(
                "'{norm}' is already covered by custom meeting whitelist rule '{covering}'"
            ),
            Self::ZhCn => format!("「{norm}」已被自定义会议白名单规则「{covering}」覆盖"),
        }
    }

    pub fn fmt_picker_already_in_custom_whitelist(self, norm: &str) -> String {
        match self {
            Self::En => format!("'{norm}' is already in custom meeting whitelist"),
            Self::ZhCn => format!("「{norm}」已在自定义会议白名单中"),
        }
    }

    pub fn fmt_picker_reenabled_builtin_exclusion(self, norm: &str) -> String {
        match self {
            Self::En => format!("Re-enabled built-in exclusion for '{norm}' (click Save to persist)"),
            Self::ZhCn => format!("已重新启用「{norm}」的内置排除规则（点击「保存设置」生效）"),
        }
    }

    pub fn fmt_picker_already_in_builtin_exclusion(self, norm: &str) -> String {
        match self {
            Self::En => format!("'{norm}' is already in built-in exclusion list"),
            Self::ZhCn => format!("「{norm}」已在内置排除列表中"),
        }
    }

    pub fn fmt_picker_already_in_custom_blacklist(self, norm: &str) -> String {
        match self {
            Self::En => format!("'{norm}' is already in custom exclusion blacklist"),
            Self::ZhCn => format!("「{norm}」已在自定义排除黑名单中"),
        }
    }

    pub fn fmt_conn_connected(self, latency_ms: u64) -> String {
        match self {
            Self::En => format!("Connected ({latency_ms}ms)"),
            Self::ZhCn => format!("已连接（{latency_ms}ms）"),
        }
    }

    pub fn fmt_conn_auth_failed(self, status: u16) -> String {
        match self {
            Self::En => format!("Auth failed ({status}): check Auth Token"),
            Self::ZhCn => format!("认证失败（{status}）：请检查 Auth Token"),
        }
    }

    pub fn fmt_conn_server_error(self, status: u16, detail: &str) -> String {
        match self {
            Self::En => format!("Server error ({status}): {detail}"),
            Self::ZhCn => format!("服务端错误（{status}）：{detail}"),
        }
    }

    pub fn fmt_conn_not_heard_server(self, status: u16, detail: &str) -> String {
        match self {
            Self::En => format!("Not a Heard server ({status}): {detail}"),
            Self::ZhCn => format!("非 Heard 服务端（{status}）：{detail}"),
        }
    }

    pub fn fmt_conn_unreachable(self, detail: &str) -> String {
        match self {
            Self::En => format!("Unreachable: {detail}"),
            Self::ZhCn => format!("无法连接：{detail}"),
        }
    }

    pub fn fmt_conn_invalid_url(self, detail: &str) -> String {
        match self {
            Self::En => format!("Invalid URL: {detail}"),
            Self::ZhCn => format!("URL 无效：{detail}"),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::{AtomicU64, Ordering};

    fn temp_dir(prefix: &str) -> PathBuf {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("{prefix}-{}-{id}", std::process::id()));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn parse_locale_tag_maps_chinese_variants_and_falls_back_to_english() {
        for zh in [
            "zh",
            "zh-CN",
            "zh_CN",
            "zh_CN.UTF-8",
            "zh-Hans",
            "zh-Hans-CN",
            "zh-SG",
            "zh-TW",
            "zh-Hant-HK",
            "  ZH_cn@hans  ",
        ] {
            assert_eq!(parse_locale_tag(zh), Some(Locale::ZhCn), "tag={zh:?}");
        }

        for en in ["en", "en-US", "en_GB.UTF-8", "ja-JP", "fr-FR", "C", "POSIX"] {
            assert_eq!(parse_locale_tag(en), Some(Locale::En), "tag={en:?}");
        }

        assert_eq!(parse_locale_tag(""), None);
        assert_eq!(parse_locale_tag("   "), None);
        assert_eq!(parse_locale_tag(".UTF-8"), None);
        assert_eq!(parse_locale_tag("@euro"), None);
    }

    #[test]
    fn resolve_locale_from_tags_respects_preference_order() {
        assert_eq!(
            resolve_locale_from_tags(["", "  ", "zh-Hans-CN", "en-US"]),
            Locale::ZhCn
        );
        assert_eq!(
            resolve_locale_from_tags(["en-US", "zh-Hans-CN"]),
            Locale::En
        );
        assert_eq!(
            resolve_locale_from_tags(["ja-JP", "zh-Hans-CN"]),
            Locale::En
        );
        assert_eq!(resolve_locale_from_tags(std::iter::empty()), Locale::En);
    }

    #[test]
    fn language_preference_tag_roundtrip_and_resolution() {
        assert_eq!(LanguagePreference::Auto.as_tag(), "auto");
        assert_eq!(LanguagePreference::ZhCn.as_tag(), "zh-CN");
        assert_eq!(LanguagePreference::En.as_tag(), "en");

        assert_eq!(LanguagePreference::from_tag("auto"), LanguagePreference::Auto);
        assert_eq!(LanguagePreference::from_tag("AUTO"), LanguagePreference::Auto);
        assert_eq!(LanguagePreference::from_tag("zh-CN"), LanguagePreference::ZhCn);
        assert_eq!(LanguagePreference::from_tag("zh_CN"), LanguagePreference::ZhCn);
        assert_eq!(LanguagePreference::from_tag("zh-Hans"), LanguagePreference::ZhCn);
        assert_eq!(LanguagePreference::from_tag("en"), LanguagePreference::En);
        assert_eq!(LanguagePreference::from_tag("en-US"), LanguagePreference::En);
        assert_eq!(LanguagePreference::from_tag("fr-FR"), LanguagePreference::Auto);
        assert_eq!(LanguagePreference::from_tag(""), LanguagePreference::Auto);

        assert_eq!(LanguagePreference::Auto.resolve(Locale::ZhCn), Locale::ZhCn);
        assert_eq!(LanguagePreference::Auto.resolve(Locale::En), Locale::En);
        assert_eq!(LanguagePreference::ZhCn.resolve(Locale::En), Locale::ZhCn);
        assert_eq!(LanguagePreference::En.resolve(Locale::ZhCn), Locale::En);
    }

    #[test]
    fn desktop_prefs_save_load_and_tolerant_fallback() {
        let dir = temp_dir("hd-prefs");

        // Missing file -> silent default (Auto).
        assert_eq!(DesktopPrefs::load_or_default(&dir), DesktopPrefs::default());

        // Atomic save + reload roundtrip for ZhCn and En.
        let zh = DesktopPrefs {
            language: LanguagePreference::ZhCn,
        };
        zh.save(&dir).unwrap();
        let raw = fs::read_to_string(desktop_prefs_path(&dir)).unwrap();
        assert!(raw.contains("\"language\": \"zh-CN\""), "raw={raw}");
        assert_eq!(DesktopPrefs::load_or_default(&dir), zh);

        let en = DesktopPrefs {
            language: LanguagePreference::En,
        };
        en.save(&dir).unwrap();
        assert_eq!(DesktopPrefs::load_or_default(&dir), en);

        // Unknown language value + extra forward-compatible fields -> silently fall back to Auto.
        fs::write(
            desktop_prefs_path(&dir),
            r#"{"language":"ja-JP","future_flag":true}"#,
        )
        .unwrap();
        assert_eq!(
            DesktopPrefs::load_or_default(&dir),
            DesktopPrefs {
                language: LanguagePreference::Auto
            }
        );

        // Empty JSON object -> #[serde(default)] fills Auto.
        fs::write(desktop_prefs_path(&dir), "{}").unwrap();
        assert_eq!(
            DesktopPrefs::load_or_default(&dir),
            DesktopPrefs {
                language: LanguagePreference::Auto
            }
        );

        // Non-string / null language values fall back cleanly at the field level.
        #[derive(Debug, PartialEq, Eq, Deserialize)]
        struct ExtendedPrefs {
            #[serde(default)]
            language: LanguagePreference,
            #[serde(default)]
            keep_me: bool,
        }
        for payload in [
            r#"{"language":null,"keep_me":true}"#,
            r#"{"language":123,"keep_me":true}"#,
            r#"{"language":true,"keep_me":true}"#,
            r#"{"language":["zh-CN"],"keep_me":true}"#,
            r#"{"language":{"code":"zh-CN"},"keep_me":true}"#,
        ] {
            let parsed: ExtendedPrefs = serde_json::from_str(payload).unwrap();
            assert_eq!(parsed.language, LanguagePreference::Auto, "payload={payload}");
            assert!(parsed.keep_me, "sibling field must survive bad language field: {payload}");

            fs::write(desktop_prefs_path(&dir), payload).unwrap();
            assert_eq!(DesktopPrefs::load_or_default(&dir), DesktopPrefs::default());
        }

        // Top-level non-object JSON or corrupt JSON -> silent fallback to Auto.
        fs::write(desktop_prefs_path(&dir), "[]").unwrap();
        assert_eq!(DesktopPrefs::load_or_default(&dir), DesktopPrefs::default());

        fs::write(desktop_prefs_path(&dir), "{not valid json").unwrap();
        assert_eq!(DesktopPrefs::load_or_default(&dir), DesktopPrefs::default());

        let _ = fs::remove_dir_all(&dir);
    }
}
