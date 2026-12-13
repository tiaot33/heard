use crate::capture::windows_fallback::{extract_process_basename, requires_device_loopback};
use crate::detect::rules::{
    ActiveMeetingTarget, DetectorConfig, ProcessAudioEndpoints, WindowsProcNode,
    resolve_meeting_audio_endpoints, resolve_windows_parent_attribution,
};
use crate::detect::{AttributedApp, AudioProcessSnapshot, HalEventDebouncer};
use anyhow::{Context, Result};
use std::cell::RefCell;
use std::collections::{BTreeMap, HashMap};
use std::mem::size_of;
use std::time::{Duration, Instant};
use windows::Win32::Devices::FunctionDiscovery::PKEY_Device_FriendlyName;
use windows::Win32::Foundation::{
    CloseHandle, ERROR_INSUFFICIENT_BUFFER, ERROR_SUCCESS, FILETIME, HANDLE, INVALID_HANDLE_VALUE,
    RPC_E_CHANGED_MODE, S_OK,
};
use windows::Win32::Media::Audio::Endpoints::IAudioMeterInformation;
use windows::Win32::Media::Audio::{
    AudioSessionStateActive, DEVICE_STATE_ACTIVE, EDataFlow, IAudioClient, IAudioSessionControl2,
    IAudioSessionManager2, IMMDevice, IMMDeviceEnumerator, MMDeviceEnumerator, eCapture,
    eCommunications, eRender,
};
use windows::Win32::Storage::Packaging::Appx::GetPackageFamilyName;
use windows::Win32::System::Com::StructuredStorage::PropVariantToStringAlloc;
use windows::Win32::System::Com::{
    CLSCTX_ALL, COINIT_MULTITHREADED, CoCreateInstance, CoInitializeEx, CoTaskMemFree,
    CoUninitialize, STGM_READ,
};
use windows::Win32::System::Diagnostics::ToolHelp::{
    CreateToolhelp32Snapshot, PROCESSENTRY32W, Process32FirstW, Process32NextW, TH32CS_SNAPPROCESS,
};
use windows::Win32::System::Threading::{
    GetProcessTimes, OpenProcess, PROCESS_NAME_FORMAT, PROCESS_QUERY_LIMITED_INFORMATION,
    QueryFullProcessImageNameW,
};
use windows_core::{Interface, PWSTR};

const HFP_SAMPLE_RATE_THRESHOLD_HZ: u32 = 24_000;
const WATCHER_POLL_INTERVAL: Duration = Duration::from_millis(250);

struct OwnedHandle(HANDLE);

impl OwnedHandle {
    fn new(handle: HANDLE) -> Option<Self> {
        if handle.is_invalid() || handle == INVALID_HANDLE_VALUE {
            None
        } else {
            Some(Self(handle))
        }
    }

    fn raw(&self) -> HANDLE {
        self.0
    }
}

impl Drop for OwnedHandle {
    fn drop(&mut self) {
        // SAFETY: `self.0` is a valid non-null Win32 handle owned exclusively by this guard.
        let _ = unsafe { CloseHandle(self.0) };
    }
}

struct ComThreadGuard {
    should_uninitialize: bool,
}

impl Drop for ComThreadGuard {
    fn drop(&mut self) {
        if self.should_uninitialize {
            // SAFETY: Balances the single `S_OK`/`S_FALSE` `CoInitializeEx` call made on this thread.
            unsafe { CoUninitialize() };
        }
    }
}

thread_local! {
    static COM_THREAD_GUARD: RefCell<Option<ComThreadGuard>> = const { RefCell::new(None) };
}

/// Initializes COM MTA once per thread and balances it with `CoUninitialize` on thread exit.
pub fn ensure_com_initialized() -> Result<()> {
    COM_THREAD_GUARD.with(|slot| {
        if slot.borrow().is_some() {
            return Ok(());
        }
        // SAFETY: `CoInitializeEx(None, COINIT_MULTITHREADED)` is valid on any thread.
        // We only call `CoUninitialize` in `Drop` if `hr.is_ok()` (`S_OK` or `S_FALSE`),
        // never on `RPC_E_CHANGED_MODE`.
        let hr = unsafe { CoInitializeEx(None, COINIT_MULTITHREADED) };
        if hr.is_ok() {
            *slot.borrow_mut() = Some(ComThreadGuard {
                should_uninitialize: true,
            });
            Ok(())
        } else if hr == RPC_E_CHANGED_MODE {
            *slot.borrow_mut() = Some(ComThreadGuard {
                should_uninitialize: false,
            });
            Ok(())
        } else {
            Err(windows_core::Error::from(hr))
                .context("CoInitializeEx(COINIT_MULTITHREADED) failed")
        }
    })
}

