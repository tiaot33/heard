#![cfg_attr(target_os = "windows", windows_subsystem = "windows")]

use heard_desktop::model::{
    QuickStartDraft, SettingsDraft, StatusTone, TrayPresentation, primary_alert,
};
use heard_desktop::platform::{SystemSettingsPane, open_directory, open_system_settings};
use heard_recorder::cli::{AudioCodec, RecorderConfig};
use heard_recorder::current_rss_mb;
use heard_recorder::meta::default_data_dir;
use heard_recorder::runtime::{
    RecorderRuntime, RecorderRuntimeHandle, RuntimeStartupArgs, RuntimeStatusSnapshot,
};
use nsh_base::{button, switch, theme};
use nsh_core::color::rgb;
use nsh_core::desktop::TrayTitleRun;
use nsh_core::element::desktop::{
    MenuItem, Window, quit as nsh_quit, set_tray, tray, window as app_window,
};
use nsh_core::element::{Input, on_host_event};
use nsh_core::geometry::{px, size};
use nsh_core::prelude::*;
use nsh_engine::{HostChannel, JsonValue};
use std::env;
use std::fs;
use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, OnceLock};
use std::thread;

#[cfg(unix)]
use heard_desktop::harness::{HarnessTelemetry, spawn_harness_socket};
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
    #[cfg(unix)]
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

fn emit_feedback(host: &HostChannel, is_error: bool, message: impl Into<String>) {
    let payload = serde_json::json!({
        "is_error": is_error,
        "message": message.into(),
    });
    if let Ok(json_val) = serde_json::from_value::<JsonValue>(payload) {
        let _ = host.send("ui_feedback", json_val);
    }
}

