from __future__ import annotations

import ipaddress
import math
import os
import platform
from collections.abc import Mapping
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

import yaml

SERVICE_IDENTITY = "heard-local-infer"
DEFAULT_LISTEN_ADDR = "127.0.0.1:8090"
DEFAULT_ASR_MODEL = "mlx-community/VibeVoice-ASR-8bit"
DEFAULT_ALIGNER_MODEL = "mlx-community/Qwen3-ForcedAligner-0.6B-bf16"
DEFAULT_MAX_UPLOAD_BYTES = 512 * 1024 * 1024
DEFAULT_UPLOAD_TIMEOUT_SEC = 120
DEFAULT_MAX_QUEUE_SIZE = 1
DEFAULT_IDLE_UNLOAD_SEC = 180
DEFAULT_MAX_TOKENS_PER_SEC = 14.0
DEFAULT_PREFILL_STEP_SIZE = 2048

VALID_LOG_LEVELS = {"trace", "debug", "info", "warn", "warning", "error"}

_LEGACY_MODEL_HINTS = {
    "model_file": "Use models.asr_model (e.g. 'mlx-community/VibeVoice-ASR-8bit') instead of legacy GGUF models.model_file.",
    "model_repo": "Use models.asr_model (HuggingFace repo ID or local path) instead of legacy models.model_repo.",
    "model_path": "Use models.asr_model (supports local directory paths directly) instead of legacy models.model_path.",
    "crispasr_bin": "CrispASR has been replaced by native mlx-audio; remove models.crispasr_bin.",
    "aligner_file": "Use models.aligner_model (e.g. 'mlx-community/Qwen3-ForcedAligner-0.6B-bf16' or '' to disable) instead of legacy models.aligner_file.",
    "aligner_repo": "Use models.aligner_model instead of legacy models.aligner_repo.",
    "aligner_model_path": "Use models.aligner_model instead of legacy models.aligner_model_path.",
    "diarize_method": "VibeVoice-ASR MLX uses native diarization; remove legacy models.diarize_method.",
    "backend": "Remove legacy models.backend; heard-local-infer uses MLX VibeVoice-ASR.",
    "threads": "Remove legacy models.threads; Apple Silicon MLX schedules Metal GPU automatically.",
    "cache_dir": "MLX uses standard HuggingFace cache (~/.cache/huggingface/hub or HF_HOME); remove legacy models.cache_dir.",
}


class ConfigError(ValueError):
    """Raised when CLI, env, or YAML configuration is invalid (fail-fast exit code 2)."""


@dataclass(slots=True)
class ServerConfig:
    listen_addr: str = DEFAULT_LISTEN_ADDR
    temp_dir: str = ""
    max_upload_bytes: int = DEFAULT_MAX_UPLOAD_BYTES
    upload_timeout_sec: int = DEFAULT_UPLOAD_TIMEOUT_SEC
    max_queue_size: int = DEFAULT_MAX_QUEUE_SIZE
    ffmpeg_bin: str = "ffmpeg"
    preload: bool = False
    idle_unload_sec: int = DEFAULT_IDLE_UNLOAD_SEC
    log_level: str = "info"


@dataclass(slots=True)
class AuthConfig:
    api_key: str = ""


@dataclass(slots=True)
class ModelsConfig:
    asr_model: str = DEFAULT_ASR_MODEL
    aligner_model: str = DEFAULT_ALIGNER_MODEL
    max_tokens_per_sec: float = DEFAULT_MAX_TOKENS_PER_SEC
    repetition_penalty: float = 1.0
    prefill_step_size: int = DEFAULT_PREFILL_STEP_SIZE
    auto_download: bool = True


