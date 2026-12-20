use heard_recorder::current_rss_mb;
use heard_recorder::runtime::RecorderRuntimeHandle;
use nsh_engine::{HostChannel, JsonValue};
use std::fs;
use std::io::{BufRead, BufReader, Read, Write};
use std::os::fd::AsRawFd;
use std::os::unix::fs::{DirBuilderExt, FileTypeExt, MetadataExt, PermissionsExt};
use std::os::unix::net::{UnixListener, UnixStream};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::{Duration, Instant};

const MAX_HARNESS_LINE_BYTES: usize = 64 * 1024;
const HARNESS_IO_TIMEOUT: Duration = Duration::from_secs(2);

pub struct HarnessTelemetry {
    pub window_open: AtomicBool,
    pub quick_start_open: AtomicBool,
    pub quick_note_open: AtomicBool,
    pub open_started_at: Mutex<Option<Instant>>,
    pub last_open_latency_ms: Mutex<Option<f64>>,
    pub ready_count: AtomicU64,
    pub last_summary_notified_session: Mutex<Option<String>>,
    pub non_credential_form_snapshot: Mutex<Option<serde_json::Value>>,
}

impl Default for HarnessTelemetry {
    fn default() -> Self {
        Self {
            window_open: AtomicBool::new(false),
            quick_start_open: AtomicBool::new(false),
            quick_note_open: AtomicBool::new(false),
            open_started_at: Mutex::new(None),
            last_open_latency_ms: Mutex::new(None),
            ready_count: AtomicU64::new(0),
            last_summary_notified_session: Mutex::new(None),
            non_credential_form_snapshot: Mutex::new(None),
        }
    }
}

#[derive(Clone, Copy)]
struct SocketIdentity {
    dev: u64,
    ino: u64,
}

pub struct HarnessGuard {
    sock_path: PathBuf,
    identity: SocketIdentity,
    stop: Arc<AtomicBool>,
    join_handle: Option<thread::JoinHandle<()>>,
}

fn remove_owned_socket(sock_path: &Path, identity: SocketIdentity) {
    if let Ok(meta) = fs::symlink_metadata(sock_path)
        && meta.file_type().is_socket()
        && meta.dev() == identity.dev
        && meta.ino() == identity.ino
    {
        let _ = fs::remove_file(sock_path);
    }
}

impl Drop for HarnessGuard {
    fn drop(&mut self) {
        self.stop.store(true, Ordering::Release);
        if let Some(handle) = self.join_handle.take() {
            let _ = handle.join();
        }
        remove_owned_socket(&self.sock_path, self.identity);
    }
}

fn verify_peer_same_uid(stream: &UnixStream) -> bool {
    #[cfg(target_os = "macos")]
    {
        unsafe extern "C" {
            fn getpeereid(
                fildes: std::ffi::c_int,
                euid: *mut u32,
                egid: *mut u32,
            ) -> std::ffi::c_int;
            fn geteuid() -> u32;
        }
        let mut peer_uid: u32 = u32::MAX;
        let mut peer_gid: u32 = u32::MAX;
        // SAFETY: `stream.as_raw_fd()` is an open Unix domain socket owned by `stream`;
        // `peer_uid` and `peer_gid` are valid aligned out-pointers on the stack.
        let rc = unsafe { getpeereid(stream.as_raw_fd(), &mut peer_uid, &mut peer_gid) };
        if rc != 0 {
            return false;
        }
        // SAFETY: `geteuid` is an always-safe POSIX syscall with no pointer arguments.
        let my_uid = unsafe { geteuid() };
        peer_uid == my_uid
    }
    #[cfg(not(target_os = "macos"))]
    {
        let _ = stream.as_raw_fd();
        false
    }
}

fn prepare_socket_path(sock_path: &Path) -> Result<(), String> {
    if let Some(parent) = sock_path.parent()
        && !parent.as_os_str().is_empty()
        && !parent.exists()
    {
        // Only apply 0700 mode when creating a brand-new parent directory; never mutate
        // permissions of an existing directory owned by the caller or system (e.g. /tmp).
        let mut builder = fs::DirBuilder::new();
        builder.recursive(true).mode(0o700);
        builder
            .create(parent)
            .map_err(|e| format!("failed to create harness socket dir: {e}"))?;
    }

    match fs::symlink_metadata(sock_path) {
        Ok(meta) => {
            if meta.file_type().is_socket() {
                fs::remove_file(sock_path)
                    .map_err(|e| format!("failed to replace stale harness socket: {e}"))?;
            } else {
                return Err(format!(
                    "refusing to overwrite non-socket path {}",
                    sock_path.display()
                ));
            }
        }
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => {}
        Err(err) => {
            return Err(format!(
                "failed to inspect harness socket path {}: {err}",
                sock_path.display()
            ));
        }
    }
    Ok(())
}

fn read_bounded_line(stream: &UnixStream) -> Result<String, String> {
    let reader_stream = stream
        .try_clone()
        .map_err(|e| format!("clone failed: {e}"))?;
    let mut reader = BufReader::new(reader_stream.take((MAX_HARNESS_LINE_BYTES + 1) as u64));
    let mut line = String::new();
    let n = reader
        .read_line(&mut line)
        .map_err(|e| format!("read failed: {e}"))?;
    if n > MAX_HARNESS_LINE_BYTES {
        return Err("command exceeds maximum length".to_owned());
    }
    Ok(line)
}

