#![cfg_attr(target_os = "windows", windows_subsystem = "windows")]

use heard_desktop::i18n::{DesktopPrefs, LanguagePreference, Locale};
use heard_desktop::model::{
    AppRuleMembership, ConnectionTestState, ConnectionTestTone, DEFAULT_END_GRACE_PLACEHOLDER,
    DEFAULT_PREROLL_PLACEHOLDER, DEFAULT_WHITELIST_HOLD_PLACEHOLDER, EchoTipEvent,
    EchoTipNotifierState, LocalInferCardPresentation, LocalInferPanelState, LocalInferPillTone,
    LocalInferSlotCell, LocalInferStageState, OnboardingChecklistState, OutboxFlushTone,
    OutboxFlushTransition, OutboxFlushUiState, ProbeContext, QuickStartDraft, SaveDoneOutcome,
    SaveRequest, SettingsDraft, SettingsFormState, StatusTone, SummaryReadyNotifierState,
    TokenEditAction, TrayPresentation, active_audio_app_rule_membership, app_rule_membership,
    auto_detect_card_presentation, blocked_meeting_app_names, count_matching_installed_apps,
    draft_uses_discovered_loopback_token, effective_server_url_for_ui, exclusion_added_feedback,
    filter_active_audio_apps, filter_builtin_blacklist_entries, filter_builtin_meeting_apps,
    filter_installed_apps, format_active_audio_row_title, format_bytes_human,
    latest_ready_summary_for_status, localized_alert_display_for_status,
    merge_config_apply_warnings, missing_mic_settings_pane, onboarding_auto_step_desc,
    primary_alert, resolve_clear_explicitly_probe_token, should_open_settings_on_launch,
    truncate_display_text, validated_web_console_url_for_settings,
    validated_web_console_url_for_status,
};
use heard_desktop::platform::{
    InstalledApp, SystemSettingsPane, detect_system_locale, discover_installed_apps,
    open_directory, open_http_url, open_session_detail_url, open_system_settings,
    request_microphone_access, show_native_notice_dialog,
};
use heard_desktop::tray::{TrayActions, mount_tray};
use heard_recorder::cli::{
    ControlRequest, DEFAULT_SERVER_URL, RecorderConfig, SettingsSaveDelta,
    is_already_running_error, try_send_control_request,
};
use heard_recorder::current_rss_mb;
use heard_recorder::meta::default_data_dir;
use heard_recorder::runtime::{
    ActiveAudioAppSnapshot, CaptureAvailability, ConfigApplyWarning, ConfigApplyWarningKind,
    PlatformAlert, PlatformAlertKind, RecorderRuntime, RecorderRuntimeHandle, RetryCaptureOutcome,
    RuntimeStartupArgs, RuntimeStatusSnapshot, SessionMetadataUpdateTarget,
    install_termination_handler,
};
use heard_recorder::uploader::{
    ServerConnectionReport, ServerOpsReport, fetch_server_ops_status, probe_server_connection,
};
use nsh_base::{button, switch, theme};
use nsh_core::color::{rgb, rgba};
use nsh_core::desktop::{WindowAttributes, WindowFrame, WindowMode, WindowPlacement, WindowState};
use nsh_core::element::desktop::{
    Window, WindowRef, current_window, on_quit_request, on_reopen, quit as nsh_quit, set_tray,
    window as app_window,
};
use nsh_core::element::{AdaptiveColor, Input, on_host_event, show_notification};
use nsh_core::geometry::{Bounds, Point, Points, Size, px, size};
use nsh_core::notifications::Notification;
use nsh_core::prelude::*;
use nsh_engine::{HostChannel, JsonValue};
use std::cell::RefCell;
use std::env;
use std::fs;
use std::path::PathBuf;
use std::rc::Rc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, OnceLock};
use std::thread;

#[cfg(all(unix, debug_assertions, feature = "test-harness"))]
use heard_desktop::harness::{HarnessGuard, HarnessTelemetry, spawn_harness_socket};
#[cfg(target_os = "macos")]
use nsh_platform_macos as platform;
#[cfg(target_os = "windows")]
use nsh_platform_windows as platform;

const APP_ID: &str = "app.heard.desktop";
const APP_TITLE: &str = "Heard";

/// Embedded strictly in debug builds so release packaging scripts reject prebuilt debug binaries.
#[cfg(debug_assertions)]
#[used]
static HEARD_BUILD_PROFILE_MARKER: [u8; 41] = *b"HEARD_DESKTOP_DEBUG_BUILD_DO_NOT_PACKAGE\0";

struct AppGlobals {
    data_dir: PathBuf,
    runtime: RecorderRuntimeHandle,
    host: HostChannel,
    open_settings_on_launch: bool,
    settings_open: AtomicBool,
    shutting_down: AtomicBool,
    #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
    telemetry: Arc<HarnessTelemetry>,
}

static GLOBALS: OnceLock<Arc<AppGlobals>> = OnceLock::new();

fn globals() -> &'static Arc<AppGlobals> {
    GLOBALS.get().expect("AppGlobals initialized")
}

fn trigger_clean_quit(g: &Arc<AppGlobals>) {
    if g.shutting_down.swap(true, Ordering::AcqRel) {
        return;
    }
    g.settings_open.store(false, Ordering::Release);
    let runtime = g.runtime.clone();
    let host = g.host.clone();
    let _ = thread::Builder::new()
        .name("heard-desktop-shutdown".to_owned())
        .spawn(move || {
            runtime.shutdown_and_join();
            let _ = host.send("desktop_cmd", JsonValue::String("final_quit".to_owned()));
        });
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum FeedbackSource {
    Other,
    ConnTest,
    OutboxFlush,
    Validation,
    StartRecording,
    MissingMic,
    StopRecording,
    EchoTip,
}

impl FeedbackSource {
    fn as_str(self) -> &'static str {
        match self {
            Self::Other => "other",
            Self::ConnTest => "conn_test",
            Self::OutboxFlush => "outbox_flush",
            Self::Validation => "validation",
            Self::StartRecording => "start_recording",
            Self::MissingMic => "missing_mic",
            Self::StopRecording => "stop_recording",
            Self::EchoTip => "echo_tip",
        }
    }

    fn from_str(raw: &str) -> Self {
        match raw {
            "conn_test" => Self::ConnTest,
            "outbox_flush" => Self::OutboxFlush,
            "validation" => Self::Validation,
            "start_recording" => Self::StartRecording,
            "missing_mic" => Self::MissingMic,
            "stop_recording" => Self::StopRecording,
            "echo_tip" => Self::EchoTip,
            _ => Self::Other,
        }
    }
}

fn feedback_tone_for_outbox_flush(tone: OutboxFlushTone) -> FeedbackTone {
    match tone {
        OutboxFlushTone::Normal => FeedbackTone::Normal,
        OutboxFlushTone::Warning => FeedbackTone::Warning,
        OutboxFlushTone::Error => FeedbackTone::Error,
    }
}

fn emit_outbox_flush_accepted(host: &HostChannel, ui_request_id: u64, trigger_seq: u64) {
    let payload = serde_json::json!({
        "ui_request_id": ui_request_id,
        "ok": true,
        "trigger_seq": trigger_seq,
    });
    if let Ok(json_val) = serde_json::from_value::<JsonValue>(payload) {
        let _ = host.send("outbox_flush_result", json_val);
    }
}

