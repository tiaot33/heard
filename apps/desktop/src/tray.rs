use crate::i18n::Locale;
use crate::icons::tray_icon_data_uri;
use crate::model::{
    TrayPresentation, TrayRenderKey, latest_ready_summary_for_status,
    validated_web_console_url_for_status,
};
use heard_recorder::runtime::RuntimeStatusSnapshot;
use nsh_core::color::rgb;
use nsh_core::desktop::TrayTitleRun;
use nsh_core::element::desktop::{MenuItem, popup_menu, set_tray, tray};
use nsh_core::platform::Os;
use nsh_core::prelude::*;
use std::rc::Rc;

pub struct TrayActions {
    pub on_toggle_recording: Box<dyn Fn(bool)>,
    pub on_open_quick_start: Box<dyn Fn()>,
    pub on_open_quick_note: Box<dyn Fn()>,
    pub on_toggle_auto_detect: Box<dyn Fn(bool)>,
    pub on_flush_outbox: Box<dyn Fn()>,
    pub on_retry_failed_outbox: Box<dyn Fn()>,
    pub on_open_latest_summary: Box<dyn Fn(String, String)>,
    pub on_open_web_console: Box<dyn Fn()>,
    pub on_toggle_settings: Box<dyn Fn()>,
    pub on_open_alert_details: Box<dyn Fn()>,
    pub on_retry_capture: Box<dyn Fn()>,
    pub on_dismiss_tray_error: Box<dyn Fn()>,
    pub on_quit: Box<dyn Fn()>,
}

fn build_live_menu_items(
    status: &RuntimeStatusSnapshot,
    is_open: bool,
    tray_error: Option<&str>,
    is_windows: bool,
    locale: Locale,
    actions: &Rc<TrayActions>,
) -> (TrayPresentation, Vec<MenuItem>) {
    let t = locale.t();
    let pres = TrayPresentation::from_status_for_os(status, is_windows, tray_error, locale);
    let is_rec = pres.is_recording;
    let auto_detect_on = status.auto_detect;

    let mut items: Vec<MenuItem> = vec![
        MenuItem::new(pres.status_menu_label.clone()).disabled(true),
        MenuItem::new(pres.outbox_menu_label.clone()).disabled(true),
    ];

    if let Some(alert_label) = pres.alert_menu_label.clone() {
        let a = Rc::clone(actions);
        items.push(
            MenuItem::new(locale.fmt_tray_open_details(&alert_label)).on_select(move || {
                (a.on_open_alert_details)();
            }),
        );
    }

    if pres.capture_unavailable {
        items.push(MenuItem::new(t.tray_mic_unavailable_hint).disabled(true));
        let a = Rc::clone(actions);
        items.push(MenuItem::new(t.tray_retry_microphone).on_select(move || {
            (a.on_retry_capture)();
        }));
    }

    if pres.waiting_for_macos_tcc {
        let a = Rc::clone(actions);
        items.push(MenuItem::new(t.tray_setup_mic_permission).on_select(move || {
            (a.on_open_alert_details)();
        }));
    }

    if pres.needs_server_setup {
        let a = Rc::clone(actions);
        items.push(MenuItem::new(t.tray_setup_server).on_select(move || {
            (a.on_open_alert_details)();
        }));
    }

    if let Some(err_label) = pres.error_menu_label.clone() {
        let a = Rc::clone(actions);
        items.push(
            MenuItem::new(locale.fmt_tray_dismiss_error(&err_label)).on_select(move || {
                (a.on_dismiss_tray_error)();
            }),
        );
    }

    items.push(MenuItem::separator());

    {
        let a = Rc::clone(actions);
        items.push(
            MenuItem::new(if is_rec {
                t.tray_stop_recording
            } else {
                t.tray_start_recording
            })
            .on_select(move || {
                (a.on_toggle_recording)(is_rec);
            }),
        );
    }

    if !is_rec {
        let a = Rc::clone(actions);
        items.push(
            MenuItem::new(t.tray_start_with_title_tags).on_select(move || {
                (a.on_open_quick_start)();
            }),
        );
    }

    {
        let can_annotate = is_rec || status.recent_session.is_some();
        let note_label = if is_rec {
            t.tray_add_note_current
        } else {
            t.tray_add_note_recent
        };
        let item = MenuItem::new(note_label).disabled(!can_annotate);
        items.push(if can_annotate {
            let a = Rc::clone(actions);
            item.on_select(move || {
                (a.on_open_quick_note)();
            })
        } else {
            item
        });
    }

    items.push(MenuItem::separator());

    {
        let a = Rc::clone(actions);
        items.push(
            MenuItem::new(t.tray_auto_detect_meetings)
                .checked(auto_detect_on)
                .on_select(move || {
                    (a.on_toggle_auto_detect)(!auto_detect_on);
                }),
        );
    }

    {
        let can_upload =
            status.server_configured && status.outbox_pending > 0 && !status.outbox_flushing;
        let label = if status.outbox_flushing {
            t.tray_flushing_outbox
        } else {
            t.tray_flush_outbox
        };
        let item = MenuItem::new(label).disabled(!can_upload);
        items.push(if can_upload {
            let a = Rc::clone(actions);
            item.on_select(move || {
                (a.on_flush_outbox)();
            })
        } else {
            item
        });
    }

    if status.outbox_failed > 0 {
        let can_retry = status.server_configured && !status.outbox_flushing;
        let label = format!("{} ({})", t.tray_retry_failed_uploads, status.outbox_failed);
        let item = MenuItem::new(label).disabled(!can_retry);
        items.push(if can_retry {
            let a = Rc::clone(actions);
            item.on_select(move || {
                (a.on_retry_failed_outbox)();
            })
        } else {
            item
        });
    }

    items.push(MenuItem::separator());

    if let Some(ready) = latest_ready_summary_for_status(status) {
        let a = Rc::clone(actions);
        let url = ready.server_url;
        let sid = ready.session_id;
        items.push(
            MenuItem::new(locale.fmt_tray_open_latest_summary(&ready.title)).on_select(move || {
                (a.on_open_latest_summary)(url.clone(), sid.clone());
            }),
        );
    }

    {
        let has_web_console = validated_web_console_url_for_status(status).is_some();
        let item = MenuItem::new(t.tray_open_web_console).disabled(!has_web_console);
        items.push(if has_web_console {
            let a = Rc::clone(actions);
            item.on_select(move || {
                (a.on_open_web_console)();
            })
        } else {
            item
        });
    }

    {
        let a = Rc::clone(actions);
        items.push(
            MenuItem::new(if is_open {
                t.tray_hide_settings
            } else {
                t.tray_settings
            })
            .on_select(move || {
                (a.on_toggle_settings)();
            }),
        );
    }

    {
        let a = Rc::clone(actions);
        items.push(MenuItem::new(t.tray_quit).on_select(move || {
            (a.on_quit)();
        }));
    }

    (pres, items)
}

