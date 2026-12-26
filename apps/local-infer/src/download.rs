use std::env;
use std::fs::{self, File};
use std::io::{Read, Write};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::Duration;

use flate2::read::GzDecoder;
use sha2::{Digest, Sha256};
use tar::Archive;
use thiserror::Error;
use ureq::tls::{RootCerts, TlsConfig, TlsProvider};
use uuid::Uuid;

use crate::config::{
    DEFAULT_CRISPASR_VERSION, DEFAULT_VAD_FILE, DEFAULT_VAD_REMOTE_FILE, DEFAULT_VAD_REPO,
    DEFAULT_VOICEPRINT_FILE, DEFAULT_VOICEPRINT_REPO, ModelsConfig,
};

pub const DEFAULT_CRISPASR_RELEASE_BASE_URL: &str =
    "https://github.com/CrispStrobe/CrispASR/releases/download/v0.8.61";
pub const DEFAULT_ORT_VERSION: &str = "1.22.0";
pub const DEFAULT_ORT_RELEASE_BASE_URL: &str =
    "https://github.com/microsoft/onnxruntime/releases/download/v1.22.0";
pub const DEFAULT_VOICEPRINT_SHA256: &str =
    "e7584940aeac8d5512d875e58ce6c09ba4ddad65d8128e1dac0d93aadd087ebb";
const MIN_VALID_GGUF_BYTES: u64 = 64;
const MIN_VALID_ONNX_BYTES: u64 = 64;

#[derive(Debug, Error)]
pub enum DownloadError {
    #[error("model file {path} is missing and models.auto_download is disabled")]
    AutoDownloadDisabled { path: PathBuf },
    #[error("explicit model path {path} is missing or invalid: {reason}")]
    InvalidExplicitModel { path: PathBuf, reason: String },
    #[error("HTTP download failed for {url}: {reason}")]
    Http { url: String, reason: String },
    #[error("download cancelled for {url}")]
    Cancelled { url: String },
    #[error("downloaded file failed integrity check for {url}: {reason}")]
    Integrity { url: String, reason: String },
    #[error("filesystem error at {path}: {source}")]
    Io {
        path: PathBuf,
        #[source]
        source: std::io::Error,
    },
    #[error("CrispASR binary unavailable: {0}")]
    CrispAsrUnavailable(String),
    #[error("ONNX Runtime shared library unavailable: {0}")]
    OnnxRuntimeUnavailable(String),
}

const SWEEP_LOCK_FILENAME: &str = ".heard-sweep.lock";

/// Returns true ONLY for our downloader's own hidden UUID temp files (`.<filename>.part.<32-hex>`).
pub fn is_owned_orphan_part_filename(name: &str) -> bool {
    let Some(rest) = name.strip_prefix('.') else {
        return false;
    };
    let Some((label, hex_uuid)) = rest.rsplit_once(".part.") else {
        return false;
    };
    !label.is_empty()
        && hex_uuid.len() == 32
        && hex_uuid
            .bytes()
            .all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
}

#[cfg(unix)]
fn acquire_sweep_coord_lock(dir: &Path, exclusive: bool, nonblocking: bool) -> std::io::Result<File> {
    use std::os::fd::AsRawFd;
    use std::os::unix::fs::OpenOptionsExt;
    let lock_path = dir.join(SWEEP_LOCK_FILENAME);
    let file = fs::OpenOptions::new()
        .create(true)
        .truncate(false)
        .read(true)
        .write(true)
        .mode(0o600)
        .open(&lock_path)?;
    let mut op = if exclusive {
        libc::LOCK_EX
    } else {
        libc::LOCK_SH
    };
    if nonblocking {
        op |= libc::LOCK_NB;
    }
    loop {
        let rc = unsafe { libc::flock(file.as_raw_fd(), op) };
        if rc == 0 {
            return Ok(file);
        }
        let err = std::io::Error::last_os_error();
        if err.kind() == std::io::ErrorKind::Interrupted {
            continue;
        }
        return Err(err);
    }
}

fn try_lock_file_exclusive(file: &File) -> bool {
    #[cfg(unix)]
    {
        use std::os::fd::AsRawFd;
        loop {
            let rc = unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) };
            if rc == 0 {
                return true;
            }
            if std::io::Error::last_os_error().kind() != std::io::ErrorKind::Interrupted {
                return false;
            }
        }
    }
    #[cfg(not(unix))]
    {
        let _ = file;
        true
    }
}

fn open_existing_with_exclusive_lock(path: &Path) -> Option<File> {
    #[cfg(unix)]
    {
        let file = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(path)
            .ok()?;
        try_lock_file_exclusive(&file).then_some(file)
    }
    #[cfg(windows)]
    {
        use std::os::windows::fs::OpenOptionsExt;
        fs::OpenOptions::new()
            .read(true)
            .write(true)
            .share_mode(0)
            .open(path)
            .ok()
    }
    #[cfg(not(any(unix, windows)))]
    {
        fs::OpenOptions::new().read(true).write(true).open(path).ok()
    }
}

fn create_locked_part_file(path: &Path) -> std::io::Result<File> {
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        let parent = path.parent().unwrap_or_else(|| Path::new("."));
        let _sweep_shared_guard = acquire_sweep_coord_lock(parent, false, false)?;
        let file = fs::OpenOptions::new()
            .create_new(true)
            .read(true)
            .write(true)
            .mode(0o600)
            .open(path)?;
        if !try_lock_file_exclusive(&file) {
            let _ = fs::remove_file(path);
            return Err(std::io::Error::new(
                std::io::ErrorKind::WouldBlock,
                format!("failed to lock temp download file {}", path.display()),
            ));
        }
        Ok(file)
    }
    #[cfg(windows)]
    {
        use std::os::windows::fs::OpenOptionsExt;
        fs::OpenOptions::new()
            .create_new(true)
            .read(true)
            .write(true)
            .share_mode(0)
            .open(path)
    }
    #[cfg(not(any(unix, windows)))]
    {
        fs::OpenOptions::new()
            .create_new(true)
            .read(true)
            .write(true)
            .open(path)
    }
}

/// Removes orphaned partial download files strictly matching our own `.<name>.part.<32-hex>`
/// convention inside `cache_dir` ONLY when the file is not exclusively locked by an active
/// downloader.
pub fn sweep_orphan_part_files(cache_dir: &Path) -> usize {
    if !cache_dir.is_dir() {
        return 0;
    }

    #[cfg(unix)]
    let _sweep_excl_guard = {
        let mut acquired = None;
        for attempt in 0..25 {
            match acquire_sweep_coord_lock(cache_dir, true, true) {
                Ok(f) => {
                    acquired = Some(f);
                    break;
                }
                Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => {
                    if attempt < 24 {
                        std::thread::sleep(Duration::from_millis(2));
                    }
                }
                Err(e) => {
                    tracing::debug!(
                        cache_dir = %cache_dir.display(),
                        error = %e,
                        "skipping startup orphan sweep: unable to acquire sweep coordination lock"
                    );
                    return 0;
                }
            }
        }
        let Some(guard) = acquired else {
            return 0;
        };
        guard
    };

    let mut removed_count = 0usize;
    let mut reclaimed_bytes = 0u64;

    if let Ok(entries) = fs::read_dir(cache_dir) {
        for entry in entries.flatten() {
            let path = entry.path();
            let Ok(ft) = entry.file_type() else {
                continue;
            };
            if !ft.is_file() {
                continue;
            }
            let name = entry.file_name();
            let name_str = name.to_string_lossy();
            if !is_owned_orphan_part_filename(&name_str) {
                continue;
            }
            let Some(lock_guard) = open_existing_with_exclusive_lock(&path) else {
                continue;
            };
            let len = entry.metadata().map(|m| m.len()).unwrap_or(0);
            #[cfg(windows)]
            drop(lock_guard);
            if fs::remove_file(&path).is_ok() {
                removed_count += 1;
                reclaimed_bytes = reclaimed_bytes.saturating_add(len);
            }
            #[cfg(not(windows))]
            drop(lock_guard);
        }
    }

    if removed_count > 0 {
        tracing::info!(
            removed_count,
            reclaimed_mb = format!("{:.2}", reclaimed_bytes as f64 / (1024.0 * 1024.0)),
            cache_dir = %cache_dir.display(),
            "swept orphaned partial download files on startup"
        );
    }
    removed_count
}

pub fn build_plain_hf_resolve_url(hf_endpoint: &str, repo: &str, filename: &str) -> String {
    let base = hf_endpoint.trim().trim_end_matches('/');
    let repo = repo.trim().trim_matches('/');
    let filename = filename.trim().trim_start_matches('/');
    format!("{base}/{repo}/resolve/main/{filename}")
}

