use std::env;
use std::fs::{self, File};
use std::io::{Read, Write};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use flate2::read::GzDecoder;
use tar::Archive;
use thiserror::Error;
use ureq::tls::{RootCerts, TlsConfig, TlsProvider};
use uuid::Uuid;

use crate::config::{DEFAULT_CRISPASR_VERSION, ModelsConfig};

pub const DEFAULT_CRISPASR_RELEASE_BASE_URL: &str =
    "https://github.com/CrispStrobe/CrispASR/releases/download/v0.8.61";
const MIN_VALID_GGUF_BYTES: u64 = 64;
const HTTP_429_MAX_RETRIES: usize = 3;
const HTTP_429_BASE_BACKOFF: Duration = Duration::from_secs(2);
const HTTP_429_MAX_BACKOFF: Duration = Duration::from_secs(30);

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

/// Parses RFC 9110 `Retry-After` values supporting both `delay-seconds` and
/// standard IMF-fixdate HTTP-dates (e.g. `Sun, 06 Nov 1994 08:49:37 GMT`),
/// clamped to `[0, max_backoff]`.
fn parse_retry_after(raw: &str, now: SystemTime, max_backoff: Duration) -> Option<Duration> {
    let trimmed = raw.trim();
    if let Ok(secs) = trimmed.parse::<u64>() {
        return Some(Duration::from_secs(secs).min(max_backoff));
    }
    let target = parse_http_date_imf_fixdate(trimmed)?;
    let wait = target.duration_since(now).unwrap_or(Duration::ZERO);
    Some(wait.min(max_backoff))
}

fn parse_http_date_imf_fixdate(raw: &str) -> Option<SystemTime> {
    // IMF-fixdate: "Sun, 06 Nov 1994 08:49:37 GMT"
    let parts: Vec<&str> = raw.split_whitespace().collect();
    if parts.len() != 6 || parts[5] != "GMT" {
        return None;
    }
    let dow = parts[0].strip_suffix(',')?;
    if !matches!(dow, "Sun" | "Mon" | "Tue" | "Wed" | "Thu" | "Fri" | "Sat") {
        return None;
    }
    let day: u32 = parts[1].parse().ok()?;
    let month: u32 = match parts[2] {
        "Jan" => 1,
        "Feb" => 2,
        "Mar" => 3,
        "Apr" => 4,
        "May" => 5,
        "Jun" => 6,
        "Jul" => 7,
        "Aug" => 8,
        "Sep" => 9,
        "Oct" => 10,
        "Nov" => 11,
        "Dec" => 12,
        _ => return None,
    };
    let year: i64 = parts[3].parse().ok()?;
    if !(1970..=9999).contains(&year) || day == 0 || day > days_in_month(year, month) {
        return None;
    }
    let mut hms = parts[4].split(':');
    let hour: u64 = hms.next()?.parse().ok()?;
    let min: u64 = hms.next()?.parse().ok()?;
    let sec: u64 = hms.next()?.parse().ok()?;
    if hms.next().is_some() || hour > 23 || min > 59 || sec > 60 {
        return None;
    }
    let days = days_from_civil(year, month, day);
    if days < 0 {
        return None;
    }
    let unix_secs = (days as u64)
        .checked_mul(86_400)?
        .checked_add(hour * 3600 + min * 60 + sec.min(59))?;
    UNIX_EPOCH.checked_add(Duration::from_secs(unix_secs))
}

fn is_leap_year(year: i64) -> bool {
    (year % 4 == 0 && year % 100 != 0) || (year % 400 == 0)
}

fn days_in_month(year: i64, month: u32) -> u32 {
    match month {
        1 | 3 | 5 | 7 | 8 | 10 | 12 => 31,
        4 | 6 | 9 | 11 => 30,
        2 => {
            if is_leap_year(year) {
                29
            } else {
                28
            }
        }
        _ => 0,
    }
}

/// Howard Hinnant's civil-to-days algorithm (days since 1970-01-01 UTC).
fn days_from_civil(year: i64, month: u32, day: u32) -> i64 {
    let y = year - i64::from(month <= 2);
    let era = y.div_euclid(400);
    let yoe = (y - era * 400) as u64;
    let m = u64::from(month);
    let d = u64::from(day);
    let doy = (153 * (if m > 2 { m - 3 } else { m + 9 }) + 2) / 5 + d - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146_097 + doe as i64 - 719_468
}

fn compute_429_backoff(
    retry_after_header: Option<&str>,
    attempt: usize,
    base_backoff: Duration,
    max_backoff: Duration,
    now: SystemTime,
) -> Duration {
    if let Some(raw) = retry_after_header
        && let Some(parsed) = parse_retry_after(raw, now, max_backoff)
    {
        return parsed;
    }
    let shift = u32::try_from(attempt.min(10)).unwrap_or(10);
    let factor = 1u32.checked_shl(shift).unwrap_or(u32::MAX);
    base_backoff.saturating_mul(factor).min(max_backoff)
}