/// Mounts the native menu bar / system tray for the current OS.
///
/// - On macOS, `computed(...)` deduplicates `TrayRenderKey` (including `Locale`) so unchanged
///   sub-second ticks never re-run the `effect` or trigger `set_tray`'s cleanup callback-table
///   wipe; `nsh-platform-macos` updates open `NSMenu` instances in place when `tray_key` changes.
/// - On Windows, Win32 `TrackPopupMenuEx` captures a snapshot of `HMENU` command IDs when opened,
///   and `nsh` 0.9.0's `set_tray(...)` replaces the entire tray callback table with fresh IDs on
///   every call (there is no in-place item enable/disable API). Therefore Windows re-registers its
///   static right-click `tray.menu` ONLY when `locale_sig` changes (reading live state at click
///   time so open-menu IDs never break across ticks, outbox updates, or `server_url` changes) and
///   opens a fresh live `popup_menu` on primary click (`on_click`) rendered in the latest `Locale`.
pub fn mount_tray(
    status_sig: Signal<RuntimeStatusSnapshot>,
    settings_visible: Signal<bool>,
    last_tray_error: Signal<Option<String>>,
    locale_sig: Signal<Locale>,
    actions: Rc<TrayActions>,
) {
    if os() == Os::Windows {
        effect(move || {
            let locale = locale_sig.get();
            let is_dark = dark();
            let t = locale.t();
            let mut static_items: Vec<MenuItem> = Vec::new();
            {
                let a = Rc::clone(&actions);
                static_items.push(MenuItem::new(t.tray_start_stop_recording).on_select(move || {
                    let is_rec = TrayPresentation::from_status_for_os(
                        &status_sig.get_untracked(),
                        true,
                        None,
                        locale_sig.get_untracked(),
                    )
                    .is_recording;
                    (a.on_toggle_recording)(is_rec);
                }));
            }
            {
                let a = Rc::clone(&actions);
                static_items.push(
                    MenuItem::new(t.tray_start_with_title_tags).on_select(move || {
                        (a.on_open_quick_start)();
                    }),
                );
            }
            {
                let a = Rc::clone(&actions);
                static_items.push(
                    MenuItem::new(t.tray_add_note_recent).on_select(move || {
                        (a.on_open_quick_note)();
                    }),
                );
            }
            static_items.push(MenuItem::separator());
            {
                let a = Rc::clone(&actions);
                static_items.push(
                    MenuItem::new(t.tray_toggle_auto_detect_meetings).on_select(move || {
                        let current = status_sig.get_untracked().auto_detect;
                        (a.on_toggle_auto_detect)(!current);
                    }),
                );
            }
            {
                let a = Rc::clone(&actions);
                static_items.push(MenuItem::new(t.tray_flush_outbox).on_select(move || {
                    (a.on_flush_outbox)();
                }));
            }
            {
                let a = Rc::clone(&actions);
                static_items.push(
                    MenuItem::new(t.tray_retry_failed_uploads).on_select(move || {
                        (a.on_retry_failed_outbox)();
                    }),
                );
            }
            static_items.push(MenuItem::separator());
            {
                let a = Rc::clone(&actions);
                static_items.push(MenuItem::new(t.tray_windows_mic_status).on_select(move || {
                    let _status = status_sig.get_untracked();
                    (a.on_open_alert_details)();
                }));
            }
            {
                let a = Rc::clone(&actions);
                static_items.push(MenuItem::new(t.tray_retry_microphone).on_select(move || {
                    let _status = status_sig.get_untracked();
                    (a.on_retry_capture)();
                }));
            }
            static_items.push(MenuItem::separator());
            {
                let a = Rc::clone(&actions);
                static_items.push(MenuItem::new(t.tray_open_web_console).on_select(move || {
                    (a.on_open_web_console)();
                }));
            }
            {
                let a = Rc::clone(&actions);
                static_items.push(MenuItem::new(t.tray_settings).on_select(move || {
                    (a.on_toggle_settings)();
                }));
            }
            {
                let a = Rc::clone(&actions);
                static_items.push(MenuItem::new(t.tray_quit).on_select(move || {
                    (a.on_quit)();
                }));
            }

            let actions_click = Rc::clone(&actions);
            set_tray(
                tray()
                    .icon(tray_icon_data_uri(is_dark, false))
                    .tooltip(t.tray_windows_tooltip)
                    .menu(static_items)
                    .on_click(move |_| {
                        let status = status_sig.get_untracked();
                        let is_open = settings_visible.get_untracked();
                        let tray_err = last_tray_error.get_untracked();
                        let current_locale = locale_sig.get_untracked();
                        let (_pres, items) = build_live_menu_items(
                            &status,
                            is_open,
                            tray_err.as_deref(),
                            true,
                            current_locale,
                            &actions_click,
                        );
                        drop(popup_menu(items));
                    }),
            );
        });
        return;
    }

    let tray_key = computed(move || {
        let status = status_sig.get();
        let is_open = settings_visible.get();
        let tray_err = last_tray_error.get();
        let locale = locale_sig.get();
        let is_dark = dark();
        (
            TrayRenderKey::from_state(&status, is_open, tray_err.as_deref(), false, locale),
            is_dark,
        )
    });

    effect(move || {
        let (_key, is_dark) = tray_key.get();
        let status = status_sig.get_untracked();
        let is_open = settings_visible.get_untracked();
        let tray_err = last_tray_error.get_untracked();
        let locale = locale_sig.get_untracked();

        let (pres, items) =
            build_live_menu_items(&status, is_open, tray_err.as_deref(), false, locale, &actions);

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

        set_tray(
            tray()
                .icon(tray_icon_data_uri(is_dark, pres.is_recording))
                .tooltip(pres.tooltip)
                .title(title_runs)
                .menu(items),
        );
    });
}

#[cfg(test)]
mod tests {
    use super::*;
    use heard_recorder::cli::RecorderConfig;
    use heard_recorder::runtime::{PlatformAlert, PlatformAlertKind, RuntimeStartupArgs};
    use nsh_core::desktop::{DesktopCommand, MenuItem as WireMenuItem};
    use nsh_core::element::{Environment, Root, on_host_event};
    use nsh_core::geometry::{Points, Size};
    use nsh_core::{
        ApproxTextEngine, Command, Core, EventKind, EventPayload, MountItem, PayloadValue, ROOT_ID,
    };
    use std::cell::RefCell;
    use std::path::PathBuf;
    use std::sync::Arc;
    use std::sync::atomic::{AtomicBool, Ordering};

    #[derive(Clone)]
    struct TestHooks {
        stop_called: Arc<AtomicBool>,
        quit_called: Arc<AtomicBool>,
        saw_recording: Arc<AtomicBool>,
        web_console_called: Arc<AtomicBool>,
        retry_capture_called: Arc<AtomicBool>,
    }

    thread_local! {
        static TEST_HOOKS: RefCell<Option<TestHooks>> = const { RefCell::new(None) };
        static OPEN_ALERT_DETAILS_CALLED: RefCell<Option<Arc<AtomicBool>>> = const { RefCell::new(None) };
    }

    fn base_status() -> RuntimeStatusSnapshot {
        let startup = RuntimeStartupArgs::new(PathBuf::from("/tmp/heard-tray-test"));
        let cfg = RecorderConfig::default();
        RuntimeStatusSnapshot::initial(&startup, &cfg, true)
    }

    #[component]
    fn TrayTestRoot() -> impl IntoElement {
        let hooks = TEST_HOOKS
            .with(|slot| slot.borrow().clone())
            .expect("TEST_HOOKS installed");
        let stop_called = hooks.stop_called;
        let quit_called = hooks.quit_called;
        let saw_recording = hooks.saw_recording;
        let web_console_called = hooks.web_console_called;
        let retry_capture_called = hooks.retry_capture_called;
        let status_sig = signal(base_status());
        let settings_visible = signal(false);
        let last_tray_error = signal(None::<String>);
        let locale_sig = signal(Locale::En);

        on_host_event("status_update", move |val| {
            if let Ok(json_val) = serde_json::to_value(val)
                && let Ok(snap) = serde_json::from_value::<RuntimeStatusSnapshot>(json_val)
            {
                status_sig.set(snap);
            }
        });

        on_host_event("set_locale", move |val| {
            if let Some(tag) = val.as_str()
                && let Some(locale) = crate::i18n::parse_locale_tag(tag)
            {
                locale_sig.set(locale);
            }
        });

        mount_tray(
            status_sig,
            settings_visible,
            last_tray_error,
            locale_sig,
            Rc::new(TrayActions {
                on_toggle_recording: Box::new(move |is_rec| {
                    saw_recording.store(is_rec, Ordering::Release);
                    stop_called.store(true, Ordering::Release);
                }),
                on_open_quick_start: Box::new(|| {}),
                on_open_quick_note: Box::new(|| {}),
                on_toggle_auto_detect: Box::new(|_| {}),
                on_flush_outbox: Box::new(|| {}),
                on_retry_failed_outbox: Box::new(|| {}),
                on_open_latest_summary: Box::new(|_, _| {}),
                on_open_web_console: Box::new(move || {
                    web_console_called.store(true, Ordering::Release);
                }),
                on_toggle_settings: Box::new(|| {}),
                on_open_alert_details: Box::new(|| {
                    OPEN_ALERT_DETAILS_CALLED.with(|slot| {
                        if let Some(flag) = slot.borrow().as_ref() {
                            flag.store(true, Ordering::Release);
                        }
                    });
                }),
                on_retry_capture: Box::new(move || {
                    retry_capture_called.store(true, Ordering::Release);
                }),
                on_dismiss_tray_error: Box::new(|| {}),
                on_quit: Box::new(move || {
                    quit_called.store(true, Ordering::Release);
                }),
            }),
        );

        view()
    }