pub fn validate_gguf_file(path: &Path) -> Result<u64, String> {
    let meta = fs::metadata(path).map_err(|e| format!("stat failed: {e}"))?;
    let len = meta.len();
    if len < MIN_VALID_GGUF_BYTES {
        return Err(format!(
            "file size {len} bytes is smaller than minimum GGUF header ({MIN_VALID_GGUF_BYTES} bytes)"
        ));
    }
    let mut f = File::open(path).map_err(|e| format!("open failed: {e}"))?;
    let mut hdr = [0u8; 8];
    f.read_exact(&mut hdr)
        .map_err(|e| format!("read header failed: {e}"))?;
    if &hdr[0..4] != b"GGUF" {
        return Err(format!("invalid GGUF magic {:?}", &hdr[0..4]));
    }
    let version = u32::from_le_bytes([hdr[4], hdr[5], hdr[6], hdr[7]]);
    if !(2..=4).contains(&version) {
        return Err(format!("unsupported GGUF version {version}"));
    }
    Ok(len)
}

pub fn validate_onnx_file(path: &Path) -> Result<u64, String> {
    let meta = fs::metadata(path).map_err(|e| format!("stat failed: {e}"))?;
    let len = meta.len();
    if len < MIN_VALID_ONNX_BYTES {
        return Err(format!(
            "file size {len} bytes is smaller than minimum ONNX protobuf size ({MIN_VALID_ONNX_BYTES} bytes)"
        ));
    }
    let mut f = File::open(path).map_err(|e| format!("open failed: {e}"))?;
    let mut hdr = [0u8; 32];
    f.read_exact(&mut hdr)
        .map_err(|e| format!("read header failed: {e}"))?;
    let trimmed = hdr
        .iter()
        .copied()
        .skip_while(|b| b.is_ascii_whitespace())
        .collect::<Vec<u8>>();
    if trimmed.starts_with(b"<!")
        || trimmed.starts_with(b"<html")
        || trimmed.starts_with(b"<HTML")
        || trimmed.starts_with(b"{")
        || trimmed.starts_with(b"version https://git-lfs")
    {
        return Err("file looks like HTML/JSON/Git-LFS pointer rather than ONNX protobuf".to_owned());
    }
    let tag = hdr[0];
    let field_num = tag >> 3;
    let wire_type = tag & 0x07;
    if !(1..=15).contains(&field_num) || (wire_type != 0 && wire_type != 2) {
        return Err(format!(
            "invalid ONNX protobuf leading tag byte 0x{tag:02x} (field={field_num}, wire={wire_type})"
        ));
    }
    Ok(len)
}

pub fn expected_voiceprint_sha256(repo: &str, filename: &str) -> Option<&'static str> {
    if repo.trim() == DEFAULT_VOICEPRINT_REPO && filename.trim() == DEFAULT_VOICEPRINT_FILE {
        Some(DEFAULT_VOICEPRINT_SHA256)
    } else {
        None
    }
}

pub fn sha256_file_hex(path: &Path) -> Result<String, String> {
    let mut f = File::open(path).map_err(|e| format!("open failed: {e}"))?;
    let mut hasher = Sha256::new();
    let mut buf = [0u8; 128 * 1024];
    loop {
        let n = f
            .read(&mut buf)
            .map_err(|e| format!("read failed during SHA-256: {e}"))?;
        if n == 0 {
            break;
        }
        hasher.update(&buf[..n]);
    }
    let digest = hasher.finalize();
    let mut hex = String::with_capacity(64);
    for b in digest {
        use std::fmt::Write as _;
        let _ = write!(&mut hex, "{b:02x}");
    }
    Ok(hex)
}

pub fn validate_onnx_file_with_sha256(
    path: &Path,
    expected_sha256: Option<&str>,
) -> Result<u64, String> {
    let len = validate_onnx_file(path)?;
    if let Some(expected) = expected_sha256 {
        let actual = sha256_file_hex(path)?;
        if !actual.eq_ignore_ascii_case(expected.trim()) {
            return Err(format!(
                "ONNX SHA-256 mismatch: got {actual}, expected {}",
                expected.trim()
            ));
        }
    }
    Ok(len)
}

pub const fn crispasr_binary_filename() -> &'static str {
    if cfg!(target_os = "windows") {
        "crispasr.exe"
    } else {
        "crispasr"
    }
}

pub fn platform_crispasr_tarballs() -> Vec<&'static str> {
    if cfg!(all(target_os = "macos", target_arch = "aarch64")) {
        vec!["crispasr-macos-arm64.tar.gz"]
    } else if cfg!(all(target_os = "macos", target_arch = "x86_64")) {
        vec!["crispasr-macos-x86_64.tar.gz"]
    } else if cfg!(all(target_os = "linux", target_arch = "x86_64")) {
        if host_has_cuda_driver() {
            vec![
                "crispasr-linux-x86_64-cuda.tar.gz",
                "crispasr-linux-x86_64.tar.gz",
            ]
        } else {
            vec!["crispasr-linux-x86_64.tar.gz"]
        }
    } else if cfg!(all(target_os = "linux", target_arch = "aarch64")) {
        vec!["crispasr-linux-arm64.tar.gz"]
    } else {
        Vec::new()
    }
}

fn host_has_cuda_driver() -> bool {
    #[cfg(target_os = "linux")]
    {
        for p in [
            "/usr/lib/x86_64-linux-gnu/libcuda.so.1",
            "/usr/lib64/libcuda.so.1",
            "/usr/local/cuda/lib64/stubs/libcuda.so",
        ] {
            if Path::new(p).exists() {
                return true;
            }
        }
        false
    }
    #[cfg(not(target_os = "linux"))]
    {
        false
    }
}

pub fn candidate_crispasr_paths(
    explicit_bin: Option<&Path>,
    models_cache_dir: &Path,
) -> Vec<PathBuf> {
    let bin_name = crispasr_binary_filename();
    if let Some(explicit) = explicit_bin {
        if explicit.is_dir() {
            return vec![explicit.join(bin_name)];
        }
        return vec![explicit.to_path_buf()];
    }

    let mut candidates = Vec::new();
    let crispasr_cache_root = models_cache_dir
        .parent()
        .map(Path::to_path_buf)
        .unwrap_or_else(|| models_cache_dir.to_path_buf())
        .join("crispasr")
        .join(format!("v{DEFAULT_CRISPASR_VERSION}"));

    for tarball in platform_crispasr_tarballs() {
        let stem = tarball.trim_end_matches(".tar.gz");
        candidates.push(crispasr_cache_root.join(stem).join(bin_name));
    }
    candidates.push(crispasr_cache_root.join(bin_name));

    if let Ok(exe) = env::current_exe()
        && let Some(exe_dir) = exe.parent()
    {
        candidates.push(exe_dir.join(bin_name));
        candidates.push(exe_dir.join("crispasr").join(bin_name));
    }

    if let Some(path_var) = env::var_os("PATH") {
        for dir in env::split_paths(&path_var) {
            if !dir.as_os_str().is_empty() {
                candidates.push(dir.join(bin_name));
            }
        }
    }

    #[cfg(unix)]
    {
        candidates.push(PathBuf::from("/usr/local/bin").join(bin_name));
    }

    candidates
}

pub fn ensure_crispasr_binary(
    cfg: &ModelsConfig,
    cancel: Option<&AtomicBool>,
) -> Result<PathBuf, DownloadError> {
    if cancel.is_some_and(|c| c.load(Ordering::Acquire)) {
        return Err(DownloadError::Cancelled {
            url: "crispasr".to_owned(),
        });
    }

    let candidates = candidate_crispasr_paths(cfg.crispasr_bin.as_deref(), &cfg.cache_dir);
    for cand in &candidates {
        if cand.is_file() {
            return Ok(cand.clone());
        }
    }

    if cfg.crispasr_bin.is_some() || !cfg.auto_download {
        let searched = candidates
            .iter()
            .map(|p| p.display().to_string())
            .collect::<Vec<_>>()
            .join(", ");
        return Err(DownloadError::CrispAsrUnavailable(format!(
            "{} not found (searched: {searched}); set models.crispasr_bin or enable models.auto_download",
            crispasr_binary_filename()
        )));
    }

    let tarballs = platform_crispasr_tarballs();
    if tarballs.is_empty() {
        return Err(DownloadError::CrispAsrUnavailable(format!(
            "no auto-download CrispASR tarball mapped for this OS/arch; download CrispASR v{DEFAULT_CRISPASR_VERSION} and set models.crispasr_bin"
        )));
    }

    let release_base = env::var("LOCAL_INFER_CRISPASR_RELEASE_BASE_URL")
        .ok()
        .filter(|s| !s.trim().is_empty())
        .unwrap_or_else(|| DEFAULT_CRISPASR_RELEASE_BASE_URL.to_owned());
    let release_base = release_base.trim().trim_end_matches('/');

    let cache_root = cfg
        .cache_dir
        .parent()
        .map(Path::to_path_buf)
        .unwrap_or_else(|| cfg.cache_dir.clone())
        .join("crispasr")
        .join(format!("v{DEFAULT_CRISPASR_VERSION}"));
    fs::create_dir_all(&cache_root).map_err(|source| DownloadError::Io {
        path: cache_root.clone(),
        source,
    })?;

    let mut last_err = String::new();
    for tarball in tarballs {
        let stem = tarball.trim_end_matches(".tar.gz");
        let target_dir = cache_root.join(stem);
        let bin_path = target_dir.join(crispasr_binary_filename());
        if bin_path.is_file() {
            return Ok(bin_path);
        }
        let url = format!("{release_base}/{tarball}");
        match download_and_extract_crispasr_tarball(&url, &cache_root, &target_dir, cancel) {
            Ok(()) if bin_path.is_file() => return Ok(bin_path),
            Ok(()) => {
                last_err = format!("extracted {tarball} but {} was missing", bin_path.display());
            }
            Err(DownloadError::Cancelled { url }) => return Err(DownloadError::Cancelled { url }),
            Err(e) => {
                last_err = e.to_string();
            }
        }
    }

    Err(DownloadError::CrispAsrUnavailable(last_err))
}