fn is_hf_mirror_url(url: &str) -> bool {
    let after_scheme = url
        .split_once("://")
        .map(|(_, rest)| rest)
        .unwrap_or(url);
    let host_port = after_scheme.split('/').next().unwrap_or("");
    let host = host_port
        .split('@')
        .next_back()
        .unwrap_or(host_port)
        .split(':')
        .next()
        .unwrap_or("")
        .to_ascii_lowercase();
    !host.is_empty() && host != "huggingface.co" && !host.ends_with(".huggingface.co")
}

fn format_429_exhausted_reason(url: &str, max_retries: usize) -> String {
    if is_hf_mirror_url(url) {
        format!(
            "HTTP 429 Too Many Requests from mirror after {max_retries} retries (rate-limited, e.g. hf-mirror.com). Wait and retry, set HF_TOKEN, or unset HF_ENDPOINT (or set HF_ENDPOINT=https://huggingface.co) to fall back to direct HuggingFace download."
        )
    } else {
        format!(
            "HTTP 429 Too Many Requests after {max_retries} retries (rate-limited). Wait and retry or set HF_TOKEN to raise rate limits."
        )
    }
}

fn sleep_with_cancel(delay: Duration, cancel: Option<&AtomicBool>) -> bool {
    if delay.is_zero() {
        return !cancel.is_some_and(|c| c.load(Ordering::Acquire));
    }
    let start = std::time::Instant::now();
    let step = Duration::from_millis(50);
    while start.elapsed() < delay {
        if cancel.is_some_and(|c| c.load(Ordering::Acquire)) {
            return false;
        }
        let remain = delay.saturating_sub(start.elapsed());
        std::thread::sleep(remain.min(step));
    }
    !cancel.is_some_and(|c| c.load(Ordering::Acquire))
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
    download_file_plain_http_with_retry(
        url,
        dest_path,
        kind_label,
        validator,
        cancel,
        HTTP_429_MAX_RETRIES,
        HTTP_429_BASE_BACKOFF,
        HTTP_429_MAX_BACKOFF,
    )
}