    type TrayMenuSnapshot = (u32, Vec<(String, u32, bool)>);

    fn extract_set_tray_menus(batch: Option<nsh_core::MountBatch>) -> Vec<TrayMenuSnapshot> {
        let mut out = Vec::new();
        let Some(batch) = batch else { return out };
        for item in batch.items {
            if let MountItem::Command {
                command: Command::Desktop(desktop),
                ..
            } = item
                && let DesktopCommand::SetTray(Some(t)) = *desktop
            {
                let mut entries = Vec::new();
                for mi in t.menu.iter() {
                    if let WireMenuItem::Action(action) = mi {
                        entries.push((action.label.clone(), action.id, action.enabled));
                    }
                }
                out.push((t.click, entries));
            }
        }
        out
    }

    fn extract_popup_menus(batch: Option<nsh_core::MountBatch>) -> Vec<Vec<(String, u32, bool)>> {
        let mut out = Vec::new();
        let Some(batch) = batch else { return out };
        for item in batch.items {
            if let MountItem::Command {
                command: Command::Desktop(desktop),
                ..
            } = item
                && let DesktopCommand::PopupMenu { items, .. } = *desktop
            {
                let mut entries = Vec::new();
                for mi in items.iter() {
                    if let WireMenuItem::Action(action) = mi {
                        entries.push((action.label.clone(), action.id, action.enabled));
                    }
                }
                out.push(entries);
            }
        }
        out
    }

    fn push_status(core: &mut Core<ApproxTextEngine>, snap: &RuntimeStatusSnapshot) {
        let json_val = serde_json::to_value(snap).unwrap();
        let nsh_val: nsh_core::JsonValue = serde_json::from_value(json_val).unwrap();
        core.host_event("status_update", &nsh_val);
    }

    fn dispatch_menu_id(core: &mut Core<ApproxTextEngine>, id: u32) -> bool {
        let payload = EventPayload::Map(vec![("id", PayloadValue::Number(f64::from(id)))]);
        core.component_event(ROOT_ID, EventKind::Menu, &payload)
    }

    #[test]
    fn macos_tray_callbacks_stay_live_across_same_second_status_ticks() {
        let stop_called = Arc::new(AtomicBool::new(false));
        let quit_called = Arc::new(AtomicBool::new(false));
        let saw_recording = Arc::new(AtomicBool::new(false));
        let web_console_called = Arc::new(AtomicBool::new(false));
        TEST_HOOKS.with(|s| {
            *s.borrow_mut() = Some(TestHooks {
                stop_called: Arc::clone(&stop_called),
                quit_called: Arc::clone(&quit_called),
                saw_recording: Arc::clone(&saw_recording),
                web_console_called: Arc::clone(&web_console_called),
                retry_capture_called: Arc::new(AtomicBool::new(false)),
            })
        });

        let mut core = Core::new(ApproxTextEngine, Size::new(Points(800.0), Points(600.0)));
        let env = Environment {
            os: Os::MacOs,
            ..Default::default()
        };
        core.set_environment(env);
        core.mount_root(&Root::of::<TrayTestRoot>());
        let _ = core.commit();

        // Recording at 42.10s: capture Stop Recording and Quit Heard IDs.
        let mut snap = base_status();
        snap.state = "recording".to_owned();
        snap.recording_duration_sec = 42.10;
        snap.outbox_pending = 1;
        push_status(&mut core, &snap);
        let trays = extract_set_tray_menus(core.commit());
        let (_click, items) = trays.last().expect("SetTray emitted for recording");
        let stop_id = items
            .iter()
            .find(|(l, _, _)| l == "Stop Recording")
            .map(|(_, id, _)| *id)
            .expect("Stop Recording item");
        let quit_id = items
            .iter()
            .find(|(l, _, _)| l == "Quit Heard")
            .map(|(_, id, _)| *id)
            .expect("Quit Heard item");

        // Sub-second tick to 42.35s: must NOT re-run SetTray or wipe callback table!
        snap.recording_duration_sec = 42.35;
        push_status(&mut core, &snap);
        let trays_subtick = extract_set_tray_menus(core.commit());
        assert!(
            trays_subtick.is_empty(),
            "same-second tick must not rebuild tray"
        );

        assert!(dispatch_menu_id(&mut core, stop_id));
        assert!(
            stop_called.load(Ordering::Acquire) && saw_recording.load(Ordering::Acquire),
            "Stop Recording callback must still fire after same-second status refresh"
        );

        assert!(dispatch_menu_id(&mut core, quit_id));
        assert!(
            quit_called.load(Ordering::Acquire),
            "Quit Heard callback must still fire after same-second status refresh"
        );
    }

    #[test]
    fn windows_tray_menu_ids_and_callbacks_stay_valid_across_ticks_and_outbox_changes() {
        let stop_called = Arc::new(AtomicBool::new(false));
        let quit_called = Arc::new(AtomicBool::new(false));
        let saw_recording = Arc::new(AtomicBool::new(false));
        let web_console_called = Arc::new(AtomicBool::new(false));
        TEST_HOOKS.with(|s| {
            *s.borrow_mut() = Some(TestHooks {
                stop_called: Arc::clone(&stop_called),
                quit_called: Arc::clone(&quit_called),
                saw_recording: Arc::clone(&saw_recording),
                web_console_called: Arc::clone(&web_console_called),
                retry_capture_called: Arc::new(AtomicBool::new(false)),
            })
        });

        let mut core = Core::new(ApproxTextEngine, Size::new(Points(800.0), Points(600.0)));
        let env = Environment {
            os: Os::Windows,
            ..Default::default()
        };
        core.set_environment(env);
        core.mount_root(&Root::of::<TrayTestRoot>());
        let initial_trays = extract_set_tray_menus(core.commit());
        let (click_id, items) = initial_trays
            .last()
            .expect("Windows tray registered once on mount");
        assert_ne!(*click_id, 0, "Windows tray registers on_click live popup");
        let toggle_id = items
            .iter()
            .find(|(l, _, _)| l == "Start / Stop Recording")
            .map(|(_, id, _)| *id)
            .expect("Start / Stop Recording item");
        let quit_id = items
            .iter()
            .find(|(l, _, _)| l == "Quit Heard")
            .map(|(_, id, _)| *id)
            .expect("Quit Heard item");

        // Push recording at 42.10s (outbox_pending=1), then 42.35s, then 43.10s with outbox 1 -> 0 + alert.
        let mut snap = base_status();
        snap.state = "recording".to_owned();
        snap.recording_duration_sec = 42.10;
        snap.outbox_pending = 1;
        push_status(&mut core, &snap);
        assert!(
            extract_set_tray_menus(core.commit()).is_empty(),
            "Windows tray must not rebuild HMENU on status updates"
        );

        snap.recording_duration_sec = 42.35;
        push_status(&mut core, &snap);
        assert!(extract_set_tray_menus(core.commit()).is_empty());

        snap.recording_duration_sec = 43.10;
        snap.outbox_pending = 0;
        snap.alerts.push(PlatformAlert {
            kind: PlatformAlertKind::WindowsExtremeLoopbackConflict,
            title: "Windows Audio Loopback Conflict".to_owned(),
            message: "Switch to web meeting client".to_owned(),
            silent_secs: Some(6),
        });
        push_status(&mut core, &snap);
        assert!(
            extract_set_tray_menus(core.commit()).is_empty(),
            "Windows tray must not shift command IDs when outbox_pending changes 1 -> 0"
        );

        // Original HMENU IDs captured before recording/outbox updates MUST still execute Stop & Quit!
        assert!(dispatch_menu_id(&mut core, toggle_id));
        assert!(
            stop_called.load(Ordering::Acquire) && saw_recording.load(Ordering::Acquire),
            "Windows Stop callback must fire with original HMENU ID after outbox change"
        );

        assert!(dispatch_menu_id(&mut core, quit_id));
        assert!(
            quit_called.load(Ordering::Acquire),
            "Windows Quit callback must fire with original HMENU ID after outbox change"
        );
    }