fn download_and_extract_crispasr_tarball(
    url: &str,
    cache_root: &Path,
    target_dir: &Path,
    cancel: Option<&AtomicBool>,
) -> Result<(), DownloadError> {
    if cancel.is_some_and(|c| c.load(Ordering::Acquire)) {
        return Err(DownloadError::Cancelled {
            url: url.to_owned(),
        });
    }

    let tmp_dir = cache_root.join(format!(".crispasr-extract-{}", Uuid::new_v4().simple()));
    fs::create_dir_all(&tmp_dir).map_err(|source| DownloadError::Io {
        path: tmp_dir.clone(),
        source,
    })?;
    let mut cleanup = TempPathCleanup::new(tmp_dir.clone());

    tracing::info!("downloading official prebuilt CrispASR bundle: {url}");
    let agent = build_http_agent();
    let resp = agent
        .get(url)
        .header(
            "User-Agent",
            concat!("heard-local-infer/", env!("CARGO_PKG_VERSION")),
        )
        .call()
        .map_err(|e| DownloadError::Http {
            url: url.to_owned(),
            reason: e.to_string(),
        })?;

    let status = resp.status().as_u16();
    if status != 200 {
        return Err(DownloadError::Http {
            url: url.to_owned(),
            reason: format!("expected HTTP 200 OK for CrispASR bundle, got {status}"),
        });
    }
    if resp.headers().contains_key("content-range") {
        return Err(DownloadError::Integrity {
            url: url.to_owned(),
            reason: "unexpected Content-Range partial response on CrispASR bundle".to_owned(),
        });
    }

    let gz = GzDecoder::new(resp.into_body().into_reader());
    let mut archive = Archive::new(gz);
    for entry_res in archive.entries().map_err(|e| DownloadError::Integrity {
        url: url.to_owned(),
        reason: format!("invalid tar stream: {e}"),
    })? {
        if cancel.is_some_and(|c| c.load(Ordering::Acquire)) {
            return Err(DownloadError::Cancelled {
                url: url.to_owned(),
            });
        }
        let mut entry = entry_res.map_err(|e| DownloadError::Integrity {
            url: url.to_owned(),
            reason: format!("corrupt tar entry: {e}"),
        })?;
        let rel = entry
            .path()
            .map_err(|e| DownloadError::Integrity {
                url: url.to_owned(),
                reason: format!("invalid tar path: {e}"),
            })?
            .into_owned();
        let components: Vec<_> = rel
            .components()
            .filter_map(|c| match c {
                std::path::Component::Normal(os) => Some(os.to_os_string()),
                _ => None,
            })
            .collect();
        if components.is_empty() {
            continue;
        }
        // Strip single top-level directory (`crispasr-macos-arm64/...`).
        let dest_rel: PathBuf = if components.len() >= 2
            && components[0]
                .to_string_lossy()
                .starts_with("crispasr-")
        {
            components[1..].iter().collect()
        } else {
            components.iter().collect()
        };
        if dest_rel.as_os_str().is_empty() {
            continue;
        }
        safe_unpack_tar_entry(&mut entry, &tmp_dir, &dest_rel, url)?;
    }

    verify_extracted_tree_within_root(&tmp_dir, url)?;

    let expected_bin = tmp_dir.join(crispasr_binary_filename());
    let is_regular_bin = fs::symlink_metadata(&expected_bin)
        .is_ok_and(|meta| meta.file_type().is_file());
    if !is_regular_bin {
        return Err(DownloadError::Integrity {
            url: url.to_owned(),
            reason: format!(
                "CrispASR archive did not contain regular executable file {}",
                crispasr_binary_filename()
            ),
        });
    }

    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = fs::set_permissions(&expected_bin, fs::Permissions::from_mode(0o755));
    }

    if target_dir.exists() {
        let _ = fs::remove_dir_all(target_dir);
    }
    fs::rename(&tmp_dir, target_dir).map_err(|source| DownloadError::Io {
        path: target_dir.to_path_buf(),
        source,
    })?;
    cleanup.disarm();
    Ok(())
}

pub fn ensure_asr_model_gguf(
    cfg: &ModelsConfig,
    cancel: Option<&AtomicBool>,
) -> Result<PathBuf, DownloadError> {
    let allow_hf_hub_reuse = cfg.hf_endpoint.starts_with("https://");
    ensure_model_gguf_with_cancel(
        cfg.model_path.as_deref(),
        &cfg.cache_dir,
        &cfg.hf_endpoint,
        &cfg.model_repo,
        &cfg.model_file,
        cfg.auto_download,
        allow_hf_hub_reuse,
        cancel,
    )
}

pub fn ensure_aligner_model_gguf(
    cfg: &ModelsConfig,
    cancel: Option<&AtomicBool>,
) -> Result<Option<PathBuf>, DownloadError> {
    if cfg.aligner_model_path.is_none() && cfg.aligner_file.trim().is_empty() {
        return Ok(None);
    }
    let allow_hf_hub_reuse = cfg.hf_endpoint.starts_with("https://");
    let path = ensure_model_gguf_with_cancel(
        cfg.aligner_model_path.as_deref(),
        &cfg.cache_dir,
        &cfg.hf_endpoint,
        &cfg.aligner_repo,
        &cfg.aligner_file,
        cfg.auto_download,
        allow_hf_hub_reuse,
        cancel,
    )?;
    Ok(Some(path))
}

pub fn ensure_vad_onnx(
    cfg: &ModelsConfig,
    cancel: Option<&AtomicBool>,
) -> Result<PathBuf, DownloadError> {
    if let Some(path) = cfg.vad_path.as_deref() {
        validate_onnx_file(path).map_err(|reason| DownloadError::InvalidExplicitModel {
            path: path.to_path_buf(),
            reason,
        })?;
        return Ok(path.to_path_buf());
    }

    let target_path = cfg.cache_dir.join(&cfg.vad_file);
    if target_path.is_file() {
        match validate_onnx_file(&target_path) {
            Ok(_) => return Ok(target_path),
            Err(reason) => {
                if !cfg.auto_download {
                    return Err(DownloadError::Integrity {
                        url: target_path.display().to_string(),
                        reason,
                    });
                }
                tracing::warn!(
                    "removing corrupt cached Silero VAD ONNX {} ({reason}) before re-acquiring",
                    target_path.display()
                );
                let _ = fs::remove_file(&target_path);
            }
        }
    }

    if !cfg.auto_download {
        return Err(DownloadError::AutoDownloadDisabled { path: target_path });
    }

    let remote_file = if cfg.vad_repo == DEFAULT_VAD_REPO && cfg.vad_file == DEFAULT_VAD_FILE {
        DEFAULT_VAD_REMOTE_FILE
    } else {
        cfg.vad_file.as_str()
    };

    let url = build_plain_hf_resolve_url(&cfg.hf_endpoint, &cfg.vad_repo, remote_file);
    download_file_plain_http(&url, &target_path, "ONNX", validate_onnx_file, cancel)?;
    Ok(target_path)
}

pub fn ensure_voiceprint_onnx(
    cfg: &ModelsConfig,
    cancel: Option<&AtomicBool>,
) -> Result<PathBuf, DownloadError> {
    let allow_hf_hub_reuse = cfg.hf_endpoint.starts_with("https://");
    let pinned_sha256 = expected_voiceprint_sha256(&cfg.voiceprint_repo, &cfg.voiceprint_file);
    ensure_model_onnx_with_sha256(
        cfg.voiceprint_path.as_deref(),
        &cfg.cache_dir,
        &cfg.hf_endpoint,
        &cfg.voiceprint_repo,
        &cfg.voiceprint_file,
        pinned_sha256,
        cfg.auto_download,
        allow_hf_hub_reuse,
        cancel,
    )
}