fn emit_config_reloaded(host: &HostChannel) {
    let _ = host.send(
        "desktop_cmd",
        JsonValue::String("refresh_draft_from_disk".to_owned()),
    );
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
    let initial_cfg = RecorderConfig::load(&g.data_dir).unwrap_or_default();

    let status_sig = signal(initial_status);
    let settings_open = signal(g.open_settings_on_launch);
    let quick_start_open = signal(false);
    let advanced_open = signal(false);

    // Editable settings form signals
    let persisted_cfg_sig = signal(initial_cfg.clone());
    let draft_sig = signal(SettingsDraft::from_config(&initial_cfg));
    let quick_draft_sig = signal(QuickStartDraft::default());
    let feedback_msg = signal("Ready".to_owned());
    let feedback_is_error = signal(false);

    #[cfg(unix)]
    {
        let tel_win = Arc::clone(&g.telemetry);
        effect(move || {
            tel_win
                .window_open
                .store(settings_open.get(), Ordering::Release);
        });
        let tel_qs = Arc::clone(&g.telemetry);
        effect(move || {
            tel_qs
                .quick_start_open
                .store(quick_start_open.get(), Ordering::Release);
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

    // Receive async action feedback messages from background worker threads.
    on_host_event("ui_feedback", move |val| {
        if let Ok(json_val) = serde_json::to_value(val) {
            let is_err = json_val
                .get("is_error")
                .and_then(|v| v.as_bool())
                .unwrap_or(false);
            if let Some(msg) = json_val.get("message").and_then(|v| v.as_str()) {
                feedback_is_error.set(is_err);
                feedback_msg.set(msg.to_owned());
            }
        }
    });

    // Receive control commands (from harness socket or clean-quit completion).
    {
        let g_cmd = Arc::clone(&g);
        on_host_event("desktop_cmd", move |val| {
            if let Some(cmd) = val.as_str() {
                match cmd {
                    "open_settings" => {
                        let cfg = RecorderConfig::load(&g_cmd.data_dir).unwrap_or_default();
                        persisted_cfg_sig.set(cfg.clone());
                        draft_sig.set(SettingsDraft::from_config(&cfg));
                        status_sig.set(g_cmd.runtime.status_snapshot());
                        feedback_is_error.set(false);
                        feedback_msg.set("Ready".to_owned());
                        settings_open.set(true);
                    }
                    "close_settings" => {
                        settings_open.set(false);
                    }
                    "open_quick_start" => {
                        quick_draft_sig.set(QuickStartDraft::default());
                        quick_start_open.set(true);
                    }
                    "close_quick_start" => {
                        quick_start_open.set(false);
                    }
                    "toggle_advanced" => {
                        advanced_open.set(!advanced_open.get());
                    }
                    "ui_save_codec_opus" => {
                        draft_sig.update(|d| {
                            d.audio_codec = AudioCodec::OggOpus;
                        });
                        let persisted = persisted_cfg_sig.get();
                        let current_draft = draft_sig.get();
                        match current_draft.build_validated_config(&persisted) {
                            Ok(validated) => {
                                let runtime = g_cmd.runtime.clone();
                                let host = g_cmd.host.clone();
                                let _ = thread::spawn(move || {
                                    match runtime.save_and_reload_config(validated) {
                                        Ok(snap) => {
                                            emit_config_reloaded(&host);
                                            emit_feedback(
                                                &host,
                                                false,
                                                format!(
                                                    "Saved & reloaded (codec={}, auto_detect={})",
                                                    snap.audio_codec, snap.auto_detect
                                                ),
                                            );
                                        }
                                        Err(err) => {
                                            emit_feedback(
                                                &host,
                                                true,
                                                format!("Save failed: {err:#}"),
                                            );
                                        }
                                    }
                                });
                            }
                            Err(err_msg) => {
                                feedback_is_error.set(true);
                                feedback_msg.set(err_msg);
                            }
                        }
                    }
                    "refresh_draft_from_disk" => {
                        let cfg = RecorderConfig::load(&g_cmd.data_dir).unwrap_or_default();
                        persisted_cfg_sig.set(cfg.clone());
                        draft_sig.set(SettingsDraft::from_config(&cfg));
                    }
                    "quit" => {
                        trigger_clean_quit(&g_cmd);
                    }
                    "final_quit" => {
                        nsh_quit();
                    }
                    _ => {}
                }
            }
        });
    }

    // Reactive Menu Bar / System Tray.
    {
        let g_tray = Arc::clone(&g);
        effect(move || {
            let status = status_sig.get();
            let pres = TrayPresentation::from_status(&status);
            let is_open = settings_open.get();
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
                let g_alert = Arc::clone(&g_tray);
                items.push(
                    MenuItem::new(format!("{alert_label} — Open Details")).on_select(move || {
                        let cfg = RecorderConfig::load(&g_alert.data_dir).unwrap_or_default();
                        persisted_cfg_sig.set(cfg.clone());
                        draft_sig.set(SettingsDraft::from_config(&cfg));
                        settings_open.set(true);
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
                                        emit_feedback(&host, false, format!("Stopped session {sid}"));
                                    }
                                    Ok(None) => {
                                        emit_feedback(&host, false, "Recording stopped");
                                    }
                                    Err(err) => {
                                        emit_feedback(&host, true, format!("Stop failed: {err:#}"));
                                    }
                                }
                            } else {
                                match runtime.start(None, Vec::new()) {
                                    Ok(sid) => {
                                        emit_feedback(&host, false, format!("Recording started ({sid})"));
                                    }
                                    Err(err) => {
                                        emit_feedback(&host, true, format!("Start failed: {err:#}"));
                                    }
                                }
                            }
                        });
                    }),
                );
            }

            if !is_rec {
                items.push(MenuItem::new("Start with Title / Tags...").on_select(move || {
                    quick_draft_sig.set(QuickStartDraft::default());
                    quick_start_open.set(true);
                }));
            }

            items.push(MenuItem::separator());

            // Direct Auto-Detect Toggle (persists & hot-reloads)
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
                                    emit_config_reloaded(&host);
                                    emit_feedback(
                                        &host,
                                        false,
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
                        Ok(()) => emit_feedback(&host, false, "Outbox flush triggered"),
                        Err(err) => emit_feedback(&host, true, format!("{err:#}")),
                    });
                }));
            }

            items.push(MenuItem::separator());

            // Settings window toggle
            {
                let g_set = Arc::clone(&g_tray);
                items.push(
                    MenuItem::new(if is_open {
                        "Close Settings"
                    } else {
                        "Settings..."
                    })
                    .on_select(move || {
                        if settings_open.get() {
                            settings_open.set(false);
                        } else {
                            let cfg = RecorderConfig::load(&g_set.data_dir).unwrap_or_default();
                            persisted_cfg_sig.set(cfg.clone());
                            draft_sig.set(SettingsDraft::from_config(&cfg));
                            status_sig.set(g_set.runtime.status_snapshot());
                            feedback_is_error.set(false);
                            feedback_msg.set("Ready".to_owned());
                            settings_open.set(true);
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
    cleanup(|| set_tray(None));

    // Quick-Start Manual Recording Window (lightweight dialog for title_hint & tags).
    let g_qs = Arc::clone(&g);
    let quick_start_window: Window = app_window()
        .id("quick-start")
        .title("Start Manual Recording")
        .default_size(size(px(420.0), px(250.0)))
        .open(quick_start_open)
        .on_open_change(move |ev| {
            quick_start_open.set(ev.open);
        })
        .content(move || {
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
                            move || quick_draft_sig.get().title_hint,
                            move |next| {
                                quick_draft_sig.update(|d| d.title_hint = next.to_owned());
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
                            move || quick_draft_sig.get().tags_input,
                            move |next| {
                                quick_draft_sig.update(|d| d.tags_input = next.to_owned());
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
                            quick_start_open.set(false);
                        }))
                        .child(
                            button()
                                .on_press(move || {
                                    let (title_hint, tags) =
                                        quick_draft_sig.get().into_start_args();
                                    quick_start_open.set(false);
                                    let runtime = g_go.runtime.clone();
                                    let host = g_go.host.clone();
                                    let _ = thread::spawn(move || {
                                        match runtime.start(title_hint, tags) {
                                            Ok(sid) => emit_feedback(
                                                &host,
                                                false,
                                                format!("Recording started ({sid})"),
                                            ),
                                            Err(err) => emit_feedback(
                                                &host,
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

    // Native Settings Window.
    let g_win = Arc::clone(&g);
    let settings_window: Window = app_window()
        .id("settings")
        .title("Heard — Recorder Settings")
        .default_size(size(px(760.0), px(780.0)))
        .open(settings_open)
        .on_open_change(move |ev| {
            settings_open.set(ev.open);
        })
        .content(move || {
            #[cfg(unix)]
            {
                let tel = Arc::clone(&g_win.telemetry);
                spawn(async move {
                    next_frame().await;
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
                });
            }

            let g_save = Arc::clone(&g_win);
            let g_rec_btn = Arc::clone(&g_win);
            let g_flush_btn = Arc::clone(&g_win);
            let g_tcc_btn = Arc::clone(&g_win);
            let g_dismiss = Arc::clone(&g_win);
            let g_dir_btn = Arc::clone(&g_win);

            let do_save = move || {
                let persisted = persisted_cfg_sig.get();
                let current_draft = draft_sig.get();
                let validated = match current_draft.build_validated_config(&persisted) {
                    Ok(cfg) => cfg,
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
                let _ = thread::spawn(move || match runtime.save_and_reload_config(validated) {
                    Ok(snap) => {
                        emit_config_reloaded(&host);
                        emit_feedback(
                            &host,
                            false,
                            format!(
                                "Saved & reloaded (codec={}, auto_detect={})",
                                snap.audio_codec, snap.auto_detect
                            ),
                        );
                    }
                    Err(err) => {
                        emit_feedback(&host, true, format!("Save failed: {err:#}"));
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
                        // Quick Recording bar (optional title_hint & tags + one-click Start/Stop)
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
                                                move || quick_draft_sig.get().title_hint,
                                                move |next| {
                                                    quick_draft_sig
                                                        .update(|d| d.title_hint = next.to_owned());
                                                },
                                                "Optional meeting title hint",
                                                false,
                                            )),
                                        )
                                        .child(
                                            view().flex_1().child(styled_input(
                                                move || quick_draft_sig.get().tags_input,
                                                move |next| {
                                                    quick_draft_sig
                                                        .update(|d| d.tags_input = next.to_owned());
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
                                                        quick_draft_sig.get().into_start_args();
                                                    let _ = thread::spawn(move || {
                                                        if is_rec {
                                                            match runtime.stop() {
                                                                Ok(Some(sid)) => emit_feedback(
                                                                    &host,
                                                                    false,
                                                                    format!(
                                                                        "Stopped & queued seal ({sid})"
                                                                    ),
                                                                ),
                                                                Ok(None) => emit_feedback(
                                                                    &host,
                                                                    false,
                                                                    "Recording stopped",
                                                                ),
                                                                Err(err) => emit_feedback(
                                                                    &host,
                                                                    true,
                                                                    format!("Stop failed: {err:#}"),
                                                                ),
                                                            }
                                                        } else {
                                                            match runtime.start(title_hint, tags) {
                                                                Ok(sid) => emit_feedback(
                                                                    &host,
                                                                    false,
                                                                    format!(
                                                                        "Recording started ({sid})"
                                                                    ),
                                                                ),
                                                                Err(err) => emit_feedback(
                                                                    &host,
                                                                    true,
                                                                    format!("Start failed: {err:#}"),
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
                                            text("Server URL")
                                                .text_size(px(12.0))
                                                .text_color(move || theme().foreground),
                                        )
                                        .child(styled_input(
                                            move || draft_sig.get().server_url,
                                            move |next| {
                                                draft_sig.update(|d| d.server_url = next.to_owned());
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
                                                        draft_sig.get().token_status_label()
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
                                                                draft_sig.update(|d| {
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
                                                draft_sig.update(|d| {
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
                                                    draft_sig.update(|d| d.retain_uploaded = v);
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
                                                                "Outbox flush triggered",
                                                            ),
                                                            Err(err) => emit_feedback(
                                                                &host,
                                                                true,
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
                                                    draft_sig.update(|d| d.auto_detect = v);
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
                                                            draft_sig.update(|d| {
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
                                                            draft_sig.update(|d| {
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
                                                                draft_sig.update(|d| {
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
                                                                draft_sig.update(|d| {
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
                                                                draft_sig.update(|d| {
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
                                                    draft_sig
                                                        .update(|d| d.use_default_blacklist = v);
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
                                                                        draft_sig.update(|d| {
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
                        // Platform Permissions card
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
                                                                let _ = runtime.refresh_tcc();
                                                                emit_feedback(
                                                                    &host,
                                                                    false,
                                                                    "macOS TCC readiness refreshed",
                                                                );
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
                                            .child(kv_row("System Audio Tap API", move || {
                                                status_sig
                                                    .get()
                                                    .macos_tcc
                                                    .map(|t| {
                                                        if t.tap_api_supported {
                                                            "macOS 14.4+ CoreAudio Process Tap ready"
                                                                .to_owned()
                                                        } else {
                                                            "Unavailable (requires macOS 14.4+)"
                                                                .to_owned()
                                                        }
                                                    })
                                                    .unwrap_or_else(|| "Unknown".to_owned())
                                            }))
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
                                                format!("{:.2} MB", current_rss_mb())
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
                            let cfg = persisted_cfg_sig.get();
                            draft_sig.set(SettingsDraft::from_config(&cfg));
                            feedback_is_error.set(false);
                            feedback_msg.set("Reverted unsaved changes".to_owned());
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

    #[cfg(unix)]
    let telemetry = Arc::new(HarnessTelemetry::default());
    #[cfg(unix)]
    if let Some(sock_path) = parse_arg(&args, "--harness-sock").map(PathBuf::from) {
        spawn_harness_socket(
            sock_path,
            host.clone(),
            runtime.clone(),
            Arc::clone(&telemetry),
        );
    }

    let open_settings_on_launch = has_flag(&args, "--open-settings");
    let globals_arc = Arc::new(AppGlobals {
        data_dir: data_dir.clone(),
        runtime: runtime.clone(),
        host: host.clone(),
        open_settings_on_launch,
        shutting_down: AtomicBool::new(false),
        #[cfg(unix)]
        telemetry,
    });
    let _ = GLOBALS.set(Arc::clone(&globals_arc));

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

    // Belt-and-suspenders teardown on macOS if app exits via Cmd+Q or OS termination.
    runtime.shutdown_and_join();
    exit_code
}
