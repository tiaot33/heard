use crate::detect::{AttributedApp, AttributionSource};
use std::path::{Component, Path, PathBuf};

const MAX_PARENT_HOPS: usize = 12;

const TERMINAL_SHELL_BUNDLE_IDS: &[&str] = &[
    "com.apple.terminal",
    "com.googlecode.iterm2",
    "dev.warp.warp-stable",
    "dev.warp.warp",
    "dev.warp.warp-preview",
    "org.alacritty",
    "io.alacritty",
    "com.github.wez.wezterm",
    "net.kovidgoyal.kitty",
    "com.mitchellh.ghostty",
    "co.zeit.hyper",
    "org.tabby",
];

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct BundleInfo {
    pub bundle_id: String,
    pub app_name: String,
}

pub trait ProcessInspector {
    fn pid_path(&self, pid: i32) -> Option<String>;
    fn read_app_bundle_info(&self, app_bundle_path: &Path) -> Option<BundleInfo>;
    fn responsible_pid(&self, pid: i32) -> Option<i32>;
    fn parent_pid(&self, pid: i32) -> Option<i32>;
}

pub fn is_terminal_shell_bundle(bundle_id: &str) -> bool {
    let norm = bundle_id.trim().to_ascii_lowercase();
    TERMINAL_SHELL_BUNDLE_IDS.contains(&norm.as_str())
}

pub fn find_outermost_app_bundle(exe_path: &str) -> Option<PathBuf> {
    let path = Path::new(exe_path);
    let mut accumulated = PathBuf::new();
    for component in path.components() {
        accumulated.push(component.as_os_str());
        if let Component::Normal(name) = component
            && let Some(name_str) = name.to_str()
            && name_str.len() > 4
            && name_str[name_str.len() - 4..].eq_ignore_ascii_case(".app")
        {
            return Some(accumulated);
        }
    }
    None
}

fn app_name_from_bundle_path(app_bundle_path: &Path) -> String {
    app_bundle_path
        .file_stem()
        .and_then(|s| s.to_str())
        .filter(|s| !s.is_empty())
        .unwrap_or("Unknown")
        .to_owned()
}

fn exe_basename(exe_path: &str) -> Option<String> {
    Path::new(exe_path)
        .file_name()
        .and_then(|s| s.to_str())
        .filter(|s| !s.is_empty())
        .map(ToOwned::to_owned)
}

fn bundle_info_for_pid(pid: i32, inspector: &dyn ProcessInspector) -> Option<BundleInfo> {
    let exe_path = inspector.pid_path(pid)?;
    let app_path = find_outermost_app_bundle(&exe_path)?;
    if let Some(info) = inspector.read_app_bundle_info(&app_path)
        && !info.bundle_id.trim().is_empty()
    {
        return Some(info);
    }
    None
}

fn normalize_helper_bundle_id(raw_bundle_id: &str) -> &str {
    let trimmed = raw_bundle_id.trim();
    if trimmed.eq_ignore_ascii_case("com.alibaba.DingTalk-Helper") {
        return "com.alibaba.DingTalkMac";
    }
    trimmed
}

