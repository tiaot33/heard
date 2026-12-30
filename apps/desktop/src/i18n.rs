use anyhow::{Context, Result};
use heard_recorder::meta::write_atomic_file_with_mode;
use heard_recorder::runtime::{ConfigApplyWarning, ConfigApplyWarningKind};
use heard_recorder::uploader::ServerCapabilities;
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
    pub tray_flushing_outbox: &'static str,
    pub tray_open_web_console: &'static str,
    pub tray_hide_settings: &'static str,
    pub tray_settings: &'static str,
    pub tray_quit: &'static str,
    pub tray_windows_tooltip: &'static str,
    pub notification_tray_error_title: &'static str,
    pub notification_tray_warning_title: &'static str,

    // Tray status / badge
    pub tray_title_sealing: &'static str,
    pub tray_title_standby: &'static str,
    pub tray_status_standby: &'static str,
    pub tray_status_sealing: &'static str,
    pub tray_status_idle: &'static str,
    pub tray_status_waiting_tcc: &'static str,
    pub tray_setup_mic_permission: &'static str,
    pub tray_tooltip_waiting_tcc: &'static str,
    pub tray_status_mic_unavailable_auto_on: &'static str,
    pub tray_status_mic_unavailable_auto_off: &'static str,
    pub tray_mic_unavailable_hint: &'static str,
    pub tray_windows_mic_status: &'static str,
    pub tray_retry_microphone: &'static str,
    pub badge_attention_needed: &'static str,
    pub badge_mic_unavailable: &'static str,
    pub badge_waiting_tcc: &'static str,
    pub badge_standby: &'static str,
    pub badge_sealing: &'static str,
    pub badge_idle: &'static str,
    pub alert_mic_unavailable_title: &'static str,
    pub alert_mic_unavailable_message: &'static str,
    pub alert_mic_interrupted_title: &'static str,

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
    pub flush_outbox_uploading: &'static str,

    // Recording & Auto-Detect section
    pub section_recording_auto_detect: &'static str,
    pub auto_detect_meetings: &'static str,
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
    pub feedback_save_queued: &'static str,
    pub feedback_reloaded_from_disk: &'static str,
    pub feedback_recording_stopped: &'static str,
    pub feedback_auto_detect_enabled: &'static str,
    pub feedback_auto_detect_disabled: &'static str,
    pub feedback_outbox_flush_requested: &'static str,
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

    // Setup, descriptions & new labels
    pub tray_status_idle_auto_off: &'static str,
    pub tray_setup_server: &'static str,
    pub setup_heading: &'static str,
    pub setup_step_server: &'static str,
    pub setup_step_server_desc: &'static str,
    pub setup_step_mic: &'static str,
    pub setup_step_mic_desc: &'static str,
    pub setup_step_mic_unavailable: &'static str,
    pub setup_step_mic_unavailable_desc: &'static str,
    pub setup_step_auto: &'static str,
    pub setup_step_auto_desc: &'static str,
    pub setup_step_auto_paused_desc: &'static str,
    pub setup_step_auto_unavailable_desc: &'static str,
    pub btn_allow_mic: &'static str,
    pub btn_turn_on: &'static str,
    pub btn_retry: &'static str,
    pub btn_windows_sound_settings: &'static str,
    pub auto_record_on_desc: &'static str,
    pub auto_record_on_waiting_tcc_desc: &'static str,
    pub auto_record_on_mic_unavailable_desc: &'static str,
    pub auto_record_off_desc: &'static str,
    pub auto_record_off_mic_unavailable_desc: &'static str,
    pub auto_record_recording_mic_interrupted_desc: &'static str,
    pub auto_record_off_while_recording_desc: &'static str,
    pub windows_mic_status_unavailable: &'static str,
    pub windows_mic_status_ready: &'static str,
    pub whitelist_desc: &'static str,
    pub blacklist_desc: &'static str,
    pub picker_desc: &'static str,
    pub section_app_picker_toggle: &'static str,
    pub auth_token_placeholder_unset: &'static str,
    pub auth_token_placeholder_loopback_discovered: &'static str,
    pub web_console_needs_url: &'static str,
    pub outbox_no_server_hint: &'static str,
    pub source_manual: &'static str,
    pub manual_desc: &'static str,
    pub manual_inputs_locked: &'static str,
    pub advanced_recording_params: &'static str,
    pub advanced_diagnostics_heading: &'static str,
    pub unsaved_changes: &'static str,
    pub confirm_discard: &'static str,
    pub btn_confirm_discard: &'static str,
    pub nothing_to_save: &'static str,
    pub feedback_settings_saved: &'static str,
    pub feedback_recording_started: &'static str,
    pub feedback_outbox_nothing_pending: &'static str,
    pub feedback_mic_denied_hint: &'static str,
    pub feedback_mic_ready: &'static str,
    pub feedback_mic_detected: &'static str,
    pub feedback_retrying_mic: &'static str,
    pub err_chunk_secs_positive: &'static str,

    // PR-13 / #61 client telemetry, retry failed, duplicate launch, window title, quick note
    pub duplicate_launch_title: &'static str,
    pub duplicate_launch_headless_message: &'static str,
    pub alert_upload_auth_failed_title: &'static str,
    pub alert_upload_auth_failed_message: &'static str,
    pub alert_upload_server_offline_title: &'static str,
    pub alert_upload_server_offline_message: &'static str,
    pub kv_active_upload: &'static str,
    pub kv_outbox_last_error: &'static str,
    pub kv_latest_upload: &'static str,
    pub retry_failed_uploads: &'static str,
    pub tray_retry_failed_uploads: &'static str,
    pub open_latest_summary: &'static str,
    pub notification_summary_ready_title: &'static str,
    pub feedback_retrying_failed_uploads: &'static str,
    pub feedback_no_failed_uploads: &'static str,
    pub feedback_opened_session_summary: &'static str,
    pub feedback_external_config_refreshed: &'static str,
    pub capture_meeting_window_title_label: &'static str,
    pub capture_meeting_window_title_hint: &'static str,
    pub window_title_quick_note: &'static str,
    pub tray_add_note_current: &'static str,
    pub tray_add_note_recent: &'static str,
    pub quick_note_heading_current: &'static str,
    pub quick_note_heading_recent: &'static str,
    pub quick_note_desc_local: &'static str,
    pub quick_note_desc_remote: &'static str,
    pub quick_note_save_btn: &'static str,
    pub feedback_quick_note_saved_local: &'static str,
    pub feedback_quick_note_saved_remote: &'static str,
    pub feedback_quick_note_no_session: &'static str,

    // PR-17 / #63 gentle echo-crosstalk headphone tip
    pub echo_tip_title: &'static str,
    pub echo_tip_message: &'static str,

    // Local-infer compute node status, controls & read-only parameters card
    pub section_local_infer: &'static str,
    pub local_infer_refresh: &'static str,
    pub local_infer_refreshing: &'static str,
    pub local_infer_reprobe: &'static str,
    pub local_infer_retry_probe: &'static str,
    pub local_infer_expand_params: &'static str,
    pub local_infer_collapse_params: &'static str,
    pub local_infer_btn_pause: &'static str,
    pub local_infer_btn_resume: &'static str,
    pub local_infer_btn_unload: &'static str,
    pub local_infer_pausing: &'static str,
    pub local_infer_resuming: &'static str,
    pub local_infer_unloading: &'static str,
    pub local_infer_pill_saturated: &'static str,
    pub local_infer_pill_inferring: &'static str,
    pub local_infer_pill_loaded: &'static str,
    pub local_infer_pill_sleeping: &'static str,
    pub local_infer_pill_paused: &'static str,
    pub local_infer_pill_offline: &'static str,
    pub local_infer_pill_cloud: &'static str,
    pub local_infer_pill_checking: &'static str,
    pub local_infer_pill_no_server: &'static str,
    pub local_infer_pill_unsaved: &'static str,
    pub local_infer_pill_legacy: &'static str,
    pub local_infer_pill_legacy_online: &'static str,
    pub local_infer_pill_server_err: &'static str,
    pub local_infer_pill_auth_err: &'static str,
    pub local_infer_source_configured: &'static str,
    pub local_infer_source_discovered: &'static str,
    pub local_infer_slots_label: &'static str,
    pub local_infer_stage_asr: &'static str,
    pub local_infer_stage_diar: &'static str,
    pub local_infer_stage_aligner: &'static str,
    pub local_infer_stage_badge_loaded: &'static str,
    pub local_infer_stage_badge_sleep: &'static str,
    pub local_infer_stage_badge_paused: &'static str,
    pub local_infer_stage_badge_offline: &'static str,
    pub local_infer_stage_badge_disabled: &'static str,
    pub local_infer_cloud_title: &'static str,
    pub local_infer_no_asr_title: &'static str,
    pub local_infer_cloud_hint: &'static str,
    pub local_infer_paused_reassurance: &'static str,
    pub local_infer_offline_reassurance: &'static str,
    pub local_infer_no_server_hint: &'static str,
    pub local_infer_unsaved_creds_hint: &'static str,
    pub local_infer_legacy_hint: &'static str,
    pub local_infer_checking_hint: &'static str,
    pub local_infer_group_runtime: &'static str,
    pub local_infer_group_models: &'static str,
    pub local_infer_server_models_note: &'static str,
    pub li_kv_url: &'static str,
    pub li_kv_backend_device: &'static str,
    pub li_kv_load_policy: &'static str,
    pub li_kv_idle_unload: &'static str,
    pub li_kv_threads: &'static str,
    pub li_kv_concurrency: &'static str,
    pub li_kv_max_upload: &'static str,
    pub li_kv_upload_timeout: &'static str,
    pub li_kv_auto_download: &'static str,
    pub li_kv_last_checked: &'static str,
    pub li_kv_model_asr: &'static str,
    pub li_kv_model_diar: &'static str,
    pub li_kv_model_aligner: &'static str,
}

