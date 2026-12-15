#![allow(non_camel_case_types)]

use std::ffi::{CStr, CString, c_char, c_int, c_uint, c_void};
use std::fs;
use std::path::{Path, PathBuf};

use libloading::Library;
use serde::Deserialize;
use thiserror::Error;

use crate::config::BackendPreference;

pub const EXPECTED_TRANSCRIBE_VERSION: &str = "0.6.0";
pub const PUBLIC_HEADER_HASH: &str = "bbf5386cbd965136";

pub const TRANSCRIBE_OK: c_uint = 0;
pub const TRANSCRIBE_ERR_INVALID_ARG: c_uint = 1;
pub const TRANSCRIBE_ERR_UNSUPPORTED_LANGUAGE: c_uint = 10;
pub const TRANSCRIBE_ERR_ABORTED: c_uint = 13;
pub const TRANSCRIBE_ERR_OUTPUT_TRUNCATED: c_uint = 18;
pub const TRANSCRIBE_ERR_OUTPUT_REPETITION: c_uint = 19;

pub const TRANSCRIBE_BACKEND_AUTO: c_uint = 0;
pub const TRANSCRIBE_BACKEND_CPU: c_uint = 1;
pub const TRANSCRIBE_BACKEND_METAL: c_uint = 2;
pub const TRANSCRIBE_BACKEND_VULKAN: c_uint = 3;
pub const TRANSCRIBE_BACKEND_CPU_ACCEL: c_uint = 4;
pub const TRANSCRIBE_BACKEND_CUDA: c_uint = 5;

pub const TRANSCRIBE_ROLE_ASR: u32 = 1 << 0;
pub const TRANSCRIBE_ROLE_DIARIZE: u32 = 1 << 1;
pub const TRANSCRIBE_ROLE_VAD: u32 = 1 << 3;

pub const TRANSCRIBE_FEATURE_VOCABULARY: c_uint = 7;
pub const TRANSCRIBE_FEATURE_CONTEXT_PROMPT: c_uint = 8;

pub const ABI_MODEL_LOAD_PARAMS: c_uint = 0;
pub const ABI_SESSION_PARAMS: c_uint = 1;
pub const ABI_RUN_PARAMS: c_uint = 2;
pub const ABI_TOKEN: c_uint = 8;
pub const ABI_DEVICE_INFO: c_uint = 13;
pub const ABI_SPEAKER_SEGMENT: c_uint = 14;
pub const ABI_DIARIZE_SESSION_PARAMS: c_uint = 17;
pub const ABI_DIARIZE_PARAMS: c_uint = 18;
pub const ABI_VAD_SESSION_PARAMS: c_uint = 25;
pub const ABI_VAD_PARAMS: c_uint = 26;
pub const ABI_VAD_RESULT: c_uint = 27;
pub const ABI_VAD_SEGMENT: c_uint = 28;

#[repr(C)]
pub struct transcribe_model {
    _unused: [u8; 0],
}

#[repr(C)]
pub struct transcribe_session {
    _unused: [u8; 0],
}

#[repr(C)]
pub struct transcribe_vad_session {
    _unused: [u8; 0],
}

#[repr(C)]
pub struct transcribe_diarize_session {
    _unused: [u8; 0],
}

#[repr(C)]
pub struct transcribe_device {
    _unused: [u8; 0],
}

pub type transcribe_device_t = *mut transcribe_device;

#[repr(C)]
#[derive(Debug, Copy, Clone)]
pub struct transcribe_ext {
    pub size: u64,
    pub kind: u32,
}

#[repr(C)]
#[derive(Debug, Copy, Clone)]
pub struct transcribe_device_info {
    pub struct_size: u64,
    pub name: *const c_char,
    pub description: *const c_char,
    pub kind: *const c_char,
    pub device_id: *const c_char,
    pub memory_total: u64,
    pub memory_free: u64,
    pub device_type: c_uint,
    pub device_uuid: *const c_char,
}

#[repr(C)]
#[derive(Debug, Copy, Clone)]
pub struct transcribe_model_load_params {
    pub struct_size: u64,
    pub backend: c_uint,
    pub device: transcribe_device_t,
    pub no_mmap: bool,
    pub metadata_only: bool,
}

#[repr(C)]
#[derive(Debug, Copy, Clone)]
pub struct transcribe_session_params {
    pub struct_size: u64,
    pub n_threads: c_int,
    pub kv_type: c_uint,
    pub n_ctx: i32,
}