pub fn attribute_process(
    pid: i32,
    audio_object_id: u32,
    raw_bundle_id: Option<&str>,
    inspector: &dyn ProcessInspector,
) -> AttributedApp {
    let exe_path = inspector.pid_path(pid);

    // Layer 1: Outermost .app bundle along proc_pidpath(pid).
    if let Some(ref path) = exe_path
        && let Some(app_path) = find_outermost_app_bundle(path)
        && let Some(info) = inspector.read_app_bundle_info(&app_path)
        && !info.bundle_id.trim().is_empty()
    {
        return AttributedApp {
            bundle_id: info.bundle_id,
            app_name: if info.app_name.is_empty() {
                app_name_from_bundle_path(&app_path)
            } else {
                info.app_name
            },
            pid,
            audio_object_id,
            attribution_source: AttributionSource::OutermostAppBundle,
        };
    }

    // Layer 2: System XPC responsibility (excluding terminal shells running CLI audio tools).
    if let Some(resp_pid) = inspector.responsible_pid(pid)
        && resp_pid > 1
        && resp_pid != pid
        && let Some(info) = bundle_info_for_pid(resp_pid, inspector)
        && !is_terminal_shell_bundle(&info.bundle_id)
    {
        return AttributedApp {
            bundle_id: info.bundle_id,
            app_name: info.app_name,
            pid,
            audio_object_id,
            attribution_source: AttributionSource::ResponsibilityXpc,
        };
    }

    // Layer 3: Parent process chain walk (bounded to 12 hops, cycle & PID <= 1 guarded).
    let mut visited = [0i32; MAX_PARENT_HOPS + 1];
    visited[0] = pid;
    let mut current_pid = pid;

    for visited_len in 1..=MAX_PARENT_HOPS {
        let Some(ppid) = inspector.parent_pid(current_pid) else {
            break;
        };
        if ppid <= 1 || visited[..visited_len].contains(&ppid) {
            break;
        }
        visited[visited_len] = ppid;
        current_pid = ppid;

        if let Some(info) = bundle_info_for_pid(ppid, inspector)
            && !is_terminal_shell_bundle(&info.bundle_id)
        {
            return AttributedApp {
                bundle_id: info.bundle_id,
                app_name: info.app_name,
                pid,
                audio_object_id,
                attribution_source: AttributionSource::ParentProcessChain,
            };
        }
    }

    // Layer 3b: CoreAudio kAudioProcessPropertyBundleID fallback.
    if let Some(raw) = raw_bundle_id.map(str::trim).filter(|s| !s.is_empty()) {
        let normalized = normalize_helper_bundle_id(raw);
        let app_name = exe_path
            .as_deref()
            .and_then(exe_basename)
            .unwrap_or_else(|| normalized.to_owned());
        return AttributedApp {
            bundle_id: normalized.to_owned(),
            app_name,
            pid,
            audio_object_id,
            attribution_source: AttributionSource::CoreAudioBundleId,
        };
    }

    // Layer 3c: Process executable basename fallback.
    let proc_name = exe_path
        .as_deref()
        .and_then(exe_basename)
        .unwrap_or_else(|| format!("pid-{pid}"));
    AttributedApp {
        bundle_id: proc_name.clone(),
        app_name: proc_name,
        pid,
        audio_object_id,
        attribution_source: AttributionSource::ProcessNameFallback,
    }
}

#[cfg(target_os = "macos")]
mod macos_impl {
    use super::*;
    use crate::detect::{AudioProcessSnapshot, HalEventDebouncer};
    use anyhow::{Result, anyhow};
    use cidre::{
        cf,
        core_audio::{Obj, PropAddr, PropSelector, System, hardware_err},
        os,
    };
    use std::cell::RefCell;
    use std::collections::{HashMap, HashSet};
    use std::ffi::c_void;
    use std::sync::OnceLock;
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::time::{Duration, Instant};

    type ResponsibilityFn = unsafe extern "C" fn(libc::pid_t) -> libc::pid_t;

    fn lookup_responsibility_fn() -> Option<ResponsibilityFn> {
        static FN_PTR: OnceLock<Option<ResponsibilityFn>> = OnceLock::new();
        *FN_PTR.get_or_init(|| {
            // SAFETY: `dlsym` with `RTLD_DEFAULT` and a NUL-terminated static symbol name is safe.
            let sym = unsafe {
                libc::dlsym(
                    libc::RTLD_DEFAULT,
                    c"responsibility_get_pid_responsible_for_pid".as_ptr(),
                )
            };
            if sym.is_null() {
                None
            } else {
                // SAFETY: `responsibility_get_pid_responsible_for_pid` has C signature `pid_t(pid_t)`.
                Some(unsafe { std::mem::transmute::<*mut c_void, ResponsibilityFn>(sym) })
            }
        })
    }