const EN: Strings = Strings {
    window_title_settings: "Heard Settings",
    window_title_quick_start: "Start Recording",
    settings_heading: "Heard Settings",
    settings_subtitle: "Records you and the other side of your meetings, then uploads them to your heard server",

    language_label: "Language",
    language_auto: "Follow System",
    language_zh_cn: "简体中文",
    language_en: "English",

    tray_start_recording: "Start Recording",
    tray_stop_recording: "Stop Recording",
    tray_start_stop_recording: "Start / Stop Recording",
    tray_start_with_title_tags: "Start with Title / Tags...",
    tray_auto_detect_meetings: "Record Meetings Automatically",
    tray_toggle_auto_detect_meetings: "Turn Automatic Recording On / Off",
    tray_flush_outbox: "Upload Now",
    tray_flushing_outbox: "Uploading…",
    tray_open_web_console: "Open Web Console",
    tray_hide_settings: "Hide Settings",
    tray_settings: "Settings...",
    tray_quit: "Quit Heard",
    tray_windows_tooltip: "Heard — Meeting Recorder",
    notification_tray_error_title: "Heard Recorder Error",
    notification_tray_warning_title: "Heard Warning",

    tray_title_sealing: "Finishing",
    tray_title_standby: "",
    tray_status_standby: "Status: Standing by — meetings are recorded automatically",
    tray_status_sealing: "Status: Finishing the recording…",
    tray_status_idle: "Status: Idle",
    tray_status_waiting_tcc: "Status: Waiting for microphone permission (auto-record paused)",
    tray_setup_mic_permission: "⚠ Allow microphone permission — Set Up…",
    tray_tooltip_waiting_tcc: "Allow microphone permission in Settings to start recording",
    tray_status_mic_unavailable_auto_on: "Status: Recording unavailable — no microphone detected (auto-record paused)",
    tray_status_mic_unavailable_auto_off: "Status: Recording unavailable — no microphone detected",
    tray_mic_unavailable_hint: "Connect a microphone or select a default input device",
    tray_windows_mic_status: "Microphone Status / Details...",
    tray_retry_microphone: "Retry Microphone Check",
    badge_attention_needed: "⚠ Attention Needed",
    badge_mic_unavailable: "⚠ No Microphone",
    badge_waiting_tcc: "⚠ Allow Microphone",
    badge_standby: "Standing by",
    badge_sealing: "Finishing…",
    badge_idle: "Idle",
    alert_mic_unavailable_title: "No Microphone Detected",
    alert_mic_unavailable_message: "Recording can't start because no active microphone or default input device was found. Connect a microphone or choose a default input device in System Settings, then click Retry.",
    alert_mic_interrupted_title: "Microphone Disconnected",

    quick_start_heading: "Start Recording",
    quick_start_desc: "A title hint and tags help the AI write the meeting notes. Both are optional.",
    meeting_title_optional: "Title hint (optional)",
    meeting_title_placeholder: "e.g. Weekly Product Sync",
    tags_optional: "Tags (comma-separated, optional)",
    tags_placeholder: "e.g. product, roadmap, q4",
    cancel: "Cancel",

    config_load_error_banner: "⚠ The settings file could not be read — saving is disabled",
    reload: "Reload",
    dismiss: "Dismiss",

    section_quick_manual_recording: "MANUAL RECORDING",
    quick_title_placeholder: "Title hint (optional)",
    quick_tags_placeholder: "Tags, comma-separated (optional)",

    section_server_upload: "SERVER",
    server_url: "Server address",
    server_url_cli_override: "Server address (set by command line or environment)",
    clear_token: "Clear Token",
    undo_clear: "Undo Clear",
    auth_token_placeholder: "Paste a new token to replace it (leave blank to keep)",
    retain_uploaded: "Keep a local copy after upload",
    test_connection: "Test Connection",
    testing_short: "Testing...",
    testing_connection: "Testing connection...",
    open_web_console: "Open Web Console",

    section_outbox_runtime: "UPLOAD QUEUE",
    kv_recorder_state: "Recorder",
    kv_active_app: "Recording source",
    kv_outbox_pending: "Waiting to upload",
    kv_outbox_failed: "Upload failed",
    kv_background_sealing: "Being finalized",
    flush_outbox: "Upload Now",
    flush_outbox_uploading: "Uploading…",

    section_recording_auto_detect: "AUTOMATIC RECORDING",
    auto_detect_meetings: "Record meetings automatically",
    preroll_secs: "Keep before the meeting starts (s)",
    chunk_secs: "Crash-safe segment length (s)",
    end_grace_secs: "Keep after the meeting ends (s)",
    whitelist_hold_secs: "Custom meeting app hold time (s)",

    section_app_picker: "ADD APPS",
    installed_apps_loading: "Installed Apps (…)",
    refresh: "Refresh",
    picker_search_placeholder: "Search by app name or ID…",
    no_active_audio_apps: "No app is playing or recording sound right now. Join a call or play something, or switch to Installed Apps.",
    scanning_installed_apps: "Scanning installed applications...",
    no_installed_apps: "No matching installed app. You can also type a bundle ID or .exe in the lists above.",
    btn_meeting_checked: "✓ Meeting App",
    btn_add_meeting: "Mark as Meeting App",
    btn_excluded_checked: "✓ Excluded",
    btn_add_exclude: "Exclude Its Sound",
    badge_builtin_meeting: "Meeting app (built-in)",
    badge_custom_meeting: "Meeting app (added by you)",
    badge_builtin_excluded: "Excluded (built-in)",
    badge_custom_excluded: "Excluded (added by you)",
    badge_normal: "Not set",

    section_meeting_whitelist: "MEETING APPS",
    section_exclusion_blacklist: "EXCLUDED SOUNDS",
    show: "Show",
    hide: "Hide",
    filter_builtin_meeting_placeholder: "Filter…",
    filter_builtin_blacklist_placeholder: "Filter…",
    rule_group_off: "List off",
    rule_enabled: "Enabled",
    rule_disabled: "Disabled",
    rule_excluded: "Excluded",
    rule_allowed: "Allowed",
    exclusion_precedence_note: "If an app is in both lists, “Excluded” wins.",
    windows_loopback_exclusion_note: "On Windows only one excluded app can be filtered out at a time; in fallback mode everything you hear is recorded.",
    whitelist_input_placeholder: "Another app: bundle ID or .exe",
    blacklist_input_placeholder: "Another app: bundle ID or .exe",
    add: "Add",
    remove: "Remove",
    no_custom_meeting_apps: "No extra meeting apps added.",
    no_custom_excluded_apps: "No extra apps excluded.",

    section_permissions_readiness: "PERMISSIONS",
    btn_mic_privacy: "Open System Settings",
    btn_sys_audio_privacy: "Open System Settings",
    btn_recheck: "Check Again",
    kv_mic_tcc: "Microphone (your voice)",
    kv_process_tap: "System audio capture",
    kv_sys_audio_tcc: "System audio (the other side)",
    sys_audio_tcc_prompted: "macOS asks the first time you record",
    sys_audio_note_supported: "macOS doesn't report this permission. If the other side is silent in your recordings, turn it on in System Settings.",
    sys_audio_note_unsupported: "Recording system audio needs macOS 14.4 or later.",
    tap_ready_bundle_filter: "Available (per-app filtering)",
    tap_ready_pid_exclusion: "Available (per-process filtering)",
    tap_unavailable: "Unavailable (needs macOS 14.4+)",
    kv_app_bundle_identity: "App ID & signature",
    kv_active_audio_processes: "Processes using audio",
    kv_capture_engine: "Capture method",
    windows_capture_engine_value: "Per-app capture, falls back to full-device capture when needed",
    kv_active_loopback_mode: "Current capture mode",
    kv_excluded_pid: "Excluded process ID",
    windows_excluded_pid_device_fallback: "None (full-device capture)",
    kv_active_audio_sessions: "Audio sessions",
    unknown: "Unknown",
    unavailable: "Unavailable",

    section_advanced_diagnostics: "Advanced settings & diagnostics",
    kv_data_directory: "Data Directory",
    kv_ipc_endpoint: "Local control socket",
    kv_drift_compensation: "Sample-rate drift compensation",
    drift_enabled: "enabled",
    drift_disabled_default: "disabled (default)",
    kv_watchdog_timeouts: "Dropout detection",
    kv_process_rss: "Memory use",
    btn_open_data_folder: "Open Data Folder",

    feedback_ready: "All changes saved",
    btn_revert: "Discard Changes",
    btn_save_settings: "Save Settings",
    feedback_saving_settings: "Saving settings...",
    feedback_save_queued: "Saving current changes first; your latest edits will save right after.",
    feedback_reloaded_from_disk: "Changes discarded",
    feedback_recording_stopped: "Recording stopped. It uploads once it's finalized.",
    feedback_auto_detect_enabled: "Automatic recording is on",
    feedback_auto_detect_disabled: "Automatic recording is off",
    feedback_outbox_flush_requested: "Upload requested…",
    feedback_outbox_flush_triggered: "Uploading…",
    feedback_opened_web_console: "Opened Web Console",
    feedback_enter_server_url_before_test: "Enter the server address first",
    feedback_enter_valid_url_before_console: "Enter a valid server address (http:// or https://) first",
    feedback_configure_valid_url_before_console: "Enter a valid server address (http:// or https://) in Settings first",
    feedback_refreshing_installed_apps: "Refreshing installed apps...",
    feedback_enabled_builtin_meeting: "Enabled built-in meeting app (click Save to persist)",
    feedback_disabled_builtin_meeting: "Disabled built-in meeting app (click Save to persist)",
    feedback_enabled_builtin_exclusion: "Re-enabled built-in exclusion (click Save to persist)",
    feedback_disabled_builtin_exclusion: "Disabled built-in exclusion (click Save to persist)",
    feedback_already_in_custom_whitelist: "Already one of your meeting apps",
    feedback_already_in_custom_blacklist: "Already excluded",
    feedback_tcc_refreshed: "Permissions checked",
    feedback_enter_blacklist_id: "Type the app's bundle ID or process name (e.g. com.spotify.client)",
    feedback_enter_whitelist_id: "Type the app's bundle ID or process name (e.g. com.hnc.discord)",
    feedback_invalid_empty_app_id: "The app ID can't be empty",
    err_preroll_range: "Enter a whole number from 0 to 60",
    err_end_grace_positive: "Enter a number greater than 0",
    err_new_token_while_clearing_url: "You're removing the server address, so a new token can't be set. Fill in the address or leave the token blank.",
    err_reuse_token_on_url_change: "The server address changed, so the old token can't be reused. Enter a new token or click Clear Token.",

    tray_status_idle_auto_off: "Status: Idle · automatic recording is off",
    tray_setup_server: "⚠ Not connected to a server — Set Up…",
    setup_heading: "Finish these steps so Heard can record your meetings",
    setup_step_server: "Connect your heard server",
    setup_step_server_desc: "Defaults to http://127.0.0.1:4327 for local use (auto-reads local token when present). For a remote server, enter its address and token under “Server” below, then click Save Settings.",
    setup_step_mic: "Allow the microphone",
    setup_step_mic_desc: "Records your own voice. System audio (the other side) is asked the first time you record.",
    setup_step_mic_unavailable: "Connect a microphone",
    setup_step_mic_unavailable_desc: "No active input device was found. Connect a microphone or choose a default input device in System Settings, then click Retry.",
    setup_step_auto: "Turn on automatic recording",
    setup_step_auto_desc: "Recording starts when a meeting app is in a call, and stops and uploads when the call ends.",
    setup_step_auto_paused_desc: "Saved as On, but paused until a microphone is connected or selected as default.",
    setup_step_auto_unavailable_desc: "Can be turned on now, but automatic recording won't start until a microphone is available.",
    btn_allow_mic: "Allow Microphone",
    btn_turn_on: "Turn On",
    btn_retry: "Retry",
    btn_windows_sound_settings: "Sound Settings",
    auto_record_on_desc: "On: recording starts when one of the meeting apps below is in a call, and stops and uploads when the call ends.",
    auto_record_on_waiting_tcc_desc: "On (waiting for macOS recording permission): allow microphone access below so meetings can be recorded automatically.",
    auto_record_on_mic_unavailable_desc: "Preference saved (On), but recording can't start right now because no active microphone was found. Connect a microphone or choose a default input device in System Settings, then click Retry.",
    auto_record_off_desc: "Off: nothing is recorded unless you start a recording yourself.",
    auto_record_off_mic_unavailable_desc: "Off, and recording can't start right now because no active microphone was found. Connect a microphone or choose a default input device in System Settings.",
    auto_record_recording_mic_interrupted_desc: "Microphone disconnected during this recording — your voice isn't being captured. Reconnect a microphone or choose a default input device in System Settings, then click Retry.",
    auto_record_off_while_recording_desc: "Off: the current recording will continue until it ends (use Stop Recording above to stop now). Future meetings won't record automatically.",
    windows_mic_status_unavailable: "No active input device detected — connect a microphone or choose a default input device in Windows Settings",
    windows_mic_status_ready: "Available (managed in Windows Settings)",
    whitelist_desc: "Recording starts automatically when one of these apps is in a call.",
    blacklist_desc: "Sound from these apps (music, video…) is removed from recordings, and they never start a recording.",
    picker_desc: "Pick from apps playing sound right now or apps installed on this computer.",
    section_app_picker_toggle: "Add apps from running or installed list",
    auth_token_placeholder_unset: "Paste the access token from your heard server",
    auth_token_placeholder_loopback_discovered: "Using auto-discovered local server token (paste a token to override)",
    web_console_needs_url: "Fill in the server address to open the Web Console, where your recordings and notes are.",
    outbox_no_server_hint: "Not connected to a server yet: recordings stay on this computer and upload once you connect.",
    source_manual: "Manual",
    manual_desc: "For conversations outside meeting apps, such as in-person discussions.",
    manual_inputs_locked: "Recording in progress. The title and tags apply to the next recording.",
    advanced_recording_params: "Recording parameters",
    advanced_diagnostics_heading: "Diagnostics",
    unsaved_changes: "Unsaved changes",
    confirm_discard: "Discard all unsaved changes?",
    btn_confirm_discard: "Discard",
    nothing_to_save: "Nothing to save",
    feedback_settings_saved: "Settings saved",
    feedback_recording_started: "Recording started",
    feedback_outbox_nothing_pending: "No recordings waiting to upload",
    feedback_mic_denied_hint: "Microphone access was not granted. Click Open System Settings to allow it.",
    feedback_mic_ready: "Microphone is ready. Recording can now start.",
    feedback_mic_detected: "Input device detected. Full capture will start when recording begins.",
    feedback_retrying_mic: "Checking microphone...",
    err_chunk_secs_positive: "Enter a whole number greater than 0",

    duplicate_launch_title: "Heard Is Already Running",
    duplicate_launch_headless_message: "Another Heard recorder daemon is already running for this data directory. Stop it first before launching Heard Desktop.",
    alert_upload_auth_failed_title: "Server Authentication Failed (401)",
    alert_upload_auth_failed_message: "The server rejected your access token. Update the Auth Token under Server & Upload, then click Upload Now or Retry Failed Uploads. Your recordings remain safely stored on this computer.",
    alert_upload_server_offline_title: "Heard Server Unreachable",
    alert_upload_server_offline_message: "Couldn't reach your heard server. Recordings remain safely queued locally and will upload automatically when the server is back online.",
    kv_active_upload: "Uploading now",
    kv_outbox_last_error: "Last upload error",
    kv_latest_upload: "Latest upload",
    retry_failed_uploads: "Retry Failed",
    tray_retry_failed_uploads: "Retry Failed Uploads",
    open_latest_summary: "Open Summary",
    notification_summary_ready_title: "Meeting Summary Ready",
    feedback_retrying_failed_uploads: "Retrying permanently failed uploads…",
    feedback_no_failed_uploads: "No permanently failed uploads to retry",
    feedback_opened_session_summary: "Opened session summary in browser",
    feedback_external_config_refreshed: "Refreshed non-credential settings updated externally",
    capture_meeting_window_title_label: "Capture meeting window title as title hint (no OAuth)",
    capture_meeting_window_title_hint: "Optional: reads the active meeting window title locally when recording starts and uses it as the default title if none was entered.",
    window_title_quick_note: "Meeting Title & Tags",
    tray_add_note_current: "Add Title / Tags to Current Meeting...",
    tray_add_note_recent: "Add Title / Tags to Recent Meeting...",
    quick_note_heading_current: "Add title or tags to the current recording",
    quick_note_heading_recent: "Add title or tags to your recent meeting",
    quick_note_desc_local: "Updates the local recording metadata before it uploads to your heard server.",
    quick_note_desc_remote: "Already uploaded — saving updates the session title and tags directly on your heard server.",
    quick_note_save_btn: "Save Title / Tags",
    feedback_quick_note_saved_local: "Meeting title and tags saved locally",
    feedback_quick_note_saved_remote: "Meeting title and tags updated on server",
    feedback_quick_note_no_session: "No active or recent meeting session to annotate yet",

    echo_tip_title: "Headphone Tip",
    echo_tip_message: "Detected speakerphone echo in your recent meeting — wearing headphones next time will keep transcripts cleaner.",

    section_local_infer: "LOCAL INFERENCE NODE · local-infer",
    local_infer_refresh: "Refresh",
    local_infer_refreshing: "Refreshing…",
    local_infer_reprobe: "Re-probe",
    local_infer_retry_probe: "Retry Probe",
    local_infer_expand_params: "Show All Parameters ▾",
    local_infer_collapse_params: "Hide Parameters ▴",
    local_infer_btn_pause: "Pause",
    local_infer_btn_resume: "Resume",
    local_infer_btn_unload: "Unload Model",
    local_infer_pausing: "Pausing…",
    local_infer_resuming: "Resuming…",
    local_infer_unloading: "Unloading…",
    local_infer_pill_saturated: "Busy · Queue Full",
    local_infer_pill_inferring: "Online · Inferring",
    local_infer_pill_loaded: "Online · Active",
    local_infer_pill_sleeping: "Online · On-Demand Sleep",
    local_infer_pill_paused: "Paused",
    local_infer_pill_offline: "Offline · Waiting for Recovery",
    local_infer_pill_cloud: "Not Connected",
    local_infer_pill_checking: "Checking…",
    local_infer_pill_no_server: "Server Not Set",
    local_infer_pill_unsaved: "Pending Verification",
    local_infer_pill_legacy: "Legacy Server",
    local_infer_pill_legacy_online: "Online (Basic)",
    local_infer_pill_server_err: "Server Unreachable",
    local_infer_pill_auth_err: "Auth Failed",
    local_infer_source_configured: "Configured",
    local_infer_source_discovered: "Auto-discovered",
    local_infer_slots_label: "Slots",
    local_infer_stage_asr: "1 · ASR",
    local_infer_stage_diar: "2 · Diarize",
    local_infer_stage_aligner: "3 · Aligner",
    local_infer_stage_badge_loaded: "Worker active",
    local_infer_stage_badge_sleep: "On-demand",
    local_infer_stage_badge_paused: "Paused",
    local_infer_stage_badge_offline: "Unreachable",
    local_infer_stage_badge_disabled: "Off",
    local_infer_cloud_title: "Your server is currently using a cloud ASR backend without a local inference node.",
    local_infer_no_asr_title: "Neither a local inference node nor a cloud ASR backend is active on your server yet.",
    local_infer_cloud_hint: "Start heard-local-infer on 127.0.0.1:8090 alongside the server, or configure local_infer.url in server config.yaml, to switch to live status and parameters.",
    local_infer_paused_reassurance: "Recordings remain safely queued on your server and will transcribe automatically once you resume.",
    local_infer_offline_reassurance: "Recordings remain safely queued on your server and will transcribe automatically once the node recovers.",
    local_infer_no_server_hint: "Configure your heard server above to view aggregated local-infer node status and parameters.",
    local_infer_unsaved_creds_hint: "Server address or token was edited — click Test Connection, Refresh, or Save Settings to query the updated server.",
    local_infer_legacy_hint: "Connected heard server is an older version without local-infer status aggregation. Upgrade apps/server to inspect node status and parameters.",
    local_infer_checking_hint: "Querying local-infer node status via your heard server…",
    local_infer_group_runtime: "NODE & RUNTIME GOVERNANCE (RUNTIME)",
    local_infer_group_models: "INFERENCE MODELS (MODELS)",
    local_infer_server_models_note: "Silero VAD & WeSpeaker voiceprint run on the server",
    li_kv_url: "Node URL",
    li_kv_backend_device: "Backend → Device",
    li_kv_load_policy: "Worker & load policy",
    li_kv_idle_unload: "Idle auto-unload",
    li_kv_threads: "Compute threads",
    li_kv_concurrency: "Concurrency & queue",
    li_kv_max_upload: "Max file upload",
    li_kv_upload_timeout: "Upload / decode timeout",
    li_kv_auto_download: "Auto-download models",
    li_kv_last_checked: "Last health check",
    li_kv_model_asr: "ASR",
    li_kv_model_diar: "Diarizer",
    li_kv_model_aligner: "Aligner",
};

