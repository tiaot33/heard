#![cfg_attr(target_os = "windows", windows_subsystem = "windows")]

use heard_desktop::model::{
    QuickStartDraft, SettingsBaseline, SettingsDraft, StatusTone, TrayPresentation, TrayRenderKey,
    primary_alert,
};
use heard_desktop::platform::{SystemSettingsPane, open_directory, open_system_settings};
use heard_recorder::cli::{AudioCodec, RecorderConfig};
use heard_recorder::current_rss_mb;
use heard_recorder::meta::default_data_dir;
use heard_recorder::runtime::{
    PlatformAlertKind, RecorderRuntime, RecorderRuntimeHandle, RuntimeStartupArgs,
    RuntimeStatusSnapshot, install_termination_handler,
};
use nsh_base::{button, switch, theme};
use nsh_core::color::rgb;
use nsh_core::desktop::{TrayTitleRun, WindowAttributes};
use nsh_core::element::desktop::{
    MenuItem, Window, current_window, on_quit_request, on_reopen, quit as nsh_quit, set_tray, tray,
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

fn emit_save_done(host: &HostChannel, submitted_revision: u64) {
    let payload = serde_json::json!({ "submitted_revision": submitted_revision });
    if let Ok(json_val) = serde_json::from_value::<JsonValue>(payload) {
        let _ = host.send("save_done", json_val);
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

fn update_draft(
    draft_sig: Signal<SettingsDraft>,
    draft_revision: Signal<u64>,
    f: impl FnOnce(&mut SettingsDraft),
) {
    draft_sig.update(f);
    draft_revision.update(|r| *r = r.wrapping_add(1));
}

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

#[component]
pub fn HeardDesktopApp() -> impl IntoElement {
    let g = Arc::clone(globals());
    let initial_status = g.runtime.status_snapshot();
    let (initial_baseline, initial_draft) =
        SettingsBaseline::from_load_result(RecorderConfig::load(&g.data_dir));

    let status_sig = signal(initial_status);
    // Lazy single-instance window reuse (P2-09):
    // `*_mounted` starts false (0 NSWindows before first open) and stays true once created;
    // `*_visible` drives show()/focus() vs hide() on the single reused native window.
    let settings_mounted = signal(g.open_settings_on_launch);
    let settings_visible = signal(g.open_settings_on_launch);
    let settings_focus_tick = signal(0u64);
    let quick_mounted = signal(false);
    let quick_visible = signal(false);
    let quick_focus_tick = signal(0u64);
    let advanced_open = signal(false);

    // Editable settings form signals + revision counter for safe async save (P1-01, P2-07).
    let baseline_sig = signal(initial_baseline);
    let draft_sig = signal(initial_draft);
    let draft_revision = signal(0u64);

    // Separate drafts for Quick-Start dialog vs Settings quick-recording bar (P2-08).
    let quick_dialog_draft_sig = signal(QuickStartDraft::default());
    let settings_quick_draft_sig = signal(QuickStartDraft::default());

    let feedback_msg = signal("Ready".to_owned());
    let feedback_is_error = signal(false);
    let last_tray_error = signal(None::<String>);

    let open_or_focus_settings = {
        let g_open = Arc::clone(&g);
        move |force_reload: bool| {
            let currently_visible = settings_visible.get_untracked();
            let currently_dirty = draft_sig
                .get_untracked()
                .is_dirty(&baseline_sig.get_untracked());
            if force_reload || (!currently_visible && !currently_dirty) {
                let (base, draft) =
                    SettingsBaseline::from_load_result(RecorderConfig::load(&g_open.data_dir));
                baseline_sig.set(base);
                draft_sig.set(draft);
                draft_revision.update(|r| *r = r.wrapping_add(1));
            }
            status_sig.set(g_open.runtime.status_snapshot());
            // Do NOT overwrite an unread error message with "Ready" (P2-14).
            if !feedback_is_error.get_untracked() {
                feedback_msg.set("Ready".to_owned());
            }
            settings_mounted.set(true);
            settings_visible.set(true);
            settings_focus_tick.update(|n| *n = n.wrapping_add(1));
        }
    };

    // Intercept OS quit requests (macOS Cmd+Q, Windows WM_QUERYENDSESSION) for clean teardown (P2-17).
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
            tel_win
                .window_open
                .store(settings_visible.get(), Ordering::Release);
        });
        let tel_qs = Arc::clone(&g.telemetry);
        effect(move || {
            tel_qs
                .quick_start_open
                .store(quick_visible.get(), Ordering::Release);
        });
    }

    // Receive live runtime snapshots pushed from RecorderRuntime thread.
    on_host_event("status_update", move |val| {
        if let Ok(json_val) = serde_json::to_value(val)
            && let Ok(snap) = serde_json::from_value::<RuntimeStatusSnapshot>(json_val)
        {
            status_sig.set(snap);
        }
    });

    // Fire a native OS notification once when a critical platform alert appears (P2-12).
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

    // Receive async action feedback messages from background worker threads (P2-14).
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
                feedback_is_error.set(is_err);
                feedback_msg.set(msg.to_owned());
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

    // Targeted sync when tray Auto-Detect toggles — never wipes unrelated unsaved edits (P2-07).
    on_host_event("sync_auto_detect", move |val| {
        if let Ok(json_val) = serde_json::to_value(val)
            && let Some(enabled) = json_val.get("auto_detect").and_then(|v| v.as_bool())
        {
            baseline_sig.update(|b| b.auto_detect = enabled);
            draft_sig.update(|d| d.auto_detect = enabled);
        }
    });

    // Safe post-save reload: only reset draft if user hasn't typed newer edits in flight (P2-07).
    {
        let g_sd = Arc::clone(&g);
        on_host_event("save_done", move |val| {
            let submitted_rev = serde_json::to_value(val)
                .ok()
                .and_then(|v| v.get("submitted_revision").and_then(|r| r.as_u64()));
            let (new_base, new_draft) =
                SettingsBaseline::from_load_result(RecorderConfig::load(&g_sd.data_dir));
            baseline_sig.set(new_base);
            if submitted_rev == Some(draft_revision.get_untracked()) {
                draft_sig.set(new_draft);
            }
        });
    }

    // Clear only the quick-start draft whose start succeeded (P2-08).
    on_host_event("clear_quick_draft", move |val| {
        if let Some(target) = val.as_str() {
            match target {
                "dialog" => quick_dialog_draft_sig.set(QuickStartDraft::default()),
                "settings" => settings_quick_draft_sig.set(QuickStartDraft::default()),
                _ => {}
            }
        }
    });

    // Receive internal desktop control commands (clean-quit completion + debug harness when enabled).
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
                        settings_visible.set(false);
                    }
                    #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
                    "open_quick_start" => {
                        quick_mounted.set(true);
                        quick_visible.set(true);
                        quick_focus_tick.update(|n| *n = n.wrapping_add(1));
                    }
                    #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
                    "close_quick_start" => {
                        quick_visible.set(false);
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

    // Reactive Menu Bar / System Tray with structural memoization (P1-03).
    {
        let g_tray = Arc::clone(&g);
        let open_for_tray = open_or_focus_settings.clone();
        let last_tray_key: Rc<RefCell<Option<TrayRenderKey>>> = Rc::new(RefCell::new(None));
        let is_windows = cfg!(target_os = "windows");

        effect(move || {
            let status = status_sig.get();
            let is_open = settings_visible.get();
            let tray_err = last_tray_error.get();
            let key = TrayRenderKey::from_state(&status, is_open, tray_err.as_deref(), is_windows);
            if last_tray_key.borrow().as_ref() == Some(&key) {
                return;
            }
            *last_tray_key.borrow_mut() = Some(key);

            let pres =
                TrayPresentation::from_status_for_os(&status, is_windows, tray_err.as_deref());
            let is_rec = pres.is_recording;
            let auto_detect_on = status.auto_detect;

            let title_runs: Vec<TrayTitleRun> = pres
                .title_runs
                .iter()
                .map(|(txt, color_opt)| {
                    let run = TrayTitleRun::new(txt.as_str());
                    match color_opt {
                        Some(hex) => run.color(rgb(*hex)),
                        None => run,
                    }
                })
                .collect();

            let mut items: Vec<MenuItem> = vec![
                MenuItem::new(pres.status_menu_label.clone()).disabled(true),
                MenuItem::new(pres.outbox_menu_label.clone()).disabled(true),
            ];

            if let Some(alert_label) = pres.alert_menu_label.clone() {
                let open_alert = open_for_tray.clone();
                items.push(
                    MenuItem::new(format!("{alert_label} — Open Details")).on_select(move || {
                        open_alert(false);
                    }),
                );
            }

            if let Some(err_label) = pres.error_menu_label.clone() {
                items.push(
                    MenuItem::new(format!("{err_label} — Dismiss")).on_select(move || {
                        last_tray_error.set(None);
                    }),
                );
            }

            items.push(MenuItem::separator());

            // One-click Start / Stop Recording
            {
                let g_rec = Arc::clone(&g_tray);
                items.push(
                    MenuItem::new(if is_rec {
                        "Stop Recording"
                    } else {
                        "Start Recording"
                    })
                    .on_select(move || {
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
                );
            }

            if !is_rec {
                items.push(MenuItem::new("Start with Title / Tags...").on_select(move || {
                    quick_mounted.set(true);
                    quick_visible.set(true);
                    quick_focus_tick.update(|n| *n = n.wrapping_add(1));
                }));
            }

            items.push(MenuItem::separator());

            // Direct Auto-Detect Toggle (persists & hot-reloads without wiping Settings draft)
            {
                let g_ad = Arc::clone(&g_tray);
                items.push(
                    MenuItem::new("Auto-Detect Meetings")
                        .checked(auto_detect_on)
                        .on_select(move || {
                            let next = !auto_detect_on;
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
                );
            }

            // Non-blocking Flush Outbox trigger
            {
                let g_flush = Arc::clone(&g_tray);
                items.push(MenuItem::new("Flush Outbox").on_select(move || {
                    let runtime = g_flush.runtime.clone();
                    let host = g_flush.host.clone();
                    let _ = thread::spawn(move || match runtime.flush_outbox() {
                        Ok(()) => emit_feedback(&host, false, true, "Outbox flush triggered"),
                        Err(err) => emit_feedback(&host, true, true, format!("{err:#}")),
                    });
                }));
            }

            items.push(MenuItem::separator());

            // Settings window toggle
            {
                let open_set = open_for_tray.clone();
                items.push(
                    MenuItem::new(if is_open {
                        "Hide Settings"
                    } else {
                        "Settings..."
                    })
                    .on_select(move || {
                        if settings_visible.get_untracked() {
                            settings_visible.set(false);
                        } else {
                            open_set(false);
                        }
                    }),
                );
            }

            // Clean Quit
            {
                let g_quit = Arc::clone(&g_tray);
                items.push(MenuItem::new("Quit Heard").on_select(move || {
                    trigger_clean_quit(&g_quit);
                }));
            }

            set_tray(
                tray()
                    .tooltip(pres.tooltip)
                    .title(title_runs)
                    .menu(items),
            );
        });
    }

    // Ensure tray icon is cleared and runtime is cleanly shut down if UI engine drops (P2-17).
    {
        let g_cleanup = Arc::clone(&g);
        cleanup(move || {
            set_tray(None);
            g_cleanup.runtime.shutdown_and_join();
        });
    }

    // Quick-Start Manual Recording Window (reused single instance, dedicated draft — P2-08, P2-09).
    let g_qs = Arc::clone(&g);
    let quick_start_window: Window = app_window()
        .id("quick-start")
        .title("Start Manual Recording")
        .default_size(size(px(420.0), px(250.0)))
        .attributes(hide_on_close_attrs())
        .open(quick_mounted)
        .on_close_press(move |_| {
            quick_visible.set(false);
        })
        .content(move || {
            let win = current_window();
            effect(move || {
                let _ = quick_focus_tick.get();
                if quick_visible.get() {
                    win.focus();
                } else {
                    win.hide();
                }
            });

            let g_go = Arc::clone(&g_qs);
            view()
                .flex_1()
                .p(px(16.0))
                .gap(px(10.0))
                .bg(move || theme().background)
                .child(
                    text("Start Manual Recording")
                        .text_size(px(15.0))
                        .font_weight(FontWeight::SEMIBOLD)
                        .text_color(move || theme().foreground),
                )
                .child(
                    text("Optional title hint and tags are stored in meta.json for this session.")
                        .text_size(px(11.0))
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
                        .pt(px(6.0))
                        .child(secondary_button("Cancel", move || {
                            quick_dialog_draft_sig.set(QuickStartDraft::default());
                            quick_visible.set(false);
                        }))
                        .child(
                            button()
                                .on_press(move || {
                                    let (title_hint, tags) =
                                        quick_dialog_draft_sig.get().into_start_args();
                                    quick_visible.set(false);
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
        });

    // Native Settings Window (reused single instance — P2-09).
    let g_win = Arc::clone(&g);
    let open_reload_btn = open_or_focus_settings.clone();
    let settings_window: Window = app_window()
        .id("settings")
        .title("Heard — Recorder Settings")
        .default_size(size(px(760.0), px(780.0)))
        .attributes(hide_on_close_attrs())
        .open(settings_mounted)
        .on_close_press(move |_| {
            settings_visible.set(false);
        })
        .content(move || {
            let win = current_window();
            #[cfg(all(unix, debug_assertions, feature = "test-harness"))]
            let tel_vis = Arc::clone(&g_win.telemetry);
            effect(move || {
                let _ = settings_focus_tick.get();
                if settings_visible.get() {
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
                } else {
                    win.hide();
                    // Clear sensitive token input when hiding window so secrets don't linger.
                    draft_sig.update(|d| {
                        d.auth_token_input.clear();
                        d.clear_auth_token = false;
                    });
                }
            });

            let g_save = Arc::clone(&g_win);
            let g_rec_btn = Arc::clone(&g_win);
            let g_flush_btn = Arc::clone(&g_win);
            let g_tcc_btn = Arc::clone(&g_win);
            let g_dismiss = Arc::clone(&g_win);
            let g_dir_btn = Arc::clone(&g_win);
            let reload_on_err = open_reload_btn.clone();
            let revert_reload = open_reload_btn.clone();

            let do_save = move || {
                let baseline = baseline_sig.get();
                let current_draft = draft_sig.get();
                let submitted_rev = draft_revision.get_untracked();
                let delta = match current_draft.build_save_delta(&baseline) {
                    Ok(d) => d,
                    Err(err_msg) => {
                        feedback_is_error.set(true);
                        feedback_msg.set(err_msg);
                        return;
                    }
                };

                let runtime = g_save.runtime.clone();
                let host = g_save.host.clone();
                feedback_is_error.set(false);
                feedback_msg.set("Saving settings...".to_owned());
                let _ = thread::spawn(move || match runtime.apply_settings_delta(delta) {
                    Ok(snap) => {
                        emit_save_done(&host, submitted_rev);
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
                        emit_feedback(&host, true, false, format!("Save failed: {err:#}"));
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
                        // Header row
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
                        // Config load error banner (prevents overwriting unreadable config.json)
                        .child(when(
                            move || baseline_sig.get().load_error.is_some(),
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
                                            baseline_sig
                                                .get()
                                                .load_error
                                                .unwrap_or_default()
                                        })
                                        .text_size(px(11.5))
                                        .text_color(move || theme().foreground),
                                    )
                            },
                        ))
                        // Platform alert banner (Windows extreme-conflict alert / macOS warnings)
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
                        // Quick Recording bar (dedicated draft — P2-08)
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
                        // Top 2-column row: Server & Upload | Outbox & Runtime
                        .child(
                            view()
                                .flex_row()
                                .gap(px(12.0))
                                // Server & Upload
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
                                            move || draft_sig.get().server_url,
                                            move |next| {
                                                update_draft(draft_sig, draft_revision, |d| d.server_url = next.to_owned());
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
                                                        draft_sig.get().token_status_label(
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
                                                        let d = draft_sig.get();
                                                        d.auth_token_configured
                                                            && d.auth_token_input.trim().is_empty()
                                                    },
                                                    move || {
                                                        button()
                                                            .on_press(move || {
                                                                update_draft(draft_sig, draft_revision, |d| {
                                                                    d.clear_auth_token =
                                                                        !d.clear_auth_token;
                                                                });
                                                            })
                                                            .px(px(8.0))
                                                            .py(px(2.0))
                                                            .rounded(px(4.0))
                                                            .border_1()
                                                            .border_color(move || {
                                                                if draft_sig.get().clear_auth_token {
                                                                    theme().destructive
                                                                } else {
                                                                    theme().border
                                                                }
                                                            })
                                                            .child(
                                                                text(move || {
                                                                    if draft_sig
                                                                        .get()
                                                                        .clear_auth_token
                                                                    {
                                                                        "Undo Clear"
                                                                    } else {
                                                                        "Clear Token"
                                                                    }
                                                                })
                                                                .text_size(px(11.0))
                                                                .text_color(move || {
                                                                    if draft_sig
                                                                        .get()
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
                                            move || draft_sig.get().auth_token_input,
                                            move |next| {
                                                update_draft(draft_sig, draft_revision, |d| {
                                                    d.auth_token_input = next.to_owned();
                                                    if !next.trim().is_empty() {
                                                        d.clear_auth_token = false;
                                                    }
                                                });
                                            },
                                            "Enter new token (leave blank to preserve)",
                                            true,
                                        ))
                                        .child(
                                            switch()
                                                .checked(move || draft_sig.get().retain_uploaded)
                                                .on_change(move |&v: &bool| {
                                                    update_draft(draft_sig, draft_revision, |d| d.retain_uploaded = v);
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
                                        ),
                                )
                                // Outbox & Runtime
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
                        // Middle 2-column row: Recording & Detection | Process Blacklist
                        .child(
                            view()
                                .flex_row()
                                .gap(px(12.0))
                                // Recording & Detection
                                .child(
                                    card()
                                        .flex_1()
                                        .child(section_title("RECORDING & AUTO-DETECT"))
                                        .child(
                                            switch()
                                                .checked(move || draft_sig.get().auto_detect)
                                                .on_change(move |&v: &bool| {
                                                    update_draft(draft_sig, draft_revision, |d| d.auto_detect = v);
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
                                                            update_draft(draft_sig, draft_revision, |d| {
                                                                d.audio_codec = AudioCodec::OggOpus
                                                            });
                                                        })
                                                        .px(px(10.0))
                                                        .py(px(4.0))
                                                        .rounded(px(6.0))
                                                        .border_1()
                                                        .border_color(move || {
                                                            if draft_sig.get().audio_codec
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
                                                            update_draft(draft_sig, draft_revision, |d| {
                                                                d.audio_codec = AudioCodec::Wav
                                                            });
                                                        })
                                                        .px(px(10.0))
                                                        .py(px(4.0))
                                                        .rounded(px(6.0))
                                                        .border_1()
                                                        .border_color(move || {
                                                            if draft_sig.get().audio_codec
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
                                                            move || draft_sig.get().preroll_secs,
                                                            move |next| {
                                                                update_draft(draft_sig, draft_revision, |d| {
                                                                    d.preroll_secs =
                                                                        next.to_owned()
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
                                                            move || draft_sig.get().chunk_secs,
                                                            move |next| {
                                                                update_draft(draft_sig, draft_revision, |d| {
                                                                    d.chunk_secs = next.to_owned()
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
                                                            move || draft_sig.get().end_grace_secs,
                                                            move |next| {
                                                                update_draft(draft_sig, draft_revision, |d| {
                                                                    d.end_grace_secs =
                                                                        next.to_owned()
                                                                });
                                                            },
                                                            "30",
                                                            false,
                                                        )),
                                                ),
                                        ),
                                )
                                // Process Blacklist editor
                                .child(
                                    card()
                                        .flex_1()
                                        .child(section_title("PROCESS BLACKLIST"))
                                        .child(
                                            switch()
                                                .checked(move || {
                                                    draft_sig.get().use_default_blacklist
                                                })
                                                .on_change(move |&v: &bool| {
                                                    update_draft(draft_sig, draft_revision, |d| d.use_default_blacklist = v);
                                                })
                                                .flex_row()
                                                .items_center()
                                                .gap(px(8.0))
                                                .track_class("w-9 rounded-full bg-muted p-0.5 checked:bg-primary")
                                                .thumb_class("size-4 rounded-full bg-background checked:translate-x-4")
                                                .child(
                                                    text(format!(
                                                        "Exclude default media apps ({} built-in)",
                                                        SettingsDraft::default_blacklist_count()
                                                    ))
                                                    .text_size(px(12.0))
                                                    .text_color(move || theme().foreground),
                                                ),
                                        )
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
                                                    move || draft_sig.get().blacklist_input,
                                                    move |next| {
                                                        draft_sig.update(|d| {
                                                            d.blacklist_input = next.to_owned()
                                                        });
                                                    },
                                                    "Bundle ID or exe (e.g. com.spotify.client)",
                                                    false,
                                                )))
                                                .child(secondary_button("Add", move || {
                                                    let mut draft = draft_sig.get();
                                                    match draft.add_blacklist_entry() {
                                                        Ok(Some(added)) => {
                                                            draft_sig.set(draft);
                                                            draft_revision.update(|r| {
                                                                *r = r.wrapping_add(1)
                                                            });
                                                            feedback_is_error.set(false);
                                                            feedback_msg.set(format!(
                                                                "Added '{added}' (click Save to persist)"
                                                            ));
                                                        }
                                                        Ok(None) => {
                                                            draft_sig.set(draft);
                                                            feedback_is_error.set(false);
                                                            feedback_msg.set(
                                                                "App is already in custom blacklist"
                                                                    .to_owned(),
                                                            );
                                                        }
                                                        Err(err_msg) => {
                                                            feedback_is_error.set(true);
                                                            feedback_msg.set(err_msg);
                                                        }
                                                    }
                                                })),
                                        )
                                        .child(
                                            view()
                                                .gap(px(4.0))
                                                .child(when(
                                                    move || {
                                                        draft_sig.get().custom_blacklist.is_empty()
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
                                                    move || draft_sig.get().custom_blacklist,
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
                                                                text(app_name)
                                                                    .text_size(px(12.0))
                                                                    .text_color(move || {
                                                                        theme().foreground
                                                                    }),
                                                            )
                                                            .child(
                                                                button()
                                                                    .on_press(move || {
                                                                        update_draft(draft_sig, draft_revision, |d| {
                                                                            d.remove_blacklist_entry(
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
                        // Platform Permissions card (P2-11, P2-13, P3-28)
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
                                                            feedback_is_error.set(true);
                                                            feedback_msg.set(format!("{err:#}"));
                                                        }
                                                    },
                                                ))
                                                .child(secondary_button(
                                                    "System Audio Privacy",
                                                    move || {
                                                        if let Err(err) = open_system_settings(
                                                            SystemSettingsPane::SystemAudioRecording,
                                                        ) {
                                                            feedback_is_error.set(true);
                                                            feedback_msg.set(format!("{err:#}"));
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
                                                status_sig
                                                    .get()
                                                    .windows_excluded_pid
                                                    .map(|p| p.to_string())
                                                    .unwrap_or_else(|| "—".to_owned())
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
                        // Collapsible Advanced & Diagnostics section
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
                                                                feedback_is_error.set(true);
                                                                feedback_msg.set(format!("{err:#}"));
                                                            }
                                                        },
                                                    )),
                                            )
                                    },
                                )),
                        ),
                )
        )
        // Pinned footer: inline validation/status message + Revert & Save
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
                            feedback_is_error.set(false);
                            feedback_msg.set("Reloaded settings from disk".to_owned());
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
        });

    view().child(quick_start_window).child(settings_window)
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

    let mut startup = RuntimeStartupArgs::new(data_dir.clone());
    startup.server_url = parse_arg(&args, "--server-url");
    startup.auth_token = parse_arg(&args, "--auth-token");
    startup.install_signal_handler = false;

    let runtime = match RecorderRuntime::spawn(startup) {
        Ok(rt) => rt,
        Err(err) => {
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

    // Handle SIGTERM / SIGINT cleanly so recording & CoreAudio tap tear down gracefully (P2-17).
    {
        let g_sig = Arc::clone(&globals_arc);
        if let Err(err) = install_termination_handler(move || {
            trigger_clean_quit(&g_sig);
        }) {
            eprintln!("heard-desktop: warning: could not install signal handler: {err:#}");
        }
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

    // Belt-and-suspenders teardown if app exits via Cmd+Q, WM_ENDSESSION, or OS termination.
    runtime.shutdown_and_join();
    exit_code
}
