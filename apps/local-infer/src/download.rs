use std::env;
use std::fs::{self, File};
use std::io::{Read, Write};
use std::path::{Path, PathBuf};
use std::time::Duration;

use flate2::read::GzDecoder;
use tar::Archive;
use thiserror::Error;
use ureq::tls::{RootCerts, TlsConfig, TlsProvider};
use uuid::Uuid;

use crate::config::ModelsConfig;
use crate::ffi::{self, native_library_filename, platform_release_tarballs};

pub const DEFAULT_NATIVE_RELEASE_BASE_URL: &str =
    "https://github.com/handy-computer/transcribe.cpp/releases/download/v0.6.0";
const MIN_VALID_GGUF_BYTES: u64 = 64;

#[derive(Debug, Error)]
pub enum DownloadError {
    #[error("model file {path} is missing and models.auto_download is disabled")]
    AutoDownloadDisabled { path: PathBuf },
    #[error("explicit model path {path} is missing or invalid: {reason}")]
    InvalidExplicitModel { path: PathBuf, reason: String },
    #[error("HTTP download failed for {url}: {reason}")]
    Http { url: String, reason: String },
    #[error("downloaded file failed integrity check for {url}: {reason}")]
    Integrity { url: String, reason: String },
    #[error("filesystem error at {path}: {source}")]
    Io {
        path: PathBuf,
        #[source]
        source: std::io::Error,
    },
    #[error("native transcribe.cpp library unavailable: {0}")]
    NativeUnavailable(String),
}