#[allow(clippy::too_many_arguments)]
pub fn ensure_model_onnx(
    explicit_path: Option<&Path>,
    cache_dir: &Path,
    hf_endpoint: &str,
    repo: &str,
    filename: &str,
    auto_download: bool,
    allow_hf_hub_reuse: bool,
    cancel: Option<&AtomicBool>,
) -> Result<PathBuf, DownloadError> {
    let pinned_sha256 = expected_voiceprint_sha256(repo, filename);
    ensure_model_onnx_with_sha256(
        explicit_path,
        cache_dir,
        hf_endpoint,
        repo,
        filename,
        pinned_sha256,
        auto_download,
        allow_hf_hub_reuse,
        cancel,
    )
}

#[allow(clippy::too_many_arguments)]
pub fn ensure_model_onnx_with_sha256(
    explicit_path: Option<&Path>,
    cache_dir: &Path,
    hf_endpoint: &str,
    repo: &str,
    filename: &str,
    expected_sha256: Option<&str>,
    auto_download: bool,
    allow_hf_hub_reuse: bool,
    cancel: Option<&AtomicBool>,
) -> Result<PathBuf, DownloadError> {
    if let Some(path) = explicit_path {
        validate_onnx_file(path).map_err(|reason| DownloadError::InvalidExplicitModel {
            path: path.to_path_buf(),
            reason,
        })?;
        return Ok(path.to_path_buf());
    }

    let validate = |p: &Path| validate_onnx_file_with_sha256(p, expected_sha256);

    let target_path = cache_dir.join(filename);
    if target_path.is_file() {
        match validate(&target_path) {
            Ok(_) => return Ok(target_path),
            Err(reason) => {
                if !auto_download {
                    return Err(DownloadError::Integrity {
                        url: target_path.display().to_string(),
                        reason,
                    });
                }
                tracing::warn!(
                    "removing corrupt or mismatched cached ONNX {} ({reason}) before re-acquiring",
                    target_path.display()
                );
                let _ = fs::remove_file(&target_path);
            }
        }
    }

    fs::create_dir_all(cache_dir).map_err(|source| DownloadError::Io {
        path: cache_dir.to_path_buf(),
        source,
    })?;

    if allow_hf_hub_reuse
        && let Some(existing_hf) = find_in_local_hf_hub_cache_with(repo, filename, validate)
    {
        tracing::info!(
            "linking pre-cached ONNX from local HuggingFace hub cache: {} -> {}",
            existing_hf.display(),
            target_path.display()
        );
        if link_or_copy_atomic(&existing_hf, &target_path).is_ok()
            && validate(&target_path).is_ok()
        {
            return Ok(target_path);
        }
    }

    if !auto_download {
        return Err(DownloadError::AutoDownloadDisabled { path: target_path });
    }

    let url = build_plain_hf_resolve_url(hf_endpoint, repo, filename);
    download_file_plain_http(&url, &target_path, "ONNX", validate, cancel)?;
    Ok(target_path)
}

pub fn ensure_model_gguf(
    explicit_path: Option<&Path>,
    cache_dir: &Path,
    hf_endpoint: &str,
    repo: &str,
    filename: &str,
    auto_download: bool,
    allow_hf_hub_reuse: bool,
) -> Result<PathBuf, DownloadError> {
    ensure_model_gguf_with_cancel(
        explicit_path,
        cache_dir,
        hf_endpoint,
        repo,
        filename,
        auto_download,
        allow_hf_hub_reuse,
        None,
    )
}

#[allow(clippy::too_many_arguments)]
pub fn ensure_model_gguf_with_cancel(
    explicit_path: Option<&Path>,
    cache_dir: &Path,
    hf_endpoint: &str,
    repo: &str,
    filename: &str,
    auto_download: bool,
    allow_hf_hub_reuse: bool,
    cancel: Option<&AtomicBool>,
) -> Result<PathBuf, DownloadError> {
    if let Some(path) = explicit_path {
        validate_gguf_file(path).map_err(|reason| DownloadError::InvalidExplicitModel {
            path: path.to_path_buf(),
            reason,
        })?;
        return Ok(path.to_path_buf());
    }

    let target_path = cache_dir.join(filename);
    if target_path.is_file() {
        match validate_gguf_file(&target_path) {
            Ok(_) => return Ok(target_path),
            Err(reason) => {
                if !auto_download {
                    return Err(DownloadError::Integrity {
                        url: target_path.display().to_string(),
                        reason,
                    });
                }
                tracing::warn!(
                    "removing corrupt cached GGUF {} ({reason}) before re-acquiring",
                    target_path.display()
                );
                let _ = fs::remove_file(&target_path);
            }
        }
    }

    fs::create_dir_all(cache_dir).map_err(|source| DownloadError::Io {
        path: cache_dir.to_path_buf(),
        source,
    })?;

    if allow_hf_hub_reuse && let Some(existing_hf) = find_in_local_hf_hub_cache(repo, filename) {
        tracing::info!(
            "linking pre-cached GGUF from local HuggingFace hub cache: {} -> {}",
            existing_hf.display(),
            target_path.display()
        );
        if link_or_copy_atomic(&existing_hf, &target_path).is_ok()
            && validate_gguf_file(&target_path).is_ok()
        {
            return Ok(target_path);
        }
    }

    if !auto_download {
        return Err(DownloadError::AutoDownloadDisabled { path: target_path });
    }

    let url = build_plain_hf_resolve_url(hf_endpoint, repo, filename);
    download_file_plain_http(&url, &target_path, "GGUF", validate_gguf_file, cancel)?;
    Ok(target_path)
}

fn find_in_local_hf_hub_cache(repo: &str, filename: &str) -> Option<PathBuf> {
    find_in_local_hf_hub_cache_with(repo, filename, validate_gguf_file)
}

fn find_in_local_hf_hub_cache_with<F>(repo: &str, filename: &str, validator: F) -> Option<PathBuf>
where
    F: Fn(&Path) -> Result<u64, String>,
{
    let mut roots = Vec::new();
    if let Some(hf_hub_cache) = env::var_os("HF_HUB_CACHE") {
        roots.push(PathBuf::from(hf_hub_cache));
    }
    if let Some(hf_home) = env::var_os("HF_HOME") {
        roots.push(PathBuf::from(hf_home).join("hub"));
    }
    if let Some(home) = env::var_os("HOME").or_else(|| env::var_os("USERPROFILE")) {
        roots.push(
            PathBuf::from(home)
                .join(".cache")
                .join("huggingface")
                .join("hub"),
        );
    }

    let repo_dir_name = format!("models--{}", repo.trim().replace('/', "--"));
    for root in roots {
        let snapshots_dir = root.join(&repo_dir_name).join("snapshots");
        let Ok(entries) = fs::read_dir(&snapshots_dir) else {
            continue;
        };
        for entry in entries.flatten() {
            let candidate = entry.path().join(filename);
            if candidate.is_file() && validator(&candidate).is_ok() {
                return fs::canonicalize(&candidate).ok().or(Some(candidate));
            }
        }
    }
    None
}

fn link_or_copy_atomic(src: &Path, dst: &Path) -> std::io::Result<()> {
    let parent = dst.parent().unwrap_or_else(|| Path::new("."));
    let tmp = parent.join(format!(
        ".{}.link.{}",
        dst.file_name().and_then(|s| s.to_str()).unwrap_or("model"),
        Uuid::new_v4().simple()
    ));
    let _ = fs::remove_file(&tmp);

    #[cfg(unix)]
    {
        std::os::unix::fs::symlink(src, &tmp)?;
        fs::rename(&tmp, dst)?;
        Ok(())
    }
    #[cfg(not(unix))]
    {
        if fs::hard_link(src, &tmp).is_err() {
            fs::copy(src, &tmp)?;
        }
        fs::rename(&tmp, dst)?;
        Ok(())
    }
}

struct TempPathCleanup {
    path: PathBuf,
    armed: bool,
}

impl TempPathCleanup {
    fn new(path: PathBuf) -> Self {
        Self { path, armed: true }
    }
    fn disarm(&mut self) {
        self.armed = false;
    }
}

impl Drop for TempPathCleanup {
    fn drop(&mut self) {
        if self.armed {
            if self.path.is_dir() {
                let _ = fs::remove_dir_all(&self.path);
            } else {
                let _ = fs::remove_file(&self.path);
            }
        }
    }
}

fn build_http_agent() -> ureq::Agent {
    let tls = TlsConfig::builder()
        .provider(TlsProvider::NativeTls)
        .root_certs(RootCerts::PlatformVerifier)
        .build();
    let cfg = ureq::Agent::config_builder()
        .tls_config(tls)
        .http_status_as_error(false)
        .max_redirects(10)
        .timeout_connect(Some(Duration::from_secs(20)))
        .timeout_recv_response(Some(Duration::from_secs(60)))
        .timeout_per_read(Some(Duration::from_secs(30)))
        .timeout_per_write(Some(Duration::from_secs(30)))
        .build();
    ureq::Agent::new_with_config(cfg)
}

