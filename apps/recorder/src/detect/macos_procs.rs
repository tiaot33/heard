use crate::detect::rules::strip_helper_suffixes;
use crate::detect::{AttributedApp, AttributionSource, AudioProcessSnapshot, HalEventDebouncer};
use std::collections::HashSet;
use std::ffi::OsStr;
use std::path::{Component, Path, PathBuf};
use std::time::{Duration, Instant};

const MAX_PARENT_HOPS: usize = 12;
const FALLBACK_LIST_POLL_INTERVAL: Duration = Duration::from_millis(500);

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

fn is_app_bundle_component(name: &OsStr) -> bool {
    let bytes = name.as_encoded_bytes();
    bytes.len() > 4 && bytes[bytes.len() - 4..].eq_ignore_ascii_case(b".app")
}

pub fn app_bundle_candidates(exe_path: &str) -> Vec<PathBuf> {
    let path = Path::new(exe_path);
    let mut accumulated = PathBuf::new();
    let mut candidates = Vec::new();
    for component in path.components() {
        accumulated.push(component.as_os_str());
        if let Component::Normal(name) = component
            && is_app_bundle_component(name)
        {
            candidates.push(accumulated.clone());
        }
    }
    candidates
}

pub fn find_outermost_app_bundle(
    exe_path: &str,
    inspector: &dyn ProcessInspector,
) -> Option<(PathBuf, BundleInfo)> {
    for app_path in app_bundle_candidates(exe_path) {
        if let Some(mut info) = inspector.read_app_bundle_info(&app_path)
            && !info.bundle_id.trim().is_empty()
        {
            if info.app_name.trim().is_empty() {
                info.app_name = app_name_from_bundle_path(&app_path);
            }
            return Some((app_path, info));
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
    find_outermost_app_bundle(&exe_path, inspector).map(|(_, info)| info)
}

fn normalize_helper_bundle_id(raw_bundle_id: &str) -> &str {
    let trimmed = raw_bundle_id.trim();
    if trimmed.eq_ignore_ascii_case("com.alibaba.DingTalk-Helper") {
        return "com.alibaba.DingTalkMac";
    }
    strip_helper_suffixes(trimmed)
}

struct RunningListenerTracker {
    tracked_objects: HashSet<u32>,
}

impl RunningListenerTracker {
    fn new() -> Self {
        Self {
            tracked_objects: HashSet::new(),
        }
    }

    fn sync<FAdd, FRem>(
        &mut self,
        current_objs: &HashSet<u32>,
        mut add_listener: FAdd,
        mut remove_listener: FRem,
    ) -> bool
    where
        FAdd: FnMut(u32) -> bool,
        FRem: FnMut(u32) -> bool,
    {
        let stale: Vec<u32> = self
            .tracked_objects
            .difference(current_objs)
            .copied()
            .collect();
        let mut all_stale_removed = true;
        for obj_id in stale {
            if remove_listener(obj_id) {
                self.tracked_objects.remove(&obj_id);
            } else {
                all_stale_removed = false;
            }
        }

        for &obj_id in current_objs {
            if !self.tracked_objects.contains(&obj_id) && add_listener(obj_id) {
                self.tracked_objects.insert(obj_id);
            }
        }
        all_stale_removed
    }

    fn teardown<FRem>(&mut self, mut remove_listener: FRem) -> bool
    where
        FRem: FnMut(u32) -> bool,
    {
        let mut all_removed = true;
        for obj_id in self.tracked_objects.drain() {
            all_removed &= remove_listener(obj_id);
        }
        all_removed
    }
}

struct WatcherPollState {
    debouncer: HalEventDebouncer,
    list_dirty_pending: bool,
    fallback_poll_interval: Option<Duration>,
    next_fallback_poll: Option<Instant>,
}

impl WatcherPollState {
    fn new(debounce: Duration, fallback_poll_interval: Option<Duration>, now: Instant) -> Self {
        Self {
            debouncer: HalEventDebouncer::new(debounce),
            list_dirty_pending: false,
            fallback_poll_interval,
            next_fallback_poll: fallback_poll_interval.map(|interval| now + interval),
        }
    }

    fn note_signals(&mut self, list_fired: bool, running_fired: bool, now: Instant) {
        if list_fired {
            self.list_dirty_pending = true;
        }
        if list_fired || running_fired {
            self.debouncer.note_event(now);
        }
    }

    fn has_pending_change(&self) -> bool {
        self.debouncer.has_pending_change()
    }

    fn prime_initial(&mut self, initial: &[AudioProcessSnapshot]) {
        self.debouncer.accept_snapshot(initial);
    }

    fn refresh_now<E>(
        &mut self,
        now: Instant,
        mut sync_listeners: impl FnMut() -> bool,
        mut enumerate: impl FnMut() -> std::result::Result<Vec<AudioProcessSnapshot>, E>,
    ) -> std::result::Result<(Vec<AudioProcessSnapshot>, bool), E> {
        let sync_ok = sync_listeners();
        self.list_dirty_pending = !sync_ok;
        match enumerate() {
            Ok(fresh) => {
                self.debouncer.clear_pending();
                if let Some(interval) = self.fallback_poll_interval {
                    self.next_fallback_poll = Some(now + interval);
                }
                let changed = self.debouncer.accept_snapshot(&fresh);
                Ok((fresh, changed))
            }
            Err(err) => {
                self.debouncer.defer_retry(now);
                Err(err)
            }
        }
    }

    fn poll<E>(
        &mut self,
        now: Instant,
        mut sync_listeners: impl FnMut() -> bool,
        mut enumerate: impl FnMut() -> std::result::Result<Vec<AudioProcessSnapshot>, E>,
    ) -> std::result::Result<Option<(Vec<AudioProcessSnapshot>, bool)>, E> {
        let fallback_due = self
            .next_fallback_poll
            .is_some_and(|next_at| now >= next_at);
        let debounced_due = self.debouncer.should_refresh(now);
        if !debounced_due && !fallback_due {
            return Ok(None);
        }
        if fallback_due {
            self.next_fallback_poll = self.fallback_poll_interval.map(|interval| now + interval);
            self.list_dirty_pending = true;
        }
        if self.list_dirty_pending && sync_listeners() {
            self.list_dirty_pending = false;
        }

        match enumerate() {
            Ok(fresh) => {
                if fallback_due {
                    self.debouncer.clear_pending();
                }
                let changed = self.debouncer.accept_snapshot(&fresh);
                Ok(Some((fresh, changed)))
            }
            Err(err) => {
                self.debouncer.defer_retry(now);
                Err(err)
            }
        }
    }
}

pub fn attribute_process(
    pid: i32,
    audio_object_id: u32,
    raw_bundle_id: Option<&str>,
    inspector: &dyn ProcessInspector,
) -> AttributedApp {
    let exe_path = inspector.pid_path(pid);

    // Layer 1: Outermost valid .app bundle along proc_pidpath(pid).
    if let Some(ref path) = exe_path
        && let Some((_app_path, info)) = find_outermost_app_bundle(path, inspector)
    {
        return AttributedApp {
            bundle_id: info.bundle_id,
            app_name: info.app_name,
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
    use crate::detect::AudioProcessSnapshot;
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
            let parsed = [
                app_bundle_path.join("Contents/Info.plist"),
                app_bundle_path.join("Info.plist"),
            ]
            .into_iter()
            .find_map(|plist_path| {
                std::fs::read(&plist_path)
                    .ok()
                    .and_then(|bytes| parse_info_plist_bytes(&bytes, app_bundle_path))
            });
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
        listener_tracker: RunningListenerTracker,
        poll_state: WatcherPollState,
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
            let list_listener_registered = match System::OBJ.add_prop_listener(
                &list_addr,
                process_list_prop_listener,
                signal_ptr,
            ) {
                Ok(()) => true,
                Err(status) => {
                    eprintln!(
                        "detect: warning: failed to register CoreAudio process list listener ({status:?}); enabling {}ms fallback polling",
                        FALLBACK_LIST_POLL_INTERVAL.as_millis()
                    );
                    false
                }
            };

            let fallback_interval = (!list_listener_registered).then_some(FALLBACK_LIST_POLL_INTERVAL);
            let now = Instant::now();
            let mut watcher = Self {
                signal_ptr,
                list_listener_registered,
                listener_tracker: RunningListenerTracker::new(),
                poll_state: WatcherPollState::new(debounce, fallback_interval, now),
                inspector: MacosProcessInspector::new(),
                latest_snapshots: Vec::new(),
            };

            if !sync_process_running_listeners(watcher.signal_ptr, &mut watcher.listener_tracker) {
                watcher.poll_state.list_dirty_pending = true;
            }
            let initial = enumerate_audio_processes(&watcher.inspector)?;
            watcher.poll_state.prime_initial(&initial);
            watcher.latest_snapshots = initial;
            Ok(watcher)
        }

        pub fn latest_snapshots(&self) -> &[AudioProcessSnapshot] {
            &self.latest_snapshots
        }

        pub fn has_pending_change(&self) -> bool {
            if self.poll_state.has_pending_change() {
                return true;
            }
            if !self.signal_ptr.is_null() {
                // SAFETY: `self.signal_ptr` stays valid for the lifetime of `self`.
                let signal = unsafe { &*self.signal_ptr };
                if signal.process_list_changed.load(Ordering::Acquire)
                    || signal.process_running_changed.load(Ordering::Acquire)
                {
                    return true;
                }
            }
            false
        }

        pub fn refresh_now(&mut self, now: Instant) -> Result<bool> {
            self.drain_signal_flags(now);
            let signal_ptr = self.signal_ptr;
            let tracker = &mut self.listener_tracker;
            let inspector = &self.inspector;
            let (fresh, changed) = self.poll_state.refresh_now(
                now,
                || sync_process_running_listeners(signal_ptr, tracker),
                || enumerate_audio_processes(inspector),
            )?;
            self.latest_snapshots = fresh;
            Ok(changed)
        }

        pub fn poll_changes(&mut self, now: Instant) -> Result<Option<&[AudioProcessSnapshot]>> {
            self.drain_signal_flags(now);
            let signal_ptr = self.signal_ptr;
            let tracker = &mut self.listener_tracker;
            let inspector = &self.inspector;
            let result = self.poll_state.poll(
                now,
                || sync_process_running_listeners(signal_ptr, tracker),
                || enumerate_audio_processes(inspector),
            )?;
            if let Some((fresh, changed)) = result {
                self.latest_snapshots = fresh;
                if changed {
                    return Ok(Some(&self.latest_snapshots));
                }
            }
            Ok(None)
        }

        fn drain_signal_flags(&mut self, now: Instant) {
            if !self.signal_ptr.is_null() {
                // SAFETY: `self.signal_ptr` stays valid for the lifetime of `self`.
                let signal = unsafe { &*self.signal_ptr };
                let list_fired = signal.process_list_changed.swap(false, Ordering::AcqRel);
                let running_fired = signal
                    .process_running_changed
                    .swap(false, Ordering::AcqRel);
                self.poll_state.note_signals(list_fired, running_fired, now);
            }
        }
    }

    fn sync_process_running_listeners(
        signal_ptr: *mut HalWatcherSignal,
        tracker: &mut RunningListenerTracker,
    ) -> bool {
        let Ok(processes) = System::processes() else {
            return false;
        };
        let current_objs: HashSet<u32> = processes.into_iter().map(|p| p.0.0).collect();
        let running_addr = PropSelector::PROCESS_IS_RUNNING.global_addr();
        tracker.sync(
            &current_objs,
            |obj_id| {
                Obj(obj_id)
                    .add_prop_listener(&running_addr, process_running_prop_listener, signal_ptr)
                    .is_ok()
            },
            |obj_id| {
                let res = Obj(obj_id).remove_prop_listener(
                    &running_addr,
                    process_running_prop_listener,
                    signal_ptr,
                );
                is_listener_removed_safely(res)
            },
        )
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
            let signal_ptr = self.signal_ptr;
            all_removed &= self.listener_tracker.teardown(|obj_id| {
                let res = Obj(obj_id).remove_prop_listener(
                    &running_addr,
                    process_running_prop_listener,
                    signal_ptr,
                );
                is_listener_removed_safely(res)
            });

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

    #[cfg(target_os = "macos")]
    #[test]
    fn real_inspector_skips_fake_app_dir_and_reads_chinese_and_flat_info_plist() {
        let base = std::env::temp_dir().join(format!(
            "heard-recorder-plist-test-{}",
            std::process::id()
        ));
        let _ = std::fs::remove_dir_all(&base);
        let fake_outer = base.join("工具").join("Outer.app");
        let real_app = fake_outer.join("飞书.app");
        let exe_dir = real_app.join("Contents/MacOS");
        std::fs::create_dir_all(&exe_dir).unwrap();
        let xml = br#"<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
    <key>CFBundleIdentifier</key><string>com.electron.lark</string>
    <key>CFBundleDisplayName</key><string>Feishu</string>
</dict></plist>"#;
        // Place Info.plist directly in app root to also exercise flat Info.plist fallback.
        std::fs::write(real_app.join("Info.plist"), xml).unwrap();

        let exe_path = exe_dir.join("Feishu");
        let inspector = MacosProcessInspector::new();
        let (found_path, info) =
            find_outermost_app_bundle(exe_path.to_str().unwrap(), &inspector)
                .expect("should skip fake Outer.app and find inner 飞书.app");
        assert_eq!(found_path, real_app);
        assert_eq!(info.bundle_id, "com.electron.lark");
        assert_eq!(info.app_name, "Feishu");

        let _ = std::fs::remove_dir_all(&base);
    }

    #[test]
    fn chinese_and_non_ascii_parent_directories_never_panic_and_resolve_app_bundle() {
        let mut mock = MockInspector::default();
        mock.paths.insert(
            2001,
            "/Users/张三/工具/飞书.app/Contents/MacOS/Feishu".to_owned(),
        );
        mock.bundles.insert(
            PathBuf::from("/Users/张三/工具/飞书.app"),
            BundleInfo {
                bundle_id: "com.electron.lark".to_owned(),
                app_name: "Feishu".to_owned(),
            },
        );

        let feishu = attribute_process(2001, 101, None, &mock);
        assert_eq!(feishu.bundle_id, "com.electron.lark");
        assert_eq!(feishu.app_name, "Feishu");
        assert_eq!(
            feishu.attribution_source,
            AttributionSource::OutermostAppBundle
        );

        mock.paths
            .insert(2002, "/tmp/会议测试/音频助手".to_owned());
        assert!(find_outermost_app_bundle("/tmp/会议测试/音频助手", &mock).is_none());
        let helper = attribute_process(2002, 102, None, &mock);
        assert_eq!(helper.bundle_id, "音频助手");
        assert_eq!(
            helper.attribution_source,
            AttributionSource::ProcessNameFallback
        );

        assert!(app_bundle_candidates("/.app/bin").is_empty());
    }

    #[test]
    fn app_named_parent_without_info_plist_skips_to_real_bundle_and_helper_fallback_normalizes() {
        let mut mock = MockInspector::default();
        // /Volumes/Lark.app has NO Info.plist; real app bundle is /Volumes/Lark.app/Lark.app.
        mock.paths.insert(
            3001,
            "/Volumes/Lark.app/Lark.app/Contents/Frameworks/Lark Helper.app/Contents/MacOS/Lark Helper"
                .to_owned(),
        );
        mock.bundles.insert(
            PathBuf::from("/Volumes/Lark.app/Lark.app"),
            BundleInfo {
                bundle_id: "com.electron.lark".to_owned(),
                app_name: "Lark".to_owned(),
            },
        );
        mock.bundles.insert(
            PathBuf::from("/Volumes/Lark.app/Lark.app/Contents/Frameworks/Lark Helper.app"),
            BundleInfo {
                bundle_id: "com.electron.lark.helper".to_owned(),
                app_name: "Lark Helper".to_owned(),
            },
        );

        let attr = attribute_process(3001, 201, Some("com.electron.lark.helper"), &mock);
        assert_eq!(attr.bundle_id, "com.electron.lark");
        assert_eq!(attr.app_name, "Lark");
        assert_eq!(
            attr.attribution_source,
            AttributionSource::OutermostAppBundle
        );

        // Layer 3b fallback when proc_pidpath fails must normalize .helper / .renderer suffixes.
        let lark_helper = attribute_process(3002, 202, Some("com.electron.lark.helper"), &mock);
        assert_eq!(lark_helper.bundle_id, "com.electron.lark");
        assert_eq!(
            lark_helper.attribution_source,
            AttributionSource::CoreAudioBundleId
        );

        let slack_renderer =
            attribute_process(3003, 203, Some("com.tinyspeck.slackmacgap.Helper.Renderer"), &mock);
        assert_eq!(slack_renderer.bundle_id, "com.tinyspeck.slackmacgap");

        let netease_helper =
            attribute_process(3004, 204, Some("com.netease.163music.helper"), &mock);
        assert_eq!(netease_helper.bundle_id, "com.netease.163music");
    }

    #[test]
    fn listener_tracker_retains_failed_removal_until_confirmed_removed() {
        let mut tracker = RunningListenerTracker::new();
        let initial: HashSet<u32> = [21, 22].into_iter().collect();
        assert!(tracker.sync(&initial, |_| true, |_| true));

        // Object 21 departs, but CoreAudio fails to unregister its listener.
        let after_depart: HashSet<u32> = [22].into_iter().collect();
        let mut remove_attempts = Vec::new();
        let sync_ok = tracker.sync(
            &after_depart,
            |_| true,
            |id| {
                remove_attempts.push(id);
                false
            },
        );
        assert!(!sync_ok);
        assert_eq!(remove_attempts, vec![21]);

        // Teardown must still attempt removal of 21 and refuse freeing signal_ptr if still unconfirmed.
        let mut teardown_attempts = Vec::new();
        let all_removed = tracker.teardown(|id| {
            teardown_attempts.push(id);
            id != 21
        });
        assert!(!all_removed);
        assert!(teardown_attempts.contains(&21));
        assert!(teardown_attempts.contains(&22));

        // When retry succeeds on subsequent sync, teardown confirms clean removal.
        let mut tracker2 = RunningListenerTracker::new();
        assert!(tracker2.sync(&initial, |_| true, |_| true));
        assert!(!tracker2.sync(&after_depart, |_| true, |_| false));
        assert!(tracker2.sync(&after_depart, |_| true, |_| true));
        assert!(tracker2.teardown(|_| true));
    }

    #[test]
    fn watcher_poll_state_preserves_dirty_flag_on_transient_error_and_retries() {
        let t0 = Instant::now();
        let mut poll = WatcherPollState::new(Duration::from_millis(150), None, t0);
        let active_zoom = vec![AudioProcessSnapshot {
            audio_object_id: 10,
            pid: 500,
            raw_bundle_id: Some("us.zoom.xos".to_owned()),
            attributed: AttributedApp {
                bundle_id: "us.zoom.xos".to_owned(),
                app_name: "zoom.us".to_owned(),
                pid: 500,
                audio_object_id: 10,
                attribution_source: AttributionSource::OutermostAppBundle,
            },
            is_running: true,
            is_running_input: true,
            is_running_output: true,
            is_self: false,
        }];
        let stopped_zoom = vec![AudioProcessSnapshot {
            is_running: false,
            is_running_input: false,
            is_running_output: false,
            ..active_zoom[0].clone()
        }];
        poll.prime_initial(&active_zoom);

        // Zoom stops and notifies HAL listener.
        poll.note_signals(false, true, t0);
        assert!(poll.has_pending_change());
        assert!(poll
            .poll(t0 + Duration::from_millis(100), || true, || Ok::<_, &str>(stopped_zoom.clone()))
            .unwrap()
            .is_none());

        // First read after debounce fails transiently -> dirty flag MUST stay armed.
        let err = poll.poll(
            t0 + Duration::from_millis(150),
            || true,
            || Err::<Vec<AudioProcessSnapshot>, _>("transient HAL error"),
        );
        assert!(err.is_err());
        assert!(poll.has_pending_change());

        // Next debounce window retries and succeeds with stopped Zoom snapshot.
        let retried = poll
            .poll(
                t0 + Duration::from_millis(300),
                || true,
                || Ok::<_, &str>(stopped_zoom.clone()),
            )
            .unwrap();
        let (snaps, changed) = retried.expect("retry should refresh");
        assert!(changed);
        assert!(!snaps[0].is_running);
        assert!(!poll.has_pending_change());
    }

    #[test]
    fn watcher_poll_state_uses_fallback_periodic_poll_when_list_listener_unavailable() {
        let t0 = Instant::now();
        let mut poll = WatcherPollState::new(
            Duration::from_millis(150),
            Some(FALLBACK_LIST_POLL_INTERVAL),
            t0,
        );
        poll.prime_initial(&[]);

        let spotify = vec![AudioProcessSnapshot {
            audio_object_id: 21,
            pid: 600,
            raw_bundle_id: Some("com.spotify.client".to_owned()),
            attributed: AttributedApp {
                bundle_id: "com.spotify.client".to_owned(),
                app_name: "Spotify".to_owned(),
                pid: 600,
                audio_object_id: 21,
                attribution_source: AttributionSource::OutermostAppBundle,
            },
            is_running: true,
            is_running_input: false,
            is_running_output: true,
            is_self: false,
        }];

        // Before 500 ms fallback interval, no poll runs.
        assert!(poll
            .poll(t0 + Duration::from_millis(400), || true, || Ok::<_, &str>(spotify.clone()))
            .unwrap()
            .is_none());

        // At 500 ms, fallback poll syncs listeners and detects newly launched Spotify.
        let mut synced = false;
        let res = poll
            .poll(
                t0 + FALLBACK_LIST_POLL_INTERVAL,
                || {
                    synced = true;
                    true
                },
                || Ok::<_, &str>(spotify.clone()),
            )
            .unwrap();
        assert!(synced);
        let (snaps, changed) = res.expect("fallback poll should discover new process");
        assert!(changed);
        assert_eq!(snaps[0].audio_object_id, 21);
    }
}