@dataclass(slots=True)
class Config:
    server: ServerConfig = field(default_factory=ServerConfig)
    auth: AuthConfig = field(default_factory=AuthConfig)
    models: ModelsConfig = field(default_factory=ModelsConfig)

    @property
    def host(self) -> str:
        return parse_listen_addr(self.server.listen_addr)[0]

    @property
    def port(self) -> int:
        return parse_listen_addr(self.server.listen_addr)[1]

    @property
    def is_loopback(self) -> bool:
        return is_loopback_host(self.host)

    @property
    def resolved_temp_dir(self) -> Path:
        raw = self.server.temp_dir.strip()
        if raw:
            return Path(raw).expanduser()
        return Path.home() / ".cache" / "heard-local-infer" / "tmp"

    @property
    def device_label(self) -> str:
        if platform.system() == "Darwin" and platform.machine() == "arm64":
            return "metal"
        return "cpu"

    @property
    def asr_backend_label(self) -> str:
        short = self.models.asr_model.rstrip("/").rsplit("/", 1)[-1]
        return f"mlx/vibevoice/{short}" if short else "mlx/vibevoice"

    @property
    def aligner_backend_label(self) -> str | None:
        raw = self.models.aligner_model.strip()
        if not raw:
            return None
        short = raw.rstrip("/").rsplit("/", 1)[-1]
        return f"mlx/{short}" if short else None

    def runtime_snapshot(self) -> dict[str, Any]:
        return {
            "backend": "mlx",
            "threads": 0,
            "preload": self.server.preload,
            "idle_unload_sec": self.server.idle_unload_sec,
            "max_upload_bytes": self.server.max_upload_bytes,
            "upload_timeout_sec": self.server.upload_timeout_sec,
            "auto_download": self.models.auto_download,
        }


def parse_listen_addr(addr: str) -> tuple[str, int]:
    raw = (addr or "").strip()
    if not raw:
        raise ConfigError("server.listen_addr must not be empty")
    if raw.startswith("["):
        end = raw.find("]")
        if end < 0 or end + 1 >= len(raw) or raw[end + 1] != ":":
            raise ConfigError(f"invalid IPv6 listen_addr {addr!r}; expected [host]:port")
        host = raw[1:end].strip()
        port_str = raw[end + 2 :].strip()
    else:
        if raw.count(":") != 1:
            raise ConfigError(f"invalid listen_addr {addr!r}; expected host:port")
        host, port_str = raw.rsplit(":", 1)
        host = host.strip()
        port_str = port_str.strip()
    if not host:
        raise ConfigError(f"missing host in listen_addr {addr!r}")
    try:
        port = int(port_str)
    except ValueError as exc:
        raise ConfigError(f"invalid port in listen_addr {addr!r}") from exc
    if port < 0 or port > 65535:
        raise ConfigError(f"port out of range (0..65535) in listen_addr {addr!r}")
    return host, port


def is_loopback_host(host: str) -> bool:
    h = host.strip().lower()
    if h == "localhost":
        return True
    try:
        return ipaddress.ip_address(h).is_loopback
    except ValueError:
        return False


def _parse_bool(raw: Any, name: str) -> bool:
    if isinstance(raw, bool):
        return raw
    if isinstance(raw, str):
        v = raw.strip().lower()
        if v in ("1", "true", "yes", "on"):
            return True
        if v in ("0", "false", "no", "off"):
            return False
    raise ConfigError(f"invalid boolean for {name}: {raw!r}")


def _parse_int(raw: Any, name: str, *, minimum: int = 0) -> int:
    if isinstance(raw, bool):
        raise ConfigError(f"invalid integer for {name}: {raw!r}")
    try:
        val = int(raw)
    except (TypeError, ValueError) as exc:
        raise ConfigError(f"invalid integer for {name}: {raw!r}") from exc
    if val < minimum:
        raise ConfigError(f"{name} must be >= {minimum}, got {val}")
    return val


def _parse_float(raw: Any, name: str, *, minimum: float = 0.0) -> float:
    if isinstance(raw, bool):
        raise ConfigError(f"invalid float for {name}: {raw!r}")
    try:
        val = float(raw)
    except (TypeError, ValueError) as exc:
        raise ConfigError(f"invalid float for {name}: {raw!r}") from exc
    if math.isnan(val) or val < minimum:
        raise ConfigError(f"{name} must be >= {minimum}, got {val}")
    return val