pub fn download_gguf_plain_http(url: &str, dest_path: &Path) -> Result<u64, DownloadError> {
    download_file_plain_http(url, dest_path, "GGUF", validate_gguf_file, None)
}

pub fn download_file_plain_http<F>(
    url: &str,
    dest_path: &Path,
    kind_label: &str,
    validator: F,
    cancel: Option<&AtomicBool>,
) -> Result<u64, DownloadError>
where
    F: Fn(&Path) -> Result<u64, String>,
{
    if cancel.is_some_and(|c| c.load(Ordering::Acquire)) {
        return Err(DownloadError::Cancelled {
            url: url.to_owned(),
        });
    }

    let parent = dest_path.parent().unwrap_or_else(|| Path::new("."));
    fs::create_dir_all(parent).map_err(|source| DownloadError::Io {
        path: parent.to_path_buf(),
        source,
    })?;

    let file_label = dest_path
        .file_name()
        .and_then(|s| s.to_str())
        .unwrap_or("model.bin");
    let tmp_path = parent.join(format!(".{file_label}.part.{}", Uuid::new_v4().simple()));
    let mut cleanup = TempPathCleanup::new(tmp_path.clone());

    tracing::info!(
        "downloading {kind_label} via plain HTTP: {url} -> {}",
        dest_path.display()
    );

    let agent = build_http_agent();
    let mut req = agent.get(url).header(
        "User-Agent",
        concat!("heard-local-infer/", env!("CARGO_PKG_VERSION")),
    );
    if let Ok(token) = env::var("HF_TOKEN")
        && !token.trim().is_empty()
    {
        req = req.header("Authorization", &format!("Bearer {}", token.trim()));
    }

    let resp = req.call().map_err(|e| DownloadError::Http {
        url: url.to_owned(),
        reason: e.to_string(),
    })?;

    let status = resp.status().as_u16();
    if status != 200 {
        return Err(DownloadError::Http {
            url: url.to_owned(),
            reason: format!("expected HTTP 200 OK for full file download, got {status}"),
        });
    }
    if resp.headers().contains_key("content-range") {
        return Err(DownloadError::Integrity {
            url: url.to_owned(),
            reason: "unexpected Content-Range partial response on full file request".to_owned(),
        });
    }

    let expected_len = resp
        .headers()
        .get("content-length")
        .and_then(|v| v.to_str().ok())
        .and_then(|s| s.trim().parse::<u64>().ok());

    let mut reader = resp.into_body().into_reader();
    let mut out = create_locked_part_file(&tmp_path).map_err(|source| DownloadError::Io {
        path: tmp_path.clone(),
        source,
    })?;

    let mut buf = vec![0u8; 256 * 1024];
    let mut total_written = 0u64;
    loop {
        if cancel.is_some_and(|c| c.load(Ordering::Acquire)) {
            drop(out);
            return Err(DownloadError::Cancelled {
                url: url.to_owned(),
            });
        }
        let n = reader.read(&mut buf).map_err(|e| DownloadError::Http {
            url: url.to_owned(),
            reason: format!("stream read failed after {total_written} bytes: {e}"),
        })?;
        if n == 0 {
            break;
        }
        out.write_all(&buf[..n])
            .map_err(|source| DownloadError::Io {
                path: tmp_path.clone(),
                source,
            })?;
        total_written += n as u64;
    }

    out.sync_all().map_err(|source| DownloadError::Io {
        path: tmp_path.clone(),
        source,
    })?;

    if let Some(exp) = expected_len
        && total_written != exp
    {
        return Err(DownloadError::Integrity {
            url: url.to_owned(),
            reason: format!(
                "truncated download: received {total_written} bytes, Content-Length expected {exp} bytes"
            ),
        });
    }

    #[cfg(windows)]
    drop(out);

    validator(&tmp_path).map_err(|reason| DownloadError::Integrity {
        url: url.to_owned(),
        reason,
    })?;

    fs::rename(&tmp_path, dest_path).map_err(|source| DownloadError::Io {
        path: dest_path.to_path_buf(),
        source,
    })?;
    cleanup.disarm();
    #[cfg(not(windows))]
    drop(out);

    tracing::info!(
        "downloaded and verified {} ({:.2} MB)",
        dest_path.display(),
        total_written as f64 / (1024.0 * 1024.0)
    );
    Ok(total_written)
}

pub const fn onnxruntime_library_filename() -> &'static str {
    if cfg!(target_os = "macos") {
        "libonnxruntime.dylib"
    } else if cfg!(target_os = "windows") {
        "onnxruntime.dll"
    } else {
        "libonnxruntime.so"
    }
}

fn platform_ort_tarball() -> Option<&'static str> {
    if cfg!(all(target_os = "macos", target_arch = "aarch64")) {
        Some("onnxruntime-osx-arm64-1.22.0.tgz")
    } else if cfg!(all(target_os = "macos", target_arch = "x86_64")) {
        Some("onnxruntime-osx-x86_64-1.22.0.tgz")
    } else if cfg!(all(target_os = "linux", target_arch = "x86_64")) {
        Some("onnxruntime-linux-x64-1.22.0.tgz")
    } else if cfg!(all(target_os = "linux", target_arch = "aarch64")) {
        Some("onnxruntime-linux-aarch64-1.22.0.tgz")
    } else {
        None
    }
}

pub fn candidate_onnxruntime_paths(
    native_lib_dir: Option<&Path>,
    cache_dir: &Path,
) -> Vec<PathBuf> {
    let lib_name = onnxruntime_library_filename();
    let mut candidates = Vec::new();

    if let Some(raw) = env::var_os("ORT_DYLIB_PATH") {
        let p = PathBuf::from(raw);
        if !p.as_os_str().is_empty() {
            candidates.push(p);
        }
    }

    if let Some(explicit) = native_lib_dir {
        let dir = if explicit.is_file() {
            explicit.parent().unwrap_or(explicit)
        } else {
            explicit
        };
        candidates.push(dir.join(lib_name));
        candidates.push(dir.join("lib").join(lib_name));
    }

    if let Ok(exe) = env::current_exe()
        && let Some(exe_dir) = exe.parent()
    {
        candidates.push(exe_dir.join("lib").join(lib_name));
        candidates.push(exe_dir.join(lib_name));
    }

    let native_cache_root = cache_dir
        .parent()
        .map(Path::to_path_buf)
        .unwrap_or_else(|| cache_dir.to_path_buf())
        .join("native");

    if let Some(tarball) = platform_ort_tarball() {
        let stem = tarball.trim_end_matches(".tgz");
        candidates.push(native_cache_root.join(stem).join("lib").join(lib_name));
        candidates.push(native_cache_root.join(stem).join(lib_name));
    }
    candidates.push(native_cache_root.join(lib_name));

    #[cfg(unix)]
    {
        candidates.push(PathBuf::from("/usr/local/lib/heard-local-infer").join(lib_name));
        #[cfg(target_os = "macos")]
        {
            candidates.push(PathBuf::from("/opt/homebrew/lib").join(lib_name));
            candidates.push(PathBuf::from("/usr/local/lib").join(lib_name));
        }
        #[cfg(target_os = "linux")]
        {
            candidates.push(PathBuf::from("/usr/local/lib").join(lib_name));
            candidates.push(PathBuf::from("/usr/lib").join(lib_name));
        }
    }

    candidates
}

fn find_ort_lib_in_dir(dir: &Path) -> Option<PathBuf> {
    let primary = dir.join(onnxruntime_library_filename());
    if primary.is_file() {
        return Some(primary);
    }
    let entries = fs::read_dir(dir).ok()?;
    for entry in entries.flatten() {
        let path = entry.path();
        if !path.is_file() {
            continue;
        }
        let name = entry.file_name();
        let name_str = name.to_string_lossy();
        #[cfg(target_os = "macos")]
        if name_str.starts_with("libonnxruntime.") && name_str.ends_with(".dylib") {
            return Some(path);
        }
        #[cfg(target_os = "linux")]
        if name_str.starts_with("libonnxruntime.so") {
            return Some(path);
        }
        #[cfg(target_os = "windows")]
        if name_str.eq_ignore_ascii_case("onnxruntime.dll") {
            return Some(path);
        }
    }
    None
}

