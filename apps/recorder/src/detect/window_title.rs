//! Optional zero-OAuth active meeting window title capture.
//!
//! Captures the visible window title for matched meeting process PIDs without
//! OAuth, calendar integrations, or extra interactive permission prompts:
//! - macOS: reads `CGWindowListCopyWindowInfo` (no prompt; omits titles if Screen Recording is denied).
//! - Windows: enumerates visible top-level windows with `EnumWindows` + `GetWindowTextW`.

const MAX_WINDOW_TITLE_CHARS: usize = 160;

const GENERIC_APP_TITLES: &[&str] = &[
    "zoom",
    "zoom workplace",
    "zoom.us",
    "feishu",
    "lark",
    "飞书",
    "dingtalk",
    "钉钉",
    "tencent meeting",
    "腾讯会议",
    "wemeet",
    "voov meeting",
    "microsoft teams",
    "teams",
    "wechat",
    "微信",
    "discord",
    "slack",
    "webex",
    "google chrome",
    "chrome",
    "safari",
    "microsoft edge",
    "edge",
    "firefox",
    "arc",
    "brave",
    "brave browser",
];

/// Sanitizes and filters a raw OS window title for safe use as `IngestMeta.title_hint`.
/// Returns `None` for blank, generic app-name-only, or trivially short titles.
pub fn sanitize_window_title(raw: &str, app_name_hint: Option<&str>) -> Option<String> {
    let collapsed: String = raw
        .split_whitespace()
        .collect::<Vec<_>>()
        .join(" ");
    let trimmed = collapsed.trim();
    if trimmed.chars().count() < 2 {
        return None;
    }

    let lower = trimmed.to_ascii_lowercase();
    if GENERIC_APP_TITLES.contains(&lower.as_str()) {
        return None;
    }
    if let Some(hint) = app_name_hint.map(str::trim).filter(|s| !s.is_empty())
        && lower == hint.to_ascii_lowercase()
    {
        return None;
    }

    if trimmed.chars().count() <= MAX_WINDOW_TITLE_CHARS {
        Some(trimmed.to_owned())
    } else {
        let truncated: String = trimmed.chars().take(MAX_WINDOW_TITLE_CHARS).collect();
        Some(truncated.trim_end().to_owned())
    }
}

/// Captures a sanitized visible window title belonging to any PID in `target_pids`.
/// Returns `None` cleanly when no matching window title is available or supported.
pub fn capture_meeting_window_title(
    target_pids: &[i32],
    app_name_hint: Option<&str>,
) -> Option<String> {
    let valid_pids: Vec<i32> = target_pids.iter().copied().filter(|&p| p > 0).collect();
    if valid_pids.is_empty() {
        return None;
    }
    #[cfg(target_os = "macos")]
    {
        macos_impl::capture_window_title(&valid_pids, app_name_hint)
    }
    #[cfg(target_os = "windows")]
    {
        windows_impl::capture_window_title(&valid_pids, app_name_hint)
    }
    #[cfg(not(any(target_os = "macos", target_os = "windows")))]
    {
        let _ = app_name_hint;
        None
    }
}

#[cfg(target_os = "macos")]
mod macos_impl {
    use super::sanitize_window_title;
    use std::ffi::{CStr, c_char, c_void};

    const K_CG_WINDOW_LIST_OPTION_ON_SCREEN_ONLY: u32 = 1 << 0;
    const K_CG_WINDOW_LIST_EXCLUDE_DESKTOP_ELEMENTS: u32 = 1 << 4;
    const K_CG_NULL_WINDOW_ID: u32 = 0;
    const K_CF_NUMBER_SINT32_TYPE: isize = 3;
    const K_CF_STRING_ENCODING_UTF8: u32 = 0x0800_0100;

    #[link(name = "CoreGraphics", kind = "framework")]
    unsafe extern "C" {
        fn CGWindowListCopyWindowInfo(option: u32, relative_to_window: u32) -> *const c_void;
    }

