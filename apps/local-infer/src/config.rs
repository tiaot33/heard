use std::collections::HashMap;
use std::env;
use std::fs;
use std::path::{Path, PathBuf};

use clap::Parser;
use serde::{Deserialize, Serialize};
use thiserror::Error;

pub const EXIT_CODE_CONFIG_ERROR: i32 = 2;

pub const DEFAULT_LISTEN_ADDR: &str = "127.0.0.1:8090";
pub const SERVICE_IDENTITY: &str = "heard-local-infer";
pub const DEFAULT_MAX_UPLOAD_BYTES: u64 = 512 * 1024 * 1024; // 512 MiB
pub const DEFAULT_UPLOAD_TIMEOUT_SEC: u64 = 120;
pub const DEFAULT_MAX_QUEUE_SIZE: usize = 1;
pub const DEFAULT_IDLE_UNLOAD_SEC: u64 = 180; // 3 minutes (0 disables auto-unload)
pub const DEFAULT_FFMPEG_BIN: &str = "ffmpeg";
pub const DEFAULT_LOG_LEVEL: &str = "info";
pub const DEFAULT_HF_ENDPOINT: &str = "https://huggingface.co";

pub const DEFAULT_VAD_REPO: &str = "handy-computer/silero-vad-v6.2-gguf";
pub const DEFAULT_VAD_FILE: &str = "silero-vad-v6.2-F32.gguf";
pub const DEFAULT_ASR_REPO: &str = "handy-computer/qwen3-asr-1.7b-gguf";
pub const DEFAULT_ASR_FILE: &str = "Qwen3-ASR-1.7B-Q8_0.gguf";
pub const DEFAULT_DIAR_REPO: &str = "handy-computer/Nemotron-3-Diarization-gguf";
pub const DEFAULT_DIAR_FILE: &str = "Nemotron-3-Diarization-BF16.gguf";
pub const DEFAULT_VOICEPRINT_MODEL_ID: &str = "wespeaker-cnceleb-resnet34-lm-v1";
pub const DEFAULT_VOICEPRINT_REPO: &str = "Wespeaker/wespeaker-cnceleb-resnet34-LM";
pub const DEFAULT_VOICEPRINT_FILE: &str = "cnceleb_resnet34_LM.onnx";

#[derive(Debug, Error)]
pub enum ConfigError {
    #[error("failed to read config file {path}: {source}")]
    ReadFile {
        path: PathBuf,
        #[source]
        source: std::io::Error,
    },
    #[error("invalid YAML config: {0}")]
    Yaml(String),
    #[error("invalid environment variable {key}={value:?}: {reason}")]
    Env {
        key: String,
        value: String,
        reason: String,
    },
    #[error("config validation failed: {0}")]
    Validation(String),
}

#[derive(Debug, Clone, Default, Parser)]
#[command(
    name = "heard-local-infer",
    version,
    about = "Stateless local ASR + within-session speaker diarization service backed by transcribe.cpp"
)]
pub struct CliArgs {
    /// Path to YAML configuration file (auto-discovers ./config.yaml or platform config dir when omitted)
    #[arg(long)]
    pub config: Option<PathBuf>,

    /// Bind listen address in host:port form (overrides config & env; default: 127.0.0.1:8090)
    #[arg(long = "listen-addr")]
    pub listen_addr: Option<String>,

    /// Eagerly download (if enabled) and load all GGUF models at startup
    #[arg(long, num_args = 0..=1, default_missing_value = "true")]
    pub preload: Option<bool>,

    /// Unload models after N seconds of inactivity (0 disables auto-unload; default: 180)
    #[arg(long = "idle-unload-sec")]
    pub idle_unload_sec: Option<u64>,

    /// Log level filter (trace, debug, info, warn, error)
    #[arg(long = "log-level")]
    pub log_level: Option<String>,

    /// Internal hidden flag: run as isolated GPU inference child worker over stdio pipes
    #[arg(long = "internal-worker", hide = true, default_value_t = false)]
    pub internal_worker: bool,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize, Default)]
#[serde(rename_all = "snake_case")]
pub enum BackendPreference {
    #[default]
    Auto,
    Metal,
    Cuda,
    Vulkan,
    Cpu,
    CpuAccel,
}

impl BackendPreference {
    pub fn parse_str(raw: &str) -> Result<Self, String> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "auto" => Ok(Self::Auto),
            "metal" | "mps" => Ok(Self::Metal),
            "cuda" => Ok(Self::Cuda),
            "vulkan" => Ok(Self::Vulkan),
            "cpu" => Ok(Self::Cpu),
            "cpu_accel" | "cpu-accel" => Ok(Self::CpuAccel),
            other => Err(format!(
                "unsupported backend {other:?}; expected one of: auto, metal, cuda, vulkan, cpu, cpu_accel"
            )),
        }
    }

    pub fn as_str(self) -> &'static str {
        match self {
            Self::Auto => "auto",
            Self::Metal => "metal",
            Self::Cuda => "cuda",
            Self::Vulkan => "vulkan",
            Self::Cpu => "cpu",
            Self::CpuAccel => "cpu_accel",
        }
    }
}

#[derive(Debug, Clone, Serialize)]
pub struct Config {
    pub server: ServerConfig,
    pub auth: AuthConfig,
    pub models: ModelsConfig,
    pub pipeline: PipelineConfig,
}

#[derive(Debug, Clone, Serialize)]
pub struct ServerConfig {
    pub listen_addr: String,
    pub temp_dir: PathBuf,
    pub max_upload_bytes: u64,
    pub upload_timeout_sec: u64,
    pub max_queue_size: usize,
    pub ffmpeg_bin: String,
    pub preload: bool,
    pub idle_unload_sec: u64,
    pub log_level: String,
}