    #[test]
    fn tray_open_web_console_reflects_server_url_availability() {
        let stop_called = Arc::new(AtomicBool::new(false));
        let quit_called = Arc::new(AtomicBool::new(false));
        let saw_recording = Arc::new(AtomicBool::new(false));
        let web_console_called = Arc::new(AtomicBool::new(false));
        TEST_HOOKS.with(|s| {
            *s.borrow_mut() = Some(TestHooks {
                stop_called: Arc::clone(&stop_called),
                quit_called: Arc::clone(&quit_called),
                saw_recording: Arc::clone(&saw_recording),
                web_console_called: Arc::clone(&web_console_called),
                retry_capture_called: Arc::new(AtomicBool::new(false)),
            })
        });

        let mut core = Core::new(ApproxTextEngine, Size::new(Points(800.0), Points(600.0)));
        core.set_environment(Environment {
            os: Os::MacOs,
            ..Default::default()
        });
        core.mount_root(&Root::of::<TrayTestRoot>());
        let initial = extract_set_tray_menus(core.commit());
        let (_, initial_items) = initial.last().expect("initial tray");
        let (_, _, initially_enabled) = initial_items
            .iter()
            .find(|(l, _, _)| l == "Open Web Console")
            .expect("Open Web Console menu item present");
        assert!(
            *initially_enabled,
            "Open Web Console must be enabled by default with http://127.0.0.1:8080"
        );
        assert!(
            initial_items
                .iter()
                .any(|(l, _, enabled)| l == "⚠ Not connected to a server — Set Up…" && *enabled),
            "default server_url without auth token must still offer a way to finish setup"
        );

        // Explicitly clearing server_url disables Open Web Console and Upload Now.
        let mut unset_snap = base_status();
        unset_snap.server_configured = false;
        unset_snap.server_url = None;
        unset_snap.outbox_pending = 1;
        push_status(&mut core, &unset_snap);
        let unset_trays = extract_set_tray_menus(core.commit());
        let (_, unset_items) = unset_trays.last().expect("tray rebuilt when server_url unset");
        let (_, _, enabled_when_unset) = unset_items
            .iter()
            .find(|(l, _, _)| l == "Open Web Console")
            .expect("Open Web Console menu item present");
        assert!(
            !enabled_when_unset,
            "Open Web Console must be disabled when server_url is explicitly unset"
        );
        assert!(
            unset_items
                .iter()
                .any(|(l, _, enabled)| l == "⚠ Not connected to a server — Set Up…" && *enabled),
            "an unconfigured server must offer a way to set it up"
        );
        assert!(
            unset_items
                .iter()
                .any(|(l, _, enabled)| l == "Upload Now" && !*enabled),
            "nothing can upload without a server"
        );

        let mut snap = base_status();
        snap.server_configured = true;
        snap.server_url = Some("https://heard.example.com".to_owned());
        snap.auth_token_configured = true;
        snap.outbox_failed = 2;
        push_status(&mut core, &snap);
        let updated = extract_set_tray_menus(core.commit());
        let (_, updated_items) = updated.last().expect("tray rebuilt on server_url change");
        let (_, web_id, now_enabled) = updated_items
            .iter()
            .find(|(l, _, _)| l == "Open Web Console")
            .expect("Open Web Console menu item present");
        assert!(
            *now_enabled,
            "Open Web Console must be enabled once server_url is configured"
        );
        assert!(
            !updated_items.iter().any(|(l, _, _)| l.starts_with("⚠ Not connected")),
            "the setup item disappears once a server is configured"
        );
        assert!(
            updated_items
                .iter()
                .any(|(l, _, enabled)| l == "Upload Now" && !*enabled),
            "permanently failed items are not retried by flush_outbox, so Upload Now stays disabled"
        );
        assert!(dispatch_menu_id(&mut core, *web_id));
        assert!(
            web_console_called.load(Ordering::Acquire),
            "clicking enabled Open Web Console item must invoke callback"
        );

        snap.outbox_pending = 1;
        push_status(&mut core, &snap);
        let pending_trays = extract_set_tray_menus(core.commit());
        let (_, pending_items) = pending_trays.last().expect("tray rebuilt on pending outbox");
        assert!(
            pending_items
                .iter()
                .any(|(l, _, enabled)| l == "Upload Now" && *enabled),
            "Upload Now enables once there is a pending outbox item"
        );

        // Invalid server_url (e.g. non-HTTP scheme) must disable Open Web Console again.
        snap.server_url = Some("ftp://heard.example.com".to_owned());
        push_status(&mut core, &snap);
        let invalid_trays = extract_set_tray_menus(core.commit());
        let (_, invalid_items) = invalid_trays.last().expect("tray rebuilt on invalid URL");
        let (_, _, enabled_on_invalid) = invalid_items
            .iter()
            .find(|(l, _, _)| l == "Open Web Console")
            .expect("Open Web Console item");
        assert!(
            !enabled_on_invalid,
            "Open Web Console must be disabled when server_url is invalid"
        );
    }

    #[test]
    fn windows_tray_menu_ids_stay_valid_across_server_url_updates_and_live_popup_reflects_url() {
        let stop_called = Arc::new(AtomicBool::new(false));
        let quit_called = Arc::new(AtomicBool::new(false));
        let saw_recording = Arc::new(AtomicBool::new(false));
        let web_console_called = Arc::new(AtomicBool::new(false));
        TEST_HOOKS.with(|s| {
            *s.borrow_mut() = Some(TestHooks {
                stop_called: Arc::clone(&stop_called),
                quit_called: Arc::clone(&quit_called),
                saw_recording: Arc::clone(&saw_recording),
                web_console_called: Arc::clone(&web_console_called),
                retry_capture_called: Arc::new(AtomicBool::new(false)),
            })
        });

        let mut core = Core::new(ApproxTextEngine, Size::new(Points(800.0), Points(600.0)));
        core.set_environment(Environment {
            os: Os::Windows,
            ..Default::default()
        });
        core.mount_root(&Root::of::<TrayTestRoot>());
        let initial = extract_set_tray_menus(core.commit());
        let (click_id, initial_items) = initial.last().expect("initial Windows tray");
        let toggle_id = initial_items
            .iter()
            .find(|(l, _, _)| l == "Start / Stop Recording")
            .map(|(_, id, _)| *id)
            .expect("Start / Stop Recording item");
        let web_id = initial_items
            .iter()
            .find(|(l, _, _)| l == "Open Web Console")
            .map(|(_, id, _)| *id)
            .expect("Open Web Console item");
        let quit_id = initial_items
            .iter()
            .find(|(l, _, _)| l == "Quit Heard")
            .map(|(_, id, _)| *id)
            .expect("Quit Heard item");

        // Primary click with default server_url (http://127.0.0.1:8080) -> live popup enables Open Web Console.
        assert!(dispatch_menu_id(&mut core, *click_id));
        let popups_default = extract_popup_menus(core.commit());
        let popup_default = popups_default.last().expect("live popup emitted");
        let (_, _, popup_enabled_default) = popup_default
            .iter()
            .find(|(l, _, _)| l == "Open Web Console")
            .expect("Open Web Console in Windows live popup");
        assert!(*popup_enabled_default);

        // Explicitly unset server_url -> live popup disables Open Web Console without rebuilding SetTray.
        let mut unset_snap = base_status();
        unset_snap.server_configured = false;
        unset_snap.server_url = None;
        push_status(&mut core, &unset_snap);
        assert!(extract_set_tray_menus(core.commit()).is_empty());
        assert!(dispatch_menu_id(&mut core, *click_id));
        let popups_unset = extract_popup_menus(core.commit());
        let popup_unset = popups_unset.last().expect("live popup emitted");
        let (_, _, popup_enabled_unset) = popup_unset
            .iter()
            .find(|(l, _, _)| l == "Open Web Console")
            .expect("Open Web Console in Windows live popup");
        assert!(!popup_enabled_unset);

        // Server URL toggles across invalid, valid, cleared, and valid IPv6: must NEVER rebuild SetTray!
        let mut snap = base_status();
        snap.state = "recording".to_owned();
        for next_url in [
            Some("https://heard.example.com"),
            Some("https://[:::]"),
            Some("ftp://bad.example.com"),
            None,
            Some("https://[::1]:8080"),
        ] {
            snap.server_configured = next_url.is_some();
            snap.server_url = next_url.map(str::to_owned);
            push_status(&mut core, &snap);
            assert!(
                extract_set_tray_menus(core.commit()).is_empty(),
                "Windows SetTray must NEVER rebuild on server_url change to {next_url:?}"
            );
        }

        // Primary click with valid IPv6 URL -> live popup enables Open Web Console and fires callback.
        assert!(dispatch_menu_id(&mut core, *click_id));
        let popups_valid = extract_popup_menus(core.commit());
        let popup_valid = popups_valid.last().expect("live popup emitted for valid URL");
        let (_, popup_web_id, popup_enabled_valid) = popup_valid
            .iter()
            .find(|(l, _, _)| l == "Open Web Console")
            .expect("Open Web Console in Windows live popup");
        assert!(*popup_enabled_valid);
        assert!(dispatch_menu_id(&mut core, *popup_web_id));
        assert!(web_console_called.load(Ordering::Acquire));

        // Previously issued right-click HMENU IDs MUST STILL WORK after all server_url changes!
        assert!(dispatch_menu_id(&mut core, toggle_id));
        assert!(
            stop_called.load(Ordering::Acquire) && saw_recording.load(Ordering::Acquire),
            "original Windows Stop ID must stay valid after server_url changes"
        );
        assert!(dispatch_menu_id(&mut core, web_id));
        assert!(dispatch_menu_id(&mut core, quit_id));
        assert!(
            quit_called.load(Ordering::Acquire),
            "original Windows Quit ID must stay valid after server_url changes"
        );
    }

