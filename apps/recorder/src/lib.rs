pub mod capture;
pub mod chunker;
pub mod cli;
pub mod detect;
pub mod encoder;
pub mod meta;
pub mod mixer;
pub mod outbox;
pub mod preroll;
pub mod runtime;
pub mod state;
pub mod uploader;

#[cfg(target_os = "macos")]
pub fn current_rss_mb() -> f64 {
    #[repr(C)]
    #[derive(Default)]
    struct TimeValueT {
        seconds: i32,
        microseconds: i32,
    }

    #[repr(C)]
    #[derive(Default)]
    struct MachTaskBasicInfo {
        virtual_size: u64,
        resident_size: u64,
        resident_size_max: u64,
        user_time: TimeValueT,
        system_time: TimeValueT,
        policy: i32,
        suspend_count: i32,
    }

    const MACH_TASK_BASIC_INFO: u32 = 20;
    const KERN_SUCCESS: i32 = 0;

    unsafe extern "C" {
        fn mach_task_self() -> u32;
        fn task_info(
            target_task: u32,
            flavor: u32,
            task_info_out: *mut libc::c_int,
            task_info_out_cnt: *mut u32,
        ) -> i32;
    }

    let mut info = MachTaskBasicInfo::default();
    let mut count = (std::mem::size_of::<MachTaskBasicInfo>() / std::mem::size_of::<u32>()) as u32;
    // SAFETY: `info` and `count` are valid pointers matching `MACH_TASK_BASIC_INFO`.
    let kr = unsafe {
        task_info(
            mach_task_self(),
            MACH_TASK_BASIC_INFO,
            (&mut info as *mut MachTaskBasicInfo).cast::<libc::c_int>(),
            &mut count,
        )
    };
    if kr == KERN_SUCCESS && info.resident_size > 0 {
        return info.resident_size as f64 / (1024.0 * 1024.0);
    }

    let mut usage = std::mem::MaybeUninit::<libc::rusage>::zeroed();
    // SAFETY: `usage` is valid uninitialized storage for `getrusage`.
    let rc = unsafe { libc::getrusage(libc::RUSAGE_SELF, usage.as_mut_ptr()) };
    if rc == 0 {
        // SAFETY: `getrusage` returned 0 and initialized `usage`.
        let usage = unsafe { usage.assume_init() };
        return usage.ru_maxrss as f64 / (1024.0 * 1024.0);
    }
    0.0
}

#[cfg(target_os = "windows")]
pub fn current_rss_mb() -> f64 {
    use std::mem::size_of;
    use windows::Win32::System::ProcessStatus::{K32GetProcessMemoryInfo, PROCESS_MEMORY_COUNTERS};
    use windows::Win32::System::Threading::GetCurrentProcess;

    let mut counters = PROCESS_MEMORY_COUNTERS::default();
    let cb = size_of::<PROCESS_MEMORY_COUNTERS>() as u32;
    // SAFETY: `GetCurrentProcess()` returns the current process pseudo-handle and `counters`
    // is a valid, stack-allocated `PROCESS_MEMORY_COUNTERS` struct of size `cb`.
    let ok = unsafe { K32GetProcessMemoryInfo(GetCurrentProcess(), &mut counters, cb) }.as_bool();
    if ok && counters.WorkingSetSize > 0 {
        return counters.WorkingSetSize as f64 / (1024.0 * 1024.0);
    }
    0.0
}

#[cfg(not(any(target_os = "macos", target_os = "windows")))]
pub fn current_rss_mb() -> f64 {
    0.0
}
