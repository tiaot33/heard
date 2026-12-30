from __future__ import annotations

import argparse
import logging
import sys

import uvicorn

from heard_local_infer import __version__
from heard_local_infer.config import ConfigError, load_config
from heard_local_infer.server import create_app


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="heard-local-infer",
        description="Minimal Apple Silicon MLX local ASR + speaker diarization + forced alignment server for heard",
    )
    parser.add_argument("-V", "--version", action="version", version=f"heard-local-infer {__version__}")
    parser.add_argument("--config", default=None, help="Path to config.yaml")
    parser.add_argument("--listen-addr", default=None, help="Listen address in host:port form")
    parser.add_argument("--api-key", default=None, help="Bearer API key (required on non-loopback)")
    parser.add_argument("--temp-dir", default=None, help="Directory for ephemeral upload/decode files")
    parser.add_argument("--asr-model", default=None, help="MLX VibeVoice-ASR model repo or local path")
    parser.add_argument(
        "--aligner-model",
        default=None,
        help="MLX Qwen3-ForcedAligner model repo or local path (empty string disables)",
    )
    parser.add_argument("--idle-unload-sec", type=int, default=None, help="Idle seconds before unloading worker")
    parser.add_argument("--preload", action="store_true", default=None, help="Preload models at startup")
    parser.add_argument("--log-level", default=None, help="Log level: debug|info|warn|error")
    return parser


def main(argv: list[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)

    overrides = {
        "listen_addr": args.listen_addr,
        "api_key": args.api_key,
        "temp_dir": args.temp_dir,
        "asr_model": args.asr_model,
        "aligner_model": args.aligner_model,
        "idle_unload_sec": args.idle_unload_sec,
        "preload": args.preload,
        "log_level": args.log_level,
    }
    try:
        cfg = load_config(config_path=args.config, cli_overrides=overrides)
    except ConfigError as exc:
        print(f"configuration error: {exc}", file=sys.stderr)
        return 2

    level_name = "WARNING" if cfg.server.log_level in ("warn", "warning") else cfg.server.log_level.upper()
    if level_name == "TRACE":
        level_name = "DEBUG"
    logging.basicConfig(
        level=getattr(logging, level_name, logging.INFO),
        format="%(asctime)s %(levelname)s %(name)s: %(message)s",
    )
    logging.getLogger("heard_local_infer").info(
        "heard-local-infer %s listening on %s auth_mode=%s asr_model=%s aligner_model=%s idle_unload_sec=%d",
        __version__,
        cfg.server.listen_addr,
        "bearer" if cfg.auth.api_key else "loopback_no_auth",
        cfg.models.asr_model,
        cfg.models.aligner_model or "disabled",
        cfg.server.idle_unload_sec,
    )

    app = create_app(cfg)
    uvicorn_level = "warning" if cfg.server.log_level in ("warn", "warning") else (
        "debug" if cfg.server.log_level == "trace" else cfg.server.log_level
    )
    uvicorn.run(
        app,
        host=cfg.host,
        port=cfg.port,
        log_level=uvicorn_level,
        access_log=False,
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
