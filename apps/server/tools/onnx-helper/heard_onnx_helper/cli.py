"""CLI entry point supporting `vad`, `embed`, and `serve` subcommands.

Thread environment variables are enforced before importing numpy or any submodule.
"""

from __future__ import annotations

import argparse
import json
import os
import sys
from collections.abc import Iterable, Sequence
from pathlib import Path
from typing import Any, TextIO


def resolve_threads(cli_threads: int | None) -> int:
    if cli_threads is not None:
        if int(cli_threads) < 1:
            raise ValueError("--threads must be >= 1")
        return int(cli_threads)
    raw = os.environ.get("HEARD_ONNX_THREADS", "").strip()
    if raw:
        try:
            val = int(raw)
        except ValueError as exc:
            raise ValueError(f"invalid HEARD_ONNX_THREADS={raw!r}: must be a positive integer") from exc
        if val < 1:
            raise ValueError(f"invalid HEARD_ONNX_THREADS={raw!r}: must be >= 1")
        return val
    return 1


def enforce_thread_env(threads: int) -> None:
    t = str(max(1, int(threads)))
    for var in (
        "OMP_NUM_THREADS",
        "OPENBLAS_NUM_THREADS",
        "MKL_NUM_THREADS",
        "NUMEXPR_NUM_THREADS",
        "VECLIB_MAXIMUM_THREADS",
        "ORT_INTRA_OP_NUM_THREADS",
    ):
        os.environ[var] = t
    os.environ["ORT_INTER_OP_NUM_THREADS"] = "1"


_enforce_thread_env = enforce_thread_env


def _write_segments_json_stream(
    segments: Iterable[Any],
    out: TextIO,
    nearfield_windows: list[Any] | None = None,
) -> None:
    out.write('{"segments":[')
    first = True
    for seg in segments:
        if not first:
            out.write(",")
        first = False
        out.write(f'{{"start_ms":{int(seg.start_ms)},"end_ms":{int(seg.end_ms)}}}')
    if nearfield_windows is not None:
        out.write('],"nearfield_windows":[')
        for idx, win in enumerate(nearfield_windows):
            if idx > 0:
                out.write(",")
            out.write(f'{{"start_ms":{int(win.start_ms)},"end_ms":{int(win.end_ms)}}}')
    out.write("]}\n")


def run_vad_command(args: argparse.Namespace) -> int:
    threads = resolve_threads(args.threads)
    enforce_thread_env(threads)
    from .audio import iter_audio_16k_mono_chunks
    from .embed import build_vad_runner
    from .vad import NearfieldConfig

    runner = build_vad_runner(args.model, threads=threads)
    if args.nearfield_filter:
        nf_cfg = NearfieldConfig(
            abs_db=args.nearfield_abs_db,
            snr_db=args.nearfield_snr_db,
            min_loud_ms=args.nearfield_min_loud_ms,
            window_sec=args.nearfield_window_sec,
            noise_window_sec=args.nearfield_noise_window_sec,
        ).normalized()
        nf_windows: list[Any] = []
        segments = runner.iter_detect_stream(
            iter_audio_16k_mono_chunks(args.input),
            threshold=args.threshold,
            nearfield=nf_cfg,
            nearfield_windows_out=nf_windows,
        )
        _write_segments_json_stream(segments, sys.stdout, nearfield_windows=nf_windows)
        return 0

    stream_fn = getattr(runner, "iter_detect_stream", runner.detect_stream)
    segments = stream_fn(
        iter_audio_16k_mono_chunks(args.input),
        threshold=args.threshold,
    )
    _write_segments_json_stream(segments, sys.stdout)
    return 0


def run_embed_command(args: argparse.Namespace) -> int:
    threads = resolve_threads(args.threads)
    _enforce_thread_env(threads)
    from .embed import OnnxSpeakerEmbedder, build_vad_runner, extract_manifest_slices

    manifest_raw = Path(args.manifest).read_text(encoding="utf-8")
    manifest = json.loads(manifest_raw)
    slices = manifest.get("slices", [])
    if not isinstance(slices, list):
        raise ValueError("manifest.slices must be an array")
    embedder = OnnxSpeakerEmbedder(args.model, model_id=args.model_id or "", threads=threads)
    vad_runner = build_vad_runner(args.vad_model, threads=threads)
    resp = extract_manifest_slices(
        slices,
        embedder=embedder,
        vad_runner=vad_runner,
        vad_threshold=args.vad_threshold,
    )
    sys.stdout.write(json.dumps(resp, ensure_ascii=False) + "\n")
    return 0