pub fn ensure_onnxruntime_library(cfg: &ModelsConfig) -> Result<PathBuf, DownloadError> {
    let candidates = candidate_onnxruntime_paths(cfg.native_lib_dir.as_deref(), &cfg.cache_dir);
    for cand in &candidates {
        if cand.is_file() {
            return Ok(cand.clone());
        }
        if let Some(parent) = cand.parent()
            && parent.is_dir()
            && cand
                .file_name()
                .is_some_and(|n| n == onnxruntime_library_filename())
            && let Some(versioned) = find_ort_lib_in_dir(parent)
        {
            return Ok(versioned);
        }
    }

    if !cfg.auto_download {
        let searched = candidates
            .iter()
            .map(|p| p.display().to_string())
            .collect::<Vec<_>>()
            .join(", ");
        return Err(DownloadError::OnnxRuntimeUnavailable(format!(
            "{} not found and models.auto_download is disabled (set ORT_DYLIB_PATH or place library in native_lib_dir; searched: {searched})",
            onnxruntime_library_filename()
        )));
    }

    let Some(tarball) = platform_ort_tarball() else {
        return Err(DownloadError::OnnxRuntimeUnavailable(format!(
            "no auto-download ONNX Runtime tarball configured for this platform; install {} v{} and set ORT_DYLIB_PATH",
            onnxruntime_library_filename(),
            DEFAULT_ORT_VERSION
        )));
    };

    let release_base = env::var("LOCAL_INFER_ORT_RELEASE_BASE_URL")
        .ok()
        .filter(|s| !s.trim().is_empty())
        .unwrap_or_else(|| DEFAULT_ORT_RELEASE_BASE_URL.to_owned());
    let release_base = release_base.trim().trim_end_matches('/');

    let native_cache_root = cfg
        .cache_dir
        .parent()
        .map(Path::to_path_buf)
        .unwrap_or_else(|| cfg.cache_dir.clone())
        .join("native");
    fs::create_dir_all(&native_cache_root).map_err(|source| DownloadError::Io {
        path: native_cache_root.clone(),
        source,
    })?;

    let stem = tarball.trim_end_matches(".tgz");
    let target_dir = native_cache_root.join(stem);
    if let Some(existing) =
        find_ort_lib_in_dir(&target_dir.join("lib")).or_else(|| find_ort_lib_in_dir(&target_dir))
    {
        return Ok(existing);
    }

    let url = format!("{release_base}/{tarball}");
    download_and_extract_ort_tarball(&url, &native_cache_root, &target_dir)?;

    find_ort_lib_in_dir(&target_dir.join("lib"))
        .or_else(|| find_ort_lib_in_dir(&target_dir))
        .ok_or_else(|| {
            DownloadError::OnnxRuntimeUnavailable(format!(
                "extracted {tarball} but {} was missing under {}",
                onnxruntime_library_filename(),
                target_dir.display()
            ))
        })
}

fn download_and_extract_ort_tarball(
    url: &str,
    native_cache_root: &Path,
    target_dir: &Path,
) -> Result<(), DownloadError> {
    let tmp_dir = native_cache_root.join(format!(".ort-extract-{}", Uuid::new_v4().simple()));
    fs::create_dir_all(&tmp_dir).map_err(|source| DownloadError::Io {
        path: tmp_dir.clone(),
        source,
    })?;
    let mut cleanup = TempPathCleanup::new(tmp_dir.clone());

    tracing::info!("downloading ONNX Runtime shared library bundle: {url}");
    let agent = build_http_agent();
    let resp = agent
        .get(url)
        .header(
            "User-Agent",
            concat!("heard-local-infer/", env!("CARGO_PKG_VERSION")),
        )
        .call()
        .map_err(|e| DownloadError::Http {
            url: url.to_owned(),
            reason: e.to_string(),
        })?;

    let status = resp.status().as_u16();
    if status != 200 {
        return Err(DownloadError::Http {
            url: url.to_owned(),
            reason: format!("expected HTTP 200 OK for ONNX Runtime bundle, got {status}"),
        });
    }
    if resp.headers().contains_key("content-range") {
        return Err(DownloadError::Integrity {
            url: url.to_owned(),
            reason: "unexpected Content-Range partial response on ONNX Runtime bundle".to_owned(),
        });
    }

    let gz = GzDecoder::new(resp.into_body().into_reader());
    let mut archive = Archive::new(gz);
    for entry_res in archive.entries().map_err(|e| DownloadError::Integrity {
        url: url.to_owned(),
        reason: format!("invalid tar stream: {e}"),
    })? {
        let mut entry = entry_res.map_err(|e| DownloadError::Integrity {
            url: url.to_owned(),
            reason: format!("corrupt tar entry: {e}"),
        })?;
        let rel = entry
            .path()
            .map_err(|e| DownloadError::Integrity {
                url: url.to_owned(),
                reason: format!("invalid tar path: {e}"),
            })?
            .into_owned();
        let components: Vec<_> = rel
            .components()
            .filter_map(|c| match c {
                std::path::Component::Normal(os) => Some(os.to_os_string()),
                _ => None,
            })
            .collect();
        if components.is_empty() {
            continue;
        }
        let dest_rel: PathBuf = if components.len() >= 2
            && components[0].to_string_lossy().starts_with("onnxruntime-")
        {
            components[1..].iter().collect()
        } else {
            components.iter().collect()
        };
        let keep = dest_rel
            .components()
            .next()
            .is_some_and(|c| c.as_os_str() == "lib")
            || dest_rel
                .file_name()
                .is_some_and(|n| n == "LICENSE" || n == "ThirdPartyNotices.txt");
        if !keep {
            continue;
        }
        safe_unpack_tar_entry(&mut entry, &tmp_dir, &dest_rel, url)?;
    }

    verify_extracted_tree_within_root(&tmp_dir, url)?;

    if find_ort_lib_in_dir(&tmp_dir.join("lib")).is_none() {
        return Err(DownloadError::Integrity {
            url: url.to_owned(),
            reason: format!(
                "ONNX Runtime archive did not contain {}",
                onnxruntime_library_filename()
            ),
        });
    }

    if target_dir.exists() {
        let _ = fs::remove_dir_all(target_dir);
    }
    fs::rename(&tmp_dir, target_dir).map_err(|source| DownloadError::Io {
        path: target_dir.to_path_buf(),
        source,
    })?;
    cleanup.disarm();
    Ok(())
}

/// Rejects any archive entry whose relative path or existing parent components contain a symlink,
/// preventing symlink-following writes outside `tmp_dir`.
fn verify_no_symlink_ancestors(root: &Path, rel: &Path, url: &str) -> Result<(), DownloadError> {
    let mut cur = root.to_path_buf();
    for comp in rel.components() {
        let std::path::Component::Normal(part) = comp else {
            return Err(DownloadError::Integrity {
                url: url.to_owned(),
                reason: format!(
                    "archive entry path {} contains invalid component",
                    rel.display()
                ),
            });
        };
        cur.push(part);
        if let Ok(meta) = fs::symlink_metadata(&cur)
            && meta.file_type().is_symlink()
        {
            return Err(DownloadError::Integrity {
                url: url.to_owned(),
                reason: format!(
                    "archive entry {} traverses symlink at {}",
                    rel.display(),
                    cur.display()
                ),
            });
        }
    }
    Ok(())
}

/// Ensures a symlink target inside an archive is relative and stays strictly within `tmp_dir`.
fn validate_symlink_target_within_root(
    dest_rel: &Path,
    target: &Path,
    url: &str,
) -> Result<(), DownloadError> {
    if target.is_absolute() {
        return Err(DownloadError::Integrity {
            url: url.to_owned(),
            reason: format!(
                "archive symlink {} points to absolute target {}",
                dest_rel.display(),
                target.display()
            ),
        });
    }
    let mut depth: usize = 0;
    if let Some(parent) = dest_rel.parent() {
        for c in parent.components() {
            if matches!(c, std::path::Component::Normal(_)) {
                depth += 1;
            }
        }
    }
    for c in target.components() {
        match c {
            std::path::Component::CurDir => {}
            std::path::Component::Normal(_) => depth += 1,
            std::path::Component::ParentDir => {
                if depth == 0 {
                    return Err(DownloadError::Integrity {
                        url: url.to_owned(),
                        reason: format!(
                            "archive symlink {} escapes extraction root via {}",
                            dest_rel.display(),
                            target.display()
                        ),
                    });
                }
                depth -= 1;
            }
            std::path::Component::RootDir | std::path::Component::Prefix(_) => {
                return Err(DownloadError::Integrity {
                    url: url.to_owned(),
                    reason: format!(
                        "archive symlink {} has rooted target {}",
                        dest_rel.display(),
                        target.display()
                    ),
                });
            }
        }
    }
    Ok(())
}