#[derive(Debug, Clone, Default)]
pub struct WindowsAudioSessionSummary {
    pub snapshots: Vec<AudioProcessSnapshot>,
    pub process_endpoints: BTreeMap<u32, ProcessAudioEndpoints>,
    pub active_meeting_render_session: bool,
    pub communications_app_active: bool,
    pub active_meeting_render_device_id: Option<String>,
    pub active_meeting_capture_device_id: Option<String>,
    pub render_endpoint_peak: f32,
    pub bluetooth_hfp_active: bool,
}

impl WindowsAudioSessionSummary {
    /// Returns a summary whose active meeting render/capture device IDs and communications flags
    /// are resolved dynamically using `detector_config` (honoring custom whitelist entries,
    /// disabled built-in meeting rules, and exclusion blacklist precedence).
    pub fn resolved_for_detector(
        &self,
        detector_config: &DetectorConfig,
        preferred_target: Option<&ActiveMeetingTarget>,
    ) -> Self {
        let resolved = resolve_meeting_audio_endpoints(
            &self.snapshots,
            &self.process_endpoints,
            detector_config,
            preferred_target,
            requires_device_loopback,
        );
        Self {
            snapshots: self.snapshots.clone(),
            process_endpoints: self.process_endpoints.clone(),
            active_meeting_render_session: resolved.active_meeting_render_session,
            communications_app_active: resolved.communications_app_active,
            active_meeting_render_device_id: resolved.active_meeting_render_device_id,
            active_meeting_capture_device_id: resolved.active_meeting_capture_device_id,
            render_endpoint_peak: self.render_endpoint_peak,
            bluetooth_hfp_active: self.bluetooth_hfp_active,
        }
    }
}

#[derive(Default)]
struct RawPidSessionActivity {
    is_running_output: bool,
    is_running_input: bool,
    active_render_device_id: Option<String>,
    active_capture_device_id: Option<String>,
}

fn snapshot_process_table() -> HashMap<u32, WindowsProcNode> {
    let mut table = HashMap::new();
    // SAFETY: `CreateToolhelp32Snapshot(TH32CS_SNAPPROCESS, 0)` takes no pointers and returns
    // a new snapshot handle owned by us.
    let Ok(raw_handle) = (unsafe { CreateToolhelp32Snapshot(TH32CS_SNAPPROCESS, 0) }) else {
        return table;
    };
    let Some(snap) = OwnedHandle::new(raw_handle) else {
        return table;
    };

    let mut entry = PROCESSENTRY32W {
        dwSize: size_of::<PROCESSENTRY32W>() as u32,
        ..Default::default()
    };

    // SAFETY: `snap.raw()` is a valid ToolHelp snapshot handle and `entry.dwSize` is initialized.
    if unsafe { Process32FirstW(snap.raw(), &mut entry) }.is_err() {
        return table;
    }

    loop {
        let exe_len = entry
            .szExeFile
            .iter()
            .position(|&c| c == 0)
            .unwrap_or(entry.szExeFile.len());
        let exe_name = String::from_utf16_lossy(&entry.szExeFile[..exe_len]);
        table.insert(
            entry.th32ProcessID,
            WindowsProcNode {
                parent_pid: entry.th32ParentProcessID,
                exe_name,
                creation_time: None,
            },
        );
        // SAFETY: `snap.raw()` is valid and `entry` has `dwSize` set.
        if unsafe { Process32NextW(snap.raw(), &mut entry) }.is_err() {
            break;
        }
    }

    table
}

struct ProcessMetadata {
    exe_basename: Option<String>,
    package_family_name: Option<String>,
    creation_time: Option<u64>,
}

