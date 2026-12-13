#![cfg_attr(target_os = "windows", windows_subsystem = "windows")]

use heard_desktop::i18n::{DesktopPrefs, LanguagePreference, Locale};
use heard_desktop::model::{
    AppRuleMembership, ConnectionTestState, ConnectionTestTone, DEFAULT_END_GRACE_PLACEHOLDER,
    DEFAULT_WHITELIST_HOLD_PLACEHOLDER, ProbeContext, QuickStartDraft, SettingsDraft,
    SettingsFormState, StatusTone, TokenEditAction, TrayPresentation,
    active_audio_app_rule_membership, app_rule_membership, effective_server_url_for_ui,
    filter_active_audio_apps, filter_builtin_blacklist_entries, filter_builtin_meeting_apps,
    filter_installed_apps, format_active_audio_row_title, localized_alert_display, primary_alert,
    truncate_display_text, validated_web_console_url_for_settings,
    validated_web_console_url_for_status,
};
use heard_desktop::platform::{
    InstalledApp, SystemSettingsPane, detect_system_locale, discover_installed_apps,
    open_directory, open_http_url, open_system_settings,
};
use heard_desktop::tray::{TrayActions, mount_tray};
use heard_recorder::cli::{AudioCodec, RecorderConfig};
use heard_recorder::current_rss_mb;
use heard_recorder::meta::default_data_dir;
use heard_recorder::runtime::{
    ActiveAudioAppSnapshot, PlatformAlertKind, RecorderRuntime, RecorderRuntimeHandle,
    RuntimeStartupArgs, RuntimeStatusSnapshot, install_termination_handler,
};
use heard_recorder::uploader::{ServerConnectionReport, probe_server_connection};
use nsh_base::{button, switch, theme};
use nsh_core::color::rgb;
use nsh_core::desktop::WindowAttributes;
use nsh_core::element::desktop::{
    Window, current_window, on_quit_request, on_reopen, quit as nsh_quit, set_tray,
    window as app_window,
};
use nsh_core::element::{Input, on_host_event, show_notification};
use nsh_core::geometry::{px, size};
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
    let runtime = g.runtime.clone();
    let host = g.host.clone();
    let _ = thread::Builder::new()
        .name("heard-desktop-shutdown".to_owned())
        .spawn(move || {
            runtime.shutdown_and_join();
            let _ = host.send("desktop_cmd", JsonValue::String("final_quit".to_owned()));
        });
}

fn emit_feedback(
    host: &HostChannel,
    is_error: bool,
    from_tray: bool,
    message: impl Into<String>,
) {
    let payload = serde_json::json!({
        "is_error": is_error,
        "from_tray": from_tray,
        "message": message.into(),
    });
    if let Ok(json_val) = serde_json::from_value::<JsonValue>(payload) {
        let _ = host.send("ui_feedback", json_val);
    }
}

fn emit_save_done(host: &HostChannel, save_seq: u64) {
    let payload = serde_json::json!({ "save_seq": save_seq });
    if let Ok(json_val) = serde_json::from_value::<JsonValue>(payload) {
        let _ = host.send("save_done", json_val);
    }
}