pub fn spawn_harness_socket(
    sock_path: PathBuf,
    host: HostChannel,
    runtime: RecorderRuntimeHandle,
    telemetry: Arc<HarnessTelemetry>,
) -> Option<HarnessGuard> {
    if let Err(err) = prepare_socket_path(&sock_path) {
        eprintln!("heard-desktop: {err}");
        return None;
    }

    let listener = match UnixListener::bind(&sock_path) {
        Ok(l) => l,
        Err(err) => {
            eprintln!(
                "heard-desktop: failed to bind harness socket {}: {err}",
                sock_path.display()
            );
            return None;
        }
    };
    let _ = fs::set_permissions(&sock_path, fs::Permissions::from_mode(0o600));
    let identity = match fs::symlink_metadata(&sock_path) {
        Ok(meta) => SocketIdentity {
            dev: meta.dev(),
            ino: meta.ino(),
        },
        Err(_) => return None,
    };
    let _ = listener.set_nonblocking(true);

    let stop = Arc::new(AtomicBool::new(false));
    let stop_bg = Arc::clone(&stop);

    let join_handle = thread::Builder::new()
        .name("heard-desktop-harness".to_owned())
        .spawn(move || {
            while !stop_bg.load(Ordering::Acquire) {
                match listener.accept() {
                    Ok((stream, _)) => {
                        let _ = stream.set_nonblocking(false);
                        let _ = stream.set_read_timeout(Some(HARNESS_IO_TIMEOUT));
                        let _ = stream.set_write_timeout(Some(HARNESS_IO_TIMEOUT));
                        if !verify_peer_same_uid(&stream) {
                            continue;
                        }
                        let line = match read_bounded_line(&stream) {
                            Ok(l) => l,
                            Err(_) => continue,
                        };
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
                                    "quick_note_open": telemetry.quick_note_open.load(Ordering::Acquire),
                                    "ready_count": telemetry.ready_count.load(Ordering::Acquire),
                                    "last_open_latency_ms": *telemetry.last_open_latency_ms.lock().unwrap_or_else(|e| e.into_inner()),
                                    "last_summary_notified_session": *telemetry.last_summary_notified_session.lock().unwrap_or_else(|e| e.into_inner()),
                                    "form_non_credentials": *telemetry.non_credential_form_snapshot.lock().unwrap_or_else(|e| e.into_inner()),
                                    "status": status,
                                })
                            }
                            "open_quick_note" => {
                                let _ = host.send(
                                    "desktop_cmd",
                                    JsonValue::String("open_quick_note".to_owned()),
                                );
                                serde_json::json!({"ok": true})
                            }
                            "retry_failed_outbox" => {
                                match runtime.retry_failed_outbox() {
                                    Ok(out) => serde_json::json!({"ok": true, "outcome": out}),
                                    Err(err) => serde_json::json!({"ok": false, "error": format!("{err:#}")}),
                                }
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
                            "quit" => {
                                let _ = host.send(
                                    "desktop_cmd",
                                    JsonValue::String("quit".to_owned()),
                                );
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
                    Err(err) if err.kind() == std::io::ErrorKind::WouldBlock => {
                        thread::sleep(Duration::from_millis(25));
                    }
                    Err(_) => break,
                }
            }
        })
        .ok();

    Some(HarnessGuard {
        sock_path,
        identity,
        stop,
        join_handle,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn harness_preserves_existing_parent_dir_mode_and_refuses_non_socket_delete() {
        let dir = std::env::temp_dir().join(format!("hd-harn-{}", std::process::id()));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        fs::set_permissions(&dir, fs::Permissions::from_mode(0o755)).unwrap();

        let regular = dir.join("not-a-socket.txt");
        fs::write(&regular, "keep-me").unwrap();
        let err = prepare_socket_path(&regular).unwrap_err();
        assert!(err.contains("refusing to overwrite non-socket"));
        assert_eq!(fs::read_to_string(&regular).unwrap(), "keep-me");
        assert_eq!(
            fs::metadata(&dir).unwrap().permissions().mode() & 0o777,
            0o755,
            "existing parent dir permissions must not be changed"
        );

        // Bind a real socket, replace it with a regular file, and confirm cleanup skips it.
        let sock = dir.join("test.sock");
        prepare_socket_path(&sock).unwrap();
        let listener = UnixListener::bind(&sock).unwrap();
        let meta = fs::symlink_metadata(&sock).unwrap();
        let identity = SocketIdentity {
            dev: meta.dev(),
            ino: meta.ino(),
        };
        drop(listener);
        fs::remove_file(&sock).unwrap();
        fs::write(&sock, "replaced-regular-file").unwrap();

        remove_owned_socket(&sock, identity);
        assert_eq!(
            fs::read_to_string(&sock).unwrap(),
            "replaced-regular-file",
            "cleanup must not delete a non-socket file that replaced the socket"
        );

        let _ = fs::remove_dir_all(&dir);
    }
}