fn query_process_metadata(pid: u32) -> ProcessMetadata {
    // SAFETY: `OpenProcess` with `PROCESS_QUERY_LIMITED_INFORMATION` is read-only.
    let Ok(raw) = (unsafe { OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, false, pid) }) else {
        return ProcessMetadata {
            exe_basename: None,
            package_family_name: None,
            creation_time: None,
        };
    };
    let Some(handle) = OwnedHandle::new(raw) else {
        return ProcessMetadata {
            exe_basename: None,
            package_family_name: None,
            creation_time: None,
        };
    };

    let exe_basename = {
        let mut buf = [0u16; 512];
        let mut len = buf.len() as u32;
        // SAFETY: `buf` is a writable UTF-16 buffer of length `len`.
        let ok = unsafe {
            QueryFullProcessImageNameW(
                handle.raw(),
                PROCESS_NAME_FORMAT(0),
                PWSTR(buf.as_mut_ptr()),
                &mut len,
            )
        }
        .is_ok();
        if ok {
            let path = String::from_utf16_lossy(&buf[..len as usize]);
            let base = extract_process_basename(&path);
            (!base.is_empty()).then(|| base.to_owned())
        } else {
            None
        }
    };

    let package_family_name = query_package_family_name(handle.raw());

    let creation_time = {
        let mut creation = FILETIME::default();
        let mut exit = FILETIME::default();
        let mut kernel = FILETIME::default();
        let mut user = FILETIME::default();
        // SAFETY: All four `FILETIME` pointers point to valid stack variables.
        let ok = unsafe {
            GetProcessTimes(
                handle.raw(),
                &mut creation,
                &mut exit,
                &mut kernel,
                &mut user,
            )
        }
        .is_ok();
        ok.then(|| (u64::from(creation.dwHighDateTime) << 32) | u64::from(creation.dwLowDateTime))
    };

    ProcessMetadata {
        exe_basename,
        package_family_name,
        creation_time,
    }
}

fn query_package_family_name(process_handle: HANDLE) -> Option<String> {
    let mut len = 0u32;
    // SAFETY: Passing `None` buffer with `len = 0` queries the required UTF-16 buffer length.
    let first = unsafe { GetPackageFamilyName(process_handle, &mut len, None) };
    if first != ERROR_INSUFFICIENT_BUFFER || len == 0 || len > 512 {
        return None;
    }
    let mut buf = vec![0u16; len as usize];
    // SAFETY: `buf` has at least `len` writable `u16` elements matching the queried size.
    let second = unsafe {
        GetPackageFamilyName(process_handle, &mut len, Some(PWSTR(buf.as_mut_ptr())))
    };
    if second != ERROR_SUCCESS {
        return None;
    }
    let nul_pos = buf.iter().position(|&c| c == 0).unwrap_or(buf.len());
    let name = String::from_utf16_lossy(&buf[..nul_pos]);
    (!name.is_empty()).then_some(name)
}

fn populate_chain_creation_times(pid: u32, table: &mut HashMap<u32, WindowsProcNode>) {
    let mut cur = pid;
    for _ in 0..14 {
        let Some(entry) = table.get(&cur) else {
            break;
        };
        let parent = entry.parent_pid;
        let needs_time = entry.creation_time.is_none();
        if needs_time {
            let meta = query_process_metadata(cur);
            if let Some(node) = table.get_mut(&cur) {
                node.creation_time = meta.creation_time;
            }
        }
        if parent == 0 || parent == cur {
            break;
        }
        cur = parent;
    }
}

fn read_device_id(device: &IMMDevice) -> Option<String> {
    // SAFETY: `IMMDevice::GetId` allocates a CoTaskMem UTF-16 string that we convert and free.
    let pwstr = unsafe { device.GetId() }.ok()?;
    // SAFETY: `pwstr` is a valid NUL-terminated UTF-16 string returned by `IMMDevice::GetId`.
    let id = unsafe { pwstr.to_string() }.ok();
    // SAFETY: `pwstr.0` was allocated by COM via `CoTaskMemAlloc` inside `GetId`.
    unsafe { CoTaskMemFree(Some(pwstr.0.cast())) };
    id
}

fn read_device_friendly_name(device: &IMMDevice) -> Option<String> {
    // SAFETY: `OpenPropertyStore(STGM_READ)` is a read-only COM call on a valid `IMMDevice`.
    let store = unsafe { device.OpenPropertyStore(STGM_READ) }.ok()?;
    // SAFETY: `GetValue` returns a valid `PROPVARIANT` owned by the RAII wrapper.
    let prop = unsafe { store.GetValue(&PKEY_Device_FriendlyName) }.ok()?;
    // SAFETY: `PropVariantToStringAlloc` reads `prop` and returns a CoTaskMem UTF-16 string.
    let pwstr = unsafe { PropVariantToStringAlloc(&prop) }.ok()?;
    // SAFETY: `pwstr` is a valid NUL-terminated UTF-16 string from `PropVariantToStringAlloc`.
    let name = unsafe { pwstr.to_string() }.ok();
    // SAFETY: `pwstr.0` was allocated by `PropVariantToStringAlloc` and must be freed via `CoTaskMemFree`.
    unsafe { CoTaskMemFree(Some(pwstr.0.cast())) };
    name
}