#[repr(C)]
#[derive(Debug, Copy, Clone)]
pub struct transcribe_run_params {
    pub struct_size: u64,
    pub task: c_uint,
    pub timestamps: c_uint,
    pub pnc: c_uint,
    pub itn: c_uint,
    pub diarize: c_uint,
    pub language: *const c_char,
    pub target_language: *const c_char,
    pub keep_special_tags: bool,
    pub family: *const transcribe_ext,
    pub spec_k_drafts: i32,
    pub vocabulary: *const *const c_char,
    pub n_vocabulary: i32,
    pub prompt: *const c_char,
    pub prefix: *const c_char,
    pub transcript_style: c_uint,
}

#[repr(C)]
#[derive(Debug, Copy, Clone)]
pub struct transcribe_token {
    pub struct_size: u64,
    pub id: c_int,
    pub p: f32,
    pub t0_ms: i64,
    pub t1_ms: i64,
    pub seg_index: c_int,
    pub word_index: c_int,
    pub text: *const c_char,
}

#[repr(C)]
#[derive(Debug, Copy, Clone)]
pub struct transcribe_speaker_segment {
    pub struct_size: u64,
    pub t0_ms: i64,
    pub t1_ms: i64,
    pub speaker_id: i32,
    pub p: f32,
}

#[repr(C)]
#[derive(Debug, Copy, Clone)]
pub struct transcribe_diarize_session_params {
    pub struct_size: u64,
    pub n_threads: i32,
}

#[repr(C)]
#[derive(Debug, Copy, Clone)]
pub struct transcribe_diarize_params {
    pub struct_size: u64,
    pub family: *const transcribe_ext,
}

#[repr(C)]
#[derive(Debug, Copy, Clone)]
pub struct transcribe_vad_session_params {
    pub struct_size: u64,
    pub n_threads: i32,
}

#[repr(C)]
#[derive(Debug, Copy, Clone)]
pub struct transcribe_vad_params {
    pub struct_size: u64,
    pub threshold: f64,
    pub neg_threshold: f64,
    pub min_speech_ms: i32,
    pub min_silence_ms: i32,
    pub speech_pad_ms: i32,
    pub max_speech_ms: i32,
}

#[repr(C)]
#[derive(Debug, Copy, Clone)]
pub struct transcribe_vad_result {
    pub struct_size: u64,
    pub n_probs: i32,
    pub first_frame: i64,
    pub n_segments: i32,
}

#[repr(C)]
#[derive(Debug, Copy, Clone)]
pub struct transcribe_vad_segment {
    pub struct_size: u64,
    pub start_sample: i64,
    pub end_sample: i64,
}

#[cfg(target_pointer_width = "64")]
const _: () = {
    assert!(std::mem::size_of::<transcribe_model_load_params>() == 32);
    assert!(std::mem::size_of::<transcribe_session_params>() == 24);
    assert!(std::mem::size_of::<transcribe_run_params>() == 112);
    assert!(std::mem::size_of::<transcribe_token>() == 48);
    assert!(std::mem::size_of::<transcribe_device_info>() == 72);
    assert!(std::mem::size_of::<transcribe_speaker_segment>() == 32);
    assert!(std::mem::size_of::<transcribe_diarize_session_params>() == 16);
    assert!(std::mem::size_of::<transcribe_diarize_params>() == 16);
    assert!(std::mem::size_of::<transcribe_vad_session_params>() == 16);
    assert!(std::mem::size_of::<transcribe_vad_params>() == 40);
    assert!(std::mem::size_of::<transcribe_vad_result>() == 32);
    assert!(std::mem::size_of::<transcribe_vad_segment>() == 24);
};

pub type AbortCallback = Option<unsafe extern "C" fn(user_data: *mut c_void) -> bool>;
pub type LogCallback =
    Option<unsafe extern "C" fn(level: c_uint, msg: *const c_char, userdata: *mut c_void)>;

#[derive(Debug, Deserialize)]
pub struct NativeContract {
    pub version: String,
    pub header_hash: String,
    #[serde(default)]
    pub backends: Vec<String>,
    #[serde(default)]
    pub lane: Option<String>,
}

#[derive(Debug, Error)]
pub enum FfiError {
    #[error("native transcribe library not found (searched: {searched})")]
    NotFound { searched: String },
    #[error("native contract mismatch in {path}: {reason}")]
    ContractMismatch { path: PathBuf, reason: String },
    #[error("failed to load native library {path}: {source}")]
    LoadLibrary {
        path: PathBuf,
        #[source]
        source: libloading::Error,
    },
    #[error("missing symbol {symbol} in {path}: {source}")]
    MissingSymbol {
        path: PathBuf,
        symbol: &'static str,
        #[source]
        source: libloading::Error,
    },
    #[error("ABI mismatch with {path}: {reason}")]
    AbiMismatch { path: PathBuf, reason: String },
    #[error("transcribe.cpp {context} failed with status {code} ({message})")]
    Status {
        context: &'static str,
        code: c_uint,
        message: String,
    },
}