#[derive(Debug, Clone, Serialize)]
pub struct AuthConfig {
    pub api_key: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ModelsConfig {
    pub cache_dir: PathBuf,
    pub native_lib_dir: Option<PathBuf>,
    pub auto_download: bool,
    pub hf_endpoint: String,
    pub backend: BackendPreference,
    pub threads: i32,
    pub vad_repo: String,
    pub vad_file: String,
    pub vad_path: Option<PathBuf>,
    pub asr_repo: String,
    pub asr_file: String,
    pub asr_path: Option<PathBuf>,
    pub diar_repo: String,
    pub diar_file: String,
    pub diar_path: Option<PathBuf>,
    pub voiceprint_model_id: String,
    pub voiceprint_repo: String,
    pub voiceprint_file: String,
    pub voiceprint_path: Option<PathBuf>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize, Default)]
#[serde(rename_all = "snake_case")]
pub enum NearfieldFilterMode {
    #[default]
    Request,
    Always,
    Off,
}

impl NearfieldFilterMode {
    pub fn parse_str(raw: &str) -> Result<Self, String> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "request" => Ok(Self::Request),
            "always" => Ok(Self::Always),
            "off" => Ok(Self::Off),
            other => Err(format!(
                "unsupported pipeline.nearfield_filter_mode {other:?}; expected one of: request, always, off"
            )),
        }
    }

    pub fn as_str(self) -> &'static str {
        match self {
            Self::Request => "request",
            Self::Always => "always",
            Self::Off => "off",
        }
    }

    pub fn resolve(self, requested: Option<bool>) -> bool {
        match self {
            Self::Off => false,
            Self::Always => true,
            Self::Request => requested.unwrap_or(false),
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PipelineConfig {
    pub vad_threshold: f64,
    pub vad_min_speech_ms: i32,
    pub vad_min_silence_ms: i32,
    pub vad_speech_pad_ms: i32,
    pub max_chunk_sec: f64,
    pub merge_gap_sec: f64,
    pub overlap_sec: f64,
    pub turn_min_overlap_sec: f64,
    pub turn_min_slice_sec: f64,
    pub merge_pause_sec: f64,
    pub max_merged_sec: f64,
    #[serde(default)]
    pub nearfield_filter_mode: NearfieldFilterMode,
    pub nearfield_anchor_db: f64,
    pub nearfield_anchor_min_ms: i32,
    pub nearfield_keep_db: f64,
    pub nearfield_window_sec: f64,
}

impl Default for PipelineConfig {
    fn default() -> Self {
        Self {
            vad_threshold: 0.5,
            vad_min_speech_ms: 150,
            vad_min_silence_ms: 800,
            vad_speech_pad_ms: 200,
            max_chunk_sec: 28.0,
            merge_gap_sec: 3.0,
            overlap_sec: 1.5,
            turn_min_overlap_sec: 0.10,
            turn_min_slice_sec: 0.08,
            merge_pause_sec: 0.8,
            max_merged_sec: 30.0,
            nearfield_filter_mode: NearfieldFilterMode::Request,
            nearfield_anchor_db: -24.0,
            nearfield_anchor_min_ms: 400,
            nearfield_keep_db: -34.0,
            nearfield_window_sec: 45.0,
        }
    }
}

#[derive(Debug, Default, Deserialize)]
#[serde(deny_unknown_fields)]
struct RawYamlConfig {
    #[serde(default)]
    server: RawServerConfig,
    #[serde(default)]
    auth: RawAuthConfig,
    #[serde(default)]
    models: RawModelsConfig,
    #[serde(default)]
    pipeline: RawPipelineConfig,
}

#[derive(Debug, Default, Deserialize)]
#[serde(deny_unknown_fields)]
struct RawServerConfig {
    listen_addr: Option<String>,
    temp_dir: Option<PathBuf>,
    max_upload_bytes: Option<u64>,
    upload_timeout_sec: Option<u64>,
    max_queue_size: Option<usize>,
    ffmpeg_bin: Option<String>,
    preload: Option<bool>,
    idle_unload_sec: Option<u64>,
    log_level: Option<String>,
}

#[derive(Debug, Default, Deserialize)]
#[serde(deny_unknown_fields)]
struct RawAuthConfig {
    api_key: Option<String>,
}

#[derive(Debug, Default, Deserialize)]
#[serde(deny_unknown_fields)]
struct RawModelsConfig {
    cache_dir: Option<PathBuf>,
    native_lib_dir: Option<PathBuf>,
    auto_download: Option<bool>,
    backend: Option<String>,
    threads: Option<i32>,
    vad_repo: Option<String>,
    vad_file: Option<String>,
    vad_path: Option<PathBuf>,
    asr_repo: Option<String>,
    asr_file: Option<String>,
    asr_path: Option<PathBuf>,
    diar_repo: Option<String>,
    diar_file: Option<String>,
    diar_path: Option<PathBuf>,
    voiceprint_model_id: Option<String>,
    voiceprint_repo: Option<String>,
    voiceprint_file: Option<String>,
    voiceprint_path: Option<PathBuf>,
}

#[derive(Debug, Default, Deserialize)]
#[serde(deny_unknown_fields)]
struct RawPipelineConfig {
    vad_threshold: Option<f64>,
    vad_min_speech_ms: Option<i32>,
    vad_min_silence_ms: Option<i32>,
    vad_speech_pad_ms: Option<i32>,
    max_chunk_sec: Option<f64>,
    merge_gap_sec: Option<f64>,
    overlap_sec: Option<f64>,
    turn_min_overlap_sec: Option<f64>,
    turn_min_slice_sec: Option<f64>,
    merge_pause_sec: Option<f64>,
    max_merged_sec: Option<f64>,
    nearfield_filter_mode: Option<String>,
    nearfield_anchor_db: Option<f64>,
    nearfield_anchor_min_ms: Option<i32>,
    nearfield_keep_db: Option<f64>,
    nearfield_window_sec: Option<f64>,
}

pub fn default_base_cache_dir() -> PathBuf {
    if let Some(home) = env::var_os("HOME").or_else(|| env::var_os("USERPROFILE")) {
        return PathBuf::from(home).join(".cache").join("heard-local-infer");
    }
    if let Some(local_app_data) = env::var_os("LOCALAPPDATA") {
        return PathBuf::from(local_app_data).join("heard-local-infer");
    }
    PathBuf::from(".heard-local-infer-cache")
}

pub fn default_config_candidates_from(
    cwd: Option<&Path>,
    env_map: &HashMap<String, String>,
) -> Vec<PathBuf> {
    let mut candidates = Vec::new();
    if let Some(dir) = cwd {
        candidates.push(dir.join("config.yaml"));
    }
    #[cfg(windows)]
    {
        if let Some(app_data) = non_empty_env(env_map, "APPDATA") {
            candidates.push(
                PathBuf::from(app_data)
                    .join("heard-local-infer")
                    .join("config.yaml"),
            );
        }
    }
    if let Some(xdg) = non_empty_env(env_map, "XDG_CONFIG_HOME") {
        candidates.push(
            PathBuf::from(xdg)
                .join("heard-local-infer")
                .join("config.yaml"),
        );
    }
    if let Some(home) =
        non_empty_env(env_map, "HOME").or_else(|| non_empty_env(env_map, "USERPROFILE"))
    {
        candidates.push(
            PathBuf::from(home)
                .join(".config")
                .join("heard-local-infer")
                .join("config.yaml"),
        );
    }
    candidates
}

pub fn discover_default_config_path(
    cwd: Option<&Path>,
    env_map: &HashMap<String, String>,
) -> Option<PathBuf> {
    default_config_candidates_from(cwd, env_map)
        .into_iter()
        .find(|p| p.is_file())
}

pub fn parse_listen_addr(raw: &str) -> Result<(String, u16), String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Err("server.listen_addr must not be empty".to_owned());
    }
    let (host, port_str) = if let Some(rest) = trimmed.strip_prefix('[') {
        let Some((h, after)) = rest.split_once("]:") else {
            return Err(format!(
                "server.listen_addr {trimmed:?} must be in host:port or [ipv6]:port form"
            ));
        };
        (h, after)
    } else {
        let Some((h, p)) = trimmed.rsplit_once(':') else {
            return Err(format!(
                "server.listen_addr {trimmed:?} must be in host:port form (e.g. 127.0.0.1:8090)"
            ));
        };
        if h.contains(':') {
            return Err(format!(
                "IPv6 server.listen_addr {trimmed:?} must bracket the host (e.g. [::1]:8090)"
            ));
        }
        (h, p)
    };
    let host = host.trim();
    if host.is_empty() {
        return Err(format!(
            "server.listen_addr {trimmed:?} must include a non-empty host"
        ));
    }
    let port = port_str.trim().parse::<u16>().map_err(|_| {
        format!("server.listen_addr {trimmed:?} has invalid TCP port {port_str:?}")
    })?;
    Ok((host.to_owned(), port))
}