fn emit_save_failed(host: &HostChannel, save_seq: u64) {
    let payload = serde_json::json!({ "save_seq": save_seq });
    if let Ok(json_val) = serde_json::from_value::<JsonValue>(payload) {
        let _ = host.send("save_failed", json_val);
    }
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

const INSTALLED_APPS_RENDER_CAP: usize = 40;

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

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum ActiveWindowMode {
    Hidden,
    Settings,
    QuickStart,
}

#[component]
pub fn HeardDesktopApp() -> impl IntoElement {
    let g = Arc::clone(globals());
    let initial_status = g.runtime.status_snapshot();
    let initial_form = SettingsFormState::from_load_result(RecorderConfig::load(&g.data_dir));
    let initial_prefs = DesktopPrefs::load_or_default(&g.data_dir);
    let language_pref_sig = signal(initial_prefs.language);
    let locale_sig = signal(initial_prefs.language.resolve(detect_system_locale()));

    let status_sig = signal(initial_status);
    // Single lazy-mounted native window reused for both Settings and Quick-Start. Using one
    // user NSWindow avoids both nsh's duplicate-NSWindow close leak and AppKit re-surfacing a
    // hidden sibling NSWindow when another window orders out.
    let window_mounted = signal(g.open_settings_on_launch);
    let window_mode = signal(if g.open_settings_on_launch {
        ActiveWindowMode::Settings
    } else {
        ActiveWindowMode::Hidden
    });
    let settings_visible = signal(g.open_settings_on_launch);
    let window_focus_tick = signal(0u64);
    let advanced_open = signal(false);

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
    let quick_dialog_draft_sig = signal(QuickStartDraft::default());
    let settings_quick_draft_sig = signal(QuickStartDraft::default());

    let feedback_msg = signal(None::<String>);
    let feedback_is_error = signal(false);
    let feedback_from_conn_test = signal(false);
    let last_tray_error = signal(None::<String>);

    let set_feedback = move |is_err: bool, from_conn_test: bool, msg: Option<String>| {
        feedback_from_conn_test.set(from_conn_test);
        feedback_is_error.set(is_err);
        feedback_msg.set(msg);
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
        if feedback_from_conn_test.get_untracked() {
            set_feedback(false, false, None);
        }
    };

    let reconcile_conn_test_context = move || {
        let ctx = ProbeContext::from_state(&form_sig.get_untracked(), &status_sig.get_untracked());
        let mut invalidated = false;
        conn_test_sig.update(|st| {
            invalidated = st.reconcile_context(&ctx);
        });
        if invalidated && feedback_from_conn_test.get_untracked() {
            set_feedback(false, false, None);
        }
    };

    effect(move || {
        settings_visible.set(window_mode.get() == ActiveWindowMode::Settings);
    });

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

    if g.open_settings_on_launch {
        trigger_installed_apps_scan();
    }

    let open_or_focus_settings = {
        let g_open = Arc::clone(&g);
        let scan_apps = trigger_installed_apps_scan.clone();
        move |force_reload: bool| {
            let currently_visible = window_mode.get_untracked() == ActiveWindowMode::Settings;
            let currently_dirty = form_sig.with_untracked(SettingsFormState::is_dirty);
            if force_reload || (!currently_visible && !currently_dirty) {
                let res = RecorderConfig::load(&g_open.data_dir);
                form_sig.update(|f| f.reload_from_disk(res));
            }
            status_sig.set(g_open.runtime.status_snapshot());
            if !installed_apps_loaded_once.get_untracked() {
                scan_apps();
            }
            if force_reload {
                invalidate_conn_test();
            } else {
                reconcile_conn_test_context();
            }
            if !feedback_is_error.get_untracked() {
                set_feedback(false, false, None);
            }
            window_mounted.set(true);
            window_mode.set(ActiveWindowMode::Settings);
            window_focus_tick.update(|n| *n = n.wrapping_add(1));
        }
    };

    let open_quick_start = move || {
        window_mounted.set(true);
        window_mode.set(ActiveWindowMode::QuickStart);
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
        });
    }

    on_host_event("status_update", move |val| {
        if let Ok(json_val) = serde_json::to_value(val)
            && let Ok(snap) = serde_json::from_value::<RuntimeStatusSnapshot>(json_val)
        {
            status_sig.set(snap);
            reconcile_conn_test_context();
        }
    });

    {
        let last_notified_alert: Rc<RefCell<Option<PlatformAlertKind>>> = Rc::new(RefCell::new(None));
        effect(move || {
            let status = status_sig.get();
            let current = primary_alert(&status.alerts).cloned();
            let mut prev = last_notified_alert.borrow_mut();
            match current {
                Some(alert) => {
                    if prev.as_ref() != Some(&alert.kind) {
                        *prev = Some(alert.kind.clone());
                        let (title, message) =
                            localized_alert_display(&alert, locale_sig.get_untracked());
                        drop(show_notification(Notification::new(
                            "heard-platform-alert",
                            title,
                            message,
                        )));
                    }
                }
                None => {
                    *prev = None;
                }
            }
        });
    }

    on_host_event("ui_feedback", move |val| {
        if let Ok(json_val) = serde_json::to_value(val) {
            let is_err = json_val
                .get("is_error")
                .and_then(|v| v.as_bool())
                .unwrap_or(false);
            let from_tray = json_val
                .get("from_tray")
                .and_then(|v| v.as_bool())
                .unwrap_or(false);
            if let Some(msg) = json_val.get("message").and_then(|v| v.as_str()) {
                set_feedback(is_err, false, Some(msg.to_owned()));
                if is_err && from_tray {
                    last_tray_error.set(Some(msg.to_owned()));
                    drop(show_notification(Notification::new(
                        "heard-tray-error",
                        locale_sig.get_untracked().t().notification_tray_error_title,
                        msg,
                    )));
                } else if !is_err && from_tray {
                    last_tray_error.set(None);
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
        on_host_event("save_done", move |val| {
            let save_seq = serde_json::to_value(val)
                .ok()
                .and_then(|v| v.get("save_seq").and_then(|r| r.as_u64()));
            if let Some(seq) = save_seq {
                let res = RecorderConfig::load(&g_sd.data_dir);
                form_sig.update(|f| f.apply_save_done(seq, res));
                reconcile_conn_test_context();
            }
        });
    }

    on_host_event("save_failed", move |val| {
        let save_seq = serde_json::to_value(val)
            .ok()
            .and_then(|v| v.get("save_seq").and_then(|r| r.as_u64()));
        if let Some(seq) = save_seq {
            form_sig.update(|f| f.discard_failed_save(seq));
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

    on_host_event("connection_test_done", move |val| {
        if let Ok(json_val) = serde_json::to_value(val)
            && let Some(seq) = json_val.get("seq").and_then(|v| v.as_u64())
            && let Some(report_val) = json_val.get("report").cloned()
            && let Ok(report) = serde_json::from_value::<ServerConnectionReport>(report_val)
        {
            let current_ctx =
                ProbeContext::from_state(&form_sig.get_untracked(), &status_sig.get_untracked());
            let locale = locale_sig.get_untracked();
            let mut finished = None;
            conn_test_sig.update(|st| {
                finished = st.finish(seq, &current_ctx, &report, locale);
            });
            if let Some(display) = finished {
                set_feedback(
                    display.tone == ConnectionTestTone::Error,
                    true,
                    Some(display.message),
                );
            }
        }
    });

    {
        let g_cmd = Arc::clone(&g);
        #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
        let open_for_cmd = open_or_focus_settings.clone();
        on_host_event("desktop_cmd", move |val| {
            if let Some(cmd) = val.as_str() {
                match cmd {
                    "quit" => {
                        trigger_clean_quit(&g_cmd);
                    }
                    "final_quit" => {
                        nsh_quit();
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
                    "close_quick_start" => {
                        if window_mode.get_untracked() == ActiveWindowMode::QuickStart {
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
        let g_flush = Arc::clone(&g);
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
                                Ok(Some(sid)) => {
                                    emit_feedback(
                                        &host,
                                        false,
                                        true,
                                        locale.fmt_stopped_session(&sid),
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
                                    emit_feedback(
                                        &host,
                                        true,
                                        true,
                                        locale.fmt_stop_failed(&format!("{err:#}")),
                                    );
                                }
                            }
                        } else {
                            match runtime.start(None, Vec::new()) {
                                Ok(sid) => {
                                    emit_feedback(
                                        &host,
                                        false,
                                        true,
                                        locale.fmt_recording_started(&sid),
                                    );
                                }
                                Err(err) => {
                                    emit_feedback(
                                        &host,
                                        true,
                                        true,
                                        locale.fmt_start_failed(&format!("{err:#}")),
                                    );
                                }
                            }
                        }
                    });
                }),
                on_open_quick_start: Box::new(move || {
                    open_quick_start();
                }),
                on_toggle_auto_detect: Box::new(move |next| {
                    let runtime = g_ad.runtime.clone();
                    let host = g_ad.host.clone();
                    let locale = locale_sig.get_untracked();
                    let _ = thread::spawn(move || match runtime.set_auto_detect(next) {
                        Ok(_) => {
                            emit_sync_auto_detect(&host, next);
                            emit_feedback(
                                &host,
                                false,
                                true,
                                if next {
                                    locale.t().feedback_auto_detect_enabled
                                } else {
                                    locale.t().feedback_auto_detect_disabled
                                },
                            );
                        }
                        Err(err) => {
                            emit_feedback(
                                &host,
                                true,
                                true,
                                locale.fmt_toggle_auto_detect_failed(&format!("{err:#}")),
                            );
                        }
                    });
                }),
                on_flush_outbox: Box::new(move || {
                    let runtime = g_flush.runtime.clone();
                    let host = g_flush.host.clone();
                    let locale = locale_sig.get_untracked();
                    let _ = thread::spawn(move || match runtime.flush_outbox() {
                        Ok(()) => emit_feedback(
                            &host,
                            false,
                            true,
                            locale.t().feedback_outbox_flush_triggered,
                        ),
                        Err(err) => emit_feedback(&host, true, true, format!("{err:#}")),
                    });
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
                on_dismiss_tray_error: Box::new(move || {
                    last_tray_error.set(None);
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
    let open_reload_btn = open_or_focus_settings.clone();
    let scan_apps_win = trigger_installed_apps_scan.clone();
    let apply_lang_win = apply_language_pref.clone();
    let heard_window: Window = app_window()
        .id("settings")
        .title(move || {
            let t = locale_sig.get().t();
            match window_mode.get() {
                ActiveWindowMode::QuickStart => t.window_title_quick_start.to_owned(),
                ActiveWindowMode::Settings | ActiveWindowMode::Hidden => {
                    t.window_title_settings.to_owned()
                }
            }
        })
        .default_size(size(px(820.0), px(820.0)))
        .attributes(hide_on_close_attrs())
        .open(window_mounted)
        .on_close_press(move |_| {
            window_mode.set(ActiveWindowMode::Hidden);
        })
        .content(move || {
            let win = current_window();
            #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
            let tel_vis = Arc::clone(&g_win.telemetry);
            effect(move || {
                let _ = window_focus_tick.get();
                match window_mode.get() {
                    ActiveWindowMode::Hidden => {
                        win.hide();
                        form_sig.update(SettingsFormState::clear_ephemeral_token_edits);
                        invalidate_conn_test();
                    }
                    ActiveWindowMode::Settings => {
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
                    ActiveWindowMode::QuickStart => {
                        win.focus();
                    }
                }
            });

            let g_qs = Arc::clone(&g_win);
            let g_settings = Arc::clone(&g_win);
            let open_reload_settings = open_reload_btn.clone();
            let scan_apps_settings = scan_apps_win.clone();
            let apply_lang_settings = apply_lang_win.clone();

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
                                    .child(styled_input(
                                        move || quick_dialog_draft_sig.get().title_hint,
                                        move |next| {
                                            quick_dialog_draft_sig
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
                                        move || quick_dialog_draft_sig.get().tags_input,
                                        move |next| {
                                            quick_dialog_draft_sig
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
                                            quick_dialog_draft_sig
                                                .set(QuickStartDraft::default());
                                            window_mode.set(ActiveWindowMode::Hidden);
                                        },
                                    ))
                                    .child(
                                        button()
                                            .on_press(move || {
                                                let (title_hint, tags) = quick_dialog_draft_sig
                                                    .get()
                                                    .into_start_args();
                                                window_mode.set(ActiveWindowMode::Hidden);
                                                let runtime = g_go.runtime.clone();
                                                let host = g_go.host.clone();
                                                let locale = locale_sig.get_untracked();
                                                let _ = thread::spawn(move || {
                                                    match runtime.start(title_hint, tags) {
                                                        Ok(sid) => {
                                                            emit_clear_quick_draft(&host, "dialog");
                                                            emit_feedback(
                                                                &host,
                                                                false,
                                                                true,
                                                                locale.fmt_recording_started(&sid),
                                                            );
                                                        }
                                                        Err(err) => emit_feedback(
                                                            &host,
                                                            true,
                                                            true,
                                                            locale.fmt_start_failed(&format!(
                                                                "{err:#}"
                                                            )),
                                                        ),
                                                    }
                                                });
                                            })
                                            .px(px(14.0))
                                            .py(px(6.0))
                                            .rounded(px(6.0))
                                            .bg(move || theme().primary)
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
                    move || window_mode.get() != ActiveWindowMode::QuickStart,
                    move || {
                        let g_save = Arc::clone(&g_settings);
                        let g_test_btn = Arc::clone(&g_settings);
                        let g_rec_btn = Arc::clone(&g_settings);
                        let g_flush_btn = Arc::clone(&g_settings);
                        let g_tcc_btn = Arc::clone(&g_settings);
                        let g_dismiss = Arc::clone(&g_settings);
                        let g_dir_btn = Arc::clone(&g_settings);
                        let reload_on_err = open_reload_settings.clone();
                        let revert_reload = open_reload_settings.clone();
                        let refresh_apps_btn = scan_apps_settings.clone();
                        let apply_lang_auto = apply_lang_settings.clone();
                        let apply_lang_zh = apply_lang_settings.clone();
                        let apply_lang_en = apply_lang_settings.clone();

                        let do_save = move || {
                            let locale = locale_sig.get_untracked();
                            let mut begin_res = Err(String::new());
                            form_sig.update(|f| {
                                begin_res = f.begin_save(locale);
                            });
                            let (save_seq, delta) = match begin_res {
                                Ok(pair) => pair,
                                Err(err_msg) => {
                                    set_feedback(true, false, Some(err_msg));
                                    return;
                                }
                            };

                            if delta.touches_credentials() {
                                invalidate_conn_test();
                            }
                            let runtime = g_save.runtime.clone();
                            let host = g_save.host.clone();
                            set_feedback(
                                false,
                                false,
                                Some(locale.t().feedback_saving_settings.to_owned()),
                            );
                            let _ = thread::spawn(move || {
                                match runtime.apply_settings_delta(delta) {
                                    Ok(snap) => {
                                        emit_save_done(&host, save_seq);
                                        emit_feedback(
                                            &host,
                                            false,
                                            false,
                                            locale.fmt_saved_and_reloaded(
                                                snap.audio_codec,
                                                snap.auto_detect,
                                            ),
                                        );
                                    }
                                    Err(err) => {
                                        emit_save_failed(&host, save_seq);
                                        emit_feedback(
                                            &host,
                                            true,
                                            false,
                                            locale.fmt_save_failed(&format!("{err:#}")),
                                        );
                                    }
                                }
                            });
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
                                .child(
                                    view()
                                        .gap(px(2.0))
                                        .child(
                                            text(move || locale_sig.get().t().settings_heading)
                                                .text_size(px(16.0))
                                                .font_weight(FontWeight::SEMIBOLD)
                                                .text_color(move || theme().foreground),
                                        )
                                        .child(
                                            text(move || locale_sig.get().t().settings_subtitle)
                                                .text_size(px(11.0))
                                                .text_color(move || theme().muted_foreground),
                                        ),
                                )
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
                                    .text_color(move || theme().foreground),
                                ),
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
                                        .child(
                                            button()
                                                .on_press(move || {
                                                    apply_lang_auto(LanguagePreference::Auto);
                                                })
                                                .px(px(10.0))
                                                .py(px(3.5))
                                                .rounded(px(6.0))
                                                .border_1()
                                                .border_color(move || {
                                                    if language_pref_sig.get()
                                                        == LanguagePreference::Auto
                                                    {
                                                        theme().primary
                                                    } else {
                                                        theme().border
                                                    }
                                                })
                                                .bg(move || theme().background)
                                                .child(
                                                    text(move || {
                                                        locale_sig.get().t().language_auto
                                                    })
                                                    .text_size(px(11.5))
                                                    .text_color(move || theme().foreground),
                                                ),
                                        )
                                        .child(
                                            button()
                                                .on_press(move || {
                                                    apply_lang_zh(LanguagePreference::ZhCn);
                                                })
                                                .px(px(10.0))
                                                .py(px(3.5))
                                                .rounded(px(6.0))
                                                .border_1()
                                                .border_color(move || {
                                                    if language_pref_sig.get()
                                                        == LanguagePreference::ZhCn
                                                    {
                                                        theme().primary
                                                    } else {
                                                        theme().border
                                                    }
                                                })
                                                .bg(move || theme().background)
                                                .child(
                                                    text(move || {
                                                        locale_sig.get().t().language_zh_cn
                                                    })
                                                    .text_size(px(11.5))
                                                    .text_color(move || theme().foreground),
                                                ),
                                        )
                                        .child(
                                            button()
                                                .on_press(move || {
                                                    apply_lang_en(LanguagePreference::En);
                                                })
                                                .px(px(10.0))
                                                .py(px(3.5))
                                                .rounded(px(6.0))
                                                .border_1()
                                                .border_color(move || {
                                                    if language_pref_sig.get()
                                                        == LanguagePreference::En
                                                    {
                                                        theme().primary
                                                    } else {
                                                        theme().border
                                                    }
                                                })
                                                .bg(move || theme().background)
                                                .child(
                                                    text(move || {
                                                        locale_sig.get().t().language_en
                                                    })
                                                    .text_size(px(11.5))
                                                    .text_color(move || theme().foreground),
                                                ),
                                        ),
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
                                                    primary_alert(&status_sig.get().alerts)
                                                        .map(|a| {
                                                            format!(
                                                                "⚠ {}",
                                                                localized_alert_display(a, locale).0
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
                                                    g_d.runtime.dismiss_alerts();
                                                },
                                            )),
                                    )
                                    .child(
                                        text(move || {
                                            let locale = locale_sig.get();
                                            primary_alert(&status_sig.get().alerts)
                                                .map(|a| localized_alert_display(a, locale).1)
                                                .unwrap_or_default()
                                        })
                                        .text_size(px(11.5))
                                        .text_color(move || theme().foreground),
                                    )
                            },
                        ))
                        .child(
                            card()
                                .child(section_title(move || {
                                    locale_sig.get().t().section_quick_manual_recording
                                }))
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
                                            )),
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
                                            )),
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
                                                                Ok(Some(sid)) => emit_feedback(
                                                                    &host,
                                                                    false,
                                                                    false,
                                                                    locale
                                                                        .fmt_stopped_and_queued_seal(
                                                                            &sid,
                                                                        ),
                                                                ),
                                                                Ok(None) => emit_feedback(
                                                                    &host,
                                                                    false,
                                                                    false,
                                                                    locale
                                                                        .t()
                                                                        .feedback_recording_stopped,
                                                                ),
                                                                Err(err) => emit_feedback(
                                                                    &host,
                                                                    true,
                                                                    false,
                                                                    locale.fmt_stop_failed(
                                                                        &format!("{err:#}"),
                                                                    ),
                                                                ),
                                                            }
                                                        } else {
                                                            match runtime.start(title_hint, tags) {
                                                                Ok(sid) => {
                                                                    emit_clear_quick_draft(
                                                                        &host, "settings",
                                                                    );
                                                                    emit_feedback(
                                                                        &host,
                                                                        false,
                                                                        false,
                                                                        locale
                                                                            .fmt_recording_started(
                                                                                &sid,
                                                                            ),
                                                                    );
                                                                }
                                                                Err(err) => emit_feedback(
                                                                    &host,
                                                                    true,
                                                                    false,
                                                                    locale.fmt_start_failed(
                                                                        &format!("{err:#}"),
                                                                    ),
                                                                ),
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
                                ),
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
                                            || "https://heard.example.com",
                                            false,
                                        ))
                                        .child(
                                            view()
                                                .flex_row()
                                                .justify_between()
                                                .items_center()
                                                .child(
                                                    text(move || {
                                                        form_sig.get().draft.token_status_label(
                                                            status_sig
                                                                .get()
                                                                .auth_token_override_active,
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
                                            move || locale_sig.get().t().auth_token_placeholder,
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
                                                                        probe_server_connection(
                                                                            &raw_url, None,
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
                                        ),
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
                                        .child(
                                            view()
                                                .flex_row()
                                                .justify_end()
                                                .pt(px(4.0))
                                                .child(secondary_button(
                                                    move || locale_sig.get().t().flush_outbox,
                                                    move || {
                                                        let runtime = g_flush_btn.runtime.clone();
                                                        let host = g_flush_btn.host.clone();
                                                        let locale = locale_sig.get_untracked();
                                                        let _ = thread::spawn(move || {
                                                            match runtime.flush_outbox() {
                                                                Ok(()) => emit_feedback(
                                                                    &host,
                                                                    false,
                                                                    false,
                                                                    locale
                                                                        .t()
                                                                        .feedback_outbox_flush_triggered,
                                                                ),
                                                                Err(err) => emit_feedback(
                                                                    &host,
                                                                    true,
                                                                    false,
                                                                    format!("{err:#}"),
                                                                ),
                                                            }
                                                        });
                                                    },
                                                )),
                                        ),
                                ),
                        )
                        .child(
                            card()
                                .child(section_title(move || {
                                    locale_sig.get().t().section_recording_auto_detect
                                }))
                                .child(
                                    view()
                                        .flex_row()
                                        .justify_between()
                                        .items_center()
                                        .gap(px(12.0))
                                        .child(
                                            switch()
                                                .checked(move || form_sig.get().draft.auto_detect)
                                                .on_change(move |&v: &bool| {
                                                    form_sig.update(|f| f.edit_auto_detect(v));
                                                })
                                                .flex_row()
                                                .items_center()
                                                .gap(px(8.0))
                                                .track_class("w-9 rounded-full bg-muted p-0.5 checked:bg-primary")
                                                .thumb_class("size-4 rounded-full bg-background checked:translate-x-4")
                                                .child(
                                                    text(move || {
                                                        locale_sig.get().t().auto_detect_meetings
                                                    })
                                                    .text_size(px(12.0))
                                                    .text_color(move || theme().foreground),
                                                ),
                                        )
                                        .child(
                                            view()
                                                .flex_row()
                                                .items_center()
                                                .gap(px(8.0))
                                                .child(
                                                    text(move || locale_sig.get().t().audio_codec)
                                                        .text_size(px(12.0))
                                                        .text_color(move || {
                                                            theme().muted_foreground
                                                        }),
                                                )
                                                .child(
                                                    button()
                                                        .on_press(move || {
                                                            form_sig.update(|f| {
                                                                f.edit_audio_codec(
                                                                    AudioCodec::OggOpus,
                                                                )
                                                            });
                                                        })
                                                        .px(px(10.0))
                                                        .py(px(4.0))
                                                        .rounded(px(6.0))
                                                        .border_1()
                                                        .border_color(move || {
                                                            if form_sig.get().draft.audio_codec
                                                                == AudioCodec::OggOpus
                                                            {
                                                                theme().primary
                                                            } else {
                                                                theme().border
                                                            }
                                                        })
                                                        .bg(move || theme().background)
                                                        .child(
                                                            text("Ogg Opus")
                                                                .text_size(px(12.0))
                                                                .text_color(move || {
                                                                    theme().foreground
                                                                }),
                                                        ),
                                                )
                                                .child(
                                                    button()
                                                        .on_press(move || {
                                                            form_sig.update(|f| {
                                                                f.edit_audio_codec(AudioCodec::Wav)
                                                            });
                                                        })
                                                        .px(px(10.0))
                                                        .py(px(4.0))
                                                        .rounded(px(6.0))
                                                        .border_1()
                                                        .border_color(move || {
                                                            if form_sig.get().draft.audio_codec
                                                                == AudioCodec::Wav
                                                            {
                                                                theme().primary
                                                            } else {
                                                                theme().border
                                                            }
                                                        })
                                                        .bg(move || theme().background)
                                                        .child(
                                                            text("WAV")
                                                                .text_size(px(12.0))
                                                                .text_color(move || {
                                                                    theme().foreground
                                                                }),
                                                        ),
                                                ),
                                        ),
                                )
                                .child(
                                    view()
                                        .flex_row()
                                        .gap(px(8.0))
                                        .child(
                                            view()
                                                .flex_1()
                                                .gap(px(4.0))
                                                .child(
                                                    text(move || locale_sig.get().t().preroll_secs)
                                                        .text_size(px(11.0))
                                                        .text_color(move || {
                                                            theme().muted_foreground
                                                        }),
                                                )
                                                .child(styled_input(
                                                    move || form_sig.get().draft.preroll_secs,
                                                    move |next| {
                                                        form_sig.update(|f| {
                                                            f.edit_preroll_secs(next.to_owned())
                                                        });
                                                    },
                                                    || "10",
                                                    false,
                                                )),
                                        )
                                        .child(
                                            view()
                                                .flex_1()
                                                .gap(px(4.0))
                                                .child(
                                                    text(move || locale_sig.get().t().chunk_secs)
                                                        .text_size(px(11.0))
                                                        .text_color(move || {
                                                            theme().muted_foreground
                                                        }),
                                                )
                                                .child(styled_input(
                                                    move || form_sig.get().draft.chunk_secs,
                                                    move |next| {
                                                        form_sig.update(|f| {
                                                            f.edit_chunk_secs(next.to_owned())
                                                        });
                                                    },
                                                    || "60",
                                                    false,
                                                )),
                                        )
                                        .child(
                                            view()
                                                .flex_1()
                                                .gap(px(4.0))
                                                .child(
                                                    text(move || {
                                                        locale_sig.get().t().end_grace_secs
                                                    })
                                                    .text_size(px(11.0))
                                                    .text_color(move || {
                                                        theme().muted_foreground
                                                    }),
                                                )
                                                .child(styled_input(
                                                    move || form_sig.get().draft.end_grace_secs,
                                                    move |next| {
                                                        form_sig.update(|f| {
                                                            f.edit_end_grace_secs(next.to_owned())
                                                        });
                                                    },
                                                    || DEFAULT_END_GRACE_PLACEHOLDER,
                                                    false,
                                                )),
                                        )
                                        .child(
                                            view()
                                                .flex_1()
                                                .gap(px(4.0))
                                                .child(
                                                    text(move || {
                                                        locale_sig.get().t().whitelist_hold_secs
                                                    })
                                                    .text_size(px(11.0))
                                                    .text_color(move || {
                                                        theme().muted_foreground
                                                    }),
                                                )
                                                .child(styled_input(
                                                    move || {
                                                        form_sig
                                                            .get()
                                                            .draft
                                                            .whitelist_trigger_hold_secs
                                                    },
                                                    move |next| {
                                                        form_sig.update(|f| {
                                                            f.edit_whitelist_trigger_hold_secs(
                                                                next.to_owned(),
                                                            )
                                                        });
                                                    },
                                                    || DEFAULT_WHITELIST_HOLD_PLACEHOLDER,
                                                    false,
                                                )),
                                        ),
                                ),
                        )
                        .child(
                            card()
                                .child(
                                    view()
                                        .flex_row()
                                        .justify_between()
                                        .items_center()
                                        .gap(px(8.0))
                                        .child(section_title(move || {
                                            locale_sig.get().t().section_app_picker
                                        }))
                                        .child(
                                            view()
                                                .flex_row()
                                                .items_center()
                                                .gap(px(6.0))
                                                .child(
                                                    button()
                                                        .on_press(move || {
                                                            picker_tab
                                                                .set(AppPickerTab::ActiveAudio);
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
                                                                locale_sig.get().fmt_active_audio_tab(
                                                                    status_sig
                                                                        .get()
                                                                        .active_audio_apps
                                                                        .len(),
                                                                )
                                                            })
                                                            .text_size(px(11.5))
                                                            .text_color(move || theme().foreground),
                                                        ),
                                                )
                                                .child(
                                                    button()
                                                        .on_press(move || {
                                                            picker_tab
                                                                .set(AppPickerTab::InstalledApps);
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
                                                                let locale = locale_sig.get();
                                                                if installed_apps_loading.get() {
                                                                    locale
                                                                        .t()
                                                                        .installed_apps_loading
                                                                        .to_owned()
                                                                } else {
                                                                    locale.fmt_installed_apps_tab(
                                                                        installed_apps_sig
                                                                            .get()
                                                                            .len(),
                                                                    )
                                                                }
                                                            })
                                                            .text_size(px(11.5))
                                                            .text_color(move || theme().foreground),
                                                        ),
                                                )
                                                .child(secondary_button(
                                                    move || locale_sig.get().t().refresh,
                                                    {
                                                        let scan = refresh_apps_btn.clone();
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
                                    move || locale_sig.get().t().picker_search_placeholder,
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
                                                                            .is_excluded()
                                                                            {
                                                                                theme().destructive
                                                                            } else {
                                                                                theme().border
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
                                                                                &id_btn_e,
                                                                                &form_sig
                                                                                    .get()
                                                                                    .draft,
                                                                            )
                                                                            .is_excluded()
                                                                            {
                                                                                theme().destructive
                                                                            } else {
                                                                                theme().border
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
                                                    let total = installed_apps_sig.get().len();
                                                    picker_search.get().trim().is_empty()
                                                        && total > INSTALLED_APPS_RENDER_CAP
                                                },
                                                move || {
                                                    text(move || {
                                                        locale_sig.get().fmt_installed_apps_cap_hint(
                                                            INSTALLED_APPS_RENDER_CAP,
                                                            installed_apps_sig.get().len(),
                                                        )
                                                    })
                                                    .text_size(px(10.5))
                                                    .text_color(move || theme().muted_foreground)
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
                                            locale_sig.get().t().section_meeting_whitelist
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
                                                            let key_state_txt = key.clone();
                                                            let spec = heard_recorder::detect::rules::builtin_meeting_app_spec(&key);
                                                            let title = spec
                                                                .map(|s| s.display_name)
                                                                .unwrap_or(key.as_str())
                                                                .to_owned();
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
                                                                            text(title)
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
                                                                    button()
                                                                        .on_press(move || {
                                                                            let mut now_on = false;
                                                                            form_sig.update(|f| {
                                                                                now_on = f.toggle_builtin_meeting_app(&key_toggle);
                                                                            });
                                                                            let t = locale_sig
                                                                                .get_untracked()
                                                                                .t();
                                                                            set_feedback(
                                                                                false,
                                                                                false,
                                                                                Some(if now_on {
                                                                                    t.feedback_enabled_builtin_meeting
                                                                                        .to_owned()
                                                                                } else {
                                                                                    t.feedback_disabled_builtin_meeting
                                                                                        .to_owned()
                                                                                }),
                                                                            );
                                                                        })
                                                                        .px(px(7.0))
                                                                        .py(px(2.5))
                                                                        .rounded(px(4.0))
                                                                        .border_1()
                                                                        .border_color(move || {
                                                                            if form_sig
                                                                                .get()
                                                                                .draft
                                                                                .is_builtin_meeting_enabled(
                                                                                    &key_state,
                                                                                )
                                                                            {
                                                                                theme().primary
                                                                            } else {
                                                                                theme().border
                                                                            }
                                                                        })
                                                                        .child(
                                                                            text(move || {
                                                                                let t = locale_sig
                                                                                    .get()
                                                                                    .t();
                                                                                let d = form_sig.get().draft;
                                                                                if !d.use_builtin_meeting_apps {
                                                                                    t.rule_group_off
                                                                                } else if d.is_builtin_meeting_enabled(&key_state_txt) {
                                                                                    t.rule_enabled
                                                                                } else {
                                                                                    t.rule_disabled
                                                                                }
                                                                            })
                                                                            .text_size(px(10.5))
                                                                            .text_color(move || {
                                                                                theme().foreground
                                                                            }),
                                                                        ),
                                                                )
                                                        },
                                                    ))
                                            },
                                        ))
                                        .child(
                                            text(move || {
                                                locale_sig.get().t().exclusion_precedence_note
                                            })
                                            .text_size(px(10.5))
                                            .text_color(move || theme().muted_foreground),
                                        )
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
                                                            let id_state_txt = id.clone();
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
                                                                    button()
                                                                        .on_press(move || {
                                                                            let mut now_on = false;
                                                                            form_sig.update(|f| {
                                                                                now_on = f.toggle_builtin_blacklist_app(&id_toggle);
                                                                            });
                                                                            let t = locale_sig
                                                                                .get_untracked()
                                                                                .t();
                                                                            set_feedback(
                                                                                false,
                                                                                false,
                                                                                Some(if now_on {
                                                                                    t.feedback_enabled_builtin_exclusion
                                                                                        .to_owned()
                                                                                } else {
                                                                                    t.feedback_disabled_builtin_exclusion
                                                                                        .to_owned()
                                                                                }),
                                                                            );
                                                                        })
                                                                        .px(px(7.0))
                                                                        .py(px(2.5))
                                                                        .rounded(px(4.0))
                                                                        .border_1()
                                                                        .border_color(move || {
                                                                            if form_sig
                                                                                .get()
                                                                                .draft
                                                                                .is_builtin_blacklist_enabled(
                                                                                    &id_state,
                                                                                )
                                                                            {
                                                                                theme().destructive
                                                                            } else {
                                                                                theme().border
                                                                            }
                                                                        })
                                                                        .child(
                                                                            text(move || {
                                                                                let t = locale_sig
                                                                                    .get()
                                                                                    .t();
                                                                                let d = form_sig.get().draft;
                                                                                if !d.use_default_blacklist {
                                                                                    t.rule_group_off
                                                                                } else if d.is_builtin_blacklist_enabled(&id_state_txt) {
                                                                                    t.rule_excluded
                                                                                } else {
                                                                                    t.rule_allowed
                                                                                }
                                                                            })
                                                                            .text_size(px(10.5))
                                                                            .text_color(move || {
                                                                                theme().foreground
                                                                            }),
                                                                        ),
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
                                                                set_feedback(
                                                                    false,
                                                                    false,
                                                                    Some(
                                                                        locale
                                                                            .fmt_added_to_blacklist(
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
                                        .child(
                                            view()
                                                .flex_row()
                                                .gap(px(6.0))
                                                .child(secondary_button(
                                                    move || locale_sig.get().t().btn_mic_privacy,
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
                                                ))
                                                .child(secondary_button(
                                                    move || {
                                                        locale_sig.get().t().btn_sys_audio_privacy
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
                                                .child(when(
                                                    move || status_sig.get().macos_tcc.is_some(),
                                                    move || {
                                                        let g_t = Arc::clone(&g_tcc_btn);
                                                        secondary_button(
                                                            move || {
                                                                locale_sig.get().t().btn_recheck
                                                            },
                                                            move || {
                                                                let runtime = g_t.runtime.clone();
                                                                let host = g_t.host.clone();
                                                                let locale =
                                                                    locale_sig.get_untracked();
                                                                let _ = thread::spawn(move || {
                                                                    match runtime.refresh_tcc() {
                                                                        Ok(_) => emit_feedback(
                                                                            &host,
                                                                            false,
                                                                            false,
                                                                            locale
                                                                                .t()
                                                                                .feedback_tcc_refreshed,
                                                                        ),
                                                                        Err(err) => emit_feedback(
                                                                            &host,
                                                                            true,
                                                                            false,
                                                                            locale
                                                                                .fmt_tcc_refresh_failed(
                                                                                    &format!(
                                                                                        "{err:#}"
                                                                                    ),
                                                                                ),
                                                                        ),
                                                                    }
                                                                });
                                                            },
                                                        )
                                                    },
                                                )),
                                        ),
                                )
                                .child(when(
                                    move || status_sig.get().macos_tcc.is_some(),
                                    move || {
                                        view()
                                            .gap(px(2.0))
                                            .child(kv_row(
                                                move || locale_sig.get().t().kv_mic_tcc,
                                                move || {
                                                    let locale = locale_sig.get();
                                                    status_sig
                                                        .get()
                                                        .macos_tcc
                                                        .map(|t| {
                                                            locale.fmt_macos_mic_status(
                                                                &t.microphone_status,
                                                            )
                                                        })
                                                        .unwrap_or_else(|| {
                                                            locale.t().unknown.to_owned()
                                                        })
                                                },
                                            ))
                                            .child(kv_row(
                                                move || locale_sig.get().t().kv_process_tap,
                                                move || {
                                                    let t = locale_sig.get().t();
                                                    status_sig
                                                        .get()
                                                        .macos_tcc
                                                        .map(|m| {
                                                            if m.tap_api_supported {
                                                                if m.tap_bundle_id_filter_supported {
                                                                    t.tap_ready_bundle_filter
                                                                        .to_owned()
                                                                } else {
                                                                    t.tap_ready_pid_exclusion
                                                                        .to_owned()
                                                                }
                                                            } else {
                                                                t.tap_unavailable.to_owned()
                                                            }
                                                        })
                                                        .unwrap_or_else(|| t.unknown.to_owned())
                                                },
                                            ))
                                            .child(kv_row(
                                                move || locale_sig.get().t().kv_sys_audio_tcc,
                                                move || {
                                                    locale_sig
                                                        .get()
                                                        .t()
                                                        .sys_audio_tcc_prompted
                                                        .to_owned()
                                                },
                                            ))
                                            .child(
                                                text(move || {
                                                    let t = locale_sig.get().t();
                                                    status_sig
                                                        .get()
                                                        .macos_tcc
                                                        .map(|m| {
                                                            if m.tap_api_supported {
                                                                t.sys_audio_note_supported
                                                                    .to_owned()
                                                            } else {
                                                                t.sys_audio_note_unsupported
                                                                    .to_owned()
                                                            }
                                                        })
                                                        .unwrap_or_default()
                                                })
                                                .text_size(px(10.5))
                                                .text_color(move || theme().muted_foreground),
                                            )
                                            .child(kv_row(
                                                move || {
                                                    locale_sig.get().t().kv_app_bundle_identity
                                                },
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
                                                        .unwrap_or_else(|| {
                                                            locale.t().unknown.to_owned()
                                                        })
                                                },
                                            ))
                                            .child(kv_row(
                                                move || {
                                                    locale_sig.get().t().kv_active_audio_processes
                                                },
                                                move || {
                                                    locale_sig.get().fmt_detected_count(
                                                        status_sig.get().audio_process_count,
                                                    )
                                                },
                                            ))
                                    },
                                ))
                                .child(when(
                                    move || status_sig.get().macos_tcc.is_none(),
                                    move || {
                                        view()
                                            .gap(px(2.0))
                                            .child(kv_row(
                                                move || locale_sig.get().t().kv_capture_engine,
                                                move || {
                                                    locale_sig
                                                        .get()
                                                        .t()
                                                        .windows_capture_engine_value
                                                        .to_owned()
                                                },
                                            ))
                                            .child(kv_row(
                                                move || locale_sig.get().t().kv_active_loopback_mode,
                                                move || {
                                                    locale_sig.get().fmt_windows_loopback_mode(
                                                        status_sig
                                                            .get()
                                                            .windows_loopback_mode
                                                            .as_deref(),
                                                    )
                                                },
                                            ))
                                            .child(kv_row(
                                                move || locale_sig.get().t().kv_excluded_pid,
                                                move || {
                                                    let s = status_sig.get();
                                                    match (
                                                        s.windows_loopback_mode.as_deref(),
                                                        s.windows_excluded_pid,
                                                    ) {
                                                        (_, Some(pid)) => pid.to_string(),
                                                        (Some("device_loopback"), None) => {
                                                            locale_sig
                                                                .get()
                                                                .t()
                                                                .windows_excluded_pid_device_fallback
                                                                .to_owned()
                                                        }
                                                        _ => "—".to_owned(),
                                                    }
                                                },
                                            ))
                                            .child(kv_row(
                                                move || {
                                                    locale_sig.get().t().kv_active_audio_sessions
                                                },
                                                move || {
                                                    locale_sig.get().fmt_detected_count(
                                                        status_sig.get().audio_process_count,
                                                    )
                                                },
                                            ))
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
                            if feedback_from_conn_test.get()
                                && let Some(d) = conn_test_sig.get().display_for(locale)
                            {
                                return d.message;
                            }
                            feedback_msg
                                .get()
                                .unwrap_or_else(|| locale.t().feedback_ready.to_owned())
                        })
                        .text_size(px(12.0))
                        .text_color(move || {
                            if feedback_is_error.get() {
                                theme().destructive
                            } else {
                                theme().muted_foreground
                            }
                        }),
                    ),
                )
                .child(
                    view()
                        .flex_row()
                        .gap(px(8.0))
                        .child(secondary_button(
                            move || locale_sig.get().t().btn_revert,
                            move || {
                                revert_reload(true);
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
                        ))
                        .child(
                            button()
                                .on_press(do_save)
                                .px(px(16.0))
                                .py(px(6.0))
                                .rounded(px(6.0))
                                .bg(move || theme().primary)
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

    let mut startup = RuntimeStartupArgs::new(data_dir.clone());
    startup.server_url = parse_arg(&args, "--server-url");
    startup.auth_token = parse_arg(&args, "--auth-token");
    startup.install_signal_handler = false;
    startup.external_stop_flag = Some(Arc::clone(&early_stop));

    let runtime = match RecorderRuntime::spawn(startup) {
        Ok(rt) => rt,
        Err(err) => {
            if early_stop.load(Ordering::Acquire) {
                return std::process::ExitCode::SUCCESS;
            }
            eprintln!("heard-desktop: failed to start RecorderRuntime: {err:#}");
            return std::process::ExitCode::FAILURE;
        }
    };

    let host = HostChannel::new();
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
        shutting_down: AtomicBool::new(false),
        #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
        telemetry,
    });
    let _ = GLOBALS.set(Arc::clone(&globals_arc));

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