fn device_has_active_app_session(device: &IMMDevice) -> bool {
    // SAFETY: Activating `IAudioSessionManager2` on a valid `IMMDevice` is read-only.
    let Ok(manager) = (unsafe { device.Activate::<IAudioSessionManager2>(CLSCTX_ALL, None) }) else {
        return false;
    };
    // SAFETY: `GetSessionEnumerator` returns a snapshot enumerator for this endpoint.
    let Ok(session_enum) = (unsafe { manager.GetSessionEnumerator() }) else {
        return false;
    };
    // SAFETY: `GetCount` is a read-only query on `IAudioSessionEnumerator`.
    let Ok(count) = (unsafe { session_enum.GetCount() }) else {
        return false;
    };
    for idx in 0..count {
        // SAFETY: `idx < count`.
        let Ok(control) = (unsafe { session_enum.GetSession(idx) }) else {
            continue;
        };
        let Ok(control2) = control.cast::<IAudioSessionControl2>() else {
            continue;
        };
        // SAFETY: `IsSystemSoundsSession` returns `S_OK` (0) for system sounds, `S_FALSE` (1) otherwise.
        if unsafe { control2.IsSystemSoundsSession() } == S_OK {
            continue;
        }
        // SAFETY: `GetProcessId` is a read-only COM query on `IAudioSessionControl2`.
        if unsafe { control2.GetProcessId() }.unwrap_or(0) == 0 {
            continue;
        }
        // SAFETY: `GetState` is a read-only COM query on `IAudioSessionControl2`.
        if unsafe { control2.GetState() }.ok() == Some(AudioSessionStateActive) {
            return true;
        }
    }
    false
}

fn detect_bluetooth_hfp_active(enumerator: &IMMDeviceEnumerator) -> bool {
    // SAFETY: `GetDefaultAudioEndpoint` is a standard read-only MMDevice query.
    let Ok(comm_device) = (unsafe { enumerator.GetDefaultAudioEndpoint(eRender, eCommunications) })
    else {
        return false;
    };

    // Require an actually active audio session on the communications endpoint so idle paired
    // Windows 10 Bluetooth headsets ("Hands-Free AG Audio") do not permanently report HFP active.
    if !device_has_active_app_session(&comm_device) {
        return false;
    }

    if let Some(name) = read_device_friendly_name(&comm_device) {
        let lower = name.to_ascii_lowercase();
        if lower.contains("hands-free") || lower.contains("hfp") || lower.contains("ag audio") {
            return true;
        }
    }

    // SAFETY: Activating `IAudioClient` on a valid real render `IMMDevice` is read-only.
    let Ok(client) = (unsafe { comm_device.Activate::<IAudioClient>(CLSCTX_ALL, None) }) else {
        return false;
    };
    // SAFETY: `comm_device` is a real hardware endpoint (never Process Loopback), so `GetMixFormat`
    // is supported and returns a CoTaskMem-allocated `WAVEFORMATEX`.
    let Ok(fmt_ptr) = (unsafe { client.GetMixFormat() }) else {
        return false;
    };
    // SAFETY: `GetMixFormat` returned a non-null `WAVEFORMATEX` pointer allocated with `CoTaskMemAlloc`.
    let rate_hz = unsafe { (*fmt_ptr).nSamplesPerSec };
    // SAFETY: `fmt_ptr` was allocated by `GetMixFormat` via `CoTaskMemAlloc`.
    unsafe { CoTaskMemFree(Some(fmt_ptr.cast())) };
    rate_hz > 0 && rate_hz <= HFP_SAMPLE_RATE_THRESHOLD_HZ
}

