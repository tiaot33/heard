#![cfg_attr(target_os = "windows", windows_subsystem = "windows")]

use heard_desktop::model::{
    AppRuleMembership, ConnectionTestState, ConnectionTestTone, DEFAULT_END_GRACE_PLACEHOLDER,
    DEFAULT_WHITELIST_HOLD_PLACEHOLDER, ProbeContext, QuickStartDraft, SettingsDraft,
    SettingsFormState, StatusTone, TokenEditAction, TrayPresentation, app_rule_membership,
    effective_server_url_for_ui, filter_active_audio_apps, filter_builtin_blacklist_entries,
    filter_builtin_meeting_apps, filter_installed_apps, format_active_audio_row_title,
    primary_alert, truncate_display_text, validated_web_console_url_for_settings,
    validated_web_console_url_for_status,
};
use heard_desktop::platform::{
    InstalledApp, SystemSettingsPane, discover_installed_apps, open_directory, open_http_url,
    open_system_settings,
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
    placeholder: &'static str,
    masked: bool,
) -> Input {
    nsh_core::element::input()
        .value(value_fn)
        .placeholder(placeholder)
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

fn kv_row(label: &'static str, value: impl Fn() -> String + 'static) -> nsh_core::element::View {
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

fn section_title(label: &'static str) -> nsh_core::element::Text {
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
    label: &'static str,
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

    let feedback_msg = signal("Ready".to_owned());
    let feedback_is_error = signal(false);
    let feedback_from_conn_test = signal(false);
    let last_tray_error = signal(None::<String>);

    let set_feedback = move |is_err: bool, from_conn_test: bool, msg: String| {
        feedback_from_conn_test.set(from_conn_test);
        feedback_is_error.set(is_err);
        feedback_msg.set(msg);
    };

    let invalidate_conn_test = move || {
        conn_test_sig.update(|st| {
            st.invalidate();
        });
        if feedback_from_conn_test.get_untracked() {
            set_feedback(false, false, "Ready".to_owned());
        }
    };

    let reconcile_conn_test_context = move || {
        let ctx = ProbeContext::from_state(&form_sig.get_untracked(), &status_sig.get_untracked());
        let mut invalidated = false;
        conn_test_sig.update(|st| {
            invalidated = st.reconcile_context(&ctx);
        });
        if invalidated && feedback_from_conn_test.get_untracked() {
            set_feedback(false, false, "Ready".to_owned());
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
                set_feedback(false, false, "Ready".to_owned());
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
                        *prev = Some(alert.kind);
                        drop(show_notification(Notification::new(
                            "heard-platform-alert",
                            alert.title,
                            alert.message,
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
                set_feedback(is_err, false, msg.to_owned());
                if is_err && from_tray {
                    last_tray_error.set(Some(msg.to_owned()));
                    drop(show_notification(Notification::new(
                        "heard-tray-error",
                        "Heard Recorder Error",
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
            let mut finished = None;
            conn_test_sig.update(|st| {
                finished = st.finish(seq, &current_ctx, &report);
            });
            if let Some(display) = finished {
                set_feedback(
                    display.tone == ConnectionTestTone::Error,
                    true,
                    display.message,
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
            Rc::new(TrayActions {
                on_toggle_recording: Box::new(move |is_rec| {
                    let runtime = g_rec.runtime.clone();
                    let host = g_rec.host.clone();
                    let _ = thread::spawn(move || {
                        if is_rec {
                            match runtime.stop() {
                                Ok(Some(sid)) => {
                                    emit_feedback(
                                        &host,
                                        false,
                                        true,
                                        format!("Stopped session {sid}"),
                                    );
                                }
                                Ok(None) => {
                                    emit_feedback(&host, false, true, "Recording stopped");
                                }
                                Err(err) => {
                                    emit_feedback(
                                        &host,
                                        true,
                                        true,
                                        format!("Stop failed: {err:#}"),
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
                                        format!("Recording started ({sid})"),
                                    );
                                }
                                Err(err) => {
                                    emit_feedback(
                                        &host,
                                        true,
                                        true,
                                        format!("Start failed: {err:#}"),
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
                    let _ = thread::spawn(move || match runtime.set_auto_detect(next) {
                        Ok(_) => {
                            emit_sync_auto_detect(&host, next);
                            emit_feedback(
                                &host,
                                false,
                                true,
                                if next {
                                    "Auto-detect enabled"
                                } else {
                                    "Auto-detect disabled"
                                },
                            );
                        }
                        Err(err) => {
                            emit_feedback(
                                &host,
                                true,
                                true,
                                format!("Failed to toggle auto-detect: {err:#}"),
                            );
                        }
                    });
                }),
                on_flush_outbox: Box::new(move || {
                    let runtime = g_flush.runtime.clone();
                    let host = g_flush.host.clone();
                    let _ = thread::spawn(move || match runtime.flush_outbox() {
                        Ok(()) => emit_feedback(&host, false, true, "Outbox flush triggered"),
                        Err(err) => emit_feedback(&host, true, true, format!("{err:#}")),
                    });
                }),
                on_open_web_console: Box::new({
                    let host_web = g.host.clone();
                    move || {
                        let status = status_sig.get_untracked();
                        let Some(normalized_url) = validated_web_console_url_for_status(&status)
                        else {
                            emit_feedback(
                                &host_web,
                                true,
                                true,
                                "Configure a valid HTTP(S) Server URL before opening Web Console",
                            );
                            return;
                        };
                        match open_http_url(&normalized_url) {
                            Ok(()) => emit_feedback(&host_web, false, true, "Opened Web Console"),
                            Err(err) => emit_feedback(
                                &host_web,
                                true,
                                true,
                                format!("Open Web Console failed: {err}"),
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
    let heard_window: Window = app_window()
        .id("settings")
        .title(move || match window_mode.get() {
            ActiveWindowMode::QuickStart => "Start Manual Recording".to_owned(),
            ActiveWindowMode::Settings | ActiveWindowMode::Hidden => {
                "Heard — Recorder Settings".to_owned()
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
                                text("Start Manual Recording")
                                    .text_size(px(16.0))
                                    .font_weight(FontWeight::SEMIBOLD)
                                    .text_color(move || theme().foreground),
                            )
                            .child(
                                text("Optional title hint and tags are stored in meta.json for this session.")
                                    .text_size(px(12.0))
                                    .text_color(move || theme().muted_foreground),
                            )
                            .child(
                                view()
                                    .gap(px(4.0))
                                    .child(
                                        text("Meeting Title (optional)")
                                            .text_size(px(12.0))
                                            .text_color(move || theme().foreground),
                                    )
                                    .child(styled_input(
                                        move || quick_dialog_draft_sig.get().title_hint,
                                        move |next| {
                                            quick_dialog_draft_sig
                                                .update(|d| d.title_hint = next.to_owned());
                                        },
                                        "e.g. Weekly Product Sync",
                                        false,
                                    )),
                            )
                            .child(
                                view()
                                    .gap(px(4.0))
                                    .child(
                                        text("Tags (comma-separated, optional)")
                                            .text_size(px(12.0))
                                            .text_color(move || theme().foreground),
                                    )
                                    .child(styled_input(
                                        move || quick_dialog_draft_sig.get().tags_input,
                                        move |next| {
                                            quick_dialog_draft_sig
                                                .update(|d| d.tags_input = next.to_owned());
                                        },
                                        "e.g. product, roadmap, q4",
                                        false,
                                    )),
                            )
                            .child(
                                view()
                                    .flex_row()
                                    .justify_end()
                                    .gap(px(8.0))
                                    .pt(px(8.0))
                                    .child(secondary_button("Cancel", move || {
                                        quick_dialog_draft_sig.set(QuickStartDraft::default());
                                        window_mode.set(ActiveWindowMode::Hidden);
                                    }))
                                    .child(
                                        button()
                                            .on_press(move || {
                                                let (title_hint, tags) = quick_dialog_draft_sig
                                                    .get()
                                                    .into_start_args();
                                                window_mode.set(ActiveWindowMode::Hidden);
                                                let runtime = g_go.runtime.clone();
                                                let host = g_go.host.clone();
                                                let _ = thread::spawn(move || {
                                                    match runtime.start(title_hint, tags) {
                                                        Ok(sid) => {
                                                            emit_clear_quick_draft(&host, "dialog");
                                                            emit_feedback(
                                                                &host,
                                                                false,
                                                                true,
                                                                format!("Recording started ({sid})"),
                                                            );
                                                        }
                                                        Err(err) => emit_feedback(
                                                            &host,
                                                            true,
                                                            true,
                                                            format!("Start failed: {err:#}"),
                                                        ),
                                                    }
                                                });
                                            })
                                            .px(px(14.0))
                                            .py(px(6.0))
                                            .rounded(px(6.0))
                                            .bg(move || theme().primary)
                                            .child(
                                                text("Start Recording")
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

                        let do_save = move || {
                            let mut begin_res = Err(String::new());
                            form_sig.update(|f| {
                                begin_res = f.begin_save();
                            });
                            let (save_seq, delta) = match begin_res {
                                Ok(pair) => pair,
                                Err(err_msg) => {
                                    set_feedback(true, false, err_msg);
                                    return;
                                }
                            };

                            if delta.touches_credentials() {
                                invalidate_conn_test();
                            }
                            let runtime = g_save.runtime.clone();
                            let host = g_save.host.clone();
                            set_feedback(false, false, "Saving settings...".to_owned());
                            let _ = thread::spawn(move || {
                                match runtime.apply_settings_delta(delta) {
                                    Ok(snap) => {
                                        emit_save_done(&host, save_seq);
                                        emit_feedback(
                                            &host,
                                            false,
                                            false,
                                            format!(
                                                "Saved & reloaded (codec={}, auto_detect={})",
                                                snap.audio_codec, snap.auto_detect
                                            ),
                                        );
                                    }
                                    Err(err) => {
                                        emit_save_failed(&host, save_seq);
                                        emit_feedback(
                                            &host,
                                            true,
                                            false,
                                            format!("Save failed: {err:#}"),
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
                                            text("Heard Recorder Settings")
                                                .text_size(px(16.0))
                                                .font_weight(FontWeight::SEMIBOLD)
                                                .text_color(move || theme().foreground),
                                        )
                                        .child(
                                            text("Dual-track meeting capture & outbox upload — native Rust shell")
                                                .text_size(px(11.0))
                                                .text_color(move || theme().muted_foreground),
                                        ),
                                )
                                .child(
                                    text(move || {
                                        TrayPresentation::from_status(&status_sig.get()).badge_text
                                    })
                                    .px(px(10.0))
                                    .py(px(3.5))
                                    .rounded(px(999.0))
                                    .border_1()
                                    .border_color(move || {
                                        match TrayPresentation::from_status(&status_sig.get())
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
                                                text("⚠ Configuration failed to load — saving is disabled")
                                                    .text_size(px(12.0))
                                                    .font_weight(FontWeight::SEMIBOLD)
                                                    .text_color(move || theme().destructive),
                                            )
                                            .child(secondary_button("Reload", move || {
                                                reload_btn(true);
                                            })),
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
                                                    primary_alert(&status_sig.get().alerts)
                                                        .map(|a| format!("⚠ {}", a.title))
                                                        .unwrap_or_default()
                                                })
                                                .text_size(px(12.0))
                                                .font_weight(FontWeight::SEMIBOLD)
                                                .text_color(move || rgb(0xd97706)),
                                            )
                                            .child(secondary_button("Dismiss", move || {
                                                g_d.runtime.dismiss_alerts();
                                            })),
                                    )
                                    .child(
                                        text(move || {
                                            primary_alert(&status_sig.get().alerts)
                                                .map(|a| a.message.clone())
                                                .unwrap_or_default()
                                        })
                                        .text_size(px(11.5))
                                        .text_color(move || theme().foreground),
                                    )
                            },
                        ))
                        .child(
                            card()
                                .child(section_title("QUICK MANUAL RECORDING"))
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
                                                "Optional meeting title hint",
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
                                                "Tags (comma-separated)",
                                                false,
                                            )),
                                        )
                                        .child(
                                            button()
                                                .on_press(move || {
                                                    let is_rec = TrayPresentation::from_status(
                                                        &status_sig.get(),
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
                                                                    format!(
                                                                        "Stopped & queued seal ({sid})"
                                                                    ),
                                                                ),
                                                                Ok(None) => emit_feedback(
                                                                    &host,
                                                                    false,
                                                                    false,
                                                                    "Recording stopped",
                                                                ),
                                                                Err(err) => emit_feedback(
                                                                    &host,
                                                                    true,
                                                                    false,
                                                                    format!("Stop failed: {err:#}"),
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
                                                                        format!(
                                                                            "Recording started ({sid})"
                                                                        ),
                                                                    );
                                                                }
                                                                Err(err) => emit_feedback(
                                                                    &host,
                                                                    true,
                                                                    false,
                                                                    format!(
                                                                        "Start failed: {err:#}"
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
                                                        if TrayPresentation::from_status(
                                                            &status_sig.get(),
                                                        )
                                                        .is_recording
                                                        {
                                                            "Stop Recording"
                                                        } else {
                                                            "Start Recording"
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
                                        .child(section_title("SERVER & UPLOAD"))
                                        .child(
                                            text(move || {
                                                if status_sig.get().server_url_override_active {
                                                    "Server URL (CLI/env override active)"
                                                } else {
                                                    "Server URL"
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
                                            "https://heard.example.com",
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
                                                                    if form_sig
                                                                        .get()
                                                                        .draft
                                                                        .clear_auth_token
                                                                    {
                                                                        "Undo Clear"
                                                                    } else {
                                                                        "Clear Token"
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
                                            "Enter new token (leave blank to preserve)",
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
                                                    text("Retain local audio after upload")
                                                        .text_size(px(12.0))
                                                        .text_color(move || theme().foreground),
                                                ),
                                        )
                                        .child(when(
                                            move || conn_test_sig.get().display.is_some(),
                                            move || {
                                                text(move || {
                                                    conn_test_sig
                                                        .get()
                                                        .display
                                                        .map(|d| d.message)
                                                        .unwrap_or_default()
                                                })
                                                .text_size(px(11.5))
                                                .text_color(move || {
                                                    match conn_test_sig
                                                        .get()
                                                        .display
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
                                                                    "Enter a Server URL before testing connection"
                                                                        .to_owned(),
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
                                                                "Testing connection...".to_owned(),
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
                                                                if conn_test_sig.get().is_testing()
                                                                {
                                                                    "Testing..."
                                                                } else {
                                                                    "Test Connection"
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
                                                            let draft = form_sig.get_untracked().draft;
                                                            let status = status_sig.get_untracked();
                                                            let Some(normalized_url) =
                                                                validated_web_console_url_for_settings(
                                                                    &draft, &status,
                                                                )
                                                            else {
                                                                set_feedback(
                                                                    true,
                                                                    false,
                                                                    "Enter a valid HTTP(S) Server URL before opening Web Console"
                                                                        .to_owned(),
                                                                );
                                                                return;
                                                            };
                                                            match open_http_url(&normalized_url) {
                                                                Ok(()) => {
                                                                    set_feedback(
                                                                        false,
                                                                        false,
                                                                        "Opened Web Console"
                                                                            .to_owned(),
                                                                    );
                                                                }
                                                                Err(err) => {
                                                                    set_feedback(
                                                                        true,
                                                                        false,
                                                                        format!(
                                                                            "Open Web Console failed: {err}"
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
                                                            text("Open Web Console")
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
                                        .child(section_title("OUTBOX & RUNTIME"))
                                        .child(kv_row("Recorder state", move || {
                                            status_sig.get().state
                                        }))
                                        .child(kv_row("Active app", move || {
                                            status_sig
                                                .get()
                                                .active_meeting_app
                                                .unwrap_or_else(|| "—".to_owned())
                                        }))
                                        .child(kv_row("Outbox pending", move || {
                                            status_sig.get().outbox_pending.to_string()
                                        }))
                                        .child(kv_row("Outbox failed", move || {
                                            status_sig.get().outbox_failed.to_string()
                                        }))
                                        .child(kv_row("Background sealing", move || {
                                            status_sig.get().background_sealing_count.to_string()
                                        }))
                                        .child(
                                            view()
                                                .flex_row()
                                                .justify_end()
                                                .pt(px(4.0))
                                                .child(secondary_button("Flush Outbox", move || {
                                                    let runtime = g_flush_btn.runtime.clone();
                                                    let host = g_flush_btn.host.clone();
                                                    let _ = thread::spawn(move || {
                                                        match runtime.flush_outbox() {
                                                            Ok(()) => emit_feedback(
                                                                &host,
                                                                false,
                                                                false,
                                                                "Outbox flush triggered",
                                                            ),
                                                            Err(err) => emit_feedback(
                                                                &host,
                                                                true,
                                                                false,
                                                                format!("{err:#}"),
                                                            ),
                                                        }
                                                    });
                                                })),
                                        ),
                                ),
                        )
                        .child(
                            card()
                                .child(section_title("RECORDING & AUTO-DETECT"))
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
                                                    text("Auto-detect meetings")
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
                                                    text("Audio Codec")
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
                                                            text("ogg_opus")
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
                                                            text("wav")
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
                                                    text("Pre-roll (s)")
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
                                                    "10",
                                                    false,
                                                )),
                                        )
                                        .child(
                                            view()
                                                .flex_1()
                                                .gap(px(4.0))
                                                .child(
                                                    text("Chunk (s)")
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
                                                    "60",
                                                    false,
                                                )),
                                        )
                                        .child(
                                            view()
                                                .flex_1()
                                                .gap(px(4.0))
                                                .child(
                                                    text("End Grace (s)")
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
                                                    DEFAULT_END_GRACE_PLACEHOLDER,
                                                    false,
                                                )),
                                        )
                                        .child(
                                            view()
                                                .flex_1()
                                                .gap(px(4.0))
                                                .child(
                                                    text("Whitelist Hold (s)")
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
                                                    DEFAULT_WHITELIST_HOLD_PLACEHOLDER,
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
                                        .child(section_title(
                                            "APP PICKER · ACTIVE AUDIO & INSTALLED APPS",
                                        ))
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
                                                                format!(
                                                                    "Active Audio ({})",
                                                                    status_sig
                                                                        .get()
                                                                        .active_audio_apps
                                                                        .len()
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
                                                                if installed_apps_loading.get() {
                                                                    "Installed Apps (…)".to_owned()
                                                                } else {
                                                                    format!(
                                                                        "Installed Apps ({})",
                                                                        installed_apps_sig
                                                                            .get()
                                                                            .len()
                                                                    )
                                                                }
                                                            })
                                                            .text_size(px(11.5))
                                                            .text_color(move || theme().foreground),
                                                        ),
                                                )
                                                .child(secondary_button("Refresh", {
                                                    let scan = refresh_apps_btn.clone();
                                                    move || {
                                                        scan();
                                                        set_feedback(
                                                            false,
                                                            false,
                                                            "Refreshing installed apps..."
                                                                .to_owned(),
                                                        );
                                                    }
                                                })),
                                        ),
                                )
                                .child(styled_input(
                                    move || picker_search.get(),
                                    move |next| {
                                        picker_search.set(next.to_owned());
                                    },
                                    "Search active or installed apps by name, bundle ID, or .exe...",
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
                                                || {
                                                    text("No matching active audio apps right now. Play audio / join a call, or switch to Installed Apps.")
                                                        .text_size(px(11.5))
                                                        .text_color(move || {
                                                            theme().muted_foreground
                                                        })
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
                                                                            app_rule_membership(
                                                                                &snap.identifier,
                                                                                &form_sig
                                                                                    .get()
                                                                                    .draft,
                                                                            );
                                                                        format!(
                                                                            "{id_short} · {}",
                                                                            membership
                                                                                .badge_label()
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
                                                                            let id_meet = app_sig
                                                                                .get_untracked()
                                                                                .identifier;
                                                                            let mut res =
                                                                                Ok(String::new());
                                                                            form_sig.update(|f| {
                                                                                res = f.pick_add_to_meeting_whitelist(&id_meet);
                                                                            });
                                                                            match res {
                                                                                Ok(msg) => set_feedback(false, false, msg),
                                                                                Err(err) => set_feedback(true, false, err),
                                                                            }
                                                                        })
                                                                        .px(px(8.0))
                                                                        .py(px(3.0))
                                                                        .rounded(px(5.0))
                                                                        .border_1()
                                                                        .border_color(move || {
                                                                            if app_rule_membership(
                                                                                &app_sig
                                                                                    .get()
                                                                                    .identifier,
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
                                                                                if app_rule_membership(
                                                                                    &app_sig.get().identifier,
                                                                                    &form_sig.get().draft,
                                                                                )
                                                                                .is_meeting()
                                                                                {
                                                                                    "Meeting ✓"
                                                                                } else {
                                                                                    "+ Meeting"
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
                                                                            let mut res =
                                                                                Ok(String::new());
                                                                            form_sig.update(|f| {
                                                                                res = f.pick_add_to_exclusion_blacklist(&id_excl);
                                                                            });
                                                                            match res {
                                                                                Ok(msg) => set_feedback(false, false, msg),
                                                                                Err(err) => set_feedback(true, false, err),
                                                                            }
                                                                        })
                                                                        .px(px(8.0))
                                                                        .py(px(3.0))
                                                                        .rounded(px(5.0))
                                                                        .border_1()
                                                                        .border_color(move || {
                                                                            if app_rule_membership(
                                                                                &app_sig
                                                                                    .get()
                                                                                    .identifier,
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
                                                                                if app_rule_membership(
                                                                                    &app_sig.get().identifier,
                                                                                    &form_sig.get().draft,
                                                                                )
                                                                                .is_excluded()
                                                                                {
                                                                                    "Excluded ✓"
                                                                                } else {
                                                                                    "+ Exclude"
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
                                                || {
                                                    text("Scanning installed applications...")
                                                        .text_size(px(11.5))
                                                        .text_color(move || {
                                                            theme().muted_foreground
                                                        })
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
                                                || {
                                                    text("No matching installed apps found. You can also enter a bundle ID or .exe manually below.")
                                                        .text_size(px(11.5))
                                                        .text_color(move || {
                                                            theme().muted_foreground
                                                        })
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
                                                                                    .badge_label()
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
                                                                            let mut res =
                                                                                Ok(String::new());
                                                                            form_sig.update(|f| {
                                                                                res = f.pick_add_to_meeting_whitelist(&id_meet);
                                                                            });
                                                                            match res {
                                                                                Ok(msg) => set_feedback(false, false, msg),
                                                                                Err(err) => set_feedback(true, false, err),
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
                                                                                if app_rule_membership(
                                                                                    &app_sig.get().identifier,
                                                                                    &form_sig.get().draft,
                                                                                )
                                                                                .is_meeting()
                                                                                {
                                                                                    "Meeting ✓"
                                                                                } else {
                                                                                    "+ Meeting"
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
                                                                            let mut res =
                                                                                Ok(String::new());
                                                                            form_sig.update(|f| {
                                                                                res = f.pick_add_to_exclusion_blacklist(&id_excl);
                                                                            });
                                                                            match res {
                                                                                Ok(msg) => set_feedback(false, false, msg),
                                                                                Err(err) => set_feedback(true, false, err),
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
                                                                                if app_rule_membership(
                                                                                    &app_sig.get().identifier,
                                                                                    &form_sig.get().draft,
                                                                                )
                                                                                .is_excluded()
                                                                                {
                                                                                    "Excluded ✓"
                                                                                } else {
                                                                                    "+ Exclude"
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
                                                        format!(
                                                            "Showing first {INSTALLED_APPS_RENDER_CAP} of {} installed apps — type in Search above to filter.",
                                                            installed_apps_sig.get().len()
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
                                        .child(section_title("MEETING WHITELIST"))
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
                                                        format!(
                                                            "Built-in meeting apps ({}/{} active)",
                                                            d.active_builtin_meeting_count(),
                                                            SettingsDraft::builtin_meeting_count()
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
                                                        format!(
                                                            "{arrow} Inspect built-in meeting apps ({}/{})",
                                                            d.active_builtin_meeting_count(),
                                                            SettingsDraft::builtin_meeting_count()
                                                        )
                                                    })
                                                    .text_size(px(11.5))
                                                    .text_color(move || theme().foreground),
                                                )
                                                .child(
                                                    text(move || {
                                                        if builtin_meeting_open.get() {
                                                            "Hide"
                                                        } else {
                                                            "Show"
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
                                                        "Filter built-in meeting apps...",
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
                                                                            set_feedback(
                                                                                false,
                                                                                false,
                                                                                if now_on {
                                                                                    "Enabled built-in meeting app (click Save to persist)".to_owned()
                                                                                } else {
                                                                                    "Disabled built-in meeting app (click Save to persist)".to_owned()
                                                                                },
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
                                                                                let d = form_sig.get().draft;
                                                                                if !d.use_builtin_meeting_apps {
                                                                                    "Group Off"
                                                                                } else if d.is_builtin_meeting_enabled(&key_state_txt) {
                                                                                    "Enabled"
                                                                                } else {
                                                                                    "Disabled"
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
                                            text("Exclusion blacklist takes precedence over meeting detection.")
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
                                                    "Bundle ID or exe (e.g. com.example.meet)",
                                                    false,
                                                )))
                                                .child(secondary_button("Add", move || {
                                                    let mut add_res = Ok(None);
                                                    form_sig.update(|f| {
                                                        add_res = f.add_whitelist_entry();
                                                    });
                                                    match add_res {
                                                        Ok(Some(added)) => {
                                                            set_feedback(
                                                                false,
                                                                false,
                                                                format!(
                                                                    "Added '{added}' to meeting whitelist (click Save to persist)"
                                                                ),
                                                            );
                                                        }
                                                        Ok(None) => {
                                                            set_feedback(
                                                                false,
                                                                false,
                                                                "App is already in custom meeting whitelist"
                                                                    .to_owned(),
                                                            );
                                                        }
                                                        Err(err_msg) => {
                                                            set_feedback(true, false, err_msg);
                                                        }
                                                    }
                                                })),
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
                                                    || {
                                                        text("No custom meeting apps.")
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
                                                                        text("Remove")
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
                                        .child(section_title("EXCLUSION BLACKLIST"))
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
                                                        format!(
                                                            "Exclude default media apps ({}/{} active)",
                                                            d.active_builtin_blacklist_count(),
                                                            SettingsDraft::default_blacklist_count()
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
                                                        format!(
                                                            "{arrow} Inspect built-in media apps ({}/{})",
                                                            d.active_builtin_blacklist_count(),
                                                            SettingsDraft::default_blacklist_count()
                                                        )
                                                    })
                                                    .text_size(px(11.5))
                                                    .text_color(move || theme().foreground),
                                                )
                                                .child(
                                                    text(move || {
                                                        if builtin_blacklist_open.get() {
                                                            "Hide"
                                                        } else {
                                                            "Show"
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
                                                        "Filter built-in media apps (name, id, macos/windows)...",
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
                                                                            set_feedback(
                                                                                false,
                                                                                false,
                                                                                if now_on {
                                                                                    "Re-enabled built-in exclusion (click Save to persist)".to_owned()
                                                                                } else {
                                                                                    "Disabled built-in exclusion (click Save to persist)".to_owned()
                                                                                },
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
                                                                                let d = form_sig.get().draft;
                                                                                if !d.use_default_blacklist {
                                                                                    "Group Off"
                                                                                } else if d.is_builtin_blacklist_enabled(&id_state_txt) {
                                                                                    "Excluded"
                                                                                } else {
                                                                                    "Allowed"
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
                                            || {
                                                text("Windows Process Loopback excludes one active blacklisted process tree at a time; Device Loopback fallback captures the full output mix.")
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
                                                    "Bundle ID or exe (e.g. com.spotify.client)",
                                                    false,
                                                )))
                                                .child(secondary_button("Add", move || {
                                                    let mut add_res = Ok(None);
                                                    form_sig.update(|f| {
                                                        add_res = f.add_blacklist_entry();
                                                    });
                                                    match add_res {
                                                        Ok(Some(added)) => {
                                                            set_feedback(
                                                                false,
                                                                false,
                                                                format!(
                                                                    "Added '{added}' to exclusion blacklist (click Save to persist)"
                                                                ),
                                                            );
                                                        }
                                                        Ok(None) => {
                                                            set_feedback(
                                                                false,
                                                                false,
                                                                "App is already in custom blacklist"
                                                                    .to_owned(),
                                                            );
                                                        }
                                                        Err(err_msg) => {
                                                            set_feedback(true, false, err_msg);
                                                        }
                                                    }
                                                })),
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
                                                    || {
                                                        text("No custom excluded apps.")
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
                                                                        text("Remove")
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
                                        .child(section_title("PERMISSIONS & PLATFORM READINESS"))
                                        .child(
                                            view()
                                                .flex_row()
                                                .gap(px(6.0))
                                                .child(secondary_button(
                                                    "Microphone Privacy",
                                                    move || {
                                                        if let Err(err) = open_system_settings(
                                                            SystemSettingsPane::Microphone,
                                                        ) {
                                                            set_feedback(
                                                                true,
                                                                false,
                                                                format!("{err:#}"),
                                                            );
                                                        }
                                                    },
                                                ))
                                                .child(secondary_button(
                                                    "System Audio Privacy",
                                                    move || {
                                                        if let Err(err) = open_system_settings(
                                                            SystemSettingsPane::SystemAudioRecording,
                                                        ) {
                                                            set_feedback(
                                                                true,
                                                                false,
                                                                format!("{err:#}"),
                                                            );
                                                        }
                                                    },
                                                ))
                                                .child(when(
                                                    move || status_sig.get().macos_tcc.is_some(),
                                                    move || {
                                                        let g_t = Arc::clone(&g_tcc_btn);
                                                        secondary_button("Re-check", move || {
                                                            let runtime = g_t.runtime.clone();
                                                            let host = g_t.host.clone();
                                                            let _ = thread::spawn(move || {
                                                                match runtime.refresh_tcc() {
                                                                    Ok(_) => emit_feedback(
                                                                        &host,
                                                                        false,
                                                                        false,
                                                                        "macOS TCC readiness refreshed",
                                                                    ),
                                                                    Err(err) => emit_feedback(
                                                                        &host,
                                                                        true,
                                                                        false,
                                                                        format!(
                                                                            "TCC refresh failed: {err:#}"
                                                                        ),
                                                                    ),
                                                                }
                                                            });
                                                        })
                                                    },
                                                )),
                                        ),
                                )
                                .child(when(
                                    move || status_sig.get().macos_tcc.is_some(),
                                    move || {
                                        view()
                                            .gap(px(2.0))
                                            .child(kv_row("Microphone TCC", move || {
                                                status_sig
                                                    .get()
                                                    .macos_tcc
                                                    .map(|t| t.microphone_status)
                                                    .unwrap_or_else(|| "Unknown".to_owned())
                                            }))
                                            .child(kv_row("CoreAudio Process Tap", move || {
                                                status_sig
                                                    .get()
                                                    .macos_tcc
                                                    .map(|t| {
                                                        if t.tap_api_supported {
                                                            if t.tap_bundle_id_filter_supported {
                                                                "macOS 14.4+ ready (native bundle filter)"
                                                                    .to_owned()
                                                            } else {
                                                                "macOS 14.4+ ready (PID exclusion)"
                                                                    .to_owned()
                                                            }
                                                        } else {
                                                            "Unavailable (requires macOS 14.4+)"
                                                                .to_owned()
                                                        }
                                                    })
                                                    .unwrap_or_else(|| "Unknown".to_owned())
                                            }))
                                            .child(kv_row("System Audio TCC", || {
                                                "Prompted on first capture (no passive API)"
                                                    .to_owned()
                                            }))
                                            .child(
                                                text(move || {
                                                    status_sig
                                                        .get()
                                                        .macos_tcc
                                                        .map(|t| t.system_audio_permission_note)
                                                        .unwrap_or_default()
                                                })
                                                .text_size(px(10.5))
                                                .text_color(move || theme().muted_foreground),
                                            )
                                            .child(kv_row("App Bundle Identity", move || {
                                                status_sig
                                                    .get()
                                                    .macos_tcc
                                                    .map(|t| {
                                                        format!(
                                                            "{} ({}, usage keys: {})",
                                                            t.bundle_id,
                                                            t.signing_status,
                                                            if t.usage_descriptions_present {
                                                                "present"
                                                            } else {
                                                                "missing"
                                                            }
                                                        )
                                                    })
                                                    .unwrap_or_else(|| "Unknown".to_owned())
                                            }))
                                            .child(kv_row("Active Audio Processes", move || {
                                                format!(
                                                    "{} detected",
                                                    status_sig.get().audio_process_count
                                                )
                                            }))
                                    },
                                ))
                                .child(when(
                                    move || status_sig.get().macos_tcc.is_none(),
                                    move || {
                                        view()
                                            .gap(px(2.0))
                                            .child(kv_row("Capture Engine", || {
                                                "Windows WASAPI (Process Loopback + Auto Device Fallback)"
                                                    .to_owned()
                                            }))
                                            .child(kv_row("Active Loopback Mode", move || {
                                                status_sig
                                                    .get()
                                                    .windows_loopback_mode
                                                    .unwrap_or_else(|| "idle".to_owned())
                                            }))
                                            .child(kv_row("Excluded Process PID", move || {
                                                let s = status_sig.get();
                                                match (
                                                    s.windows_loopback_mode.as_deref(),
                                                    s.windows_excluded_pid,
                                                ) {
                                                    (_, Some(pid)) => pid.to_string(),
                                                    (Some("device_loopback"), None) => {
                                                        "None (Device Loopback captures full mix)"
                                                            .to_owned()
                                                    }
                                                    _ => "—".to_owned(),
                                                }
                                            }))
                                            .child(kv_row("Active Audio Sessions", move || {
                                                format!(
                                                    "{} detected",
                                                    status_sig.get().audio_process_count
                                                )
                                            }))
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
                                                if advanced_open.get() {
                                                    "▾ ADVANCED & DIAGNOSTICS"
                                                } else {
                                                    "▸ ADVANCED & DIAGNOSTICS"
                                                }
                                            })
                                            .text_size(px(11.0))
                                            .font_weight(FontWeight::SEMIBOLD)
                                            .text_color(move || theme().muted_foreground),
                                        )
                                        .child(
                                            text(move || {
                                                if advanced_open.get() {
                                                    "Hide"
                                                } else {
                                                    "Show"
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
                                            .child(kv_row("Data Directory", move || {
                                                status_sig.get().data_dir.display().to_string()
                                            }))
                                            .child(kv_row("IPC Endpoint", move || {
                                                let s = status_sig.get();
                                                format!(
                                                    "{} ({})",
                                                    s.ipc_endpoint,
                                                    if s.ipc_listening {
                                                        "listening"
                                                    } else {
                                                        "stopped"
                                                    }
                                                )
                                            }))
                                            .child(kv_row("Drift Compensation", move || {
                                                if status_sig.get().drift_compensation {
                                                    "enabled".to_owned()
                                                } else {
                                                    "disabled (default)".to_owned()
                                                }
                                            }))
                                            .child(kv_row("Watchdog Timeouts", move || {
                                                let s = status_sig.get();
                                                format!(
                                                    "stall {:.1}s · zero {:.1}s · debounce {:.1}s",
                                                    s.watchdog_stall_timeout_secs,
                                                    s.watchdog_zero_timeout_secs,
                                                    s.watchdog_debounce_secs
                                                )
                                            }))
                                            .child(kv_row("Process RSS", || {
                                                let rss = current_rss_mb();
                                                if rss > 0.0 {
                                                    format!("{rss:.2} MB")
                                                } else {
                                                    "Unavailable".to_owned()
                                                }
                                            }))
                                            .child(
                                                view()
                                                    .flex_row()
                                                    .justify_end()
                                                    .pt(px(4.0))
                                                    .child(secondary_button(
                                                        "Open Data Folder",
                                                        move || {
                                                            if let Err(err) =
                                                                open_directory(&g_d.data_dir)
                                                            {
                                                                set_feedback(
                                                                    true,
                                                                    false,
                                                                    format!("{err:#}"),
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
                        text(move || feedback_msg.get())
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
                        .child(secondary_button("Revert", move || {
                            revert_reload(true);
                            invalidate_conn_test();
                            set_feedback(
                                false,
                                false,
                                "Reloaded settings from disk".to_owned(),
                            );
                        }))
                        .child(
                            button()
                                .on_press(do_save)
                                .px(px(16.0))
                                .py(px(6.0))
                                .rounded(px(6.0))
                                .bg(move || theme().primary)
                                .child(
                                    text("Save Settings")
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