    pub fn parse_info_plist_bytes(bytes: &[u8], app_bundle_path: &Path) -> Option<BundleInfo> {
        let data = cf::Data::from_slice(bytes)?;
        let plist = cf::Plist::from_data(&data, Default::default()).ok()?;
        let dict = plist.try_as_dictionary()?;

        let bundle_id = dict
            .value(cf::str!(c"CFBundleIdentifier"))
            .and_then(cf::Plist::try_as_string)
            .map(ToString::to_string)
            .filter(|s| !s.trim().is_empty())?;

        let app_name = dict
            .value(cf::str!(c"CFBundleDisplayName"))
            .and_then(cf::Plist::try_as_string)
            .map(ToString::to_string)
            .filter(|s| !s.trim().is_empty())
            .or_else(|| {
                dict.value(cf::str!(c"CFBundleName"))
                    .and_then(cf::Plist::try_as_string)
                    .map(ToString::to_string)
                    .filter(|s| !s.trim().is_empty())
            })
            .unwrap_or_else(|| app_name_from_bundle_path(app_bundle_path));

        Some(BundleInfo {
            bundle_id,
            app_name,
        })
    }

    pub struct MacosProcessInspector {
        plist_cache: RefCell<HashMap<PathBuf, Option<BundleInfo>>>,
    }

    impl Default for MacosProcessInspector {
        fn default() -> Self {
            Self::new()
        }
    }

    impl MacosProcessInspector {
        pub fn new() -> Self {
            Self {
                plist_cache: RefCell::new(HashMap::new()),
            }
        }
    }

    impl ProcessInspector for MacosProcessInspector {
        fn pid_path(&self, pid: i32) -> Option<String> {
            if pid <= 0 {
                return None;
            }
            let mut buf = [0u8; libc::PROC_PIDPATHINFO_MAXSIZE as usize];
            // SAFETY: `buf` is valid writable storage of `PROC_PIDPATHINFO_MAXSIZE` bytes.
            let len = unsafe {
                libc::proc_pidpath(pid, buf.as_mut_ptr().cast::<c_void>(), buf.len() as u32)
            };
            if len <= 0 {
                return None;
            }
            let len = (len as usize).min(buf.len());
            String::from_utf8(buf[..len].to_vec()).ok()
        }

        fn read_app_bundle_info(&self, app_bundle_path: &Path) -> Option<BundleInfo> {
            if let Some(cached) = self.plist_cache.borrow().get(app_bundle_path) {
                return cached.clone();
            }
            let plist_path = app_bundle_path.join("Contents/Info.plist");
            let parsed = std::fs::read(&plist_path)
                .ok()
                .and_then(|bytes| parse_info_plist_bytes(&bytes, app_bundle_path));
            self.plist_cache
                .borrow_mut()
                .insert(app_bundle_path.to_path_buf(), parsed.clone());
            parsed
        }

        fn responsible_pid(&self, pid: i32) -> Option<i32> {
            if pid <= 0 {
                return None;
            }
            let func = lookup_responsibility_fn()?;
            // SAFETY: `func` was resolved dynamically via `dlsym` and accepts a `pid_t`.
            let resp = unsafe { func(pid) };
            (resp > 0).then_some(resp)
        }

        fn parent_pid(&self, pid: i32) -> Option<i32> {
            if pid <= 1 {
                return None;
            }
            let mut info = std::mem::MaybeUninit::<libc::proc_bsdinfo>::zeroed();
            let size = std::mem::size_of::<libc::proc_bsdinfo>() as libc::c_int;
            // SAFETY: `info` points to valid storage sized for `PROC_PIDTBSDINFO`.
            let ret = unsafe {
                libc::proc_pidinfo(
                    pid,
                    libc::PROC_PIDTBSDINFO,
                    0,
                    info.as_mut_ptr().cast::<c_void>(),
                    size,
                )
            };
            if ret != size {
                return None;
            }
            // SAFETY: `proc_pidinfo` returned `size`, confirming `proc_bsdinfo` is initialized.
            let info = unsafe { info.assume_init() };
            let ppid = info.pbi_ppid as i32;
            (ppid > 0).then_some(ppid)
        }
    }