#[allow(dead_code)]
pub struct TranscribeFns {
    pub transcribe_version: unsafe extern "C" fn() -> *const c_char,
    pub transcribe_status_string: unsafe extern "C" fn(c_int) -> *const c_char,
    pub transcribe_abi_struct_size: unsafe extern "C" fn(c_uint) -> usize,
    pub transcribe_abi_struct_align: unsafe extern "C" fn(c_uint) -> usize,
    pub transcribe_log_set: unsafe extern "C" fn(LogCallback, *mut c_void),

    pub transcribe_init_backends: unsafe extern "C" fn(*const c_char) -> c_uint,
    pub transcribe_device_count: unsafe extern "C" fn() -> c_int,
    pub transcribe_device_get: unsafe extern "C" fn(c_int) -> transcribe_device_t,
    pub transcribe_device_info_init: unsafe extern "C" fn(*mut transcribe_device_info),
    pub transcribe_device_get_info:
        unsafe extern "C" fn(transcribe_device_t, *mut transcribe_device_info) -> c_uint,
    pub transcribe_backend_available: unsafe extern "C" fn(c_uint) -> bool,

    pub transcribe_model_load_params_init: unsafe extern "C" fn(*mut transcribe_model_load_params),
    pub transcribe_model_load_file: unsafe extern "C" fn(
        *const c_char,
        *const transcribe_model_load_params,
        *mut *mut transcribe_model,
    ) -> c_uint,
    pub transcribe_model_free: unsafe extern "C" fn(*mut transcribe_model),
    pub transcribe_model_roles: unsafe extern "C" fn(*const transcribe_model) -> u32,
    pub transcribe_model_backend: unsafe extern "C" fn(*const transcribe_model) -> *const c_char,
    pub transcribe_model_supports: unsafe extern "C" fn(*const transcribe_model, c_uint) -> bool,

    pub transcribe_session_params_init: unsafe extern "C" fn(*mut transcribe_session_params),
    pub transcribe_session_init: unsafe extern "C" fn(
        *mut transcribe_model,
        *const transcribe_session_params,
        *mut *mut transcribe_session,
    ) -> c_uint,
    pub transcribe_session_free: unsafe extern "C" fn(*mut transcribe_session),
    pub transcribe_set_abort_callback:
        unsafe extern "C" fn(*mut transcribe_session, AbortCallback, *mut c_void),
    pub transcribe_run_params_init: unsafe extern "C" fn(*mut transcribe_run_params),
    pub transcribe_run: unsafe extern "C" fn(
        *mut transcribe_session,
        *const f32,
        c_int,
        *const transcribe_run_params,
    ) -> c_uint,
    pub transcribe_full_text: unsafe extern "C" fn(*const transcribe_session) -> *const c_char,
    pub transcribe_n_tokens: unsafe extern "C" fn(*const transcribe_session) -> c_int,
    pub transcribe_token_init: unsafe extern "C" fn(*mut transcribe_token),
    pub transcribe_get_token:
        unsafe extern "C" fn(*const transcribe_session, c_int, *mut transcribe_token) -> c_uint,

    pub transcribe_vad_session_params_init:
        unsafe extern "C" fn(*mut transcribe_vad_session_params),
    pub transcribe_vad_session_init: unsafe extern "C" fn(
        *mut transcribe_model,
        *const transcribe_vad_session_params,
        *mut *mut transcribe_vad_session,
    ) -> c_uint,
    pub transcribe_vad_session_free: unsafe extern "C" fn(*mut transcribe_vad_session),
    pub transcribe_vad_set_abort_callback:
        unsafe extern "C" fn(*mut transcribe_vad_session, AbortCallback, *mut c_void),
    pub transcribe_vad_params_init: unsafe extern "C" fn(*mut transcribe_vad_params),
    pub transcribe_vad_run: unsafe extern "C" fn(
        *mut transcribe_vad_session,
        *const f32,
        c_int,
        *const transcribe_vad_params,
    ) -> c_uint,
    pub transcribe_vad_result_init: unsafe extern "C" fn(*mut transcribe_vad_result),
    pub transcribe_vad_get_result:
        unsafe extern "C" fn(*const transcribe_vad_session, *mut transcribe_vad_result) -> c_uint,
    pub transcribe_vad_segment_init: unsafe extern "C" fn(*mut transcribe_vad_segment),
    pub transcribe_vad_get_segment: unsafe extern "C" fn(
        *const transcribe_vad_session,
        c_int,
        *mut transcribe_vad_segment,
    ) -> c_uint,