def discover_config_path(
    explicit_path: str | None = None,
    env: Mapping[str, str] | None = None,
) -> Path | None:
    env_map = os.environ if env is None else env
    raw = (explicit_path or env_map.get("LOCAL_INFER_CONFIG") or "").strip()
    if raw:
        p = Path(raw).expanduser()
        if not p.is_file():
            raise ConfigError(f"config file not found: {p}")
        return p
    for candidate in (
        Path("config.yaml"),
        Path.home() / ".config" / "heard-local-infer" / "config.yaml",
    ):
        if candidate.is_file():
            return candidate
    return None


def _reject_unknown_keys(section: str, data: Mapping[str, Any], allowed: set[str]) -> None:
    for key in data:
        if key not in allowed:
            if section == "models" and key in _LEGACY_MODEL_HINTS:
                raise ConfigError(f"removed legacy config key '{section}.{key}': {_LEGACY_MODEL_HINTS[key]}")
            if key.startswith(("vad_", "voiceprint_", "nearfield_")) or key in ("vad", "voiceprint"):
                raise ConfigError(
                    f"removed config key '{section}.{key}': Silero VAD and WeSpeaker voiceprint "
                    "now run inside apps/server"
                )
            raise ConfigError(f"unknown config key '{section}.{key}'")


def load_config(
    *,
    config_path: str | None = None,
    yaml_text: str | None = None,
    cli_overrides: Mapping[str, Any] | None = None,
    env: Mapping[str, str] | None = None,
    auto_discover: bool = True,
) -> Config:
    env_map = os.environ if env is None else env
    cfg = Config()

    raw_yaml: str | None = yaml_text
    if raw_yaml is None:
        resolved = (
            discover_config_path(config_path, env_map)
            if (config_path or env_map.get("LOCAL_INFER_CONFIG") or auto_discover)
            else None
        )
        if resolved is not None:
            try:
                raw_yaml = resolved.read_text(encoding="utf-8")
            except OSError as exc:
                raise ConfigError(f"failed to read config file {resolved}: {exc}") from exc

    if raw_yaml is not None and raw_yaml.strip():
        try:
            doc = yaml.safe_load(raw_yaml)
        except yaml.YAMLError as exc:
            raise ConfigError(f"invalid YAML syntax: {exc}") from exc
        if doc is not None:
            if not isinstance(doc, dict):
                raise ConfigError("config YAML root must be a mapping")
            _reject_unknown_keys("root", doc, {"server", "auth", "models"})

            srv = doc.get("server")
            if srv is not None:
                if not isinstance(srv, dict):
                    raise ConfigError("server section must be a mapping")
                _reject_unknown_keys(
                    "server",
                    srv,
                    {
                        "listen_addr",
                        "temp_dir",
                        "max_upload_bytes",
                        "upload_timeout_sec",
                        "max_queue_size",
                        "ffmpeg_bin",
                        "preload",
                        "idle_unload_sec",
                        "log_level",
                    },
                )
                if "listen_addr" in srv and srv["listen_addr"] is not None:
                    cfg.server.listen_addr = str(srv["listen_addr"]).strip()
                if "temp_dir" in srv and srv["temp_dir"] is not None:
                    cfg.server.temp_dir = str(srv["temp_dir"]).strip()
                if "max_upload_bytes" in srv and srv["max_upload_bytes"] is not None:
                    cfg.server.max_upload_bytes = _parse_int(
                        srv["max_upload_bytes"], "server.max_upload_bytes", minimum=1024
                    )
                if "upload_timeout_sec" in srv and srv["upload_timeout_sec"] is not None:
                    cfg.server.upload_timeout_sec = _parse_int(
                        srv["upload_timeout_sec"], "server.upload_timeout_sec", minimum=1
                    )
                if "max_queue_size" in srv and srv["max_queue_size"] is not None:
                    cfg.server.max_queue_size = _parse_int(
                        srv["max_queue_size"], "server.max_queue_size", minimum=0
                    )
                if "ffmpeg_bin" in srv and srv["ffmpeg_bin"] is not None:
                    cfg.server.ffmpeg_bin = str(srv["ffmpeg_bin"]).strip()
                if "preload" in srv and srv["preload"] is not None:
                    cfg.server.preload = _parse_bool(srv["preload"], "server.preload")
                if "idle_unload_sec" in srv and srv["idle_unload_sec"] is not None:
                    cfg.server.idle_unload_sec = _parse_int(
                        srv["idle_unload_sec"], "server.idle_unload_sec", minimum=0
                    )
                if "log_level" in srv and srv["log_level"] is not None:
                    cfg.server.log_level = str(srv["log_level"]).strip().lower()

            auth = doc.get("auth")
            if auth is not None:
                if not isinstance(auth, dict):
                    raise ConfigError("auth section must be a mapping")
                _reject_unknown_keys("auth", auth, {"api_key"})
                if "api_key" in auth and auth["api_key"] is not None:
                    cfg.auth.api_key = str(auth["api_key"]).strip()

            models = doc.get("models")
            if models is not None:
                if not isinstance(models, dict):
                    raise ConfigError("models section must be a mapping")
                _reject_unknown_keys(
                    "models",
                    models,
                    {
                        "asr_model",
                        "aligner_model",
                        "max_tokens_per_sec",
                        "repetition_penalty",
                        "prefill_step_size",
                        "auto_download",
                    },
                )
                if "asr_model" in models and models["asr_model"] is not None:
                    cfg.models.asr_model = str(models["asr_model"]).strip()
                if "aligner_model" in models:
                    cfg.models.aligner_model = (
                        "" if models["aligner_model"] is None else str(models["aligner_model"]).strip()
                    )
                if "max_tokens_per_sec" in models and models["max_tokens_per_sec"] is not None:
                    cfg.models.max_tokens_per_sec = _parse_float(
                        models["max_tokens_per_sec"], "models.max_tokens_per_sec", minimum=1.0
                    )
                if "repetition_penalty" in models and models["repetition_penalty"] is not None:
                    cfg.models.repetition_penalty = _parse_float(
                        models["repetition_penalty"], "models.repetition_penalty", minimum=0.5
                    )
                if "prefill_step_size" in models and models["prefill_step_size"] is not None:
                    cfg.models.prefill_step_size = _parse_int(
                        models["prefill_step_size"], "models.prefill_step_size", minimum=256
                    )
                if "auto_download" in models and models["auto_download"] is not None:
                    cfg.models.auto_download = _parse_bool(
                        models["auto_download"], "models.auto_download"
                    )

    # Environment overrides (LOCAL_INFER_*)
    if v := env_map.get("LOCAL_INFER_LISTEN_ADDR"):
        cfg.server.listen_addr = v.strip()
    if v := env_map.get("LOCAL_INFER_TEMP_DIR"):
        cfg.server.temp_dir = v.strip()
    if v := env_map.get("LOCAL_INFER_MAX_UPLOAD_BYTES"):
        cfg.server.max_upload_bytes = _parse_int(v, "LOCAL_INFER_MAX_UPLOAD_BYTES", minimum=1024)
    if v := env_map.get("LOCAL_INFER_UPLOAD_TIMEOUT_SEC"):
        cfg.server.upload_timeout_sec = _parse_int(v, "LOCAL_INFER_UPLOAD_TIMEOUT_SEC", minimum=1)
    if v := env_map.get("LOCAL_INFER_MAX_QUEUE_SIZE"):
        cfg.server.max_queue_size = _parse_int(v, "LOCAL_INFER_MAX_QUEUE_SIZE", minimum=0)
    if v := env_map.get("LOCAL_INFER_FFMPEG_BIN"):
        cfg.server.ffmpeg_bin = v.strip()
    if "LOCAL_INFER_PRELOAD" in env_map and env_map["LOCAL_INFER_PRELOAD"].strip():
        cfg.server.preload = _parse_bool(env_map["LOCAL_INFER_PRELOAD"], "LOCAL_INFER_PRELOAD")
    if v := env_map.get("LOCAL_INFER_IDLE_UNLOAD_SEC"):
        cfg.server.idle_unload_sec = _parse_int(v, "LOCAL_INFER_IDLE_UNLOAD_SEC", minimum=0)
    if v := env_map.get("LOCAL_INFER_LOG_LEVEL"):
        cfg.server.log_level = v.strip().lower()
    if "LOCAL_INFER_API_KEY" in env_map:
        cfg.auth.api_key = env_map["LOCAL_INFER_API_KEY"].strip()
    if v := env_map.get("LOCAL_INFER_ASR_MODEL"):
        cfg.models.asr_model = v.strip()
    if "LOCAL_INFER_ALIGNER_MODEL" in env_map:
        cfg.models.aligner_model = env_map["LOCAL_INFER_ALIGNER_MODEL"].strip()
    if v := env_map.get("LOCAL_INFER_MAX_TOKENS_PER_SEC"):
        cfg.models.max_tokens_per_sec = _parse_float(
            v, "LOCAL_INFER_MAX_TOKENS_PER_SEC", minimum=1.0
        )
    if "LOCAL_INFER_AUTO_DOWNLOAD" in env_map and env_map["LOCAL_INFER_AUTO_DOWNLOAD"].strip():
        cfg.models.auto_download = _parse_bool(
            env_map["LOCAL_INFER_AUTO_DOWNLOAD"], "LOCAL_INFER_AUTO_DOWNLOAD"
        )

    # CLI overrides (highest precedence)
    if cli_overrides:
        if cli_overrides.get("listen_addr"):
            cfg.server.listen_addr = str(cli_overrides["listen_addr"]).strip()
        if cli_overrides.get("temp_dir"):
            cfg.server.temp_dir = str(cli_overrides["temp_dir"]).strip()
        if cli_overrides.get("api_key") is not None:
            cfg.auth.api_key = str(cli_overrides["api_key"]).strip()
        if cli_overrides.get("asr_model"):
            cfg.models.asr_model = str(cli_overrides["asr_model"]).strip()
        if cli_overrides.get("aligner_model") is not None:
            cfg.models.aligner_model = str(cli_overrides["aligner_model"]).strip()
        if cli_overrides.get("idle_unload_sec") is not None:
            cfg.server.idle_unload_sec = _parse_int(
                cli_overrides["idle_unload_sec"], "--idle-unload-sec", minimum=0
            )
        if cli_overrides.get("preload") is not None:
            cfg.server.preload = bool(cli_overrides["preload"])
        if cli_overrides.get("log_level"):
            cfg.server.log_level = str(cli_overrides["log_level"]).strip().lower()

    validate_config(cfg)
    return cfg


def validate_config(cfg: Config) -> None:
    host, _ = parse_listen_addr(cfg.server.listen_addr)
    if not is_loopback_host(host) and not cfg.auth.api_key:
        raise ConfigError(
            f"auth.api_key (or LOCAL_INFER_API_KEY) is required when binding non-loopback address {cfg.server.listen_addr!r}"
        )
    if cfg.server.log_level not in VALID_LOG_LEVELS:
        raise ConfigError(
            f"invalid server.log_level {cfg.server.log_level!r}; expected one of {sorted(VALID_LOG_LEVELS)}"
        )
    if not cfg.models.asr_model:
        raise ConfigError("models.asr_model must not be empty")
    if not cfg.server.ffmpeg_bin:
        raise ConfigError("server.ffmpeg_bin must not be empty")