    #[test]
    fn macos_and_windows_trays_update_labels_immediately_when_locale_changes() {
        let stop_called = Arc::new(AtomicBool::new(false));
        let quit_called = Arc::new(AtomicBool::new(false));
        let saw_recording = Arc::new(AtomicBool::new(false));
        let web_console_called = Arc::new(AtomicBool::new(false));
        TEST_HOOKS.with(|s| {
            *s.borrow_mut() = Some(TestHooks {
                stop_called: Arc::clone(&stop_called),
                quit_called: Arc::clone(&quit_called),
                saw_recording: Arc::clone(&saw_recording),
                web_console_called: Arc::clone(&web_console_called),
                retry_capture_called: Arc::new(AtomicBool::new(false)),
            })
        });

        // 1. macOS: switching Locale::En -> Locale::ZhCn rebuilds tray menu in Chinese.
        let mut mac_core = Core::new(ApproxTextEngine, Size::new(Points(800.0), Points(600.0)));
        mac_core.set_environment(Environment {
            os: Os::MacOs,
            ..Default::default()
        });
        mac_core.mount_root(&Root::of::<TrayTestRoot>());
        let _ = mac_core.commit();

        mac_core.host_event("set_locale", &nsh_core::JsonValue::String("zh-CN".to_owned()));
        let zh_trays = extract_set_tray_menus(mac_core.commit());
        let (_, zh_items) = zh_trays
            .last()
            .expect("macOS tray must refresh immediately on locale switch");
        assert!(zh_items.iter().any(|(l, _, _)| l == "开始录音"));
        assert!(zh_items.iter().any(|(l, _, _)| l == "设置…"));
        let zh_quit_id = zh_items
            .iter()
            .find(|(l, _, _)| l == "退出 Heard")
            .map(|(_, id, _)| *id)
            .expect("Chinese Quit Heard item present");
        assert!(dispatch_menu_id(&mut mac_core, zh_quit_id));
        assert!(quit_called.load(Ordering::Acquire));

        // 2. Windows: switching Locale re-registers static right-click menu ONCE and live popup uses zh-CN.
        quit_called.store(false, Ordering::Release);
        let mut win_core = Core::new(ApproxTextEngine, Size::new(Points(800.0), Points(600.0)));
        win_core.set_environment(Environment {
            os: Os::Windows,
            ..Default::default()
        });
        win_core.mount_root(&Root::of::<TrayTestRoot>());
        let _ = win_core.commit();

        win_core.host_event("set_locale", &nsh_core::JsonValue::String("zh-CN".to_owned()));
        let win_zh_trays = extract_set_tray_menus(win_core.commit());
        assert_eq!(
            win_zh_trays.len(),
            1,
            "Windows tray must re-register static menu once on locale change"
        );
        let (zh_click_id, win_zh_items) = &win_zh_trays[0];
        assert!(win_zh_items.iter().any(|(l, _, _)| l == "开始 / 停止录音"));
        assert!(win_zh_items.iter().any(|(l, _, _)| l == "退出 Heard"));

        // Subsequent status ticks STILL must not rebuild Windows SetTray!
        let mut snap = base_status();
        snap.state = "recording".to_owned();
        snap.recording_duration_sec = 12.0;
        push_status(&mut win_core, &snap);
        assert!(
            extract_set_tray_menus(win_core.commit()).is_empty(),
            "Windows tray must not rebuild on status ticks after locale switch"
        );

        // Primary click opens live popup menu in Chinese!
        assert!(dispatch_menu_id(&mut win_core, *zh_click_id));
        let popups = extract_popup_menus(win_core.commit());
        let popup_items = popups.last().expect("Windows live popup emitted");
        assert!(popup_items.iter().any(|(l, _, _)| l == "停止录音"));
        assert!(popup_items.iter().any(|(l, _, _)| l == "退出 Heard"));
    }

    #[test]
    fn macos_tray_setup_prompt_tracks_auth_token_configured_without_url_change() {
        let stop_called = Arc::new(AtomicBool::new(false));
        let quit_called = Arc::new(AtomicBool::new(false));
        let saw_recording = Arc::new(AtomicBool::new(false));
        let web_console_called = Arc::new(AtomicBool::new(false));
        TEST_HOOKS.with(|s| {
            *s.borrow_mut() = Some(TestHooks {
                stop_called: Arc::clone(&stop_called),
                quit_called: Arc::clone(&quit_called),
                saw_recording: Arc::clone(&saw_recording),
                web_console_called: Arc::clone(&web_console_called),
                retry_capture_called: Arc::new(AtomicBool::new(false)),
            })
        });

        let mut core = Core::new(ApproxTextEngine, Size::new(Points(800.0), Points(600.0)));
        core.set_environment(Environment {
            os: Os::MacOs,
            ..Default::default()
        });
        core.mount_root(&Root::of::<TrayTestRoot>());
        let initial_trays = extract_set_tray_menus(core.commit());
        let (_, initial_items) = initial_trays
            .last()
            .expect("initial tray mounted with default server_url");
        assert!(
            initial_items
                .iter()
                .any(|(l, _, enabled)| l.starts_with("⚠ Not connected") && *enabled),
            "setup prompt must stay visible when default server_url is set without auth_token"
        );

        let mut snap = base_status();
        snap.server_configured = true;
        snap.server_url = Some("https://heard.example.com".to_owned());
        snap.auth_token_configured = true;
        push_status(&mut core, &snap);
        let ready_trays = extract_set_tray_menus(core.commit());
        let (_, ready_items) = ready_trays
            .last()
            .expect("tray must rebuild when auth_token_configured becomes true");
        assert!(
            !ready_items
                .iter()
                .any(|(l, _, _)| l.starts_with("⚠ Not connected")),
            "setup prompt must disappear once both server_url and auth_token are configured"
        );

        snap.auth_token_configured = false;
        push_status(&mut core, &snap);
        let cleared_trays = extract_set_tray_menus(core.commit());
        let (_, cleared_items) = cleared_trays
            .last()
            .expect("tray must rebuild when auth_token_configured is cleared externally");
        assert!(
            cleared_items
                .iter()
                .any(|(l, _, enabled)| l.starts_with("⚠ Not connected") && *enabled),
            "setup prompt must reappear when auth_token is cleared while server_url stays set"
        );
    }