    #[link(name = "CoreFoundation", kind = "framework")]
    unsafe extern "C" {
        fn CFArrayGetCount(the_array: *const c_void) -> isize;
        fn CFArrayGetValueAtIndex(the_array: *const c_void, idx: isize) -> *const c_void;
        fn CFDictionaryGetValue(the_dict: *const c_void, key: *const c_void) -> *const c_void;
        fn CFNumberGetValue(
            number: *const c_void,
            the_type: isize,
            value_ptr: *mut c_void,
        ) -> u8;
        fn CFStringCreateWithCString(
            alloc: *const c_void,
            c_str: *const c_char,
            encoding: u32,
        ) -> *const c_void;
        fn CFStringGetCString(
            the_string: *const c_void,
            buffer: *mut c_char,
            buffer_size: isize,
            encoding: u32,
        ) -> u8;
        fn CFRelease(cf: *const c_void);
    }

    struct CfOwned(*const c_void);
    impl Drop for CfOwned {
        fn drop(&mut self) {
            if !self.0.is_null() {
                // SAFETY: `self.0` is an owned CoreFoundation object returned by a Create/Copy API.
                unsafe { CFRelease(self.0) };
            }
        }
    }

    fn cf_key(name: &CStr) -> Option<CfOwned> {
        // SAFETY: `name.as_ptr()` is a valid NUL-terminated static UTF-8 C string.
        let ptr = unsafe {
            CFStringCreateWithCString(std::ptr::null(), name.as_ptr(), K_CF_STRING_ENCODING_UTF8)
        };
        (!ptr.is_null()).then_some(CfOwned(ptr))
    }

    fn dict_i32(dict: *const c_void, key: *const c_void) -> Option<i32> {
        // SAFETY: `dict` is a valid CFDictionaryRef and `key` is a valid CFStringRef.
        let val = unsafe { CFDictionaryGetValue(dict, key) };
        if val.is_null() {
            return None;
        }
        let mut out: i32 = 0;
        // SAFETY: `val` is a CFNumberRef in the window info dict and `out` is a valid `i32`.
        let ok = unsafe {
            CFNumberGetValue(
                val,
                K_CF_NUMBER_SINT32_TYPE,
                (&mut out as *mut i32).cast::<c_void>(),
            )
        };
        (ok != 0).then_some(out)
    }

    fn dict_string(dict: *const c_void, key: *const c_void) -> Option<String> {
        // SAFETY: `dict` is a valid CFDictionaryRef and `key` is a valid CFStringRef.
        let val = unsafe { CFDictionaryGetValue(dict, key) };
        if val.is_null() {
            return None;
        }
        let mut buf = [0 as c_char; 512];
        // SAFETY: `val` is a CFStringRef and `buf` has 512 writable bytes.
        let ok = unsafe {
            CFStringGetCString(
                val,
                buf.as_mut_ptr(),
                buf.len() as isize,
                K_CF_STRING_ENCODING_UTF8,
            )
        };
        if ok == 0 {
            return None;
        }
        // SAFETY: `CFStringGetCString` succeeded and NUL-terminated `buf`.
        let s = unsafe { CStr::from_ptr(buf.as_ptr()) }
            .to_string_lossy()
            .into_owned();
        Some(s)
    }

    pub fn capture_window_title(
        target_pids: &[i32],
        app_name_hint: Option<&str>,
    ) -> Option<String> {
        let key_pid = cf_key(c"kCGWindowOwnerPID")?;
        let key_layer = cf_key(c"kCGWindowLayer")?;
        let key_name = cf_key(c"kCGWindowName")?;

        // SAFETY: `CGWindowListCopyWindowInfo` returns an owned CFArrayRef (or null) without prompting.
        let list = CfOwned(unsafe {
            CGWindowListCopyWindowInfo(
                K_CG_WINDOW_LIST_OPTION_ON_SCREEN_ONLY | K_CG_WINDOW_LIST_EXCLUDE_DESKTOP_ELEMENTS,
                K_CG_NULL_WINDOW_ID,
            )
        });
        if list.0.is_null() {
            return None;
        }

        // SAFETY: `list.0` is a valid non-null CFArrayRef.
        let count = unsafe { CFArrayGetCount(list.0) }.clamp(0, 512);
        for idx in 0..count {
            // SAFETY: `idx` is within `0..count`.
            let dict = unsafe { CFArrayGetValueAtIndex(list.0, idx) };
            if dict.is_null() {
                continue;
            }
            let Some(pid) = dict_i32(dict, key_pid.0) else {
                continue;
            };
            if !target_pids.contains(&pid) {
                continue;
            }
            if dict_i32(dict, key_layer.0).unwrap_or(-1) != 0 {
                continue;
            }
            if let Some(raw_title) = dict_string(dict, key_name.0)
                && let Some(clean) = sanitize_window_title(&raw_title, app_name_hint)
            {
                return Some(clean);
            }
        }
        None
    }
}