pub fn is_loopback_listen_addr(addr: &str) -> bool {
    let Ok((host, _)) = parse_listen_addr(addr) else {
        return false;
    };
    if host.eq_ignore_ascii_case("localhost") {
        return true;
    }
    host.parse::<std::net::IpAddr>()
        .is_ok_and(|ip| ip.is_loopback())
}

impl Config {
    pub fn load(cli: &CliArgs) -> Result<Self, ConfigError> {
        let env_map: HashMap<String, String> = env::vars().collect();
        let cwd = env::current_dir().ok();
        Self::load_with_context(cli, cwd.as_deref(), &env_map)
    }

    pub fn load_with_context(
        cli: &CliArgs,
        cwd: Option<&Path>,
        env_map: &HashMap<String, String>,
    ) -> Result<Self, ConfigError> {
        let explicit_path = cli.config.clone().or_else(|| {
            env_map
                .get("LOCAL_INFER_CONFIG")
                .map(|s| s.trim())
                .filter(|s| !s.is_empty())
                .map(PathBuf::from)
        });
        let config_path = match explicit_path {
            Some(path) => Some(path),
            None => discover_default_config_path(cwd, env_map),
        };
        let yaml_text = match config_path {
            Some(path) => {
                Some(
                    fs::read_to_string(&path).map_err(|source| ConfigError::ReadFile {
                        path: path.clone(),
                        source,
                    })?,
                )
            }
            None => None,
        };
        Self::from_sources(cli, yaml_text.as_deref(), env_map)
    }

    pub fn is_loopback_no_key(&self) -> bool {
        self.auth.api_key.trim().is_empty() && is_loopback_listen_addr(&self.server.listen_addr)
    }