    pub transcribe_diarize_session_params_init:
        unsafe extern "C" fn(*mut transcribe_diarize_session_params),
    pub transcribe_diarize_session_init: unsafe extern "C" fn(
        *mut transcribe_model,
        *const transcribe_diarize_session_params,
        *mut *mut transcribe_diarize_session,
    ) -> c_uint,
    pub transcribe_diarize_session_free: unsafe extern "C" fn(*mut transcribe_diarize_session),
    pub transcribe_diarize_set_abort_callback:
        unsafe extern "C" fn(*mut transcribe_diarize_session, AbortCallback, *mut c_void),
    pub transcribe_diarize_params_init: unsafe extern "C" fn(*mut transcribe_diarize_params),
    pub transcribe_diarize_run: unsafe extern "C" fn(
        *mut transcribe_diarize_session,
        *const f32,
        c_int,
        *const transcribe_diarize_params,
    ) -> c_uint,
    pub transcribe_diarize_n_segments:
        unsafe extern "C" fn(*const transcribe_diarize_session) -> c_int,
    pub transcribe_speaker_segment_init: unsafe extern "C" fn(*mut transcribe_speaker_segment),
    pub transcribe_diarize_get_segment: unsafe extern "C" fn(
        *const transcribe_diarize_session,
        c_int,
        *mut transcribe_speaker_segment,
    ) -> c_uint,
}

pub struct TranscribeLib {
    pub fns: TranscribeFns,
    pub library_path: PathBuf,
    pub artifact_dir: PathBuf,
    pub version: String,
    _lib: Library,
}

pub const fn native_library_filename() -> &'static str {
    if cfg!(target_os = "macos") {
        "libtranscribe.dylib"
    } else if cfg!(target_os = "windows") {
        "transcribe.dll"
    } else {
        "libtranscribe.so"
    }
}

pub fn platform_release_tarballs(pref: BackendPreference) -> Vec<&'static str> {
    if cfg!(all(target_os = "macos", target_arch = "aarch64")) {
        vec!["transcribe-native-0.6.0-macos-arm64-metal.tar.gz"]
    } else if cfg!(all(target_os = "macos", target_arch = "x86_64")) {
        vec!["transcribe-native-0.6.0-macos-x86_64-cpu.tar.gz"]
    } else if cfg!(all(target_os = "linux", target_arch = "x86_64")) {
        match pref {
            BackendPreference::Cuda => vec!["transcribe-native-0.6.0-linux-x86_64-cuda.tar.gz"],
            BackendPreference::Cpu | BackendPreference::CpuAccel | BackendPreference::Vulkan => {
                vec!["transcribe-native-0.6.0-linux-x86_64-cpu-vulkan.tar.gz"]
            }
            _ => {
                if host_has_cuda_driver() {
                    vec![
                        "transcribe-native-0.6.0-linux-x86_64-cuda.tar.gz",
                        "transcribe-native-0.6.0-linux-x86_64-cpu-vulkan.tar.gz",
                    ]
                } else {
                    vec!["transcribe-native-0.6.0-linux-x86_64-cpu-vulkan.tar.gz"]
                }
            }
        }
    } else if cfg!(all(target_os = "linux", target_arch = "aarch64")) {
        vec!["transcribe-native-0.6.0-linux-aarch64-cpu-vulkan.tar.gz"]
    } else if cfg!(all(target_os = "windows", target_arch = "x86_64")) {
        match pref {
            BackendPreference::Cuda => vec!["transcribe-native-0.6.0-windows-x86_64-cuda.tar.gz"],
            BackendPreference::Cpu | BackendPreference::CpuAccel | BackendPreference::Vulkan => {
                vec!["transcribe-native-0.6.0-windows-x86_64-cpu-vulkan.tar.gz"]
            }
            _ => {
                if host_has_cuda_driver() {
                    vec![
                        "transcribe-native-0.6.0-windows-x86_64-cuda.tar.gz",
                        "transcribe-native-0.6.0-windows-x86_64-cpu-vulkan.tar.gz",
                    ]
                } else {
                    vec!["transcribe-native-0.6.0-windows-x86_64-cpu-vulkan.tar.gz"]
                }
            }
        }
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
    #[cfg(target_os = "windows")]
    {
        if let Some(sys_root) = std::env::var_os("SystemRoot") {
            return PathBuf::from(sys_root)
                .join("System32")
                .join("nvcuda.dll")
                .exists();
        }
        false
    }
    #[cfg(not(any(target_os = "linux", target_os = "windows")))]
    {
        false
    }
}