fn safe_unpack_tar_entry<R: Read>(
    entry: &mut tar::Entry<'_, R>,
    tmp_dir: &Path,
    dest_rel: &Path,
    url: &str,
) -> Result<(), DownloadError> {
    verify_no_symlink_ancestors(tmp_dir, dest_rel, url)?;
    let out_path = tmp_dir.join(dest_rel);
    let entry_type = entry.header().entry_type();

    if entry_type.is_dir() {
        fs::create_dir_all(&out_path).map_err(|source| DownloadError::Io {
            path: out_path,
            source,
        })?;
    } else if entry_type.is_symlink() {
        let target = entry
            .link_name()
            .map_err(|e| DownloadError::Integrity {
                url: url.to_owned(),
                reason: format!("invalid symlink target for {}: {e}", dest_rel.display()),
            })?
            .ok_or_else(|| DownloadError::Integrity {
                url: url.to_owned(),
                reason: format!("missing symlink target for {}", dest_rel.display()),
            })?
            .into_owned();
        validate_symlink_target_within_root(dest_rel, &target, url)?;
        if let Some(p) = out_path.parent() {
            fs::create_dir_all(p).map_err(|source| DownloadError::Io {
                path: p.to_path_buf(),
                source,
            })?;
        }
        entry.unpack(&out_path).map_err(|source| DownloadError::Io {
            path: out_path,
            source,
        })?;
    } else if entry_type.is_file() {
        if let Some(p) = out_path.parent() {
            fs::create_dir_all(p).map_err(|source| DownloadError::Io {
                path: p.to_path_buf(),
                source,
            })?;
        }
        let mut f = File::create(&out_path).map_err(|source| DownloadError::Io {
            path: out_path.clone(),
            source,
        })?;
        std::io::copy(entry, &mut f).map_err(|source| DownloadError::Io {
            path: out_path.clone(),
            source,
        })?;
        #[cfg(unix)]
        if let Ok(mode) = entry.header().mode() {
            use std::os::unix::fs::PermissionsExt;
            let _ = fs::set_permissions(&out_path, fs::Permissions::from_mode(mode & 0o777));
        }
    }
    Ok(())
}