    #[test]
    fn windows_live_tray_surfaces_missing_mic_guidance_retry_and_clears_on_recovery() {
        use heard_recorder::runtime::CaptureAvailability;

        let retry_capture_called = Arc::new(AtomicBool::new(false));
        TEST_HOOKS.with(|s| {
            *s.borrow_mut() = Some(TestHooks {
                stop_called: Arc::new(AtomicBool::new(false)),
                quit_called: Arc::new(AtomicBool::new(false)),
                saw_recording: Arc::new(AtomicBool::new(false)),
                web_console_called: Arc::new(AtomicBool::new(false)),
                retry_capture_called: Arc::clone(&retry_capture_called),
            })
        });

        let mut core = Core::new(ApproxTextEngine, Size::new(Points(800.0), Points(600.0)));
        core.set_environment(Environment {
            os: Os::Windows,
            ..Default::default()
        });
        core.mount_root(&Root::of::<TrayTestRoot>());
        let initial = extract_set_tray_menus(core.commit());
        let (click_id, static_en_items) = initial.last().expect("Windows tray registered");
        let static_mic_status_id = static_en_items
            .iter()
            .find(|(l, _, enabled)| l == "Microphone Status / Details..." && *enabled)
            .map(|(_, id, _)| *id)
            .expect("Windows static right-click Microphone Status item");
        let static_retry_id = static_en_items
            .iter()
            .find(|(l, _, enabled)| l == "Retry Microphone Check" && *enabled)
            .map(|(_, id, _)| *id)
            .expect("Windows static right-click Retry Microphone item");

        let mut snap = base_status();
        snap.server_configured = true;
        snap.server_url = Some("https://heard.example.com".to_owned());
        snap.auth_token_configured = true;
        snap.auto_detect = true;
        snap.capture_availability = CaptureAvailability::NoInputDevice;
        snap.alerts.push(PlatformAlert {
            kind: PlatformAlertKind::MicrophoneUnavailable,
            title: "No Microphone Detected".to_owned(),
            message: "Connect a microphone".to_owned(),
            silent_secs: None,
        });
        push_status(&mut core, &snap);
        assert!(extract_set_tray_menus(core.commit()).is_empty());

        // Windows static right-click menu IDs stay live across status updates.
        assert!(dispatch_menu_id(&mut core, static_mic_status_id));
        assert!(dispatch_menu_id(&mut core, static_retry_id));
        assert!(retry_capture_called.swap(false, Ordering::AcqRel));

        // EN live popup shows unavailable status, guidance hint, alert details, and working retry action.
        assert!(dispatch_menu_id(&mut core, *click_id));
        let popups_en = extract_popup_menus(core.commit());
        let popup_en = popups_en.last().expect("EN popup");
        assert!(
            popup_en
                .iter()
                .any(|(l, _, _)| l.contains("Recording unavailable — no microphone detected")),
            "expected EN unavailable status in popup: {popup_en:?}"
        );
        assert!(
            popup_en.iter().any(|(l, _, enabled)| {
                l == "Connect a microphone or select a default input device" && !*enabled
            }),
            "expected EN guidance hint in popup: {popup_en:?}"
        );
        assert!(
            popup_en
                .iter()
                .any(|(l, _, enabled)| l == "⚠ No Microphone Detected — Open Details" && *enabled),
            "expected EN alert item in popup: {popup_en:?}"
        );
        let retry_id = popup_en
            .iter()
            .find(|(l, _, enabled)| l == "Retry Microphone Check" && *enabled)
            .map(|(_, id, _)| *id)
            .expect("EN retry microphone menu item");
        assert!(dispatch_menu_id(&mut core, retry_id));
        assert!(retry_capture_called.load(Ordering::Acquire));

        // ZH locale updates static right-click menu and live popup shows Chinese unavailable guidance + retry item.
        core.host_event("set_locale", &nsh_core::JsonValue::String("zh-CN".to_owned()));
        let zh_trays = extract_set_tray_menus(core.commit());
        let (zh_click_id, static_zh_items) = zh_trays.last().expect("Windows ZH tray");
        assert!(
            static_zh_items
                .iter()
                .any(|(l, _, enabled)| l == "麦克风状态 / 详情…" && *enabled),
            "expected ZH static mic status item: {static_zh_items:?}"
        );
        assert!(
            static_zh_items
                .iter()
                .any(|(l, _, enabled)| l == "重新检测麦克风" && *enabled),
            "expected ZH static retry item: {static_zh_items:?}"
        );
        assert!(dispatch_menu_id(&mut core, *zh_click_id));
        let popups_zh = extract_popup_menus(core.commit());
        let popup_zh = popups_zh.last().expect("ZH popup");
        assert!(
            popup_zh
                .iter()
                .any(|(l, _, _)| l.contains("无法录音 · 未检测到麦克风")),
            "expected ZH unavailable status in popup: {popup_zh:?}"
        );
        assert!(
            popup_zh
                .iter()
                .any(|(l, _, enabled)| l == "请连接麦克风或选择系统默认输入设备" && !*enabled),
            "expected ZH guidance hint in popup: {popup_zh:?}"
        );
        assert!(
            popup_zh
                .iter()
                .any(|(l, _, enabled)| l == "重新检测麦克风" && *enabled),
            "expected ZH retry item in popup: {popup_zh:?}"
        );

        // Recovery snapshot clears unavailable status, hint, and retry item immediately.
        snap.capture_availability = CaptureAvailability::Ready;
        snap.alerts.clear();
        snap.state = "standby_preroll".to_owned();
        push_status(&mut core, &snap);
        let _ = core.commit();
        assert!(dispatch_menu_id(&mut core, *zh_click_id));
        let popups_recovered = extract_popup_menus(core.commit());
        let popup_recovered = popups_recovered.last().expect("recovered popup");
        assert!(
            popup_recovered
                .iter()
                .any(|(l, _, _)| l == "状态：待命 · 开会时会自动录音"),
            "expected standby status after recovery: {popup_recovered:?}"
        );
        assert!(
            !popup_recovered.iter().any(|(l, _, _)| l == "重新检测麦克风"
                || l.contains("未检测到可用麦克风")
                || l.contains("默认输入设备")),
            "stale missing-mic items must disappear on recovery: {popup_recovered:?}"
        );
    }