    pub fn from_sources(
        cli: &CliArgs,
        yaml_text: Option<&str>,
        env_map: &HashMap<String, String>,
    ) -> Result<Self, ConfigError> {
        let raw: RawYamlConfig = match yaml_text {
            Some(text) if !text.trim().is_empty() => {
                serde_yaml_ng::from_str(text).map_err(|e| ConfigError::Yaml(e.to_string()))?
            }
            _ => RawYamlConfig::default(),
        };

        let base_cache = default_base_cache_dir();

        // Cache dir first so default temp_dir can live safely beside it instead of shared /tmp.
        let cache_dir = parse_env_path(env_map, "LOCAL_INFER_CACHE_DIR")
            .or(raw.models.cache_dir)
            .unwrap_or_else(|| base_cache.join("models"));

        let default_temp_dir = cache_dir
            .parent()
            .map(Path::to_path_buf)
            .unwrap_or(base_cache)
            .join("tmp");

        let listen_addr = cli
            .listen_addr
            .clone()
            .or_else(|| non_empty_env(env_map, "LOCAL_INFER_LISTEN_ADDR"))
            .or(raw.server.listen_addr)
            .unwrap_or_else(|| DEFAULT_LISTEN_ADDR.to_owned());

        let preload = match cli.preload {
            Some(v) => v,
            None => match parse_env_bool(env_map, "LOCAL_INFER_PRELOAD")? {
                Some(v) => v,
                None => raw.server.preload.unwrap_or(false),
            },
        };

        let idle_unload_sec = match cli.idle_unload_sec {
            Some(s) => s,
            None => match parse_env_num::<u64>(env_map, "LOCAL_INFER_IDLE_UNLOAD_SEC")? {
                Some(s) => s,
                None => raw
                    .server
                    .idle_unload_sec
                    .unwrap_or(DEFAULT_IDLE_UNLOAD_SEC),
            },
        };

        let log_level = cli
            .log_level
            .clone()
            .or_else(|| non_empty_env(env_map, "LOCAL_INFER_LOG_LEVEL"))
            .or(raw.server.log_level)
            .unwrap_or_else(|| DEFAULT_LOG_LEVEL.to_owned());

        let temp_dir = parse_env_path(env_map, "LOCAL_INFER_TEMP_DIR")
            .or(raw.server.temp_dir)
            .unwrap_or(default_temp_dir);

        let max_upload_bytes = parse_env_num::<u64>(env_map, "LOCAL_INFER_MAX_UPLOAD_BYTES")?
            .or(raw.server.max_upload_bytes)
            .unwrap_or(DEFAULT_MAX_UPLOAD_BYTES);

        let upload_timeout_sec = parse_env_num::<u64>(env_map, "LOCAL_INFER_UPLOAD_TIMEOUT_SEC")?
            .or(raw.server.upload_timeout_sec)
            .unwrap_or(DEFAULT_UPLOAD_TIMEOUT_SEC);

        let max_queue_size = parse_env_num::<usize>(env_map, "LOCAL_INFER_MAX_QUEUE_SIZE")?
            .or(raw.server.max_queue_size)
            .unwrap_or(DEFAULT_MAX_QUEUE_SIZE);

        let ffmpeg_bin = non_empty_env(env_map, "LOCAL_INFER_FFMPEG_BIN")
            .or(raw.server.ffmpeg_bin)
            .unwrap_or_else(|| DEFAULT_FFMPEG_BIN.to_owned());

        let api_key = env_map
            .get("LOCAL_INFER_API_KEY")
            .cloned()
            .or(raw.auth.api_key)
            .unwrap_or_default();

        let native_lib_dir = parse_env_path(env_map, "LOCAL_INFER_NATIVE_LIB_DIR")
            .or_else(|| parse_env_path(env_map, "TRANSCRIBE_LIBRARY"))
            .or(raw.models.native_lib_dir);

        let auto_download = parse_env_bool(env_map, "LOCAL_INFER_AUTO_DOWNLOAD")?
            .or(raw.models.auto_download)
            .unwrap_or(true);

        let hf_endpoint =
            non_empty_env(env_map, "HF_ENDPOINT").unwrap_or_else(|| DEFAULT_HF_ENDPOINT.to_owned());

        let backend = if let Some(raw_env) = non_empty_env(env_map, "LOCAL_INFER_BACKEND") {
            BackendPreference::parse_str(&raw_env).map_err(|reason| ConfigError::Env {
                key: "LOCAL_INFER_BACKEND".to_owned(),
                value: raw_env,
                reason,
            })?
        } else if let Some(raw_yaml) = raw.models.backend {
            BackendPreference::parse_str(&raw_yaml).map_err(ConfigError::Validation)?
        } else {
            BackendPreference::Auto
        };

        let threads = parse_env_num::<i32>(env_map, "LOCAL_INFER_THREADS")?
            .or(raw.models.threads)
            .unwrap_or(0);

        let vad_repo = raw
            .models
            .vad_repo
            .unwrap_or_else(|| DEFAULT_VAD_REPO.to_owned());
        let vad_file = raw
            .models
            .vad_file
            .unwrap_or_else(|| DEFAULT_VAD_FILE.to_owned());
        let vad_path = parse_env_path(env_map, "LOCAL_INFER_VAD_PATH").or(raw.models.vad_path);

        let asr_repo = raw
            .models
            .asr_repo
            .unwrap_or_else(|| DEFAULT_ASR_REPO.to_owned());
        let asr_file = raw
            .models
            .asr_file
            .unwrap_or_else(|| DEFAULT_ASR_FILE.to_owned());
        let asr_path = parse_env_path(env_map, "LOCAL_INFER_ASR_PATH").or(raw.models.asr_path);

        let diar_repo = raw
            .models
            .diar_repo
            .unwrap_or_else(|| DEFAULT_DIAR_REPO.to_owned());
        let diar_file = raw
            .models
            .diar_file
            .unwrap_or_else(|| DEFAULT_DIAR_FILE.to_owned());
        let diar_path = parse_env_path(env_map, "LOCAL_INFER_DIAR_PATH").or(raw.models.diar_path);

        let voiceprint_model_id = non_empty_env(env_map, "LOCAL_INFER_VOICEPRINT_MODEL_ID")
            .or(raw.models.voiceprint_model_id)
            .unwrap_or_else(|| DEFAULT_VOICEPRINT_MODEL_ID.to_owned());
        let voiceprint_repo = raw
            .models
            .voiceprint_repo
            .unwrap_or_else(|| DEFAULT_VOICEPRINT_REPO.to_owned());
        let voiceprint_file = raw
            .models
            .voiceprint_file
            .unwrap_or_else(|| DEFAULT_VOICEPRINT_FILE.to_owned());
        let voiceprint_path =
            parse_env_path(env_map, "LOCAL_INFER_VOICEPRINT_PATH").or(raw.models.voiceprint_path);

        let defaults = PipelineConfig::default();
        let nearfield_filter_mode = match raw.pipeline.nearfield_filter_mode {
            Some(raw_mode) => {
                NearfieldFilterMode::parse_str(&raw_mode).map_err(ConfigError::Validation)?
            }
            None => defaults.nearfield_filter_mode,
        };
        let pipeline = PipelineConfig {
            vad_threshold: raw.pipeline.vad_threshold.unwrap_or(defaults.vad_threshold),
            vad_min_speech_ms: raw
                .pipeline
                .vad_min_speech_ms
                .unwrap_or(defaults.vad_min_speech_ms),
            vad_min_silence_ms: raw
                .pipeline
                .vad_min_silence_ms
                .unwrap_or(defaults.vad_min_silence_ms),
            vad_speech_pad_ms: raw
                .pipeline
                .vad_speech_pad_ms
                .unwrap_or(defaults.vad_speech_pad_ms),
            max_chunk_sec: raw.pipeline.max_chunk_sec.unwrap_or(defaults.max_chunk_sec),
            merge_gap_sec: raw.pipeline.merge_gap_sec.unwrap_or(defaults.merge_gap_sec),
            overlap_sec: raw.pipeline.overlap_sec.unwrap_or(defaults.overlap_sec),
            turn_min_overlap_sec: raw
                .pipeline
                .turn_min_overlap_sec
                .unwrap_or(defaults.turn_min_overlap_sec),
            turn_min_slice_sec: raw
                .pipeline
                .turn_min_slice_sec
                .unwrap_or(defaults.turn_min_slice_sec),
            merge_pause_sec: raw
                .pipeline
                .merge_pause_sec
                .unwrap_or(defaults.merge_pause_sec),
            max_merged_sec: raw
                .pipeline
                .max_merged_sec
                .unwrap_or(defaults.max_merged_sec),
            nearfield_filter_mode,
            nearfield_anchor_db: raw
                .pipeline
                .nearfield_anchor_db
                .unwrap_or(defaults.nearfield_anchor_db),
            nearfield_anchor_min_ms: raw
                .pipeline
                .nearfield_anchor_min_ms
                .unwrap_or(defaults.nearfield_anchor_min_ms),
            nearfield_keep_db: raw
                .pipeline
                .nearfield_keep_db
                .unwrap_or(defaults.nearfield_keep_db),
            nearfield_window_sec: raw
                .pipeline
                .nearfield_window_sec
                .unwrap_or(defaults.nearfield_window_sec),
        };

        let cfg = Self {
            server: ServerConfig {
                listen_addr: listen_addr.trim().to_owned(),
                temp_dir,
                max_upload_bytes,
                upload_timeout_sec,
                max_queue_size,
                ffmpeg_bin: ffmpeg_bin.trim().to_owned(),
                preload,
                idle_unload_sec,
                log_level: log_level.trim().to_owned(),
            },
            auth: AuthConfig {
                api_key: api_key.trim().to_owned(),
            },
            models: ModelsConfig {
                cache_dir,
                native_lib_dir,
                auto_download,
                hf_endpoint: hf_endpoint.trim().trim_end_matches('/').to_owned(),
                backend,
                threads,
                vad_repo: vad_repo.trim().to_owned(),
                vad_file: vad_file.trim().to_owned(),
                vad_path,
                asr_repo: asr_repo.trim().to_owned(),
                asr_file: asr_file.trim().to_owned(),
                asr_path,
                diar_repo: diar_repo.trim().to_owned(),
                diar_file: diar_file.trim().to_owned(),
                diar_path,
                voiceprint_model_id: voiceprint_model_id.trim().to_owned(),
                voiceprint_repo: voiceprint_repo.trim().to_owned(),
                voiceprint_file: voiceprint_file.trim().to_owned(),
                voiceprint_path,
            },
            pipeline,
        };

        cfg.validate()?;
        Ok(cfg)
    }