    pub fn enumerate_audio_processes(
        inspector: &MacosProcessInspector,
    ) -> Result<Vec<AudioProcessSnapshot>> {
        let processes = System::processes()
            .map_err(|status| anyhow!("kAudioHardwarePropertyProcessObjectList failed: {status:?}"))?;
        let self_pid = std::process::id() as i32;
        let mut snapshots = Vec::with_capacity(processes.len());

        for proc_obj in processes {
            let Ok(pid) = proc_obj.pid() else {
                continue;
            };
            if pid <= 0 {
                continue;
            }
            let audio_object_id = proc_obj.0.0;
            let raw_bundle_id = proc_obj
                .bundle_id()
                .ok()
                .map(|s| s.to_string())
                .filter(|s| !s.trim().is_empty());
            let is_running = proc_obj.is_running().unwrap_or(false);
            let is_running_input = proc_obj.is_running_input().unwrap_or(false);
            let is_running_output = proc_obj.is_running_output().unwrap_or(false);
            let attributed =
                attribute_process(pid, audio_object_id, raw_bundle_id.as_deref(), inspector);

            snapshots.push(AudioProcessSnapshot {
                audio_object_id,
                pid,
                raw_bundle_id,
                attributed,
                is_running,
                is_running_input,
                is_running_output,
                is_self: pid == self_pid,
            });
        }

        snapshots.sort_by_key(|s| (s.pid, s.audio_object_id));
        Ok(snapshots)
    }

    struct HalWatcherSignal {
        process_list_changed: AtomicBool,
        process_running_changed: AtomicBool,
    }

    extern "C-unwind" fn process_list_prop_listener(
        _obj_id: Obj,
        _number_addresses: u32,
        _addresses: *const PropAddr,
        client_data: *mut HalWatcherSignal,
    ) -> os::Status {
        if !client_data.is_null() {
            // SAFETY: `client_data` remains valid until `MacosAudioProcessWatcher::drop` removes all listeners.
            unsafe {
                (*client_data)
                    .process_list_changed
                    .store(true, Ordering::Release);
            }
        }
        os::Status::NO_ERR
    }

    extern "C-unwind" fn process_running_prop_listener(
        _obj_id: Obj,
        _number_addresses: u32,
        _addresses: *const PropAddr,
        client_data: *mut HalWatcherSignal,
    ) -> os::Status {
        if !client_data.is_null() {
            // SAFETY: `client_data` remains valid until `MacosAudioProcessWatcher::drop` removes all listeners.
            unsafe {
                (*client_data)
                    .process_running_changed
                    .store(true, Ordering::Release);
            }
        }
        os::Status::NO_ERR
    }

    fn is_listener_removed_safely(res: os::Result) -> bool {
        match res {
            Ok(()) => true,
            Err(err) => err == hardware_err::BAD_OBJ || err == hardware_err::BAD_DEVICE,
        }
    }

    pub struct MacosAudioProcessWatcher {
        signal_ptr: *mut HalWatcherSignal,
        list_listener_registered: bool,
        tracked_objects: HashSet<u32>,
        list_dirty_pending: bool,
        debouncer: HalEventDebouncer,
        inspector: MacosProcessInspector,
        latest_snapshots: Vec<AudioProcessSnapshot>,
    }