def run_serve_command(args: argparse.Namespace) -> int:
    threads = resolve_threads(args.threads)
    _enforce_thread_env(threads)
    from .embed import OnnxSpeakerEmbedder, build_vad_runner
    from .server import create_sidecar_server

    embedder = OnnxSpeakerEmbedder(args.model, model_id=args.model_id or "", threads=threads)
    vad_runner = build_vad_runner(args.vad_model, threads=threads)
    api_key = (args.api_key or os.environ.get("HEARD_ONNX_API_KEY", "")).strip()
    srv = create_sidecar_server(
        host=args.host,
        port=args.port,
        embedder=embedder,
        vad_runner=vad_runner,
        vad_threshold=args.vad_threshold,
        allow_non_loopback=args.allow_non_loopback,
        api_key=api_key,
    )
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        srv.server_close()
    return 0


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(prog="heard-onnx-helper")
    sub = parser.add_subparsers(dest="command", required=True)

    p_vad = sub.add_parser("vad", help="Run streaming Silero VAD and emit speech segments JSON")
    p_vad.add_argument("--input", required=True, help="Path to audio file")
    p_vad.add_argument("--model", default="", help="Path to silero_vad.onnx (required)")
    p_vad.add_argument("--threshold", type=float, default=0.5, help="Speech probability threshold")
    p_vad.add_argument("--threads", type=int, default=None, help="ONNX intra-op threads (default: HEARD_ONNX_THREADS or 1)")
    p_vad.add_argument(
        "--nearfield-filter",
        action="store_true",
        help="Enable streaming local-noise-floor relative-SNR near-field filtering",
    )
    p_vad.add_argument(
        "--nearfield-abs-db",
        type=float,
        default=-26.0,
        help="Absolute p90 loudness threshold in dBFS for near-field anchors (default: -26.0)",
    )
    p_vad.add_argument(
        "--nearfield-snr-db",
        type=float,
        default=10.0,
        help="Minimum relative SNR (p90_db - local noise_floor_db) in dB for near-field anchors (default: 10.0)",
    )
    p_vad.add_argument(
        "--nearfield-min-loud-ms",
        type=int,
        default=400,
        help="Minimum sustained duration in ms meeting dual threshold for near-field anchors (default: 400)",
    )
    p_vad.add_argument(
        "--nearfield-window-sec",
        type=float,
        default=18.0,
        help="Half-width keep window in seconds around each near-field anchor (default: 18.0)",
    )
    p_vad.add_argument(
        "--nearfield-noise-window-sec",
        type=float,
        default=45.0,
        help="Sliding window length in seconds for local p20 noise floor estimation (default: 45.0)",
    )
    p_vad.set_defaults(func=run_vad_command)

    p_embed = sub.add_parser("embed", help="Batch-extract speaker embeddings from a manifest JSON")
    p_embed.add_argument("--manifest", required=True, help="Path to manifest JSON")
    p_embed.add_argument("--model", required=True, help="Path to voiceprint ONNX model (e.g. WeSpeaker cnceleb_resnet34_LM.onnx)")
    p_embed.add_argument("--model-id", default="", help="Optional stable model_id override")
    p_embed.add_argument("--vad-model", default="", help="Path to silero_vad.onnx (required)")
    p_embed.add_argument("--vad-threshold", type=float, default=0.5, help="VAD threshold")
    p_embed.add_argument("--threads", type=int, default=None, help="ONNX intra-op threads (default: HEARD_ONNX_THREADS or 1)")
    p_embed.set_defaults(func=run_embed_command)

    p_serve = sub.add_parser("serve", help="Run HTTP sidecar exposing POST /v1/audio/speaker-embeddings")
    p_serve.add_argument("--model", required=True, help="Path to voiceprint ONNX model (e.g. WeSpeaker cnceleb_resnet34_LM.onnx)")
    p_serve.add_argument("--model-id", default="", help="Optional stable model_id override")
    p_serve.add_argument("--vad-model", default="", help="Path to silero_vad.onnx (required)")
    p_serve.add_argument("--vad-threshold", type=float, default=0.5, help="VAD threshold")
    p_serve.add_argument("--host", default="127.0.0.1", help="Bind host (default loopback 127.0.0.1)")
    p_serve.add_argument("--port", type=int, default=8091, help="Bind port (default 8091)")
    p_serve.add_argument("--api-key", default="", help="Optional Bearer API key (or HEARD_ONNX_API_KEY)")
    p_serve.add_argument("--allow-non-loopback", action="store_true", help="Allow binding to non-loopback host")
    p_serve.add_argument("--threads", type=int, default=None, help="ONNX intra-op threads (default: HEARD_ONNX_THREADS or 1)")
    p_serve.set_defaults(func=run_serve_command)

    return parser


def main(argv: Sequence[str] | None = None) -> int:
    raw_argv = list(sys.argv[1:] if argv is None else argv)
    # Direct compatibility with heard's vad.silero_bin invocation: `<bin> --input <path> ...`
    if raw_argv and raw_argv[0].startswith("-") and "--input" in raw_argv:
        raw_argv = ["vad", *raw_argv]
    parser = build_parser()
    args = parser.parse_args(raw_argv)
    try:
        return int(args.func(args))
    except (FileNotFoundError, ValueError, RuntimeError) as exc:
        sys.stderr.write(f"error: {exc}\n")
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