    pub fn validate(&self) -> Result<(), ConfigError> {
        parse_listen_addr(&self.server.listen_addr).map_err(ConfigError::Validation)?;
        if !is_loopback_listen_addr(&self.server.listen_addr) && self.auth.api_key.trim().is_empty()
        {
            return Err(ConfigError::Validation(format!(
                "auth.api_key (or LOCAL_INFER_API_KEY) is required when server.listen_addr ({}) binds a non-loopback address",
                self.server.listen_addr
            )));
        }
        if self.server.max_upload_bytes == 0 {
            return Err(ConfigError::Validation(
                "server.max_upload_bytes must be > 0".to_owned(),
            ));
        }
        if self.server.upload_timeout_sec == 0 {
            return Err(ConfigError::Validation(
                "server.upload_timeout_sec must be > 0".to_owned(),
            ));
        }
        if self.server.ffmpeg_bin.is_empty() {
            return Err(ConfigError::Validation(
                "server.ffmpeg_bin must not be empty".to_owned(),
            ));
        }
        if !matches!(
            self.server.log_level.to_ascii_lowercase().as_str(),
            "trace" | "debug" | "info" | "warn" | "error"
        ) {
            return Err(ConfigError::Validation(format!(
                "server.log_level {:?} is invalid; expected trace|debug|info|warn|error",
                self.server.log_level
            )));
        }
        if self.models.threads < 0 {
            return Err(ConfigError::Validation(
                "models.threads must be >= 0".to_owned(),
            ));
        }
        if !self.models.hf_endpoint.starts_with("http://")
            && !self.models.hf_endpoint.starts_with("https://")
        {
            return Err(ConfigError::Validation(format!(
                "HF_ENDPOINT {:?} must start with http:// or https://",
                self.models.hf_endpoint
            )));
        }

        let p = &self.pipeline;
        check_finite_range("pipeline.vad_threshold", p.vad_threshold, 0.01, 0.99)?;
        if p.vad_min_speech_ms < 0 || p.vad_min_silence_ms < 0 || p.vad_speech_pad_ms < 0 {
            return Err(ConfigError::Validation(
                "pipeline VAD durations (vad_min_speech_ms, vad_min_silence_ms, vad_speech_pad_ms) must be >= 0".to_owned(),
            ));
        }
        check_finite_range("pipeline.max_chunk_sec", p.max_chunk_sec, 1.0, 600.0)?;
        check_finite_range("pipeline.merge_gap_sec", p.merge_gap_sec, 0.0, 60.0)?;
        check_finite_range("pipeline.overlap_sec", p.overlap_sec, 0.0, 30.0)?;
        if p.overlap_sec >= p.max_chunk_sec {
            return Err(ConfigError::Validation(
                "pipeline.overlap_sec must be strictly less than pipeline.max_chunk_sec".to_owned(),
            ));
        }
        check_finite_range(
            "pipeline.turn_min_overlap_sec",
            p.turn_min_overlap_sec,
            0.01,
            5.0,
        )?;
        check_finite_range(
            "pipeline.turn_min_slice_sec",
            p.turn_min_slice_sec,
            0.01,
            5.0,
        )?;
        check_finite_range("pipeline.merge_pause_sec", p.merge_pause_sec, 0.0, 30.0)?;
        check_finite_range("pipeline.max_merged_sec", p.max_merged_sec, 1.0, 600.0)?;
        check_finite_range(
            "pipeline.nearfield_anchor_db",
            p.nearfield_anchor_db,
            -80.0,
            0.0,
        )?;
        if p.nearfield_anchor_min_ms < 0 {
            return Err(ConfigError::Validation(
                "pipeline.nearfield_anchor_min_ms must be >= 0".to_owned(),
            ));
        }
        check_finite_range(
            "pipeline.nearfield_keep_db",
            p.nearfield_keep_db,
            -90.0,
            0.0,
        )?;
        if p.nearfield_keep_db > p.nearfield_anchor_db {
            return Err(ConfigError::Validation(format!(
                "pipeline.nearfield_keep_db ({}) must be <= pipeline.nearfield_anchor_db ({})",
                p.nearfield_keep_db, p.nearfield_anchor_db
            )));
        }
        check_finite_range(
            "pipeline.nearfield_window_sec",
            p.nearfield_window_sec,
            0.0,
            600.0,
        )?;

        Ok(())
    }
}