#[cfg(target_os = "windows")]
mod windows_impl {
    use super::sanitize_window_title;
    use windows::Win32::Foundation::{HWND, LPARAM};
    use windows::Win32::UI::WindowsAndMessaging::{
        EnumWindows, GetWindowTextW, GetWindowThreadProcessId, IsWindowVisible,
    };
    use windows_core::BOOL;

    struct SearchCtx<'a> {
        target_pids: &'a [i32],
        app_name_hint: Option<&'a str>,
        found: Option<String>,
    }

    unsafe extern "system" fn enum_window_proc(hwnd: HWND, lparam: LPARAM) -> BOOL {
        if lparam.0 == 0 {
            return BOOL(0);
        }
        // SAFETY: `lparam` points to the live `SearchCtx` on the stack of `capture_window_title`.
        let ctx = unsafe { &mut *(lparam.0 as *mut SearchCtx<'_>) };
        // SAFETY: `IsWindowVisible` is a read-only query on a top-level `HWND` from `EnumWindows`.
        if !unsafe { IsWindowVisible(hwnd) }.as_bool() {
            return BOOL(1);
        }
        let mut pid = 0u32;
        // SAFETY: `GetWindowThreadProcessId` writes the owner PID into `pid`.
        let _ = unsafe { GetWindowThreadProcessId(hwnd, Some(&mut pid)) };
        if !ctx.target_pids.contains(&(pid as i32)) {
            return BOOL(1);
        }
        let mut buf = [0u16; 256];
        // SAFETY: `buf` is a valid writable UTF-16 buffer of length 256.
        let len = unsafe { GetWindowTextW(hwnd, &mut buf) };
        if len > 0 {
            let raw = String::from_utf16_lossy(&buf[..len as usize]);
            if let Some(clean) = sanitize_window_title(&raw, ctx.app_name_hint) {
                ctx.found = Some(clean);
                return BOOL(0);
            }
        }
        BOOL(1)
    }

    pub fn capture_window_title(
        target_pids: &[i32],
        app_name_hint: Option<&str>,
    ) -> Option<String> {
        let mut ctx = SearchCtx {
            target_pids,
            app_name_hint,
            found: None,
        };
        let lparam = LPARAM((&mut ctx as *mut SearchCtx<'_>) as isize);
        // SAFETY: `enum_window_proc` is a valid `WNDENUMPROC` and `ctx` outlives `EnumWindows`.
        let _ = unsafe { EnumWindows(Some(enum_window_proc), lparam) };
        ctx.found
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn sanitize_window_title_filters_generic_names_and_normalizes_whitespace() {
        assert_eq!(
            sanitize_window_title("  Q4 Planning   Review \n ", Some("Zoom")),
            Some("Q4 Planning Review".to_owned())
        );
        assert_eq!(sanitize_window_title("Zoom", Some("Zoom")), None);
        assert_eq!(sanitize_window_title("飞书", Some("Lark")), None);
        assert_eq!(sanitize_window_title("Microsoft Teams", None), None);
        assert_eq!(sanitize_window_title("   ", None), None);
        assert_eq!(sanitize_window_title("A", None), None);

        let long = "议".repeat(200);
        let sanitized = sanitize_window_title(&long, None).unwrap();
        assert_eq!(sanitized.chars().count(), MAX_WINDOW_TITLE_CHARS);
    }

    #[test]
    fn capture_meeting_window_title_returns_none_for_empty_or_invalid_pids() {
        assert_eq!(capture_meeting_window_title(&[], None), None);
        assert_eq!(capture_meeting_window_title(&[0, -1], Some("Zoom")), None);
    }
}