pub fn candidate_library_paths(
    configured_dir_or_file: Option<&Path>,
    models_cache_dir: &Path,
    pref: BackendPreference,
) -> Vec<PathBuf> {
    let lib_name = native_library_filename();
    if let Some(explicit) = configured_dir_or_file {
        if explicit.is_file() {
            return vec![explicit.to_path_buf()];
        }
        return vec![explicit.join(lib_name)];
    }

    let mut candidates = Vec::new();
    if let Ok(exe) = std::env::current_exe()
        && let Some(exe_dir) = exe.parent()
    {
        candidates.push(exe_dir.join("lib").join(lib_name));
        candidates.push(exe_dir.join("transcribe-native").join(lib_name));
        candidates.push(exe_dir.join(lib_name));
    }

    let native_cache_root = models_cache_dir
        .parent()
        .map(Path::to_path_buf)
        .unwrap_or_else(|| models_cache_dir.to_path_buf())
        .join("native");

    for tarball in platform_release_tarballs(pref) {
        let stem = tarball.trim_end_matches(".tar.gz");
        candidates.push(native_cache_root.join(stem).join(lib_name));
    }
    candidates.push(native_cache_root.join(lib_name));

    #[cfg(unix)]
    {
        candidates.push(PathBuf::from("/usr/local/lib/heard-local-infer").join(lib_name));
    }

    candidates
}

pub fn validate_contract_if_present(
    artifact_dir: &Path,
) -> Result<Option<NativeContract>, FfiError> {
    let contract_path = artifact_dir.join("contract.json");
    if !contract_path.is_file() {
        return Ok(None);
    }
    let raw = fs::read_to_string(&contract_path).map_err(|e| FfiError::ContractMismatch {
        path: contract_path.clone(),
        reason: format!("failed to read contract.json: {e}"),
    })?;
    let parsed: NativeContract =
        serde_json::from_str(&raw).map_err(|e| FfiError::ContractMismatch {
            path: contract_path.clone(),
            reason: format!("invalid contract.json: {e}"),
        })?;
    if parsed.version.trim() != EXPECTED_TRANSCRIBE_VERSION {
        return Err(FfiError::ContractMismatch {
            path: contract_path,
            reason: format!(
                "version {:?} != expected {:?}",
                parsed.version, EXPECTED_TRANSCRIBE_VERSION
            ),
        });
    }
    if parsed.header_hash.trim() != PUBLIC_HEADER_HASH {
        return Err(FfiError::ContractMismatch {
            path: contract_path,
            reason: format!(
                "header_hash {:?} != expected {:?}",
                parsed.header_hash, PUBLIC_HEADER_HASH
            ),
        });
    }
    Ok(Some(parsed))
}

unsafe fn load_sym<T: Copy>(
    lib: &Library,
    path: &Path,
    symbol: &'static str,
) -> Result<T, FfiError> {
    let sym =
        unsafe { lib.get::<T>(symbol.as_bytes()) }.map_err(|source| FfiError::MissingSymbol {
            path: path.to_path_buf(),
            symbol,
            source,
        })?;
    Ok(*sym)
}

unsafe fn open_shared_library(path: &Path) -> Result<Library, FfiError> {
    #[cfg(target_os = "windows")]
    {
        use libloading::os::windows::{
            LOAD_LIBRARY_SEARCH_DEFAULT_DIRS, LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR,
            Library as WinLibrary,
        };
        let win_lib = unsafe {
            WinLibrary::load_with_flags(
                path,
                LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR | LOAD_LIBRARY_SEARCH_DEFAULT_DIRS,
            )
        }
        .map_err(|source| FfiError::LoadLibrary {
            path: path.to_path_buf(),
            source,
        })?;
        Ok(Library::from(win_lib))
    }
    #[cfg(not(target_os = "windows"))]
    {
        unsafe { Library::new(path) }.map_err(|source| FfiError::LoadLibrary {
            path: path.to_path_buf(),
            source,
        })
    }
}

unsafe extern "C" fn silent_transcribe_log(
    level: c_uint,
    msg: *const c_char,
    _userdata: *mut c_void,
) {
    if msg.is_null() {
        return;
    }
    let text = unsafe { CStr::from_ptr(msg) }.to_string_lossy();
    let trimmed = text.trim();
    if trimmed.is_empty() {
        return;
    }
    match level {
        3 => tracing::error!(target: "transcribe_cpp", "{trimmed}"),
        2 => tracing::warn!(target: "transcribe_cpp", "{trimmed}"),
        _ => tracing::debug!(target: "transcribe_cpp", "{trimmed}"),
    }
}