fn check_finite_range(name: &str, val: f64, min: f64, max: f64) -> Result<(), ConfigError> {
    if !val.is_finite() {
        return Err(ConfigError::Validation(format!(
            "{name} must be finite, got {val}"
        )));
    }
    if val < min || val > max {
        return Err(ConfigError::Validation(format!(
            "{name} must be within [{min}, {max}], got {val}"
        )));
    }
    Ok(())
}

fn non_empty_env(env_map: &HashMap<String, String>, key: &str) -> Option<String> {
    env_map
        .get(key)
        .map(|v| v.trim())
        .filter(|v| !v.is_empty())
        .map(ToOwned::to_owned)
}

fn parse_env_path(env_map: &HashMap<String, String>, key: &str) -> Option<PathBuf> {
    non_empty_env(env_map, key).map(PathBuf::from)
}

fn parse_env_num<T>(env_map: &HashMap<String, String>, key: &str) -> Result<Option<T>, ConfigError>
where
    T: std::str::FromStr,
    T::Err: std::fmt::Display,
{
    let Some(raw) = env_map.get(key) else {
        return Ok(None);
    };
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Ok(None);
    }
    trimmed
        .parse::<T>()
        .map(Some)
        .map_err(|e| ConfigError::Env {
            key: key.to_owned(),
            value: raw.clone(),
            reason: e.to_string(),
        })
}

