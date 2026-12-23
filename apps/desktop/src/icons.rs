//! Embedded Dual-Reel Capsule tray icons (36×36 px @2x Retina PNGs).
//!
//! `nsh` 0.9.0's SVG feature pulls `resvg` (MPL-2.0), which violates this
//! repository's permissive-license policy (`scripts/check-licenses.py`).
//! Instead, pre-rendered monochrome PNGs are embedded via `include_bytes!` and
//! exposed as stable `data:image/png;base64,...` URIs so `nsh-core` decodes and
//! caches each variant once (ImageIO on macOS, WIC on Windows) with zero extra
//! dependencies.

use std::sync::OnceLock;

const TRAY_LIGHT_PNG: &[u8] = include_bytes!("../assets/tray-light.png");
const TRAY_DARK_PNG: &[u8] = include_bytes!("../assets/tray-dark.png");
const TRAY_LIGHT_REC_PNG: &[u8] = include_bytes!("../assets/tray-light-rec.png");
const TRAY_DARK_REC_PNG: &[u8] = include_bytes!("../assets/tray-dark-rec.png");

static TRAY_LIGHT_URI: OnceLock<String> = OnceLock::new();
static TRAY_DARK_URI: OnceLock<String> = OnceLock::new();
static TRAY_LIGHT_REC_URI: OnceLock<String> = OnceLock::new();
static TRAY_DARK_REC_URI: OnceLock<String> = OnceLock::new();

/// Returns a stable `data:image/png;base64,...` URI for the system tray / menu
/// bar icon matching the current OS theme (`dark_mode`) and recording state.
pub fn tray_icon_data_uri(dark_mode: bool, recording: bool) -> &'static str {
    match (dark_mode, recording) {
        (false, false) => TRAY_LIGHT_URI.get_or_init(|| png_data_uri(TRAY_LIGHT_PNG)),
        (true, false) => TRAY_DARK_URI.get_or_init(|| png_data_uri(TRAY_DARK_PNG)),
        (false, true) => TRAY_LIGHT_REC_URI.get_or_init(|| png_data_uri(TRAY_LIGHT_REC_PNG)),
        (true, true) => TRAY_DARK_REC_URI.get_or_init(|| png_data_uri(TRAY_DARK_REC_PNG)),
    }
}

fn png_data_uri(bytes: &[u8]) -> String {
    const PREFIX: &str = "data:image/png;base64,";
    let mut out = String::with_capacity(PREFIX.len() + bytes.len().div_ceil(3) * 4);
    out.push_str(PREFIX);
    encode_base64_into(bytes, &mut out);
    out
}

fn encode_base64_into(bytes: &[u8], out: &mut String) {
    const TABLE: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    let (chunks, remainder) = bytes.as_chunks::<3>();
    for chunk in chunks {
        let n = ((chunk[0] as u32) << 16) | ((chunk[1] as u32) << 8) | (chunk[2] as u32);
        out.push(TABLE[((n >> 18) & 0x3F) as usize] as char);
        out.push(TABLE[((n >> 12) & 0x3F) as usize] as char);
        out.push(TABLE[((n >> 6) & 0x3F) as usize] as char);
        out.push(TABLE[(n & 0x3F) as usize] as char);
    }
    match remainder {
        [a] => {
            let n = (*a as u32) << 16;
            out.push(TABLE[((n >> 18) & 0x3F) as usize] as char);
            out.push(TABLE[((n >> 12) & 0x3F) as usize] as char);
            out.push('=');
            out.push('=');
        }
        [a, b] => {
            let n = ((*a as u32) << 16) | ((*b as u32) << 8);
            out.push(TABLE[((n >> 18) & 0x3F) as usize] as char);
            out.push(TABLE[((n >> 12) & 0x3F) as usize] as char);
            out.push(TABLE[((n >> 6) & 0x3F) as usize] as char);
            out.push('=');
        }
        _ => {}
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use nsh_core::image::decode_data_uri;

    #[test]
    fn tray_icon_variants_are_valid_36x36_png_data_uris() {
        let variants = [
            tray_icon_data_uri(false, false),
            tray_icon_data_uri(true, false),
            tray_icon_data_uri(false, true),
            tray_icon_data_uri(true, true),
        ];

        for uri in variants {
            assert!(uri.starts_with("data:image/png;base64,"));
            let (mime, bytes) = decode_data_uri(uri).expect("valid PNG data URI");
            assert_eq!(mime, "image/png");
            assert!(
                bytes.len() > 24 && bytes.starts_with(b"\x89PNG\r\n\x1a\n"),
                "embedded tray icon must be a valid PNG"
            );
            let width = u32::from_be_bytes(bytes[16..20].try_into().unwrap());
            let height = u32::from_be_bytes(bytes[20..24].try_into().unwrap());
            assert_eq!((width, height), (36, 36));
        }

        // All four variants must be visually distinct so state/theme switches are observable.
        for i in 0..variants.len() {
            for j in (i + 1)..variants.len() {
                assert_ne!(variants[i], variants[j]);
            }
        }
    }
}