    impl MacosAudioProcessWatcher {
        pub fn start(debounce: Duration) -> Result<Self> {
            let signal_ptr = Box::into_raw(Box::new(HalWatcherSignal {
                process_list_changed: AtomicBool::new(false),
                process_running_changed: AtomicBool::new(false),
            }));

            let list_addr = PropSelector::HW_PROCESS_OBJ_LIST.global_addr();
            let list_listener_registered = System::OBJ
                .add_prop_listener(&list_addr, process_list_prop_listener, signal_ptr)
                .is_ok();

            let mut watcher = Self {
                signal_ptr,
                list_listener_registered,
                tracked_objects: HashSet::new(),
                list_dirty_pending: false,
                debouncer: HalEventDebouncer::new(debounce),
                inspector: MacosProcessInspector::new(),
                latest_snapshots: Vec::new(),
            };

            watcher.sync_process_running_listeners();
            let initial = enumerate_audio_processes(&watcher.inspector)?;
            watcher.debouncer.accept_snapshot(&initial);
            watcher.latest_snapshots = initial;
            Ok(watcher)
        }

        pub fn latest_snapshots(&self) -> &[AudioProcessSnapshot] {
            &self.latest_snapshots
        }

        pub fn poll_changes(&mut self, now: Instant) -> Result<Option<&[AudioProcessSnapshot]>> {
            if !self.signal_ptr.is_null() {
                // SAFETY: `self.signal_ptr` stays valid for the lifetime of `self`.
                let signal = unsafe { &*self.signal_ptr };
                let list_fired = signal.process_list_changed.swap(false, Ordering::AcqRel);
                let running_fired = signal
                    .process_running_changed
                    .swap(false, Ordering::AcqRel);
                if list_fired {
                    self.list_dirty_pending = true;
                }
                if list_fired || running_fired {
                    self.debouncer.note_event(now);
                }
            }

            if !self.debouncer.should_refresh(now) {
                return Ok(None);
            }

            if self.list_dirty_pending {
                self.list_dirty_pending = false;
                self.sync_process_running_listeners();
            }

            let fresh = enumerate_audio_processes(&self.inspector)?;
            if self.debouncer.accept_snapshot(&fresh) {
                self.latest_snapshots = fresh;
                Ok(Some(&self.latest_snapshots))
            } else {
                Ok(None)
            }
        }

        fn sync_process_running_listeners(&mut self) {
            let Ok(processes) = System::processes() else {
                return;
            };
            let current_objs: HashSet<u32> = processes.into_iter().map(|p| p.0.0).collect();
            let running_addr = PropSelector::PROCESS_IS_RUNNING.global_addr();

            // Unregister listeners from departed process objects.
            let stale: Vec<u32> = self
                .tracked_objects
                .difference(&current_objs)
                .copied()
                .collect();
            for obj_id in stale {
                let _ = Obj(obj_id).remove_prop_listener(
                    &running_addr,
                    process_running_prop_listener,
                    self.signal_ptr,
                );
                self.tracked_objects.remove(&obj_id);
            }

            // Register macOS 26/27 compatible PROCESS_IS_RUNNING listener on new process objects.
            for obj_id in current_objs {
                if !self.tracked_objects.contains(&obj_id)
                    && Obj(obj_id)
                        .add_prop_listener(
                            &running_addr,
                            process_running_prop_listener,
                            self.signal_ptr,
                        )
                        .is_ok()
                {
                    self.tracked_objects.insert(obj_id);
                }
            }
        }
    }