const ZH_CN: Strings = Strings {
    window_title_settings: "Heard 设置",
    window_title_quick_start: "开始录音",
    settings_heading: "Heard 设置",
    settings_subtitle: "开会时录下你和对方的声音，并上传到你的 heard 服务端",

    language_label: "界面语言",
    language_auto: "跟随系统",
    language_zh_cn: "简体中文",
    language_en: "English",

    tray_start_recording: "开始录音",
    tray_stop_recording: "停止录音",
    tray_start_stop_recording: "开始 / 停止录音",
    tray_start_with_title_tags: "带标题 / 标签开始录音…",
    tray_auto_detect_meetings: "开会时自动录音",
    tray_toggle_auto_detect_meetings: "开启 / 关闭自动录音",
    tray_flush_outbox: "立即上传",
    tray_flushing_outbox: "正在上传…",
    tray_open_web_console: "打开 Web 管理台",
    tray_hide_settings: "隐藏设置",
    tray_settings: "设置…",
    tray_quit: "退出 Heard",
    tray_windows_tooltip: "Heard — 会议录音器",
    notification_tray_error_title: "Heard 录音错误",
    notification_tray_warning_title: "Heard 提示",

    tray_title_sealing: "整理中",
    tray_title_standby: "",
    tray_status_standby: "状态：待命 · 开会时会自动录音",
    tray_status_sealing: "状态：正在整理录音文件…",
    tray_status_idle: "状态：空闲",
    tray_status_waiting_tcc: "状态：等待麦克风权限（自动录音已暂停）",
    tray_setup_mic_permission: "⚠ 需要麦克风权限 — 去设置…",
    tray_tooltip_waiting_tcc: "请在设置中允许麦克风权限后再开始录音",
    tray_status_mic_unavailable_auto_on: "状态：无法录音 · 未检测到麦克风（自动录音已暂停）",
    tray_status_mic_unavailable_auto_off: "状态：无法录音 · 未检测到麦克风",
    tray_mic_unavailable_hint: "请连接麦克风或选择系统默认输入设备",
    tray_windows_mic_status: "麦克风状态 / 详情…",
    tray_retry_microphone: "重新检测麦克风",
    badge_attention_needed: "⚠ 需要关注",
    badge_mic_unavailable: "⚠ 缺少麦克风",
    badge_waiting_tcc: "⚠ 等待麦克风权限",
    badge_standby: "待命中",
    badge_sealing: "整理录音中…",
    badge_idle: "空闲",
    alert_mic_unavailable_title: "未检测到可用麦克风",
    alert_mic_unavailable_message: "当前没有可用的麦克风或系统默认输入设备，录音暂时无法启动。请连接麦克风，或在系统设置中选择默认输入设备后点击「重试」。",
    alert_mic_interrupted_title: "录音中麦克风已断开",

    quick_start_heading: "开始录音",
    quick_start_desc: "标题提示和标签能帮 AI 写纪要，都可以留空。",
    meeting_title_optional: "会议标题提示（可选）",
    meeting_title_placeholder: "例如：产品周会",
    tags_optional: "标签（用逗号分隔，可选）",
    tags_placeholder: "例如：产品, 路线图, Q4",
    cancel: "取消",

    config_load_error_banner: "⚠ 读取设置文件失败，暂时无法保存",
    reload: "重新加载",
    dismiss: "忽略",

    section_quick_manual_recording: "手动录音",
    quick_title_placeholder: "会议标题提示（可选）",
    quick_tags_placeholder: "标签，用逗号分隔（可选）",

    section_server_upload: "连接服务端",
    server_url: "服务端地址",
    server_url_cli_override: "服务端地址（已由命令行或环境变量指定）",
    clear_token: "清除 Token",
    undo_clear: "撤销清除",
    auth_token_placeholder: "输入新 Token 可替换（留空则保持不变）",
    retain_uploaded: "上传成功后在本机保留一份录音",
    test_connection: "测试连接",
    testing_short: "测试中…",
    testing_connection: "正在测试连接…",
    open_web_console: "打开 Web 管理台",

    section_outbox_runtime: "上传队列",
    kv_recorder_state: "录音状态",
    kv_active_app: "录音来源",
    kv_outbox_pending: "等待上传",
    kv_outbox_failed: "上传失败",
    kv_background_sealing: "正在整理的录音",
    flush_outbox: "立即上传",
    flush_outbox_uploading: "正在上传…",

    section_recording_auto_detect: "自动录音",
    auto_detect_meetings: "开会时自动录音",
    preroll_secs: "会议开始前预录（秒）",
    chunk_secs: "防断电分段（秒）",
    end_grace_secs: "会议结束后再录（秒）",
    whitelist_hold_secs: "自定义会议应用持续多久才开始录（秒）",

    section_app_picker: "添加应用",
    installed_apps_loading: "已安装应用 (…)",
    refresh: "刷新",
    picker_search_placeholder: "按应用名称或 ID 搜索…",
    no_active_audio_apps: "现在没有应用在发声。可以先打开会议或播放声音，或切换到「已安装应用」。",
    scanning_installed_apps: "正在扫描已安装应用…",
    no_installed_apps: "没找到匹配的已安装应用。也可以在上方名单里直接输入 Bundle ID 或 .exe。",
    btn_meeting_checked: "✓ 会议应用",
    btn_add_meeting: "设为会议应用",
    btn_excluded_checked: "✓ 已排除",
    btn_add_exclude: "排除声音",
    badge_builtin_meeting: "会议应用（内置）",
    badge_custom_meeting: "会议应用（你添加的）",
    badge_builtin_excluded: "已排除（内置）",
    badge_custom_excluded: "已排除（你添加的）",
    badge_normal: "未设置",

    section_meeting_whitelist: "会议应用",
    section_exclusion_blacklist: "排除的声音",
    show: "展开",
    hide: "收起",
    filter_builtin_meeting_placeholder: "筛选…",
    filter_builtin_blacklist_placeholder: "筛选…",
    rule_group_off: "列表已关闭",
    rule_enabled: "已启用",
    rule_disabled: "已禁用",
    rule_excluded: "已排除",
    rule_allowed: "已允许",
    exclusion_precedence_note: "同一个应用两边都有时，以「排除」为准。",
    windows_loopback_exclusion_note: "Windows 上同一时间只能剔除一个被排除应用的声音；降级模式下会录下所有正在播放的声音。",
    whitelist_input_placeholder: "其他应用的 Bundle ID 或 .exe",
    blacklist_input_placeholder: "其他应用的 Bundle ID 或 .exe",
    add: "添加",
    remove: "移除",
    no_custom_meeting_apps: "没有额外添加的会议应用。",
    no_custom_excluded_apps: "没有额外排除的应用。",

    section_permissions_readiness: "录音权限",
    btn_mic_privacy: "打开系统设置",
    btn_sys_audio_privacy: "打开系统设置",
    btn_recheck: "重新检查",
    kv_mic_tcc: "麦克风（录你说的话）",
    kv_process_tap: "系统音频采集",
    kv_sys_audio_tcc: "系统音频（录会议对方的声音）",
    sys_audio_tcc_prompted: "第一次录音时系统会询问",
    sys_audio_note_supported: "macOS 不提供查询这项权限的方法。如果录音里对方没有声音，请到系统设置里打开。",
    sys_audio_note_unsupported: "录制系统音频需要 macOS 14.4 或更高版本。",
    tap_ready_bundle_filter: "可用（按应用过滤）",
    tap_ready_pid_exclusion: "可用（按进程过滤）",
    tap_unavailable: "不可用（需要 macOS 14.4+）",
    kv_app_bundle_identity: "应用标识与签名",
    kv_active_audio_processes: "正在使用音频的进程",
    kv_capture_engine: "采集方式",
    windows_capture_engine_value: "按应用采集，必要时自动改为整机采集",
    kv_active_loopback_mode: "当前采集模式",
    kv_excluded_pid: "被剔除的进程 ID",
    windows_excluded_pid_device_fallback: "无（整机采集）",
    kv_active_audio_sessions: "音频会话",
    unknown: "未知",
    unavailable: "不可用",

    section_advanced_diagnostics: "高级设置与诊断",
    kv_data_directory: "数据目录",
    kv_ipc_endpoint: "本机控制接口",
    kv_drift_compensation: "采样率漂移补偿",
    drift_enabled: "已启用",
    drift_disabled_default: "已禁用（默认）",
    kv_watchdog_timeouts: "断流检测",
    kv_process_rss: "内存占用",
    btn_open_data_folder: "打开数据目录",

    feedback_ready: "所有更改都已保存",
    btn_revert: "放弃更改",
    btn_save_settings: "保存设置",
    feedback_saving_settings: "正在保存设置…",
    feedback_save_queued: "正在保存上一次修改，新改动已排队，稍后自动保存。",
    feedback_reloaded_from_disk: "已放弃未保存的更改",
    feedback_recording_stopped: "录音已停止，整理好后会自动上传。",
    feedback_auto_detect_enabled: "已开启自动录音",
    feedback_auto_detect_disabled: "已关闭自动录音",
    feedback_outbox_flush_requested: "已请求上传…",
    feedback_outbox_flush_triggered: "正在上传…",
    feedback_opened_web_console: "已打开 Web 管理台",
    feedback_enter_server_url_before_test: "请先填写服务端地址",
    feedback_enter_valid_url_before_console: "请先填写有效的服务端地址（http:// 或 https://）",
    feedback_configure_valid_url_before_console: "请先在设置里填写有效的服务端地址（http:// 或 https://）",
    feedback_refreshing_installed_apps: "正在刷新已安装应用列表…",
    feedback_enabled_builtin_meeting: "已启用内置会议应用（点击「保存设置」生效）",
    feedback_disabled_builtin_meeting: "已禁用内置会议应用（点击「保存设置」生效）",
    feedback_enabled_builtin_exclusion: "已重新启用内置排除规则（点击「保存设置」生效）",
    feedback_disabled_builtin_exclusion: "已禁用内置排除规则（点击「保存设置」生效）",
    feedback_already_in_custom_whitelist: "已经在会议应用里了",
    feedback_already_in_custom_blacklist: "已经在排除名单里了",
    feedback_tcc_refreshed: "已重新检查权限",
    feedback_enter_blacklist_id: "请输入应用的 Bundle ID 或进程名（例如 com.spotify.client）",
    feedback_enter_whitelist_id: "请输入应用的 Bundle ID 或进程名（例如 com.hnc.discord）",
    feedback_invalid_empty_app_id: "应用标识不能为空",
    err_preroll_range: "请输入 0 到 60 之间的整数",
    err_end_grace_positive: "请输入大于 0 的秒数",
    err_new_token_while_clearing_url: "清空服务端地址时不能同时填写新 Token。请填写服务端地址，或把 Token 留空。",
    err_reuse_token_on_url_change: "服务端地址变了，不能沿用旧 Token。请输入新 Token，或先点「清除 Token」。",

    tray_status_idle_auto_off: "状态：空闲 · 自动录音已关闭",
    tray_setup_server: "⚠ 还没连接服务端 — 去设置…",
    setup_heading: "完成以下设置后，Heard 就能自动录会议",
    setup_step_server: "连接你的 heard 服务端",
    setup_step_server_desc: "默认连接本机 http://127.0.0.1:4327（存在本机密钥时自动读取）。如连接远程服务端，请在下方「连接服务端」填写地址与 Token，然后点「保存设置」。",
    setup_step_mic: "允许使用麦克风",
    setup_step_mic_desc: "用来录你说的话。录会议对方声音的「系统音频」权限会在第一次录音时询问。",
    setup_step_mic_unavailable: "连接或选择可用麦克风",
    setup_step_mic_unavailable_desc: "未检测到可用输入设备。请连接麦克风，或在系统设置中选择默认输入设备后点击「重试」。",
    setup_step_auto: "打开自动录音",
    setup_step_auto_desc: "会议应用开始通话时自动录音，通话结束后自动停止并上传。",
    setup_step_auto_paused_desc: "已保存为开启，但需先连接麦克风或选择默认输入设备后才能自动录音。",
    setup_step_auto_unavailable_desc: "可先开启偏好，但在接入可用麦克风前不会自动开始录音。",
    btn_allow_mic: "允许麦克风",
    btn_turn_on: "打开",
    btn_retry: "重试",
    btn_windows_sound_settings: "声音设置",
    auto_record_on_desc: "已开启：下方任一会议应用开始通话时自动录音，通话结束后自动停止并上传。",
    auto_record_on_waiting_tcc_desc: "已开启（等待系统录音权限）：允许下方麦克风权限后即可自动开始录会议。",
    auto_record_on_mic_unavailable_desc: "已保留开启偏好，但当前未检测到可用麦克风，录音暂时无法启动。请连接麦克风，或在系统设置中选择默认输入设备后点击「重试」。",
    auto_record_off_desc: "已关闭：除非手动开始录音，否则不会录。",
    auto_record_off_mic_unavailable_desc: "已关闭，且当前未检测到可用麦克风，手动录音暂时也无法启动。请连接麦克风或在系统设置中选择默认输入设备。",
    auto_record_recording_mic_interrupted_desc: "当前录音过程中麦克风已断开，暂时无法录下你的声音。请重新连接麦克风，或在系统设置中选择默认输入设备后点击「重试」。",
    auto_record_off_while_recording_desc: "已关闭：当前录音会继续到结束（点上方「停止录音」可立即停止）；之后的会议不会再自动录。",
    windows_mic_status_unavailable: "未检测到可用输入设备 — 请连接麦克风或在 Windows 系统设置中选择默认输入设备",
    windows_mic_status_ready: "可用（在 Windows 系统设置中管理）",
    whitelist_desc: "这些应用开始通话时自动开始录音。",
    blacklist_desc: "录音时剔除这些应用的声音（如音乐、视频），它们也不会触发自动录音。",
    picker_desc: "从正在发声或本机已安装的应用里挑选。",
    section_app_picker_toggle: "从正在发声或已安装应用中添加",
    auth_token_placeholder_unset: "粘贴 heard 服务端的访问 Token",
    auth_token_placeholder_loopback_discovered: "已自动使用本机服务端密钥（粘贴新 Token 可覆盖）",
    web_console_needs_url: "填写服务端地址后，可以在 Web 管理台查看录音和纪要。",
    outbox_no_server_hint: "还没连接服务端：录音会先保存在本机，连上后自动上传。",
    source_manual: "手动",
    manual_desc: "用于不在会议应用里的谈话，比如线下讨论。",
    manual_inputs_locked: "正在录音。标题和标签会用于下一次录音。",
    advanced_recording_params: "录音参数",
    advanced_diagnostics_heading: "诊断信息",
    unsaved_changes: "有未保存的更改",
    confirm_discard: "确定放弃所有未保存的更改？",
    btn_confirm_discard: "放弃",
    nothing_to_save: "没有需要保存的更改",
    feedback_settings_saved: "设置已保存",
    feedback_recording_started: "已开始录音",
    feedback_outbox_nothing_pending: "当前没有等待上传的录音",
    feedback_mic_denied_hint: "未授予麦克风权限。请点击「打开系统设置」手动开启。",
    feedback_mic_ready: "麦克风已就绪，现在可以正常录音。",
    feedback_mic_detected: "已检测到可用输入设备，开始录音时将启动完整采集。",
    feedback_retrying_mic: "正在检测麦克风…",
    err_chunk_secs_positive: "请输入大于 0 的整数",

    duplicate_launch_title: "Heard 已在运行",
    duplicate_launch_headless_message: "当前数据目录已有 heard-recorder 后台守护进程在运行。请先停止该进程，再启动 Heard 桌面端。",
    alert_upload_auth_failed_title: "服务端鉴权失败 (401)",
    alert_upload_auth_failed_message: "服务端拒绝了当前访问 Token。请在「服务端与上传」中更新 Token，再点击「立即上传」或「重试失败项」。你的录音已安全保留在本机。",
    alert_upload_server_offline_title: "服务端暂不可达",
    alert_upload_server_offline_message: "暂时无法连接到 heard 服务端。录音已安全保留在本地队列中，服务端恢复后会自动重试上传。",
    kv_active_upload: "当前上传进度",
    kv_outbox_last_error: "最近上传错误",
    kv_latest_upload: "最近上传任务",
    retry_failed_uploads: "重试失败项",
    tray_retry_failed_uploads: "重试永久失败上传",
    open_latest_summary: "打开纪要详情",
    notification_summary_ready_title: "会议纪要已就绪",
    feedback_retrying_failed_uploads: "正在重试永久失败的上传项…",
    feedback_no_failed_uploads: "当前没有需要重试的永久失败上传项",
    feedback_opened_session_summary: "已在浏览器打开会议纪要详情",
    feedback_external_config_refreshed: "已自动同步外部修改的非凭据设置",
    capture_meeting_window_title_label: "捕获活跃会议窗口标题作为主题提示（无需 OAuth）",
    capture_meeting_window_title_hint: "可选开关：开始录音时仅在本地读取活跃会议窗口标题，并在未手动填写主题时自动作为 title_hint。",
    window_title_quick_note: "补充会议主题与标签",
    tray_add_note_current: "给当前会议补主题或标签...",
    tray_add_note_recent: "给刚结束会议补主题或标签...",
    quick_note_heading_current: "给当前正在录制的会议补主题或标签",
    quick_note_heading_recent: "给刚结束的会议补主题或标签",
    quick_note_desc_local: "将直接写入本机录音元数据，随录音一起上传到 heard 服务端。",
    quick_note_desc_remote: "该会议已上传，保存后会直接同步更新服务端上的会议标题与标签。",
    quick_note_save_btn: "保存主题与标签",
    feedback_quick_note_saved_local: "已保存本机会议主题与标签",
    feedback_quick_note_saved_remote: "已同步更新服务端会议主题与标签",
    feedback_quick_note_no_session: "当前没有正在进行或刚结束的会议可补充备注",

    echo_tip_title: "佩戴耳机建议",
    echo_tip_message: "检测到刚完成的会议存在较明显外放回声串轨，下次会议建议佩戴耳机，可让逐字稿与发言统计更准确。",

    section_local_infer: "本地推理节点 · local-infer",
    local_infer_refresh: "刷新",
    local_infer_refreshing: "刷新中…",
    local_infer_reprobe: "重新探测",
    local_infer_retry_probe: "重试探测",
    local_infer_expand_params: "展开全部参数 ▾",
    local_infer_collapse_params: "收起参数 ▴",
    local_infer_btn_pause: "暂停推理",
    local_infer_btn_resume: "恢复推理",
    local_infer_btn_unload: "释放内存",
    local_infer_pausing: "暂停中…",
    local_infer_resuming: "恢复中…",
    local_infer_unloading: "释放中…",
    local_infer_pill_saturated: "满载推理中",
    local_infer_pill_inferring: "在线 · 推理中",
    local_infer_pill_loaded: "在线 · 活跃",
    local_infer_pill_sleeping: "在线 · 按需休眠",
    local_infer_pill_paused: "已暂停推理",
    local_infer_pill_offline: "离线 · 等待恢复",
    local_infer_pill_cloud: "未接入",
    local_infer_pill_checking: "探测中…",
    local_infer_pill_no_server: "未连接服务端",
    local_infer_pill_unsaved: "待测试确认",
    local_infer_pill_legacy: "旧版服务端",
    local_infer_pill_legacy_online: "在线（基础态）",
    local_infer_pill_server_err: "服务端暂不可达",
    local_infer_pill_auth_err: "服务端鉴权失败",
    local_infer_source_configured: "显式配置",
    local_infer_source_discovered: "本机自动发现",
    local_infer_slots_label: "槽位",
    local_infer_stage_asr: "1 · ASR",
    local_infer_stage_diar: "2 · 分离",
    local_infer_stage_aligner: "3 · 词级对齐",
    local_infer_stage_badge_loaded: "子进程活跃",
    local_infer_stage_badge_sleep: "按需加载",
    local_infer_stage_badge_paused: "已暂停",
    local_infer_stage_badge_offline: "不可达",
    local_infer_stage_badge_disabled: "未启用",
    local_infer_cloud_title: "当前由服务端调用云端转写接口，未启用本地重算力节点。",
    local_infer_no_asr_title: "当前服务端尚未接入本地重算力节点（也未配置云端转写）。",
    local_infer_cloud_hint: "若在服务端同机 127.0.0.1:8090 启动 heard-local-infer，或在服务端 config.yaml 配置 local_infer.url，此处将自动切换为实时状态与全量参数视图。",
    local_infer_paused_reassurance: "录音仍在服务端安全排队，点击「恢复推理」后将自动继续转写，不会丢稿。",
    local_infer_offline_reassurance: "录音仍在服务端安全排队，节点恢复上线后将自动续转，不会丢稿。",
    local_infer_no_server_hint: "请先在上方填写并连接 heard 服务端，桌面端将经服务端聚合展示算力节点状态与全量参数。",
    local_infer_unsaved_creds_hint: "服务端地址或 Token 有未保存改动 — 点击「测试连接」「刷新」或「保存设置」后刷新节点状态。",
    local_infer_legacy_hint: "当前连接的 heard 服务端版本较旧，暂未提供 local-infer 状态聚合接口；升级服务端后即可查看全量节点参数。",
    local_infer_checking_hint: "正在经 heard 服务端获取本地推理节点状态…",
    local_infer_group_runtime: "节点与运行治理（Runtime）",
    local_infer_group_models: "推理模型与标识（Models）",
    local_infer_server_models_note: "Silero VAD 与 WeSpeaker 跨场声纹运行在服务端本机",
    li_kv_url: "节点地址",
    li_kv_backend_device: "推理后端",
    li_kv_load_policy: "子进程 / 加载策略",
    li_kv_idle_unload: "空闲自动卸载",
    li_kv_threads: "计算线程",
    li_kv_concurrency: "并发与队列上限",
    li_kv_max_upload: "单文件上传上限",
    li_kv_upload_timeout: "上传 / 解码超时",
    li_kv_auto_download: "自动下载模型",
    li_kv_last_checked: "最近探活时间",
    li_kv_model_asr: "ASR",
    li_kv_model_diar: "Diarizer",
    li_kv_model_aligner: "Aligner",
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
        self.token_status_label_with_loopback(is_new, is_clear, configured, override_active, false)
    }

    pub fn token_status_label_with_loopback(
        self,
        is_new: bool,
        is_clear: bool,
        configured: bool,
        override_active: bool,
        loopback_discovered: bool,
    ) -> &'static str {
        if !is_new && !is_clear && !configured && !override_active && loopback_discovered {
            return match self {
                Self::En => "Access token (auto-discovered from local server)",
                Self::ZhCn => "访问 Token（已自动发现本机服务端密钥）",
            };
        }
        match self {
            Self::En => match (is_new, is_clear, configured, override_active) {
                (true, _, _, true) => "Access token (new · set by command line)",
                (true, _, _, false) => "Access token (new, not saved yet)",
                (false, true, _, true) => "Access token (cleared on save · set by command line)",
                (false, true, _, false) => "Access token (cleared on save)",
                (false, false, true, true) => "Access token (saved · set by command line)",
                (false, false, false, true) => "Access token (set by command line)",
                (false, false, true, false) => "Access token (saved)",
                (false, false, false, false) => "Access token (not set)",
            },
            Self::ZhCn => match (is_new, is_clear, configured, override_active) {
                (true, _, _, true) => "访问 Token（新填写 · 已由命令行指定）",
                (true, _, _, false) => "访问 Token（新填写，尚未保存）",
                (false, true, _, true) => "访问 Token（保存时清除 · 已由命令行指定）",
                (false, true, _, false) => "访问 Token（保存时清除）",
                (false, false, true, true) => "访问 Token（已保存 · 已由命令行指定）",
                (false, false, false, true) => "访问 Token（已由命令行指定）",
                (false, false, true, false) => "访问 Token（已保存）",
                (false, false, false, false) => "访问 Token（未填写）",
            },
        }
    }

    pub fn active_audio_io_tag(self, output: bool, input: bool) -> &'static str {
        match self {
            Self::En => match (output, input) {
                (true, true) => "playing · mic",
                (true, false) => "playing",
                (false, true) => "mic",
                (false, false) => "active",
            },
            Self::ZhCn => match (output, input) {
                (true, true) => "播放 · 用麦",
                (true, false) => "播放",
                (false, true) => "用麦",
                (false, false) => "使用中",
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
        if app == "manual" {
            self.t().source_manual.to_owned()
        } else if heard_recorder::detect::rules::builtin_meeting_app_spec(app).is_some() {
            self.builtin_meeting_display_name(app).to_owned()
        } else {
            app.to_owned()
        }
    }

    pub fn fmt_tray_status_recording(
        self,
        recovering: bool,
        elapsed: &str,
        app: Option<&str>,
    ) -> String {
        let (lead, prefix) = match (self, recovering) {
            (Self::En, false) => ("Status: ", "Recording"),
            (Self::En, true) => ("Status: ", "Reconnecting audio"),
            (Self::ZhCn, false) => ("状态：", "录音中"),
            (Self::ZhCn, true) => ("状态：", "正在恢复采集"),
        };
        match app {
            Some(a) if !a.is_empty() => {
                let label = self.fmt_active_meeting_app(a);
                format!("{lead}● {prefix} {elapsed} · {label}")
            }
            _ => format!("{lead}● {prefix} {elapsed}"),
        }
    }

    pub fn fmt_badge_recording(self, elapsed: &str, app: Option<&str>, has_alert: bool) -> String {
        let prefix = match self {
            Self::En => "Recording",
            Self::ZhCn => "录音中",
        };
        let base = match app {
            Some(a) if !a.is_empty() => {
                let label = self.fmt_active_meeting_app(a);
                format!("● {prefix} {elapsed} · {label}")
            }
            _ => format!("● {prefix} {elapsed}"),
        };
        if has_alert {
            format!("⚠ {base}")
        } else {
            base
        }
    }

    pub fn fmt_tray_outbox(self, pending: usize, failed: usize, sealing: usize) -> String {
        self.fmt_tray_outbox_status(pending, failed, sealing, false)
    }

    pub fn fmt_tray_outbox_status(
        self,
        pending: usize,
        failed: usize,
        sealing: usize,
        flushing: bool,
    ) -> String {
        self.fmt_tray_outbox_telemetry(pending, failed, sealing, flushing, None, None)
    }

    pub fn fmt_tray_outbox_telemetry(
        self,
        pending: usize,
        failed: usize,
        sealing: usize,
        flushing: bool,
        active_upload_pct: Option<u8>,
        last_error: Option<&str>,
    ) -> String {
        let base = match self {
            Self::En => match (flushing, active_upload_pct, sealing > 0) {
                (true, Some(pct), true) => format!(
                    "Upload queue: {pending} waiting · {failed} failed (uploading {pct}%, {sealing} finishing)"
                ),
                (true, Some(pct), false) => {
                    format!("Upload queue: {pending} waiting · {failed} failed (uploading {pct}%)")
                }
                (true, None, true) => format!(
                    "Upload queue: {pending} waiting · {failed} failed (uploading…, {sealing} finishing)"
                ),
                (true, None, false) => {
                    format!("Upload queue: {pending} waiting · {failed} failed (uploading…)")
                }
                (false, _, true) => {
                    format!("Upload queue: {pending} waiting · {failed} failed ({sealing} finishing)")
                }
                (false, _, false) => format!("Upload queue: {pending} waiting · {failed} failed"),
            },
            Self::ZhCn => match (flushing, active_upload_pct, sealing > 0) {
                (true, Some(pct), true) => {
                    format!("上传队列：{pending} 等待 · {failed} 失败（正在上传 {pct}%，{sealing} 整理中）")
                }
                (true, Some(pct), false) => {
                    format!("上传队列：{pending} 等待 · {failed} 失败（正在上传 {pct}%）")
                }
                (true, None, true) => {
                    format!("上传队列：{pending} 等待 · {failed} 失败（正在上传…，{sealing} 整理中）")
                }
                (true, None, false) => {
                    format!("上传队列：{pending} 等待 · {failed} 失败（正在上传…）")
                }
                (false, _, true) => {
                    format!("上传队列：{pending} 等待 · {failed} 失败（{sealing} 整理中）")
                }
                (false, _, false) => format!("上传队列：{pending} 等待 · {failed} 失败"),
            },
        };
        if let Some(err) = last_error.filter(|e| !e.is_empty())
            && (pending > 0 || failed > 0)
        {
            format!("{base} · {err}")
        } else {
            base
        }
    }

    pub fn fmt_tray_open_latest_summary(self, title: &str) -> String {
        let short: String = title.chars().take(36).collect();
        let display = if title.chars().count() > 36 {
            format!("{short}…")
        } else {
            short
        };
        match self {
            Self::En => format!("Open Latest Summary: {display}"),
            Self::ZhCn => format!("打开最新纪要：{display}"),
        }
    }

    pub fn fmt_notification_summary_ready_body(self, title: &str) -> String {
        match self {
            Self::En => format!("“{title}” has finished processing. Click Open Summary in Settings or the tray menu to view it."),
            Self::ZhCn => format!("「{title}」已完成转写与纪要生成，可在托盘菜单或设置页一键打开详情。"),
        }
    }

    pub fn fmt_quick_note_failed(self, err: &str) -> String {
        let err = self.localize_runtime_error(err);
        match self {
            Self::En => format!("Couldn't save meeting title/tags: {err}"),
            Self::ZhCn => format!("保存会议主题与标签失败：{err}"),
        }
    }

    pub fn fmt_retry_failed_uploads_count(self, count: usize) -> String {
        match self {
            Self::En => format!("Requeued {count} failed upload(s); uploading now…"),
            Self::ZhCn => format!("已重新入队 {count} 条永久失败录音，正在上传…"),
        }
    }

    pub fn fmt_latest_upload_summary(
        self,
        title: &str,
        job_status: &str,
        failed_stage: Option<&str>,
    ) -> String {
        match self {
            Self::En => match job_status {
                "done" => format!("{title} · Summary ready"),
                "done_empty" => format!("{title} · No speech detected"),
                "failed" => match failed_stage {
                    Some(st) if !st.is_empty() => format!("{title} · Failed ({st})"),
                    _ => format!("{title} · Failed"),
                },
                "processing" | "running" => format!("{title} · Processing…"),
                "cancelled" => format!("{title} · Cancelled"),
                "not_found" => format!("{title} · Removed on server"),
                _ => format!("{title} · Queued"),
            },
            Self::ZhCn => match job_status {
                "done" => format!("{title} · 纪要已就绪"),
                "done_empty" => format!("{title} · 未检测到人声"),
                "failed" => match failed_stage {
                    Some(st) if !st.is_empty() => format!("{title} · 处理失败（{st}）"),
                    _ => format!("{title} · 处理失败"),
                },
                "processing" | "running" => format!("{title} · 处理中…"),
                "cancelled" => format!("{title} · 已取消"),
                "not_found" => format!("{title} · 服务端已删除"),
                _ => format!("{title} · 排队中"),
            },
        }
    }

    pub fn fmt_outbox_flush_error(self, err_kind: &str) -> String {
        match self {
            Self::En => format!("Upload check failed ({err_kind}); recordings kept locally"),
            Self::ZhCn => format!("检查上传队列失败（{err_kind}），录音已保留在本地"),
        }
    }

    pub fn fmt_outbox_flush_permanent_failure(
        self,
        uploaded: usize,
        permanent_failed: usize,
        retryable_failed: usize,
    ) -> String {
        match self {
            Self::En => match (uploaded > 0, retryable_failed > 0) {
                (false, false) => {
                    if permanent_failed == 1 {
                        "Upload failed (1 recording permanently rejected — open data folder to inspect)"
                            .to_owned()
                    } else {
                        format!(
                            "Upload failed ({permanent_failed} recordings permanently rejected — open data folder to inspect)"
                        )
                    }
                }
                (true, false) => format!(
                    "Uploaded {uploaded}; {permanent_failed} failed permanently — open data folder to inspect"
                ),
                (false, true) => format!(
                    "{permanent_failed} failed permanently; {retryable_failed} queued for background retry"
                ),
                (true, true) => format!(
                    "Uploaded {uploaded}; {permanent_failed} failed permanently, {retryable_failed} queued for background retry"
                ),
            },
            Self::ZhCn => match (uploaded > 0, retryable_failed > 0) {
                (false, false) => {
                    format!("上传失败（{permanent_failed} 条永久失败，请打开数据目录查看原因）")
                }
                (true, false) => {
                    format!("已上传 {uploaded} 条，{permanent_failed} 条上传失败（请打开数据目录查看原因）")
                }
                (false, true) => {
                    format!("{permanent_failed} 条上传失败，{retryable_failed} 条已排入后台重试")
                }
                (true, true) => format!(
                    "已上传 {uploaded} 条，{permanent_failed} 条上传失败，{retryable_failed} 条已排入后台重试"
                ),
            },
        }
    }

    pub fn fmt_outbox_flush_auth_failed(self, uploaded: usize, retryable_failed: usize) -> String {
        match self {
            Self::En => {
                if uploaded > 0 {
                    format!(
                        "Uploaded {uploaded}; {retryable_failed} paused due to server auth error (check token)"
                    )
                } else {
                    "Server authentication failed (check token); recordings kept locally for retry"
                        .to_owned()
                }
            }
            Self::ZhCn => {
                if uploaded > 0 {
                    format!(
                        "已上传 {uploaded} 条，{retryable_failed} 条因服务端鉴权失败暂停（请检查 Token）"
                    )
                } else {
                    "服务端鉴权失败（请检查 Token），录音已保留在本地，修正后将重试".to_owned()
                }
            }
        }
    }

    pub fn fmt_outbox_flush_offline_retry(
        self,
        uploaded: usize,
        retryable_failed: usize,
    ) -> String {
        match self {
            Self::En => {
                if uploaded > 0 {
                    format!(
                        "Uploaded {uploaded}; {retryable_failed} queued for background retry (server unreachable)"
                    )
                } else if retryable_failed == 1 {
                    "Server temporarily unreachable; 1 recording queued for background retry"
                        .to_owned()
                } else {
                    format!(
                        "Server temporarily unreachable; {retryable_failed} recordings queued for background retry"
                    )
                }
            }
            Self::ZhCn => {
                if uploaded > 0 {
                    format!(
                        "已上传 {uploaded} 条，{retryable_failed} 条因服务端暂不可达已排入后台重试"
                    )
                } else {
                    format!("服务端暂不可达，{retryable_failed} 条录音已排入后台重试")
                }
            }
        }
    }

    pub fn fmt_outbox_flush_complete(self, uploaded: usize) -> String {
        match self {
            Self::En => match uploaded {
                0 => "Upload complete — queue is empty".to_owned(),
                1 => "Upload complete (1 recording uploaded)".to_owned(),
                n => format!("Upload complete ({n} recordings uploaded)"),
            },
            Self::ZhCn => match uploaded {
                0 => "上传完成，队列已清空".to_owned(),
                n => format!("上传完成（已上传 {n} 条录音）"),
            },
        }
    }

    pub fn fmt_outbox_flush_remaining_failed(
        self,
        uploaded: usize,
        remaining_pending: usize,
        remaining_failed: usize,
    ) -> String {
        match self {
            Self::En => {
                let failed_phrase = if remaining_failed == 1 {
                    "1 recording still failed".to_owned()
                } else {
                    format!("{remaining_failed} recordings still failed")
                };
                match (uploaded > 0, remaining_pending > 0) {
                    (true, false) => format!(
                        "Uploaded {uploaded}; {failed_phrase} — open data folder to inspect"
                    ),
                    (false, false) => format!(
                        "No pending uploads; {failed_phrase} — open data folder to inspect"
                    ),
                    (true, true) => format!(
                        "Uploaded {uploaded}; {remaining_pending} waiting, {failed_phrase} — open data folder to inspect"
                    ),
                    (false, true) => format!(
                        "{remaining_pending} waiting; {failed_phrase} — open data folder to inspect"
                    ),
                }
            }
            Self::ZhCn => match (uploaded > 0, remaining_pending > 0) {
                (true, false) => format!(
                    "已上传 {uploaded} 条，仍有 {remaining_failed} 条永久失败（请打开数据目录查看原因）"
                ),
                (false, false) => format!(
                    "暂无待传录音，仍有 {remaining_failed} 条永久失败（请打开数据目录查看原因）"
                ),
                (true, true) => format!(
                    "已上传 {uploaded} 条，{remaining_pending} 条等待上传，仍有 {remaining_failed} 条永久失败（请打开数据目录查看原因）"
                ),
                (false, true) => format!(
                    "{remaining_pending} 条等待上传，仍有 {remaining_failed} 条永久失败（请打开数据目录查看原因）"
                ),
            },
        }
    }

    pub fn fmt_outbox_flush_remaining_waiting(
        self,
        uploaded: usize,
        remaining_pending: usize,
    ) -> String {
        match self {
            Self::En => {
                if uploaded > 0 {
                    format!("Uploaded {uploaded}; {remaining_pending} still waiting in queue")
                } else if remaining_pending == 1 {
                    "1 recording still waiting; queued for background retry".to_owned()
                } else {
                    format!("{remaining_pending} recordings still waiting; queued for background retry")
                }
            }
            Self::ZhCn => {
                if uploaded > 0 {
                    format!("已上传 {uploaded} 条，仍有 {remaining_pending} 条等待上传")
                } else {
                    format!("仍有 {remaining_pending} 条等待上传，已排入后台重试")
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
            Self::En => format!("Playing Sound ({count})"),
            Self::ZhCn => format!("正在发声 ({count})"),
        }
    }

    pub fn fmt_installed_apps_tab(self, count: usize) -> String {
        match self {
            Self::En => format!("Installed Apps ({count})"),
            Self::ZhCn => format!("已安装应用 ({count})"),
        }
    }

    pub fn fmt_installed_apps_cap_hint(self, cap: usize, total: usize, filtered: bool) -> String {
        match (self, filtered) {
            (Self::En, false) => format!(
                "Showing first {cap} of {total} installed apps — type in Search above to filter."
            ),
            (Self::En, true) => format!(
                "Showing first {cap} of {total} matching apps — refine Search above to narrow down."
            ),
            (Self::ZhCn, false) => {
                format!("当前显示前 {cap} / {total} 个已安装应用 — 可在上方搜索框筛选。")
            }
            (Self::ZhCn, true) => {
                format!("当前显示前 {cap} / {total} 个匹配应用 — 可输入更精确的关键词缩小范围。")
            }
        }
    }

    pub fn fmt_builtin_meeting_switch(self, active: usize, total: usize) -> String {
        match self {
            Self::En => format!("Use the built-in list ({active}/{total} on)"),
            Self::ZhCn => format!("使用内置会议应用列表（已启用 {active}/{total}）"),
        }
    }

    pub fn fmt_inspect_builtin_meeting(self, arrow: &str, active: usize, total: usize) -> String {
        match self {
            Self::En => format!("{arrow} Built-in list ({active}/{total})"),
            Self::ZhCn => format!("{arrow} 查看内置列表（{active}/{total}）"),
        }
    }

    pub fn fmt_builtin_blacklist_switch(self, active: usize, total: usize) -> String {
        match self {
            Self::En => format!("Exclude common music & video apps ({active}/{total} on)"),
            Self::ZhCn => format!("排除常见音乐、视频应用（已启用 {active}/{total}）"),
        }
    }

    pub fn fmt_inspect_builtin_blacklist(self, arrow: &str, active: usize, total: usize) -> String {
        match self {
            Self::En => format!("{arrow} Built-in list ({active}/{total})"),
            Self::ZhCn => format!("{arrow} 查看内置列表（{active}/{total}）"),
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
            Self::En => {
                let sign = match signing_status {
                    "signed" => "signed",
                    "adhoc-signed" => "locally signed",
                    "unsigned" => "unsigned",
                    other => other,
                };
                format!(
                    "{bundle_id} ({sign}, permission descriptions {})",
                    if usage_present { "present" } else { "missing" }
                )
            }
            Self::ZhCn => {
                let sign_zh = match signing_status {
                    "signed" => "已签名",
                    "adhoc-signed" => "本地签名",
                    "unsigned" => "未签名",
                    "unknown" => "未知",
                    other => other,
                };
                format!(
                    "{bundle_id}（{sign_zh}，权限说明{}）",
                    if usage_present { "齐全" } else { "缺失" }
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
            Self::En => format!("no data {stall:.1}s · silent {zero:.1}s · debounce {debounce:.1}s"),
            Self::ZhCn => format!("无数据 {stall:.1} 秒 · 全静音 {zero:.1} 秒 · 防抖 {debounce:.1} 秒"),
        }
    }

    pub fn fmt_recorder_state(self, state: &str) -> String {
        let label = match (self, state) {
            (Self::En, "idle") => "Idle",
            (Self::En, "standby_preroll") => "Standing by",
            (Self::En, "recording") => "Recording",
            (Self::En, "recovering_tap") => "Reconnecting audio",
            (Self::En, "sealing") => "Finishing",
            (Self::ZhCn, "idle") => "空闲",
            (Self::ZhCn, "standby_preroll") => "待命",
            (Self::ZhCn, "recording") => "录音中",
            (Self::ZhCn, "recovering_tap") => "正在恢复采集",
            (Self::ZhCn, "sealing") => "整理中",
            (_, other) => other,
        };
        label.to_owned()
    }

    pub fn fmt_macos_mic_status(self, status: &str) -> String {
        let label = match (self, status) {
            (Self::En, "Authorized") => "Allowed",
            (Self::En, "Denied") => "Denied",
            (Self::En, "Restricted") => "Restricted by the system",
            (Self::En, "Not Determined") => "Not asked yet",
            (Self::En, "Unavailable") => "Unavailable",
            (Self::En, "Unknown") => "Unknown",
            (Self::ZhCn, "Authorized") => "已允许",
            (Self::ZhCn, "Denied") => "已拒绝",
            (Self::ZhCn, "Restricted") => "被系统限制",
            (Self::ZhCn, "Not Determined") => "尚未授权",
            (Self::ZhCn, "Unavailable") => "不可用",
            (Self::ZhCn, "Unknown") => "未知",
            (_, other) => other,
        };
        label.to_owned()
    }

    pub fn fmt_windows_loopback_mode(self, mode: Option<&str>) -> String {
        let label = match (self, mode) {
            (Self::En, None | Some("idle")) => "Idle",
            (Self::En, Some("process_loopback")) => "Per-app capture",
            (Self::En, Some("device_loopback")) => "Full-device capture",
            (Self::ZhCn, None | Some("idle")) => "空闲",
            (Self::ZhCn, Some("process_loopback")) => "按应用采集",
            (Self::ZhCn, Some("device_loopback")) => "整机采集",
            (_, Some(other)) => other,
        };
        label.to_owned()
    }

    pub fn fmt_save_failed(self, err: &str) -> String {
        match self {
            Self::En => format!("Save failed: {err}"),
            Self::ZhCn => format!("保存失败：{err}"),
        }
    }

    pub fn fmt_config_apply_warning(self, warning: &ConfigApplyWarning) -> String {
        let detail = self.localize_runtime_error(&warning.detail);
        match (self, warning.kind) {
            (Self::En, ConfigApplyWarningKind::StandbyPreRollStartFailed) => {
                format!("standby pre-roll could not start ({detail})")
            }
            (Self::En, ConfigApplyWarningKind::StandbyPreRollRestartFailed) => {
                format!("standby pre-roll could not restart ({detail})")
            }
            (Self::En, ConfigApplyWarningKind::UploaderReconfigureFailed) => {
                format!("background uploader could not reload ({detail})")
            }
            (Self::ZhCn, ConfigApplyWarningKind::StandbyPreRollStartFailed) => {
                format!("待命预录暂未启动（{detail}）")
            }
            (Self::ZhCn, ConfigApplyWarningKind::StandbyPreRollRestartFailed) => {
                format!("待命预录重启失败（{detail}）")
            }
            (Self::ZhCn, ConfigApplyWarningKind::UploaderReconfigureFailed) => {
                format!("后台上传器重载失败（{detail}）")
            }
        }
    }

    fn fmt_config_apply_warnings(self, warnings: &[ConfigApplyWarning]) -> String {
        let sep = match self {
            Self::En => "; ",
            Self::ZhCn => "；",
        };
        warnings
            .iter()
            .map(|w| self.fmt_config_apply_warning(w))
            .collect::<Vec<_>>()
            .join(sep)
    }

    pub fn fmt_save_committed_with_warnings(self, warnings: &[ConfigApplyWarning]) -> String {
        let joined = self.fmt_config_apply_warnings(warnings);
        match self {
            Self::En => format!("Settings saved, with a warning: {joined}"),
            Self::ZhCn => format!("设置已保存，但有运行期提示：{joined}"),
        }
    }

    pub fn fmt_save_committed_with_warnings_and_next(
        self,
        warnings: &[ConfigApplyWarning],
    ) -> String {
        let joined = self.fmt_config_apply_warnings(warnings);
        match self {
            Self::En => {
                format!("Settings saved with warning ({joined}); saving follow-up changes...")
            }
            Self::ZhCn => format!("设置已保存但有运行期提示（{joined}）；正在保存后续修改…"),
        }
    }

    pub fn fmt_prior_save_warned_and_followup_error(
        self,
        warnings: &[ConfigApplyWarning],
        err: &str,
    ) -> String {
        let joined = self.fmt_config_apply_warnings(warnings);
        match self {
            Self::En => format!("{err} (previous save committed with warning: {joined})"),
            Self::ZhCn => format!("{err}（上一次修改已保存，但有运行期提示：{joined}）"),
        }
    }

    pub fn fmt_save_receipt_reload_failed(
        self,
        err: &str,
        had_queued_save: bool,
        warnings: &[ConfigApplyWarning],
    ) -> String {
        let mut msg = match (self, had_queued_save) {
            (Self::En, true) => format!(
                "Previous changes saved, but reloading config.json failed ({err}); queued follow-up changes were not applied."
            ),
            (Self::En, false) => format!(
                "Settings saved, but reloading config.json failed ({err}). Reload settings before saving again."
            ),
            (Self::ZhCn, true) => format!(
                "上一次修改已保存，但重新读取 config.json 失败（{err}）；排队中的后续修改未提交。"
            ),
            (Self::ZhCn, false) => format!(
                "设置已保存，但重新读取 config.json 失败（{err}），请重新加载后再保存。"
            ),
        };
        if !warnings.is_empty() {
            let joined = self.fmt_config_apply_warnings(warnings);
            match self {
                Self::En => msg.push_str(&format!(" Warning: {joined}")),
                Self::ZhCn => msg.push_str(&format!(" 运行期提示：{joined}")),
            }
        }
        msg
    }

    pub fn fmt_auto_detect_committed_with_warnings(
        self,
        enabled: bool,
        warnings: &[ConfigApplyWarning],
    ) -> String {
        let joined = self.fmt_config_apply_warnings(warnings);
        match (self, enabled) {
            (Self::En, true) => format!("Automatic recording is on, with a warning: {joined}"),
            (Self::En, false) => format!("Automatic recording is off, with a warning: {joined}"),
            (Self::ZhCn, true) => format!("已开启自动录音，但有运行期提示：{joined}"),
            (Self::ZhCn, false) => format!("已关闭自动录音，但有运行期提示：{joined}"),
        }
    }

    pub fn fmt_start_failed(self, err: &str) -> String {
        let err = self.localize_runtime_error(err);
        match self {
            Self::En => format!("Couldn't start recording: {err}"),
            Self::ZhCn => format!("开始录音失败：{err}"),
        }
    }

    pub fn fmt_retry_capture_failed(self, err: &str) -> String {
        let err = self.localize_runtime_error(err);
        match self {
            Self::En => format!("Still can't start recording: {err}"),
            Self::ZhCn => format!("仍无法开始录音：{err}"),
        }
    }

    pub fn fmt_stop_failed(self, err: &str) -> String {
        let err = self.localize_runtime_error(err);
        match self {
            Self::En => format!("Couldn't stop recording: {err}"),
            Self::ZhCn => format!("停止录音失败：{err}"),
        }
    }

    pub fn fmt_toggle_auto_detect_failed(self, err: &str) -> String {
        let err = self.localize_runtime_error(err);
        match self {
            Self::En => format!("Couldn't change automatic recording: {err}"),
            Self::ZhCn => format!("切换自动录音失败：{err}"),
        }
    }

    pub fn fmt_open_web_console_failed(self, err: &str) -> String {
        match self {
            Self::En => format!("Couldn't open the Web Console: {err}"),
            Self::ZhCn => format!("打开 Web 管理台失败：{err}"),
        }
    }

    pub fn fmt_tcc_refresh_failed(self, err: &str) -> String {
        match self {
            Self::En => format!("Couldn't check permissions: {err}"),
            Self::ZhCn => format!("检查权限失败：{err}"),
        }
    }

    pub fn fmt_added_to_whitelist(self, app: &str) -> String {
        match self {
            Self::En => format!("Added “{app}” to meeting apps (click Save Settings to apply)"),
            Self::ZhCn => format!("已把「{app}」加入会议应用（点击「保存设置」生效）"),
        }
    }

    pub fn fmt_added_to_blacklist(self, app: &str) -> String {
        match self {
            Self::En => format!("Excluded the sound of “{app}” (click Save Settings to apply)"),
            Self::ZhCn => format!("已排除「{app}」的声音（点击「保存设置」生效）"),
        }
    }

    pub fn fmt_entry_exceeds_max_bytes(self, is_whitelist: bool, max_bytes: usize) -> String {
        match (self, is_whitelist) {
            (Self::En, true) => format!("Meeting app ID is too long (max {max_bytes} bytes)"),
            (Self::En, false) => format!("Excluded app ID is too long (max {max_bytes} bytes)"),
            (Self::ZhCn, true) => format!("会议应用标识太长（最多 {max_bytes} 字节）"),
            (Self::ZhCn, false) => format!("排除应用标识太长（最多 {max_bytes} 字节）"),
        }
    }

    pub fn fmt_cannot_save_load_error(self, err: &str) -> String {
        match self {
            Self::En => format!(
                "Can't save: the settings file could not be read ({err}). Fix it or click Reload first."
            ),
            Self::ZhCn => format!("无法保存：读取设置文件失败（{err}）。请先修复，或点「重新加载」。"),
        }
    }

    pub fn fmt_chunk_secs_range(self, max_secs: u32) -> String {
        match self {
            Self::En => format!("Must be {max_secs} seconds or less"),
            Self::ZhCn => format!("不能超过 {max_secs} 秒"),
        }
    }

    pub fn fmt_whitelist_hold_range(self, max_secs: u64) -> String {
        match self {
            Self::En => format!("Enter a whole number from 0 to {max_secs}"),
            Self::ZhCn => format!("请输入 0 到 {max_secs} 之间的整数"),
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
                    IdentifierSetKind::Blacklist => "Excluded app",
                    IdentifierSetKind::DisabledBuiltinBlacklist => "Turned-off built-in exclusion",
                    IdentifierSetKind::Whitelist => "Meeting app",
                    IdentifierSetKind::DisabledBuiltinMeetingApp => "Turned-off built-in meeting app",
                };
                format!("{label} ID is too long (max {max_bytes} bytes)")
            }
            Self::ZhCn => {
                let label = match kind {
                    IdentifierSetKind::Blacklist => "排除应用",
                    IdentifierSetKind::DisabledBuiltinBlacklist => "已关闭的内置排除项",
                    IdentifierSetKind::Whitelist => "会议应用",
                    IdentifierSetKind::DisabledBuiltinMeetingApp => "已关闭的内置会议应用",
                };
                format!("{label}标识太长（最多 {max_bytes} 字节）")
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
                let kind_label = if is_custom { "your" } else { "the built-in" };
                format!(
                    "“{norm}” is blocked by {kind_label} exclusion “{blocking_rule}”. Remove or turn off “{blocking_rule}” under Excluded Sounds first."
                )
            }
            Self::ZhCn => {
                let kind_label = if is_custom { "你添加的" } else { "内置的" };
                format!(
                    "「{norm}」被{kind_label}排除项「{blocking_rule}」挡住了。请先在「排除的声音」里移除或关闭「{blocking_rule}」。"
                )
            }
        }
    }

    pub fn fmt_picker_reenabled_builtin_meeting(self, key: &str) -> String {
        let name = self.builtin_meeting_display_name(key);
        match self {
            Self::En => format!("Turned the built-in meeting app “{name}” back on (click Save Settings to apply)"),
            Self::ZhCn => format!("已重新启用内置会议应用「{name}」（点击「保存设置」生效）"),
        }
    }

    pub fn fmt_picker_already_covered_builtin_meeting(self, norm: &str, key: &str) -> String {
        let name = self.builtin_meeting_display_name(key);
        match self {
            Self::En => format!("“{norm}” is already covered by the built-in meeting app “{name}”"),
            Self::ZhCn => format!("「{norm}」已包含在内置会议应用「{name}」里"),
        }
    }

    pub fn fmt_picker_already_covered_custom_whitelist(
        self,
        norm: &str,
        covering: &str,
    ) -> String {
        match self {
            Self::En => format!("“{norm}” is already covered by your meeting app “{covering}”"),
            Self::ZhCn => format!("「{norm}」已包含在你添加的会议应用「{covering}」里"),
        }
    }

    pub fn fmt_picker_already_in_custom_whitelist(self, norm: &str) -> String {
        match self {
            Self::En => format!("“{norm}” is already one of your meeting apps"),
            Self::ZhCn => format!("「{norm}」已经在会议应用里了"),
        }
    }

    pub fn fmt_picker_reenabled_builtin_exclusion(self, norm: &str) -> String {
        match self {
            Self::En => format!("Excluding the sound of “{norm}” again (click Save Settings to apply)"),
            Self::ZhCn => format!("已重新排除「{norm}」的声音（点击「保存设置」生效）"),
        }
    }

    pub fn fmt_picker_already_in_builtin_exclusion(self, norm: &str) -> String {
        match self {
            Self::En => format!("“{norm}” is already in the built-in exclusion list"),
            Self::ZhCn => format!("「{norm}」已在内置排除列表里"),
        }
    }

    pub fn fmt_picker_already_in_custom_blacklist(self, norm: &str) -> String {
        match self {
            Self::En => format!("“{norm}” is already excluded"),
            Self::ZhCn => format!("「{norm}」已经在排除名单里了"),
        }
    }

    pub fn fmt_conn_connected(self, latency_ms: u64) -> String {
        match self {
            Self::En => format!("Connected ({latency_ms}ms)"),
            Self::ZhCn => format!("已连接（{latency_ms}ms）"),
        }
    }

    pub fn fmt_conn_connected_with_capabilities(
        self,
        latency_ms: u64,
        caps: &ServerCapabilities,
    ) -> String {
        let ver = caps.version.trim();
        let ver_tag = if ver.starts_with('v') || ver.starts_with('V') {
            ver.to_owned()
        } else {
            format!("v{ver}")
        };
        let li_paused = caps.local_infer.as_ref().is_some_and(|li| li.paused);
        let asr_tag = match self {
            Self::En => {
                if li_paused {
                    "Local ASR paused"
                } else if caps.local_infer_active {
                    if caps.local_infer_online {
                        "Local ASR online"
                    } else {
                        "Local ASR offline"
                    }
                } else if caps.asr_configured {
                    "ASR ready"
                } else {
                    "ASR not configured"
                }
            }
            Self::ZhCn => {
                if li_paused {
                    "本地转写已暂停"
                } else if caps.local_infer_active {
                    if caps.local_infer_online {
                        "本地转写在线"
                    } else {
                        "本地转写离线"
                    }
                } else if caps.asr_configured {
                    "转写已就绪"
                } else {
                    "未配置转写"
                }
            }
        };
        let mut parts = vec![self.fmt_conn_connected(latency_ms), ver_tag, asr_tag.to_owned()];
        if caps.voiceprint_enabled {
            parts.push(match self {
                Self::En => "Voiceprint on".to_owned(),
                Self::ZhCn => "声纹已开启".to_owned(),
            });
        }
        parts.join(" · ")
    }

    pub fn fmt_conn_auth_failed(self, status: u16) -> String {
        match self {
            Self::En => format!("The server rejected the token ({status}). Check the access token."),
            Self::ZhCn => format!("服务端不接受这个 Token（{status}），请检查访问 Token"),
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
            Self::En => format!("This address isn't a heard server ({status}): {detail}"),
            Self::ZhCn => format!("这个地址不是 heard 服务端（{status}）：{detail}"),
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
            Self::En => format!("The address isn't valid: {detail}"),
            Self::ZhCn => format!("地址格式不对：{detail}"),
        }
    }

    /// Localized, user-facing name of a built-in meeting app family.
    pub fn builtin_meeting_display_name(self, key: &str) -> &'static str {
        let (en, zh) = match key {
            "tencent_meeting" => ("Tencent Meeting", "腾讯会议"),
            "feishu" => ("Feishu / Lark", "飞书"),
            "dingtalk" => ("DingTalk", "钉钉"),
            "wecom" => ("WeCom", "企业微信"),
            "wechat" => ("WeChat calls", "微信通话"),
            "zoom" => ("Zoom", "Zoom"),
            "teams" => ("Microsoft Teams", "Microsoft Teams"),
            "slack" => ("Slack", "Slack"),
            "facetime" => ("FaceTime", "FaceTime"),
            "discord" => ("Discord", "Discord"),
            "welink" => ("Huawei WeLink", "华为 WeLink"),
            "jd_me" => ("JD ME", "京 ME"),
            "browser" => ("Meetings in a web browser", "网页会议（浏览器）"),
            _ => ("", ""),
        };
        if en.is_empty() {
            return heard_recorder::detect::rules::builtin_meeting_app_spec(key)
                .map(|s| s.display_name)
                .unwrap_or("?");
        }
        match self {
            Self::En => en,
            Self::ZhCn => zh,
        }
    }

    pub fn fmt_meeting_apps_blocked(self, names: &str) -> String {
        match self {
            Self::En => format!(
                "⚠ These meeting apps are excluded: {names}. Meetings in them won't be recorded automatically, and their sound is removed."
            ),
            Self::ZhCn => format!(
                "⚠ 这些会议应用被排除了：{names}。用它们开会时不会自动录音，也录不到它们的声音。"
            ),
        }
    }

    pub fn fmt_excluded_meeting_app_warning(self, app: &str, meeting_name: &str) -> String {
        match self {
            Self::En => format!(
                "Excluded “{app}”. Note: it's the meeting app “{meeting_name}”, so meetings in it won't be recorded and its sound is removed (click Save Settings to apply)"
            ),
            Self::ZhCn => format!(
                "已排除「{app}」。注意：它是会议应用「{meeting_name}」，用它开会时不会自动录音，也录不到它的声音（点击「保存设置」生效）"
            ),
        }
    }

    pub fn fmt_field_errors_summary(self, count: usize) -> String {
        match self {
            Self::En => format!("{count} field(s) need fixing — see the boxes marked in red"),
            Self::ZhCn => format!("有 {count} 项填写有误，请看标红的输入框"),
        }
    }

    pub fn fmt_echo_tip_detail(
        self,
        title: &str,
        segments_removed: u32,
        bleed_ratio: f64,
    ) -> String {
        let pct = if bleed_ratio.is_finite() && bleed_ratio > 0.0 {
            Some((bleed_ratio.clamp(0.0, 1.0) * 100.0).round() as u32)
        } else {
            None
        };
        match (self, segments_removed > 0, pct) {
            (Self::En, true, Some(p)) => format!(
                "Recent meeting “{title}” · {segments_removed} echo segment(s) cleaned (~{p}% bleed)"
            ),
            (Self::En, true, None) => {
                format!("Recent meeting “{title}” · {segments_removed} echo segment(s) cleaned")
            }
            (Self::En, false, Some(p)) => {
                format!("Recent meeting “{title}” · ~{p}% speakerphone bleed")
            }
            (Self::En, false, None) => format!("Recent meeting “{title}”"),
            (Self::ZhCn, true, Some(p)) => format!(
                "最近会议「{title}」· 已自动清理 {segments_removed} 条回声片段（约 {p}% 串轨）"
            ),
            (Self::ZhCn, true, None) => {
                format!("最近会议「{title}」· 已自动清理 {segments_removed} 条回声片段")
            }
            (Self::ZhCn, false, Some(p)) => {
                format!("最近会议「{title}」· 约 {p}% 外放串轨")
            }
            (Self::ZhCn, false, None) => format!("最近会议「{title}」"),
        }
    }

    pub fn fmt_li_slot_summary(
        self,
        active: usize,
        queued: usize,
        max_queue: usize,
        saturated: bool,
    ) -> String {
        match (self, saturated) {
            (Self::En, true) => format!("{active} active · {queued} queued (full)"),
            (Self::En, false) => format!("{active} active · {queued}/{max_queue} queued"),
            (Self::ZhCn, true) => format!("{active} 运行 · {queued} 排队（满）"),
            (Self::ZhCn, false) => format!("{active} 运行 · {queued}/{max_queue} 排队"),
        }
    }

    pub fn fmt_li_cloud_asr_badge(self, asr_configured: bool, asr_backend: &str) -> String {
        let backend = asr_backend.trim();
        match self {
            Self::En => {
                if asr_configured && !backend.is_empty() {
                    format!("Current ASR: {backend} (Cloud)")
                } else {
                    "Current ASR: Not configured".to_owned()
                }
            }
            Self::ZhCn => {
                if asr_configured && !backend.is_empty() {
                    format!("当前 ASR：{backend}（云端）")
                } else {
                    "当前 ASR：未配置".to_owned()
                }
            }
        }
    }

    pub fn fmt_li_offline_error_title(self, url: Option<&str>) -> String {
        match (self, url.filter(|u| !u.trim().is_empty())) {
            (Self::En, Some(u)) => {
                let trimmed = u.trim_end_matches('/');
                format!("Last probe error ({trimmed}/healthz)")
            }
            (Self::En, None) => "Last probe error (/healthz)".to_owned(),
            (Self::ZhCn, Some(u)) => {
                let trimmed = u.trim_end_matches('/');
                format!("最近探活错误（{trimmed}/healthz）")
            }
            (Self::ZhCn, None) => "最近探活错误（/healthz）".to_owned(),
        }
    }

    pub fn fmt_li_checked_short(self, time_display: &str) -> String {
        match self {
            Self::En => format!("Checked {time_display}"),
            Self::ZhCn => format!("探活于 {time_display}"),
        }
    }

    pub fn fmt_li_native_diarizer(self) -> &'static str {
        match self {
            Self::En => "Native",
            Self::ZhCn => "原生分离",
        }
    }

    pub fn fmt_li_paused_title(
        self,
        pause_reason: Option<&str>,
        paused_short_time: Option<&str>,
    ) -> String {
        let reason = pause_reason.map(str::trim).filter(|s| !s.is_empty());
        let since = paused_short_time.map(str::trim).filter(|s| !s.is_empty());
        match (self, reason, since) {
            (Self::En, Some(r), Some(t)) => {
                format!("Local inference is paused ({r} · since {t})")
            }
            (Self::En, Some(r), None) => format!("Local inference is paused ({r})"),
            (Self::En, None, Some(t)) => format!("Local inference is paused (since {t})"),
            (Self::En, None, None) => "Local inference is paused".to_owned(),
            (Self::ZhCn, Some(r), Some(t)) => {
                format!("已暂停向本地节点派发转写任务（{r} · {t}）")
            }
            (Self::ZhCn, Some(r), None) => {
                format!("已暂停向本地节点派发转写任务（{r}）")
            }
            (Self::ZhCn, None, Some(t)) => {
                format!("已暂停向本地节点派发转写任务（暂停于 {t}）")
            }
            (Self::ZhCn, None, None) => "已暂停向本地节点派发转写任务".to_owned(),
        }
    }

    pub fn fmt_li_control_paused(self, aborted_jobs: Option<usize>) -> String {
        let aborted = aborted_jobs.unwrap_or(0);
        match (self, aborted > 0) {
            (Self::En, true) => format!(
                "Paused local inference (aborted {aborted} in-flight job(s); recordings stay queued on server)"
            ),
            (Self::En, false) => {
                "Paused local inference; new recordings stay safely queued on your server"
                    .to_owned()
            }
            (Self::ZhCn, true) => format!(
                "已暂停本地推理（已中止 {aborted} 个进行中任务，录音保留在服务端队列）"
            ),
            (Self::ZhCn, false) => "已暂停本地推理，新录音将在服务端安全排队".to_owned(),
        }
    }

    pub fn fmt_li_control_resumed(self, woken_jobs: Option<usize>) -> String {
        let woken = woken_jobs.unwrap_or(0);
        match (self, woken > 0) {
            (Self::En, true) => format!("Resumed local inference (woke {woken} queued job(s))"),
            (Self::En, false) => "Resumed local inference".to_owned(),
            (Self::ZhCn, true) => format!("已恢复本地推理（已唤醒 {woken} 个排队任务）"),
            (Self::ZhCn, false) => "已恢复本地推理".to_owned(),
        }
    }

    pub fn fmt_li_control_unloaded(self, unloaded: Option<bool>) -> String {
        match (self, unloaded) {
            (Self::En, Some(false)) => "Local inference models are already unloaded".to_owned(),
            (Self::En, _) => "Unloaded local inference models from memory".to_owned(),
            (Self::ZhCn, Some(false)) => "本地推理模型当前未常驻内存，无需释放".to_owned(),
            (Self::ZhCn, _) => "已释放本地推理模型内存".to_owned(),
        }
    }

    pub fn fmt_li_control_busy(self) -> &'static str {
        match self {
            Self::En => {
                "Node is busy running a job and can't unload right now (pause inference first to abort in-flight work)"
            }
            Self::ZhCn => {
                "节点正在执行转写任务，暂无法释放内存（如需立即释放请先点击「暂停推理」）"
            }
        }
    }

    pub fn fmt_li_control_unsupported(self, status: u16) -> String {
        match self {
            Self::En => format!(
                "Connected heard server is an older version (HTTP {status}) without remote local-infer controls. Upgrade apps/server to use Pause/Unload."
            ),
            Self::ZhCn => format!(
                "当前连接的 heard 服务端版本较旧（HTTP {status}），暂不支持远程暂停或释放本地推理节点；请升级 apps/server"
            ),
        }
    }

    pub fn fmt_li_control_failed(self, detail: &str) -> String {
        match self {
            Self::En => format!("Local-infer control request failed: {detail}"),
            Self::ZhCn => format!("操作本地推理节点失败：{detail}"),
        }
    }

    pub fn fmt_li_load_policy(
        self,
        preload: Option<bool>,
        models_loaded: bool,
        online: bool,
    ) -> String {
        match (self, online, models_loaded, preload) {
            (Self::En, false, _, Some(p)) => format!("Offline · preload: {p}"),
            (Self::En, false, _, None) => "Offline".to_owned(),
            (Self::En, true, true, Some(false)) => "Resident · lazy (preload: false)".to_owned(),
            (Self::En, true, false, Some(false)) => "Sleeping · lazy (preload: false)".to_owned(),
            (Self::En, true, true, Some(true)) => "Resident · eager (preload: true)".to_owned(),
            (Self::En, true, false, Some(true)) => "Unloaded · eager (preload: true)".to_owned(),
            (Self::En, true, true, None) => "Resident (models_loaded: true)".to_owned(),
            (Self::En, true, false, None) => "Sleeping (models_loaded: false)".to_owned(),
            (Self::ZhCn, false, _, Some(p)) => format!("当前离线 · preload: {p}"),
            (Self::ZhCn, false, _, None) => "当前离线".to_owned(),
            (Self::ZhCn, true, true, Some(false)) => {
                "已常驻显存 · 按需懒加载 (preload: false)".to_owned()
            }
            (Self::ZhCn, true, false, Some(false)) => {
                "休眠空载 · 按需懒加载 (preload: false)".to_owned()
            }
            (Self::ZhCn, true, true, Some(true)) => {
                "已常驻显存 · 启动预加载 (preload: true)".to_owned()
            }
            (Self::ZhCn, true, false, Some(true)) => {
                "未加载 · 启动预加载 (preload: true)".to_owned()
            }
            (Self::ZhCn, true, true, None) => "已常驻显存 (models_loaded: true)".to_owned(),
            (Self::ZhCn, true, false, None) => "休眠空载 (models_loaded: false)".to_owned(),
        }
    }

    pub fn fmt_li_idle_unload(self, secs: u64) -> String {
        match (self, secs) {
            (Self::En, 0) => "Disabled (0 s)".to_owned(),
            (Self::En, s) => format!("{s} s (auto-reclaim)"),
            (Self::ZhCn, 0) => "已禁用 (0 s)".to_owned(),
            (Self::ZhCn, s) => format!("{s} s（空闲自动回收）"),
        }
    }

    pub fn fmt_li_threads(self, backend: &str, threads: i32) -> String {
        if backend.trim().eq_ignore_ascii_case("mlx") && threads <= 0 {
            return match self {
                Self::En => "Metal (auto)".to_owned(),
                Self::ZhCn => "Metal 自动调度".to_owned(),
            };
        }
        match (self, threads) {
            (Self::En, 0) => "0 (auto)".to_owned(),
            (Self::En, n) => n.to_string(),
            (Self::ZhCn, 0) => "0（自动）".to_owned(),
            (Self::ZhCn, n) => n.to_string(),
        }
    }

    pub fn fmt_li_concurrency_cap(self, max_queue_size: usize) -> String {
        let cap = 1usize.saturating_add(max_queue_size);
        match self {
            Self::En => format!("1 active + {max_queue_size} queue (cap {cap})"),
            Self::ZhCn => format!("1 执行 + {max_queue_size} 排队（上限 {cap}）"),
        }
    }

    pub fn fmt_li_auto_download(self, enabled: bool) -> String {
        match (self, enabled) {
            (Self::En, true) => "Enabled (true)".to_owned(),
            (Self::En, false) => "Disabled (false)".to_owned(),
            (Self::ZhCn, true) => "开启 (true)".to_owned(),
            (Self::ZhCn, false) => "关闭 (false)".to_owned(),
        }
    }

    /// Translates known recorder runtime error messages into plain user-facing text; unknown
    /// errors are passed through unchanged so diagnostic detail is never lost.
    pub fn localize_runtime_error(self, err: &str) -> String {
        if heard_recorder::capture::mic::error_text_indicates_no_input_device(err) {
            return match self {
                Self::En => "no active microphone or default input device was found. Connect a microphone or choose a default input device in System Settings, then retry.".to_owned(),
                Self::ZhCn => "未检测到可用的麦克风或系统默认输入设备。请连接麦克风，或在系统设置中选择默认输入设备后重试。".to_owned(),
            };
        }
        let known: &[(&str, &str, &str)] = &[
            (
                "timed out waiting for recorder runtime start",
                "the recorder didn't respond within 10 seconds. If macOS just asked for permission, finish that first and watch the menu bar status.",
                "录音器 10 秒内没有响应。如果刚弹出了系统授权窗口，请先完成授权，再看菜单栏状态。",
            ),
            (
                "timed out waiting for recorder runtime",
                "the recorder didn't respond in time. Please try again.",
                "录音器没有及时响应，请稍后再试。",
            ),
            (
                "background uploader worker is unavailable",
                "the background uploader stopped or couldn't reload. Try saving Server settings again or restarting Heard.",
                "后台上传器已停止或重载失败，请重新保存服务端设置或重启 Heard。",
            ),
            (
                "server_url is not configured",
                "no server address yet. Fill it in under Settings → Server.",
                "还没有填写服务端地址，请在「设置 → 连接服务端」里填写。",
            ),
            (
                "macOS recording permission is not ready yet",
                "macOS microphone permission is not granted yet. Allow microphone access in System Settings, then retry.",
                "尚未授予 macOS 麦克风权限。请到系统设置中允许麦克风权限后再重试。",
            ),
            (
                "recorder runtime stopped",
                "the recorder has stopped. Please restart Heard.",
                "录音器已停止，请重新打开 Heard。",
            ),
        ];
        for (needle, en, zh) in known {
            if err.contains(needle) {
                return match self {
                    Self::En => (*en).to_owned(),
                    Self::ZhCn => (*zh).to_owned(),
                };
            }
        }
        err.to_owned()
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

    #[test]
    fn localize_runtime_error_translates_macos_permission_not_ready() {
        let raw = "macOS recording permission is not ready yet; grant microphone access in System Settings and retry";
        let zh = Locale::ZhCn.localize_runtime_error(raw);
        assert!(
            zh.contains("麦克风权限") && zh.contains("系统设置"),
            "expected zh-CN localization, got: {zh}"
        );
        let en = Locale::En.localize_runtime_error(raw);
        assert!(
            en.contains("microphone permission") && en.contains("System Settings"),
            "expected en localization, got: {en}"
        );
    }

    #[test]
    fn fmt_latest_upload_summary_maps_processing_and_running_statuses() {
        assert_eq!(
            Locale::En.fmt_latest_upload_summary("Weekly", "processing", None),
            "Weekly · Processing…"
        );
        assert_eq!(
            Locale::En.fmt_latest_upload_summary("Weekly", "running", None),
            "Weekly · Processing…"
        );
        assert_eq!(
            Locale::ZhCn.fmt_latest_upload_summary("周会", "processing", None),
            "周会 · 处理中…"
        );
        assert_eq!(
            Locale::ZhCn.fmt_latest_upload_summary("周会", "running", None),
            "周会 · 处理中…"
        );
        assert_eq!(
            Locale::En.fmt_latest_upload_summary("Weekly", "not_found", None),
            "Weekly · Removed on server"
        );
        assert_eq!(
            Locale::ZhCn.fmt_latest_upload_summary("周会", "done_empty", None),
            "周会 · 未检测到人声"
        );
    }
}
