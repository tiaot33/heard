//! Zero-dependency Windows icon resource embedder for `heard-desktop.exe`.
//!
//! On Windows targets, embeds `assets/heard.ico` as Win32 resource ID `1`
//! (the standard primary application icon read by Explorer, the taskbar,
//! Start Menu shortcuts, Add/Remove Programs, and `nsh-platform-windows`).
//! On macOS and other targets this script is a no-op.

use std::env;
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;

fn main() {
    println!("cargo:rerun-if-changed=assets/heard.ico");
    println!("cargo:rerun-if-changed=build.rs");

    if env::var("CARGO_CFG_TARGET_OS").as_deref() != Ok("windows") {
        return;
    }

    let manifest_dir = PathBuf::from(env::var("CARGO_MANIFEST_DIR").expect("CARGO_MANIFEST_DIR"));
    let ico_path = manifest_dir.join("assets").join("heard.ico");
    if !ico_path.is_file() {
        panic!(
            "Windows icon not found at {} (run apps/desktop/scripts/generate-icons.py)",
            ico_path.display()
        );
    }

    let out_dir = PathBuf::from(env::var("OUT_DIR").expect("OUT_DIR"));
    let rc_path = out_dir.join("heard-icon.rc");
    let escaped_ico = ico_path.to_string_lossy().replace('\\', "\\\\");
    fs::write(&rc_path, format!("1 ICON \"{escaped_ico}\"\n"))
        .expect("write temporary Windows .rc file");

    let target_env = env::var("CARGO_CFG_TARGET_ENV").unwrap_or_default();
    let is_windows_host = cfg!(target_os = "windows");
    if target_env == "gnu" {
        let Some(windres) = find_gnu_windres() else {
            if is_windows_host {
                panic!("windres not found on Windows GNU host; cannot embed heard.ico");
            }
            println!(
                "cargo:warning=windres not found on non-Windows host; skipping heard.ico embedding for cross-check"
            );
            return;
        };
        let obj_path = out_dir.join("heard-icon.o");
        let status = Command::new(&windres)
            .arg(&rc_path)
            .arg("-O")
            .arg("coff")
            .arg("-o")
            .arg(&obj_path)
            .status()
            .unwrap_or_else(|e| panic!("failed to run {}: {e}", windres.display()));
        assert!(status.success(), "windres failed with {status}");
        println!(
            "cargo:rustc-link-arg-bin=heard-desktop={}",
            obj_path.display()
        );
    } else {
        let Some(rc_exe) = find_windows_rc() else {
            if is_windows_host {
                panic!("rc.exe or llvm-rc not found; install Windows SDK to embed heard.ico");
            }
            println!(
                "cargo:warning=rc.exe not found on non-Windows host; skipping heard.ico embedding for cross-check"
            );
            return;
        };
        let res_path = out_dir.join("heard-icon.res");
        let status = Command::new(&rc_exe)
            .arg("/nologo")
            .arg(format!("/fo{}", res_path.display()))
            .arg(&rc_path)
            .status()
            .unwrap_or_else(|e| panic!("failed to run {}: {e}", rc_exe.display()));
        assert!(status.success(), "rc.exe failed with {status}");
        println!(
            "cargo:rustc-link-arg-bin=heard-desktop={}",
            res_path.display()
        );
    }
}

fn find_gnu_windres() -> Option<PathBuf> {
    for candidate in ["x86_64-w64-mingw32-windres", "windres", "llvm-windres"] {
        if command_exists(candidate) {
            return Some(PathBuf::from(candidate));
        }
    }
    None
}

fn find_windows_rc() -> Option<PathBuf> {
    for candidate in ["rc.exe", "rc", "llvm-rc.exe", "llvm-rc"] {
        if command_exists(candidate) {
            return Some(PathBuf::from(candidate));
        }
    }

    let arch_dir = match env::var("CARGO_CFG_TARGET_ARCH").as_deref() {
        Ok("aarch64") => "arm64",
        Ok("x86") => "x86",
        _ => "x64",
    };

    for root_var in ["ProgramFiles(x86)", "ProgramFiles"] {
        if let Ok(root) = env::var(root_var) {
            let kit_bin = Path::new(&root).join("Windows Kits").join("10").join("bin");
            if let Ok(entries) = fs::read_dir(&kit_bin) {
                let mut versions: Vec<PathBuf> = entries
                    .filter_map(|e| e.ok().map(|e| e.path()))
                    .filter(|p| p.is_dir())
                    .collect();
                versions.sort();
                for ver in versions.into_iter().rev() {
                    let rc = ver.join(arch_dir).join("rc.exe");
                    if rc.is_file() {
                        return Some(rc);
                    }
                }
            }
        }
    }
    None
}

fn command_exists(cmd: &str) -> bool {
    let Some(path_var) = env::var_os("PATH") else {
        return false;
    };
    env::split_paths(&path_var).any(|dir| dir.join(cmd).is_file())
}