    #[test]
    fn macos_tray_shows_waiting_tcc_setup_item_and_clears_when_authorized() {
        use heard_recorder::runtime::MacosTccReadiness;

        let open_details_called = Arc::new(AtomicBool::new(false));
        TEST_HOOKS.with(|s| {
            *s.borrow_mut() = Some(TestHooks {
                stop_called: Arc::new(AtomicBool::new(false)),
                quit_called: Arc::new(AtomicBool::new(false)),
                saw_recording: Arc::new(AtomicBool::new(false)),
                web_console_called: Arc::new(AtomicBool::new(false)),
                retry_capture_called: Arc::new(AtomicBool::new(false)),
            })
        });
        OPEN_ALERT_DETAILS_CALLED.with(|s| {
            *s.borrow_mut() = Some(Arc::clone(&open_details_called));
        });

        let mut core = Core::new(ApproxTextEngine, Size::new(Points(800.0), Points(600.0)));
        core.set_environment(Environment {
            os: Os::MacOs,
            ..Default::default()
        });
        core.mount_root(&Root::of::<TrayTestRoot>());
        let _ = core.commit();

        let mut snap = base_status();
        snap.server_configured = true;
        snap.server_url = Some("http://127.0.0.1:8080".to_owned());
        snap.auth_token_configured = true;
        snap.loopback_token_discovered = true;
        snap.auto_detect = true;
        snap.macos_tcc = Some(MacosTccReadiness {
            microphone_status: "Not Determined".to_owned(),
            microphone_authorized: false,
            tap_api_supported: true,
            tap_bundle_id_filter_supported: false,
            system_audio_permission_note: String::new(),
            bundle_id: "app.heard.desktop".to_owned(),
            signing_status: "signed".to_owned(),
            usage_descriptions_present: true,
            audio_process_count: 0,
        });
        push_status(&mut core, &snap);
        let trays_en = extract_set_tray_menus(core.commit());
        let (_click_en, items_en) = trays_en.last().expect("EN tray emitted for waiting TCC");
        assert!(
            items_en
                .iter()
                .any(|(l, _, enabled)| l == Locale::En.t().tray_status_waiting_tcc && !*enabled),
            "expected EN waiting-for-mic-permission status: {items_en:?}"
        );
        let setup_id = items_en
            .iter()
            .find(|(l, _, enabled)| l == Locale::En.t().tray_setup_mic_permission && *enabled)
            .map(|(_, id, _)| *id)
            .expect("expected clickable EN microphone permission setup item");
        assert!(dispatch_menu_id(&mut core, setup_id));
        assert!(
            open_details_called.swap(false, Ordering::AcqRel),
            "clicking tray setup mic item must invoke on_open_alert_details"
        );

        // Switch locale to zh-CN and verify localized status and clickable setup item.
        core.host_event("set_locale", &nsh_core::JsonValue::String("zh-CN".to_owned()));
        let trays_zh = extract_set_tray_menus(core.commit());
        let (_click_zh, items_zh) = trays_zh.last().expect("ZH tray emitted");
        assert!(
            items_zh
                .iter()
                .any(|(l, _, enabled)| l == Locale::ZhCn.t().tray_status_waiting_tcc && !*enabled),
            "expected ZH waiting-for-mic-permission status: {items_zh:?}"
        );
        assert!(
            items_zh
                .iter()
                .any(|(l, _, enabled)| l == Locale::ZhCn.t().tray_setup_mic_permission && *enabled),
            "expected clickable ZH microphone permission setup item: {items_zh:?}"
        );

        // Once macOS TCC is granted, TrayRenderKey updates and removes the setup item.
        snap.macos_tcc.as_mut().unwrap().microphone_authorized = true;
        snap.macos_tcc.as_mut().unwrap().microphone_status = "Authorized".to_owned();
        snap.state = "standby_preroll".to_owned();
        push_status(&mut core, &snap);
        let trays_ready = extract_set_tray_menus(core.commit());
        let (_click_ready, items_ready) = trays_ready
            .last()
            .expect("tray must rebuild when macOS TCC flips to authorized");
        assert!(
            !items_ready
                .iter()
                .any(|(l, _, _)| l == Locale::ZhCn.t().tray_setup_mic_permission),
            "microphone permission setup item must disappear once granted: {items_ready:?}"
        );
        assert!(
            items_ready
                .iter()
                .any(|(l, _, _)| l == Locale::ZhCn.t().tray_status_standby),
            "expected standby status once granted: {items_ready:?}"
        );
    }

    #[test]
    fn tray_outbox_flushing_updates_label_and_disables_item_en_and_zh() {
        TEST_HOOKS.with(|s| {
            *s.borrow_mut() = Some(TestHooks {
                stop_called: Arc::new(AtomicBool::new(false)),
                quit_called: Arc::new(AtomicBool::new(false)),
                saw_recording: Arc::new(AtomicBool::new(false)),
                web_console_called: Arc::new(AtomicBool::new(false)),
                retry_capture_called: Arc::new(AtomicBool::new(false)),
            })
        });

        let mut core = Core::new(ApproxTextEngine, Size::new(Points(800.0), Points(600.0)));
        core.set_environment(Environment {
            os: Os::MacOs,
            ..Default::default()
        });
        core.mount_root(&Root::of::<TrayTestRoot>());
        let _ = core.commit();

        for (locale_tag, locale) in [("en", Locale::En), ("zh-CN", Locale::ZhCn)] {
            core.host_event("set_locale", &nsh_core::JsonValue::String(locale_tag.to_owned()));
            let _ = core.commit();

            let mut snap = base_status();
            snap.server_configured = true;
            snap.outbox_pending = 2;
            snap.outbox_flushing = false;
            push_status(&mut core, &snap);
            let trays_idle = extract_set_tray_menus(core.commit());
            let (_, items_idle) = trays_idle.last().expect("idle tray emitted");
            assert!(
                items_idle
                    .iter()
                    .any(|(l, _, enabled)| l == locale.t().tray_flush_outbox && *enabled),
                "Upload Now must be enabled when pending > 0 and not flushing ({locale:?}): {items_idle:?}"
            );

            // While flushing: TrayRenderKey changes, queue line shows uploading, item disabled.
            let key_idle = TrayRenderKey::from_state(&snap, false, None, false, locale);
            snap.outbox_flushing = true;
            let key_flushing = TrayRenderKey::from_state(&snap, false, None, false, locale);
            assert_ne!(key_idle, key_flushing);
            push_status(&mut core, &snap);
            let trays_flushing = extract_set_tray_menus(core.commit());
            let (_, items_flushing) = trays_flushing
                .last()
                .expect("tray must rebuild when outbox_flushing flips true");
            assert!(
                items_flushing
                    .iter()
                    .any(|(l, _, enabled)| l == locale.t().tray_flushing_outbox && !*enabled),
                "tray menu must show disabled Uploading item while outbox_flushing is true ({locale:?}): {items_flushing:?}"
            );
            match locale {
                Locale::En => assert!(
                    items_flushing.iter().any(|(l, _, _)| l.contains("(uploading…)")),
                    "expected EN uploading queue status: {items_flushing:?}"
                ),
                Locale::ZhCn => assert!(
                    items_flushing.iter().any(|(l, _, _)| l.contains("（正在上传…）")),
                    "expected ZH uploading queue status: {items_flushing:?}"
                ),
            }

            // Once drained: item returns to disabled Upload Now and uploading marker clears.
            snap.outbox_pending = 0;
            snap.outbox_flushing = false;
            push_status(&mut core, &snap);
            let trays_drained = extract_set_tray_menus(core.commit());
            let (_, items_drained) = trays_drained
                .last()
                .expect("tray must rebuild when flush drains to empty");
            assert!(
                items_drained
                    .iter()
                    .any(|(l, _, enabled)| l == locale.t().tray_flush_outbox && !*enabled),
                "Upload Now must be disabled once queue drains to 0 ({locale:?}): {items_drained:?}"
            );
            assert!(
                !items_drained
                    .iter()
                    .any(|(l, _, _)| l.contains("uploading…") || l.contains("正在上传…")),
                "uploading indicator must clear once flush finishes ({locale:?}): {items_drained:?}"
            );
        }
    }

