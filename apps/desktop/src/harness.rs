#[cfg(unix)]
use heard_recorder::current_rss_mb;
#[cfg(unix)]
use heard_recorder::runtime::RecorderRuntimeHandle;
#[cfg(unix)]
use nsh_engine::{HostChannel, JsonValue};
#[cfg(unix)]
use std::fs;
#[cfg(unix)]
use std::io::{BufRead, BufReader, Write};
#[cfg(unix)]
use std::os::unix::net::UnixListener;
#[cfg(unix)]
use std::path::PathBuf;
#[cfg(unix)]
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
#[cfg(unix)]
use std::sync::{Arc, Mutex};
#[cfg(unix)]
use std::thread;
#[cfg(unix)]
use std::time::Instant;

#[cfg(unix)]
pub struct HarnessTelemetry {
    pub window_open: AtomicBool,
    pub quick_start_open: AtomicBool,
    pub open_started_at: Mutex<Option<Instant>>,
    pub last_open_latency_ms: Mutex<Option<f64>>,
    pub ready_count: AtomicU64,
}

#[cfg(unix)]
impl Default for HarnessTelemetry {
    fn default() -> Self {
        Self {
            window_open: AtomicBool::new(false),
            quick_start_open: AtomicBool::new(false),
            open_started_at: Mutex::new(None),
            last_open_latency_ms: Mutex::new(None),
            ready_count: AtomicU64::new(0),
        }
    }
}

#[cfg(unix)]
pub fn spawn_harness_socket(
    sock_path: PathBuf,
    host: HostChannel,
    runtime: RecorderRuntimeHandle,
    telemetry: Arc<HarnessTelemetry>,
) {
    let _ = fs::remove_file(&sock_path);
    if let Some(parent) = sock_path.parent() {
        let _ = fs::create_dir_all(parent);
    }
    let listener = match UnixListener::bind(&sock_path) {
        Ok(l) => l,
        Err(err) => {
            eprintln!(
                "heard-desktop: failed to bind harness socket {}: {err}",
                sock_path.display()
            );
            return;
        }
    };
    let _ = thread::Builder::new()
        .name("heard-desktop-harness".to_owned())
        .spawn(move || {
            for stream in listener.incoming().flatten() {
                let mut reader = BufReader::new(match stream.try_clone() {
                    Ok(s) => s,
                    Err(_) => continue,
                });
                let mut line = String::new();
                if reader.read_line(&mut line).is_err() {
                    continue;
                }
                let cmd = line.trim();
                let resp = match cmd {
                    "ping" => {
                        let status = runtime.status_snapshot();
                        serde_json::json!({
                            "ok": true,
                            "pid": std::process::id(),
                            "rss_mb": current_rss_mb(),
                            "window_open": telemetry.window_open.load(Ordering::Acquire),
                            "quick_start_open": telemetry.quick_start_open.load(Ordering::Acquire),
                            "ready_count": telemetry.ready_count.load(Ordering::Acquire),
                            "last_open_latency_ms": *telemetry.last_open_latency_ms.lock().unwrap_or_else(|e| e.into_inner()),
                            "status": status,
                        })
                    }
                    "open_settings" => {
                        *telemetry
                            .open_started_at
                            .lock()
                            .unwrap_or_else(|e| e.into_inner()) = Some(Instant::now());
                        let _ = host.send(
                            "desktop_cmd",
                            JsonValue::String("open_settings".to_owned()),
                        );
                        serde_json::json!({"ok": true, "action": "opening-settings"})
                    }
                    "close_settings" => {
                        let _ = host.send(
                            "desktop_cmd",
                            JsonValue::String("close_settings".to_owned()),
                        );
                        serde_json::json!({"ok": true, "action": "closing-settings"})
                    }
                    "open_quick_start" => {
                        let _ = host.send(
                            "desktop_cmd",
                            JsonValue::String("open_quick_start".to_owned()),
                        );
                        serde_json::json!({"ok": true})
                    }
                    "close_quick_start" => {
                        let _ = host.send(
                            "desktop_cmd",
                            JsonValue::String("close_quick_start".to_owned()),
                        );
                        serde_json::json!({"ok": true})
                    }
                    "toggle_advanced" => {
                        let _ = host.send(
                            "desktop_cmd",
                            JsonValue::String("toggle_advanced".to_owned()),
                        );
                        serde_json::json!({"ok": true})
                    }
                    "ui_save_codec_opus" => {
                        let _ = host.send(
                            "desktop_cmd",
                            JsonValue::String("ui_save_codec_opus".to_owned()),
                        );
                        serde_json::json!({"ok": true})
                    }
                    "start" => match runtime.start(None, Vec::new()) {
                        Ok(sid) => serde_json::json!({"ok": true, "session_client_id": sid}),
                        Err(err) => serde_json::json!({"ok": false, "error": format!("{err:#}")}),
                    },
                    s if s.starts_with("start:") => {
                        let rest = &s["start:".len()..];
                        let (title_part, tags_part) = rest.split_once('|').unwrap_or((rest, ""));
                        let draft = crate::model::QuickStartDraft {
                            title_hint: title_part.to_owned(),
                            tags_input: tags_part.to_owned(),
                        };
                        let (title_hint, tags) = draft.into_start_args();
                        match runtime.start(title_hint, tags) {
                            Ok(sid) => serde_json::json!({"ok": true, "session_client_id": sid}),
                            Err(err) => {
                                serde_json::json!({"ok": false, "error": format!("{err:#}")})
                            }
                        }
                    }
                    "stop" => match runtime.stop() {
                        Ok(sid) => serde_json::json!({"ok": true, "session_client_id": sid}),
                        Err(err) => serde_json::json!({"ok": false, "error": format!("{err:#}")}),
                    },
                    "flush_outbox" => match runtime.flush_outbox() {
                        Ok(()) => serde_json::json!({"ok": true}),
                        Err(err) => serde_json::json!({"ok": false, "error": format!("{err:#}")}),
                    },
                    "set_auto_detect:true" => match runtime.set_auto_detect(true) {
                        Ok(cfg) => serde_json::json!({"ok": true, "config": cfg}),
                        Err(err) => serde_json::json!({"ok": false, "error": format!("{err:#}")}),
                    },
                    "set_auto_detect:false" => match runtime.set_auto_detect(false) {
                        Ok(cfg) => serde_json::json!({"ok": true, "config": cfg}),
                        Err(err) => serde_json::json!({"ok": false, "error": format!("{err:#}")}),
                    },
                    "check_tcc" => {
                        let tcc = runtime.refresh_tcc();
                        serde_json::json!({"ok": true, "tcc": tcc})
                    }
                    "quit" => {
                        let _ = host.send("desktop_cmd", JsonValue::String("quit".to_owned()));
                        serde_json::json!({"ok": true})
                    }
                    other => {
                        serde_json::json!({"ok": false, "error": format!("unknown command: {other}")})
                    }
                };
                let mut writer = stream;
                let _ = writeln!(writer, "{resp}");
                let _ = writer.flush();
            }
        });
}