#[derive(Debug, Clone)]
pub struct ResolvedModelPaths {
    pub native_lib_path: PathBuf,
    pub vad_model_path: PathBuf,
    pub asr_model_path: PathBuf,
    pub diar_model_path: PathBuf,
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

pub fn resolve_all_assets(cfg: &ModelsConfig) -> Result<ResolvedModelPaths, DownloadError> {
    let native_lib_path = ensure_native_library(cfg)?;
    let allow_hf_hub_reuse = cfg.hf_endpoint.starts_with("https://");

    let vad_model_path = ensure_model_gguf(
        cfg.vad_path.as_deref(),
        &cfg.cache_dir,
        &cfg.hf_endpoint,
        &cfg.vad_repo,
        &cfg.vad_file,
        cfg.auto_download,
        allow_hf_hub_reuse,
    )?;

    let asr_model_path = ensure_model_gguf(
        cfg.asr_path.as_deref(),
        &cfg.cache_dir,
        &cfg.hf_endpoint,
        &cfg.asr_repo,
        &cfg.asr_file,
        cfg.auto_download,
        allow_hf_hub_reuse,
    )?;

    let diar_model_path = ensure_model_gguf(
        cfg.diar_path.as_deref(),
        &cfg.cache_dir,
        &cfg.hf_endpoint,
        &cfg.diar_repo,
        &cfg.diar_file,
        cfg.auto_download,
        allow_hf_hub_reuse,
    )?;

    Ok(ResolvedModelPaths {
        native_lib_path,
        vad_model_path,
        asr_model_path,
        diar_model_path,
    })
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
    download_gguf_plain_http(&url, &target_path)?;
    Ok(target_path)
}

fn find_in_local_hf_hub_cache(repo: &str, filename: &str) -> Option<PathBuf> {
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
            if candidate.is_file() && validate_gguf_file(&candidate).is_ok() {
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

/// Streams a GGUF file directly via plain HTTP (`{hf_endpoint}/{repo}/resolve/main/{filename}`),
/// avoiding HuggingFace XET (`xet-read-token`) rate limits on `hf-mirror.com`.
pub fn download_gguf_plain_http(url: &str, dest_path: &Path) -> Result<u64, DownloadError> {
    let parent = dest_path.parent().unwrap_or_else(|| Path::new("."));
    fs::create_dir_all(parent).map_err(|source| DownloadError::Io {
        path: parent.to_path_buf(),
        source,
    })?;

    let file_label = dest_path
        .file_name()
        .and_then(|s| s.to_str())
        .unwrap_or("model.gguf");
    let tmp_path = parent.join(format!(".{file_label}.part.{}", Uuid::new_v4().simple()));
    let mut cleanup = TempPathCleanup::new(tmp_path.clone());

    tracing::info!(
        "downloading GGUF via plain HTTP: {url} -> {}",
        dest_path.display()
    );

    let agent = build_http_agent();
    let mut req = agent
        .get(url)
        .header("User-Agent", "heard-local-infer/0.1.0");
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
    let mut out = File::create(&tmp_path).map_err(|source| DownloadError::Io {
        path: tmp_path.clone(),
        source,
    })?;

    let mut buf = vec![0u8; 256 * 1024];
    let mut total_written = 0u64;
    loop {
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
    drop(out);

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

    validate_gguf_file(&tmp_path).map_err(|reason| DownloadError::Integrity {
        url: url.to_owned(),
        reason,
    })?;

    fs::rename(&tmp_path, dest_path).map_err(|source| DownloadError::Io {
        path: dest_path.to_path_buf(),
        source,
    })?;
    cleanup.disarm();

    tracing::info!(
        "downloaded and verified {} ({:.2} MB)",
        dest_path.display(),
        total_written as f64 / (1024.0 * 1024.0)
    );
    Ok(total_written)
}

pub fn ensure_native_library(cfg: &ModelsConfig) -> Result<PathBuf, DownloadError> {
    let candidates =
        ffi::candidate_library_paths(cfg.native_lib_dir.as_deref(), &cfg.cache_dir, cfg.backend);
    for cand in &candidates {
        if cand.is_file() {
            return Ok(cand.clone());
        }
    }

    if cfg.native_lib_dir.is_some() || !cfg.auto_download {
        let searched = candidates
            .iter()
            .map(|p| p.display().to_string())
            .collect::<Vec<_>>()
            .join(", ");
        return Err(DownloadError::NativeUnavailable(format!(
            "libtranscribe not found (searched: {searched})"
        )));
    }

    let tarballs = platform_release_tarballs(cfg.backend);
    if tarballs.is_empty() {
        return Err(DownloadError::NativeUnavailable(
            "no prebuilt transcribe.cpp release bundle mapped for this OS/architecture; set models.native_lib_dir"
                .to_owned(),
        ));
    }

    let release_base = env::var("LOCAL_INFER_NATIVE_RELEASE_BASE_URL")
        .ok()
        .filter(|s| !s.trim().is_empty())
        .unwrap_or_else(|| DEFAULT_NATIVE_RELEASE_BASE_URL.to_owned());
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

    let mut last_err = String::new();
    for tarball in tarballs {
        let stem = tarball.trim_end_matches(".tar.gz");
        let target_dir = native_cache_root.join(stem);
        let lib_path = target_dir.join(native_library_filename());
        if lib_path.is_file() {
            return Ok(lib_path);
        }
        let url = format!("{release_base}/{tarball}");
        match download_and_extract_native_tarball(&url, &native_cache_root, &target_dir) {
            Ok(()) if lib_path.is_file() => return Ok(lib_path),
            Ok(()) => {
                last_err = format!("extracted {tarball} but {} was missing", lib_path.display());
            }
            Err(e) => {
                last_err = e.to_string();
            }
        }
    }

    Err(DownloadError::NativeUnavailable(last_err))
}

fn download_and_extract_native_tarball(
    url: &str,
    native_cache_root: &Path,
    target_dir: &Path,
) -> Result<(), DownloadError> {
    let tmp_dir = native_cache_root.join(format!(".native-extract-{}", Uuid::new_v4().simple()));
    fs::create_dir_all(&tmp_dir).map_err(|source| DownloadError::Io {
        path: tmp_dir.clone(),
        source,
    })?;
    let mut cleanup = TempPathCleanup::new(tmp_dir.clone());

    tracing::info!("downloading transcribe.cpp native runtime bundle: {url}");
    let agent = build_http_agent();
    let resp = agent
        .get(url)
        .header("User-Agent", "heard-local-infer/0.1.0")
        .call()
        .map_err(|e| DownloadError::Http {
            url: url.to_owned(),
            reason: e.to_string(),
        })?;

    let status = resp.status().as_u16();
    if status != 200 {
        return Err(DownloadError::Http {
            url: url.to_owned(),
            reason: format!("expected HTTP 200 OK for native bundle download, got {status}"),
        });
    }
    if resp.headers().contains_key("content-range") {
        return Err(DownloadError::Integrity {
            url: url.to_owned(),
            reason: "unexpected Content-Range partial response on native bundle".to_owned(),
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
        // Flatten any single top-level directory or extract relative files safely without traversal.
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
            && components[0]
                .to_string_lossy()
                .starts_with("transcribe-native")
        {
            components[1..].iter().collect()
        } else {
            components.iter().collect()
        };
        if dest_rel.as_os_str().is_empty() {
            continue;
        }
        let out_path = tmp_dir.join(dest_rel);
        if entry.header().entry_type().is_dir() {
            fs::create_dir_all(&out_path).map_err(|source| DownloadError::Io {
                path: out_path,
                source,
            })?;
        } else {
            if let Some(p) = out_path.parent() {
                fs::create_dir_all(p).map_err(|source| DownloadError::Io {
                    path: p.to_path_buf(),
                    source,
                })?;
            }
            entry
                .unpack(&out_path)
                .map_err(|source| DownloadError::Io {
                    path: out_path,
                    source,
                })?;
        }
    }

    let expected_lib = tmp_dir.join(native_library_filename());
    if !expected_lib.is_file() {
        return Err(DownloadError::Integrity {
            url: url.to_owned(),
            reason: format!(
                "archive did not contain expected library {}",
                native_library_filename()
            ),
        });
    }

    ffi::validate_contract_if_present(&tmp_dir).map_err(|e| DownloadError::Integrity {
        url: url.to_owned(),
        reason: e.to_string(),
    })?;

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

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::{BufRead, BufReader};
    use std::net::TcpListener;
    use std::thread;

    fn fake_gguf_payload(extra_bytes: usize) -> Vec<u8> {
        let mut data = Vec::with_capacity(64 + extra_bytes);
        data.extend_from_slice(b"GGUF");
        data.extend_from_slice(&3u32.to_le_bytes()); // version 3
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
            // Request 1: 302 redirect from /repo/resolve/main/good.gguf -> /cdn/good.gguf
            // Request 2: 200 OK serving valid GGUF bytes
            // Request 3: 200 OK serving non-GGUF corrupt bytes
            // Request 4: 206 Partial Content serving valid GGUF prefix (must be rejected!)
            for _ in 0..4 {
                let (mut stream, _) = listener.accept().unwrap();
                let mut reader = BufReader::new(stream.try_clone().unwrap());
                let mut req_line = String::new();
                reader.read_line(&mut req_line).unwrap();
                // Drain headers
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

        // Valid plain-HTTP download with redirect:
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

        // Corrupt non-GGUF payload must fail and leave zero partial/target files behind!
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

        // 206 Partial Content must be rejected and never published to cache!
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
        assert!(
            leftover_parts.is_empty(),
            "leftover temp files: {leftover_parts:?}"
        );

        handle.join().unwrap();
    }
}