fn scan_endpoints_for_flow(
    enumerator: &IMMDeviceEnumerator,
    flow: EDataFlow,
    activity: &mut BTreeMap<u32, RawPidSessionActivity>,
    max_render_peak: &mut f32,
) {
    // SAFETY: `EnumAudioEndpoints` returns a valid `IMMDeviceCollection` for active devices.
    let Ok(collection) = (unsafe { enumerator.EnumAudioEndpoints(flow, DEVICE_STATE_ACTIVE) })
    else {
        return;
    };
    // SAFETY: `GetCount` is a read-only query on a valid `IMMDeviceCollection`.
    let Ok(device_count) = (unsafe { collection.GetCount() }) else {
        return;
    };

    for dev_idx in 0..device_count {
        // SAFETY: `dev_idx < device_count`, so `Item(dev_idx)` is in bounds.
        let Ok(device) = (unsafe { collection.Item(dev_idx) }) else {
            continue;
        };
        let device_id = read_device_id(&device);

        if flow == eRender {
            // SAFETY: Activating `IAudioMeterInformation` on a real render endpoint is read-only.
            if let Ok(meter) = unsafe { device.Activate::<IAudioMeterInformation>(CLSCTX_ALL, None) }
            {
                // SAFETY: `GetPeakValue` is a read-only COM query on a valid `IAudioMeterInformation`.
                if let Ok(peak) = unsafe { meter.GetPeakValue() }
                    && peak.is_finite()
                    && peak > *max_render_peak
                {
                    *max_render_peak = peak;
                }
            }
        }

        // SAFETY: Activating `IAudioSessionManager2` on an active `IMMDevice` is read-only.
        let Ok(manager) = (unsafe { device.Activate::<IAudioSessionManager2>(CLSCTX_ALL, None) })
        else {
            continue;
        };
        // SAFETY: `GetSessionEnumerator` returns a snapshot enumerator for this endpoint.
        let Ok(session_enum) = (unsafe { manager.GetSessionEnumerator() }) else {
            continue;
        };
        // SAFETY: `GetCount` is a read-only query on `IAudioSessionEnumerator`.
        let Ok(session_count) = (unsafe { session_enum.GetCount() }) else {
            continue;
        };

        for sess_idx in 0..session_count {
            // SAFETY: `sess_idx < session_count`.
            let Ok(control) = (unsafe { session_enum.GetSession(sess_idx) }) else {
                continue;
            };
            let Ok(control2) = control.cast::<IAudioSessionControl2>() else {
                continue;
            };

            // CRITICAL: `IsSystemSoundsSession()` returns `S_OK` (0) if it IS system sounds and
            // `S_FALSE` (1) for normal application sessions. Both `S_OK` and `S_FALSE` have
            // `HRESULT::is_ok() == true`, so we MUST compare exact equality against `S_OK`.
            // SAFETY: `IsSystemSoundsSession` is a read-only COM query.
            if unsafe { control2.IsSystemSoundsSession() } == S_OK {
                continue;
            }

            // SAFETY: `GetProcessId` is a read-only COM query on `IAudioSessionControl2`.
            let Ok(pid) = (unsafe { control2.GetProcessId() }) else {
                continue;
            };
            if pid == 0 {
                continue;
            }

            // SAFETY: `GetState` is a read-only COM query on `IAudioSessionControl2`.
            let Ok(state) = (unsafe { control2.GetState() }) else {
                continue;
            };
            let is_active = state == AudioSessionStateActive;

            let entry = activity.entry(pid).or_default();
            if flow == eRender {
                if is_active {
                    entry.is_running_output = true;
                    if entry.active_render_device_id.is_none() {
                        entry.active_render_device_id = device_id.clone();
                    }
                }
            } else if flow == eCapture && is_active {
                entry.is_running_input = true;
                if entry.active_capture_device_id.is_none() {
                    entry.active_capture_device_id = device_id.clone();
                }
            }
        }
    }
}

