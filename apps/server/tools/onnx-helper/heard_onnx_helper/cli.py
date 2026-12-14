"""CLI entry point supporting `vad`, `embed`, and `serve` subcommands."""

from __future__ import annotations

import argparse
import json
import os
import sys
from pathlib import Path
from typing import Sequence

from .audio import load_audio_16k_mono
from .embed import OnnxSpeakerEmbedder, build_vad_runner, extract_manifest_slices
from .server import create_sidecar_server


def _enforce_thread_env(threads: int) -> None:
    t = str(max(1, int(threads)))
    os.environ.setdefault("OMP_NUM_THREADS", t)
    os.environ.setdefault("ORT_INTRA_OP_NUM_THREADS", t)
    os.environ.setdefault("ORT_INTER_OP_NUM_THREADS", "1")


def run_vad_command(args: argparse.Namespace) -> int:
    _enforce_thread_env(args.threads)
    wav = load_audio_16k_mono(args.input)
    runner = build_vad_runner(args.model, threads=args.threads)
    segments = runner.detect(wav, threshold=args.threshold)
    payload = {"segments": [s.to_dict() for s in segments]}
    sys.stdout.write(json.dumps(payload, ensure_ascii=False) + "\n")
    return 0


def run_embed_command(args: argparse.Namespace) -> int:
    _enforce_thread_env(args.threads)
    manifest_raw = Path(args.manifest).read_text(encoding="utf-8")
    manifest = json.loads(manifest_raw)
    slices = manifest.get("slices", [])
    if not isinstance(slices, list):
        raise ValueError("manifest.slices must be an array")
    embedder = OnnxSpeakerEmbedder(args.model, model_id=args.model_id or "", threads=args.threads)
    vad_runner = build_vad_runner(args.vad_model, threads=args.threads)
    resp = extract_manifest_slices(slices, embedder=embedder, vad_runner=vad_runner, vad_threshold=args.vad_threshold)
    sys.stdout.write(json.dumps(resp, ensure_ascii=False) + "\n")
    return 0


def run_serve_command(args: argparse.Namespace) -> int:
    _enforce_thread_env(args.threads)
    embedder = OnnxSpeakerEmbedder(args.model, model_id=args.model_id or "", threads=args.threads)
    vad_runner = build_vad_runner(args.vad_model, threads=args.threads)
    srv = create_sidecar_server(
        host=args.host,
        port=args.port,
        embedder=embedder,
        vad_runner=vad_runner,
        vad_threshold=args.vad_threshold,
        allowed_dir=args.allowed_dir or None,
        allow_non_loopback=args.allow_non_loopback,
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

    p_vad = sub.add_parser("vad", help="Run Silero VAD and emit speech segments JSON")
    p_vad.add_argument("--input", required=True, help="Path to audio file")
    p_vad.add_argument("--model", default="", help="Optional path to silero_vad.onnx")
    p_vad.add_argument("--threshold", type=float, default=0.5, help="Speech probability threshold")
    p_vad.add_argument("--threads", type=int, default=1, help="ONNX intra-op threads")
    p_vad.set_defaults(func=run_vad_command)

    p_embed = sub.add_parser("embed", help="Batch-extract speaker embeddings from a manifest JSON")
    p_embed.add_argument("--manifest", required=True, help="Path to manifest JSON")
    p_embed.add_argument("--model", required=True, help="Path to voiceprint ONNX model")
    p_embed.add_argument("--model-id", default="", help="Optional stable model_id override")
    p_embed.add_argument("--vad-model", default="", help="Optional path to silero_vad.onnx")
    p_embed.add_argument("--vad-threshold", type=float, default=0.5, help="VAD threshold")
    p_embed.add_argument("--threads", type=int, default=1, help="ONNX intra-op threads")
    p_embed.set_defaults(func=run_embed_command)

    p_serve = sub.add_parser("serve", help="Run loopback HTTP sidecar for voiceprint extraction")
    p_serve.add_argument("--model", required=True, help="Path to voiceprint ONNX model")
    p_serve.add_argument("--model-id", default="", help="Optional stable model_id override")
    p_serve.add_argument("--vad-model", default="", help="Optional path to silero_vad.onnx")
    p_serve.add_argument("--vad-threshold", type=float, default=0.5, help="VAD threshold")
    p_serve.add_argument("--host", default="127.0.0.1", help="Bind host (default loopback 127.0.0.1)")
    p_serve.add_argument("--port", type=int, default=8091, help="Bind port (default 8091)")
    p_serve.add_argument("--allowed-dir", default="", help="Optional root directory confining slice audio_path reads")
    p_serve.add_argument("--allow-non-loopback", action="store_true", help="Allow binding to non-loopback host")
    p_serve.add_argument("--threads", type=int, default=1, help="ONNX intra-op threads")
    p_serve.set_defaults(func=run_serve_command)

    return parser


def main(argv: Sequence[str] | None = None) -> int:
    raw_argv = list(sys.argv[1:] if argv is None else argv)
    # Direct compatibility with heard's vad.silero_bin invocation: `<bin> --input <path> ...`
    if raw_argv and raw_argv[0].startswith("-") and "--input" in raw_argv:
        raw_argv = ["vad", *raw_argv]
    parser = build_parser()
    args = parser.parse_args(raw_argv)
    return int(args.func(args))


if __name__ == "__main__":
    raise SystemExit(main())