#[allow(clippy::too_many_arguments)]
fn download_file_plain_http_with_retry<F>(
    url: &str,
    dest_path: &Path,
    kind_label: &str,
    validator: F,
    cancel: Option<&AtomicBool>,
    max_429_retries: usize,
    base_backoff: Duration,
    max_backoff: Duration,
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
    let hf_token = env::var("HF_TOKEN")
        .ok()
        .map(|s| s.trim().to_owned())
        .filter(|s| !s.is_empty());

    let mut attempt = 0usize;
    let resp = loop {
        if cancel.is_some_and(|c| c.load(Ordering::Acquire)) {
            return Err(DownloadError::Cancelled {
                url: url.to_owned(),
            });
        }
        let mut req = agent.get(url).header(
            "User-Agent",
            concat!("heard-local-infer/", env!("CARGO_PKG_VERSION")),
        );
        if let Some(ref token) = hf_token {
            req = req.header("Authorization", &format!("Bearer {token}"));
        }

        let resp = req.call().map_err(|e| DownloadError::Http {
            url: url.to_owned(),
            reason: e.to_string(),
        })?;

        let status = resp.status().as_u16();
        if status == 429 {
            if attempt >= max_429_retries {
                return Err(DownloadError::Http {
                    url: url.to_owned(),
                    reason: format_429_exhausted_reason(url, max_429_retries),
                });
            }
            let retry_after = resp
                .headers()
                .get("retry-after")
                .and_then(|v| v.to_str().ok());
            let delay = compute_429_backoff(
                retry_after,
                attempt,
                base_backoff,
                max_backoff,
                SystemTime::now(),
            );
            tracing::warn!(
                url,
                attempt = attempt + 1,
                max_retries = max_429_retries,
                backoff_ms = delay.as_millis() as u64,
                "HTTP 429 rate-limited during model download; backing off before retry (tip: unset HF_ENDPOINT to fall back to direct huggingface.co if mirror keeps throttling)"
            );
            drop(resp);
            if !sleep_with_cancel(delay, cancel) {
                return Err(DownloadError::Cancelled {
                    url: url.to_owned(),
                });
            }
            attempt += 1;
            continue;
        }
        if status != 200 {
            return Err(DownloadError::Http {
                url: url.to_owned(),
                reason: format!("expected HTTP 200 OK for full file download, got {status}"),
            });
        }
        break resp;
    };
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
            ".qwen3-forced-aligner-0.6b-q4_k.gguf.part.{}",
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
        fs::write(valid_root.join("lib/libggml.so.0.9.0"), b"elf").unwrap();
        std::os::unix::fs::symlink("libggml.so.0.9.0", valid_root.join("lib/libggml.so")).unwrap();
        verify_extracted_tree_within_root(&valid_root, "http://test/valid.tgz")
            .expect("same-dir versioned library symlink must be accepted");
    }

    #[test]
    fn retries_http_429_with_retry_after_and_exponential_backoff_then_succeeds() {
        let payload = fake_gguf_payload(96);
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();

        let payload_clone = payload.clone();
        let srv = thread::spawn(move || {
            for attempt in 0..3 {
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
                match attempt {
                    0 => {
                        let resp = "HTTP/1.1 429 Too Many Requests\r\nRetry-After: 0\r\nContent-Length: 0\r\nConnection: close\r\n\r\n";
                        stream.write_all(resp.as_bytes()).unwrap();
                    }
                    1 => {
                        let resp = "HTTP/1.1 429 Too Many Requests\r\nContent-Length: 0\r\nConnection: close\r\n\r\n";
                        stream.write_all(resp.as_bytes()).unwrap();
                    }
                    _ => {
                        let hdr = format!(
                            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                            payload_clone.len()
                        );
                        stream.write_all(hdr.as_bytes()).unwrap();
                        stream.write_all(&payload_clone).unwrap();
                    }
                }
            }
        });

        let dir = tempfile::tempdir().unwrap();
        let dest = dir.path().join("retried.gguf");
        let written = download_file_plain_http_with_retry(
            &format!("http://{addr}/org/model/resolve/main/retried.gguf"),
            &dest,
            "GGUF",
            validate_gguf_file,
            None,
            3,
            Duration::from_millis(10),
            Duration::from_millis(50),
        )
        .unwrap();
        assert_eq!(written, payload.len() as u64);
        assert_eq!(fs::read(&dest).unwrap(), payload);
        srv.join().unwrap();
    }

    #[test]
    fn exhausted_http_429_returns_clear_mirror_fallback_guidance_and_respects_cancel() {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();

        let srv = thread::spawn(move || {
            for _ in 0..3 {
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
                let resp = "HTTP/1.1 429 Too Many Requests\r\nRetry-After: 0\r\nContent-Length: 0\r\nConnection: close\r\n\r\n";
                stream.write_all(resp.as_bytes()).unwrap();
            }
        });

        let dir = tempfile::tempdir().unwrap();
        let dest = dir.path().join("throttled.gguf");
        let err = download_file_plain_http_with_retry(
            &format!("http://{addr}/org/model/resolve/main/throttled.gguf"),
            &dest,
            "GGUF",
            validate_gguf_file,
            None,
            2,
            Duration::from_millis(5),
            Duration::from_millis(20),
        )
        .unwrap_err();
        let msg = err.to_string();
        assert!(msg.contains("429"), "err={msg}");
        assert!(msg.contains("HF_ENDPOINT"), "expected mirror fallback guidance, err={msg}");
        assert!(msg.contains("huggingface.co"), "expected direct fallback URL, err={msg}");
        assert!(!dest.exists());
        srv.join().unwrap();

        // Direct huggingface.co message mentions HF_TOKEN without telling user to unset mirror.
        let direct_msg = format_429_exhausted_reason(
            "https://huggingface.co/cstr/vibevoice-asr-GGUF/resolve/main/vibevoice-asr-q8_0.gguf",
            3,
        );
        assert!(direct_msg.contains("429") && direct_msg.contains("HF_TOKEN"));
        assert!(!direct_msg.contains("HF_ENDPOINT"));

        // Mirror detection + Retry-After clamping (delay-seconds and RFC 9110 HTTP-date).
        assert!(is_hf_mirror_url("https://hf-mirror.com/cstr/vibevoice-asr-GGUF/resolve/main/a.gguf"));
        assert!(!is_hf_mirror_url("https://huggingface.co/cstr/vibevoice-asr-GGUF/resolve/main/a.gguf"));
        let fixed_now = UNIX_EPOCH + Duration::from_secs(1_735_344_000); // Sat, 28 Dec 2024 00:00:00 GMT
        assert_eq!(
            compute_429_backoff(
                Some("999"),
                0,
                Duration::from_secs(2),
                Duration::from_secs(30),
                fixed_now,
            ),
            Duration::from_secs(30)
        );
        assert_eq!(
            compute_429_backoff(
                None,
                2,
                Duration::from_secs(2),
                Duration::from_secs(30),
                fixed_now,
            ),
            Duration::from_secs(8)
        );
        // HTTP-date 20s in the future -> honored directly (not dropped to 2s exponential fallback!).
        assert_eq!(
            compute_429_backoff(
                Some("Sat, 28 Dec 2024 00:00:20 GMT"),
                0,
                Duration::from_secs(2),
                Duration::from_secs(30),
                fixed_now,
            ),
            Duration::from_secs(20)
        );
        // HTTP-date beyond max_backoff -> clamped to max_backoff.
        assert_eq!(
            compute_429_backoff(
                Some("Sat, 28 Dec 2024 00:05:00 GMT"),
                0,
                Duration::from_secs(2),
                Duration::from_secs(30),
                fixed_now,
            ),
            Duration::from_secs(30)
        );
        // Past HTTP-date -> 0s immediate retry.
        assert_eq!(
            compute_429_backoff(
                Some("Fri, 27 Dec 2024 23:59:50 GMT"),
                0,
                Duration::from_secs(2),
                Duration::from_secs(30),
                fixed_now,
            ),
            Duration::ZERO
        );
        // Leap year validation: 2024-02-29 valid, 2023-02-29 rejected (falls back to exponential).
        assert!(parse_http_date_imf_fixdate("Thu, 29 Feb 2024 12:00:00 GMT").is_some());
        assert!(parse_http_date_imf_fixdate("Wed, 29 Feb 2023 12:00:00 GMT").is_none());
        assert_eq!(
            compute_429_backoff(
                Some("not-a-valid-date"),
                1,
                Duration::from_secs(2),
                Duration::from_secs(30),
                fixed_now,
            ),
            Duration::from_secs(4)
        );

        // End-to-end HTTP 429 with IMF-fixdate Retry-After header retries and succeeds.
        let date_payload = fake_gguf_payload(80);
        let date_listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let date_addr = date_listener.local_addr().unwrap();
        let date_payload_clone = date_payload.clone();
        let date_srv = thread::spawn(move || {
            for attempt in 0..2 {
                let (mut stream, _) = date_listener.accept().unwrap();
                let mut buf = [0u8; 1024];
                let _ = stream.read(&mut buf);
                if attempt == 0 {
                    // Past RFC 9110 HTTP-date exercises full HTTP-date parse path without slowing the test.
                    let resp = "HTTP/1.1 429 Too Many Requests\r\nRetry-After: Sun, 06 Nov 1994 08:49:37 GMT\r\nContent-Length: 0\r\nConnection: close\r\n\r\n";
                    stream.write_all(resp.as_bytes()).unwrap();
                } else {
                    let hdr = format!(
                        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                        date_payload_clone.len()
                    );
                    stream.write_all(hdr.as_bytes()).unwrap();
                    stream.write_all(&date_payload_clone).unwrap();
                }
            }
        });
        let date_dest = dir.path().join("http_date_retry.gguf");
        let date_written = download_file_plain_http_with_retry(
            &format!("http://{date_addr}/org/model/resolve/main/http_date_retry.gguf"),
            &date_dest,
            "GGUF",
            validate_gguf_file,
            None,
            2,
            Duration::from_secs(5),
            Duration::from_secs(30),
        )
        .unwrap();
        assert_eq!(date_written, date_payload.len() as u64);
        assert_eq!(fs::read(&date_dest).unwrap(), date_payload);
        date_srv.join().unwrap();

        // Cancellation during 429 backoff aborts promptly with DownloadError::Cancelled.
        let cancel_listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let cancel_addr = cancel_listener.local_addr().unwrap();
        let cancel_srv = thread::spawn(move || {
            let (mut stream, _) = cancel_listener.accept().unwrap();
            let mut buf = [0u8; 1024];
            let _ = stream.read(&mut buf);
            let resp = "HTTP/1.1 429 Too Many Requests\r\nRetry-After: 5\r\nContent-Length: 0\r\nConnection: close\r\n\r\n";
            stream.write_all(resp.as_bytes()).unwrap();
        });
        let cancel_flag = std::sync::Arc::new(AtomicBool::new(false));
        let cancel_bg = std::sync::Arc::clone(&cancel_flag);
        thread::spawn(move || {
            thread::sleep(Duration::from_millis(30));
            cancel_bg.store(true, Ordering::Release);
        });
        let t0 = std::time::Instant::now();
        let cancel_err = download_file_plain_http_with_retry(
            &format!("http://{cancel_addr}/org/model/resolve/main/cancel.gguf"),
            &dir.path().join("cancel.gguf"),
            "GGUF",
            validate_gguf_file,
            Some(&cancel_flag),
            3,
            Duration::from_secs(5),
            Duration::from_secs(30),
        )
        .unwrap_err();
        assert!(
            matches!(cancel_err, DownloadError::Cancelled { .. }),
            "expected Cancelled during 429 backoff, got {cancel_err:?}"
        );
        assert!(
            t0.elapsed() < Duration::from_secs(1),
            "cancellation during 429 backoff must abort promptly"
        );
        cancel_srv.join().unwrap();
    }
}