pub fn enumerate_windows_audio_sessions() -> Result<WindowsAudioSessionSummary> {
    ensure_com_initialized()?;

    // SAFETY: `CoCreateInstance` with `MMDeviceEnumerator` creates a standard COM device enumerator
    // in the already-initialized COM apartment.
    let enumerator: IMMDeviceEnumerator =
        unsafe { CoCreateInstance(&MMDeviceEnumerator, None, CLSCTX_ALL) }
            .context("failed to create MMDeviceEnumerator")?;

    let mut activity: BTreeMap<u32, RawPidSessionActivity> = BTreeMap::new();
    let mut max_render_peak = 0.0f32;
    scan_endpoints_for_flow(&enumerator, eRender, &mut activity, &mut max_render_peak);
    scan_endpoints_for_flow(&enumerator, eCapture, &mut activity, &mut max_render_peak);

    let bluetooth_hfp_active = detect_bluetooth_hfp_active(&enumerator);
    let mut proc_table = snapshot_process_table();
    let self_pid = std::process::id();

    let mut snapshots = Vec::with_capacity(activity.len());
    let mut process_endpoints: BTreeMap<u32, ProcessAudioEndpoints> = BTreeMap::new();

    for (pid, act) in activity {
        populate_chain_creation_times(pid, &mut proc_table);
        let child_meta = query_process_metadata(pid);
        let child_exe = child_meta
            .exe_basename
            .or_else(|| proc_table.get(&pid).map(|e| e.exe_name.clone()))
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| format!("pid-{pid}"));

        let (root_pid, root_exe, attribution_source) =
            resolve_windows_parent_attribution(pid, &child_exe, &proc_table);
        let root_meta = if root_pid == pid {
            child_meta.package_family_name
        } else {
            query_process_metadata(root_pid)
                .package_family_name
                .or(child_meta.package_family_name)
        };

        let root_exe_lower = root_exe.to_ascii_lowercase();
        let attributed_bundle = root_meta
            .as_deref()
            .map(str::to_ascii_lowercase)
            .unwrap_or_else(|| root_exe_lower.clone());
        let is_self = pid == self_pid || root_pid == self_pid;

        let snap = AudioProcessSnapshot {
            audio_object_id: pid,
            pid: pid as i32,
            raw_bundle_id: Some(root_exe_lower),
            attributed: AttributedApp {
                bundle_id: attributed_bundle,
                app_name: root_exe,
                pid: root_pid as i32,
                audio_object_id: root_pid,
                attribution_source,
            },
            is_running: act.is_running_input || act.is_running_output,
            is_running_input: act.is_running_input,
            is_running_output: act.is_running_output,
            is_self,
        };

        if !snap.is_self && snap.is_running {
            process_endpoints.insert(
                pid,
                ProcessAudioEndpoints {
                    render_device_id: act.active_render_device_id,
                    capture_device_id: act.active_capture_device_id,
                },
            );
        }

        snapshots.push(snap);
    }

    let default_resolved = resolve_meeting_audio_endpoints(
        &snapshots,
        &process_endpoints,
        &DetectorConfig::default(),
        None,
        requires_device_loopback,
    );

    Ok(WindowsAudioSessionSummary {
        snapshots,
        process_endpoints,
        active_meeting_render_session: default_resolved.active_meeting_render_session,
        communications_app_active: default_resolved.communications_app_active,
        active_meeting_render_device_id: default_resolved.active_meeting_render_device_id,
        active_meeting_capture_device_id: default_resolved.active_meeting_capture_device_id,
        render_endpoint_peak: max_render_peak,
        bluetooth_hfp_active,
    })
}

pub struct WindowsAudioProcessWatcher {
    debouncer: HalEventDebouncer,
    latest: WindowsAudioSessionSummary,
    last_poll: Instant,
    poll_interval: Duration,
}

impl WindowsAudioProcessWatcher {
    pub fn start(debounce: Duration) -> Result<Self> {
        let now = Instant::now();
        let mut debouncer = HalEventDebouncer::new(debounce);
        let latest = enumerate_windows_audio_sessions()?;
        let _ = debouncer.accept_snapshot(&latest.snapshots);
        Ok(Self {
            debouncer,
            latest,
            last_poll: now,
            poll_interval: WATCHER_POLL_INTERVAL,
        })
    }

    pub fn latest_snapshots(&self) -> &[AudioProcessSnapshot] {
        &self.latest.snapshots
    }

    pub fn latest_summary(&self) -> &WindowsAudioSessionSummary {
        &self.latest
    }

    pub fn has_pending_change(&self) -> bool {
        self.debouncer.has_pending_change()
    }

    pub fn refresh_now(&mut self, now: Instant) -> Result<&[AudioProcessSnapshot]> {
        let next = enumerate_windows_audio_sessions()?;
        self.last_poll = now;
        self.debouncer.clear_pending();
        let _ = self.debouncer.accept_snapshot(&next.snapshots);
        self.latest = next;
        Ok(&self.latest.snapshots)
    }

    pub fn poll_changes(&mut self, now: Instant) -> Result<Option<&[AudioProcessSnapshot]>> {
        if now.saturating_duration_since(self.last_poll) >= self.poll_interval {
            self.debouncer.note_event(now);
            self.last_poll = now;
        }
        if !self.debouncer.should_refresh(now) {
            return Ok(None);
        }
        let next = enumerate_windows_audio_sessions()?;
        let changed = self.debouncer.accept_snapshot(&next.snapshots);
        self.latest = next;
        if changed {
            Ok(Some(&self.latest.snapshots))
        } else {
            Ok(None)
        }
    }
}