impl TranscribeLib {
    pub fn load_from_path(library_path: &Path) -> Result<Self, FfiError> {
        if !library_path.is_file() {
            return Err(FfiError::NotFound {
                searched: library_path.display().to_string(),
            });
        }
        let canonical_lib =
            fs::canonicalize(library_path).unwrap_or_else(|_| library_path.to_path_buf());
        let artifact_dir = canonical_lib
            .parent()
            .map(Path::to_path_buf)
            .unwrap_or_else(|| PathBuf::from("."));

        validate_contract_if_present(&artifact_dir)?;

        let lib = unsafe { open_shared_library(&canonical_lib)? };

        let fns = unsafe {
            TranscribeFns {
                transcribe_version: load_sym(&lib, &canonical_lib, "transcribe_version")?,
                transcribe_status_string: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_status_string",
                )?,
                transcribe_abi_struct_size: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_abi_struct_size",
                )?,
                transcribe_abi_struct_align: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_abi_struct_align",
                )?,
                transcribe_log_set: load_sym(&lib, &canonical_lib, "transcribe_log_set")?,
                transcribe_init_backends: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_init_backends",
                )?,
                transcribe_device_count: load_sym(&lib, &canonical_lib, "transcribe_device_count")?,
                transcribe_device_get: load_sym(&lib, &canonical_lib, "transcribe_device_get")?,
                transcribe_device_info_init: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_device_info_init",
                )?,
                transcribe_device_get_info: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_device_get_info",
                )?,
                transcribe_backend_available: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_backend_available",
                )?,
                transcribe_model_load_params_init: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_model_load_params_init",
                )?,
                transcribe_model_load_file: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_model_load_file",
                )?,
                transcribe_model_free: load_sym(&lib, &canonical_lib, "transcribe_model_free")?,
                transcribe_model_roles: load_sym(&lib, &canonical_lib, "transcribe_model_roles")?,
                transcribe_model_backend: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_model_backend",
                )?,
                transcribe_model_supports: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_model_supports",
                )?,
                transcribe_session_params_init: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_session_params_init",
                )?,
                transcribe_session_init: load_sym(&lib, &canonical_lib, "transcribe_session_init")?,
                transcribe_session_free: load_sym(&lib, &canonical_lib, "transcribe_session_free")?,
                transcribe_set_abort_callback: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_set_abort_callback",
                )?,
                transcribe_run_params_init: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_run_params_init",
                )?,
                transcribe_run: load_sym(&lib, &canonical_lib, "transcribe_run")?,
                transcribe_full_text: load_sym(&lib, &canonical_lib, "transcribe_full_text")?,
                transcribe_n_tokens: load_sym(&lib, &canonical_lib, "transcribe_n_tokens")?,
                transcribe_token_init: load_sym(&lib, &canonical_lib, "transcribe_token_init")?,
                transcribe_get_token: load_sym(&lib, &canonical_lib, "transcribe_get_token")?,
                transcribe_vad_session_params_init: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_vad_session_params_init",
                )?,
                transcribe_vad_session_init: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_vad_session_init",
                )?,
                transcribe_vad_session_free: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_vad_session_free",
                )?,
                transcribe_vad_set_abort_callback: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_vad_set_abort_callback",
                )?,
                transcribe_vad_params_init: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_vad_params_init",
                )?,
                transcribe_vad_run: load_sym(&lib, &canonical_lib, "transcribe_vad_run")?,
                transcribe_vad_result_init: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_vad_result_init",
                )?,
                transcribe_vad_get_result: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_vad_get_result",
                )?,
                transcribe_vad_segment_init: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_vad_segment_init",
                )?,
                transcribe_vad_get_segment: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_vad_get_segment",
                )?,
                transcribe_diarize_session_params_init: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_diarize_session_params_init",
                )?,
                transcribe_diarize_session_init: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_diarize_session_init",
                )?,
                transcribe_diarize_session_free: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_diarize_session_free",
                )?,
                transcribe_diarize_set_abort_callback: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_diarize_set_abort_callback",
                )?,
                transcribe_diarize_params_init: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_diarize_params_init",
                )?,
                transcribe_diarize_run: load_sym(&lib, &canonical_lib, "transcribe_diarize_run")?,
                transcribe_diarize_n_segments: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_diarize_n_segments",
                )?,
                transcribe_speaker_segment_init: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_speaker_segment_init",
                )?,
                transcribe_diarize_get_segment: load_sym(
                    &lib,
                    &canonical_lib,
                    "transcribe_diarize_get_segment",
                )?,
            }
        };

        let ver_ptr = unsafe { (fns.transcribe_version)() };
        let version = unsafe { cstr_to_string(ver_ptr) };
        if version != EXPECTED_TRANSCRIBE_VERSION {
            return Err(FfiError::AbiMismatch {
                path: canonical_lib,
                reason: format!(
                    "runtime transcribe_version() = {version:?}, expected {EXPECTED_TRANSCRIBE_VERSION:?}"
                ),
            });
        }

        verify_abi_layouts(&fns, &canonical_lib)?;

        unsafe {
            (fns.transcribe_log_set)(Some(silent_transcribe_log), std::ptr::null_mut());
        }

        let dir_str = artifact_dir.to_str().ok_or_else(|| FfiError::AbiMismatch {
            path: canonical_lib.clone(),
            reason: "artifact_dir is not valid UTF-8".to_owned(),
        })?;
        let dir_cstr = CString::new(dir_str).map_err(|_| FfiError::AbiMismatch {
            path: canonical_lib.clone(),
            reason: "artifact_dir contains NUL byte".to_owned(),
        })?;

        let init_status = unsafe { (fns.transcribe_init_backends)(dir_cstr.as_ptr()) };
        if init_status != TRANSCRIBE_OK {
            return Err(status_err(&fns, "init_backends", init_status));
        }

        Ok(Self {
            fns,
            library_path: canonical_lib,
            artifact_dir,
            version,
            _lib: lib,
        })
    }

    pub fn check_status(&self, context: &'static str, code: c_uint) -> Result<(), FfiError> {
        if code == TRANSCRIBE_OK {
            Ok(())
        } else {
            Err(status_err(&self.fns, context, code))
        }
    }

    pub fn detected_primary_device(&self, pref: BackendPreference) -> String {
        if pref != BackendPreference::Auto {
            let req = backend_pref_to_raw(pref);
            if unsafe { (self.fns.transcribe_backend_available)(req) } {
                return pref.as_str().to_owned();
            }
        }
        let count = unsafe { (self.fns.transcribe_device_count)() };
        let mut best_kind: Option<String> = None;
        let mut best_rank = 0;
        for idx in 0..count {
            let dev = unsafe { (self.fns.transcribe_device_get)(idx) };
            if dev.is_null() {
                continue;
            }
            let mut info: transcribe_device_info = unsafe { std::mem::zeroed() };
            unsafe { (self.fns.transcribe_device_info_init)(&mut info) };
            if unsafe { (self.fns.transcribe_device_get_info)(dev, &mut info) } != TRANSCRIBE_OK {
                continue;
            }
            let kind = unsafe { cstr_to_string(info.kind) };
            let rank = match kind.as_str() {
                "metal" | "cuda" | "rocm" => 4,
                "vulkan" => 3,
                "accel" => 2,
                "cpu" => 1,
                _ => 0,
            };
            if rank > best_rank {
                best_rank = rank;
                best_kind = Some(kind);
            }
        }
        best_kind.unwrap_or_else(|| "cpu".to_owned())
    }
}