fn parse_env_bool(
    env_map: &HashMap<String, String>,
    key: &str,
) -> Result<Option<bool>, ConfigError> {
    let Some(raw) = env_map.get(key) else {
        return Ok(None);
    };
    let trimmed = raw.trim().to_ascii_lowercase();
    if trimmed.is_empty() {
        return Ok(None);
    }
    match trimmed.as_str() {
        "1" | "true" | "yes" | "on" => Ok(Some(true)),
        "0" | "false" | "no" | "off" => Ok(Some(false)),
        _ => Err(ConfigError::Env {
            key: key.to_owned(),
            value: raw.clone(),
            reason: "expected boolean (true/false/1/0)".to_owned(),
        }),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn allows_empty_api_key_on_loopback_and_rejects_on_non_loopback() {
        let cli = CliArgs::default();
        let env_map = HashMap::new();

        // Default listen_addr (127.0.0.1:8090) allows empty api_key.
        let cfg = Config::from_sources(&cli, None, &env_map).expect("loopback empty key allowed");
        assert_eq!(cfg.server.listen_addr, DEFAULT_LISTEN_ADDR);
        assert!(cfg.is_loopback_no_key());

        for loopback in ["127.0.0.1:8090", "[::1]:8090", "localhost:8090"] {
            let yaml = format!("server:\n  listen_addr: \"{loopback}\"\n");
            let c = Config::from_sources(&cli, Some(&yaml), &env_map)
                .unwrap_or_else(|e| panic!("loopback {loopback} should allow empty key: {e}"));
            assert!(c.is_loopback_no_key());
        }

        for non_loopback in ["0.0.0.0:8090", "[::]:8090", "100.64.0.1:8090", "192.168.1.5:8090"] {
            let yaml = format!("server:\n  listen_addr: \"{non_loopback}\"\n");
            let err = Config::from_sources(&cli, Some(&yaml), &env_map)
                .expect_err("non-loopback empty api_key must fail");
            assert!(err.to_string().contains("api_key"), "err={err}");
        }
    }

    #[test]
    fn rejects_unknown_and_legacy_yaml_keys() {
        let cli = CliArgs::default();
        let mut env_map = HashMap::new();
        env_map.insert("LOCAL_INFER_API_KEY".into(), "secret".into());

        let err = Config::from_sources(&cli, Some("bogus_top_key: 123\n"), &env_map)
            .expect_err("unknown top-level key must fail");
        assert!(err.to_string().contains("bogus_top_key"), "err={err}");

        for legacy in [
            "server:\n  unknown_server_field: true\n",
            "server:\n  host: 127.0.0.1\n",
            "server:\n  port: 8090\n",
        ] {
            assert!(
                Config::from_sources(&cli, Some(legacy), &env_map).is_err(),
                "expected legacy/unknown key rejection for:\n{legacy}"
            );
        }
    }

    #[test]
    fn rejects_non_finite_and_invalid_numeric_configs() {
        let cli = CliArgs::default();
        let mut env_map = HashMap::new();
        env_map.insert("LOCAL_INFER_API_KEY".into(), "secret".into());

        for bad_yaml in [
            "pipeline:\n  vad_threshold: .nan\n",
            "pipeline:\n  max_chunk_sec: .inf\n",
            "pipeline:\n  max_chunk_sec: 10.0\n  overlap_sec: 12.0\n",
            "server:\n  listen_addr: \"127.0.0.1\"\n",
            "server:\n  listen_addr: \":8090\"\n",
            "server:\n  max_upload_bytes: 0\n",
            "server:\n  upload_timeout_sec: 0\n",
        ] {
            assert!(
                Config::from_sources(&cli, Some(bad_yaml), &env_map).is_err(),
                "expected failure for:\n{bad_yaml}"
            );
        }
    }

    #[test]
    fn auto_discovers_default_config_file() {
        let dir = tempfile::tempdir().unwrap();
        let cwd_cfg = dir.path().join("config.yaml");
        fs::write(&cwd_cfg, "server:\n  listen_addr: \"127.0.0.1:9191\"\n").unwrap();

        let cfg = Config::load_with_context(&CliArgs::default(), Some(dir.path()), &HashMap::new())
            .expect("cwd config.yaml should be auto-discovered");
        assert_eq!(cfg.server.listen_addr, "127.0.0.1:9191");

        // When cwd has no config.yaml, falls back to ~/.config/heard-local-infer/config.yaml
        let home_dir = tempfile::tempdir().unwrap();
        let xdg_cfg = home_dir
            .path()
            .join(".config")
            .join("heard-local-infer")
            .join("config.yaml");
        fs::create_dir_all(xdg_cfg.parent().unwrap()).unwrap();
        fs::write(&xdg_cfg, "server:\n  listen_addr: \"127.0.0.1:9292\"\n").unwrap();

        let empty_cwd = tempfile::tempdir().unwrap();
        let mut env_map = HashMap::new();
        env_map.insert(
            "HOME".into(),
            home_dir.path().to_string_lossy().into_owned(),
        );
        let cfg2 = Config::load_with_context(&CliArgs::default(), Some(empty_cwd.path()), &env_map)
            .expect("HOME config.yaml should be auto-discovered");
        assert_eq!(cfg2.server.listen_addr, "127.0.0.1:9292");
    }

    #[test]
    fn precedence_cli_over_env_over_yaml_over_defaults() {
        let yaml = r#"
server:
  listen_addr: "10.0.0.1:8001"
  preload: false
  idle_unload_sec: 300
  log_level: "warn"
  max_queue_size: 4
auth:
  api_key: "yaml-key"
"#;
        let mut env_map = HashMap::new();
        env_map.insert("LOCAL_INFER_LISTEN_ADDR".into(), "10.0.0.2:8002".into());
        env_map.insert("LOCAL_INFER_PRELOAD".into(), "true".into());
        env_map.insert("LOCAL_INFER_IDLE_UNLOAD_SEC".into(), "120".into());
        env_map.insert("LOCAL_INFER_API_KEY".into(), "env-key".into());
        env_map.insert("HF_ENDPOINT".into(), "https://hf-env.example.com/".into());

        // Env beats YAML; HF_ENDPOINT is read directly from environment.
        let cfg_env = Config::from_sources(&CliArgs::default(), Some(yaml), &env_map).unwrap();
        assert_eq!(cfg_env.server.listen_addr, "10.0.0.2:8002");
        assert!(cfg_env.server.preload);
        assert_eq!(cfg_env.server.idle_unload_sec, 120);
        assert_eq!(cfg_env.server.log_level, "warn");
        assert_eq!(cfg_env.server.max_queue_size, 4);
        assert_eq!(cfg_env.auth.api_key, "env-key");
        assert_eq!(cfg_env.models.hf_endpoint, "https://hf-env.example.com");

        // CLI beats Env.
        let cli = CliArgs {
            config: None,
            listen_addr: Some("0.0.0.0:9099".into()),
            preload: Some(false),
            idle_unload_sec: Some(0),
            log_level: Some("debug".into()),
            internal_worker: false,
        };
        let cfg_cli = Config::from_sources(&cli, Some(yaml), &env_map).unwrap();
        assert_eq!(cfg_cli.server.listen_addr, "0.0.0.0:9099");
        assert!(!cfg_cli.server.preload);
        assert_eq!(cfg_cli.server.idle_unload_sec, 0);
        assert_eq!(cfg_cli.server.log_level, "debug");

        // Defaults when omitted: lazy load (preload = false) + 3-minute idle unload (180s) + loopback no-key.
        let cfg_def = Config::from_sources(&CliArgs::default(), None, &HashMap::new()).unwrap();
        assert_eq!(cfg_def.server.listen_addr, DEFAULT_LISTEN_ADDR);
        assert!(cfg_def.is_loopback_no_key());
        assert!(!cfg_def.server.preload);
        assert_eq!(cfg_def.server.idle_unload_sec, DEFAULT_IDLE_UNLOAD_SEC);
        assert_eq!(DEFAULT_IDLE_UNLOAD_SEC, 180);
        assert_eq!(cfg_def.models.voiceprint_model_id, DEFAULT_VOICEPRINT_MODEL_ID);
        assert_eq!(cfg_def.models.voiceprint_repo, DEFAULT_VOICEPRINT_REPO);
        assert_eq!(cfg_def.models.voiceprint_file, DEFAULT_VOICEPRINT_FILE);
    }

    #[test]
    fn config_example_yaml_parses_and_validates_cleanly() {
        let example_path = PathBuf::from(env!("CARGO_MANIFEST_DIR")).join("config.example.yaml");
        let yaml = fs::read_to_string(&example_path).expect("read config.example.yaml");
        let cfg = Config::from_sources(&CliArgs::default(), Some(&yaml), &HashMap::new())
            .expect("config.example.yaml must parse with zero unknown keys");
        assert_eq!(cfg.server.listen_addr, DEFAULT_LISTEN_ADDR);
        assert_eq!(cfg.server.max_queue_size, 1);
        assert!(!cfg.server.preload);
        assert_eq!(cfg.server.idle_unload_sec, 180);
        assert_eq!(cfg.models.asr_file, DEFAULT_ASR_FILE);
        assert_eq!(cfg.models.diar_file, DEFAULT_DIAR_FILE);
        assert_eq!(cfg.models.vad_file, DEFAULT_VAD_FILE);
        assert_eq!(cfg.models.voiceprint_file, DEFAULT_VOICEPRINT_FILE);
        assert_eq!(
            cfg.pipeline.nearfield_filter_mode,
            NearfieldFilterMode::Request
        );
        assert_eq!(cfg.pipeline.nearfield_anchor_db, -24.0);
        assert_eq!(cfg.pipeline.nearfield_anchor_min_ms, 400);
        assert_eq!(cfg.pipeline.nearfield_keep_db, -34.0);
        assert_eq!(cfg.pipeline.nearfield_window_sec, 45.0);
    }

    #[test]
    fn nearfield_filter_config_defaults_parsing_mode_resolution_and_validation() {
        let cli = CliArgs::default();
        let env_map = HashMap::new();

        // 1. Defaults and deterministic mode resolution
        let def = Config::from_sources(&cli, None, &env_map).unwrap();
        assert_eq!(
            def.pipeline.nearfield_filter_mode,
            NearfieldFilterMode::Request
        );
        assert_eq!(def.pipeline.nearfield_anchor_db, -24.0);
        assert_eq!(def.pipeline.nearfield_anchor_min_ms, 400);
        assert_eq!(def.pipeline.nearfield_keep_db, -34.0);
        assert_eq!(def.pipeline.nearfield_window_sec, 45.0);

        assert!(!NearfieldFilterMode::Request.resolve(None));
        assert!(!NearfieldFilterMode::Request.resolve(Some(false)));
        assert!(NearfieldFilterMode::Request.resolve(Some(true)));
        assert!(NearfieldFilterMode::Always.resolve(None));
        assert!(NearfieldFilterMode::Always.resolve(Some(false)));
        assert!(NearfieldFilterMode::Always.resolve(Some(true)));
        assert!(!NearfieldFilterMode::Off.resolve(None));
        assert!(!NearfieldFilterMode::Off.resolve(Some(false)));
        assert!(!NearfieldFilterMode::Off.resolve(Some(true)));

        // 2. Case-insensitive mode parsing & custom valid range values (including keep_db == anchor_db)
        for (raw_mode, expected_mode) in [
            ("REQUEST", NearfieldFilterMode::Request),
            ("Always", NearfieldFilterMode::Always),
            ("  oFf ", NearfieldFilterMode::Off),
        ] {
            let yaml = format!(
                r#"
pipeline:
  nearfield_filter_mode: "{raw_mode}"
  nearfield_anchor_db: -22.5
  nearfield_anchor_min_ms: 0
  nearfield_keep_db: -22.5
  nearfield_window_sec: 120.0
"#
            );
            let parsed = Config::from_sources(&cli, Some(&yaml), &env_map).unwrap();
            assert_eq!(parsed.pipeline.nearfield_filter_mode, expected_mode);
            assert_eq!(parsed.pipeline.nearfield_anchor_db, -22.5);
            assert_eq!(parsed.pipeline.nearfield_anchor_min_ms, 0);
            assert_eq!(parsed.pipeline.nearfield_keep_db, -22.5);
            assert_eq!(parsed.pipeline.nearfield_window_sec, 120.0);
        }

        // 3. Invalid mode, NaN/Inf, out-of-range, and keep_db > anchor_db all fail with Validation
        for bad_yaml in [
            "pipeline:\n  nearfield_filter_mode: \"auto\"\n",
            "pipeline:\n  nearfield_anchor_db: .nan\n",
            "pipeline:\n  nearfield_anchor_db: 0.1\n",
            "pipeline:\n  nearfield_anchor_db: -80.1\n",
            "pipeline:\n  nearfield_anchor_min_ms: -1\n",
            "pipeline:\n  nearfield_keep_db: -.inf\n",
            "pipeline:\n  nearfield_keep_db: 0.5\n",
            "pipeline:\n  nearfield_keep_db: -90.1\n",
            "pipeline:\n  nearfield_anchor_db: -25.0\n  nearfield_keep_db: -24.9\n",
            "pipeline:\n  nearfield_window_sec: -0.01\n",
            "pipeline:\n  nearfield_window_sec: 600.1\n",
            "pipeline:\n  nearfield_window_sec: .inf\n",
        ] {
            let err = Config::from_sources(&cli, Some(bad_yaml), &env_map)
                .expect_err(&format!("expected validation failure for:\n{bad_yaml}"));
            assert!(
                matches!(err, ConfigError::Validation(_)),
                "expected ConfigError::Validation for:\n{bad_yaml}\ngot: {err:?}"
            );
        }
    }
}