    impl Drop for MacosAudioProcessWatcher {
        fn drop(&mut self) {
            if self.signal_ptr.is_null() {
                return;
            }
            let mut all_removed = true;
            if self.list_listener_registered {
                let list_addr = PropSelector::HW_PROCESS_OBJ_LIST.global_addr();
                let res = System::OBJ.remove_prop_listener(
                    &list_addr,
                    process_list_prop_listener,
                    self.signal_ptr,
                );
                all_removed &= is_listener_removed_safely(res);
                self.list_listener_registered = false;
            }

            let running_addr = PropSelector::PROCESS_IS_RUNNING.global_addr();
            for obj_id in self.tracked_objects.drain() {
                let res = Obj(obj_id).remove_prop_listener(
                    &running_addr,
                    process_running_prop_listener,
                    self.signal_ptr,
                );
                all_removed &= is_listener_removed_safely(res);
            }

            if all_removed {
                // SAFETY: Every CoreAudio listener referencing `self.signal_ptr` has been removed.
                unsafe { drop(Box::from_raw(self.signal_ptr)) };
                self.signal_ptr = std::ptr::null_mut();
            }
        }
    }
}

#[cfg(target_os = "macos")]
pub use macos_impl::{
    MacosAudioProcessWatcher, MacosProcessInspector, enumerate_audio_processes,
};

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::HashMap;

    #[derive(Default)]
    struct MockInspector {
        paths: HashMap<i32, String>,
        bundles: HashMap<PathBuf, BundleInfo>,
        responsible: HashMap<i32, i32>,
        parents: HashMap<i32, i32>,
    }

    impl ProcessInspector for MockInspector {
        fn pid_path(&self, pid: i32) -> Option<String> {
            self.paths.get(&pid).cloned()
        }

        fn read_app_bundle_info(&self, app_bundle_path: &Path) -> Option<BundleInfo> {
            self.bundles.get(app_bundle_path).cloned()
        }

        fn responsible_pid(&self, pid: i32) -> Option<i32> {
            self.responsible.get(&pid).copied()
        }

        fn parent_pid(&self, pid: i32) -> Option<i32> {
            self.parents.get(&pid).copied()
        }
    }

    #[test]
    fn layer1_outermost_app_unifies_dingtalk_and_electron_helpers() {
        let mut mock = MockInspector::default();
        mock.paths.insert(
            501,
            "/Applications/DingTalk.app/Contents/Frameworks/DingTalk-Helper.app/Contents/MacOS/DingTalk-Helper".to_owned(),
        );
        mock.bundles.insert(
            PathBuf::from("/Applications/DingTalk.app"),
            BundleInfo {
                bundle_id: "com.alibaba.DingTalkMac".to_owned(),
                app_name: "DingTalk".to_owned(),
            },
        );

        let attr = attribute_process(501, 77, Some("com.alibaba.DingTalk-Helper"), &mock);
        assert_eq!(attr.bundle_id, "com.alibaba.DingTalkMac");
        assert_eq!(attr.app_name, "DingTalk");
        assert_eq!(attr.attribution_source, AttributionSource::OutermostAppBundle);
        assert_eq!(attr.audio_object_id, 77);
    }

    #[test]
    fn layer2_xpc_responsibility_recovers_safari_webkit_and_excludes_terminals() {
        let mut mock = MockInspector::default();
        // Safari WKWebView GPU XPC service spawned by launchd (PPID=1)
        mock.paths.insert(
            601,
            "/System/Volumes/Preboot/Cryptexes/App/System/Library/Frameworks/WebKit.framework/Versions/A/XPCServices/com.apple.WebKit.GPU.xpc/Contents/MacOS/com.apple.WebKit.GPU".to_owned(),
        );
        mock.parents.insert(601, 1);
        mock.responsible.insert(601, 600);
        mock.paths.insert(
            600,
            "/System/Volumes/Preboot/Cryptexes/App/System/Applications/Safari.app/Contents/MacOS/Safari".to_owned(),
        );
        mock.bundles.insert(
            PathBuf::from("/System/Volumes/Preboot/Cryptexes/App/System/Applications/Safari.app"),
            BundleInfo {
                bundle_id: "com.apple.Safari".to_owned(),
                app_name: "Safari".to_owned(),
            },
        );

        let safari = attribute_process(601, 88, Some("com.apple.WebKit.GPU"), &mock);
        assert_eq!(safari.bundle_id, "com.apple.Safari");
        assert_eq!(safari.attribution_source, AttributionSource::ResponsibilityXpc);

        // afplay launched inside Terminal/iTerm2/Warp must NOT be misattributed to the terminal app.
        mock.paths.insert(701, "/usr/bin/afplay".to_owned());
        mock.responsible.insert(701, 700);
        mock.parents.insert(701, 700);
        mock.paths.insert(
            700,
            "/Applications/iTerm.app/Contents/MacOS/iTerm2".to_owned(),
        );
        mock.bundles.insert(
            PathBuf::from("/Applications/iTerm.app"),
            BundleInfo {
                bundle_id: "com.googlecode.iterm2".to_owned(),
                app_name: "iTerm2".to_owned(),
            },
        );

        let afplay = attribute_process(701, 89, None, &mock);
        assert_eq!(afplay.bundle_id, "afplay");
        assert_eq!(afplay.app_name, "afplay");
        assert_eq!(afplay.attribution_source, AttributionSource::ProcessNameFallback);
    }

    #[test]
    fn layer3_parent_chain_walks_up_and_guards_cycles_depth_and_pid_one() {
        let mut mock = MockInspector::default();
        mock.paths.insert(803, "/usr/local/bin/audio-worker".to_owned());
        mock.parents.insert(803, 802);
        mock.parents.insert(802, 801);
        mock.paths.insert(
            801,
            "/Applications/Zoom.us.app/Contents/MacOS/zoom.us".to_owned(),
        );
        mock.bundles.insert(
            PathBuf::from("/Applications/Zoom.us.app"),
            BundleInfo {
                bundle_id: "us.zoom.xos".to_owned(),
                app_name: "zoom.us".to_owned(),
            },
        );

        let resolved = attribute_process(803, 90, None, &mock);
        assert_eq!(resolved.bundle_id, "us.zoom.xos");
        assert_eq!(resolved.attribution_source, AttributionSource::ParentProcessChain);

        // Cycle in parent PIDs must terminate cleanly without infinite loop.
        mock.paths.insert(901, "/tmp/cyclic-worker".to_owned());
        mock.parents.insert(901, 902);
        mock.parents.insert(902, 901);
        let cyclic = attribute_process(901, 91, Some("com.example.worker"), &mock);
        assert_eq!(cyclic.bundle_id, "com.example.worker");
        assert_eq!(cyclic.attribution_source, AttributionSource::CoreAudioBundleId);

        // Chain deeper than MAX_PARENT_HOPS stops at 12 hops.
        mock.paths.insert(1000, "/tmp/deep-child".to_owned());
        for p in 1000..1015 {
            mock.parents.insert(p, p + 1);
        }
        mock.paths.insert(
            1015,
            "/Applications/TooFar.app/Contents/MacOS/TooFar".to_owned(),
        );
        mock.bundles.insert(
            PathBuf::from("/Applications/TooFar.app"),
            BundleInfo {
                bundle_id: "com.example.toofar".to_owned(),
                app_name: "TooFar".to_owned(),
            },
        );
        let too_deep = attribute_process(1000, 92, None, &mock);
        assert_eq!(too_deep.bundle_id, "deep-child");
        assert_eq!(too_deep.attribution_source, AttributionSource::ProcessNameFallback);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn info_plist_parser_reads_xml_bundle_identifier_and_name() {
        let xml = br#"<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>CFBundleIdentifier</key>
    <string>com.alibaba.DingTalkMac</string>
    <key>CFBundleDisplayName</key>
    <string>DingTalk</string>
</dict>
</plist>"#;
        let info = macos_impl::parse_info_plist_bytes(xml, Path::new("/Applications/DingTalk.app"))
            .expect("XML plist should parse");
        assert_eq!(info.bundle_id, "com.alibaba.DingTalkMac");
        assert_eq!(info.app_name, "DingTalk");
    }
}