pub fn backend_pref_to_raw(pref: BackendPreference) -> c_uint {
    match pref {
        BackendPreference::Auto => TRANSCRIBE_BACKEND_AUTO,
        BackendPreference::Metal => TRANSCRIBE_BACKEND_METAL,
        BackendPreference::Cuda => TRANSCRIBE_BACKEND_CUDA,
        BackendPreference::Vulkan => TRANSCRIBE_BACKEND_VULKAN,
        BackendPreference::Cpu => TRANSCRIBE_BACKEND_CPU,
        BackendPreference::CpuAccel => TRANSCRIBE_BACKEND_CPU_ACCEL,
    }
}

/// Converts a nullable C string pointer into an owned Rust `String`.
///
/// # Safety
/// If `ptr` is non-null, it must point to a valid NUL-terminated C string that remains alive for
/// the duration of this call.
pub unsafe fn cstr_to_string(ptr: *const c_char) -> String {
    if ptr.is_null() {
        return String::new();
    }
    unsafe { CStr::from_ptr(ptr) }
        .to_string_lossy()
        .into_owned()
}

fn status_err(fns: &TranscribeFns, context: &'static str, code: c_uint) -> FfiError {
    let msg_ptr = unsafe { (fns.transcribe_status_string)(code as c_int) };
    FfiError::Status {
        context,
        code,
        message: unsafe { cstr_to_string(msg_ptr) },
    }
}