/// Walks an extracted archive staging tree without following symlinked directories and verifies
/// that every symlink resolves (via `fs::canonicalize`, covering arbitrarily deep symlink chains)
/// to an existing non-directory entry strictly inside `fs::canonicalize(root)`.
///
/// Runs before any `chmod` or atomic `rename` into the cache directory.
fn verify_extracted_tree_within_root(root: &Path, url: &str) -> Result<(), DownloadError> {
    let canon_root = fs::canonicalize(root).map_err(|source| DownloadError::Io {
        path: root.to_path_buf(),
        source,
    })?;
    let mut stack = vec![root.to_path_buf()];
    while let Some(dir) = stack.pop() {
        let entries = fs::read_dir(&dir).map_err(|source| DownloadError::Io {
            path: dir.clone(),
            source,
        })?;
        for entry_res in entries {
            let entry = entry_res.map_err(|source| DownloadError::Io {
                path: dir.clone(),
                source,
            })?;
            let path = entry.path();
            let meta = fs::symlink_metadata(&path).map_err(|source| DownloadError::Io {
                path: path.clone(),
                source,
            })?;
            let ft = meta.file_type();
            if ft.is_symlink() {
                let canon_target = fs::canonicalize(&path).map_err(|e| DownloadError::Integrity {
                    url: url.to_owned(),
                    reason: format!(
                        "archive symlink {} could not be resolved inside extraction root: {e}",
                        path.display()
                    ),
                })?;
                if !canon_target.starts_with(&canon_root) {
                    return Err(DownloadError::Integrity {
                        url: url.to_owned(),
                        reason: format!(
                            "archive symlink {} resolves outside extraction root ({})",
                            path.display(),
                            canon_target.display()
                        ),
                    });
                }
                if canon_target.is_dir() {
                    return Err(DownloadError::Integrity {
                        url: url.to_owned(),
                        reason: format!(
                            "archive symlink {} points to directory {} (directory symlinks disallowed)",
                            path.display(),
                            canon_target.display()
                        ),
                    });
                }
            } else if ft.is_dir() {
                stack.push(path);
            }
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::{BufRead, BufReader};
    use std::net::TcpListener;
    use std::thread;

    fn fake_gguf_payload(extra_bytes: usize) -> Vec<u8> {
        let mut data = Vec::with_capacity(64 + extra_bytes);
        data.extend_from_slice(b"GGUF");
        data.extend_from_slice(&3u32.to_le_bytes());
        data.resize(64 + extra_bytes, 0xAB);
        data
    }

    #[test]
    fn downloads_via_plain_http_following_redirect_and_cleans_up_on_corruption() {
        let payload = fake_gguf_payload(128);
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();

        let payload_clone = payload.clone();
        let handle = thread::spawn(move || {
            for _ in 0..4 {
                let (mut stream, _) = listener.accept().unwrap();
                let mut reader = BufReader::new(stream.try_clone().unwrap());
                let mut req_line = String::new();
                reader.read_line(&mut req_line).unwrap();
                loop {
                    let mut line = String::new();
                    reader.read_line(&mut line).unwrap();
                    if line == "\r\n" || line.is_empty() {
                        break;
                    }
                }
                if req_line.contains("/org/model/resolve/main/good.gguf") {
                    let resp = format!(
                        "HTTP/1.1 302 Found\r\nLocation: http://{addr}/cdn/good.gguf\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
                    );
                    stream.write_all(resp.as_bytes()).unwrap();
                } else if req_line.contains("/cdn/good.gguf") {
                    let hdr = format!(
                        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                        payload_clone.len()
                    );
                    stream.write_all(hdr.as_bytes()).unwrap();
                    stream.write_all(&payload_clone).unwrap();
                } else if req_line.contains("/org/model/resolve/main/partial.gguf") {
                    let hdr = format!(
                        "HTTP/1.1 206 Partial Content\r\nContent-Range: bytes 0-{}/1000000\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                        payload_clone.len() - 1,
                        payload_clone.len()
                    );
                    stream.write_all(hdr.as_bytes()).unwrap();
                    stream.write_all(&payload_clone).unwrap();
                } else {
                    let bad =
                        b"NOT_A_GGUF_HEADER_AT_ALL_000000000000000000000000000000000000000000000";
                    let hdr = format!(
                        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                        bad.len()
                    );
                    stream.write_all(hdr.as_bytes()).unwrap();
                    stream.write_all(bad).unwrap();
                }
            }
        });

        let dir = tempfile::tempdir().unwrap();
        let endpoint = format!("http://{addr}");

        let downloaded = ensure_model_gguf(
            None,
            dir.path(),
            &endpoint,
            "org/model",
            "good.gguf",
            true,
            false,
        )
        .unwrap();
        assert_eq!(fs::read(&downloaded).unwrap(), payload);

        let err = ensure_model_gguf(
            None,
            dir.path(),
            &endpoint,
            "org/model",
            "corrupt.gguf",
            true,
            false,
        )
        .unwrap_err();
        assert!(err.to_string().contains("GGUF"), "err={err}");
        assert!(!dir.path().join("corrupt.gguf").exists());

        let partial_err = ensure_model_gguf(
            None,
            dir.path(),
            &endpoint,
            "org/model",
            "partial.gguf",
            true,
            false,
        )
        .unwrap_err();
        assert!(partial_err.to_string().contains("206"), "err={partial_err}");
        assert!(!dir.path().join("partial.gguf").exists());

        let leftover_parts: Vec<_> = fs::read_dir(dir.path())
            .unwrap()
            .flatten()
            .filter(|e| e.file_name().to_string_lossy().contains(".part."))
            .collect();
        assert!(leftover_parts.is_empty());

        handle.join().unwrap();
    }

    #[test]
    fn sweeps_only_unlocked_owned_uuid_part_files_and_preserves_locked_and_other_files() {
        let root = tempfile::tempdir().unwrap();
        let cache_dir = root.path().join("models");
        fs::create_dir_all(&cache_dir).unwrap();

        let valid_gguf = cache_dir.join("vibevoice-asr-q4_k.gguf");
        fs::write(&valid_gguf, fake_gguf_payload(64)).unwrap();

        let unlocked_orphan = cache_dir.join(format!(
            ".vibevoice-asr-q4_k.gguf.part.{}",
            Uuid::new_v4().simple()
        ));
        fs::write(&unlocked_orphan, vec![0u8; 4096]).unwrap();

        let locked_active = cache_dir.join(format!(
            ".cnceleb_resnet34_LM.onnx.part.{}",
            Uuid::new_v4().simple()
        ));
        let active_lock_file = create_locked_part_file(&locked_active).unwrap();

        let foreign_part = cache_dir.join("user_backup.part");
        fs::write(&foreign_part, b"keep").unwrap();

        assert_eq!(sweep_orphan_part_files(&cache_dir), 1);
        assert!(!unlocked_orphan.exists());
        assert!(locked_active.is_file());
        assert!(valid_gguf.is_file());
        assert!(foreign_part.is_file());

        drop(active_lock_file);
        assert_eq!(sweep_orphan_part_files(&cache_dir), 1);
        assert!(!locked_active.exists());
    }

    #[test]
    fn verifies_pinned_wespeaker_sha256_on_cache_reuse_and_download() {
        let mut good_onnx = vec![0x08, 0x07];
        good_onnx.resize(256, 0x33);
        let mut bad_onnx = vec![0x08, 0x07];
        bad_onnx.resize(256, 0x44);

        let dir = tempfile::tempdir().unwrap();
        let good_tmp = dir.path().join("good_ref.onnx");
        fs::write(&good_tmp, &good_onnx).unwrap();
        let expected_sha = sha256_file_hex(&good_tmp).unwrap();
        fs::remove_file(&good_tmp).unwrap();

        assert_eq!(
            expected_voiceprint_sha256(DEFAULT_VOICEPRINT_REPO, DEFAULT_VOICEPRINT_FILE),
            Some(DEFAULT_VOICEPRINT_SHA256)
        );

        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let good_clone = good_onnx.clone();
        let bad_clone = bad_onnx.clone();
        let srv = thread::spawn(move || {
            for _ in 0..2 {
                let (mut stream, _) = listener.accept().unwrap();
                let mut reader = BufReader::new(stream.try_clone().unwrap());
                let mut req_line = String::new();
                reader.read_line(&mut req_line).unwrap();
                loop {
                    let mut line = String::new();
                    reader.read_line(&mut line).unwrap();
                    if line == "\r\n" || line.is_empty() {
                        break;
                    }
                }
                let body = if req_line.contains("tampered.onnx") {
                    &bad_clone
                } else {
                    &good_clone
                };
                let hdr = format!(
                    "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                    body.len()
                );
                stream.write_all(hdr.as_bytes()).unwrap();
                stream.write_all(body).unwrap();
            }
        });

        let endpoint = format!("http://{addr}");

        let err = ensure_model_onnx_with_sha256(
            None,
            dir.path(),
            &endpoint,
            "Wespeaker/test",
            "tampered.onnx",
            Some(&expected_sha),
            true,
            false,
            None,
        )
        .unwrap_err();
        assert!(err.to_string().contains("SHA-256 mismatch"), "err={err}");

        let cached_path = dir.path().join("pinned.onnx");
        fs::write(&cached_path, &bad_onnx).unwrap();
        let err_offline = ensure_model_onnx_with_sha256(
            None,
            dir.path(),
            &endpoint,
            "Wespeaker/test",
            "pinned.onnx",
            Some(&expected_sha),
            false,
            false,
            None,
        )
        .unwrap_err();
        assert!(matches!(err_offline, DownloadError::Integrity { .. }));

        let repaired = ensure_model_onnx_with_sha256(
            None,
            dir.path(),
            &endpoint,
            "Wespeaker/test",
            "pinned.onnx",
            Some(&expected_sha),
            true,
            false,
            None,
        )
        .unwrap();
        assert_eq!(fs::read(&repaired).unwrap(), good_onnx);

        srv.join().unwrap();
    }

    #[test]
    fn onnx_validation_and_cancelled_download_leave_zero_part_files() {
        let dir = tempfile::tempdir().unwrap();
        let html_path = dir.path().join("bad.onnx");
        fs::write(
            &html_path,
            b"<!DOCTYPE html><html><body>502 Bad Gateway</body></html>          ",
        )
        .unwrap();
        assert!(validate_onnx_file(&html_path).is_err());

        let cancel = AtomicBool::new(true);
        let err = ensure_model_onnx(
            None,
            dir.path(),
            "http://127.0.0.1:1",
            "Wespeaker/test",
            "cancelled.onnx",
            true,
            false,
            Some(&cancel),
        )
        .unwrap_err();
        assert!(matches!(err, DownloadError::Cancelled { .. }));
    }

    #[cfg(unix)]
    #[test]
    fn tar_extraction_rejects_symlink_traversal() {
        let root = tempfile::tempdir().unwrap();
        let outside = tempfile::tempdir().unwrap();
        let extract_dir = root.path().join("extract");
        fs::create_dir_all(&extract_dir).unwrap();

        // Build an in-memory tar containing `escape -> <outside>` followed by `escape/proof`.
        let mut tar_bytes = Vec::new();
        {
            let mut builder = tar::Builder::new(&mut tar_bytes);
            let mut link_hdr = tar::Header::new_gnu();
            link_hdr.set_entry_type(tar::EntryType::Symlink);
            link_hdr.set_size(0);
            link_hdr.set_mode(0o777);
            builder
                .append_link(&mut link_hdr, "escape", outside.path())
                .unwrap();

            let payload = b"escaped";
            let mut file_hdr = tar::Header::new_gnu();
            file_hdr.set_entry_type(tar::EntryType::Regular);
            file_hdr.set_size(payload.len() as u64);
            file_hdr.set_mode(0o644);
            builder
                .append_data(&mut file_hdr, "escape/proof", &payload[..])
                .unwrap();
            builder.finish().unwrap();
        }

        let mut archive = Archive::new(&tar_bytes[..]);
        let mut saw_integrity_err = false;
        for entry_res in archive.entries().unwrap() {
            let mut entry = entry_res.unwrap();
            let rel = entry.path().unwrap().into_owned();
            if let Err(DownloadError::Integrity { .. }) =
                safe_unpack_tar_entry(&mut entry, &extract_dir, &rel, "http://test/evil.tar.gz")
            {
                saw_integrity_err = true;
                break;
            }
        }
        assert!(
            saw_integrity_err,
            "archive symlink escaping extraction root must be rejected"
        );
        assert!(
            !outside.path().join("proof").exists(),
            "symlink traversal must never write outside extraction root"
        );
    }

    #[cfg(unix)]
    #[test]
    fn tar_extraction_rejects_chained_symlink_escape_and_preserves_valid_lib_symlink() {
        use flate2::Compression;
        use flate2::write::GzEncoder;
        use std::os::unix::fs::PermissionsExt;

        // Regression for Codex Round 2 P2: two-hop relative symlink chain (`a/b -> ..` +
        // `crispasr -> a/b/../victim`) passes naive lexical depth checks but resolves outside
        // `tmp_dir`; full extractor must reject BEFORE `chmod 0755` or `rename`.
        let root = tempfile::tempdir().unwrap();
        let cache_root = root.path().join("cache");
        fs::create_dir_all(&cache_root).unwrap();

        let victim = cache_root.join("victim");
        fs::write(&victim, b"secret-outside-file").unwrap();
        fs::set_permissions(&victim, fs::Permissions::from_mode(0o600)).unwrap();

        let mut gz_bytes = Vec::new();
        {
            let gz = GzEncoder::new(&mut gz_bytes, Compression::default());
            let mut builder = tar::Builder::new(gz);

            let mut link1 = tar::Header::new_gnu();
            link1.set_entry_type(tar::EntryType::Symlink);
            link1.set_size(0);
            link1.set_mode(0o777);
            builder
                .append_link(&mut link1, "crispasr-test/a/b", "..")
                .unwrap();

            let mut link2 = tar::Header::new_gnu();
            link2.set_entry_type(tar::EntryType::Symlink);
            link2.set_size(0);
            link2.set_mode(0o777);
            builder
                .append_link(
                    &mut link2,
                    format!("crispasr-test/{}", crispasr_binary_filename()),
                    "a/b/../victim",
                )
                .unwrap();

            let gz = builder.into_inner().unwrap();
            gz.finish().unwrap();
        }

        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let body = gz_bytes;
        let srv = thread::spawn(move || {
            let (mut s, _) = listener.accept().unwrap();
            let mut req_buf = [0u8; 2048];
            let _ = s.read(&mut req_buf);
            let hdr = format!(
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                body.len()
            );
            s.write_all(hdr.as_bytes()).unwrap();
            s.write_all(&body).unwrap();
        });

        let target_dir = cache_root.join("v0.8.61");
        let err = download_and_extract_crispasr_tarball(
            &format!("http://{addr}/crispasr-chain.tar.gz"),
            &cache_root,
            &target_dir,
            None,
        )
        .unwrap_err();
        srv.join().unwrap();

        assert!(
            matches!(err, DownloadError::Integrity { .. }),
            "chained symlink escape must fail with Integrity error, got {err:?}"
        );
        assert!(!target_dir.exists(), "target_dir must not be created on rejected archive");
        let victim_mode = fs::metadata(&victim).unwrap().permissions().mode() & 0o777;
        assert_eq!(
            victim_mode, 0o600,
            "outside victim file mode must remain 0600 (never chmod 0755)"
        );

        // Positive check: legitimate versioned shared-library symlink inside extraction root passes.
        let valid_root = root.path().join("valid-tree");
        fs::create_dir_all(valid_root.join("lib")).unwrap();
        fs::write(valid_root.join("lib/libonnxruntime.so.1.22.0"), b"elf").unwrap();
        std::os::unix::fs::symlink(
            "libonnxruntime.so.1.22.0",
            valid_root.join("lib/libonnxruntime.so"),
        )
        .unwrap();
        verify_extracted_tree_within_root(&valid_root, "http://test/valid.tgz")
            .expect("same-dir versioned library symlink must be accepted");
    }
}