    #[test]
    fn tray_exposes_quick_note_retry_failed_and_open_latest_summary_items() {
        let stop_called = Arc::new(AtomicBool::new(false));
        let quit_called = Arc::new(AtomicBool::new(false));
        let saw_recording = Arc::new(AtomicBool::new(false));
        let web_console_called = Arc::new(AtomicBool::new(false));
        TEST_HOOKS.with(|s| {
            *s.borrow_mut() = Some(TestHooks {
                stop_called: Arc::clone(&stop_called),
                quit_called: Arc::clone(&quit_called),
                saw_recording: Arc::clone(&saw_recording),
                web_console_called: Arc::clone(&web_console_called),
                retry_capture_called: Arc::new(AtomicBool::new(false)),
            })
        });

        let mut core = Core::new(ApproxTextEngine, Size::new(Points(800.0), Points(600.0)));
        core.set_environment(Environment {
            os: Os::MacOs,
            ..Default::default()
        });
        core.mount_root(&Root::of::<TrayTestRoot>());
        let _ = core.commit();

        let mut snap = base_status();
        snap.server_configured = true;
        snap.server_url = Some("https://heard.example.com".to_owned());
        snap.outbox_failed = 2;
        snap.outbox_last_error = Some("http_401_unauthorized".to_owned());
        snap.recent_session = Some(heard_recorder::runtime::RecentSessionRef {
            session_client_id: "client-99".to_owned(),
            source_app: "zoom".to_owned(),
            title_hint: Some("Design Sync".to_owned()),
            tags: vec!["product".to_owned()],
            server_session_id: Some("sess_42".to_owned()),
            is_recording: false,
        });
        snap.recent_uploads = vec![heard_recorder::outbox::UploadedSessionRecord {
            session_client_id: "client-99".to_owned(),
            server_url: "https://heard.example.com".to_owned(),
            session_id: "sess_42".to_owned(),
            job_id: "job_42".to_owned(),
            source_app: "zoom".to_owned(),
            title_hint: Some("Design Sync".to_owned()),
            tags: vec!["product".to_owned()],
            ended_at: None,
            uploaded_at: "2026-12-20T10:00:00Z".to_owned(),
            deduplicated: false,
            job_status: "done".to_owned(),
            job_stage: Some("done".to_owned()),
            failed_stage: None,
            summary_title: Some("Design Sync Summary".to_owned()),
            summary_ready_notified: false,
            echo_detected: false,
            echo_segments_removed: 0,
            echo_bleed_ratio: 0.0,
            echo_tip_notified: false,
        }];
        push_status(&mut core, &snap);
        let trays = extract_set_tray_menus(core.commit());
        let (_, items) = trays.last().expect("tray emitted");

        assert!(items.iter().any(|(l, _, enabled)| {
            l == Locale::En.t().tray_add_note_recent && *enabled
        }));
        assert!(items.iter().any(|(l, _, enabled)| {
            l.contains("Retry Failed Uploads (2)") && *enabled
        }));
        assert!(items.iter().any(|(l, _, enabled)| {
            l.contains("Open Latest Summary: Design Sync Summary") && *enabled
        }));
        assert!(
            items
                .iter()
                .any(|(l, _, _)| l.contains("http_401_unauthorized")),
            "redacted last_error must be shown on outbox queue line: {items:?}"
        );
    }

    #[test]
    fn tray_controls_remain_non_blocking_when_echo_detected() {
        TEST_HOOKS.with(|s| {
            *s.borrow_mut() = Some(TestHooks {
                stop_called: Arc::new(AtomicBool::new(false)),
                quit_called: Arc::new(AtomicBool::new(false)),
                saw_recording: Arc::new(AtomicBool::new(false)),
                web_console_called: Arc::new(AtomicBool::new(false)),
                retry_capture_called: Arc::new(AtomicBool::new(false)),
            })
        });

        let mut core = Core::new(ApproxTextEngine, Size::new(Points(800.0), Points(600.0)));
        core.set_environment(Environment {
            os: Os::MacOs,
            ..Default::default()
        });
        core.mount_root(&Root::of::<TrayTestRoot>());
        let _ = core.commit();

        let mut snap = base_status();
        snap.server_configured = true;
        snap.server_url = Some("https://heard.example.com".to_owned());
        snap.recent_uploads = vec![heard_recorder::outbox::UploadedSessionRecord {
            session_client_id: "client-echo".to_owned(),
            server_url: "https://heard.example.com".to_owned(),
            session_id: "sess_echo".to_owned(),
            job_id: "job_echo".to_owned(),
            source_app: "zoom".to_owned(),
            title_hint: Some("Echo Meeting".to_owned()),
            tags: Vec::new(),
            ended_at: None,
            uploaded_at: "2026-12-20T10:00:00Z".to_owned(),
            deduplicated: false,
            job_status: "done".to_owned(),
            job_stage: Some("done".to_owned()),
            failed_stage: None,
            summary_title: Some("Echo Meeting".to_owned()),
            summary_ready_notified: false,
            echo_detected: true,
            echo_segments_removed: 5,
            echo_bleed_ratio: 0.45,
            echo_tip_notified: false,
        }];
        push_status(&mut core, &snap);
        let trays = extract_set_tray_menus(core.commit());
        let (_, items) = trays.last().expect("tray emitted");

        assert!(items.iter().any(|(l, _, enabled)| l == Locale::En.t().tray_start_recording && *enabled));
        assert!(items.iter().any(|(l, _, enabled)| l == Locale::En.t().tray_auto_detect_meetings && *enabled));
        assert!(items.iter().any(|(l, _, enabled)| l == Locale::En.t().tray_settings && *enabled));
        assert!(items.iter().any(|(l, _, enabled)| l == Locale::En.t().tray_quit && *enabled));
        assert!(items.iter().any(|(l, _, enabled)| l.contains("Open Latest Summary: Echo Meeting") && *enabled));
        assert!(
            !items.iter().any(|(l, _, _)| l.contains("Open Details")),
            "gentle echo tip must not create a blocking platform alert in tray: {items:?}"
        );
    }

    fn extract_set_tray_visuals(
        batch: Option<nsh_core::MountBatch>,
    ) -> Vec<(Option<String>, Vec<String>)> {
        let mut out = Vec::new();
        let Some(batch) = batch else { return out };
        for item in batch.items {
            if let MountItem::Command {
                command: Command::Desktop(desktop),
                ..
            } = item
                && let DesktopCommand::SetTray(Some(t)) = *desktop
            {
                let icon_uri = t.icon.as_ref().map(|src| src.uri.to_string());
                let title: Vec<String> = t.title.iter().map(|r| r.text.clone()).collect();
                out.push((icon_uri, title));
            }
        }
        out
    }

    #[test]
    fn macos_tray_sets_theme_and_recording_icons_and_omits_idle_title() {
        TEST_HOOKS.with(|s| {
            *s.borrow_mut() = Some(TestHooks {
                stop_called: Arc::new(AtomicBool::new(false)),
                quit_called: Arc::new(AtomicBool::new(false)),
                saw_recording: Arc::new(AtomicBool::new(false)),
                web_console_called: Arc::new(AtomicBool::new(false)),
                retry_capture_called: Arc::new(AtomicBool::new(false)),
            })
        });

        let mut core = Core::new(ApproxTextEngine, Size::new(Points(800.0), Points(600.0)));
        core.set_environment(Environment {
            os: Os::MacOs,
            dark: false,
            ..Default::default()
        });
        core.mount_root(&Root::of::<TrayTestRoot>());
        let light_idle = extract_set_tray_visuals(core.commit());
        let (light_idle_icon, light_idle_title) = light_idle.last().expect("initial light tray");
        let light_idle_icon = light_idle_icon
            .as_deref()
            .expect("macOS tray must carry embedded PNG icon");
        assert!(light_idle_icon.starts_with("data:image/png;nsh-key="));
        assert!(
            light_idle_title.is_empty(),
            "idle macOS tray must omit Heard text, got {light_idle_title:?}"
        );

        // Switching to Dark Mode swaps to the dark monochrome tray icon.
        core.set_environment(Environment {
            os: Os::MacOs,
            dark: true,
            ..Default::default()
        });
        let dark_idle = extract_set_tray_visuals(core.commit());
        let (dark_idle_icon, dark_idle_title) = dark_idle.last().expect("dark mode tray update");
        let dark_idle_icon = dark_idle_icon
            .as_deref()
            .expect("dark macOS tray must carry embedded PNG icon");
        assert_ne!(
            light_idle_icon, dark_idle_icon,
            "dark mode switch must swap to the dark-theme tray icon"
        );
        assert!(dark_idle_title.is_empty());

        // Entering recording switches to the recording icon variant and shows compact timer text.
        let mut snap = base_status();
        snap.state = "recording".to_owned();
        snap.recording_duration_sec = 75.0;
        push_status(&mut core, &snap);
        let dark_rec = extract_set_tray_visuals(core.commit());
        let (dark_rec_icon, dark_rec_title) = dark_rec.last().expect("recording tray update");
        let dark_rec_icon = dark_rec_icon
            .as_deref()
            .expect("recording tray must carry icon");
        assert_ne!(
            dark_idle_icon, dark_rec_icon,
            "recording state must swap to the recording tray icon"
        );
        assert!(
            dark_rec_title.iter().any(|t| t.contains("01:15")),
            "recording state must show elapsed timer, got {dark_rec_title:?}"
        );
    }
}