fn verify_abi_layouts(fns: &TranscribeFns, path: &Path) -> Result<(), FfiError> {
    let checks: &[(&str, c_uint, usize, usize)] = &[
        (
            "transcribe_model_load_params",
            ABI_MODEL_LOAD_PARAMS,
            std::mem::size_of::<transcribe_model_load_params>(),
            std::mem::align_of::<transcribe_model_load_params>(),
        ),
        (
            "transcribe_session_params",
            ABI_SESSION_PARAMS,
            std::mem::size_of::<transcribe_session_params>(),
            std::mem::align_of::<transcribe_session_params>(),
        ),
        (
            "transcribe_run_params",
            ABI_RUN_PARAMS,
            std::mem::size_of::<transcribe_run_params>(),
            std::mem::align_of::<transcribe_run_params>(),
        ),
        (
            "transcribe_token",
            ABI_TOKEN,
            std::mem::size_of::<transcribe_token>(),
            std::mem::align_of::<transcribe_token>(),
        ),
        (
            "transcribe_device_info",
            ABI_DEVICE_INFO,
            std::mem::size_of::<transcribe_device_info>(),
            std::mem::align_of::<transcribe_device_info>(),
        ),
        (
            "transcribe_speaker_segment",
            ABI_SPEAKER_SEGMENT,
            std::mem::size_of::<transcribe_speaker_segment>(),
            std::mem::align_of::<transcribe_speaker_segment>(),
        ),
        (
            "transcribe_diarize_session_params",
            ABI_DIARIZE_SESSION_PARAMS,
            std::mem::size_of::<transcribe_diarize_session_params>(),
            std::mem::align_of::<transcribe_diarize_session_params>(),
        ),
        (
            "transcribe_diarize_params",
            ABI_DIARIZE_PARAMS,
            std::mem::size_of::<transcribe_diarize_params>(),
            std::mem::align_of::<transcribe_diarize_params>(),
        ),
        (
            "transcribe_vad_session_params",
            ABI_VAD_SESSION_PARAMS,
            std::mem::size_of::<transcribe_vad_session_params>(),
            std::mem::align_of::<transcribe_vad_session_params>(),
        ),
        (
            "transcribe_vad_params",
            ABI_VAD_PARAMS,
            std::mem::size_of::<transcribe_vad_params>(),
            std::mem::align_of::<transcribe_vad_params>(),
        ),
        (
            "transcribe_vad_result",
            ABI_VAD_RESULT,
            std::mem::size_of::<transcribe_vad_result>(),
            std::mem::align_of::<transcribe_vad_result>(),
        ),
        (
            "transcribe_vad_segment",
            ABI_VAD_SEGMENT,
            std::mem::size_of::<transcribe_vad_segment>(),
            std::mem::align_of::<transcribe_vad_segment>(),
        ),
    ];

    let mut mismatches = Vec::new();
    for &(name, abi_id, rust_size, rust_align) in checks {
        let native_size = unsafe { (fns.transcribe_abi_struct_size)(abi_id) };
        let native_align = unsafe { (fns.transcribe_abi_struct_align)(abi_id) };
        if native_size != rust_size || native_align != rust_align {
            mismatches.push(format!(
                "{name} (id={abi_id}): rust=({rust_size}, align {rust_align}) != native=({native_size}, align {native_align})"
            ));
        }
    }
    if !mismatches.is_empty() {
        return Err(FfiError::AbiMismatch {
            path: path.to_path_buf(),
            reason: mismatches.join("; "),
        });
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn contract_validation_rejects_bad_hash_and_version() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(
            dir.path().join("contract.json"),
            r#"{"version":"0.6.0","header_hash":"deadbeef00000000"}"#,
        )
        .unwrap();
        let err = validate_contract_if_present(dir.path()).unwrap_err();
        assert!(err.to_string().contains("header_hash"), "err={err}");

        fs::write(
            dir.path().join("contract.json"),
            r#"{"version":"0.5.0","header_hash":"bbf5386cbd965136"}"#,
        )
        .unwrap();
        let err = validate_contract_if_present(dir.path()).unwrap_err();
        assert!(err.to_string().contains("version"), "err={err}");

        fs::write(
            dir.path().join("contract.json"),
            r#"{"version":"0.6.0","header_hash":"bbf5386cbd965136","backends":["metal","cpu"]}"#,
        )
        .unwrap();
        let ok = validate_contract_if_present(dir.path()).unwrap().unwrap();
        assert_eq!(ok.version, "0.6.0");
    }

    #[test]
    fn loads_local_metal_libtranscribe_when_present() {
        let local_metal = Path::new(
            "/Users/dur/.gemini/antigravity-cli/brain/309a443e-39d5-4815-ad46-1cac490b9185/scratch/tcpp-bench/transcribe-native-macos-arm64-metal/libtranscribe.dylib",
        );
        if !local_metal.is_file() {
            return;
        }
        let lib = TranscribeLib::load_from_path(local_metal).expect("load prebuilt Metal dylib");
        assert_eq!(lib.version, "0.6.0");
        assert_eq!(
            lib.detected_primary_device(BackendPreference::Auto),
            "metal"
        );
    }
}