fn emit_outbox_flush_failed(host: &HostChannel, ui_request_id: u64, error: String) {
    let payload = serde_json::json!({
        "ui_request_id": ui_request_id,
        "ok": false,
        "error": error,
    });
    if let Ok(json_val) = serde_json::from_value::<JsonValue>(payload) {
        let _ = host.send("outbox_flush_result", json_val);
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum FeedbackTone {
    Normal,
    Warning,
    Error,
}

impl FeedbackTone {
    fn as_str(self) -> &'static str {
        match self {
            Self::Normal => "normal",
            Self::Warning => "warning",
            Self::Error => "error",
        }
    }

    fn from_json(json_val: &serde_json::Value) -> Self {
        match json_val.get("tone").and_then(|v| v.as_str()) {
            Some("error") => Self::Error,
            Some("warning") => Self::Warning,
            Some("normal") => Self::Normal,
            _ => {
                if json_val
                    .get("is_error")
                    .and_then(|v| v.as_bool())
                    .unwrap_or(false)
                {
                    Self::Error
                } else {
                    Self::Normal
                }
            }
        }
    }
}

fn emit_feedback(
    host: &HostChannel,
    is_error: bool,
    from_tray: bool,
    message: impl Into<String>,
) {
    emit_feedback_with_source(host, is_error, from_tray, FeedbackSource::Other, message);
}

fn emit_feedback_with_source(
    host: &HostChannel,
    is_error: bool,
    from_tray: bool,
    source: FeedbackSource,
    message: impl Into<String>,
) {
    let tone = if is_error {
        FeedbackTone::Error
    } else {
        FeedbackTone::Normal
    };
    emit_feedback_with_tone(host, tone, from_tray, source, message);
}

fn emit_feedback_with_tone(
    host: &HostChannel,
    tone: FeedbackTone,
    from_tray: bool,
    source: FeedbackSource,
    message: impl Into<String>,
) {
    let payload = serde_json::json!({
        "is_error": tone == FeedbackTone::Error,
        "tone": tone.as_str(),
        "from_tray": from_tray,
        "source": source.as_str(),
        "message": message.into(),
    });
    if let Ok(json_val) = serde_json::from_value::<JsonValue>(payload) {
        let _ = host.send("ui_feedback", json_val);
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum TrayFeedbackEffect {
    None,
    Clear,
    Notify {
        id: &'static str,
        is_warning: bool,
    },
}

fn tray_feedback_effect(tone: FeedbackTone, from_tray: bool) -> TrayFeedbackEffect {
    if !from_tray {
        return TrayFeedbackEffect::None;
    }
    match tone {
        FeedbackTone::Normal => TrayFeedbackEffect::Clear,
        FeedbackTone::Warning => TrayFeedbackEffect::Notify {
            id: "heard-tray-warning",
            is_warning: true,
        },
        FeedbackTone::Error => TrayFeedbackEffect::Notify {
            id: "heard-tray-error",
            is_warning: false,
        },
    }
}

fn should_update_bottom_bar_for_outbox_flush(
    owns_bottom_bar: bool,
    current_source: FeedbackSource,
) -> bool {
    owns_bottom_bar && current_source == FeedbackSource::OutboxFlush
}

fn should_surface_echo_tip_in_bottom_bar(
    current_tone: FeedbackTone,
    current_source: FeedbackSource,
    outbox_flush_active: bool,
    conn_test_active: bool,
    revert_confirm_active: bool,
) -> bool {
    if current_tone == FeedbackTone::Error || revert_confirm_active {
        return false;
    }
    if current_source == FeedbackSource::OutboxFlush && outbox_flush_active {
        return false;
    }
    if current_source == FeedbackSource::ConnTest && conn_test_active {
        return false;
    }
    if current_tone == FeedbackTone::Warning && current_source != FeedbackSource::EchoTip {
        return false;
    }
    true
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum OutboxTrayErrorAction {
    None,
    Clear,
    RefreshWithoutNotify,
    Notify {
        id: &'static str,
        is_warning: bool,
    },
}

fn outbox_flush_finish_tray_action(
    tone: FeedbackTone,
    from_tray: bool,
    outbox_failed: usize,
    current_tray_error_source: FeedbackSource,
) -> OutboxTrayErrorAction {
    if tone == FeedbackTone::Normal {
        if outbox_failed == 0 && current_tray_error_source == FeedbackSource::OutboxFlush {
            OutboxTrayErrorAction::Clear
        } else {
            OutboxTrayErrorAction::None
        }
    } else {
        match tray_feedback_effect(tone, from_tray) {
            TrayFeedbackEffect::None => {
                if current_tray_error_source == FeedbackSource::OutboxFlush {
                    OutboxTrayErrorAction::RefreshWithoutNotify
                } else {
                    OutboxTrayErrorAction::None
                }
            }
            TrayFeedbackEffect::Clear => {
                if outbox_failed == 0 && current_tray_error_source == FeedbackSource::OutboxFlush {
                    OutboxTrayErrorAction::Clear
                } else {
                    OutboxTrayErrorAction::None
                }
            }
            TrayFeedbackEffect::Notify { id, is_warning } => {
                OutboxTrayErrorAction::Notify { id, is_warning }
            }
        }
    }
}

fn start_error_feedback_source(err_raw: &str) -> FeedbackSource {
    if heard_recorder::capture::mic::error_text_indicates_no_input_device(err_raw) {
        FeedbackSource::MissingMic
    } else {
        FeedbackSource::StartRecording
    }
}

fn stop_error_feedback_source(err_raw: &str) -> FeedbackSource {
    if err_raw.contains("failed to seal recording") {
        FeedbackSource::Other
    } else {
        FeedbackSource::StopRecording
    }
}

fn feedback_superseded_by_status(
    source: FeedbackSource,
    next_state: &str,
    mic_unavailable: bool,
) -> bool {
    match source {
        FeedbackSource::StartRecording => {
            matches!(next_state, "recording" | "recovering_tap")
        }
        FeedbackSource::MissingMic => {
            !mic_unavailable
                && matches!(
                    next_state,
                    "idle" | "standby_preroll" | "recording" | "recovering_tap"
                )
        }
        FeedbackSource::StopRecording => {
            matches!(next_state, "idle" | "standby_preroll")
        }
        FeedbackSource::Other
        | FeedbackSource::ConnTest
        | FeedbackSource::OutboxFlush
        | FeedbackSource::Validation
        | FeedbackSource::EchoTip => false,
    }
}

fn warnings_feedback_source(warnings: &[ConfigApplyWarning]) -> FeedbackSource {
    if !warnings.is_empty()
        && warnings.iter().all(|w| {
            matches!(
                w.kind,
                ConfigApplyWarningKind::StandbyPreRollStartFailed
                    | ConfigApplyWarningKind::StandbyPreRollRestartFailed
            ) && heard_recorder::capture::mic::error_text_indicates_no_input_device(&w.detail)
        })
    {
        FeedbackSource::MissingMic
    } else {
        FeedbackSource::Other
    }
}

fn feedback_should_clear_on_status_change(
    tone: FeedbackTone,
    source: FeedbackSource,
    next_state: &str,
    mic_unavailable: bool,
) -> bool {
    let clearable_tone = tone == FeedbackTone::Error
        || (tone == FeedbackTone::Warning && source == FeedbackSource::MissingMic);
    clearable_tone && feedback_superseded_by_status(source, next_state, mic_unavailable)
}

fn retry_capture_success_feedback(outcome: RetryCaptureOutcome, locale: Locale) -> &'static str {
    match outcome {
        RetryCaptureOutcome::CaptureReady => locale.t().feedback_mic_ready,
        RetryCaptureOutcome::InputDeviceDetected => locale.t().feedback_mic_detected,
    }
}

#[derive(Debug, Default)]
struct PlatformAlertNotifierState {
    last_notified_alert: Option<(PlatformAlertKind, bool)>,
    /// Suppresses repeat desktop notifications for `MicrophoneUnavailable` during the same
    /// disconnect episode (including after the user dismisses the banner and background
    /// rebuild retries fire again). Reset only when `capture_availability` returns to `Ready`.
    mic_episode_notified: bool,
}

impl PlatformAlertNotifierState {
    fn observe(&mut self, status: &RuntimeStatusSnapshot) -> Option<PlatformAlert> {
        if status.capture_availability == CaptureAvailability::Ready {
            self.mic_episode_notified = false;
        }
        let current = primary_alert(&status.alerts).cloned();
        let is_recording = matches!(status.state.as_str(), "recording" | "recovering_tap");
        match current {
            Some(alert) => {
                if alert.kind == PlatformAlertKind::MicrophoneUnavailable {
                    if self.mic_episode_notified {
                        self.last_notified_alert = Some((alert.kind, is_recording));
                        return None;
                    }
                    self.mic_episode_notified = true;
                    self.last_notified_alert = Some((alert.kind.clone(), is_recording));
                    return Some(alert);
                }
                let key = (alert.kind.clone(), is_recording);
                if self.last_notified_alert.as_ref() != Some(&key) {
                    self.last_notified_alert = Some(key);
                    Some(alert)
                } else {
                    None
                }
            }
            None => {
                self.last_notified_alert = None;
                None
            }
        }
    }

    fn mark_dismissed(&mut self, status: &RuntimeStatusSnapshot) {
        if status.capture_availability == CaptureAvailability::NoInputDevice {
            self.mic_episode_notified = true;
        }
    }
}

#[cfg(test)]
fn feedback_superseded_by_state(source: FeedbackSource, next_state: &str) -> bool {
    feedback_superseded_by_status(source, next_state, false)
}

fn emit_save_done(host: &HostChannel, save_seq: u64, warnings: &[ConfigApplyWarning]) {
    let payload = serde_json::json!({
        "save_seq": save_seq,
        "warnings": warnings,
    });
    if let Ok(json_val) = serde_json::from_value::<JsonValue>(payload) {
        let _ = host.send("save_done", json_val);
    }
}

fn emit_save_failed(host: &HostChannel, save_seq: u64, error: String) {
    let payload = serde_json::json!({
        "save_seq": save_seq,
        "error": error,
    });
    if let Ok(json_val) = serde_json::from_value::<JsonValue>(payload) {
        let _ = host.send("save_failed", json_val);
    }
}

fn spawn_settings_save(
    runtime: RecorderRuntimeHandle,
    host: HostChannel,
    save_seq: u64,
    delta: SettingsSaveDelta,
    locale: Locale,
) {
    let _ = thread::spawn(move || match runtime.apply_settings_delta(delta) {
        Ok(outcome) => {
            emit_save_done(&host, save_seq, &outcome.warnings);
        }
        Err(err) => {
            emit_save_failed(
                &host,
                save_seq,
                locale.fmt_save_failed(&locale.localize_runtime_error(&format!("{err:#}"))),
            );
        }
    });
}

fn spawn_set_auto_detect(
    runtime: RecorderRuntimeHandle,
    host: HostChannel,
    next: bool,
    from_tray: bool,
    locale: Locale,
) {
    let _ = thread::spawn(move || match runtime.set_auto_detect(next) {
        Ok(outcome) => {
            let effective = outcome.snapshot.auto_detect;
            emit_sync_auto_detect(&host, effective);
            if outcome.has_warnings() {
                let source = warnings_feedback_source(&outcome.warnings);
                emit_feedback_with_tone(
                    &host,
                    FeedbackTone::Warning,
                    from_tray,
                    source,
                    locale.fmt_auto_detect_committed_with_warnings(effective, &outcome.warnings),
                );
            } else {
                emit_feedback(
                    &host,
                    false,
                    from_tray,
                    if effective {
                        locale.t().feedback_auto_detect_enabled
                    } else {
                        locale.t().feedback_auto_detect_disabled
                    },
                );
            }
        }
        Err(err) => emit_feedback(
            &host,
            true,
            from_tray,
            locale.fmt_toggle_auto_detect_failed(&format!("{err:#}")),
        ),
    });
}

fn spawn_retry_capture(
    runtime: RecorderRuntimeHandle,
    host: HostChannel,
    from_tray: bool,
    locale: Locale,
) {
    emit_feedback(&host, false, false, locale.t().feedback_retrying_mic);
    let _ = thread::spawn(move || match runtime.retry_capture() {
        Ok(outcome) => emit_feedback(
            &host,
            false,
            from_tray,
            retry_capture_success_feedback(outcome, locale),
        ),
        Err(err) => {
            let err_raw = format!("{err:#}");
            emit_feedback_with_source(
                &host,
                true,
                from_tray,
                start_error_feedback_source(&err_raw),
                locale.fmt_retry_capture_failed(&err_raw),
            );
        }
    });
}

fn emit_sync_auto_detect(host: &HostChannel, enabled: bool) {
    let payload = serde_json::json!({ "auto_detect": enabled });
    if let Ok(json_val) = serde_json::from_value::<JsonValue>(payload) {
        let _ = host.send("sync_auto_detect", json_val);
    }
}

fn hide_on_close_attrs() -> WindowAttributes {
    let mut attrs = WindowAttributes::default();
    attrs.close_on_press = Some(false);
    attrs
}

fn emit_clear_quick_draft(host: &HostChannel, target: &'static str) {
    let _ = host.send("clear_quick_draft", JsonValue::String(target.to_owned()));
}

fn emit_connection_test_done(host: &HostChannel, seq: u64, report: &ServerConnectionReport) {
    let payload = serde_json::json!({
        "seq": seq,
        "report": report,
    });
    if let Ok(json_val) = serde_json::from_value::<JsonValue>(payload) {
        let _ = host.send("connection_test_done", json_val);
    }
}

fn emit_local_infer_ops_done(host: &HostChannel, seq: u64, report: &ServerOpsReport) {
    let payload = serde_json::json!({
        "seq": seq,
        "report": report,
    });
    if let Ok(json_val) = serde_json::from_value::<JsonValue>(payload) {
        let _ = host.send("local_infer_ops_done", json_val);
    }
}

fn li_pill_fg(tone: LocalInferPillTone) -> AdaptiveColor {
    match tone {
        LocalInferPillTone::Ok => AdaptiveColor::rgb(0x15803d, 0x4ade80),
        LocalInferPillTone::Warn => AdaptiveColor::rgb(0xb45309, 0xfbbf24),
        LocalInferPillTone::Error => AdaptiveColor::rgb(0xb91c1c, 0xf87171),
        LocalInferPillTone::Sleep => AdaptiveColor::rgb(0x475569, 0x94a3b8),
        LocalInferPillTone::Neutral => theme().muted_foreground,
    }
}

fn li_pill_dot(tone: LocalInferPillTone) -> AdaptiveColor {
    match tone {
        LocalInferPillTone::Ok => AdaptiveColor::rgb(0x22c55e, 0x22c55e),
        LocalInferPillTone::Warn => AdaptiveColor::rgb(0xf59e0b, 0xf59e0b),
        LocalInferPillTone::Error => AdaptiveColor::rgb(0xef4444, 0xef4444),
        LocalInferPillTone::Sleep => AdaptiveColor::rgb(0x94a3b8, 0x64748b),
        LocalInferPillTone::Neutral => theme().muted_foreground,
    }
}

fn li_pill_bg(tone: LocalInferPillTone) -> AdaptiveColor {
    match tone {
        LocalInferPillTone::Ok => AdaptiveColor::new(rgb(0xf0fdf4), rgba(0x22c55e22)),
        LocalInferPillTone::Warn => AdaptiveColor::new(rgb(0xfffbeb), rgba(0xf59e0b24)),
        LocalInferPillTone::Error => AdaptiveColor::new(rgb(0xfef2f2), rgba(0xef444424)),
        LocalInferPillTone::Sleep => AdaptiveColor::new(rgb(0xf8fafc), rgba(0x94a3b81f)),
        LocalInferPillTone::Neutral => AdaptiveColor::rgb(0xf8f9fb, 0x262932),
    }
}

fn li_pill_border(tone: LocalInferPillTone) -> AdaptiveColor {
    match tone {
        LocalInferPillTone::Ok => AdaptiveColor::new(rgb(0xbbf7d0), rgba(0x4ade8052)),
        LocalInferPillTone::Warn => AdaptiveColor::new(rgb(0xfde68a), rgba(0xfbbf2452)),
        LocalInferPillTone::Error => AdaptiveColor::new(rgb(0xfecaca), rgba(0xf8717152)),
        LocalInferPillTone::Sleep => AdaptiveColor::new(rgb(0xcbd5e1), rgba(0x94a3b847)),
        LocalInferPillTone::Neutral => theme().border,
    }
}

fn li_subtle_surface() -> AdaptiveColor {
    AdaptiveColor::rgb(0xf8f9fb, 0x262932)
}

fn li_mono_kv_row(
    label: impl Fn() -> &'static str + 'static,
    value: impl Fn() -> String + 'static,
    mono: bool,
) -> nsh_core::element::View {
    let val_el = if mono {
        text(value)
            .flex_1()
            .flex_shrink(1.0)
            .text_right()
            .truncate()
            .text_size(px(11.5))
            .font_weight(FontWeight::MEDIUM)
            .app_class("font-mono")
            .tabular_nums()
            .text_color(move || theme().foreground)
    } else {
        text(value)
            .flex_1()
            .flex_shrink(1.0)
            .text_right()
            .truncate()
            .text_size(px(11.5))
            .font_weight(FontWeight::MEDIUM)
            .tabular_nums()
            .text_color(move || theme().foreground)
    };
    view()
        .flex_1()
        .flex_row()
        .justify_between()
        .items_center()
        .overflow_hidden()
        .py(px(2.0))
        .gap(px(8.0))
        .child(
            text(label)
                .flex_shrink_0()
                .text_size(px(11.5))
                .text_color(move || theme().muted_foreground),
        )
        .child(val_el)
}

fn render_local_infer_stage_cell(
    pres_sig: Memo<LocalInferCardPresentation>,
    idx: usize,
) -> nsh_core::element::View {
    let stage_state = move || {
        pres_sig
            .get()
            .stages
            .get(idx)
            .map(|s| s.state)
            .unwrap_or(LocalInferStageState::Disabled)
    };
    view()
        .flex_1()
        .overflow_hidden()
        .p(px(7.0))
        .gap(px(2.0))
        .rounded(px(6.0))
        .border_1()
        .border_color(move || match stage_state() {
            LocalInferStageState::Loaded => {
                AdaptiveColor::new(rgb(0xbbf7d0), rgba(0x4ade8052))
            }
            LocalInferStageState::Sleeping => AdaptiveColor::rgb(0xcfd5e0, 0x434a5b),
            LocalInferStageState::Offline => {
                AdaptiveColor::new(rgb(0xfecaca), rgba(0xf8717152))
            }
            LocalInferStageState::Disabled => theme().border,
        })
        .bg(move || match stage_state() {
            LocalInferStageState::Loaded => {
                AdaptiveColor::new(rgb(0xf0fdf4), rgba(0x22c55e22))
            }
            LocalInferStageState::Sleeping | LocalInferStageState::Disabled => li_subtle_surface(),
            LocalInferStageState::Offline => {
                AdaptiveColor::new(rgb(0xfef2f2), rgba(0xef444424))
            }
        })
        .child(
            view()
                .flex_row()
                .justify_between()
                .items_center()
                .gap(px(4.0))
                .child(
                    text(move || {
                        pres_sig
                            .get()
                            .stages
                            .get(idx)
                            .map(|s| s.head_title)
                            .unwrap_or("")
                    })
                    .text_size(px(10.5))
                    .font_weight(FontWeight::SEMIBOLD)
                    .text_color(move || match stage_state() {
                        LocalInferStageState::Loaded => AdaptiveColor::rgb(0x15803d, 0x4ade80),
                        LocalInferStageState::Offline => AdaptiveColor::rgb(0xb91c1c, 0xf87171),
                        LocalInferStageState::Sleeping | LocalInferStageState::Disabled => {
                            theme().muted_foreground
                        }
                    }),
                )
                .child(
                    text(move || {
                        pres_sig
                            .get()
                            .stages
                            .get(idx)
                            .map(|s| s.head_badge.clone())
                            .unwrap_or_default()
                    })
                    .text_size(px(10.0))
                    .font_weight(FontWeight::SEMIBOLD)
                    .tabular_nums()
                    .text_color(move || match stage_state() {
                        LocalInferStageState::Loaded => AdaptiveColor::rgb(0x15803d, 0x4ade80),
                        LocalInferStageState::Offline => AdaptiveColor::rgb(0xb91c1c, 0xf87171),
                        LocalInferStageState::Sleeping | LocalInferStageState::Disabled => {
                            theme().muted_foreground
                        }
                    }),
                ),
        )
        .child(
            text(move || {
                pres_sig
                    .get()
                    .stages
                    .get(idx)
                    .map(|s| s.model_label.clone())
                    .unwrap_or_default()
            })
            .text_size(px(11.0))
            .font_weight(FontWeight::MEDIUM)
            .app_class("font-mono")
            .truncate()
            .text_color(move || theme().foreground),
        )
        .child(when(
            move || {
                pres_sig
                    .get()
                    .stages
                    .get(idx)
                    .and_then(|s| s.sub_label.as_ref())
                    .is_some()
            },
            move || {
                text(move || {
                    pres_sig
                        .get()
                        .stages
                        .get(idx)
                        .and_then(|s| s.sub_label.clone())
                        .unwrap_or_default()
                })
                .text_size(px(10.0))
                .tabular_nums()
                .truncate()
                .text_color(move || theme().muted_foreground)
            },
        ))
}

fn render_local_infer_card(
    pres_sig: Memo<LocalInferCardPresentation>,
    locale_sig: Signal<Locale>,
    on_refresh: impl Fn() + 'static,
    on_toggle_expand: impl Fn() + Clone + 'static,
) -> nsh_core::element::View {
    view()
        .p(px(12.0))
        .gap(px(8.0))
        .bg(move || theme().card)
        .border_1()
        .border_color(move || {
            if pres_sig.get().is_error_card {
                AdaptiveColor::new(rgb(0xfecaca), rgba(0xf8717152))
            } else {
                theme().border
            }
        })
        .rounded(px(10.0))
        // Top header row: Title + Status capsule + Hardware badge + Source/Cloud badge | Slots + Refresh + Expand
        .child(
            view()
                .flex_row()
                .justify_between()
                .items_center()
                .flex_wrap()
                .gap(px(8.0))
                .child(
                    view()
                        .flex_row()
                        .items_center()
                        .flex_wrap()
                        .gap(px(6.0))
                        .child(
                            text(move || locale_sig.get().t().section_local_infer)
                                .text_size(px(11.5))
                                .font_weight(FontWeight::SEMIBOLD)
                                .text_color(move || theme().foreground),
                        )
                        // Status capsule
                        .child(
                            view()
                                .flex_row()
                                .items_center()
                                .gap(px(5.0))
                                .px(px(8.0))
                                .py(px(2.0))
                                .rounded(px(999.0))
                                .border_1()
                                .border_color(move || li_pill_border(pres_sig.get().pill_tone))
                                .bg(move || li_pill_bg(pres_sig.get().pill_tone))
                                .child(when(
                                    move || pres_sig.get().pill_has_dot,
                                    move || {
                                        view()
                                            .w(px(7.0))
                                            .h(px(7.0))
                                            .rounded(px(999.0))
                                            .bg(move || li_pill_dot(pres_sig.get().pill_tone))
                                    },
                                ))
                                .child(
                                    text(move || pres_sig.get().status_pill_text)
                                        .text_size(px(11.0))
                                        .font_weight(FontWeight::MEDIUM)
                                        .text_color(move || li_pill_fg(pres_sig.get().pill_tone)),
                                ),
                        )
                        // Hardware device badge (Metal / CUDA / CPU)
                        .child(when(
                            move || pres_sig.get().device_badge.is_some(),
                            move || {
                                text(move || {
                                    pres_sig.get().device_badge.unwrap_or_default()
                                })
                                .px(px(8.0))
                                .py(px(2.0))
                                .rounded(px(999.0))
                                .border_1()
                                .border_color(move || {
                                    AdaptiveColor::new(rgb(0xbfdbfe), rgba(0x60a5fa59))
                                })
                                .bg(move || {
                                    AdaptiveColor::new(rgb(0xeff6ff), rgba(0x3b82f629))
                                })
                                .text_size(px(11.0))
                                .font_weight(FontWeight::MEDIUM)
                                .text_color(move || AdaptiveColor::rgb(0x2563eb, 0x60a5fa))
                            },
                        ))
                        // Source badge (Configured / Auto-discovered)
                        .child(when(
                            move || pres_sig.get().source_badge.is_some(),
                            move || {
                                text(move || pres_sig.get().source_badge.unwrap_or(""))
                                    .px(px(8.0))
                                    .py(px(2.0))
                                    .rounded(px(999.0))
                                    .border_1()
                                    .border_color(move || theme().border)
                                    .bg(li_subtle_surface)
                                    .text_size(px(11.0))
                                    .text_color(move || theme().muted_foreground)
                            },
                        ))
                        // Pure-cloud current ASR badge
                        .child(when(
                            move || pres_sig.get().cloud_asr_badge.is_some(),
                            move || {
                                text(move || {
                                    pres_sig.get().cloud_asr_badge.unwrap_or_default()
                                })
                                .px(px(8.0))
                                .py(px(2.0))
                                .rounded(px(999.0))
                                .border_1()
                                .border_color(move || theme().border)
                                .bg(li_subtle_surface)
                                .text_size(px(11.0))
                                .text_color(move || theme().muted_foreground)
                            },
                        )),
                )
                .child(
                    view()
                        .flex_row()
                        .items_center()
                        .flex_wrap()
                        .gap(px(6.0))
                        // Offline short probe time
                        .child(when(
                            move || {
                                pres_sig.get().is_error_card
                                    && pres_sig.get().checked_short.is_some()
                            },
                            move || {
                                text(move || pres_sig.get().checked_short.unwrap_or_default())
                                    .text_size(px(11.0))
                                    .tabular_nums()
                                    .text_color(move || theme().muted_foreground)
                            },
                        ))
                        // Concurrency slot bar
                        .child(when(
                            move || pres_sig.get().slot_summary.is_some(),
                            move || {
                                view()
                                    .flex_row()
                                    .items_center()
                                    .gap(px(4.0))
                                    .px(px(7.0))
                                    .py(px(3.0))
                                    .rounded(px(6.0))
                                    .border_1()
                                    .border_color(move || theme().border)
                                    .bg(li_subtle_surface)
                                    .child(
                                        text(move || locale_sig.get().t().local_infer_slots_label)
                                            .text_size(px(11.0))
                                            .text_color(move || theme().muted_foreground),
                                    )
                                    .child(each(
                                        move || {
                                            pres_sig
                                                .get()
                                                .slot_cells
                                                .into_iter()
                                                .enumerate()
                                                .collect::<Vec<(usize, LocalInferSlotCell)>>()
                                        },
                                        |(i, _)| *i,
                                        move |cell_sig, _| {
                                            view()
                                                .w(px(9.0))
                                                .h(px(9.0))
                                                .rounded(px(2.0))
                                                .border_1()
                                                .border_color(move || match cell_sig.get().1 {
                                                    LocalInferSlotCell::Active => {
                                                        AdaptiveColor::rgb(0x15803d, 0x4ade80)
                                                    }
                                                    LocalInferSlotCell::Queued => {
                                                        AdaptiveColor::rgb(0xb45309, 0xfbbf24)
                                                    }
                                                    LocalInferSlotCell::Empty => {
                                                        AdaptiveColor::rgb(0xcfd5e0, 0x434a5b)
                                                    }
                                                })
                                                .bg(move || match cell_sig.get().1 {
                                                    LocalInferSlotCell::Active => {
                                                        AdaptiveColor::rgb(0x22c55e, 0x22c55e)
                                                    }
                                                    LocalInferSlotCell::Queued => {
                                                        AdaptiveColor::rgb(0xf59e0b, 0xf59e0b)
                                                    }
                                                    LocalInferSlotCell::Empty => {
                                                        AdaptiveColor::TRANSPARENT
                                                    }
                                                })
                                        },
                                    ))
                                    .child(
                                        text(move || {
                                            pres_sig.get().slot_summary.unwrap_or_default()
                                        })
                                        .text_size(px(11.0))
                                        .font_weight(FontWeight::MEDIUM)
                                        .tabular_nums()
                                        .text_color(move || {
                                            if pres_sig.get().slot_saturated {
                                                AdaptiveColor::rgb(0xb45309, 0xfbbf24)
                                            } else {
                                                theme().foreground
                                            }
                                        }),
                                    )
                            },
                        ))
                        // Refresh / Retry Probe / Re-probe button
                        .child(
                            button()
                                .disabled(move || !pres_sig.get().refresh_enabled)
                                .on_press(on_refresh)
                                .px(px(10.0))
                                .py(px(4.0))
                                .rounded(px(6.0))
                                .border_1()
                                .border_color(move || theme().border)
                                .bg(move || theme().background)
                                .child(
                                    text(move || pres_sig.get().refresh_button_label)
                                        .text_size(px(11.5))
                                        .text_color(move || {
                                            if pres_sig.get().refresh_enabled {
                                                theme().foreground
                                            } else {
                                                theme().muted_foreground
                                            }
                                        }),
                                ),
                        )
                        // Expand / Collapse all parameters button
                        .child(when(
                            move || pres_sig.get().can_expand,
                            move || {
                                button()
                                    .on_press(on_toggle_expand.clone())
                                    .px(px(10.0))
                                    .py(px(4.0))
                                    .rounded(px(6.0))
                                    .border_1()
                                    .border_color(move || theme().border)
                                    .bg(move || theme().background)
                                    .child(
                                        text(move || pres_sig.get().toggle_expand_label)
                                            .text_size(px(11.5))
                                            .text_color(move || theme().foreground),
                                    )
                            },
                        )),
                ),
        )
        // Offline probe error box (when node is active & offline)
        .child(when(
            move || pres_sig.get().offline_error_detail.is_some(),
            move || {
                view()
                    .p(px(8.0))
                    .gap(px(3.0))
                    .rounded(px(6.0))
                    .overflow_hidden()
                    .border_1()
                    .border_color(move || AdaptiveColor::new(rgb(0xfecaca), rgba(0xf8717152)))
                    .bg(move || AdaptiveColor::new(rgb(0xfef2f2), rgba(0xef444424)))
                    .child(
                        text(move || {
                            pres_sig
                                .get()
                                .offline_error_title
                                .unwrap_or_default()
                        })
                        .whitespace_normal()
                        .text_size(px(11.5))
                        .font_weight(FontWeight::SEMIBOLD)
                        .text_color(move || AdaptiveColor::rgb(0xb91c1c, 0xf87171)),
                    )
                    .child(
                        text(move || {
                            pres_sig
                                .get()
                                .offline_error_detail
                                .unwrap_or_default()
                        })
                        .whitespace_normal()
                        .text_size(px(11.0))
                        .app_class("font-mono")
                        .text_color(move || AdaptiveColor::rgb(0xb91c1c, 0xf87171)),
                    )
            },
        ))
        // 4-stage pipeline ribbon (VAD -> ASR -> Diarize -> Voiceprint)
        .child(when(
            move || pres_sig.get().stages.len() == 4,
            move || {
                view()
                    .flex_row()
                    .gap(px(6.0))
                    .child(render_local_infer_stage_cell(pres_sig, 0))
                    .child(render_local_infer_stage_cell(pres_sig, 1))
                    .child(render_local_infer_stage_cell(pres_sig, 2))
                    .child(render_local_infer_stage_cell(pres_sig, 3))
            },
        ))
        // Offline safe-queue reassurance line
        .child(when(
            move || pres_sig.get().offline_reassurance.is_some(),
            move || {
                text(move || pres_sig.get().offline_reassurance.unwrap_or(""))
                    .text_size(px(11.0))
                    .text_color(move || theme().muted_foreground)
            },
        ))
        // Info box (pure-cloud mode / unconfigured server / checking / legacy)
        .child(when(
            move || pres_sig.get().info_title.is_some(),
            move || {
                view()
                    .p(px(8.0))
                    .gap(px(3.0))
                    .rounded(px(6.0))
                    .border_1()
                    .border_color(move || theme().border)
                    .bg(li_subtle_surface)
                    .child(
                        text(move || pres_sig.get().info_title.unwrap_or_default())
                            .text_size(px(11.5))
                            .text_color(move || theme().foreground),
                    )
                    .child(when(
                        move || pres_sig.get().info_hint.is_some(),
                        move || {
                            text(move || pres_sig.get().info_hint.unwrap_or_default())
                                .text_size(px(11.0))
                                .text_color(move || theme().muted_foreground)
                        },
                    ))
            },
        ))
        // Expandable full parameter drawer (Runtime + Models + 11-item Pipeline)
        .child(when(
            move || pres_sig.get().drawer.is_some(),
            move || {
                view()
                    .pt(px(8.0))
                    .gap(px(8.0))
                    .border_t_1()
                    .border_color(move || theme().border)
                    // Group 1: Runtime Governance (5 rows x 2 cols = 10 items)
                    .child(
                        view()
                            .p(px(10.0))
                            .gap(px(4.0))
                            .rounded(px(8.0))
                            .border_1()
                            .border_color(move || theme().border)
                            .bg(li_subtle_surface)
                            .child(
                                view()
                                    .flex_row()
                                    .justify_between()
                                    .items_center()
                                    .pb(px(2.0))
                                    .child(section_title(move || {
                                        locale_sig.get().t().local_infer_group_runtime
                                    }))
                                    .child(when(
                                        move || pres_sig.get().checked_short.is_some(),
                                        move || {
                                            text(move || {
                                                pres_sig.get().checked_short.unwrap_or_default()
                                            })
                                            .text_size(px(11.0))
                                            .tabular_nums()
                                            .text_color(move || theme().muted_foreground)
                                        },
                                    )),
                            )
                            .child(
                                view()
                                    .flex_row()
                                    .gap(px(16.0))
                                    .child(li_mono_kv_row(
                                        move || locale_sig.get().t().li_kv_url,
                                        move || {
                                            pres_sig
                                                .get()
                                                .drawer
                                                .map(|d| d.runtime.url)
                                                .unwrap_or_default()
                                        },
                                        true,
                                    ))
                                    .child(li_mono_kv_row(
                                        move || locale_sig.get().t().li_kv_backend_device,
                                        move || {
                                            pres_sig
                                                .get()
                                                .drawer
                                                .map(|d| d.runtime.backend_to_device)
                                                .unwrap_or_default()
                                        },
                                        true,
                                    )),
                            )
                            .child(
                                view()
                                    .flex_row()
                                    .gap(px(16.0))
                                    .child(li_mono_kv_row(
                                        move || locale_sig.get().t().li_kv_load_policy,
                                        move || {
                                            pres_sig
                                                .get()
                                                .drawer
                                                .map(|d| d.runtime.load_policy)
                                                .unwrap_or_default()
                                        },
                                        false,
                                    ))
                                    .child(li_mono_kv_row(
                                        move || locale_sig.get().t().li_kv_idle_unload,
                                        move || {
                                            pres_sig
                                                .get()
                                                .drawer
                                                .map(|d| d.runtime.idle_unload)
                                                .unwrap_or_default()
                                        },
                                        false,
                                    )),
                            )
                            .child(
                                view()
                                    .flex_row()
                                    .gap(px(16.0))
                                    .child(li_mono_kv_row(
                                        move || locale_sig.get().t().li_kv_threads,
                                        move || {
                                            pres_sig
                                                .get()
                                                .drawer
                                                .map(|d| d.runtime.threads)
                                                .unwrap_or_default()
                                        },
                                        false,
                                    ))
                                    .child(li_mono_kv_row(
                                        move || locale_sig.get().t().li_kv_concurrency,
                                        move || {
                                            pres_sig
                                                .get()
                                                .drawer
                                                .map(|d| d.runtime.concurrency)
                                                .unwrap_or_default()
                                        },
                                        false,
                                    )),
                            )
                            .child(
                                view()
                                    .flex_row()
                                    .gap(px(16.0))
                                    .child(li_mono_kv_row(
                                        move || locale_sig.get().t().li_kv_max_upload,
                                        move || {
                                            pres_sig
                                                .get()
                                                .drawer
                                                .map(|d| d.runtime.max_upload)
                                                .unwrap_or_default()
                                        },
                                        true,
                                    ))
                                    .child(li_mono_kv_row(
                                        move || locale_sig.get().t().li_kv_upload_timeout,
                                        move || {
                                            pres_sig
                                                .get()
                                                .drawer
                                                .map(|d| d.runtime.upload_timeout)
                                                .unwrap_or_default()
                                        },
                                        true,
                                    )),
                            )
                            .child(
                                view()
                                    .flex_row()
                                    .gap(px(16.0))
                                    .child(li_mono_kv_row(
                                        move || locale_sig.get().t().li_kv_auto_download,
                                        move || {
                                            pres_sig
                                                .get()
                                                .drawer
                                                .map(|d| d.runtime.auto_download)
                                                .unwrap_or_default()
                                        },
                                        false,
                                    ))
                                    .child(li_mono_kv_row(
                                        move || locale_sig.get().t().li_kv_last_checked,
                                        move || {
                                            pres_sig
                                                .get()
                                                .drawer
                                                .map(|d| d.runtime.last_checked)
                                                .unwrap_or_default()
                                        },
                                        true,
                                    )),
                            ),
                    )
                    // Group 2: Four-Stage Models (2 rows x 2 cols = 4 items)
                    .child(
                        view()
                            .p(px(10.0))
                            .gap(px(4.0))
                            .rounded(px(8.0))
                            .border_1()
                            .border_color(move || theme().border)
                            .bg(li_subtle_surface)
                            .child(
                                view()
                                    .flex_row()
                                    .justify_between()
                                    .items_center()
                                    .pb(px(2.0))
                                    .child(section_title(move || {
                                        locale_sig.get().t().local_infer_group_models
                                    }))
                                    .child(when(
                                        move || {
                                            pres_sig
                                                .get()
                                                .drawer
                                                .and_then(|d| d.models.vp_dim_badge)
                                                .is_some()
                                        },
                                        move || {
                                            text(move || {
                                                pres_sig
                                                    .get()
                                                    .drawer
                                                    .and_then(|d| d.models.vp_dim_badge)
                                                    .unwrap_or_default()
                                            })
                                            .px(px(6.0))
                                            .py(px(1.5))
                                            .rounded(px(999.0))
                                            .border_1()
                                            .border_color(move || {
                                                AdaptiveColor::new(
                                                    rgb(0xddd6fe),
                                                    rgba(0xa78bfa57),
                                                )
                                            })
                                            .bg(move || {
                                                AdaptiveColor::new(
                                                    rgb(0xf5f3ff),
                                                    rgba(0x8b5cf629),
                                                )
                                            })
                                            .text_size(px(10.5))
                                            .font_weight(FontWeight::MEDIUM)
                                            .tabular_nums()
                                            .text_color(move || {
                                                AdaptiveColor::rgb(0x6d28d9, 0xc4b5fd)
                                            })
                                        },
                                    )),
                            )
                            .child(li_mono_kv_row(
                                move || locale_sig.get().t().li_kv_model_vad,
                                move || {
                                    pres_sig
                                        .get()
                                        .drawer
                                        .map(|d| d.models.vad)
                                        .unwrap_or_default()
                                },
                                true,
                            ))
                            .child(li_mono_kv_row(
                                move || locale_sig.get().t().li_kv_model_asr,
                                move || {
                                    pres_sig
                                        .get()
                                        .drawer
                                        .map(|d| d.models.asr)
                                        .unwrap_or_default()
                                },
                                true,
                            ))
                            .child(li_mono_kv_row(
                                move || locale_sig.get().t().li_kv_model_diar,
                                move || {
                                    pres_sig
                                        .get()
                                        .drawer
                                        .map(|d| d.models.diarizer)
                                        .unwrap_or_default()
                                },
                                true,
                            ))
                            .child(li_mono_kv_row(
                                move || locale_sig.get().t().li_kv_model_vp,
                                move || {
                                    pres_sig
                                        .get()
                                        .drawer
                                        .map(|d| d.models.voiceprint)
                                        .unwrap_or_default()
                                },
                                true,
                            )),
                    )
                    // Group 3: Pipeline Parameters (11 Read-Only Items in 3 Sub-Cards)
                    .child(
                        view()
                            .p(px(10.0))
                            .gap(px(6.0))
                            .rounded(px(8.0))
                            .border_1()
                            .border_color(move || theme().border)
                            .bg(li_subtle_surface)
                            .child(
                                view()
                                    .flex_row()
                                    .justify_between()
                                    .items_center()
                                    .child(section_title(move || {
                                        locale_sig.get().t().local_infer_group_pipeline
                                    }))
                                    .child(hint_text(move || {
                                        locale_sig.get().t().local_infer_pipeline_readonly_hint
                                    })),
                            )
                            .child(when(
                                move || {
                                    pres_sig
                                        .get()
                                        .drawer
                                        .and_then(|d| d.pipeline)
                                        .is_none()
                                },
                                move || {
                                    hint_text(move || {
                                        locale_sig.get().t().local_infer_pipeline_missing_hint
                                    })
                                },
                            ))
                            .child(when(
                                move || {
                                    pres_sig
                                        .get()
                                        .drawer
                                        .and_then(|d| d.pipeline)
                                        .is_some()
                                },
                                move || {
                                    view()
                                        .flex_row()
                                        .gap(px(8.0))
                                        // Sub-card 1: VAD (4 items)
                                        .child(
                                            view()
                                                .flex_1()
                                                .overflow_hidden()
                                                .p(px(8.0))
                                                .gap(px(2.0))
                                                .rounded(px(6.0))
                                                .border_1()
                                                .border_color(move || theme().border)
                                                .bg(move || theme().card)
                                                .child(
                                                    text(move || {
                                                        locale_sig.get().t().li_pipe_group_vad
                                                    })
                                                    .text_size(px(11.0))
                                                    .font_weight(FontWeight::SEMIBOLD)
                                                    .pb(px(2.0))
                                                    .text_color(move || theme().foreground),
                                                )
                                                .child(li_mono_kv_row(
                                                    move || {
                                                        locale_sig.get().t().li_p_vad_threshold
                                                    },
                                                    move || {
                                                        pres_sig
                                                            .get()
                                                            .drawer
                                                            .and_then(|d| d.pipeline)
                                                            .map(|p| p.vad_threshold)
                                                            .unwrap_or_default()
                                                    },
                                                    true,
                                                ))
                                                .child(li_mono_kv_row(
                                                    move || {
                                                        locale_sig.get().t().li_p_vad_min_speech
                                                    },
                                                    move || {
                                                        pres_sig
                                                            .get()
                                                            .drawer
                                                            .and_then(|d| d.pipeline)
                                                            .map(|p| p.vad_min_speech_ms)
                                                            .unwrap_or_default()
                                                    },
                                                    true,
                                                ))
                                                .child(li_mono_kv_row(
                                                    move || {
                                                        locale_sig.get().t().li_p_vad_min_silence
                                                    },
                                                    move || {
                                                        pres_sig
                                                            .get()
                                                            .drawer
                                                            .and_then(|d| d.pipeline)
                                                            .map(|p| p.vad_min_silence_ms)
                                                            .unwrap_or_default()
                                                    },
                                                    true,
                                                ))
                                                .child(li_mono_kv_row(
                                                    move || {
                                                        locale_sig.get().t().li_p_vad_speech_pad
                                                    },
                                                    move || {
                                                        pres_sig
                                                            .get()
                                                            .drawer
                                                            .and_then(|d| d.pipeline)
                                                            .map(|p| p.vad_speech_pad_ms)
                                                            .unwrap_or_default()
                                                    },
                                                    true,
                                                )),
                                        )
                                        // Sub-card 2: ASR Chunking (3 items)
                                        .child(
                                            view()
                                                .flex_1()
                                                .overflow_hidden()
                                                .p(px(8.0))
                                                .gap(px(2.0))
                                                .rounded(px(6.0))
                                                .border_1()
                                                .border_color(move || theme().border)
                                                .bg(move || theme().card)
                                                .child(
                                                    text(move || {
                                                        locale_sig.get().t().li_pipe_group_asr
                                                    })
                                                    .text_size(px(11.0))
                                                    .font_weight(FontWeight::SEMIBOLD)
                                                    .pb(px(2.0))
                                                    .text_color(move || theme().foreground),
                                                )
                                                .child(li_mono_kv_row(
                                                    move || locale_sig.get().t().li_p_max_chunk,
                                                    move || {
                                                        pres_sig
                                                            .get()
                                                            .drawer
                                                            .and_then(|d| d.pipeline)
                                                            .map(|p| p.max_chunk_sec)
                                                            .unwrap_or_default()
                                                    },
                                                    true,
                                                ))
                                                .child(li_mono_kv_row(
                                                    move || locale_sig.get().t().li_p_merge_gap,
                                                    move || {
                                                        pres_sig
                                                            .get()
                                                            .drawer
                                                            .and_then(|d| d.pipeline)
                                                            .map(|p| p.merge_gap_sec)
                                                            .unwrap_or_default()
                                                    },
                                                    true,
                                                ))
                                                .child(li_mono_kv_row(
                                                    move || locale_sig.get().t().li_p_overlap,
                                                    move || {
                                                        pres_sig
                                                            .get()
                                                            .drawer
                                                            .and_then(|d| d.pipeline)
                                                            .map(|p| p.overlap_sec)
                                                            .unwrap_or_default()
                                                    },
                                                    true,
                                                )),
                                        )
                                        // Sub-card 3: Speaker Turn & Merge (4 items)
                                        .child(
                                            view()
                                                .flex_1()
                                                .overflow_hidden()
                                                .p(px(8.0))
                                                .gap(px(2.0))
                                                .rounded(px(6.0))
                                                .border_1()
                                                .border_color(move || theme().border)
                                                .bg(move || theme().card)
                                                .child(
                                                    text(move || {
                                                        locale_sig.get().t().li_pipe_group_turn
                                                    })
                                                    .text_size(px(11.0))
                                                    .font_weight(FontWeight::SEMIBOLD)
                                                    .pb(px(2.0))
                                                    .text_color(move || theme().foreground),
                                                )
                                                .child(li_mono_kv_row(
                                                    move || {
                                                        locale_sig.get().t().li_p_turn_min_overlap
                                                    },
                                                    move || {
                                                        pres_sig
                                                            .get()
                                                            .drawer
                                                            .and_then(|d| d.pipeline)
                                                            .map(|p| p.turn_min_overlap_sec)
                                                            .unwrap_or_default()
                                                    },
                                                    true,
                                                ))
                                                .child(li_mono_kv_row(
                                                    move || {
                                                        locale_sig.get().t().li_p_turn_min_slice
                                                    },
                                                    move || {
                                                        pres_sig
                                                            .get()
                                                            .drawer
                                                            .and_then(|d| d.pipeline)
                                                            .map(|p| p.turn_min_slice_sec)
                                                            .unwrap_or_default()
                                                    },
                                                    true,
                                                ))
                                                .child(li_mono_kv_row(
                                                    move || locale_sig.get().t().li_p_merge_pause,
                                                    move || {
                                                        pres_sig
                                                            .get()
                                                            .drawer
                                                            .and_then(|d| d.pipeline)
                                                            .map(|p| p.merge_pause_sec)
                                                            .unwrap_or_default()
                                                    },
                                                    true,
                                                ))
                                                .child(li_mono_kv_row(
                                                    move || locale_sig.get().t().li_p_max_merged,
                                                    move || {
                                                        pres_sig
                                                            .get()
                                                            .drawer
                                                            .and_then(|d| d.pipeline)
                                                            .map(|p| p.max_merged_sec)
                                                            .unwrap_or_default()
                                                    },
                                                    true,
                                                )),
                                        )
                                },
                            )),
                    )
            },
        ))
}

fn emit_installed_apps_loaded(host: &HostChannel, apps: &[InstalledApp]) {
    if let Ok(payload) = serde_json::to_value(apps)
        && let Ok(json_val) = serde_json::from_value::<JsonValue>(payload)
    {
        let _ = host.send("installed_apps_loaded", json_val);
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum AppPickerTab {
    ActiveAudio,
    InstalledApps,
}

const INSTALLED_APPS_RENDER_CAP: usize = 8;

fn styled_input(
    value_fn: impl Fn() -> String + 'static,
    on_change_fn: impl Fn(&str) + 'static,
    placeholder_fn: impl Fn() -> &'static str + 'static,
    masked: bool,
) -> Input {
    nsh_core::element::input()
        .value(value_fn)
        .placeholder(move || placeholder_fn().to_owned())
        .masked(masked)
        .on_change(on_change_fn)
        .h(px(32.0))
        .px(px(10.0))
        .text_size(px(13.0))
        .text_color(move || theme().foreground)
        .bg(move || theme().background)
        .border_1()
        .border_color(move || theme().border)
        .rounded(px(6.0))
}

fn kv_row(
    label: impl Fn() -> &'static str + 'static,
    value: impl Fn() -> String + 'static,
) -> nsh_core::element::View {
    view()
        .flex_row()
        .justify_between()
        .items_center()
        .py(px(2.5))
        .gap(px(12.0))
        .child(
            text(label)
                .text_size(px(12.0))
                .text_color(move || theme().muted_foreground),
        )
        .child(
            text(value)
                .text_size(px(12.0))
                .font_weight(FontWeight::MEDIUM)
                .text_color(move || theme().foreground),
        )
}

fn section_title(label: impl Fn() -> &'static str + 'static) -> nsh_core::element::Text {
    text(label)
        .text_size(px(11.0))
        .font_weight(FontWeight::SEMIBOLD)
        .text_color(move || theme().muted_foreground)
}

fn card() -> nsh_core::element::View {
    view()
        .p(px(12.0))
        .gap(px(8.0))
        .bg(move || theme().card)
        .border_1()
        .border_color(move || theme().border)
        .rounded(px(10.0))
}

fn secondary_button(
    label: impl Fn() -> &'static str + 'static,
    on_press: impl Fn() + 'static,
) -> nsh_base::ButtonElement {
    button()
        .on_press(on_press)
        .px(px(10.0))
        .py(px(5.0))
        .rounded(px(6.0))
        .border_1()
        .border_color(move || theme().border)
        .bg(move || theme().background)
        .child(
            text(label)
                .text_size(px(12.0))
                .text_color(move || theme().foreground),
        )
}

fn hint_text(label: impl Fn() -> &'static str + 'static) -> nsh_core::element::Text {
    text(label)
        .text_size(px(11.0))
        .text_color(move || theme().muted_foreground)
}

/// One option of a small segmented choice; the selected one is filled so it reads at a glance.
fn choice_button(
    label: impl Fn() -> &'static str + 'static,
    selected: impl Fn() -> bool + Copy + 'static,
    on_press: impl Fn() + 'static,
) -> nsh_base::ButtonElement {
    button()
        .on_press(on_press)
        .px(px(10.0))
        .py(px(4.0))
        .rounded(px(6.0))
        .border_1()
        .border_color(move || {
            if selected() {
                theme().primary
            } else {
                theme().border
            }
        })
        .bg(move || {
            if selected() {
                theme().primary
            } else {
                theme().background
            }
        })
        .child(text(label).text_size(px(12.0)).text_color(move || {
            if selected() {
                theme().primary_foreground
            } else {
                theme().foreground
            }
        }))
}

/// A labelled numeric input whose border turns red and shows its own message while invalid.
fn number_field(
    label: impl Fn() -> &'static str + 'static,
    value_fn: impl Fn() -> String + 'static,
    on_change_fn: impl Fn(&str) + 'static,
    placeholder: &'static str,
    error_fn: impl Fn() -> Option<String> + Copy + 'static,
) -> nsh_core::element::View {
    view()
        .flex_1()
        .gap(px(4.0))
        .child(
            text(label)
                .text_size(px(11.0))
                .text_color(move || theme().muted_foreground),
        )
        .child(
            nsh_core::element::input()
                .value(value_fn)
                .placeholder(placeholder)
                .on_change(on_change_fn)
                .h(px(32.0))
                .px(px(10.0))
                .text_size(px(13.0))
                .text_color(move || theme().foreground)
                .bg(move || theme().background)
                .border_1()
                .border_color(move || {
                    if error_fn().is_some() {
                        theme().destructive
                    } else {
                        theme().border
                    }
                })
                .rounded(px(6.0)),
        )
        .child(when(
            move || error_fn().is_some(),
            move || {
                text(move || error_fn().unwrap_or_default())
                    .text_size(px(10.5))
                    .text_color(move || theme().destructive)
            },
        ))
}

/// One numbered line of the first-run checklist; the number becomes a check mark once done.
fn setup_step(
    number: impl Fn() -> &'static str + 'static,
    title: impl Fn() -> &'static str + 'static,
    desc: impl Fn() -> &'static str + 'static,
    done: impl Fn() -> bool + Copy + 'static,
) -> nsh_core::element::View {
    view()
        .flex_row()
        .items_center()
        .gap(px(10.0))
        .child(
            view()
                .w(px(20.0))
                .h(px(20.0))
                .rounded(px(999.0))
                .items_center()
                .justify_center()
                .bg(move || if done() { theme().primary } else { theme().muted })
                .child(
                    text(move || if done() { "✓" } else { number() })
                        .text_size(px(11.0))
                        .font_weight(FontWeight::SEMIBOLD)
                        .text_color(move || {
                            if done() {
                                theme().primary_foreground
                            } else {
                                theme().muted_foreground
                            }
                        }),
                ),
        )
        .child(
            view()
                .flex_1()
                .gap(px(2.0))
                .child(text(title).text_size(px(12.5)).font_weight(FontWeight::MEDIUM).text_color(
                    move || {
                        if done() {
                            theme().muted_foreground
                        } else {
                            theme().foreground
                        }
                    },
                ))
                .child(hint_text(desc)),
        )
}

fn compact_switch() -> nsh_base::SwitchElement {
    switch()
        .track_class("w-7 rounded-full bg-muted p-0.5 checked:bg-primary")
        .thumb_class("size-3 rounded-full bg-background checked:translate-x-3")
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum ActiveWindowMode {
    Hidden,
    Settings,
    QuickStart,
    QuickNote,
}

const DEFAULT_SETTINGS_SIZE: (f32, f32) = (820.0, 820.0);
const QUICK_START_SIZE: (f32, f32) = (480.0, 330.0);
const WINDOW_SIZE_TOLERANCE_PT: f32 = 2.0;

#[derive(Debug, Clone, Copy, PartialEq)]
enum SavedSettingsTarget {
    NormalSize(f32, f32),
    Placement(WindowPlacement),
}

#[derive(Debug, Clone, Copy, PartialEq)]
enum RestoreExpectation {
    NormalSize {
        target: (f32, f32),
        pre_restore: Option<(WindowMode, (f32, f32))>,
    },
    Placement {
        placement: WindowPlacement,
        saw_other_mode: bool,
    },
}

#[derive(Debug, Clone, Copy, PartialEq, Default)]
enum PlacementPhase {
    #[default]
    Idle,
    InQuickStart {
        target: SavedSettingsTarget,
    },
    RestoringSettings(RestoreExpectation),
}

#[derive(Debug, Clone, Copy, PartialEq)]
enum WindowGeometryCommand {
    SetPlacement(WindowPlacement),
    SetBounds(WindowFrame),
}

impl WindowGeometryCommand {
    fn apply(self, win: &WindowRef) {
        match self {
            Self::SetPlacement(placement) => win.set_placement(placement),
            Self::SetBounds(frame) => win.set_bounds(frame),
        }
    }
}

#[derive(Debug, Default)]
struct SettingsPlacementMemory {
    phase: PlacementPhase,
}

fn has_valid_bounds(bounds: Bounds<Points>) -> bool {
    bounds.origin.x.0.is_finite()
        && bounds.origin.y.0.is_finite()
        && bounds.size.width.0.is_finite()
        && bounds.size.width.0 > 0.0
        && bounds.size.height.0.is_finite()
        && bounds.size.height.0 > 0.0
}

fn sizes_close(actual: Size<Points>, expected: (f32, f32)) -> bool {
    (actual.width.0 - expected.0).abs() <= WINDOW_SIZE_TOLERANCE_PT
        && (actual.height.0 - expected.1).abs() <= WINDOW_SIZE_TOLERANCE_PT
}

fn frame_with_size((width, height): (f32, f32)) -> WindowFrame {
    WindowFrame {
        width: Some(px(width)),
        height: Some(px(height)),
        ..Default::default()
    }
}

fn quick_start_placement_at(origin: Point<Points>) -> WindowPlacement {
    WindowPlacement::new(
        WindowMode::Normal,
        Bounds::new(origin, size(px(QUICK_START_SIZE.0), px(QUICK_START_SIZE.1))),
    )
}

fn capture_settings_target(current_state: Option<WindowState>) -> SavedSettingsTarget {
    current_state
        .and_then(|st| {
            if st.mode != WindowMode::Normal {
                let bounds = if has_valid_bounds(st.placement.bounds) {
                    st.placement.bounds
                } else if has_valid_bounds(st.bounds) {
                    st.bounds
                } else {
                    return None;
                };
                Some(SavedSettingsTarget::Placement(WindowPlacement::new(
                    st.mode, bounds,
                )))
            } else if has_valid_bounds(st.bounds) {
                Some(SavedSettingsTarget::NormalSize(
                    st.bounds.size.width.0,
                    st.bounds.size.height.0,
                ))
            } else if has_valid_bounds(st.placement.bounds) {
                Some(SavedSettingsTarget::NormalSize(
                    st.placement.bounds.size.width.0,
                    st.placement.bounds.size.height.0,
                ))
            } else {
                None
            }
        })
        .unwrap_or(SavedSettingsTarget::NormalSize(
            DEFAULT_SETTINGS_SIZE.0,
            DEFAULT_SETTINGS_SIZE.1,
        ))
}

impl SettingsPlacementMemory {
    fn observe_window_state(&mut self, state: WindowState) {
        match &mut self.phase {
            PlacementPhase::Idle | PlacementPhase::InQuickStart { .. } => {}
            PlacementPhase::RestoringSettings(RestoreExpectation::NormalSize {
                target,
                pre_restore,
            }) => {
                let settled = if state.mode != WindowMode::Normal {
                    pre_restore.is_none_or(|(mode, _)| mode != state.mode)
                } else {
                    sizes_close(state.bounds.size, *target)
                        || pre_restore.map_or(
                            !sizes_close(state.bounds.size, QUICK_START_SIZE),
                            |(mode, pre_size)| {
                                mode != WindowMode::Normal
                                    || !sizes_close(state.bounds.size, pre_size)
                            },
                        )
                };
                if settled {
                    self.phase = PlacementPhase::Idle;
                }
            }
            PlacementPhase::RestoringSettings(RestoreExpectation::Placement {
                placement,
                saw_other_mode,
            }) => {
                if state.mode == placement.mode {
                    if *saw_other_mode {
                        self.phase = PlacementPhase::Idle;
                    }
                } else if !*saw_other_mode {
                    if sizes_close(state.bounds.size, QUICK_START_SIZE) {
                        *saw_other_mode = true;
                    } else if !sizes_close(
                        state.bounds.size,
                        (
                            placement.bounds.size.width.0,
                            placement.bounds.size.height.0,
                        ),
                    ) {
                        self.phase = PlacementPhase::Idle;
                    }
                }
            }
        }
    }

    fn enter_quick_start(
        &mut self,
        current_state: Option<WindowState>,
    ) -> Option<WindowGeometryCommand> {
        if let Some(st) = current_state {
            self.observe_window_state(st);
        }
        let target = match self.phase {
            PlacementPhase::InQuickStart { .. } => return None,
            PlacementPhase::RestoringSettings(RestoreExpectation::NormalSize {
                target: (w, h),
                ..
            }) => SavedSettingsTarget::NormalSize(w, h),
            PlacementPhase::RestoringSettings(RestoreExpectation::Placement {
                placement, ..
            }) => SavedSettingsTarget::Placement(placement),
            PlacementPhase::Idle => capture_settings_target(current_state),
        };
        self.phase = PlacementPhase::InQuickStart { target };
        Some(match target {
            SavedSettingsTarget::Placement(placement) => WindowGeometryCommand::SetPlacement(
                quick_start_placement_at(placement.bounds.origin),
            ),
            SavedSettingsTarget::NormalSize(_, _) => {
                WindowGeometryCommand::SetBounds(frame_with_size(QUICK_START_SIZE))
            }
        })
    }

    fn restore_settings(
        &mut self,
        current_state: Option<WindowState>,
    ) -> Option<WindowGeometryCommand> {
        let PlacementPhase::InQuickStart { target } = self.phase else {
            return None;
        };
        match target {
            SavedSettingsTarget::NormalSize(w, h) => {
                let pre_restore = current_state
                    .filter(|st| has_valid_bounds(st.bounds))
                    .map(|st| (st.mode, (st.bounds.size.width.0, st.bounds.size.height.0)));
                self.phase = PlacementPhase::RestoringSettings(RestoreExpectation::NormalSize {
                    target: (w, h),
                    pre_restore,
                });
                Some(WindowGeometryCommand::SetBounds(frame_with_size((w, h))))
            }
            SavedSettingsTarget::Placement(placement) => {
                let saw_other_mode = current_state.is_none_or(|st| st.mode != placement.mode);
                self.phase = PlacementPhase::RestoringSettings(RestoreExpectation::Placement {
                    placement,
                    saw_other_mode,
                });
                Some(WindowGeometryCommand::SetPlacement(placement))
            }
        }
    }
}

#[component]
pub fn HeardDesktopApp() -> impl IntoElement {
    let g = Arc::clone(globals());
    let initial_status = g.runtime.status_snapshot();
    let initial_config_revision = initial_status.config_revision;
    let initial_form =
        SettingsFormState::from_load_result(RecorderConfig::load_locked(&g.data_dir));
    let initial_prefs = DesktopPrefs::load_or_default(&g.data_dir);
    let language_pref_sig = signal(initial_prefs.language);
    let locale_sig = signal(initial_prefs.language.resolve(detect_system_locale()));

    // Open Settings on launch until server credentials and microphone permission / device
    // readiness are satisfied (never gated on auto_done so intentionally disabling auto_detect
    // does not reopen Settings on every launch).
    let open_on_launch = should_open_settings_on_launch(g.open_settings_on_launch, &initial_status);
    let status_sig = signal(initial_status);
    // Single lazy-mounted native window reused for both Settings and Quick-Start. Using one
    // user NSWindow avoids both nsh's duplicate-NSWindow close leak and AppKit re-surfacing a
    // hidden sibling NSWindow when another window orders out.
    let window_mounted = signal(open_on_launch);
    let window_mode = signal(if open_on_launch {
        ActiveWindowMode::Settings
    } else {
        ActiveWindowMode::Hidden
    });
    // Quick-Start opened over a visible Settings window returns there instead of hiding it.
    let quick_start_returns_to_settings = signal(false);
    let settings_visible = signal(open_on_launch);
    let window_focus_tick = signal(0u64);
    let app_picker_open = signal(false);
    let advanced_open = signal(false);
    let revert_confirm = signal(false);

    let picker_tab = signal(AppPickerTab::ActiveAudio);
    let picker_search = signal(String::new());
    let installed_apps_sig = signal(Vec::<InstalledApp>::new());
    let installed_apps_loading = signal(false);
    let installed_apps_loaded_once = signal(false);
    let builtin_meeting_open = signal(false);
    let builtin_meeting_search = signal(String::new());
    let builtin_blacklist_open = signal(false);
    let builtin_blacklist_search = signal(String::new());

    let form_sig = signal(initial_form);
    let conn_test_sig = signal(ConnectionTestState::default());
    let local_infer_sig = signal(LocalInferPanelState::default());
    let flush_ui_sig = signal(OutboxFlushUiState::default());
    let quick_dialog_draft_sig = signal(QuickStartDraft::default());
    let quick_note_draft_sig = signal(QuickStartDraft::default());
    let quick_note_target_sid = signal(None::<String>);
    let settings_quick_draft_sig = signal(QuickStartDraft::default());

    let feedback_msg = signal(None::<String>);
    let feedback_tone = signal(FeedbackTone::Normal);
    let feedback_source = signal(FeedbackSource::Other);
    let active_echo_tip = signal(None::<EchoTipEvent>);
    let last_tray_error = signal(None::<String>);
    let last_tray_error_source = signal(FeedbackSource::Other);
    let carried_save_warnings = signal(Vec::<ConfigApplyWarning>::new());

    let set_feedback_tone =
        move |tone: FeedbackTone, source: FeedbackSource, msg: Option<String>| {
            if source != FeedbackSource::OutboxFlush {
                flush_ui_sig.update(|st| st.relinquish_bottom_bar());
            }
            feedback_source.set(source);
            feedback_tone.set(tone);
            feedback_msg.set(msg);
        };
    let set_feedback_with_source =
        move |is_err: bool, source: FeedbackSource, msg: Option<String>| {
            set_feedback_tone(
                if is_err {
                    FeedbackTone::Error
                } else {
                    FeedbackTone::Normal
                },
                source,
                msg,
            );
        };
    let set_feedback = move |is_err: bool, from_conn_test: bool, msg: Option<String>| {
        set_feedback_with_source(
            is_err,
            if from_conn_test {
                FeedbackSource::ConnTest
            } else {
                FeedbackSource::Other
            },
            msg,
        );
    };

    let apply_language_pref = {
        let data_dir = g.data_dir.clone();
        move |next_pref: LanguagePreference| {
            language_pref_sig.set(next_pref);
            let next_locale = match next_pref {
                LanguagePreference::Auto => detect_system_locale(),
                other => other.resolve(Locale::En),
            };
            locale_sig.set(next_locale);
            let prefs = DesktopPrefs {
                language: next_pref,
            };
            match prefs.save(&data_dir) {
                Ok(()) => {
                    set_feedback(
                        false,
                        false,
                        Some(next_locale.fmt_language_switched(next_pref)),
                    );
                }
                Err(err) => {
                    set_feedback(
                        true,
                        false,
                        Some(next_locale.fmt_language_save_failed(&format!("{err:#}"))),
                    );
                }
            }
        }
    };

    let invalidate_conn_test = move || {
        conn_test_sig.update(|st| {
            st.invalidate();
        });
        local_infer_sig.update(|st| {
            st.invalidate();
        });
        if feedback_source.get_untracked() == FeedbackSource::ConnTest {
            set_feedback(false, false, None);
        }
    };

    let reconcile_conn_test_context = move || {
        let ctx = ProbeContext::from_state(&form_sig.get_untracked(), &status_sig.get_untracked());
        let mut invalidated = false;
        conn_test_sig.update(|st| {
            invalidated = st.reconcile_context(&ctx);
        });
        local_infer_sig.update(|st| {
            st.reconcile_context(&ctx);
        });
        if invalidated && feedback_source.get_untracked() == FeedbackSource::ConnTest {
            set_feedback(false, false, None);
        }
    };

    let trigger_local_infer_refresh = {
        let g_li = Arc::clone(&g);
        move |manual: bool| {
            let form = form_sig.get_untracked();
            let status = status_sig.get_untracked();
            if !manual && !local_infer_sig.with_untracked(|s| s.should_auto_poll(&form, &status)) {
                return;
            }
            let Some(raw_url) = effective_server_url_for_ui(&form.draft, &status) else {
                return;
            };
            let probe_ctx = ProbeContext::from_state(&form, &status);
            let mut started_seq = None;
            local_infer_sig.update(|st| {
                started_seq = st.begin_refresh(probe_ctx, manual);
            });
            let Some(seq) = started_seq else {
                return;
            };
            let token_action = form.draft.token_action();
            let runtime = g_li.runtime.clone();
            let host = g_li.host.clone();
            let data_dir = g_li.data_dir.clone();
            let _ = thread::spawn(move || {
                let report = match token_action {
                    TokenEditAction::KeepExisting => {
                        runtime.fetch_server_ops_status(&raw_url, None, manual)
                    }
                    TokenEditAction::SetNew(tok) => {
                        runtime.fetch_server_ops_status(&raw_url, Some(&tok), manual)
                    }
                    TokenEditAction::ClearExplicitly => {
                        let discovered = resolve_clear_explicitly_probe_token(&raw_url, &data_dir);
                        fetch_server_ops_status(&raw_url, discovered.as_deref(), manual)
                    }
                };
                emit_local_infer_ops_done(&host, seq, &report);
            });
        }
    };

    if open_on_launch {
        trigger_local_infer_refresh(false);
    }

    {
        let g_vis = Arc::clone(&g);
        effect(move || {
            let is_settings = window_mode.get() == ActiveWindowMode::Settings;
            settings_visible.set(is_settings);
            g_vis.settings_open.store(is_settings, Ordering::Release);
        });
    }

    let trigger_installed_apps_scan = {
        let host_scan = g.host.clone();
        move || {
            if installed_apps_loading.get_untracked() {
                return;
            }
            installed_apps_loading.set(true);
            let host = host_scan.clone();
            let spawn_res = thread::Builder::new()
                .name("heard-app-discovery".to_owned())
                .spawn(move || {
                    let apps = std::panic::catch_unwind(discover_installed_apps).unwrap_or_default();
                    emit_installed_apps_loaded(&host, &apps);
                });
            if spawn_res.is_err() {
                installed_apps_loading.set(false);
            }
        }
    };

    let open_or_focus_settings = {
        let g_open = Arc::clone(&g);
        let scan_apps = trigger_installed_apps_scan.clone();
        let refresh_li_open = trigger_local_infer_refresh.clone();
        move |force_reload: bool| {
            let currently_visible = window_mode.get_untracked() == ActiveWindowMode::Settings;
            let currently_dirty = form_sig.with_untracked(SettingsFormState::is_dirty);
            if force_reload || (!currently_visible && !currently_dirty) {
                let res = RecorderConfig::load_locked(&g_open.data_dir);
                form_sig.update(|f| f.reload_from_disk(res));
                if force_reload {
                    carried_save_warnings.set(Vec::new());
                }
            }
            status_sig.set(g_open.runtime.status_snapshot());
            if app_picker_open.get_untracked() && !installed_apps_loaded_once.get_untracked() {
                scan_apps();
            }
            if force_reload {
                invalidate_conn_test();
            } else {
                reconcile_conn_test_context();
            }
            if feedback_tone.get_untracked() == FeedbackTone::Normal
                && !(feedback_source.get_untracked() == FeedbackSource::OutboxFlush
                    && flush_ui_sig.get_untracked().is_active())
            {
                set_feedback(false, false, None);
            }
            window_mounted.set(true);
            window_mode.set(ActiveWindowMode::Settings);
            window_focus_tick.update(|n| *n = n.wrapping_add(1));
            refresh_li_open(false);
        }
    };

    let open_quick_start = move || {
        let current_mode = window_mode.get_untracked();
        if current_mode != ActiveWindowMode::QuickStart
            && current_mode != ActiveWindowMode::QuickNote
        {
            quick_start_returns_to_settings.set(current_mode == ActiveWindowMode::Settings);
        }
        window_mounted.set(true);
        window_mode.set(ActiveWindowMode::QuickStart);
        window_focus_tick.update(|n| *n = n.wrapping_add(1));
    };
    let open_quick_note = {
        let host_note = g.host.clone();
        move || {
            let st = status_sig.get_untracked();
            let locale = locale_sig.get_untracked();
            let Some(ref recent) = st.recent_session else {
                emit_feedback(
                    &host_note,
                    true,
                    true,
                    locale.t().feedback_quick_note_no_session,
                );
                return;
            };
            quick_note_target_sid.set(Some(recent.session_client_id.clone()));
            quick_note_draft_sig.set(QuickStartDraft {
                title_hint: recent.title_hint.clone().unwrap_or_default(),
                tags_input: recent.tags.join(", "),
            });
            let current_mode = window_mode.get_untracked();
            if current_mode != ActiveWindowMode::QuickStart
                && current_mode != ActiveWindowMode::QuickNote
            {
                quick_start_returns_to_settings.set(current_mode == ActiveWindowMode::Settings);
            }
            window_mounted.set(true);
            window_mode.set(ActiveWindowMode::QuickNote);
            window_focus_tick.update(|n| *n = n.wrapping_add(1));
        }
    };
    let leave_quick_start = move || {
        window_mode.set(if quick_start_returns_to_settings.get_untracked() {
            ActiveWindowMode::Settings
        } else {
            ActiveWindowMode::Hidden
        });
        window_focus_tick.update(|n| *n = n.wrapping_add(1));
    };

    {
        let g_qr = Arc::clone(&g);
        on_quit_request(move || {
            trigger_clean_quit(&g_qr);
        });
    }
    {
        let open_reopen = open_or_focus_settings.clone();
        on_reopen(move || {
            open_reopen(false);
        });
    }

    #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
    {
        let tel_win = Arc::clone(&g.telemetry);
        effect(move || {
            let mode = window_mode.get();
            tel_win
                .window_open
                .store(mode == ActiveWindowMode::Settings, Ordering::Release);
            tel_win
                .quick_start_open
                .store(mode == ActiveWindowMode::QuickStart, Ordering::Release);
            tel_win
                .quick_note_open
                .store(mode == ActiveWindowMode::QuickNote, Ordering::Release);
        });
        let tel_form = Arc::clone(&g.telemetry);
        effect(move || {
            let form = form_sig.get();
            let snap = serde_json::json!({
                "auto_detect": form.draft.auto_detect,
                "retain_uploaded": form.draft.retain_uploaded,
                "preroll_secs": form.draft.preroll_secs,
                "end_grace_secs": form.draft.end_grace_secs,
                "chunk_secs": form.draft.chunk_secs,
                "capture_meeting_window_title": form.draft.capture_meeting_window_title,
                "custom_blacklist": form.draft.custom_blacklist,
                "meeting_whitelist": form.draft.meeting_whitelist,
                "auth_token_input_empty": form.draft.auth_token_input.is_empty(),
            });
            *tel_form
                .non_credential_form_snapshot
                .lock()
                .unwrap_or_else(|e| e.into_inner()) = Some(snap);
        });
    }

    let apply_flush_transition = move |transition: OutboxFlushTransition| match transition {
        OutboxFlushTransition::InProgress {
            display,
            from_tray,
            owns_bottom_bar,
        } => {
            let tone = feedback_tone_for_outbox_flush(display.tone);
            if should_update_bottom_bar_for_outbox_flush(
                owns_bottom_bar,
                feedback_source.get_untracked(),
            ) {
                set_feedback_tone(tone, FeedbackSource::OutboxFlush, Some(display.message));
            }
            if from_tray
                && status_sig.get_untracked().outbox_failed == 0
                && last_tray_error_source.get_untracked() == FeedbackSource::OutboxFlush
            {
                last_tray_error.set(None);
                last_tray_error_source.set(FeedbackSource::Other);
            }
        }
        OutboxFlushTransition::Finished {
            display,
            from_tray,
            owns_bottom_bar,
        } => {
            let tone = feedback_tone_for_outbox_flush(display.tone);
            if should_update_bottom_bar_for_outbox_flush(
                owns_bottom_bar,
                feedback_source.get_untracked(),
            ) {
                set_feedback_tone(
                    tone,
                    FeedbackSource::OutboxFlush,
                    Some(display.message.clone()),
                );
            }
            match outbox_flush_finish_tray_action(
                tone,
                from_tray,
                status_sig.get_untracked().outbox_failed,
                last_tray_error_source.get_untracked(),
            ) {
                OutboxTrayErrorAction::None => {}
                OutboxTrayErrorAction::Clear => {
                    last_tray_error.set(None);
                    last_tray_error_source.set(FeedbackSource::Other);
                }
                OutboxTrayErrorAction::RefreshWithoutNotify => {
                    last_tray_error.set(Some(display.message.clone()));
                }
                OutboxTrayErrorAction::Notify { id, is_warning } => {
                    last_tray_error_source.set(FeedbackSource::OutboxFlush);
                    last_tray_error.set(Some(display.message.clone()));
                    let t = locale_sig.get_untracked().t();
                    let title = if is_warning {
                        t.notification_tray_warning_title
                    } else {
                        t.notification_tray_error_title
                    };
                    drop(show_notification(Notification::new(
                        id,
                        title,
                        &display.message,
                    )));
                }
            }
        }
        OutboxFlushTransition::Cleared => {
            if feedback_source.get_untracked() == FeedbackSource::OutboxFlush {
                set_feedback_tone(FeedbackTone::Normal, FeedbackSource::Other, None);
            }
            if last_tray_error_source.get_untracked() == FeedbackSource::OutboxFlush {
                last_tray_error.set(None);
                last_tray_error_source.set(FeedbackSource::Other);
            }
        }
    };

    let trigger_outbox_flush = {
        let runtime_for_flush = g.runtime.clone();
        let host_for_flush = g.host.clone();
        move |from_tray: bool| {
            let st = status_sig.get_untracked();
            let locale = locale_sig.get_untracked();
            if !st.server_configured {
                if from_tray {
                    emit_feedback_with_source(
                        &host_for_flush,
                        true,
                        true,
                        FeedbackSource::OutboxFlush,
                        locale.t().outbox_no_server_hint,
                    );
                } else {
                    set_feedback_with_source(
                        true,
                        FeedbackSource::OutboxFlush,
                        Some(locale.t().outbox_no_server_hint.to_owned()),
                    );
                }
                return;
            }
            if st.outbox_pending == 0 {
                if st.outbox_failed > 0 {
                    let msg = locale.fmt_outbox_flush_remaining_failed(0, 0, st.outbox_failed);
                    if from_tray {
                        emit_feedback_with_tone(
                            &host_for_flush,
                            FeedbackTone::Warning,
                            true,
                            FeedbackSource::OutboxFlush,
                            msg,
                        );
                    } else {
                        set_feedback_tone(
                            FeedbackTone::Warning,
                            FeedbackSource::OutboxFlush,
                            Some(msg),
                        );
                    }
                    return;
                }
                let msg = locale.t().feedback_outbox_nothing_pending;
                if from_tray {
                    emit_feedback_with_source(
                        &host_for_flush,
                        false,
                        true,
                        FeedbackSource::OutboxFlush,
                        msg,
                    );
                } else {
                    set_feedback_with_source(
                        false,
                        FeedbackSource::OutboxFlush,
                        Some(msg.to_owned()),
                    );
                }
                return;
            }
            let mut started_id = None;
            flush_ui_sig.update(|f| {
                started_id = f.begin_request(from_tray);
            });
            if let Some(display) = flush_ui_sig.get_untracked().display_for(locale, &st) {
                set_feedback_tone(
                    feedback_tone_for_outbox_flush(display.tone),
                    FeedbackSource::OutboxFlush,
                    Some(display.message),
                );
            }
            if from_tray
                && st.outbox_failed == 0
                && last_tray_error_source.get_untracked() == FeedbackSource::OutboxFlush
            {
                last_tray_error.set(None);
                last_tray_error_source.set(FeedbackSource::Other);
            }
            let Some(ui_request_id) = started_id else {
                return;
            };
            let runtime = runtime_for_flush.clone();
            let host = host_for_flush.clone();
            let _ = thread::spawn(move || match runtime.request_outbox_flush() {
                Ok(trigger_seq) => emit_outbox_flush_accepted(&host, ui_request_id, trigger_seq),
                Err(err) => emit_outbox_flush_failed(&host, ui_request_id, format!("{err:#}")),
            });
        }
    };

    let trigger_retry_failed_outbox = {
        let runtime_for_retry = g.runtime.clone();
        let host_for_retry = g.host.clone();
        move |from_tray: bool| {
            let st = status_sig.get_untracked();
            let locale = locale_sig.get_untracked();
            if !st.server_configured {
                if from_tray {
                    emit_feedback_with_source(
                        &host_for_retry,
                        true,
                        true,
                        FeedbackSource::OutboxFlush,
                        locale.t().outbox_no_server_hint,
                    );
                } else {
                    set_feedback_with_source(
                        true,
                        FeedbackSource::OutboxFlush,
                        Some(locale.t().outbox_no_server_hint.to_owned()),
                    );
                }
                return;
            }
            if st.outbox_failed == 0 {
                let msg = locale.t().feedback_no_failed_uploads;
                if from_tray {
                    emit_feedback_with_source(
                        &host_for_retry,
                        false,
                        true,
                        FeedbackSource::OutboxFlush,
                        msg,
                    );
                } else {
                    set_feedback_with_source(
                        false,
                        FeedbackSource::OutboxFlush,
                        Some(msg.to_owned()),
                    );
                }
                return;
            }
            let mut started_id = None;
            flush_ui_sig.update(|f| {
                started_id = f.begin_request(from_tray);
            });
            set_feedback_tone(
                FeedbackTone::Normal,
                FeedbackSource::OutboxFlush,
                Some(locale.t().feedback_retrying_failed_uploads.to_owned()),
            );
            let Some(ui_request_id) = started_id else {
                return;
            };
            let runtime = runtime_for_retry.clone();
            let host = host_for_retry.clone();
            let _ = thread::spawn(move || match runtime.retry_failed_outbox() {
                Ok(outcome) => {
                    if let Some(trigger_seq) = outcome.trigger_seq {
                        emit_outbox_flush_accepted(&host, ui_request_id, trigger_seq);
                    } else {
                        emit_outbox_flush_failed(
                            &host,
                            ui_request_id,
                            locale.t().feedback_no_failed_uploads.to_owned(),
                        );
                    }
                }
                Err(err) => emit_outbox_flush_failed(&host, ui_request_id, format!("{err:#}")),
            });
        }
    };

    {
        let g_sync = Arc::clone(&g);
        let last_config_rev: Rc<RefCell<u64>> = Rc::new(RefCell::new(initial_config_revision));
        on_host_event("status_update", move |val| {
            if let Ok(json_val) = serde_json::to_value(val)
                && let Ok(snap) = serde_json::from_value::<RuntimeStatusSnapshot>(json_val)
            {
                status_sig.set(snap.clone());
                reconcile_conn_test_context();

                let mut prev_rev = last_config_rev.borrow_mut();
                if snap.config_revision != *prev_rev {
                    *prev_rev = snap.config_revision;
                    if window_mode.get_untracked() == ActiveWindowMode::Settings
                        && !form_sig.get_untracked().is_save_in_flight()
                    {
                        let res = RecorderConfig::load_locked(&g_sync.data_dir);
                        let mut refreshed = false;
                        form_sig.update(|f| {
                            refreshed = f.merge_external_non_credential_reload(res);
                        });
                        if refreshed
                            && feedback_tone.get_untracked() == FeedbackTone::Normal
                            && feedback_source.get_untracked() != FeedbackSource::OutboxFlush
                        {
                            set_feedback(
                                false,
                                false,
                                Some(
                                    locale_sig
                                        .get_untracked()
                                        .t()
                                        .feedback_external_config_refreshed
                                        .to_owned(),
                                ),
                            );
                        }
                    }
                }
                drop(prev_rev);

                let locale = locale_sig.get_untracked();
                let mut transition = None;
                flush_ui_sig.update(|f| {
                    transition = f.reconcile_status(&snap, locale);
                });
                if let Some(tr) = transition {
                    apply_flush_transition(tr);
                }
            }
        });
    }

    on_host_event("outbox_flush_result", move |val| {
        if let Ok(json_val) = serde_json::to_value(val)
            && let Some(ui_request_id) = json_val.get("ui_request_id").and_then(|v| v.as_u64())
        {
            let ok = json_val.get("ok").and_then(|v| v.as_bool()).unwrap_or(false);
            let locale = locale_sig.get_untracked();
            let mut transition = None;
            if ok {
                let trigger_seq = json_val
                    .get("trigger_seq")
                    .and_then(|v| v.as_u64())
                    .unwrap_or(0);
                let current_status = status_sig.get_untracked();
                flush_ui_sig.update(|f| {
                    transition =
                        f.on_request_accepted(ui_request_id, trigger_seq, &current_status, locale);
                });
            } else if let Some(err) = json_val.get("error").and_then(|v| v.as_str()) {
                flush_ui_sig.update(|f| {
                    transition = f.on_request_failed(ui_request_id, err.to_owned(), locale);
                });
            }
            if let Some(tr) = transition {
                apply_flush_transition(tr);
            }
        }
    });

    {
        // Only clear a start/stop/missing-mic error once the recorder enters a status that
        // supersedes it (e.g. a start that timed out behind a macOS permission prompt and then
        // began recording, or a missing-mic error cleared when capture availability recovers),
        // leaving save, upload, and sealing errors intact.
        let initial_snap = status_sig.get_untracked();
        let initial_mic_unavail = initial_snap.is_microphone_unavailable();
        let last_observed: Rc<RefCell<(String, bool)>> =
            Rc::new(RefCell::new((initial_snap.state, initial_mic_unavail)));
        effect(move || {
            let snap = status_sig.get();
            let next_state = snap.state.clone();
            let next_mic_unavail = snap.is_microphone_unavailable();
            let mut prev = last_observed.borrow_mut();
            if prev.0 != next_state || prev.1 != next_mic_unavail {
                *prev = (next_state.clone(), next_mic_unavail);
                if last_tray_error.get_untracked().is_some()
                    && feedback_superseded_by_status(
                        last_tray_error_source.get_untracked(),
                        &next_state,
                        next_mic_unavail,
                    )
                {
                    last_tray_error.set(None);
                    last_tray_error_source.set(FeedbackSource::Other);
                }
                let tone = feedback_tone.get_untracked();
                let source = feedback_source.get_untracked();
                if feedback_should_clear_on_status_change(
                    tone,
                    source,
                    &next_state,
                    next_mic_unavail,
                ) {
                    set_feedback(false, false, None);
                }
            }
        });
    }

    effect(move || {
        let has_field_errors =
            form_sig.get().draft.field_errors(locale_sig.get()).count() > 0;
        if !has_field_errors
            && feedback_tone.get_untracked() == FeedbackTone::Error
            && feedback_source.get_untracked() == FeedbackSource::Validation
        {
            set_feedback(false, false, None);
        }
    });

    let alert_notifier: Rc<RefCell<PlatformAlertNotifierState>> =
        Rc::new(RefCell::new(PlatformAlertNotifierState::default()));
    {
        let alert_notifier_effect = Rc::clone(&alert_notifier);
        effect(move || {
            let status = status_sig.get();
            if let Some(alert) = alert_notifier_effect.borrow_mut().observe(&status) {
                let (title, message) = localized_alert_display_for_status(
                    &alert,
                    &status,
                    locale_sig.get_untracked(),
                );
                drop(show_notification(Notification::new(
                    "heard-platform-alert",
                    title,
                    message,
                )));
            }
        });
    }

    let summary_notifier: Rc<RefCell<SummaryReadyNotifierState>> =
        Rc::new(RefCell::new(SummaryReadyNotifierState::default()));
    {
        let summary_notifier_effect = Rc::clone(&summary_notifier);
        let runtime_summary = g.runtime.clone();
        #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
        let tel_summary = Arc::clone(&g.telemetry);
        effect(move || {
            let status = status_sig.get();
            if let Some(ev) = summary_notifier_effect.borrow_mut().observe(&status) {
                let locale = locale_sig.get_untracked();
                drop(show_notification(Notification::new(
                    "heard-summary-ready",
                    locale.t().notification_summary_ready_title,
                    locale.fmt_notification_summary_ready_body(&ev.title),
                )));
                #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
                {
                    *tel_summary
                        .last_summary_notified_session
                        .lock()
                        .unwrap_or_else(|e| e.into_inner()) = Some(ev.session_id.clone());
                }
                runtime_summary.mark_summary_notified(ev.session_id);
            }
        });
    }

    let echo_tip_notifier: Rc<RefCell<EchoTipNotifierState>> =
        Rc::new(RefCell::new(EchoTipNotifierState::default()));
    {
        let echo_tip_notifier_effect = Rc::clone(&echo_tip_notifier);
        let runtime_echo = g.runtime.clone();
        effect(move || {
            let status = status_sig.get();
            if let Some(ev) = echo_tip_notifier_effect.borrow_mut().observe(&status) {
                let locale = locale_sig.get_untracked();
                drop(show_notification(Notification::new(
                    "heard-echo-headphone-tip",
                    locale.t().echo_tip_title,
                    locale.t().echo_tip_message,
                )));
                active_echo_tip.set(Some(ev.clone()));
                if should_surface_echo_tip_in_bottom_bar(
                    feedback_tone.get_untracked(),
                    feedback_source.get_untracked(),
                    flush_ui_sig.get_untracked().is_active(),
                    conn_test_sig.get_untracked().is_testing(),
                    revert_confirm.get_untracked(),
                ) {
                    set_feedback_tone(
                        FeedbackTone::Warning,
                        FeedbackSource::EchoTip,
                        Some(locale.t().echo_tip_message.to_owned()),
                    );
                }
                runtime_echo.mark_echo_tip_notified(ev.session_id);
            }
        });
    }

    on_host_event("ui_feedback", move |val| {
        if let Ok(json_val) = serde_json::to_value(val) {
            let tone = FeedbackTone::from_json(&json_val);
            let from_tray = json_val
                .get("from_tray")
                .and_then(|v| v.as_bool())
                .unwrap_or(false);
            let source = json_val
                .get("source")
                .and_then(|v| v.as_str())
                .map(FeedbackSource::from_str)
                .unwrap_or(FeedbackSource::Other);
            if let Some(msg) = json_val.get("message").and_then(|v| v.as_str()) {
                set_feedback_tone(tone, source, Some(msg.to_owned()));
                match tray_feedback_effect(tone, from_tray) {
                    TrayFeedbackEffect::None => {}
                    TrayFeedbackEffect::Clear => {
                        last_tray_error.set(None);
                        last_tray_error_source.set(FeedbackSource::Other);
                    }
                    TrayFeedbackEffect::Notify { id, is_warning } => {
                        last_tray_error_source.set(source);
                        last_tray_error.set(Some(msg.to_owned()));
                        let t = locale_sig.get_untracked().t();
                        let title = if is_warning {
                            t.notification_tray_warning_title
                        } else {
                            t.notification_tray_error_title
                        };
                        drop(show_notification(Notification::new(id, title, msg)));
                    }
                }
            }
        }
    });

    on_host_event("sync_auto_detect", move |val| {
        if let Ok(json_val) = serde_json::to_value(val)
            && let Some(enabled) = json_val.get("auto_detect").and_then(|v| v.as_bool())
        {
            form_sig.update(|f| f.sync_auto_detect(enabled));
        }
    });

    {
        let g_sd = Arc::clone(&g);
        let refresh_li_after_save = trigger_local_infer_refresh.clone();
        on_host_event("save_done", move |val| {
            let Ok(json_val) = serde_json::to_value(val) else {
                return;
            };
            let Some(seq) = json_val.get("save_seq").and_then(|r| r.as_u64()) else {
                return;
            };
            let warnings: Vec<ConfigApplyWarning> = json_val
                .get("warnings")
                .cloned()
                .and_then(|w| serde_json::from_value(w).ok())
                .unwrap_or_default();
            let res = RecorderConfig::load_locked(&g_sd.data_dir);
            let mut outcome = SaveDoneOutcome::Ignored;
            form_sig.update(|f| {
                outcome = f.apply_save_done(seq, res);
            });
            reconcile_conn_test_context();
            if matches!(outcome, SaveDoneOutcome::Ignored) {
                return;
            }
            let mut merged_warnings = carried_save_warnings.get_untracked();
            merge_config_apply_warnings(&mut merged_warnings, &warnings);
            let locale = locale_sig.get_untracked();
            match outcome {
                SaveDoneOutcome::Ignored => {}
                SaveDoneOutcome::Idle => {
                    carried_save_warnings.set(Vec::new());
                    if merged_warnings.is_empty() {
                        set_feedback(
                            false,
                            false,
                            Some(locale.t().feedback_settings_saved.to_owned()),
                        );
                    } else {
                        set_feedback_tone(
                            FeedbackTone::Warning,
                            warnings_feedback_source(&merged_warnings),
                            Some(locale.fmt_save_committed_with_warnings(&merged_warnings)),
                        );
                    }
                    if window_mode.get_untracked() == ActiveWindowMode::Settings {
                        refresh_li_after_save(false);
                    }
                }
                SaveDoneOutcome::DispatchNext {
                    seq: next_seq,
                    delta: next_delta,
                    locale: next_locale,
                } => {
                    if next_delta.touches_credentials() {
                        invalidate_conn_test();
                    }
                    if merged_warnings.is_empty() {
                        set_feedback(
                            false,
                            false,
                            Some(next_locale.t().feedback_saving_settings.to_owned()),
                        );
                    } else {
                        set_feedback_tone(
                            FeedbackTone::Warning,
                            warnings_feedback_source(&merged_warnings),
                            Some(
                                next_locale
                                    .fmt_save_committed_with_warnings_and_next(&merged_warnings),
                            ),
                        );
                    }
                    carried_save_warnings.set(merged_warnings);
                    spawn_settings_save(
                        g_sd.runtime.clone(),
                        g_sd.host.clone(),
                        next_seq,
                        *next_delta,
                        next_locale,
                    );
                }
                SaveDoneOutcome::QueuedValidationFailed {
                    error,
                    has_field_errors,
                } => {
                    carried_save_warnings.set(Vec::new());
                    if has_field_errors {
                        advanced_open.set(true);
                    }
                    let msg = if merged_warnings.is_empty() {
                        error
                    } else {
                        locale.fmt_prior_save_warned_and_followup_error(&merged_warnings, &error)
                    };
                    set_feedback_with_source(
                        true,
                        if has_field_errors {
                            FeedbackSource::Validation
                        } else {
                            FeedbackSource::Other
                        },
                        Some(msg),
                    );
                }
                SaveDoneOutcome::ReceiptReloadFailed {
                    error,
                    had_queued_save,
                } => {
                    carried_save_warnings.set(Vec::new());
                    set_feedback_with_source(
                        true,
                        FeedbackSource::Other,
                        Some(locale.fmt_save_receipt_reload_failed(
                            &error,
                            had_queued_save,
                            &merged_warnings,
                        )),
                    );
                }
            }
        });
    }

    on_host_event("save_failed", move |val| {
        let Ok(json_val) = serde_json::to_value(val) else {
            return;
        };
        let Some(seq) = json_val.get("save_seq").and_then(|r| r.as_u64()) else {
            return;
        };
        let err_msg = json_val
            .get("error")
            .and_then(|v| v.as_str())
            .map(str::to_owned);
        let mut discarded = false;
        form_sig.update(|f| {
            discarded = f.discard_failed_save(seq);
        });
        if discarded {
            let prior_warnings = carried_save_warnings.get_untracked();
            carried_save_warnings.set(Vec::new());
            if let Some(msg) = err_msg {
                let locale = locale_sig.get_untracked();
                let final_msg = if prior_warnings.is_empty() {
                    msg
                } else {
                    locale.fmt_prior_save_warned_and_followup_error(&prior_warnings, &msg)
                };
                set_feedback(true, false, Some(final_msg));
            }
        }
    });

    on_host_event("clear_quick_draft", move |val| {
        if let Some(target) = val.as_str() {
            match target {
                "dialog" => quick_dialog_draft_sig.set(QuickStartDraft::default()),
                "settings" => settings_quick_draft_sig.set(QuickStartDraft::default()),
                _ => {}
            }
        }
    });

    on_host_event("installed_apps_loaded", move |val| {
        if let Ok(json_val) = serde_json::to_value(val)
            && let Ok(apps) = serde_json::from_value::<Vec<InstalledApp>>(json_val)
        {
            installed_apps_sig.set(apps);
        }
        installed_apps_loaded_once.set(true);
        installed_apps_loading.set(false);
    });

    {
        let refresh_li_on_conn = trigger_local_infer_refresh.clone();
        on_host_event("connection_test_done", move |val| {
            if let Ok(json_val) = serde_json::to_value(val)
                && let Some(seq) = json_val.get("seq").and_then(|v| v.as_u64())
                && let Some(report_val) = json_val.get("report").cloned()
                && let Ok(report) = serde_json::from_value::<ServerConnectionReport>(report_val)
            {
                let current_ctx = ProbeContext::from_state(
                    &form_sig.get_untracked(),
                    &status_sig.get_untracked(),
                );
                let locale = locale_sig.get_untracked();
                let mut finished = None;
                conn_test_sig.update(|st| {
                    finished = st.finish(seq, &current_ctx, &report, locale);
                });
                if let Some(display) = finished {
                    local_infer_sig.update(|st| {
                        st.apply_connection_report(&current_ctx, &report);
                    });
                    if report.is_connected()
                        && report
                            .capabilities
                            .as_ref()
                            .is_some_and(|c| c.local_infer.is_none())
                    {
                        refresh_li_on_conn(false);
                    }
                    set_feedback(
                        display.tone == ConnectionTestTone::Error,
                        true,
                        Some(display.message),
                    );
                }
            }
        });
    }

    on_host_event("local_infer_ops_done", move |val| {
        if let Ok(json_val) = serde_json::to_value(val)
            && let Some(seq) = json_val.get("seq").and_then(|v| v.as_u64())
            && let Some(report_val) = json_val.get("report").cloned()
            && let Ok(report) = serde_json::from_value::<ServerOpsReport>(report_val)
        {
            let current_ctx =
                ProbeContext::from_state(&form_sig.get_untracked(), &status_sig.get_untracked());
            local_infer_sig.update(|st| {
                st.finish_refresh(seq, &current_ctx, &report);
            });
        }
    });

    {
        let refresh_li_tick = trigger_local_infer_refresh.clone();
        on_host_event("local_infer_poll_tick", move |_| {
            if window_mode.get_untracked() == ActiveWindowMode::Settings {
                refresh_li_tick(false);
            }
        });
    }

    {
        let g_cmd = Arc::clone(&g);
        let open_for_cmd = open_or_focus_settings.clone();
        #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
        let open_note_for_cmd = open_quick_note.clone();
        on_host_event("desktop_cmd", move |val| {
            if let Some(cmd) = val.as_str() {
                match cmd {
                    "quit" => {
                        trigger_clean_quit(&g_cmd);
                    }
                    "final_quit" => {
                        nsh_quit();
                    }
                    "focus_settings" => {
                        open_for_cmd(false);
                    }
                    #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
                    "open_settings" => {
                        open_for_cmd(false);
                    }
                    #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
                    "close_settings" => {
                        if window_mode.get_untracked() == ActiveWindowMode::Settings {
                            window_mode.set(ActiveWindowMode::Hidden);
                        }
                    }
                    #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
                    "open_quick_start" => {
                        open_quick_start();
                    }
                    #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
                    "open_quick_note" => {
                        open_note_for_cmd();
                    }
                    #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
                    "close_quick_start" => {
                        if matches!(
                            window_mode.get_untracked(),
                            ActiveWindowMode::QuickStart | ActiveWindowMode::QuickNote
                        ) {
                            window_mode.set(ActiveWindowMode::Hidden);
                        }
                    }
                    #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
                    "toggle_advanced" => {
                        advanced_open.set(!advanced_open.get());
                    }
                    _ => {}
                }
            }
        });
    }

    {
        let g_rec = Arc::clone(&g);
        let g_ad = Arc::clone(&g);
        let trigger_flush_tray = trigger_outbox_flush.clone();
        let trigger_retry_failed_tray = trigger_retry_failed_outbox.clone();
        let open_note_tray = open_quick_note.clone();
        let g_retry_tray = Arc::clone(&g);
        let g_quit = Arc::clone(&g);
        let open_set = open_or_focus_settings.clone();
        let open_alert = open_or_focus_settings.clone();

        mount_tray(
            status_sig,
            settings_visible,
            last_tray_error,
            locale_sig,
            Rc::new(TrayActions {
                on_toggle_recording: Box::new(move |is_rec| {
                    let runtime = g_rec.runtime.clone();
                    let host = g_rec.host.clone();
                    let locale = locale_sig.get_untracked();
                    let _ = thread::spawn(move || {
                        if is_rec {
                            match runtime.stop() {
                                Ok(Some(_)) => {
                                    emit_feedback(
                                        &host,
                                        false,
                                        true,
                                        locale.t().feedback_recording_stopped,
                                    );
                                }
                                Ok(None) => {
                                    emit_feedback(
                                        &host,
                                        false,
                                        true,
                                        locale.t().feedback_recording_stopped,
                                    );
                                }
                                Err(err) => {
                                    let err_raw = format!("{err:#}");
                                    emit_feedback_with_source(
                                        &host,
                                        true,
                                        true,
                                        stop_error_feedback_source(&err_raw),
                                        locale.fmt_stop_failed(&err_raw),
                                    );
                                }
                            }
                        } else {
                            match runtime.start(None, Vec::new()) {
                                Ok(_) => {
                                    emit_feedback(
                                        &host,
                                        false,
                                        true,
                                        locale.t().feedback_recording_started,
                                    );
                                }
                                Err(err) => {
                                    let err_raw = format!("{err:#}");
                                    emit_feedback_with_source(
                                        &host,
                                        true,
                                        true,
                                        start_error_feedback_source(&err_raw),
                                        locale.fmt_start_failed(&err_raw),
                                    );
                                }
                            }
                        }
                    });
                }),
                on_open_quick_start: Box::new(move || {
                    open_quick_start();
                }),
                on_open_quick_note: Box::new(move || {
                    open_note_tray();
                }),
                on_toggle_auto_detect: Box::new(move |next| {
                    spawn_set_auto_detect(
                        g_ad.runtime.clone(),
                        g_ad.host.clone(),
                        next,
                        true,
                        locale_sig.get_untracked(),
                    );
                }),
                on_flush_outbox: Box::new(move || {
                    trigger_flush_tray(true);
                }),
                on_retry_failed_outbox: Box::new(move || {
                    trigger_retry_failed_tray(true);
                }),
                on_open_latest_summary: Box::new({
                    let host_sum = g.host.clone();
                    move |server_url, session_id| {
                        let locale = locale_sig.get_untracked();
                        match open_session_detail_url(&server_url, &session_id) {
                            Ok(()) => emit_feedback(
                                &host_sum,
                                false,
                                true,
                                locale.t().feedback_opened_session_summary,
                            ),
                            Err(err) => emit_feedback(
                                &host_sum,
                                true,
                                true,
                                locale.fmt_open_web_console_failed(&err),
                            ),
                        }
                    }
                }),
                on_open_web_console: Box::new({
                    let host_web = g.host.clone();
                    move || {
                        let locale = locale_sig.get_untracked();
                        let status = status_sig.get_untracked();
                        let Some(normalized_url) = validated_web_console_url_for_status(&status)
                        else {
                            emit_feedback(
                                &host_web,
                                true,
                                true,
                                locale.t().feedback_configure_valid_url_before_console,
                            );
                            return;
                        };
                        match open_http_url(&normalized_url) {
                            Ok(()) => emit_feedback(
                                &host_web,
                                false,
                                true,
                                locale.t().feedback_opened_web_console,
                            ),
                            Err(err) => emit_feedback(
                                &host_web,
                                true,
                                true,
                                locale.fmt_open_web_console_failed(&err),
                            ),
                        }
                    }
                }),
                on_toggle_settings: Box::new(move || {
                    if window_mode.get_untracked() == ActiveWindowMode::Settings {
                        window_mode.set(ActiveWindowMode::Hidden);
                    } else {
                        open_set(false);
                    }
                }),
                on_open_alert_details: Box::new(move || {
                    open_alert(false);
                }),
                on_retry_capture: Box::new(move || {
                    spawn_retry_capture(
                        g_retry_tray.runtime.clone(),
                        g_retry_tray.host.clone(),
                        true,
                        locale_sig.get_untracked(),
                    );
                }),
                on_dismiss_tray_error: Box::new(move || {
                    last_tray_error.set(None);
                    last_tray_error_source.set(FeedbackSource::Other);
                }),
                on_quit: Box::new(move || {
                    trigger_clean_quit(&g_quit);
                }),
            }),
        );
    }

    {
        let g_cleanup = Arc::clone(&g);
        cleanup(move || {
            set_tray(None);
            g_cleanup.runtime.shutdown_and_join();
        });
    }

    let g_win = Arc::clone(&g);
    let alert_notifier_win = Rc::clone(&alert_notifier);
    let open_reload_btn = open_or_focus_settings.clone();
    let scan_apps_win = trigger_installed_apps_scan.clone();
    let apply_lang_win = apply_language_pref.clone();
    let trigger_flush_win = trigger_outbox_flush.clone();
    let trigger_retry_failed_win = trigger_retry_failed_outbox.clone();
    let trigger_li_refresh_win = trigger_local_infer_refresh.clone();
    let heard_window: Window = app_window()
        .id("settings")
        .title(move || {
            let t = locale_sig.get().t();
            match window_mode.get() {
                ActiveWindowMode::QuickStart => t.window_title_quick_start.to_owned(),
                ActiveWindowMode::QuickNote => t.window_title_quick_note.to_owned(),
                ActiveWindowMode::Settings | ActiveWindowMode::Hidden => {
                    t.window_title_settings.to_owned()
                }
            }
        })
        .default_size(size(
            px(DEFAULT_SETTINGS_SIZE.0),
            px(DEFAULT_SETTINGS_SIZE.1),
        ))
        .attributes(hide_on_close_attrs())
        .open(window_mounted)
        .on_close_press(move |_| {
            if matches!(
                window_mode.get_untracked(),
                ActiveWindowMode::QuickStart | ActiveWindowMode::QuickNote
            ) {
                leave_quick_start();
            } else {
                window_mode.set(ActiveWindowMode::Hidden);
            }
        })
        .content(move || {
            let win = current_window();
            #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
            let tel_vis = Arc::clone(&g_win.telemetry);
            let settings_placement: Rc<RefCell<SettingsPlacementMemory>> =
                Rc::new(RefCell::new(SettingsPlacementMemory::default()));
            {
                let win_state = win.clone();
                let placement_obs = Rc::clone(&settings_placement);
                effect(move || {
                    if let Some(state) = win_state.state() {
                        placement_obs.borrow_mut().observe_window_state(state);
                    }
                });
            }
            effect(move || {
                let _ = window_focus_tick.get();
                match window_mode.get() {
                    ActiveWindowMode::Hidden => {
                        win.hide();
                        form_sig.update(SettingsFormState::clear_ephemeral_token_edits);
                        invalidate_conn_test();
                    }
                    ActiveWindowMode::Settings => {
                        let current_state = nsh_core::element::untracked(|| win.state());
                        if let Some(cmd) = settings_placement
                            .borrow_mut()
                            .restore_settings(current_state)
                        {
                            cmd.apply(&win);
                        }
                        win.focus();
                        #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
                        {
                            let tel = Arc::clone(&tel_vis);
                            if let Some(t0) = tel
                                .open_started_at
                                .lock()
                                .unwrap_or_else(|e| e.into_inner())
                                .take()
                            {
                                let elapsed_ms = t0.elapsed().as_secs_f64() * 1000.0;
                                *tel.last_open_latency_ms
                                    .lock()
                                    .unwrap_or_else(|e| e.into_inner()) = Some(elapsed_ms);
                                let n = tel.ready_count.fetch_add(1, Ordering::AcqRel) + 1;
                                eprintln!(
                                    "heard-desktop: settings_window_ready open_ms={:.2} ready_count={}",
                                    elapsed_ms, n
                                );
                            } else {
                                tel.ready_count.fetch_add(1, Ordering::AcqRel);
                            }
                        }
                    }
                    ActiveWindowMode::QuickStart | ActiveWindowMode::QuickNote => {
                        let current_state = nsh_core::element::untracked(|| win.state());
                        if let Some(cmd) = settings_placement
                            .borrow_mut()
                            .enter_quick_start(current_state)
                        {
                            cmd.apply(&win);
                        }
                        win.focus();
                    }
                }
            });

            let g_qs = Arc::clone(&g_win);
            let g_qn = Arc::clone(&g_win);
            let g_settings = Arc::clone(&g_win);
            let alert_notifier_settings = Rc::clone(&alert_notifier_win);
            let open_reload_settings = open_reload_btn.clone();
            let scan_apps_settings = scan_apps_win.clone();
            let apply_lang_settings = apply_lang_win.clone();
            let trigger_flush_settings_outer = trigger_flush_win.clone();
            let trigger_retry_failed_settings_outer = trigger_retry_failed_win.clone();
            let trigger_li_refresh_outer = trigger_li_refresh_win.clone();

            view()
                .flex_1()
                .child(when(
                    move || window_mode.get() == ActiveWindowMode::QuickStart,
                    move || {
                        let g_go = Arc::clone(&g_qs);
                        view()
                            .flex_1()
                            .p(px(24.0))
                            .gap(px(12.0))
                            .bg(move || theme().background)
                            .child(
                                text(move || locale_sig.get().t().quick_start_heading)
                                    .text_size(px(16.0))
                                    .font_weight(FontWeight::SEMIBOLD)
                                    .text_color(move || theme().foreground),
                            )
                            .child(
                                text(move || locale_sig.get().t().quick_start_desc)
                                    .text_size(px(12.0))
                                    .text_color(move || theme().muted_foreground),
                            )
                            .child(
                                view()
                                    .gap(px(4.0))
                                    .child(
                                        text(move || locale_sig.get().t().meeting_title_optional)
                                            .text_size(px(12.0))
                                            .text_color(move || theme().foreground),
                                    )
                                    .child(
                                        styled_input(
                                            move || quick_dialog_draft_sig.get().title_hint,
                                            move |next| {
                                                quick_dialog_draft_sig
                                                    .update(|d| d.title_hint = next.to_owned());
                                            },
                                            move || locale_sig.get().t().meeting_title_placeholder,
                                            false,
                                        )
                                        .readonly(move || {
                                            TrayPresentation::from_status(
                                                &status_sig.get(),
                                                locale_sig.get(),
                                            )
                                            .is_recording
                                        }),
                                    ),
                            )
                            .child(
                                view()
                                    .gap(px(4.0))
                                    .child(
                                        text(move || locale_sig.get().t().tags_optional)
                                            .text_size(px(12.0))
                                            .text_color(move || theme().foreground),
                                    )
                                    .child(
                                        styled_input(
                                            move || quick_dialog_draft_sig.get().tags_input,
                                            move |next| {
                                                quick_dialog_draft_sig
                                                    .update(|d| d.tags_input = next.to_owned());
                                            },
                                            move || locale_sig.get().t().tags_placeholder,
                                            false,
                                        )
                                        .readonly(move || {
                                            TrayPresentation::from_status(
                                                &status_sig.get(),
                                                locale_sig.get(),
                                            )
                                            .is_recording
                                        }),
                                    ),
                            )
                            .child(when(
                                move || {
                                    TrayPresentation::from_status(
                                        &status_sig.get(),
                                        locale_sig.get(),
                                    )
                                    .is_recording
                                },
                                move || hint_text(move || locale_sig.get().t().manual_inputs_locked),
                            ))
                            .child(
                                view()
                                    .flex_row()
                                    .justify_end()
                                    .gap(px(8.0))
                                    .pt(px(8.0))
                                    .child(secondary_button(
                                        move || locale_sig.get().t().cancel,
                                        move || {
                                            quick_dialog_draft_sig
                                                .set(QuickStartDraft::default());
                                            leave_quick_start();
                                        },
                                    ))
                                    .child(
                                        button()
                                            .on_press(move || {
                                                let locale = locale_sig.get_untracked();
                                                if TrayPresentation::from_status(
                                                    &status_sig.get_untracked(),
                                                    locale,
                                                )
                                                .is_recording
                                                {
                                                    return;
                                                }
                                                let (title_hint, tags) = quick_dialog_draft_sig
                                                    .get()
                                                    .into_start_args();
                                                leave_quick_start();
                                                let runtime = g_go.runtime.clone();
                                                let host = g_go.host.clone();
                                                let _ = thread::spawn(move || {
                                                    match runtime.start(title_hint, tags) {
                                                        Ok(_) => {
                                                            emit_clear_quick_draft(&host, "dialog");
                                                            emit_feedback(
                                                                &host,
                                                                false,
                                                                true,
                                                                locale.t().feedback_recording_started,
                                                            );
                                                        }
                                                        Err(err) => {
                                                            let err_raw = format!("{err:#}");
                                                            emit_feedback_with_source(
                                                                &host,
                                                                true,
                                                                true,
                                                                start_error_feedback_source(&err_raw),
                                                                locale.fmt_start_failed(&err_raw),
                                                            );
                                                        }
                                                    }
                                                });
                                            })
                                            .px(px(14.0))
                                            .py(px(6.0))
                                            .rounded(px(6.0))
                                            .bg(move || theme().primary)
                                            .opacity(move || {
                                                if TrayPresentation::from_status(
                                                    &status_sig.get(),
                                                    locale_sig.get(),
                                                )
                                                .is_recording
                                                {
                                                    0.45_f32
                                                } else {
                                                    1.0_f32
                                                }
                                            })
                                            .child(
                                                text(move || {
                                                    locale_sig.get().t().tray_start_recording
                                                })
                                                .text_size(px(12.0))
                                                .font_weight(FontWeight::MEDIUM)
                                                .text_color(move || theme().primary_foreground),
                                            ),
                                    ),
                            )
                    },
                ))
                .child(when(
                    move || window_mode.get() == ActiveWindowMode::QuickNote,
                    move || {
                        let g_note = Arc::clone(&g_qn);
                        view()
                            .flex_1()
                            .p(px(24.0))
                            .gap(px(12.0))
                            .bg(move || theme().background)
                            .child(
                                text(move || {
                                    let t = locale_sig.get().t();
                                    let is_rec = status_sig
                                        .get()
                                        .recent_session
                                        .as_ref()
                                        .is_some_and(|r| r.is_recording);
                                    if is_rec {
                                        t.quick_note_heading_current
                                    } else {
                                        t.quick_note_heading_recent
                                    }
                                })
                                .text_size(px(16.0))
                                .font_weight(FontWeight::SEMIBOLD)
                                .text_color(move || theme().foreground),
                            )
                            .child(
                                text(move || {
                                    let t = locale_sig.get().t();
                                    let is_remote = status_sig
                                        .get()
                                        .recent_session
                                        .as_ref()
                                        .is_some_and(|r| r.server_session_id.is_some());
                                    if is_remote {
                                        t.quick_note_desc_remote
                                    } else {
                                        t.quick_note_desc_local
                                    }
                                })
                                .text_size(px(12.0))
                                .text_color(move || theme().muted_foreground),
                            )
                            .child(
                                view()
                                    .gap(px(4.0))
                                    .child(
                                        text(move || locale_sig.get().t().meeting_title_optional)
                                            .text_size(px(12.0))
                                            .text_color(move || theme().foreground),
                                    )
                                    .child(styled_input(
                                        move || quick_note_draft_sig.get().title_hint,
                                        move |next| {
                                            quick_note_draft_sig
                                                .update(|d| d.title_hint = next.to_owned());
                                        },
                                        move || locale_sig.get().t().meeting_title_placeholder,
                                        false,
                                    )),
                            )
                            .child(
                                view()
                                    .gap(px(4.0))
                                    .child(
                                        text(move || locale_sig.get().t().tags_optional)
                                            .text_size(px(12.0))
                                            .text_color(move || theme().foreground),
                                    )
                                    .child(styled_input(
                                        move || quick_note_draft_sig.get().tags_input,
                                        move |next| {
                                            quick_note_draft_sig
                                                .update(|d| d.tags_input = next.to_owned());
                                        },
                                        move || locale_sig.get().t().tags_placeholder,
                                        false,
                                    )),
                            )
                            .child(
                                view()
                                    .flex_row()
                                    .justify_end()
                                    .gap(px(8.0))
                                    .pt(px(8.0))
                                    .child(secondary_button(
                                        move || locale_sig.get().t().cancel,
                                        move || {
                                            leave_quick_start();
                                        },
                                    ))
                                    .child(
                                        button()
                                            .on_press(move || {
                                                let locale = locale_sig.get_untracked();
                                                let (title_hint, tags) = quick_note_draft_sig
                                                    .get()
                                                    .into_quick_note_args();
                                                let target_sid =
                                                    quick_note_target_sid.get_untracked();
                                                leave_quick_start();
                                                let runtime = g_note.runtime.clone();
                                                let host = g_note.host.clone();
                                                let _ = thread::spawn(move || {
                                                    match runtime.update_session_metadata(
                                                        target_sid,
                                                        title_hint,
                                                        Some(tags),
                                                    ) {
                                                        Ok(outcome) => {
                                                            let msg = if outcome.target
                                                                == SessionMetadataUpdateTarget::RemoteServer
                                                            {
                                                                locale
                                                                    .t()
                                                                    .feedback_quick_note_saved_remote
                                                            } else {
                                                                locale
                                                                    .t()
                                                                    .feedback_quick_note_saved_local
                                                            };
                                                            emit_feedback(&host, false, true, msg);
                                                        }
                                                        Err(err) => {
                                                            emit_feedback(
                                                                &host,
                                                                true,
                                                                true,
                                                                locale.fmt_quick_note_failed(
                                                                    &format!("{err:#}"),
                                                                ),
                                                            );
                                                        }
                                                    }
                                                });
                                            })
                                            .px(px(14.0))
                                            .py(px(6.0))
                                            .rounded(px(6.0))
                                            .bg(move || theme().primary)
                                            .child(
                                                text(move || {
                                                    locale_sig.get().t().quick_note_save_btn
                                                })
                                                .text_size(px(12.0))
                                                .font_weight(FontWeight::MEDIUM)
                                                .text_color(move || theme().primary_foreground),
                                            ),
                                    ),
                            )
                    },
                ))
                .child(when(
                    move || {
                        !matches!(
                            window_mode.get(),
                            ActiveWindowMode::QuickStart | ActiveWindowMode::QuickNote
                        )
                    },
                    move || {
                        let g_save = Arc::clone(&g_settings);
                        let g_test_btn = Arc::clone(&g_settings);
                        let g_rec_btn = Arc::clone(&g_settings);
                        let trigger_flush_settings = trigger_flush_settings_outer.clone();
                        let trigger_retry_failed_settings =
                            trigger_retry_failed_settings_outer.clone();
                        let trigger_li_refresh_btn = trigger_li_refresh_outer.clone();
                        let local_infer_pres_sig = computed(move || {
                            local_infer_sig.get().presentation(
                                &form_sig.get(),
                                &status_sig.get(),
                                locale_sig.get(),
                            )
                        });
                        let g_tcc_btn = Arc::clone(&g_settings);
                        let g_dismiss = Arc::clone(&g_settings);
                        let alert_notifier_dismiss = Rc::clone(&alert_notifier_settings);
                        let g_retry_banner = Arc::clone(&g_settings);
                        let g_retry_setup = Arc::clone(&g_settings);
                        let g_retry_auto = Arc::clone(&g_settings);
                        let g_retry_perm = Arc::clone(&g_settings);
                        let g_dir_btn = Arc::clone(&g_settings);
                        let reload_on_err = open_reload_settings.clone();
                        let revert_reload = open_reload_settings.clone();
                        let refresh_apps_btn = scan_apps_settings.clone();
                        let apply_lang_auto = apply_lang_settings.clone();
                        let apply_lang_zh = apply_lang_settings.clone();
                        let apply_lang_en = apply_lang_settings.clone();
                        let g_stop_btn = Arc::clone(&g_settings);

                        let onboarding_state =
                            move || OnboardingChecklistState::from_status(&status_sig.get());
                        let server_done = move || onboarding_state().server_done;
                        let mic_done = move || onboarding_state().mic_done;
                        let mic_denied = move || onboarding_state().mic_denied;
                        let auto_done = move || onboarding_state().auto_done;

                        let set_auto_detect_now = {
                            let g_ad = Arc::clone(&g_settings);
                            move |next: bool| {
                                spawn_set_auto_detect(
                                    g_ad.runtime.clone(),
                                    g_ad.host.clone(),
                                    next,
                                    false,
                                    locale_sig.get_untracked(),
                                );
                            }
                        };
                        let set_auto_setup = set_auto_detect_now.clone();
                        let set_auto_card = set_auto_detect_now.clone();

                        // Asks macOS for the microphone the first time; once the user has answered,
                        // only System Settings can change it.
                        let request_mic = {
                            let g_m = Arc::clone(&g_settings);
                            move || {
                                let never_asked = status_sig
                                    .get_untracked()
                                    .macos_tcc
                                    .is_some_and(|t| t.microphone_status == "Not Determined");
                                if !never_asked {
                                    let pane =
                                        missing_mic_settings_pane(&status_sig.get_untracked());
                                    if let Err(err) = open_system_settings(pane) {
                                        set_feedback(true, false, Some(format!("{err:#}")));
                                    }
                                    return;
                                }
                                let runtime = g_m.runtime.clone();
                                let host = g_m.host.clone();
                                let locale = locale_sig.get_untracked();
                                request_microphone_access(move |granted| {
                                    let _ = thread::spawn(move || match runtime.refresh_tcc() {
                                        Ok(_) => {
                                            if granted {
                                                emit_feedback(
                                                    &host,
                                                    false,
                                                    false,
                                                    locale.t().feedback_tcc_refreshed,
                                                );
                                            } else {
                                                emit_feedback(
                                                    &host,
                                                    true,
                                                    false,
                                                    locale.t().feedback_mic_denied_hint,
                                                );
                                            }
                                        }
                                        Err(err) => emit_feedback(
                                            &host,
                                            true,
                                            false,
                                            locale.fmt_tcc_refresh_failed(&format!("{err:#}")),
                                        ),
                                    });
                                });
                            }
                        };
                        let request_mic_setup = request_mic.clone();
                        let request_mic_perm = request_mic.clone();

                        let do_save = move || {
                            let locale = locale_sig.get_untracked();
                            revert_confirm.set(false);
                            let mut request_res = Ok(SaveRequest::NothingToSave);
                            form_sig.update(|f| {
                                request_res = f.request_save(locale);
                            });
                            let (save_seq, delta) = match request_res {
                                Ok(SaveRequest::Dispatch { seq, delta }) => (seq, delta),
                                Ok(SaveRequest::NothingToSave) => {
                                    set_feedback(
                                        false,
                                        false,
                                        Some(locale.t().nothing_to_save.to_owned()),
                                    );
                                    return;
                                }
                                Ok(SaveRequest::AlreadyInFlight) => {
                                    set_feedback(
                                        false,
                                        false,
                                        Some(locale.t().feedback_saving_settings.to_owned()),
                                    );
                                    return;
                                }
                                Ok(SaveRequest::Queued) => {
                                    set_feedback(
                                        false,
                                        false,
                                        Some(locale.t().feedback_save_queued.to_owned()),
                                    );
                                    return;
                                }
                                Err(err_msg) => {
                                    let has_field_errors = form_sig
                                        .with_untracked(|f| f.draft.field_errors(locale).count())
                                        > 0;
                                    if has_field_errors {
                                        advanced_open.set(true);
                                    }
                                    set_feedback_with_source(
                                        true,
                                        if has_field_errors {
                                            FeedbackSource::Validation
                                        } else {
                                            FeedbackSource::Other
                                        },
                                        Some(err_msg),
                                    );
                                    return;
                                }
                            };

                            if delta.touches_credentials() {
                                invalidate_conn_test();
                            }
                            carried_save_warnings.set(Vec::new());
                            set_feedback(
                                false,
                                false,
                                Some(locale.t().feedback_saving_settings.to_owned()),
                            );
                            spawn_settings_save(
                                g_save.runtime.clone(),
                                g_save.host.clone(),
                                save_seq,
                                *delta,
                                locale,
                            );
                        };

                        view()
                .flex_1()
                .bg(move || theme().background)
                .child(
                    scroll()
                        .flex_1()
                        .child(
                            view()
                                .p(px(14.0))
                                .gap(px(10.0))
                        .child(
                            view()
                                .flex_row()
                                .justify_between()
                                .items_center()
                                .gap(px(12.0))
                                .child(
                                    view()
                                        .flex_1()
                                        .gap(px(2.0))
                                        .child(
                                            text(move || locale_sig.get().t().settings_heading)
                                                .text_size(px(16.0))
                                                .font_weight(FontWeight::SEMIBOLD)
                                                .text_color(move || theme().foreground),
                                        )
                                        .child(hint_text(move || {
                                            locale_sig.get().t().settings_subtitle
                                        })),
                                )
                                .child(
                                    view()
                                        .flex_row()
                                        .items_center()
                                        .gap(px(8.0))
                                        .child(
                                    text(move || {
                                        TrayPresentation::from_status(
                                            &status_sig.get(),
                                            locale_sig.get(),
                                        )
                                        .badge_text
                                    })
                                    .px(px(10.0))
                                    .py(px(3.5))
                                    .rounded(px(999.0))
                                    .border_1()
                                    .border_color(move || {
                                        match TrayPresentation::from_status(
                                            &status_sig.get(),
                                            locale_sig.get(),
                                        )
                                        .badge_tone
                                        {
                                            StatusTone::Recording => theme().destructive,
                                            StatusTone::Warning => rgb(0xd97706).into(),
                                            StatusTone::Standby | StatusTone::Idle => {
                                                theme().primary
                                            }
                                        }
                                    })
                                    .text_size(px(11.0))
                                    .font_weight(FontWeight::SEMIBOLD)
                                    .text_color(move || theme().foreground))
                                        .child(when(
                                            move || {
                                                TrayPresentation::from_status(
                                                    &status_sig.get(),
                                                    locale_sig.get(),
                                                )
                                                .is_recording
                                            },
                                            move || {
                                                let g_s = Arc::clone(&g_stop_btn);
                                                button()
                                                    .on_press(move || {
                                                        let runtime = g_s.runtime.clone();
                                                        let host = g_s.host.clone();
                                                        let locale = locale_sig.get_untracked();
                                                        let _ = thread::spawn(move || match runtime.stop() {
                                                            Ok(_) => emit_feedback(
                                                                &host,
                                                                false,
                                                                false,
                                                                locale.t().feedback_recording_stopped,
                                                            ),
                                                            Err(err) => {
                                                                let err_raw = format!("{err:#}");
                                                                emit_feedback_with_source(
                                                                    &host,
                                                                    true,
                                                                    false,
                                                                    stop_error_feedback_source(
                                                                        &err_raw,
                                                                    ),
                                                                    locale
                                                                        .fmt_stop_failed(&err_raw),
                                                                );
                                                            }
                                                        });
                                                    })
                                                    .px(px(10.0))
                                                    .py(px(4.0))
                                                    .rounded(px(6.0))
                                                    .bg(move || theme().destructive)
                                                    .child(
                                                        text(move || locale_sig.get().t().tray_stop_recording)
                                                            .text_size(px(11.5))
                                                            .font_weight(FontWeight::MEDIUM)
                                                            .text_color(move || theme().primary_foreground),
                                                    )
                                            },
                                        )),
                                ),
                        )
                        .child(when(
                            move || form_sig.get().baseline.load_error.is_some(),
                            move || {
                                let reload_btn = reload_on_err.clone();
                                view()
                                    .p(px(12.0))
                                    .gap(px(6.0))
                                    .rounded(px(8.0))
                                    .border_1()
                                    .border_color(move || theme().destructive)
                                    .bg(move || theme().card)
                                    .child(
                                        view()
                                            .flex_row()
                                            .justify_between()
                                            .items_center()
                                            .child(
                                                text(move || {
                                                    locale_sig.get().t().config_load_error_banner
                                                })
                                                .text_size(px(12.0))
                                                .font_weight(FontWeight::SEMIBOLD)
                                                .text_color(move || theme().destructive),
                                            )
                                            .child(secondary_button(
                                                move || locale_sig.get().t().reload,
                                                move || {
                                                    reload_btn(true);
                                                },
                                            )),
                                    )
                                    .child(
                                        text(move || {
                                            form_sig
                                                .get()
                                                .baseline
                                                .load_error
                                                .unwrap_or_default()
                                        })
                                        .text_size(px(11.5))
                                        .text_color(move || theme().foreground),
                                    )
                            },
                        ))
                        .child(when(
                            move || !status_sig.get().alerts.is_empty(),
                            move || {
                                let g_d = Arc::clone(&g_dismiss);
                                let notifier_d = Rc::clone(&alert_notifier_dismiss);
                                let g_rb = Arc::clone(&g_retry_banner);
                                view()
                                    .p(px(12.0))
                                    .gap(px(6.0))
                                    .rounded(px(8.0))
                                    .border_1()
                                    .border_color(move || rgb(0xd97706))
                                    .bg(move || theme().card)
                                    .child(
                                        view()
                                            .flex_row()
                                            .justify_between()
                                            .items_center()
                                            .child(
                                                text(move || {
                                                    let locale = locale_sig.get();
                                                    let status = status_sig.get();
                                                    primary_alert(&status.alerts)
                                                        .map(|a| {
                                                            format!(
                                                                "⚠ {}",
                                                                localized_alert_display_for_status(
                                                                    a, &status, locale
                                                                )
                                                                .0
                                                            )
                                                        })
                                                        .unwrap_or_default()
                                                })
                                                .text_size(px(12.0))
                                                .font_weight(FontWeight::SEMIBOLD)
                                                .text_color(move || rgb(0xd97706)),
                                            )
                                            .child(secondary_button(
                                                move || locale_sig.get().t().dismiss,
                                                move || {
                                                    notifier_d
                                                        .borrow_mut()
                                                        .mark_dismissed(&status_sig.get_untracked());
                                                    g_d.runtime.dismiss_alerts();
                                                },
                                            )),
                                    )
                                    .child(
                                        text(move || {
                                            let locale = locale_sig.get();
                                            let status = status_sig.get();
                                            primary_alert(&status.alerts)
                                                .map(|a| {
                                                    localized_alert_display_for_status(
                                                        a, &status, locale,
                                                    )
                                                    .1
                                                })
                                                .unwrap_or_default()
                                        })
                                        .text_size(px(11.5))
                                        .text_color(move || theme().foreground),
                                    )
                                    .child(when(
                                        move || {
                                            primary_alert(&status_sig.get().alerts).is_some_and(
                                                |a| {
                                                    a.kind
                                                        == PlatformAlertKind::MicrophoneUnavailable
                                                },
                                            )
                                        },
                                        move || {
                                            let g_retry = Arc::clone(&g_rb);
                                            view()
                                                .flex_row()
                                                .items_center()
                                                .gap(px(6.0))
                                                .pt(px(2.0))
                                                .child(secondary_button(
                                                    move || {
                                                        let t = locale_sig.get().t();
                                                        if status_sig.get().macos_tcc.is_none() {
                                                            t.btn_windows_sound_settings
                                                        } else {
                                                            t.btn_mic_privacy
                                                        }
                                                    },
                                                    move || {
                                                        let pane = missing_mic_settings_pane(
                                                            &status_sig.get_untracked(),
                                                        );
                                                        if let Err(err) = open_system_settings(pane)
                                                        {
                                                            set_feedback(
                                                                true,
                                                                false,
                                                                Some(format!("{err:#}")),
                                                            );
                                                        }
                                                    },
                                                ))
                                                .child(when(
                                                    move || status_sig.get().macos_tcc.is_none(),
                                                    move || {
                                                        secondary_button(
                                                            move || {
                                                                locale_sig.get().t().btn_mic_privacy
                                                            },
                                                            move || {
                                                                if let Err(err) =
                                                                    open_system_settings(
                                                                        SystemSettingsPane::Microphone,
                                                                    )
                                                                {
                                                                    set_feedback(
                                                                        true,
                                                                        false,
                                                                        Some(format!("{err:#}")),
                                                                    );
                                                                }
                                                            },
                                                        )
                                                    },
                                                ))
                                                .child(secondary_button(
                                                    move || locale_sig.get().t().btn_retry,
                                                    move || {
                                                        spawn_retry_capture(
                                                            g_retry.runtime.clone(),
                                                            g_retry.host.clone(),
                                                            false,
                                                            locale_sig.get_untracked(),
                                                        );
                                                    },
                                                ))
                                        },
                                    ))
                            },
                        ))
                        .child(when(
                            move || active_echo_tip.get().is_some(),
                            move || {
                                view()
                                    .p(px(12.0))
                                    .gap(px(4.0))
                                    .rounded(px(8.0))
                                    .border_1()
                                    .border_color(move || theme().border)
                                    .bg(move || theme().card)
                                    .child(
                                        view()
                                            .flex_row()
                                            .justify_between()
                                            .items_center()
                                            .child(
                                                text(move || {
                                                    locale_sig.get().t().echo_tip_title
                                                })
                                                .text_size(px(12.0))
                                                .font_weight(FontWeight::SEMIBOLD)
                                                .text_color(move || theme().foreground),
                                            )
                                            .child(secondary_button(
                                                move || locale_sig.get().t().dismiss,
                                                move || {
                                                    active_echo_tip.set(None);
                                                    if feedback_source.get_untracked()
                                                        == FeedbackSource::EchoTip
                                                    {
                                                        set_feedback_tone(
                                                            FeedbackTone::Normal,
                                                            FeedbackSource::Other,
                                                            None,
                                                        );
                                                    }
                                                },
                                            )),
                                    )
                                    .child(
                                        text(move || {
                                            locale_sig.get().t().echo_tip_message
                                        })
                                        .text_size(px(11.5))
                                        .text_color(move || theme().foreground),
                                    )
                                    .child(
                                        text(move || {
                                            let locale = locale_sig.get();
                                            active_echo_tip
                                                .get()
                                                .map(|ev| {
                                                    locale.fmt_echo_tip_detail(
                                                        &ev.title,
                                                        ev.echo_segments_removed,
                                                        ev.echo_bleed_ratio,
                                                    )
                                                })
                                                .unwrap_or_default()
                                        })
                                        .text_size(px(11.0))
                                        .text_color(move || theme().muted_foreground),
                                    )
                            },
                        ))
                        .child(when(
                            move || !onboarding_state().is_complete(),
                            move || {
                                let req_setup = request_mic_setup.clone();
                                let auto_setup = set_auto_setup.clone();
                                let g_rs = Arc::clone(&g_retry_setup);
                                card()
                                    .border_color(move || theme().primary)
                                    .child(
                                        text(move || locale_sig.get().t().setup_heading)
                                            .text_size(px(13.0))
                                            .font_weight(FontWeight::SEMIBOLD)
                                            .text_color(move || theme().foreground),
                                    )
                                    .child(setup_step(
                                        || "1",
                                        move || locale_sig.get().t().setup_step_server,
                                        move || locale_sig.get().t().setup_step_server_desc,
                                        server_done,
                                    ))
                                    .child(when(
                                        move || {
                                            status_sig.get().macos_tcc.is_some()
                                                || onboarding_state().mic_unavailable
                                        },
                                        move || {
                                            let req_setup = req_setup.clone();
                                            let g_retry_step = Arc::clone(&g_rs);
                                            setup_step(
                                                || "2",
                                                move || {
                                                    let t = locale_sig.get().t();
                                                    if onboarding_state().mic_unavailable {
                                                        t.setup_step_mic_unavailable
                                                    } else {
                                                        t.setup_step_mic
                                                    }
                                                },
                                                move || {
                                                    let t = locale_sig.get().t();
                                                    if onboarding_state().mic_unavailable {
                                                        t.setup_step_mic_unavailable_desc
                                                    } else {
                                                        t.setup_step_mic_desc
                                                    }
                                                },
                                                mic_done,
                                            )
                                            .child(when(
                                                move || !mic_done(),
                                                move || {
                                                    let req = req_setup.clone();
                                                    let g_retry = Arc::clone(&g_retry_step);
                                                    view()
                                                        .flex_row()
                                                        .items_center()
                                                        .gap(px(6.0))
                                                        .child(secondary_button(
                                                            move || {
                                                                let t = locale_sig.get().t();
                                                                if onboarding_state().mic_unavailable
                                                                    && status_sig
                                                                        .get()
                                                                        .macos_tcc
                                                                        .is_none()
                                                                {
                                                                    t.btn_windows_sound_settings
                                                                } else if onboarding_state()
                                                                    .mic_unavailable
                                                                    || mic_denied()
                                                                {
                                                                    t.btn_mic_privacy
                                                                } else {
                                                                    t.btn_allow_mic
                                                                }
                                                            },
                                                            req,
                                                        ))
                                                        .child(when(
                                                            move || {
                                                                onboarding_state().mic_unavailable
                                                            },
                                                            move || {
                                                                let g_r = Arc::clone(&g_retry);
                                                                secondary_button(
                                                                    move || {
                                                                        locale_sig.get().t().btn_retry
                                                                    },
                                                                    move || {
                                                                        spawn_retry_capture(
                                                                            g_r.runtime.clone(),
                                                                            g_r.host.clone(),
                                                                            false,
                                                                            locale_sig
                                                                                .get_untracked(),
                                                                        );
                                                                    },
                                                                )
                                                            },
                                                        ))
                                                },
                                            ))
                                        },
                                    ))
                                    .child(
                                        setup_step(
                                            move || {
                                                if status_sig.get().macos_tcc.is_some()
                                                    || onboarding_state().mic_unavailable
                                                {
                                                    "3"
                                                } else {
                                                    "2"
                                                }
                                            },
                                            move || locale_sig.get().t().setup_step_auto,
                                            move || {
                                                onboarding_auto_step_desc(
                                                    &status_sig.get(),
                                                    locale_sig.get(),
                                                )
                                            },
                                            auto_done,
                                        )
                                        .child(when(
                                            move || !auto_done(),
                                            move || {
                                                let turn_on = auto_setup.clone();
                                                secondary_button(
                                                    move || locale_sig.get().t().btn_turn_on,
                                                    move || turn_on(true),
                                                )
                                            },
                                        )),
                                    )
                            },
                        ))
                        .child(
                            card()
                                .child(section_title(move || {
                                    locale_sig.get().t().section_recording_auto_detect
                                }))
                                .child(
                                    switch()
                                        .checked(move || status_sig.get().auto_detect)
                                        .on_change(move |&v: &bool| set_auto_card(v))
                                        .flex_row()
                                        .items_center()
                                        .gap(px(8.0))
                                        .track_class("w-9 rounded-full bg-muted p-0.5 checked:bg-primary")
                                        .thumb_class("size-4 rounded-full bg-background checked:translate-x-4")
                                        .child(
                                            text(move || locale_sig.get().t().auto_detect_meetings)
                                                .text_size(px(13.0))
                                                .font_weight(FontWeight::MEDIUM)
                                                .text_color(move || theme().foreground),
                                        ),
                                )
                                .child(
                                    text(move || {
                                        auto_detect_card_presentation(
                                            &status_sig.get(),
                                            locale_sig.get(),
                                        )
                                        .description
                                    })
                                    .text_size(px(11.5))
                                    .text_color(move || {
                                        if auto_detect_card_presentation(
                                            &status_sig.get(),
                                            locale_sig.get(),
                                        )
                                        .is_warning
                                        {
                                            rgb(0xd97706).into()
                                        } else {
                                            theme().muted_foreground
                                        }
                                    }),
                                )
                                .child(
                                    view()
                                        .pt(px(6.0))
                                        .gap(px(4.0))
                                        .child(
                                            switch()
                                                .checked(move || {
                                                    form_sig
                                                        .get()
                                                        .draft
                                                        .capture_meeting_window_title
                                                })
                                                .on_change(move |&v: &bool| {
                                                    form_sig.update(|f| {
                                                        f.edit_capture_meeting_window_title(v)
                                                    });
                                                })
                                                .flex_row()
                                                .items_center()
                                                .gap(px(8.0))
                                                .track_class(
                                                    "w-9 rounded-full bg-muted p-0.5 checked:bg-primary",
                                                )
                                                .thumb_class(
                                                    "size-4 rounded-full bg-background checked:translate-x-4",
                                                )
                                                .child(
                                                    text(move || {
                                                        locale_sig
                                                            .get()
                                                            .t()
                                                            .capture_meeting_window_title_label
                                                    })
                                                    .text_size(px(12.0))
                                                    .text_color(move || theme().foreground),
                                                ),
                                        )
                                        .child(hint_text(move || {
                                            locale_sig
                                                .get()
                                                .t()
                                                .capture_meeting_window_title_hint
                                        })),
                                )
                                .child(when(
                                    move || {
                                        auto_detect_card_presentation(
                                            &status_sig.get(),
                                            locale_sig.get(),
                                        )
                                        .show_mic_recovery_actions
                                    },
                                    move || {
                                        let g_ra = Arc::clone(&g_retry_auto);
                                        view()
                                            .flex_row()
                                            .items_center()
                                            .gap(px(6.0))
                                            .pt(px(2.0))
                                            .child(secondary_button(
                                                move || {
                                                    let t = locale_sig.get().t();
                                                    if status_sig.get().macos_tcc.is_none() {
                                                        t.btn_windows_sound_settings
                                                    } else {
                                                        t.btn_mic_privacy
                                                    }
                                                },
                                                move || {
                                                    let pane = missing_mic_settings_pane(
                                                        &status_sig.get_untracked(),
                                                    );
                                                    if let Err(err) = open_system_settings(pane) {
                                                        set_feedback(
                                                            true,
                                                            false,
                                                            Some(format!("{err:#}")),
                                                        );
                                                    }
                                                },
                                            ))
                                            .child(when(
                                                move || status_sig.get().macos_tcc.is_none(),
                                                move || {
                                                    secondary_button(
                                                        move || {
                                                            locale_sig.get().t().btn_mic_privacy
                                                        },
                                                        move || {
                                                            if let Err(err) = open_system_settings(
                                                                SystemSettingsPane::Microphone,
                                                            ) {
                                                                set_feedback(
                                                                    true,
                                                                    false,
                                                                    Some(format!("{err:#}")),
                                                                );
                                                            }
                                                        },
                                                    )
                                                },
                                            ))
                                            .child(secondary_button(
                                                move || locale_sig.get().t().btn_retry,
                                                move || {
                                                    spawn_retry_capture(
                                                        g_ra.runtime.clone(),
                                                        g_ra.host.clone(),
                                                        false,
                                                        locale_sig.get_untracked(),
                                                    );
                                                },
                                            ))
                                    },
                                )),
                        )
                        .child(
                            view()
                                .flex_row()
                                .gap(px(12.0))
                                .child(
                                    card()
                                        .flex_1()
                                        .child(section_title(move || {
                                            locale_sig.get().t().section_server_upload
                                        }))
                                        .child(
                                            text(move || {
                                                let t = locale_sig.get().t();
                                                if status_sig.get().server_url_override_active {
                                                    t.server_url_cli_override
                                                } else {
                                                    t.server_url
                                                }
                                            })
                                            .text_size(px(12.0))
                                            .text_color(move || theme().foreground),
                                        )
                                        .child(styled_input(
                                            move || form_sig.get().draft.server_url,
                                            move |next| {
                                                form_sig
                                                    .update(|f| f.edit_server_url(next.to_owned()));
                                                invalidate_conn_test();
                                            },
                                            || DEFAULT_SERVER_URL,
                                            false,
                                        ))
                                        .child(
                                            view()
                                                .flex_row()
                                                .justify_between()
                                                .items_center()
                                                .child(
                                                    text(move || {
                                                        let st = status_sig.get();
                                                        let draft = form_sig.get().draft;
                                                        let loopback_discovered =
                                                            draft_uses_discovered_loopback_token(
                                                                &draft, &st,
                                                            );
                                                        draft.token_status_label_with_loopback(
                                                            st.auth_token_override_active,
                                                            loopback_discovered,
                                                            locale_sig.get(),
                                                        )
                                                    })
                                                    .text_size(px(12.0))
                                                    .text_color(move || theme().foreground),
                                                )
                                                .child(when(
                                                    move || {
                                                        let d = form_sig.get().draft;
                                                        d.auth_token_configured
                                                            && d.auth_token_input.trim().is_empty()
                                                    },
                                                    move || {
                                                        button()
                                                            .on_press(move || {
                                                                form_sig.update(
                                                                    SettingsFormState::toggle_clear_auth_token,
                                                                );
                                                                invalidate_conn_test();
                                                            })
                                                            .px(px(8.0))
                                                            .py(px(2.0))
                                                            .rounded(px(4.0))
                                                            .border_1()
                                                            .border_color(move || {
                                                                if form_sig
                                                                    .get()
                                                                    .draft
                                                                    .clear_auth_token
                                                                {
                                                                    theme().destructive
                                                                } else {
                                                                    theme().border
                                                                }
                                                            })
                                                            .child(
                                                                text(move || {
                                                                    let t = locale_sig.get().t();
                                                                    if form_sig
                                                                        .get()
                                                                        .draft
                                                                        .clear_auth_token
                                                                    {
                                                                        t.undo_clear
                                                                    } else {
                                                                        t.clear_token
                                                                    }
                                                                })
                                                                .text_size(px(11.0))
                                                                .text_color(move || {
                                                                    if form_sig
                                                                        .get()
                                                                        .draft
                                                                        .clear_auth_token
                                                                    {
                                                                        theme().destructive
                                                                    } else {
                                                                        theme().muted_foreground
                                                                    }
                                                                }),
                                                            )
                                                    },
                                                )),
                                        )
                                        .child(styled_input(
                                            move || form_sig.get().draft.auth_token_input,
                                            move |next| {
                                                form_sig.update(|f| {
                                                    f.edit_auth_token_input(next.to_owned())
                                                });
                                                invalidate_conn_test();
                                            },
                                            move || {
                                                let t = locale_sig.get().t();
                                                let st = status_sig.get();
                                                let draft = form_sig.get().draft;
                                                if draft.auth_token_configured
                                                    || st.auth_token_override_active
                                                {
                                                    t.auth_token_placeholder
                                                } else if draft_uses_discovered_loopback_token(
                                                    &draft, &st,
                                                ) {
                                                    t.auth_token_placeholder_loopback_discovered
                                                } else {
                                                    t.auth_token_placeholder_unset
                                                }
                                            },
                                            true,
                                        ))
                                        .child(
                                            switch()
                                                .checked(move || {
                                                    form_sig.get().draft.retain_uploaded
                                                })
                                                .on_change(move |&v: &bool| {
                                                    form_sig.update(|f| f.edit_retain_uploaded(v));
                                                })
                                                .flex_row()
                                                .items_center()
                                                .gap(px(8.0))
                                                .track_class("w-9 rounded-full bg-muted p-0.5 checked:bg-primary")
                                                .thumb_class("size-4 rounded-full bg-background checked:translate-x-4")
                                                .child(
                                                    text(move || {
                                                        locale_sig.get().t().retain_uploaded
                                                    })
                                                    .text_size(px(12.0))
                                                    .text_color(move || theme().foreground),
                                                ),
                                        )
                                        .child(when(
                                            move || conn_test_sig.get().has_display(),
                                            move || {
                                                text(move || {
                                                    conn_test_sig
                                                        .get()
                                                        .display_for(locale_sig.get())
                                                        .map(|d| d.message)
                                                        .unwrap_or_default()
                                                })
                                                .text_size(px(11.5))
                                                .text_color(move || {
                                                    match conn_test_sig
                                                        .get()
                                                        .display_for(locale_sig.get())
                                                        .map(|d| d.tone)
                                                    {
                                                        Some(ConnectionTestTone::Success) => {
                                                            rgb(0x16a34a).into()
                                                        }
                                                        Some(ConnectionTestTone::Error) => {
                                                            theme().destructive
                                                        }
                                                        _ => theme().muted_foreground,
                                                    }
                                                })
                                            },
                                        ))
                                        .child(
                                            view()
                                                .flex_row()
                                                .justify_end()
                                                .gap(px(6.0))
                                                .pt(px(4.0))
                                                .child(
                                                    button()
                                                        .disabled(move || {
                                                            conn_test_sig.get().is_testing()
                                                        })
                                                        .busy(move || {
                                                            conn_test_sig.get().is_testing()
                                                        })
                                                        .on_press(move || {
                                                            let locale = locale_sig.get_untracked();
                                                            let form = form_sig.get_untracked();
                                                            let status = status_sig.get_untracked();
                                                            let Some(raw_url) =
                                                                effective_server_url_for_ui(
                                                                    &form.draft, &status,
                                                                )
                                                            else {
                                                                set_feedback(
                                                                    true,
                                                                    true,
                                                                    Some(
                                                                        locale
                                                                            .t()
                                                                            .feedback_enter_server_url_before_test
                                                                            .to_owned(),
                                                                    ),
                                                                );
                                                                return;
                                                            };
                                                            let probe_ctx =
                                                                ProbeContext::from_state(
                                                                    &form, &status,
                                                                );
                                                            let mut started_seq = None;
                                                            conn_test_sig.update(|st| {
                                                                started_seq = st.begin(probe_ctx);
                                                            });
                                                            let Some(seq) = started_seq else {
                                                                return;
                                                            };
                                                            set_feedback(
                                                                false,
                                                                true,
                                                                Some(
                                                                    locale
                                                                        .t()
                                                                        .testing_connection
                                                                        .to_owned(),
                                                                ),
                                                            );
                                                            let token_action =
                                                                form.draft.token_action();
                                                            let runtime =
                                                                g_test_btn.runtime.clone();
                                                            let host = g_test_btn.host.clone();
                                                            let data_dir =
                                                                g_test_btn.data_dir.clone();
                                                            let _ = thread::spawn(move || {
                                                                let report = match token_action {
                                                                    TokenEditAction::KeepExisting => {
                                                                        runtime
                                                                            .test_server_connection(
                                                                                &raw_url, None,
                                                                            )
                                                                    }
                                                                    TokenEditAction::SetNew(tok) => {
                                                                        runtime
                                                                            .test_server_connection(
                                                                                &raw_url,
                                                                                Some(&tok),
                                                                            )
                                                                    }
                                                                    TokenEditAction::ClearExplicitly => {
                                                                        let discovered =
                                                                            resolve_clear_explicitly_probe_token(
                                                                                &raw_url, &data_dir,
                                                                            );
                                                                        probe_server_connection(
                                                                            &raw_url,
                                                                            discovered.as_deref(),
                                                                        )
                                                                    }
                                                                };
                                                                emit_connection_test_done(
                                                                    &host, seq, &report,
                                                                );
                                                            });
                                                        })
                                                        .px(px(10.0))
                                                        .py(px(5.0))
                                                        .rounded(px(6.0))
                                                        .border_1()
                                                        .border_color(move || theme().border)
                                                        .bg(move || theme().background)
                                                        .child(
                                                            text(move || {
                                                                let t = locale_sig.get().t();
                                                                if conn_test_sig.get().is_testing()
                                                                {
                                                                    t.testing_short
                                                                } else {
                                                                    t.test_connection
                                                                }
                                                            })
                                                            .text_size(px(12.0))
                                                            .text_color(move || {
                                                                if conn_test_sig.get().is_testing()
                                                                {
                                                                    theme().muted_foreground
                                                                } else {
                                                                    theme().foreground
                                                                }
                                                            }),
                                                        ),
                                                )
                                                .child(
                                                    button()
                                                        .disabled(move || {
                                                            validated_web_console_url_for_settings(
                                                                &form_sig.get().draft,
                                                                &status_sig.get(),
                                                            )
                                                            .is_none()
                                                        })
                                                        .on_press(move || {
                                                            let locale = locale_sig.get_untracked();
                                                            let draft =
                                                                form_sig.get_untracked().draft;
                                                            let status = status_sig.get_untracked();
                                                            let Some(normalized_url) =
                                                                validated_web_console_url_for_settings(
                                                                    &draft, &status,
                                                                )
                                                            else {
                                                                set_feedback(
                                                                    true,
                                                                    false,
                                                                    Some(
                                                                        locale
                                                                            .t()
                                                                            .feedback_enter_valid_url_before_console
                                                                            .to_owned(),
                                                                    ),
                                                                );
                                                                return;
                                                            };
                                                            match open_http_url(&normalized_url) {
                                                                Ok(()) => {
                                                                    set_feedback(
                                                                        false,
                                                                        false,
                                                                        Some(
                                                                            locale
                                                                                .t()
                                                                                .feedback_opened_web_console
                                                                                .to_owned(),
                                                                        ),
                                                                    );
                                                                }
                                                                Err(err) => {
                                                                    set_feedback(
                                                                        true,
                                                                        false,
                                                                        Some(
                                                                            locale
                                                                                .fmt_open_web_console_failed(
                                                                                    &err,
                                                                                ),
                                                                        ),
                                                                    );
                                                                }
                                                            }
                                                        })
                                                        .px(px(10.0))
                                                        .py(px(5.0))
                                                        .rounded(px(6.0))
                                                        .border_1()
                                                        .border_color(move || theme().border)
                                                        .bg(move || theme().background)
                                                        .child(
                                                            text(move || {
                                                                locale_sig.get().t().open_web_console
                                                            })
                                                            .text_size(px(12.0))
                                                            .text_color(move || {
                                                                if validated_web_console_url_for_settings(
                                                                    &form_sig.get().draft,
                                                                    &status_sig.get(),
                                                                )
                                                                .is_none()
                                                                {
                                                                    theme().muted_foreground
                                                                } else {
                                                                    theme().foreground
                                                                }
                                                            }),
                                                        ),
                                                ),
                                        )
                                        .child(when(
                                            move || {
                                                validated_web_console_url_for_settings(
                                                    &form_sig.get().draft,
                                                    &status_sig.get(),
                                                )
                                                .is_none()
                                            },
                                            move || {
                                                hint_text(move || {
                                                    locale_sig.get().t().web_console_needs_url
                                                })
                                            },
                                        )),
                                )
                                .child(
                                    card()
                                        .flex_1()
                                        .child(section_title(move || {
                                            locale_sig.get().t().section_outbox_runtime
                                        }))
                                        .child(kv_row(
                                            move || locale_sig.get().t().kv_recorder_state,
                                            move || {
                                                locale_sig
                                                    .get()
                                                    .fmt_recorder_state(&status_sig.get().state)
                                            },
                                        ))
                                        .child(kv_row(
                                            move || locale_sig.get().t().kv_active_app,
                                            move || {
                                                let locale = locale_sig.get();
                                                status_sig
                                                    .get()
                                                    .active_meeting_app
                                                    .map(|app| locale.fmt_active_meeting_app(&app))
                                                    .unwrap_or_else(|| "—".to_owned())
                                            },
                                        ))
                                        .child(kv_row(
                                            move || locale_sig.get().t().kv_outbox_pending,
                                            move || status_sig.get().outbox_pending.to_string(),
                                        ))
                                        .child(kv_row(
                                            move || locale_sig.get().t().kv_outbox_failed,
                                            move || status_sig.get().outbox_failed.to_string(),
                                        ))
                                        .child(kv_row(
                                            move || locale_sig.get().t().kv_background_sealing,
                                            move || {
                                                status_sig.get().background_sealing_count.to_string()
                                            },
                                        ))
                                        .child(when(
                                            move || status_sig.get().active_upload.is_some(),
                                            move || {
                                                kv_row(
                                                    move || locale_sig.get().t().kv_active_upload,
                                                    move || {
                                                        status_sig
                                                            .get()
                                                            .active_upload
                                                            .map(|u| {
                                                                format!(
                                                                    "{} · {}% ({} / {})",
                                                                    u.file_name,
                                                                    u.percent,
                                                                    format_bytes_human(u.bytes_sent),
                                                                    format_bytes_human(u.total_bytes),
                                                                )
                                                            })
                                                            .unwrap_or_else(|| "—".to_owned())
                                                    },
                                                )
                                            },
                                        ))
                                        .child(when(
                                            move || status_sig.get().outbox_last_error.is_some(),
                                            move || {
                                                kv_row(
                                                    move || {
                                                        locale_sig.get().t().kv_outbox_last_error
                                                    },
                                                    move || {
                                                        status_sig
                                                            .get()
                                                            .outbox_last_error
                                                            .unwrap_or_else(|| "—".to_owned())
                                                    },
                                                )
                                            },
                                        ))
                                        .child(when(
                                            move || !status_sig.get().recent_uploads.is_empty(),
                                            move || {
                                                kv_row(
                                                    move || locale_sig.get().t().kv_latest_upload,
                                                    move || {
                                                        let locale = locale_sig.get();
                                                        status_sig
                                                            .get()
                                                            .recent_uploads
                                                            .first()
                                                            .map(|r| {
                                                                let title = r
                                                                    .summary_title
                                                                    .as_deref()
                                                                    .or(r.title_hint.as_deref())
                                                                    .filter(|s| !s.trim().is_empty())
                                                                    .unwrap_or(&r.source_app);
                                                                locale.fmt_latest_upload_summary(
                                                                    title,
                                                                    &r.job_status,
                                                                    r.failed_stage.as_deref(),
                                                                )
                                                            })
                                                            .unwrap_or_else(|| "—".to_owned())
                                                    },
                                                )
                                            },
                                        ))
                                        .child(
                                            view()
                                                .flex_row()
                                                .justify_end()
                                                .gap(px(6.0))
                                                .pt(px(4.0))
                                                .child(when(
                                                    move || {
                                                        latest_ready_summary_for_status(
                                                            &status_sig.get(),
                                                        )
                                                        .is_some()
                                                    },
                                                    move || {
                                                        secondary_button(
                                                            move || {
                                                                locale_sig
                                                                    .get()
                                                                    .t()
                                                                    .open_latest_summary
                                                            },
                                                            move || {
                                                                let locale =
                                                                    locale_sig.get_untracked();
                                                                if let Some(ready) =
                                                                    latest_ready_summary_for_status(
                                                                        &status_sig.get_untracked(),
                                                                    )
                                                                {
                                                                    match open_session_detail_url(
                                                                        &ready.server_url,
                                                                        &ready.session_id,
                                                                    ) {
                                                                        Ok(()) => set_feedback(
                                                                            false,
                                                                            false,
                                                                            Some(
                                                                                locale
                                                                                    .t()
                                                                                    .feedback_opened_session_summary
                                                                                    .to_owned(),
                                                                            ),
                                                                        ),
                                                                        Err(err) => set_feedback(
                                                                            true,
                                                                            false,
                                                                            Some(
                                                                                locale
                                                                                    .fmt_open_web_console_failed(
                                                                                        &err,
                                                                                    ),
                                                                            ),
                                                                        ),
                                                                    }
                                                                }
                                                            },
                                                        )
                                                    },
                                                ))
                                                .child(when(
                                                    move || status_sig.get().outbox_failed > 0,
                                                    move || {
                                                        let retry_failed_btn =
                                                            trigger_retry_failed_settings.clone();
                                                        secondary_button(
                                                            move || {
                                                                locale_sig
                                                                    .get()
                                                                    .t()
                                                                    .retry_failed_uploads
                                                            },
                                                            move || {
                                                                retry_failed_btn(false);
                                                            },
                                                        )
                                                        .opacity(move || {
                                                            let st = status_sig.get();
                                                            if st.server_configured
                                                                && st.outbox_failed > 0
                                                                && !st.outbox_flushing
                                                            {
                                                                1.0_f32
                                                            } else {
                                                                0.45_f32
                                                            }
                                                        })
                                                    },
                                                ))
                                                .child(
                                                    secondary_button(
                                                        move || {
                                                            let t = locale_sig.get().t();
                                                            if flush_ui_sig
                                                                .get()
                                                                .should_show_uploading(
                                                                    &status_sig.get(),
                                                                )
                                                            {
                                                                t.flush_outbox_uploading
                                                            } else {
                                                                t.flush_outbox
                                                            }
                                                        },
                                                        {
                                                            let trigger_flush_btn =
                                                                trigger_flush_settings.clone();
                                                            move || {
                                                                trigger_flush_btn(false);
                                                            }
                                                        },
                                                    )
                                                    .opacity(move || {
                                                        if flush_ui_sig
                                                            .get()
                                                            .can_trigger_flush(&status_sig.get())
                                                        {
                                                            1.0_f32
                                                        } else {
                                                            0.45_f32
                                                        }
                                                    }),
                                                ),
                                        )
                                        .child(when(
                                            move || !status_sig.get().server_configured,
                                            move || {
                                                text(move || {
                                                    locale_sig.get().t().outbox_no_server_hint
                                                })
                                                .text_size(px(11.0))
                                                .text_color(move || rgb(0xd97706))
                                            },
                                        )),
                                ),
                        )
                        .child(render_local_infer_card(
                            local_infer_pres_sig,
                            locale_sig,
                            move || {
                                trigger_li_refresh_btn(true);
                            },
                            move || {
                                local_infer_sig.update(LocalInferPanelState::toggle_expanded);
                            },
                        ))
                        .child(
                            view()
                                .flex_row()
                                .gap(px(12.0))
                                .child(
                                    card()
                                        .flex_1()
                                        .child(section_title(move || {
                                            locale_sig.get().t().section_meeting_whitelist
                                        }))
                                        .child(hint_text(move || {
                                            locale_sig.get().t().whitelist_desc
                                        }))
                                        .child(
                                            switch()
                                                .checked(move || {
                                                    form_sig.get().draft.use_builtin_meeting_apps
                                                })
                                                .on_change(move |&v: &bool| {
                                                    form_sig.update(|f| {
                                                        f.edit_use_builtin_meeting_apps(v)
                                                    });
                                                })
                                                .flex_row()
                                                .items_center()
                                                .gap(px(8.0))
                                                .track_class("w-9 rounded-full bg-muted p-0.5 checked:bg-primary")
                                                .thumb_class("size-4 rounded-full bg-background checked:translate-x-4")
                                                .child(
                                                    text(move || {
                                                        let d = form_sig.get().draft;
                                                        locale_sig.get().fmt_builtin_meeting_switch(
                                                            d.active_builtin_meeting_count(),
                                                            SettingsDraft::builtin_meeting_count(),
                                                        )
                                                    })
                                                    .text_size(px(12.0))
                                                    .text_color(move || theme().foreground),
                                                ),
                                        )
                                        .child(
                                            button()
                                                .on_press(move || {
                                                    builtin_meeting_open
                                                        .set(!builtin_meeting_open.get());
                                                })
                                                .flex_row()
                                                .justify_between()
                                                .items_center()
                                                .px(px(8.0))
                                                .py(px(4.0))
                                                .rounded(px(6.0))
                                                .bg(move || theme().background)
                                                .border_1()
                                                .border_color(move || theme().border)
                                                .child(
                                                    text(move || {
                                                        let d = form_sig.get().draft;
                                                        let arrow = if builtin_meeting_open.get() {
                                                            "▾"
                                                        } else {
                                                            "▸"
                                                        };
                                                        locale_sig
                                                            .get()
                                                            .fmt_inspect_builtin_meeting(
                                                                arrow,
                                                                d.active_builtin_meeting_count(),
                                                                SettingsDraft::builtin_meeting_count(),
                                                            )
                                                    })
                                                    .text_size(px(11.5))
                                                    .text_color(move || theme().foreground),
                                                )
                                                .child(
                                                    text(move || {
                                                        let t = locale_sig.get().t();
                                                        if builtin_meeting_open.get() {
                                                            t.hide
                                                        } else {
                                                            t.show
                                                        }
                                                    })
                                                    .text_size(px(11.0))
                                                    .text_color(move || theme().primary),
                                                ),
                                        )
                                        .child(when(
                                            move || builtin_meeting_open.get(),
                                            move || {
                                                view()
                                                    .gap(px(4.0))
                                                    .child(styled_input(
                                                        move || builtin_meeting_search.get(),
                                                        move |next| {
                                                            builtin_meeting_search
                                                                .set(next.to_owned());
                                                        },
                                                        move || {
                                                            locale_sig
                                                                .get()
                                                                .t()
                                                                .filter_builtin_meeting_placeholder
                                                        },
                                                        false,
                                                    ))
                                                    .child(each(
                                                        move || {
                                                            filter_builtin_meeting_apps(
                                                                &builtin_meeting_search.get(),
                                                                locale_sig.get(),
                                                            )
                                                            .into_iter()
                                                            .map(|s| s.key.to_owned())
                                                            .collect::<Vec<String>>()
                                                        },
                                                        |k: &String| k.clone(),
                                                        move |key_sig, _idx| {
                                                            let key = key_sig.get_untracked();
                                                            let key_toggle = key.clone();
                                                            let key_state = key.clone();
                                                            let spec = heard_recorder::detect::rules::builtin_meeting_app_spec(&key);
                                                            let title_key = key.clone();
                                                            let ids_hint = spec
                                                                .map(|s| {
                                                                    truncate_display_text(
                                                                        &s.identifiers.join(", "),
                                                                        34,
                                                                    )
                                                                })
                                                                .unwrap_or_default();
                                                            view()
                                                                .flex_row()
                                                                .justify_between()
                                                                .items_center()
                                                                .gap(px(6.0))
                                                                .px(px(8.0))
                                                                .py(px(3.5))
                                                                .rounded(px(5.0))
                                                                .bg(move || theme().background)
                                                                .border_1()
                                                                .border_color(move || theme().border)
                                                                .child(
                                                                    view()
                                                                        .flex_1()
                                                                        .gap(px(1.0))
                                                                        .child(
                                                                            text(move || {
                                                                                locale_sig
                                                                                    .get()
                                                                                    .builtin_meeting_display_name(&title_key)
                                                                                    .to_owned()
                                                                            })
                                                                                .text_size(px(11.5))
                                                                                .text_color(move || {
                                                                                    theme().foreground
                                                                                }),
                                                                        )
                                                                        .child(
                                                                            text(ids_hint)
                                                                                .text_size(px(10.0))
                                                                                .text_color(move || {
                                                                                    theme()
                                                                                        .muted_foreground
                                                                                }),
                                                                        ),
                                                                )
                                                                .child(
                                                                    compact_switch()
                                                                        .checked(move || {
                                                                            form_sig.get().draft.is_builtin_meeting_enabled(&key_state)
                                                                        })
                                                                        .disabled(move || !form_sig.get().draft.use_builtin_meeting_apps)
                                                                        .on_change(move |&_v: &bool| {
                                                                            let mut now_on = false;
                                                                            form_sig.update(|f| {
                                                                                now_on = f.toggle_builtin_meeting_app(&key_toggle);
                                                                            });
                                                                            let t = locale_sig.get_untracked().t();
                                                                            set_feedback(
                                                                                false,
                                                                                false,
                                                                                Some(if now_on {
                                                                                    t.feedback_enabled_builtin_meeting.to_owned()
                                                                                } else {
                                                                                    t.feedback_disabled_builtin_meeting.to_owned()
                                                                                }),
                                                                            );
                                                                        }),
                                                                )
                                                        },
                                                    ))
                                            },
                                        ))
                                        .child(
                                            view()
                                                .flex_row()
                                                .items_center()
                                                .gap(px(6.0))
                                                .child(view().flex_1().child(styled_input(
                                                    move || form_sig.get().draft.whitelist_input,
                                                    move |next| {
                                                        form_sig.update(|f| {
                                                            f.edit_whitelist_input(next.to_owned())
                                                        });
                                                    },
                                                    move || {
                                                        locale_sig
                                                            .get()
                                                            .t()
                                                            .whitelist_input_placeholder
                                                    },
                                                    false,
                                                )))
                                                .child(secondary_button(
                                                    move || locale_sig.get().t().add,
                                                    move || {
                                                        let locale = locale_sig.get_untracked();
                                                        let mut add_res = Ok(None);
                                                        form_sig.update(|f| {
                                                            add_res = f.add_whitelist_entry(locale);
                                                        });
                                                        match add_res {
                                                            Ok(Some(added)) => {
                                                                set_feedback(
                                                                    false,
                                                                    false,
                                                                    Some(
                                                                        locale
                                                                            .fmt_added_to_whitelist(
                                                                                &added,
                                                                            ),
                                                                    ),
                                                                );
                                                            }
                                                            Ok(None) => {
                                                                set_feedback(
                                                                    false,
                                                                    false,
                                                                    Some(
                                                                        locale
                                                                            .t()
                                                                            .feedback_already_in_custom_whitelist
                                                                            .to_owned(),
                                                                    ),
                                                                );
                                                            }
                                                            Err(err_msg) => {
                                                                set_feedback(
                                                                    true,
                                                                    false,
                                                                    Some(err_msg),
                                                                );
                                                            }
                                                        }
                                                    },
                                                )),
                                        )
                                        .child(
                                            view()
                                                .gap(px(4.0))
                                                .child(when(
                                                    move || {
                                                        form_sig
                                                            .get()
                                                            .draft
                                                            .meeting_whitelist
                                                            .is_empty()
                                                    },
                                                    move || {
                                                        text(move || {
                                                            locale_sig
                                                                .get()
                                                                .t()
                                                                .no_custom_meeting_apps
                                                        })
                                                        .text_size(px(11.5))
                                                        .text_color(move || {
                                                            theme().muted_foreground
                                                        })
                                                    },
                                                ))
                                                .child(each(
                                                    move || {
                                                        form_sig.get().draft.meeting_whitelist
                                                    },
                                                    |app: &String| app.clone(),
                                                    move |app_sig, _idx| {
                                                        let app_name = app_sig.get_untracked();
                                                        let app_for_remove = app_name.clone();
                                                        view()
                                                            .flex_row()
                                                            .justify_between()
                                                            .items_center()
                                                            .px(px(8.0))
                                                            .py(px(4.0))
                                                            .rounded(px(6.0))
                                                            .bg(move || theme().background)
                                                            .border_1()
                                                            .border_color(move || theme().border)
                                                            .child(
                                                                text(truncate_display_text(
                                                                    &app_name, 34,
                                                                ))
                                                                .text_size(px(12.0))
                                                                .text_color(move || {
                                                                    theme().foreground
                                                                }),
                                                            )
                                                            .child(
                                                                button()
                                                                    .on_press(move || {
                                                                        form_sig.update(|f| {
                                                                            f.remove_whitelist_entry(
                                                                                &app_for_remove,
                                                                            );
                                                                        });
                                                                    })
                                                                    .px(px(6.0))
                                                                    .py(px(2.0))
                                                                    .rounded(px(4.0))
                                                                    .child(
                                                                        text(move || {
                                                                            locale_sig
                                                                                .get()
                                                                                .t()
                                                                                .remove
                                                                        })
                                                                        .text_size(px(11.0))
                                                                        .text_color(move || {
                                                                            theme().destructive
                                                                        }),
                                                                    ),
                                                            )
                                                    },
                                                )),
                                        ),
                                )
                                .child(
                                    card()
                                        .flex_1()
                                        .child(section_title(move || {
                                            locale_sig.get().t().section_exclusion_blacklist
                                        }))
                                        .child(hint_text(move || {
                                            locale_sig.get().t().blacklist_desc
                                        }))
                                        .child(when(
                                            move || {
                                                !blocked_meeting_app_names(
                                                    &form_sig.get().draft,
                                                    locale_sig.get(),
                                                )
                                                .is_empty()
                                            },
                                            move || {
                                                text(move || {
                                                    let locale = locale_sig.get();
                                                    locale.fmt_meeting_apps_blocked(
                                                        &blocked_meeting_app_names(
                                                            &form_sig.get().draft,
                                                            locale,
                                                        )
                                                        .join(", "),
                                                    )
                                                })
                                                .text_size(px(11.5))
                                                .font_weight(FontWeight::MEDIUM)
                                                .text_color(move || rgb(0xd97706))
                                            },
                                        ))
                                        .child(
                                            switch()
                                                .checked(move || {
                                                    form_sig.get().draft.use_default_blacklist
                                                })
                                                .on_change(move |&v: &bool| {
                                                    form_sig.update(|f| {
                                                        f.edit_use_default_blacklist(v)
                                                    });
                                                })
                                                .flex_row()
                                                .items_center()
                                                .gap(px(8.0))
                                                .track_class("w-9 rounded-full bg-muted p-0.5 checked:bg-primary")
                                                .thumb_class("size-4 rounded-full bg-background checked:translate-x-4")
                                                .child(
                                                    text(move || {
                                                        let d = form_sig.get().draft;
                                                        locale_sig
                                                            .get()
                                                            .fmt_builtin_blacklist_switch(
                                                                d.active_builtin_blacklist_count(),
                                                                SettingsDraft::default_blacklist_count(),
                                                            )
                                                    })
                                                    .text_size(px(12.0))
                                                    .text_color(move || theme().foreground),
                                                ),
                                        )
                                        .child(
                                            button()
                                                .on_press(move || {
                                                    builtin_blacklist_open
                                                        .set(!builtin_blacklist_open.get());
                                                })
                                                .flex_row()
                                                .justify_between()
                                                .items_center()
                                                .px(px(8.0))
                                                .py(px(4.0))
                                                .rounded(px(6.0))
                                                .bg(move || theme().background)
                                                .border_1()
                                                .border_color(move || theme().border)
                                                .child(
                                                    text(move || {
                                                        let d = form_sig.get().draft;
                                                        let arrow = if builtin_blacklist_open.get()
                                                        {
                                                            "▾"
                                                        } else {
                                                            "▸"
                                                        };
                                                        locale_sig
                                                            .get()
                                                            .fmt_inspect_builtin_blacklist(
                                                                arrow,
                                                                d.active_builtin_blacklist_count(),
                                                                SettingsDraft::default_blacklist_count(),
                                                            )
                                                    })
                                                    .text_size(px(11.5))
                                                    .text_color(move || theme().foreground),
                                                )
                                                .child(
                                                    text(move || {
                                                        let t = locale_sig.get().t();
                                                        if builtin_blacklist_open.get() {
                                                            t.hide
                                                        } else {
                                                            t.show
                                                        }
                                                    })
                                                    .text_size(px(11.0))
                                                    .text_color(move || theme().primary),
                                                ),
                                        )
                                        .child(when(
                                            move || builtin_blacklist_open.get(),
                                            move || {
                                                view()
                                                    .gap(px(4.0))
                                                    .child(styled_input(
                                                        move || builtin_blacklist_search.get(),
                                                        move |next| {
                                                            builtin_blacklist_search
                                                                .set(next.to_owned());
                                                        },
                                                        move || {
                                                            locale_sig
                                                                .get()
                                                                .t()
                                                                .filter_builtin_blacklist_placeholder
                                                        },
                                                        false,
                                                    ))
                                                    .child(each(
                                                        move || {
                                                            filter_builtin_blacklist_entries(
                                                                &builtin_blacklist_search.get(),
                                                            )
                                                            .into_iter()
                                                            .map(|e| e.identifier.to_owned())
                                                            .collect::<Vec<String>>()
                                                        },
                                                        |id: &String| id.clone(),
                                                        move |id_sig, _idx| {
                                                            let id = id_sig.get_untracked();
                                                            let id_toggle = id.clone();
                                                            let id_state = id.clone();
                                                            let entry = heard_recorder::detect::rules::BUILTIN_BLACKLIST_ENTRIES
                                                                .iter()
                                                                .find(|e| e.identifier == id);
                                                            let title = entry
                                                                .map(|e| {
                                                                    format!(
                                                                        "{} ({})",
                                                                        e.display_name, e.platform
                                                                    )
                                                                })
                                                                .unwrap_or_else(|| id.clone());
                                                            let id_short =
                                                                truncate_display_text(&id, 30);
                                                            view()
                                                                .flex_row()
                                                                .justify_between()
                                                                .items_center()
                                                                .gap(px(6.0))
                                                                .px(px(8.0))
                                                                .py(px(3.5))
                                                                .rounded(px(5.0))
                                                                .bg(move || theme().background)
                                                                .border_1()
                                                                .border_color(move || theme().border)
                                                                .child(
                                                                    view()
                                                                        .flex_1()
                                                                        .gap(px(1.0))
                                                                        .child(
                                                                            text(title)
                                                                                .text_size(px(11.5))
                                                                                .text_color(move || {
                                                                                    theme().foreground
                                                                                }),
                                                                        )
                                                                        .child(
                                                                            text(id_short)
                                                                                .text_size(px(10.0))
                                                                                .text_color(move || {
                                                                                    theme()
                                                                                        .muted_foreground
                                                                                }),
                                                                        ),
                                                                )
                                                                .child(
                                                                    compact_switch()
                                                                        .checked(move || {
                                                                            form_sig.get().draft.is_builtin_blacklist_enabled(&id_state)
                                                                        })
                                                                        .disabled(move || !form_sig.get().draft.use_default_blacklist)
                                                                        .on_change(move |&_v: &bool| {
                                                                            let mut now_on = false;
                                                                            form_sig.update(|f| {
                                                                                now_on = f.toggle_builtin_blacklist_app(&id_toggle);
                                                                            });
                                                                            let t = locale_sig.get_untracked().t();
                                                                            set_feedback(
                                                                                false,
                                                                                false,
                                                                                Some(if now_on {
                                                                                    t.feedback_enabled_builtin_exclusion.to_owned()
                                                                                } else {
                                                                                    t.feedback_disabled_builtin_exclusion.to_owned()
                                                                                }),
                                                                            );
                                                                        }),
                                                                )
                                                        },
                                                    ))
                                            },
                                        ))
                                        .child(when(
                                            move || status_sig.get().macos_tcc.is_none(),
                                            move || {
                                                text(move || {
                                                    locale_sig
                                                        .get()
                                                        .t()
                                                        .windows_loopback_exclusion_note
                                                })
                                                .text_size(px(10.5))
                                                .text_color(move || theme().muted_foreground)
                                            },
                                        ))
                                        .child(
                                            view()
                                                .flex_row()
                                                .items_center()
                                                .gap(px(6.0))
                                                .child(view().flex_1().child(styled_input(
                                                    move || form_sig.get().draft.blacklist_input,
                                                    move |next| {
                                                        form_sig.update(|f| {
                                                            f.edit_blacklist_input(next.to_owned())
                                                        });
                                                    },
                                                    move || {
                                                        locale_sig
                                                            .get()
                                                            .t()
                                                            .blacklist_input_placeholder
                                                    },
                                                    false,
                                                )))
                                                .child(secondary_button(
                                                    move || locale_sig.get().t().add,
                                                    move || {
                                                        let locale = locale_sig.get_untracked();
                                                        let mut add_res = Ok(None);
                                                        form_sig.update(|f| {
                                                            add_res = f.add_blacklist_entry(locale);
                                                        });
                                                        match add_res {
                                                            Ok(Some(added)) => {
                                                                let (warn, msg) = exclusion_added_feedback(
                                                                    &added,
                                                                    locale.fmt_added_to_blacklist(&added),
                                                                    locale,
                                                                );
                                                                set_feedback(warn, false, Some(msg));
                                                            }
                                                            Ok(None) => {
                                                                set_feedback(
                                                                    false,
                                                                    false,
                                                                    Some(
                                                                        locale
                                                                            .t()
                                                                            .feedback_already_in_custom_blacklist
                                                                            .to_owned(),
                                                                    ),
                                                                );
                                                            }
                                                            Err(err_msg) => {
                                                                set_feedback(
                                                                    true,
                                                                    false,
                                                                    Some(err_msg),
                                                                );
                                                            }
                                                        }
                                                    },
                                                )),
                                        )
                                        .child(
                                            view()
                                                .gap(px(4.0))
                                                .child(when(
                                                    move || {
                                                        form_sig
                                                            .get()
                                                            .draft
                                                            .custom_blacklist
                                                            .is_empty()
                                                    },
                                                    move || {
                                                        text(move || {
                                                            locale_sig
                                                                .get()
                                                                .t()
                                                                .no_custom_excluded_apps
                                                        })
                                                        .text_size(px(11.5))
                                                        .text_color(move || {
                                                            theme().muted_foreground
                                                        })
                                                    },
                                                ))
                                                .child(each(
                                                    move || form_sig.get().draft.custom_blacklist,
                                                    |app: &String| app.clone(),
                                                    move |app_sig, _idx| {
                                                        let app_name = app_sig.get_untracked();
                                                        let app_for_remove = app_name.clone();
                                                        view()
                                                            .flex_row()
                                                            .justify_between()
                                                            .items_center()
                                                            .px(px(8.0))
                                                            .py(px(4.0))
                                                            .rounded(px(6.0))
                                                            .bg(move || theme().background)
                                                            .border_1()
                                                            .border_color(move || theme().border)
                                                            .child(
                                                                text(truncate_display_text(
                                                                    &app_name, 34,
                                                                ))
                                                                .text_size(px(12.0))
                                                                .text_color(move || {
                                                                    theme().foreground
                                                                }),
                                                            )
                                                            .child(
                                                                button()
                                                                    .on_press(move || {
                                                                        form_sig.update(|f| {
                                                                            f.remove_blacklist_entry(
                                                                                &app_for_remove,
                                                                            );
                                                                        });
                                                                    })
                                                                    .px(px(6.0))
                                                                    .py(px(2.0))
                                                                    .rounded(px(4.0))
                                                                    .child(
                                                                        text(move || {
                                                                            locale_sig
                                                                                .get()
                                                                                .t()
                                                                                .remove
                                                                        })
                                                                        .text_size(px(11.0))
                                                                        .text_color(move || {
                                                                            theme().destructive
                                                                        }),
                                                                    ),
                                                            )
                                                    },
                                                )),
                                        ),
                                ),
                        )
                        .child({
                            let scan_on_open = refresh_apps_btn.clone();
                            let refresh_apps_inner = refresh_apps_btn.clone();
                            card()
                                .child(
                                    button()
                                        .on_press(move || {
                                            let next = !app_picker_open.get();
                                            app_picker_open.set(next);
                                            if next && !installed_apps_loaded_once.get_untracked() {
                                                scan_on_open();
                                            }
                                        })
                                        .flex_row()
                                        .justify_between()
                                        .items_center()
                                        .child(
                                            text(move || {
                                                let arrow = if app_picker_open.get() {
                                                    "▾"
                                                } else {
                                                    "▸"
                                                };
                                                format!(
                                                    "{arrow} {}",
                                                    locale_sig.get().t().section_app_picker_toggle
                                                )
                                            })
                                            .text_size(px(11.0))
                                            .font_weight(FontWeight::SEMIBOLD)
                                            .text_color(move || theme().muted_foreground),
                                        )
                                        .child(
                                            text(move || {
                                                let t = locale_sig.get().t();
                                                if app_picker_open.get() {
                                                    t.hide
                                                } else {
                                                    t.show
                                                }
                                            })
                                            .text_size(px(11.0))
                                            .text_color(move || theme().primary),
                                        ),
                                )
                                .child(when(
                                    move || app_picker_open.get(),
                                    move || {
                                        let refresh_apps_btn = refresh_apps_inner.clone();
                                        view()
                                            .gap(px(8.0))
                                            .pt(px(4.0))
                                            .child(
                                                view()
                                                    .flex_row()
                                                    .justify_between()
                                                    .items_center()
                                                    .gap(px(8.0))
                                                    .child(hint_text(move || {
                                                        locale_sig.get().t().picker_desc
                                                    }))
                                                    .child(
                                                        view()
                                                            .flex_row()
                                                            .items_center()
                                                            .gap(px(6.0))
                                                            .child(
                                                                button()
                                                                    .on_press(move || {
                                                                        picker_tab.set(
                                                                            AppPickerTab::ActiveAudio,
                                                                        );
                                                                    })
                                                                    .px(px(9.0))
                                                                    .py(px(3.5))
                                                                    .rounded(px(6.0))
                                                                    .border_1()
                                                                    .border_color(move || {
                                                                        if picker_tab.get()
                                                                            == AppPickerTab::ActiveAudio
                                                                        {
                                                                            theme().primary
                                                                        } else {
                                                                            theme().border
                                                                        }
                                                                    })
                                                                    .bg(move || theme().background)
                                                                    .child(
                                                                        text(move || {
                                                                            locale_sig
                                                                                .get()
                                                                                .fmt_active_audio_tab(
                                                                                    filter_active_audio_apps(
                                                                                        &status_sig
                                                                                            .get()
                                                                                            .active_audio_apps,
                                                                                        "",
                                                                                    )
                                                                                    .len(),
                                                                                )
                                                                        })
                                                                        .text_size(px(11.5))
                                                                        .text_color(move || {
                                                                            theme().foreground
                                                                        }),
                                                                    ),
                                                            )
                                                            .child(
                                                                button()
                                                                    .on_press(move || {
                                                                        picker_tab.set(
                                                                            AppPickerTab::InstalledApps,
                                                                        );
                                                                    })
                                                                    .px(px(9.0))
                                                                    .py(px(3.5))
                                                                    .rounded(px(6.0))
                                                                    .border_1()
                                                                    .border_color(move || {
                                                                        if picker_tab.get()
                                                                            == AppPickerTab::InstalledApps
                                                                        {
                                                                            theme().primary
                                                                        } else {
                                                                            theme().border
                                                                        }
                                                                    })
                                                                    .bg(move || theme().background)
                                                                    .child(
                                                                        text(move || {
                                                                            let locale =
                                                                                locale_sig.get();
                                                                            if installed_apps_loading
                                                                                .get()
                                                                            {
                                                                                locale
                                                                                    .t()
                                                                                    .installed_apps_loading
                                                                                    .to_owned()
                                                                            } else {
                                                                                locale
                                                                                    .fmt_installed_apps_tab(
                                                                                        installed_apps_sig
                                                                                            .get()
                                                                                            .len(),
                                                                                    )
                                                                            }
                                                                        })
                                                                        .text_size(px(11.5))
                                                                        .text_color(move || {
                                                                            theme().foreground
                                                                        }),
                                                                    ),
                                                            )
                                                            .child(secondary_button(
                                                                move || {
                                                                    locale_sig.get().t().refresh
                                                                },
                                                                {
                                                                    let scan =
                                                                        refresh_apps_btn.clone();
                                                                    move || {
                                                                        scan();
                                                                        set_feedback(
                                                                            false,
                                                                            false,
                                                                            Some(
                                                                                locale_sig
                                                                                    .get_untracked()
                                                                                    .t()
                                                                                    .feedback_refreshing_installed_apps
                                                                                    .to_owned(),
                                                                            ),
                                                                        );
                                                                    }
                                                                },
                                                            )),
                                                    ),
                                            )
                                            .child(styled_input(
                                                move || picker_search.get(),
                                                move |next| {
                                                    picker_search.set(next.to_owned());
                                                },
                                                move || {
                                                    locale_sig.get().t().picker_search_placeholder
                                                },
                                                false,
                                            ))
                                            .child(when(
                                    move || picker_tab.get() == AppPickerTab::ActiveAudio,
                                    move || {
                                        view()
                                            .gap(px(4.0))
                                            .child(when(
                                                move || {
                                                    filter_active_audio_apps(
                                                        &status_sig.get().active_audio_apps,
                                                        &picker_search.get(),
                                                    )
                                                    .is_empty()
                                                },
                                                move || {
                                                    text(move || {
                                                        locale_sig.get().t().no_active_audio_apps
                                                    })
                                                    .text_size(px(11.5))
                                                    .text_color(move || theme().muted_foreground)
                                                },
                                            ))
                                            .child(each(
                                                move || {
                                                    filter_active_audio_apps(
                                                        &status_sig.get().active_audio_apps,
                                                        &picker_search.get(),
                                                    )
                                                },
                                                |app: &ActiveAudioAppSnapshot| {
                                                    app.identifier.clone()
                                                },
                                                move |app_sig, _idx| {
                                                    view()
                                                        .flex_row()
                                                        .justify_between()
                                                        .items_center()
                                                        .gap(px(8.0))
                                                        .px(px(8.0))
                                                        .py(px(5.0))
                                                        .rounded(px(6.0))
                                                        .bg(move || theme().background)
                                                        .border_1()
                                                        .border_color(move || theme().border)
                                                        .child(
                                                            view()
                                                                .flex_1()
                                                                .gap(px(1.5))
                                                                .child(
                                                                    text(move || {
                                                                        format_active_audio_row_title(
                                                                            &app_sig.get(),
                                                                            locale_sig.get(),
                                                                        )
                                                                    })
                                                                    .text_size(px(12.0))
                                                                    .font_weight(FontWeight::MEDIUM)
                                                                    .text_color(move || {
                                                                        theme().foreground
                                                                    }),
                                                                )
                                                                .child(
                                                                    text(move || {
                                                                        let snap = app_sig.get();
                                                                        let id_short =
                                                                            truncate_display_text(
                                                                                &snap.identifier,
                                                                                36,
                                                                            );
                                                                        let membership =
                                                                            active_audio_app_rule_membership(
                                                                                &snap,
                                                                                &form_sig
                                                                                    .get()
                                                                                    .draft,
                                                                            );
                                                                        format!(
                                                                            "{id_short} · {}",
                                                                            membership.badge_label(
                                                                                locale_sig.get()
                                                                            )
                                                                        )
                                                                    })
                                                                    .text_size(px(10.5))
                                                                    .text_color(move || {
                                                                        theme().muted_foreground
                                                                    }),
                                                                ),
                                                        )
                                                        .child(
                                                            view()
                                                                .flex_row()
                                                                .gap(px(5.0))
                                                                .child(
                                                                    button()
                                                                        .on_press(move || {
                                                                            let snap = app_sig
                                                                                .get_untracked();
                                                                            let locale = locale_sig
                                                                                .get_untracked();
                                                                            let mut res =
                                                                                Ok(String::new());
                                                                            form_sig.update(|f| {
                                                                                res = f.pick_add_to_meeting_whitelist_with_candidates(
                                                                                    &snap.identifier,
                                                                                    &snap.match_identifiers,
                                                                                    locale,
                                                                                );
                                                                            });
                                                                            match res {
                                                                                Ok(msg) => set_feedback(false, false, Some(msg)),
                                                                                Err(err) => set_feedback(true, false, Some(err)),
                                                                            }
                                                                        })
                                                                        .px(px(8.0))
                                                                        .py(px(3.0))
                                                                        .rounded(px(5.0))
                                                                        .border_1()
                                                                        .border_color(move || {
                                                                            if active_audio_app_rule_membership(
                                                                                &app_sig.get(),
                                                                                &form_sig
                                                                                    .get()
                                                                                    .draft,
                                                                            )
                                                                            .is_meeting()
                                                                            {
                                                                                theme().primary
                                                                            } else {
                                                                                theme().border
                                                                            }
                                                                        })
                                                                        .bg(move || {
                                                                            if active_audio_app_rule_membership(
                                                                                &app_sig.get(),
                                                                                &form_sig
                                                                                    .get()
                                                                                    .draft,
                                                                            )
                                                                            .is_meeting()
                                                                            {
                                                                                theme().muted
                                                                            } else {
                                                                                theme().background
                                                                            }
                                                                        })
                                                                        .child(
                                                                            text(move || {
                                                                                let t = locale_sig
                                                                                    .get()
                                                                                    .t();
                                                                                if active_audio_app_rule_membership(
                                                                                    &app_sig.get(),
                                                                                    &form_sig.get().draft,
                                                                                )
                                                                                .is_meeting()
                                                                                {
                                                                                    t.btn_meeting_checked
                                                                                } else {
                                                                                    t.btn_add_meeting
                                                                                }
                                                                            })
                                                                            .text_size(px(11.0))
                                                                            .text_color(move || {
                                                                                theme().foreground
                                                                            }),
                                                                        ),
                                                                )
                                                                .child(
                                                                    button()
                                                                        .on_press(move || {
                                                                            let id_excl = app_sig
                                                                                .get_untracked()
                                                                                .identifier;
                                                                            let locale = locale_sig
                                                                                .get_untracked();
                                                                            let mut res =
                                                                                Ok(String::new());
                                                                            form_sig.update(|f| {
                                                                                res = f.pick_add_to_exclusion_blacklist(&id_excl, locale);
                                                                            });
                                                                            match res {
                                                                                Ok(msg) => {
                                                                                    let (warn, msg) = exclusion_added_feedback(&id_excl, msg, locale);
                                                                                    set_feedback(warn, false, Some(msg));
                                                                                }
                                                                                Err(err) => set_feedback(true, false, Some(err)),
                                                                            }
                                                                        })
                                                                        .px(px(8.0))
                                                                        .py(px(3.0))
                                                                        .rounded(px(5.0))
                                                                        .border_1()
                                                                        .border_color(move || {
                                                                            if active_audio_app_rule_membership(
                                                                                &app_sig.get(),
                                                                                &form_sig
                                                                                    .get()
                                                                                    .draft,
                                                                            )
                                                                            .is_excluded()
                                                                            {
                                                                                theme().foreground
                                                                            } else {
                                                                                theme().border
                                                                            }
                                                                        })
                                                                        .bg(move || {
                                                                            if active_audio_app_rule_membership(
                                                                                &app_sig.get(),
                                                                                &form_sig
                                                                                    .get()
                                                                                    .draft,
                                                                            )
                                                                            .is_excluded()
                                                                            {
                                                                                theme().muted
                                                                            } else {
                                                                                theme().background
                                                                            }
                                                                        })
                                                                        .child(
                                                                            text(move || {
                                                                                let t = locale_sig
                                                                                    .get()
                                                                                    .t();
                                                                                if active_audio_app_rule_membership(
                                                                                    &app_sig.get(),
                                                                                    &form_sig.get().draft,
                                                                                )
                                                                                .is_excluded()
                                                                                {
                                                                                    t.btn_excluded_checked
                                                                                } else {
                                                                                    t.btn_add_exclude
                                                                                }
                                                                            })
                                                                            .text_size(px(11.0))
                                                                            .text_color(move || {
                                                                                theme().foreground
                                                                            }),
                                                                        ),
                                                                ),
                                                        )
                                                },
                                            ))
                                    },
                                ))
                                .child(when(
                                    move || picker_tab.get() == AppPickerTab::InstalledApps,
                                    move || {
                                        view()
                                            .gap(px(4.0))
                                            .child(when(
                                                move || {
                                                    installed_apps_loading.get()
                                                        && installed_apps_sig.get().is_empty()
                                                },
                                                move || {
                                                    text(move || {
                                                        locale_sig.get().t().scanning_installed_apps
                                                    })
                                                    .text_size(px(11.5))
                                                    .text_color(move || theme().muted_foreground)
                                                },
                                            ))
                                            .child(when(
                                                move || {
                                                    !installed_apps_loading.get()
                                                        && filter_installed_apps(
                                                            &installed_apps_sig.get(),
                                                            &picker_search.get(),
                                                            INSTALLED_APPS_RENDER_CAP,
                                                        )
                                                        .is_empty()
                                                },
                                                move || {
                                                    text(move || {
                                                        locale_sig.get().t().no_installed_apps
                                                    })
                                                    .text_size(px(11.5))
                                                    .text_color(move || theme().muted_foreground)
                                                },
                                            ))
                                            .child(each(
                                                move || {
                                                    filter_installed_apps(
                                                        &installed_apps_sig.get(),
                                                        &picker_search.get(),
                                                        INSTALLED_APPS_RENDER_CAP,
                                                    )
                                                },
                                                |app: &InstalledApp| app.identifier.clone(),
                                                move |app_sig, _idx| {
                                                    let app = app_sig.get_untracked();
                                                    let id_meet = app.identifier.clone();
                                                    let id_excl = app.identifier.clone();
                                                    let id_badge = app.identifier.clone();
                                                    let id_btn_m = app.identifier.clone();
                                                    let id_btn_e = app.identifier.clone();
                                                    let id_btn_m_bg = app.identifier.clone();
                                                    let id_btn_e_bg = app.identifier.clone();
                                                    let display = truncate_display_text(
                                                        &app.display_name,
                                                        30,
                                                    );
                                                    let id_short =
                                                        truncate_display_text(&app.identifier, 38);
                                                    view()
                                                        .flex_row()
                                                        .justify_between()
                                                        .items_center()
                                                        .gap(px(8.0))
                                                        .px(px(8.0))
                                                        .py(px(4.5))
                                                        .rounded(px(6.0))
                                                        .bg(move || theme().background)
                                                        .border_1()
                                                        .border_color(move || theme().border)
                                                        .child(
                                                            view()
                                                                .flex_1()
                                                                .gap(px(1.5))
                                                                .child(
                                                                    text(display)
                                                                        .text_size(px(12.0))
                                                                        .font_weight(
                                                                            FontWeight::MEDIUM,
                                                                        )
                                                                        .text_color(move || {
                                                                            theme().foreground
                                                                        }),
                                                                )
                                                                .child(
                                                                    text(move || {
                                                                        let membership =
                                                                            app_rule_membership(
                                                                                &id_badge,
                                                                                &form_sig
                                                                                    .get()
                                                                                    .draft,
                                                                            );
                                                                        if membership
                                                                            == AppRuleMembership::None
                                                                        {
                                                                            id_short.clone()
                                                                        } else {
                                                                            format!(
                                                                                "{id_short} · {}",
                                                                                membership
                                                                                    .badge_label(
                                                                                        locale_sig
                                                                                            .get()
                                                                                    )
                                                                            )
                                                                        }
                                                                    })
                                                                    .text_size(px(10.5))
                                                                    .text_color(move || {
                                                                        theme().muted_foreground
                                                                    }),
                                                                ),
                                                        )
                                                        .child(
                                                            view()
                                                                .flex_row()
                                                                .gap(px(5.0))
                                                                .child(
                                                                    button()
                                                                        .on_press(move || {
                                                                            let locale = locale_sig
                                                                                .get_untracked();
                                                                            let mut res =
                                                                                Ok(String::new());
                                                                            form_sig.update(|f| {
                                                                                res = f.pick_add_to_meeting_whitelist(&id_meet, locale);
                                                                            });
                                                                            match res {
                                                                                Ok(msg) => set_feedback(false, false, Some(msg)),
                                                                                Err(err) => set_feedback(true, false, Some(err)),
                                                                            }
                                                                        })
                                                                        .px(px(8.0))
                                                                        .py(px(3.0))
                                                                        .rounded(px(5.0))
                                                                        .border_1()
                                                                        .border_color(move || {
                                                                            if app_rule_membership(
                                                                                &id_btn_m,
                                                                                &form_sig
                                                                                    .get()
                                                                                    .draft,
                                                                            )
                                                                            .is_meeting()
                                                                            {
                                                                                theme().primary
                                                                            } else {
                                                                                theme().border
                                                                            }
                                                                        })
                                                                        .bg(move || {
                                                                            if app_rule_membership(
                                                                                &id_btn_m_bg,
                                                                                &form_sig
                                                                                    .get()
                                                                                    .draft,
                                                                            )
                                                                            .is_meeting()
                                                                            {
                                                                                theme().muted
                                                                            } else {
                                                                                theme().background
                                                                            }
                                                                        })
                                                                        .child(
                                                                            text(move || {
                                                                                let t = locale_sig
                                                                                    .get()
                                                                                    .t();
                                                                                if app_rule_membership(
                                                                                    &app_sig.get().identifier,
                                                                                    &form_sig.get().draft,
                                                                                )
                                                                                .is_meeting()
                                                                                {
                                                                                    t.btn_meeting_checked
                                                                                } else {
                                                                                    t.btn_add_meeting
                                                                                }
                                                                            })
                                                                            .text_size(px(11.0))
                                                                            .text_color(move || {
                                                                                theme().foreground
                                                                            }),
                                                                        ),
                                                                )
                                                                .child(
                                                                    button()
                                                                        .on_press(move || {
                                                                            let locale = locale_sig
                                                                                .get_untracked();
                                                                            let mut res =
                                                                                Ok(String::new());
                                                                            form_sig.update(|f| {
                                                                                res = f.pick_add_to_exclusion_blacklist(&id_excl, locale);
                                                                            });
                                                                            match res {
                                                                                Ok(msg) => {
                                                                                    let (warn, msg) = exclusion_added_feedback(&id_excl, msg, locale);
                                                                                    set_feedback(warn, false, Some(msg));
                                                                                }
                                                                                Err(err) => set_feedback(true, false, Some(err)),
                                                                            }
                                                                        })
                                                                        .px(px(8.0))
                                                                        .py(px(3.0))
                                                                        .rounded(px(5.0))
                                                                        .border_1()
                                                                        .border_color(move || {
                                                                            if app_rule_membership(
                                                                                &id_btn_e,
                                                                                &form_sig
                                                                                    .get()
                                                                                    .draft,
                                                                            )
                                                                            .is_excluded()
                                                                            {
                                                                                theme().foreground
                                                                            } else {
                                                                                theme().border
                                                                            }
                                                                        })
                                                                        .bg(move || {
                                                                            if app_rule_membership(
                                                                                &id_btn_e_bg,
                                                                                &form_sig
                                                                                    .get()
                                                                                    .draft,
                                                                            )
                                                                            .is_excluded()
                                                                            {
                                                                                theme().muted
                                                                            } else {
                                                                                theme().background
                                                                            }
                                                                        })
                                                                        .child(
                                                                            text(move || {
                                                                                let t = locale_sig
                                                                                    .get()
                                                                                    .t();
                                                                                if app_rule_membership(
                                                                                    &app_sig.get().identifier,
                                                                                    &form_sig.get().draft,
                                                                                )
                                                                                .is_excluded()
                                                                                {
                                                                                    t.btn_excluded_checked
                                                                                } else {
                                                                                    t.btn_add_exclude
                                                                                }
                                                                            })
                                                                            .text_size(px(11.0))
                                                                            .text_color(move || {
                                                                                theme().foreground
                                                                            }),
                                                                        ),
                                                                ),
                                                        )
                                                },
                                            ))
                                            .child(when(
                                                move || {
                                                    count_matching_installed_apps(
                                                        &installed_apps_sig.get(),
                                                        &picker_search.get(),
                                                    ) > INSTALLED_APPS_RENDER_CAP
                                                },
                                                move || {
                                                    text(move || {
                                                        let query = picker_search.get();
                                                        let total = count_matching_installed_apps(
                                                            &installed_apps_sig.get(),
                                                            &query,
                                                        );
                                                        locale_sig
                                                            .get()
                                                            .fmt_installed_apps_cap_hint(
                                                                INSTALLED_APPS_RENDER_CAP,
                                                                total,
                                                                !query.trim().is_empty(),
                                                            )
                                                    })
                                                    .text_size(px(10.5))
                                                    .text_color(move || theme().muted_foreground)
                                                },
                                            ))
                                    },
                                ))
                                    },
                                ))
                        })
                        .child(
                            card()
                                .child(section_title(move || {
                                    locale_sig.get().t().section_quick_manual_recording
                                }))
                                .child(hint_text(move || locale_sig.get().t().manual_desc))
                                .child(
                                    view()
                                        .flex_row()
                                        .items_center()
                                        .gap(px(8.0))
                                        .child(
                                            view().flex_1().child(styled_input(
                                                move || {
                                                    settings_quick_draft_sig.get().title_hint
                                                },
                                                move |next| {
                                                    settings_quick_draft_sig.update(|d| {
                                                        d.title_hint = next.to_owned()
                                                    });
                                                },
                                                move || locale_sig.get().t().quick_title_placeholder,
                                                false,
                                            )
                                            .readonly(move || {
                                                TrayPresentation::from_status(
                                                    &status_sig.get(),
                                                    locale_sig.get(),
                                                )
                                                .is_recording
                                            })),
                                        )
                                        .child(
                                            view().flex_1().child(styled_input(
                                                move || {
                                                    settings_quick_draft_sig.get().tags_input
                                                },
                                                move |next| {
                                                    settings_quick_draft_sig.update(|d| {
                                                        d.tags_input = next.to_owned()
                                                    });
                                                },
                                                move || locale_sig.get().t().quick_tags_placeholder,
                                                false,
                                            )
                                            .readonly(move || {
                                                TrayPresentation::from_status(
                                                    &status_sig.get(),
                                                    locale_sig.get(),
                                                )
                                                .is_recording
                                            })),
                                        )
                                        .child(
                                            button()
                                                .on_press(move || {
                                                    let locale = locale_sig.get_untracked();
                                                    let is_rec = TrayPresentation::from_status(
                                                        &status_sig.get(),
                                                        locale,
                                                    )
                                                    .is_recording;
                                                    let runtime = g_rec_btn.runtime.clone();
                                                    let host = g_rec_btn.host.clone();
                                                    let (title_hint, tags) =
                                                        settings_quick_draft_sig
                                                            .get()
                                                            .into_start_args();
                                                    let _ = thread::spawn(move || {
                                                        if is_rec {
                                                            match runtime.stop() {
                                                                Ok(Some(_)) => emit_feedback(
                                                                    &host,
                                                                    false,
                                                                    false,
                                                                    locale
                                                                        .t()
                                                                        .feedback_recording_stopped,
                                                                ),
                                                                Ok(None) => emit_feedback(
                                                                    &host,
                                                                    false,
                                                                    false,
                                                                    locale
                                                                        .t()
                                                                        .feedback_recording_stopped,
                                                                ),
                                                                Err(err) => {
                                                                    let err_raw =
                                                                        format!("{err:#}");
                                                                    emit_feedback_with_source(
                                                                        &host,
                                                                        true,
                                                                        false,
                                                                        stop_error_feedback_source(
                                                                            &err_raw,
                                                                        ),
                                                                        locale.fmt_stop_failed(
                                                                            &err_raw,
                                                                        ),
                                                                    );
                                                                }
                                                            }
                                                        } else {
                                                            match runtime.start(title_hint, tags) {
                                                                Ok(_) => {
                                                                    emit_clear_quick_draft(
                                                                        &host, "settings",
                                                                    );
                                                                    emit_feedback(
                                                                        &host,
                                                                        false,
                                                                        false,
                                                                        locale
                                                                            .t()
                                                                            .feedback_recording_started,
                                                                    );
                                                                }
                                                                Err(err) => {
                                                                    let err_raw =
                                                                        format!("{err:#}");
                                                                    emit_feedback_with_source(
                                                                        &host,
                                                                        true,
                                                                        false,
                                                                        start_error_feedback_source(
                                                                            &err_raw,
                                                                        ),
                                                                        locale.fmt_start_failed(
                                                                            &err_raw,
                                                                        ),
                                                                    );
                                                                }
                                                            }
                                                        }
                                                    });
                                                })
                                                .px(px(14.0))
                                                .py(px(6.0))
                                                .rounded(px(6.0))
                                                .bg(move || {
                                                    if TrayPresentation::from_status(
                                                        &status_sig.get(),
                                                        locale_sig.get(),
                                                    )
                                                    .is_recording
                                                    {
                                                        theme().destructive
                                                    } else {
                                                        theme().primary
                                                    }
                                                })
                                                .child(
                                                    text(move || {
                                                        let locale = locale_sig.get();
                                                        if TrayPresentation::from_status(
                                                            &status_sig.get(),
                                                            locale,
                                                        )
                                                        .is_recording
                                                        {
                                                            locale.t().tray_stop_recording
                                                        } else {
                                                            locale.t().tray_start_recording
                                                        }
                                                    })
                                                    .text_size(px(12.0))
                                                    .font_weight(FontWeight::MEDIUM)
                                                    .text_color(move || theme().primary_foreground),
                                                ),
                                        ),
                                )
                                .child(when(
                                    move || {
                                        TrayPresentation::from_status(
                                            &status_sig.get(),
                                            locale_sig.get(),
                                        )
                                        .is_recording
                                    },
                                    move || hint_text(move || locale_sig.get().t().manual_inputs_locked),
                                ))
                        )
                        .child(
                            card()
                                .child(
                                    view()
                                        .flex_row()
                                        .justify_between()
                                        .items_center()
                                        .child(section_title(move || {
                                            locale_sig.get().t().section_permissions_readiness
                                        }))
                                        .child(when(
                                            move || status_sig.get().macos_tcc.is_some(),
                                            move || {
                                                let g_t = Arc::clone(&g_tcc_btn);
                                                secondary_button(
                                                    move || locale_sig.get().t().btn_recheck,
                                                    move || {
                                                        let runtime = g_t.runtime.clone();
                                                        let host = g_t.host.clone();
                                                        let locale = locale_sig.get_untracked();
                                                        let _ = thread::spawn(move || {
                                                            match runtime.refresh_tcc() {
                                                                Ok(_) => emit_feedback(
                                                                    &host,
                                                                    false,
                                                                    false,
                                                                    locale.t().feedback_tcc_refreshed,
                                                                ),
                                                                Err(err) => emit_feedback(
                                                                    &host,
                                                                    true,
                                                                    false,
                                                                    locale.fmt_tcc_refresh_failed(
                                                                        &format!("{err:#}"),
                                                                    ),
                                                                ),
                                                            }
                                                        });
                                                    },
                                                )
                                            },
                                        )),
                                )
                                .child(when(
                                    move || status_sig.get().macos_tcc.is_some(),
                                    move || {
                                        let req_perm = request_mic_perm.clone();
                                        view()
                                            .gap(px(10.0))
                                            .child(
                                                view()
                                                    .flex_row()
                                                    .justify_between()
                                                    .items_center()
                                                    .gap(px(12.0))
                                                    .child(
                                                        view()
                                                            .flex_1()
                                                            .gap(px(1.0))
                                                            .child(
                                                                text(move || locale_sig.get().t().kv_mic_tcc)
                                                                    .text_size(px(12.0))
                                                                    .text_color(move || theme().foreground),
                                                            )
                                                            .child(
                                                                text(move || {
                                                                    let locale = locale_sig.get();
                                                                    status_sig
                                                                        .get()
                                                                        .macos_tcc
                                                                        .map(|t| {
                                                                            locale.fmt_macos_mic_status(
                                                                                &t.microphone_status,
                                                                            )
                                                                        })
                                                                        .unwrap_or_default()
                                                                })
                                                                .text_size(px(11.0))
                                                                .text_color(move || {
                                                                    if mic_done() {
                                                                        theme().muted_foreground
                                                                    } else {
                                                                        rgb(0xd97706).into()
                                                                    }
                                                                }),
                                                            ),
                                                    )
                                                    .child(when(
                                                        move || !mic_done(),
                                                        move || {
                                                            let req = req_perm.clone();
                                                            secondary_button(
                                                                move || {
                                                                    let t = locale_sig.get().t();
                                                                    if mic_denied() {
                                                                        t.btn_mic_privacy
                                                                    } else {
                                                                        t.btn_allow_mic
                                                                    }
                                                                },
                                                                req,
                                                            )
                                                        },
                                                    )),
                                            )
                                            .child(
                                                view()
                                                    .flex_row()
                                                    .justify_between()
                                                    .items_center()
                                                    .gap(px(12.0))
                                                    .child(
                                                        view()
                                                            .flex_1()
                                                            .gap(px(1.0))
                                                            .child(
                                                                text(move || locale_sig.get().t().kv_sys_audio_tcc)
                                                                    .text_size(px(12.0))
                                                                    .text_color(move || theme().foreground),
                                                            )
                                                            .child(hint_text(move || {
                                                                locale_sig.get().t().sys_audio_tcc_prompted
                                                            }))
                                                            .child(hint_text(move || {
                                                                let t = locale_sig.get().t();
                                                                if status_sig
                                                                    .get()
                                                                    .macos_tcc
                                                                    .is_some_and(|m| m.tap_api_supported)
                                                                {
                                                                    t.sys_audio_note_supported
                                                                } else {
                                                                    t.sys_audio_note_unsupported
                                                                }
                                                            })),
                                                    )
                                                    .child(secondary_button(
                                                        move || locale_sig.get().t().btn_sys_audio_privacy,
                                                        move || {
                                                            if let Err(err) = open_system_settings(
                                                                SystemSettingsPane::SystemAudioRecording,
                                                            ) {
                                                                set_feedback(true, false, Some(format!("{err:#}")));
                                                            }
                                                        },
                                                    )),
                                            )
                                    },
                                ))
                                .child(when(
                                    move || status_sig.get().macos_tcc.is_none(),
                                    move || {
                                        let g_rp = Arc::clone(&g_retry_perm);
                                        view()
                                            .flex_row()
                                            .justify_between()
                                            .items_center()
                                            .gap(px(12.0))
                                            .child(
                                                view()
                                                    .flex_1()
                                                    .gap(px(1.0))
                                                    .child(
                                                        text(move || {
                                                            locale_sig.get().t().kv_mic_tcc
                                                        })
                                                        .text_size(px(12.0))
                                                        .text_color(move || theme().foreground),
                                                    )
                                                    .child(
                                                        text(move || {
                                                            let t = locale_sig.get().t();
                                                            if status_sig
                                                                .get()
                                                                .is_microphone_unavailable()
                                                            {
                                                                t.windows_mic_status_unavailable
                                                            } else {
                                                                t.windows_mic_status_ready
                                                            }
                                                        })
                                                        .text_size(px(11.0))
                                                        .text_color(move || {
                                                            if status_sig
                                                                .get()
                                                                .is_microphone_unavailable()
                                                            {
                                                                rgb(0xd97706).into()
                                                            } else {
                                                                theme().muted_foreground
                                                            }
                                                        }),
                                                    ),
                                            )
                                            .child(
                                                view()
                                                    .flex_row()
                                                    .items_center()
                                                    .gap(px(6.0))
                                                    .child(secondary_button(
                                                        move || locale_sig.get().t().btn_retry,
                                                        move || {
                                                            spawn_retry_capture(
                                                                g_rp.runtime.clone(),
                                                                g_rp.host.clone(),
                                                                false,
                                                                locale_sig.get_untracked(),
                                                            );
                                                        },
                                                    ))
                                                    .child(secondary_button(
                                                        move || {
                                                            locale_sig
                                                                .get()
                                                                .t()
                                                                .btn_windows_sound_settings
                                                        },
                                                        move || {
                                                            if let Err(err) = open_system_settings(
                                                                SystemSettingsPane::SystemAudioRecording,
                                                            ) {
                                                                set_feedback(
                                                                    true,
                                                                    false,
                                                                    Some(format!("{err:#}")),
                                                                );
                                                            }
                                                        },
                                                    ))
                                                    .child(secondary_button(
                                                        move || {
                                                            locale_sig.get().t().btn_mic_privacy
                                                        },
                                                        move || {
                                                            if let Err(err) = open_system_settings(
                                                                SystemSettingsPane::Microphone,
                                                            ) {
                                                                set_feedback(
                                                                    true,
                                                                    false,
                                                                    Some(format!("{err:#}")),
                                                                );
                                                            }
                                                        },
                                                    )),
                                            )
                                    },
                                )),
                        )
                        .child(
                            card()
                                .child(
                                    button()
                                        .on_press(move || {
                                            advanced_open.set(!advanced_open.get());
                                        })
                                        .flex_row()
                                        .justify_between()
                                        .items_center()
                                        .child(
                                            text(move || {
                                                let arrow = if advanced_open.get() {
                                                    "▾"
                                                } else {
                                                    "▸"
                                                };
                                                format!(
                                                    "{arrow} {}",
                                                    locale_sig
                                                        .get()
                                                        .t()
                                                        .section_advanced_diagnostics
                                                )
                                            })
                                            .text_size(px(11.0))
                                            .font_weight(FontWeight::SEMIBOLD)
                                            .text_color(move || theme().muted_foreground),
                                        )
                                        .child(
                                            text(move || {
                                                let t = locale_sig.get().t();
                                                if advanced_open.get() {
                                                    t.hide
                                                } else {
                                                    t.show
                                                }
                                            })
                                            .text_size(px(11.0))
                                            .text_color(move || theme().primary),
                                        ),
                                )
                                .child(when(
                                    move || advanced_open.get(),
                                    move || {
                                        let g_d = Arc::clone(&g_dir_btn);
                                        view()
                                            .gap(px(3.0))
                                            .pt(px(4.0))
                                            .child(section_title(move || {
                                                locale_sig.get().t().advanced_recording_params
                                            }))
                                            .child(
                                                view()
                                                    .flex_row()
                                                    .items_start()
                                                    .gap(px(8.0))
                                                    .pt(px(2.0))
                                                    .child(number_field(
                                                        move || locale_sig.get().t().preroll_secs,
                                                        move || form_sig.get().draft.preroll_secs,
                                                        move |next| form_sig.update(|f| f.edit_preroll_secs(next.to_owned())),
                                                        DEFAULT_PREROLL_PLACEHOLDER,
                                                        move || form_sig.get().draft.field_errors(locale_sig.get()).preroll_secs,
                                                    ))
                                                    .child(number_field(
                                                        move || locale_sig.get().t().end_grace_secs,
                                                        move || form_sig.get().draft.end_grace_secs,
                                                        move |next| form_sig.update(|f| f.edit_end_grace_secs(next.to_owned())),
                                                        DEFAULT_END_GRACE_PLACEHOLDER,
                                                        move || form_sig.get().draft.field_errors(locale_sig.get()).end_grace_secs,
                                                    )),
                                            )
                                            .child(
                                                view()
                                                    .flex_row()
                                                    .items_start()
                                                    .gap(px(8.0))
                                                    .child(number_field(
                                                        move || locale_sig.get().t().whitelist_hold_secs,
                                                        move || form_sig.get().draft.whitelist_trigger_hold_secs,
                                                        move |next| {
                                                            form_sig.update(|f| {
                                                                f.edit_whitelist_trigger_hold_secs(next.to_owned())
                                                            })
                                                        },
                                                        DEFAULT_WHITELIST_HOLD_PLACEHOLDER,
                                                        move || {
                                                            form_sig.get().draft.field_errors(locale_sig.get()).whitelist_hold_secs
                                                        },
                                                    ))
                                                    .child(number_field(
                                                        move || locale_sig.get().t().chunk_secs,
                                                        move || form_sig.get().draft.chunk_secs,
                                                        move |next| form_sig.update(|f| f.edit_chunk_secs(next.to_owned())),
                                                        "60",
                                                        move || form_sig.get().draft.field_errors(locale_sig.get()).chunk_secs,
                                                    )),
                                            )
                                            .child(view().pt(px(10.0)).child(section_title(move || {
                                                locale_sig.get().t().advanced_diagnostics_heading
                                            })))
                                            .child(when(
                                                move || status_sig.get().macos_tcc.is_some(),
                                                move || {
                                                    view()
                                                        .gap(px(3.0))
                                                        .child(kv_row(
                                                            move || locale_sig.get().t().kv_process_tap,
                                                            move || {
                                                                let t = locale_sig.get().t();
                                                                status_sig
                                                                    .get()
                                                                    .macos_tcc
                                                                    .map(|m| {
                                                                        if !m.tap_api_supported {
                                                                            t.tap_unavailable
                                                                        } else if m.tap_bundle_id_filter_supported {
                                                                            t.tap_ready_bundle_filter
                                                                        } else {
                                                                            t.tap_ready_pid_exclusion
                                                                        }
                                                                    })
                                                                    .unwrap_or(t.unknown)
                                                                    .to_owned()
                                                            },
                                                        ))
                                                        .child(kv_row(
                                                            move || locale_sig.get().t().kv_app_bundle_identity,
                                                            move || {
                                                                let locale = locale_sig.get();
                                                                status_sig
                                                                    .get()
                                                                    .macos_tcc
                                                                    .map(|t| {
                                                                        locale.fmt_bundle_identity(
                                                                            &t.bundle_id,
                                                                            &t.signing_status,
                                                                            t.usage_descriptions_present,
                                                                        )
                                                                    })
                                                                    .unwrap_or_else(|| locale.t().unknown.to_owned())
                                                            },
                                                        ))
                                                        .child(kv_row(
                                                            move || locale_sig.get().t().kv_active_audio_processes,
                                                            move || {
                                                                locale_sig
                                                                    .get()
                                                                    .fmt_detected_count(status_sig.get().audio_process_count)
                                                            },
                                                        ))
                                                },
                                            ))
                                            .child(when(
                                                move || status_sig.get().macos_tcc.is_none(),
                                                move || {
                                                    view()
                                                        .gap(px(3.0))
                                                        .child(kv_row(
                                                            move || locale_sig.get().t().kv_capture_engine,
                                                            move || {
                                                                locale_sig.get().t().windows_capture_engine_value.to_owned()
                                                            },
                                                        ))
                                                        .child(kv_row(
                                                            move || locale_sig.get().t().kv_active_loopback_mode,
                                                            move || {
                                                                locale_sig.get().fmt_windows_loopback_mode(
                                                                    status_sig.get().windows_loopback_mode.as_deref(),
                                                                )
                                                            },
                                                        ))
                                                        .child(kv_row(
                                                            move || locale_sig.get().t().kv_excluded_pid,
                                                            move || {
                                                                let s = status_sig.get();
                                                                match (s.windows_loopback_mode.as_deref(), s.windows_excluded_pid) {
                                                                    (_, Some(pid)) => pid.to_string(),
                                                                    (Some("device_loopback"), None) => locale_sig
                                                                        .get()
                                                                        .t()
                                                                        .windows_excluded_pid_device_fallback
                                                                        .to_owned(),
                                                                    _ => "—".to_owned(),
                                                                }
                                                            },
                                                        ))
                                                        .child(kv_row(
                                                            move || locale_sig.get().t().kv_active_audio_sessions,
                                                            move || {
                                                                locale_sig
                                                                    .get()
                                                                    .fmt_detected_count(status_sig.get().audio_process_count)
                                                            },
                                                        ))
                                                },
                                            ))
                                            .child(kv_row(
                                                move || locale_sig.get().t().kv_data_directory,
                                                move || {
                                                    status_sig
                                                        .get()
                                                        .data_dir
                                                        .display()
                                                        .to_string()
                                                },
                                            ))
                                            .child(kv_row(
                                                move || locale_sig.get().t().kv_ipc_endpoint,
                                                move || {
                                                    let s = status_sig.get();
                                                    locale_sig.get().fmt_ipc_endpoint(
                                                        &s.ipc_endpoint,
                                                        s.ipc_listening,
                                                    )
                                                },
                                            ))
                                            .child(kv_row(
                                                move || {
                                                    locale_sig.get().t().kv_drift_compensation
                                                },
                                                move || {
                                                    let t = locale_sig.get().t();
                                                    if status_sig.get().drift_compensation {
                                                        t.drift_enabled.to_owned()
                                                    } else {
                                                        t.drift_disabled_default.to_owned()
                                                    }
                                                },
                                            ))
                                            .child(kv_row(
                                                move || locale_sig.get().t().kv_watchdog_timeouts,
                                                move || {
                                                    let s = status_sig.get();
                                                    locale_sig.get().fmt_watchdog_timeouts(
                                                        s.watchdog_stall_timeout_secs,
                                                        s.watchdog_zero_timeout_secs,
                                                        s.watchdog_debounce_secs,
                                                    )
                                                },
                                            ))
                                            .child(kv_row(
                                                move || locale_sig.get().t().kv_process_rss,
                                                move || {
                                                    let rss = current_rss_mb();
                                                    if rss > 0.0 {
                                                        format!("{rss:.2} MB")
                                                    } else {
                                                        locale_sig
                                                            .get()
                                                            .t()
                                                            .unavailable
                                                            .to_owned()
                                                    }
                                                },
                                            ))
                                            .child(
                                                view()
                                                    .flex_row()
                                                    .justify_end()
                                                    .pt(px(4.0))
                                                    .child(secondary_button(
                                                        move || {
                                                            locale_sig
                                                                .get()
                                                                .t()
                                                                .btn_open_data_folder
                                                        },
                                                        move || {
                                                            if let Err(err) =
                                                                open_directory(&g_d.data_dir)
                                                            {
                                                                set_feedback(
                                                                    true,
                                                                    false,
                                                                    Some(format!("{err:#}")),
                                                                );
                                                            }
                                                        },
                                                    )),
                                            )
                                    },
                                )),
                        )
                        .child(
                            view()
                                .flex_row()
                                .justify_between()
                                .items_center()
                                .px(px(12.0))
                                .py(px(7.0))
                                .bg(move || theme().card)
                                .border_1()
                                .border_color(move || theme().border)
                                .rounded(px(10.0))
                                .child(
                                    text(move || locale_sig.get().t().language_label)
                                        .text_size(px(12.0))
                                        .font_weight(FontWeight::MEDIUM)
                                        .text_color(move || theme().foreground),
                                )
                                .child(
                                    view()
                                        .flex_row()
                                        .items_center()
                                        .gap(px(6.0))
                                        .child(choice_button(
                                            move || locale_sig.get().t().language_auto,
                                            move || language_pref_sig.get() == LanguagePreference::Auto,
                                            move || apply_lang_auto(LanguagePreference::Auto),
                                        ))
                                        .child(choice_button(
                                            move || locale_sig.get().t().language_zh_cn,
                                            move || language_pref_sig.get() == LanguagePreference::ZhCn,
                                            move || apply_lang_zh(LanguagePreference::ZhCn),
                                        ))
                                        .child(choice_button(
                                            move || locale_sig.get().t().language_en,
                                            move || language_pref_sig.get() == LanguagePreference::En,
                                            move || apply_lang_en(LanguagePreference::En),
                                        )),
                                ),
                        ),
                )
        )
        .child(
            view()
                .flex_row()
                .justify_between()
                .items_center()
                .gap(px(12.0))
                .px(px(16.0))
                .py(px(10.0))
                .bg(move || theme().card)
                .border_t_1()
                .border_color(move || theme().border)
                .child(
                    view().flex_1().child(
                        text(move || {
                            let locale = locale_sig.get();
                            if feedback_source.get() == FeedbackSource::ConnTest
                                && let Some(d) = conn_test_sig.get().display_for(locale)
                            {
                                return d.message;
                            }
                            if feedback_source.get() == FeedbackSource::OutboxFlush
                                && let Some(d) =
                                    flush_ui_sig.get().display_for(locale, &status_sig.get())
                            {
                                return d.message;
                            }
                            if revert_confirm.get() {
                                return locale.t().confirm_discard.to_owned();
                            }
                            if feedback_source.get() == FeedbackSource::EchoTip {
                                let dirty = form_sig.get().is_dirty();
                                let msg = locale.t().echo_tip_message;
                                return if dirty {
                                    format!("{} · {msg}", locale.t().unsaved_changes)
                                } else {
                                    msg.to_owned()
                                };
                            }
                            let dirty = form_sig.get().is_dirty();
                            let tone = feedback_tone.get();
                            match feedback_msg.get() {
                                Some(msg) if tone != FeedbackTone::Normal || !dirty => msg,
                                Some(msg) => format!("{} · {msg}", locale.t().unsaved_changes),
                                None if dirty => locale.t().unsaved_changes.to_owned(),
                                None => locale.t().feedback_ready.to_owned(),
                            }
                        })
                        .text_size(px(12.0))
                        .text_color(move || match feedback_tone.get() {
                            FeedbackTone::Error => theme().destructive,
                            FeedbackTone::Warning => rgb(0xd97706).into(),
                            FeedbackTone::Normal
                                if revert_confirm.get() || form_sig.get().is_dirty() =>
                            {
                                rgb(0xd97706).into()
                            }
                            FeedbackTone::Normal => theme().muted_foreground,
                        }),
                    ),
                )
                .child(
                    view()
                        .flex_row()
                        .gap(px(8.0))
                        .child(when(
                            move || revert_confirm.get(),
                            move || {
                                secondary_button(
                                    move || locale_sig.get().t().cancel,
                                    move || revert_confirm.set(false),
                                )
                            },
                        ))
                        .child(when(
                            move || form_sig.get().is_dirty() || revert_confirm.get(),
                            move || {
                                let revert_now = revert_reload.clone();
                                secondary_button(
                                    move || {
                                        let t = locale_sig.get().t();
                                        if revert_confirm.get() {
                                            t.btn_confirm_discard
                                        } else {
                                            t.btn_revert
                                        }
                                    },
                                    move || {
                                        if !revert_confirm.get_untracked() {
                                            set_feedback(false, false, None);
                                            revert_confirm.set(true);
                                            return;
                                        }
                                        revert_confirm.set(false);
                                        revert_now(true);
                                        invalidate_conn_test();
                                        set_feedback(
                                            false,
                                            false,
                                            Some(
                                                locale_sig
                                                    .get_untracked()
                                                    .t()
                                                    .feedback_reloaded_from_disk
                                                    .to_owned(),
                                            ),
                                        );
                                    },
                                )
                            },
                        ))
                        .child(
                            button()
                                .on_press(do_save)
                                .px(px(16.0))
                                .py(px(6.0))
                                .rounded(px(6.0))
                                .bg(move || theme().primary)
                                .opacity(move || {
                                    if form_sig.get().can_save() {
                                        1.0_f32
                                    } else {
                                        0.45
                                    }
                                })
                                .child(
                                    text(move || locale_sig.get().t().btn_save_settings)
                                        .text_size(px(12.0))
                                        .font_weight(FontWeight::MEDIUM)
                                        .text_color(move || theme().primary_foreground),
                                ),
                        ),
                ),
        )
                    },
                ))
        });

    view().child(heard_window)
}

fn parse_arg(args: &[String], flag: &str) -> Option<String> {
    args.windows(2)
        .find(|w| w[0] == flag)
        .map(|w| w[1].clone())
}

fn has_flag(args: &[String], flag: &str) -> bool {
    args.iter().any(|a| a == flag)
}

fn main() -> std::process::ExitCode {
    let args: Vec<String> = env::args().collect();
    let data_dir = parse_arg(&args, "--data-dir")
        .map(PathBuf::from)
        .unwrap_or_else(default_data_dir);
    if let Err(err) = fs::create_dir_all(&data_dir) {
        eprintln!(
            "heard-desktop: failed to create data dir {}: {err}",
            data_dir.display()
        );
        return std::process::ExitCode::FAILURE;
    }

    // Install termination signal handler before spawning RecorderRuntime so a SIGTERM while
    // waiting on `.config.lock` aborts initialization cleanly without leaving `control.sock`.
    let early_stop = Arc::new(AtomicBool::new(false));
    {
        let stop_sig = Arc::clone(&early_stop);
        if let Err(err) = install_termination_handler(move || {
            stop_sig.store(true, Ordering::Release);
            if let Some(g) = GLOBALS.get() {
                trigger_clean_quit(g);
            }
        }) {
            eprintln!("heard-desktop: warning: could not install signal handler: {err:#}");
        }
    }

    let host = HostChannel::new();
    let host_for_focus = host.clone();

    let mut startup = RuntimeStartupArgs::new(data_dir.clone());
    startup.server_url = parse_arg(&args, "--server-url");
    startup.auth_token = parse_arg(&args, "--auth-token");
    startup.install_signal_handler = false;
    startup.external_stop_flag = Some(Arc::clone(&early_stop));
    startup.focus_window_callback = Some(Arc::new(move || {
        let _ = host_for_focus.send(
            "desktop_cmd",
            JsonValue::String("focus_settings".to_owned()),
        );
    }));

    let runtime = match RecorderRuntime::spawn(startup) {
        Ok(rt) => rt,
        Err(err) => {
            if early_stop.load(Ordering::Acquire) {
                return std::process::ExitCode::SUCCESS;
            }
            if is_already_running_error(&err) {
                match try_send_control_request(&data_dir, &ControlRequest::FocusSettings) {
                    Ok(Some(resp)) if resp.ok => {
                        eprintln!(
                            "heard-desktop: focused already-running instance for {}",
                            data_dir.display()
                        );
                        return std::process::ExitCode::SUCCESS;
                    }
                    _ => {
                        let prefs = DesktopPrefs::load_or_default(&data_dir);
                        let locale = prefs.language.resolve(detect_system_locale());
                        let t = locale.t();
                        eprintln!(
                            "heard-desktop: {}: {}",
                            t.duplicate_launch_title, t.duplicate_launch_headless_message
                        );
                        show_native_notice_dialog(
                            t.duplicate_launch_title,
                            t.duplicate_launch_headless_message,
                        );
                        return std::process::ExitCode::FAILURE;
                    }
                }
            }
            eprintln!("heard-desktop: failed to start RecorderRuntime: {err:#}");
            return std::process::ExitCode::FAILURE;
        }
    };

    let host_for_updates = host.clone();
    runtime.subscribe_status(Arc::new(move |snap| {
        if let Ok(json_val) = serde_json::to_value(snap)
            && let Ok(nsh_val) = serde_json::from_value::<JsonValue>(json_val)
        {
            let _ = host_for_updates.send("status_update", nsh_val);
        }
    }));

    #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
    let telemetry = Arc::new(HarnessTelemetry::default());
    #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
    let _harness_guard: Option<HarnessGuard> = parse_arg(&args, "--harness-sock")
        .map(PathBuf::from)
        .and_then(|sock_path| {
            spawn_harness_socket(
                sock_path,
                host.clone(),
                runtime.clone(),
                Arc::clone(&telemetry),
            )
        });

    let open_settings_on_launch = has_flag(&args, "--open-settings");
    let globals_arc = Arc::new(AppGlobals {
        data_dir: data_dir.clone(),
        runtime: runtime.clone(),
        host: host.clone(),
        open_settings_on_launch,
        settings_open: AtomicBool::new(open_settings_on_launch),
        shutting_down: AtomicBool::new(false),
        #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
        telemetry,
    });
    let _ = GLOBALS.set(Arc::clone(&globals_arc));

    {
        let g_poll = Arc::clone(&globals_arc);
        let _ = thread::Builder::new()
            .name("heard-local-infer-poll".to_owned())
            .spawn(move || {
                let mut sub_ticks: u8 = 0;
                while !g_poll.shutting_down.load(Ordering::Acquire) {
                    thread::sleep(std::time::Duration::from_millis(250));
                    if g_poll.shutting_down.load(Ordering::Acquire) {
                        break;
                    }
                    if !g_poll.settings_open.load(Ordering::Acquire) {
                        sub_ticks = 0;
                        continue;
                    }
                    sub_ticks = sub_ticks.saturating_add(1);
                    if sub_ticks >= 16 {
                        sub_ticks = 0;
                        let _ = g_poll.host.send("local_infer_poll_tick", JsonValue::Null);
                    }
                }
            });
    }

    if early_stop.load(Ordering::Acquire) {
        runtime.shutdown_and_join();
        return std::process::ExitCode::SUCCESS;
    }

    eprintln!(
        "heard-desktop: starting pid={} data_dir={} rss_mb={:.2}",
        std::process::id(),
        data_dir.display(),
        current_rss_mb()
    );

    let exit_code = platform::run_app(
        platform::AppSource::Rust(platform::Root::of::<HeardDesktopApp>()),
        platform::AppOptions {
            app_id: APP_ID.to_owned(),
            title: APP_TITLE.to_owned(),
            size: (760, 760),
            #[cfg(target_os = "macos")]
            activation_policy: platform::ActivationPolicy::Accessory,
            #[cfg(target_os = "macos")]
            keep_alive_on_close: true,
            #[cfg(target_os = "windows")]
            skip_taskbar: true,
            data_dir: Some(data_dir),
            host,
            ..Default::default()
        },
    );

    runtime.shutdown_and_join();
    exit_code
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn state_transitions_only_clear_matching_start_or_stop_errors() {
        assert!(feedback_superseded_by_state(
            FeedbackSource::StartRecording,
            "recording"
        ));
        assert!(feedback_superseded_by_state(
            FeedbackSource::StartRecording,
            "recovering_tap"
        ));
        assert!(!feedback_superseded_by_state(
            FeedbackSource::StartRecording,
            "idle"
        ));

        assert!(feedback_superseded_by_state(
            FeedbackSource::StopRecording,
            "idle"
        ));
        assert!(feedback_superseded_by_state(
            FeedbackSource::StopRecording,
            "standby_preroll"
        ));
        assert!(!feedback_superseded_by_state(
            FeedbackSource::StopRecording,
            "recording"
        ));

        // Save/upload/sealing/validation/conn-test errors must never be wiped by recorder state changes.
        for src in [
            FeedbackSource::Other,
            FeedbackSource::ConnTest,
            FeedbackSource::Validation,
        ] {
            for state in ["idle", "standby_preroll", "recording", "recovering_tap", "sealing"] {
                assert!(!feedback_superseded_by_state(src, state));
            }
        }
        assert_eq!(
            stop_error_feedback_source("failed to seal recording: disk full"),
            FeedbackSource::Other
        );
        assert_eq!(
            stop_error_feedback_source("timed out waiting for recorder runtime stop"),
            FeedbackSource::StopRecording
        );

        assert_eq!(
            start_error_feedback_source(
                "failed to start Windows raw WASAPI microphone capture: Windows returned an error: 找不到元素。 (0x80070490)"
            ),
            FeedbackSource::MissingMic
        );
        assert_eq!(
            start_error_feedback_source(
                "failed to start Windows Device Loopback fallback: (0x80070490)"
            ),
            FeedbackSource::StartRecording
        );
        assert!(
            !feedback_superseded_by_status(FeedbackSource::MissingMic, "idle", true),
            "missing-mic tray error must remain while microphone is still unavailable"
        );
        assert!(
            !feedback_superseded_by_status(FeedbackSource::MissingMic, "standby_preroll", true),
            "missing-mic tray error must remain in standby while microphone is still unavailable"
        );
        assert!(
            feedback_superseded_by_status(FeedbackSource::MissingMic, "idle", false),
            "idle recovery snapshot must clear stale missing-mic tray error"
        );
        assert!(
            feedback_superseded_by_status(FeedbackSource::MissingMic, "standby_preroll", false),
            "standby recovery snapshot must clear stale missing-mic tray error"
        );
    }

    fn bounds(x: f32, y: f32, width: f32, height: f32) -> Bounds<Points> {
        Bounds::new(
            nsh_core::geometry::point(px(x), px(y)),
            size(px(width), px(height)),
        )
    }

    #[test]
    fn quick_start_preserves_maximized_mode_and_normal_bounds_on_restore() {
        let mut memory = SettingsPlacementMemory::default();
        let normal_bounds = bounds(120.0, 90.0, 960.0, 780.0);
        let maximized_bounds = bounds(0.0, 0.0, 1920.0, 1040.0);
        let saved_placement = WindowPlacement::new(WindowMode::Maximized, normal_bounds);
        let current = WindowState::new(maximized_bounds, saved_placement);

        assert_eq!(
            memory.enter_quick_start(Some(current)),
            Some(WindowGeometryCommand::SetPlacement(WindowPlacement::new(
                WindowMode::Normal,
                bounds(120.0, 90.0, QUICK_START_SIZE.0, QUICK_START_SIZE.1),
            )))
        );

        let quick_start_state = WindowState::new(
            bounds(120.0, 90.0, QUICK_START_SIZE.0, QUICK_START_SIZE.1),
            WindowPlacement::new(
                WindowMode::Normal,
                bounds(120.0, 90.0, QUICK_START_SIZE.0, QUICK_START_SIZE.1),
            ),
        );
        assert_eq!(memory.enter_quick_start(Some(quick_start_state)), None);

        assert_eq!(
            memory.restore_settings(Some(quick_start_state)),
            Some(WindowGeometryCommand::SetPlacement(saved_placement))
        );
        assert_eq!(memory.restore_settings(Some(quick_start_state)), None);

        memory.observe_window_state(current);
        assert_eq!(memory.phase, PlacementPhase::Idle);
    }

    #[test]
    fn quick_start_exits_and_restores_full_screen_placement() {
        let mut memory = SettingsPlacementMemory::default();
        let normal_bounds = bounds(200.0, 140.0, 880.0, 820.0);
        let full_screen_bounds = bounds(0.0, 0.0, 2560.0, 1440.0);
        let saved_placement = WindowPlacement::new(WindowMode::FullScreen, normal_bounds);
        let current = WindowState::new(full_screen_bounds, saved_placement);
        let quick_start_state = WindowState::new(
            bounds(200.0, 140.0, QUICK_START_SIZE.0, QUICK_START_SIZE.1),
            WindowPlacement::new(
                WindowMode::Normal,
                bounds(200.0, 140.0, QUICK_START_SIZE.0, QUICK_START_SIZE.1),
            ),
        );

        assert_eq!(
            memory.enter_quick_start(Some(current)),
            Some(WindowGeometryCommand::SetPlacement(WindowPlacement::new(
                WindowMode::Normal,
                bounds(200.0, 140.0, QUICK_START_SIZE.0, QUICK_START_SIZE.1),
            )))
        );
        assert_eq!(
            memory.restore_settings(Some(quick_start_state)),
            Some(WindowGeometryCommand::SetPlacement(saved_placement))
        );

        memory.observe_window_state(WindowState::new(
            normal_bounds,
            WindowPlacement::new(WindowMode::Normal, normal_bounds),
        ));
        assert!(matches!(memory.phase, PlacementPhase::RestoringSettings(_)));

        memory.observe_window_state(current);
        assert_eq!(memory.phase, PlacementPhase::Idle);
    }

    #[test]
    fn quick_start_shrinks_normal_window_and_restores_size_without_moving_origin() {
        let mut memory = SettingsPlacementMemory::default();
        let first_bounds = bounds(80.0, 60.0, 900.0, 840.0);
        let first_state = WindowState::new(
            first_bounds,
            WindowPlacement::new(WindowMode::Normal, first_bounds),
        );
        let quick_start_state = WindowState::new(
            bounds(80.0, 60.0, QUICK_START_SIZE.0, QUICK_START_SIZE.1),
            WindowPlacement::new(
                WindowMode::Normal,
                bounds(80.0, 60.0, QUICK_START_SIZE.0, QUICK_START_SIZE.1),
            ),
        );

        assert_eq!(
            memory.enter_quick_start(Some(first_state)),
            Some(WindowGeometryCommand::SetBounds(frame_with_size(
                QUICK_START_SIZE
            )))
        );
        assert_eq!(
            memory.restore_settings(Some(quick_start_state)),
            Some(WindowGeometryCommand::SetBounds(frame_with_size((
                900.0, 840.0
            ))))
        );
        memory.observe_window_state(first_state);
        assert_eq!(memory.phase, PlacementPhase::Idle);

        let second_bounds = bounds(300.0, 100.0, 1020.0, 860.0);
        let second_placement = WindowPlacement::new(WindowMode::Maximized, second_bounds);
        let second_state = WindowState::new(bounds(0.0, 0.0, 1920.0, 1040.0), second_placement);
        assert_eq!(
            memory.enter_quick_start(Some(second_state)),
            Some(WindowGeometryCommand::SetPlacement(WindowPlacement::new(
                WindowMode::Normal,
                bounds(300.0, 100.0, QUICK_START_SIZE.0, QUICK_START_SIZE.1),
            )))
        );
        assert_eq!(
            memory.restore_settings(Some(quick_start_state)),
            Some(WindowGeometryCommand::SetPlacement(second_placement))
        );
    }

    #[test]
    fn rapid_toggle_before_async_restore_settles_preserves_placement_and_serializes_order() {
        let mut memory = SettingsPlacementMemory::default();
        let normal_bounds = bounds(120.0, 90.0, 960.0, 780.0);
        let maximized_bounds = bounds(0.0, 0.0, 1920.0, 1040.0);
        let saved_placement = WindowPlacement::new(WindowMode::Maximized, normal_bounds);
        let maximized_state = WindowState::new(maximized_bounds, saved_placement);
        let quick_bounds = bounds(120.0, 90.0, QUICK_START_SIZE.0, QUICK_START_SIZE.1);
        let quick_state = WindowState::new(
            quick_bounds,
            WindowPlacement::new(WindowMode::Normal, quick_bounds),
        );

        assert_eq!(
            memory.enter_quick_start(Some(maximized_state)),
            Some(WindowGeometryCommand::SetPlacement(WindowPlacement::new(
                WindowMode::Normal,
                quick_bounds,
            )))
        );
        assert_eq!(
            memory.restore_settings(Some(quick_state)),
            Some(WindowGeometryCommand::SetPlacement(saved_placement))
        );

        assert_eq!(
            memory.enter_quick_start(Some(quick_state)),
            Some(WindowGeometryCommand::SetPlacement(WindowPlacement::new(
                WindowMode::Normal,
                quick_bounds,
            )))
        );
        assert_eq!(
            memory.restore_settings(Some(quick_state)),
            Some(WindowGeometryCommand::SetPlacement(saved_placement))
        );
        memory.observe_window_state(maximized_state);
        assert_eq!(memory.phase, PlacementPhase::Idle);

        assert_eq!(
            memory.enter_quick_start(Some(maximized_state)),
            Some(WindowGeometryCommand::SetPlacement(WindowPlacement::new(
                WindowMode::Normal,
                quick_bounds,
            )))
        );
        assert_eq!(
            memory.restore_settings(Some(maximized_state)),
            Some(WindowGeometryCommand::SetPlacement(saved_placement))
        );
        memory.observe_window_state(maximized_state);
        assert!(matches!(memory.phase, PlacementPhase::RestoringSettings(_)));
        assert_eq!(
            memory.enter_quick_start(Some(maximized_state)),
            Some(WindowGeometryCommand::SetPlacement(WindowPlacement::new(
                WindowMode::Normal,
                quick_bounds,
            )))
        );
        assert_eq!(
            memory.restore_settings(Some(maximized_state)),
            Some(WindowGeometryCommand::SetPlacement(saved_placement))
        );
        memory.observe_window_state(quick_state);
        assert!(matches!(memory.phase, PlacementPhase::RestoringSettings(_)));
        memory.observe_window_state(maximized_state);
        assert_eq!(memory.phase, PlacementPhase::Idle);
    }

    #[test]
    fn rapid_normal_toggle_and_clamped_restore_preserve_settings_size() {
        let mut memory = SettingsPlacementMemory::default();
        let settings_bounds = bounds(100.0, 100.0, 900.0, 840.0);
        let settings_state = WindowState::new(
            settings_bounds,
            WindowPlacement::new(WindowMode::Normal, settings_bounds),
        );
        let resized_quick_bounds = bounds(100.0, 100.0, 600.0, 400.0);
        let resized_quick_state = WindowState::new(
            resized_quick_bounds,
            WindowPlacement::new(WindowMode::Normal, resized_quick_bounds),
        );

        assert_eq!(
            memory.enter_quick_start(Some(settings_state)),
            Some(WindowGeometryCommand::SetBounds(frame_with_size(
                QUICK_START_SIZE
            )))
        );
        assert_eq!(
            memory.restore_settings(Some(resized_quick_state)),
            Some(WindowGeometryCommand::SetBounds(frame_with_size((
                900.0, 840.0
            ))))
        );
        assert_eq!(
            memory.enter_quick_start(Some(resized_quick_state)),
            Some(WindowGeometryCommand::SetBounds(frame_with_size(
                QUICK_START_SIZE
            )))
        );
        assert_eq!(
            memory.restore_settings(Some(resized_quick_state)),
            Some(WindowGeometryCommand::SetBounds(frame_with_size((
                900.0, 840.0
            ))))
        );

        let clamped_bounds = bounds(100.0, 100.0, 900.0, 728.0);
        memory.observe_window_state(WindowState::new(
            clamped_bounds,
            WindowPlacement::new(WindowMode::Normal, clamped_bounds),
        ));
        assert_eq!(memory.phase, PlacementPhase::Idle);
    }

    #[test]
    fn quick_start_handles_missing_and_invalid_window_state_gracefully() {
        let mut memory = SettingsPlacementMemory::default();
        assert_eq!(
            memory.enter_quick_start(None),
            Some(WindowGeometryCommand::SetBounds(frame_with_size(
                QUICK_START_SIZE
            )))
        );
        assert_eq!(
            memory.restore_settings(None),
            Some(WindowGeometryCommand::SetBounds(frame_with_size(
                DEFAULT_SETTINGS_SIZE
            )))
        );
        let default_bounds = bounds(40.0, 40.0, DEFAULT_SETTINGS_SIZE.0, DEFAULT_SETTINGS_SIZE.1);
        memory.observe_window_state(WindowState::new(
            default_bounds,
            WindowPlacement::new(WindowMode::Normal, default_bounds),
        ));
        assert_eq!(memory.phase, PlacementPhase::Idle);

        let invalid_state = WindowState::new(
            bounds(0.0, 0.0, 0.0, 0.0),
            WindowPlacement::new(WindowMode::Maximized, bounds(f32::NAN, 0.0, -10.0, 0.0)),
        );
        assert_eq!(
            memory.enter_quick_start(Some(invalid_state)),
            Some(WindowGeometryCommand::SetBounds(frame_with_size(
                QUICK_START_SIZE
            )))
        );
        assert_eq!(
            memory.restore_settings(None),
            Some(WindowGeometryCommand::SetBounds(frame_with_size(
                DEFAULT_SETTINGS_SIZE
            )))
        );
        memory.observe_window_state(WindowState::new(
            default_bounds,
            WindowPlacement::new(WindowMode::Normal, default_bounds),
        ));
        assert_eq!(memory.phase, PlacementPhase::Idle);

        let fallback_bounds = bounds(50.0, 40.0, 1280.0, 720.0);
        let partial_state = WindowState::new(
            fallback_bounds,
            WindowPlacement::new(WindowMode::Maximized, bounds(0.0, 0.0, 0.0, 0.0)),
        );
        assert_eq!(
            memory.enter_quick_start(Some(partial_state)),
            Some(WindowGeometryCommand::SetPlacement(WindowPlacement::new(
                WindowMode::Normal,
                bounds(50.0, 40.0, QUICK_START_SIZE.0, QUICK_START_SIZE.1),
            )))
        );
        assert_eq!(
            memory.restore_settings(None),
            Some(WindowGeometryCommand::SetPlacement(WindowPlacement::new(
                WindowMode::Maximized,
                fallback_bounds,
            )))
        );
    }

    #[test]
    fn tray_feedback_effect_notifies_on_warning_and_error_and_clears_only_on_normal() {
        assert_eq!(
            tray_feedback_effect(FeedbackTone::Warning, true),
            TrayFeedbackEffect::Notify {
                id: "heard-tray-warning",
                is_warning: true,
            }
        );
        assert_eq!(
            tray_feedback_effect(FeedbackTone::Error, true),
            TrayFeedbackEffect::Notify {
                id: "heard-tray-error",
                is_warning: false,
            }
        );
        assert_eq!(
            tray_feedback_effect(FeedbackTone::Normal, true),
            TrayFeedbackEffect::Clear
        );
        assert_eq!(
            tray_feedback_effect(FeedbackTone::Warning, false),
            TrayFeedbackEffect::None
        );
    }

    #[test]
    fn retry_capture_success_feedback_distinguishes_endpoint_probe_from_full_capture() {
        for locale in [Locale::En, Locale::ZhCn] {
            let full = retry_capture_success_feedback(RetryCaptureOutcome::CaptureReady, locale);
            let probe =
                retry_capture_success_feedback(RetryCaptureOutcome::InputDeviceDetected, locale);
            assert_eq!(full, locale.t().feedback_mic_ready);
            assert_eq!(probe, locale.t().feedback_mic_detected);
            assert_ne!(full, probe);
        }
    }

    #[test]
    fn zero_preroll_missing_mic_save_warning_classified_as_missing_mic_and_clears_on_recovery() {
        let missing_mic_warning = ConfigApplyWarning {
            kind: ConfigApplyWarningKind::StandbyPreRollStartFailed,
            detail: "no active microphone or default audio input device available: 0x80070490"
                .to_owned(),
        };
        let uploader_warning = ConfigApplyWarning {
            kind: ConfigApplyWarningKind::UploaderReconfigureFailed,
            detail: "invalid server url".to_owned(),
        };
        let busy_standby_warning = ConfigApplyWarning {
            kind: ConfigApplyWarningKind::StandbyPreRollStartFailed,
            detail: "AUDCLNT_E_DEVICE_IN_USE".to_owned(),
        };

        let mic_only_source = warnings_feedback_source(std::slice::from_ref(&missing_mic_warning));
        assert_eq!(mic_only_source, FeedbackSource::MissingMic);
        assert!(
            !feedback_should_clear_on_status_change(
                FeedbackTone::Warning,
                mic_only_source,
                "idle",
                true
            ),
            "missing-mic save warning must stay visible while mic is still unavailable"
        );
        assert!(
            feedback_should_clear_on_status_change(
                FeedbackTone::Warning,
                mic_only_source,
                "idle",
                false
            ),
            "missing-mic save warning must clear automatically once capture recovers"
        );

        let unrelated_source = warnings_feedback_source(std::slice::from_ref(&uploader_warning));
        assert_eq!(unrelated_source, FeedbackSource::Other);
        assert!(
            !feedback_should_clear_on_status_change(
                FeedbackTone::Warning,
                unrelated_source,
                "idle",
                false
            ),
            "unrelated save warning must remain intact after mic recovery"
        );

        let busy_source = warnings_feedback_source(std::slice::from_ref(&busy_standby_warning));
        assert_eq!(busy_source, FeedbackSource::Other);

        let mixed_source = warnings_feedback_source(&[missing_mic_warning, uploader_warning]);
        assert_eq!(
            mixed_source,
            FeedbackSource::Other,
            "mixed save warnings must not wipe unrelated save warnings on mic recovery"
        );
    }

    #[test]
    fn platform_alert_notifier_suppresses_repeat_mic_disconnect_until_capture_recovers() {
        let make_status = |avail: CaptureAvailability, alerts: Vec<PlatformAlert>| {
            let mut s = RuntimeStatusSnapshot::initial(
                &RuntimeStartupArgs::new(std::path::PathBuf::from("/tmp/heard-notifier-test")),
                &RecorderConfig::default(),
                true,
            );
            s.state = "standby_preroll".to_owned();
            s.capture_availability = avail;
            s.alerts = alerts;
            s
        };
        let mic_alert = PlatformAlert {
            kind: PlatformAlertKind::MicrophoneUnavailable,
            title: "No Microphone Detected".to_owned(),
            message: "connect mic".to_owned(),
            silent_secs: None,
        };

        let mut notifier = PlatformAlertNotifierState::default();

        // First disconnect pops notification once.
        let s1 = make_status(CaptureAvailability::NoInputDevice, vec![mic_alert.clone()]);
        assert_eq!(notifier.observe(&s1), Some(mic_alert.clone()));

        // User dismisses banner while still disconnected -> no notification, latch stays set.
        notifier.mark_dismissed(&s1);
        let s2 = make_status(CaptureAvailability::NoInputDevice, Vec::new());
        assert_eq!(notifier.observe(&s2), None);

        // Background rebuild retry re-emits MicrophoneUnavailable in same episode -> suppressed!
        let s3 = make_status(CaptureAvailability::NoInputDevice, vec![mic_alert.clone()]);
        assert_eq!(notifier.observe(&s3), None);

        // Capture recovers to Ready -> dismissal latch resets cleanly.
        let s4 = make_status(CaptureAvailability::Ready, Vec::new());
        assert_eq!(notifier.observe(&s4), None);

        // Subsequent new disconnect episode pops notification again.
        let s5 = make_status(CaptureAvailability::NoInputDevice, vec![mic_alert.clone()]);
        assert_eq!(notifier.observe(&s5), Some(mic_alert));
    }

    #[test]
    fn outbox_flush_bottom_bar_and_tray_rules_protect_unrelated_errors_and_remaining_failed_en_and_zh()
    {
        use heard_recorder::runtime::OutboxFlushSnapshot;

        let make_flush_snap = |seq: u64,
                               trigger_seq: u64,
                               uploaded: usize,
                               retryable_failed: usize,
                               permanent_failed: usize,
                               remaining_pending: usize,
                               remaining_failed: usize,
                               last_error_kind: Option<&str>| {
            OutboxFlushSnapshot {
                seq,
                trigger_seq,
                ignore_backoff: true,
                attempted: uploaded + retryable_failed + permanent_failed,
                uploaded,
                deduplicated: 0,
                retryable_failed,
                permanent_failed,
                remaining_pending,
                remaining_failed,
                completed_at: "2026-12-21T00:00:00Z".to_owned(),
                last_error_kind: last_error_kind.map(str::to_owned),
                error: None,
            }
        };

        for locale in [Locale::En, Locale::ZhCn] {
            // --- P2 #1: Background retry must never clobber an unrelated non-flush Error ---
            let mut status = RuntimeStatusSnapshot::initial(
                &RuntimeStartupArgs::new(std::path::PathBuf::from("/tmp/heard-flush-guard-test")),
                &RecorderConfig::default(),
                true,
            );
            status.server_configured = true;
            status.outbox_pending = 1;
            status.outbox_flushing = true;

            let mut flush_ui = OutboxFlushUiState::default();
            let req_id = flush_ui.begin_request(true).unwrap();
            let mut bottom_source = FeedbackSource::OutboxFlush;
            let mut bottom_tone = FeedbackTone::Normal;
            let mut bottom_msg = flush_ui
                .display_for(locale, &status)
                .map(|d| d.message);
            assert_eq!(bottom_source, FeedbackSource::OutboxFlush);
            assert_eq!(bottom_tone, FeedbackTone::Normal);
            assert_eq!(
                bottom_msg.as_deref(),
                Some(locale.t().feedback_outbox_flush_triggered)
            );

            let _ = flush_ui.on_request_accepted(req_id, 1, &status, locale);

            // Unrelated Save error takes over the bottom bar while flush is in flight.
            let save_err = match locale {
                Locale::En => "SAVE_ERROR_SENTINEL_En",
                Locale::ZhCn => "保存失败哨兵_Zh",
            };
            flush_ui.relinquish_bottom_bar();
            bottom_source = FeedbackSource::Other;
            bottom_tone = FeedbackTone::Error;
            bottom_msg = Some(save_err.to_owned());

            // In-flight manual flush finishes cleanly -> bottom bar stays on save_err.
            status.outbox_flushing = false;
            status.outbox_pending = 0;
            status.last_outbox_flush = Some(make_flush_snap(1, 1, 1, 0, 0, 0, 0, None));
            if let Some(OutboxFlushTransition::Finished {
                display,
                owns_bottom_bar,
                ..
            }) = flush_ui.reconcile_status(&status, locale)
                && should_update_bottom_bar_for_outbox_flush(owns_bottom_bar, bottom_source)
            {
                bottom_source = FeedbackSource::OutboxFlush;
                bottom_tone = feedback_tone_for_outbox_flush(display.tone);
                bottom_msg = Some(display.message);
            }
            assert_eq!(bottom_source, FeedbackSource::Other);
            assert_eq!(bottom_tone, FeedbackTone::Error);
            assert_eq!(bottom_msg.as_deref(), Some(save_err));

            // Subsequent unrelated background retry fails offline -> must emit None and keep save_err.
            status.outbox_pending = 1;
            status.last_outbox_flush = Some(make_flush_snap(
                2,
                1,
                0,
                1,
                0,
                1,
                0,
                Some("network_or_io_error"),
            ));
            assert_eq!(flush_ui.reconcile_status(&status, locale), None);
            assert_eq!(bottom_source, FeedbackSource::Other);
            assert_eq!(bottom_tone, FeedbackTone::Error);
            assert_eq!(bottom_msg.as_deref(), Some(save_err));

            // Defense-in-depth: even if owns_bottom_bar were false or source were non-OutboxFlush,
            // bottom bar helper never permits clobbering.
            assert!(!should_update_bottom_bar_for_outbox_flush(
                false,
                FeedbackSource::OutboxFlush
            ));
            assert!(!should_update_bottom_bar_for_outbox_flush(
                true,
                FeedbackSource::Other
            ));
            assert!(should_update_bottom_bar_for_outbox_flush(
                true,
                FeedbackSource::OutboxFlush
            ));

            // --- P2 #2: Retry recovery with remaining_failed > 0 keeps Warning & tray error ---
            let mut status2 = status.clone();
            status2.outbox_pending = 2;
            status2.outbox_failed = 0;
            status2.outbox_flushing = true;
            status2.last_outbox_flush = None;

            let mut flush_ui2 = OutboxFlushUiState::default();
            let req2 = flush_ui2.begin_request(true).unwrap();
            let _ = flush_ui2.on_request_accepted(req2, 10, &status2, locale);

            let tray_err_src_initial = FeedbackSource::Other;

            // Pass 1: 413 permanent + 503 retryable -> tray error set and notified.
            status2.outbox_flushing = false;
            status2.outbox_pending = 1;
            status2.outbox_failed = 1;
            status2.last_outbox_flush = Some(make_flush_snap(
                10,
                10,
                0,
                1,
                1,
                1,
                1,
                Some("http_503_service_unavailable"),
            ));
            let tr1 = flush_ui2.reconcile_status(&status2, locale).unwrap();
            let OutboxFlushTransition::Finished {
                display: d1,
                from_tray: ft1,
                owns_bottom_bar: ob1,
            } = tr1
            else {
                panic!("expected Finished");
            };
            assert!(ft1 && ob1);
            let tone1 = feedback_tone_for_outbox_flush(d1.tone);
            assert_eq!(tone1, FeedbackTone::Error);
            assert_eq!(
                outbox_flush_finish_tray_action(
                    tone1,
                    ft1,
                    status2.outbox_failed,
                    tray_err_src_initial
                ),
                OutboxTrayErrorAction::Notify {
                    id: "heard-tray-error",
                    is_warning: false,
                }
            );
            let tray_err_src = FeedbackSource::OutboxFlush;
            let tray_err_after_pass1 = Some(d1.message);
            assert!(tray_err_after_pass1.is_some());

            // Pass 2: Background retry succeeds for 503 while 413 remains failed in outbox.
            status2.outbox_pending = 0;
            status2.outbox_failed = 1;
            status2.last_outbox_flush = Some(make_flush_snap(11, 10, 1, 0, 0, 0, 1, None));
            let tr2 = flush_ui2.reconcile_status(&status2, locale).unwrap();
            let OutboxFlushTransition::Finished {
                display: d2,
                from_tray: ft2,
                owns_bottom_bar: ob2,
            } = tr2
            else {
                panic!("expected Finished");
            };
            assert!(!ft2 && ob2);
            let tone2 = feedback_tone_for_outbox_flush(d2.tone);
            assert_eq!(tone2, FeedbackTone::Warning);
            match locale {
                Locale::En => {
                    assert!(!d2.message.contains("Upload complete"));
                    assert!(d2.message.contains("1 recording still failed"));
                }
                Locale::ZhCn => {
                    assert!(!d2.message.contains("上传完成"));
                    assert!(d2.message.contains("仍有 1 条永久失败"));
                }
            }
            assert_eq!(
                outbox_flush_finish_tray_action(tone2, ft2, status2.outbox_failed, tray_err_src),
                OutboxTrayErrorAction::RefreshWithoutNotify,
                "tray upload error must remain visible and refresh while remaining_failed > 0"
            );
            let tray_err_after_pass2 = Some(d2.message);
            assert!(tray_err_after_pass2.is_some());

            // Defense-in-depth: Normal tone with outbox_failed > 0 must never clear tray error;
            // Normal tone with outbox_failed == 0 clears OutboxFlush tray error cleanly.
            assert_eq!(
                outbox_flush_finish_tray_action(
                    FeedbackTone::Normal,
                    false,
                    1,
                    FeedbackSource::OutboxFlush
                ),
                OutboxTrayErrorAction::None
            );
            assert_eq!(
                outbox_flush_finish_tray_action(
                    FeedbackTone::Normal,
                    false,
                    0,
                    FeedbackSource::OutboxFlush
                ),
                OutboxTrayErrorAction::Clear
            );
        }
    }

    #[test]
    fn echo_tip_bottom_bar_never_clobbers_unresolved_error_or_active_operations() {
        // Unresolved Error on the bottom bar must NEVER be clobbered by a gentle echo tip.
        for src in [
            FeedbackSource::Other,
            FeedbackSource::Validation,
            FeedbackSource::StartRecording,
            FeedbackSource::StopRecording,
            FeedbackSource::OutboxFlush,
            FeedbackSource::ConnTest,
            FeedbackSource::MissingMic,
        ] {
            assert!(
                !should_surface_echo_tip_in_bottom_bar(
                    FeedbackTone::Error,
                    src,
                    false,
                    false,
                    false
                ),
                "echo tip must never clobber unresolved Error for source {src:?}"
            );
        }

        // Unrelated active Warning, revert confirm, active outbox flush, or active conn test
        // must also remain undisturbed.
        assert!(!should_surface_echo_tip_in_bottom_bar(
            FeedbackTone::Warning,
            FeedbackSource::MissingMic,
            false,
            false,
            false
        ));
        assert!(!should_surface_echo_tip_in_bottom_bar(
            FeedbackTone::Warning,
            FeedbackSource::OutboxFlush,
            false,
            false,
            false
        ));
        assert!(!should_surface_echo_tip_in_bottom_bar(
            FeedbackTone::Normal,
            FeedbackSource::OutboxFlush,
            true,
            false,
            false
        ));
        assert!(!should_surface_echo_tip_in_bottom_bar(
            FeedbackTone::Normal,
            FeedbackSource::ConnTest,
            false,
            true,
            false
        ));
        assert!(!should_surface_echo_tip_in_bottom_bar(
            FeedbackTone::Normal,
            FeedbackSource::Other,
            false,
            false,
            true
        ));

        // Idle/normal bottom bar (or replacing a prior EchoTip) allows surfacing the gentle tip.
        assert!(should_surface_echo_tip_in_bottom_bar(
            FeedbackTone::Normal,
            FeedbackSource::Other,
            false,
            false,
            false
        ));
        assert!(should_surface_echo_tip_in_bottom_bar(
            FeedbackTone::Warning,
            FeedbackSource::EchoTip,
            false,
            false,
            false
        ));

        // FeedbackSource::EchoTip serialization and non-superseding invariants.
        assert_eq!(
            FeedbackSource::from_str(FeedbackSource::EchoTip.as_str()),
            FeedbackSource::EchoTip
        );
        assert!(!feedback_superseded_by_status(
            FeedbackSource::EchoTip,
            "recording",
            false
        ));
    }
}
