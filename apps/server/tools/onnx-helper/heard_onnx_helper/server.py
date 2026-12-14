"""Loopback HTTP sidecar exposing GET /healthz and POST /embed for heard HTTPExtractor."""

from __future__ import annotations

import ipaddress
import json
import stat
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

from .audio import TARGET_SAMPLE_RATE
from .embed import EmbeddingBackend, extract_manifest_slices
from .vad import VADRunner

MAX_REQUEST_BODY_BYTES = 4 << 20
MAX_SLICES_PER_REQUEST = 64
MAX_TOTAL_AUDIO_SECONDS = 3600
MAX_TOTAL_AUDIO_SAMPLES = TARGET_SAMPLE_RATE * MAX_TOTAL_AUDIO_SECONDS


def is_loopback_host(host: str) -> bool:
    h = (host or "").strip().lower()
    if h == "localhost":
        return True
    try:
        return ipaddress.ip_address(h).is_loopback
    except ValueError:
        return False


def validate_slice_audio_path(raw_path: str, allowed_root: Path | None) -> str:
    p = Path(raw_path)
    try:
        resolved = p.resolve(strict=True)
    except OSError as exc:
        raise FileNotFoundError(f"audio file not found: {raw_path}") from exc

    st = resolved.stat()
    if not stat.S_ISREG(st.st_mode):
        raise ValueError(f"audio_path must reference a regular file: {raw_path}")
    if allowed_root is not None and not resolved.is_relative_to(allowed_root):
        raise ValueError(f"audio_path {raw_path!r} is outside allowed directory")
    return str(resolved)


def create_sidecar_server(
    host: str,
    port: int,
    embedder: EmbeddingBackend,
    vad_runner: VADRunner | None = None,
    vad_threshold: float = 0.5,
    allowed_dir: str | Path | None = None,
    allow_non_loopback: bool = False,
    max_total_samples: int = MAX_TOTAL_AUDIO_SAMPLES,
) -> ThreadingHTTPServer:
    if not allow_non_loopback and not is_loopback_host(host):
        raise ValueError(f"refusing to bind voiceprint sidecar to non-loopback host {host!r}; pass --allow-non-loopback to override")

    allowed_root: Path | None = None
    if allowed_dir is not None and str(allowed_dir).strip() != "":
        allowed_root = Path(allowed_dir).resolve(strict=True)
        if not allowed_root.is_dir():
            raise ValueError(f"allowed_dir is not a directory: {allowed_dir}")

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
            return

        def _send_json(self, status: int, payload: dict[str, Any]) -> None:
            raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def do_GET(self) -> None:  # noqa: N802
            if self.path.split("?", 1)[0] == "/healthz":
                self._send_json(
                    HTTPStatus.OK,
                    {
                        "status": "ok",
                        "model_id": embedder.model_id,
                        "dim": embedder.dim,
                    },
                )
                return
            self._send_json(HTTPStatus.NOT_FOUND, {"error": "not found"})

        def do_POST(self) -> None:  # noqa: N802
            if self.path.split("?", 1)[0] != "/embed":
                self._send_json(HTTPStatus.NOT_FOUND, {"error": "not found"})
                return
            try:
                length = int(self.headers.get("Content-Length", "0"))
            except ValueError:
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": "invalid Content-Length"})
                return
            if length <= 0 or length > MAX_REQUEST_BODY_BYTES:
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": "invalid request body size"})
                return
            try:
                body = self.rfile.read(length)
                req = json.loads(body.decode("utf-8"))
                if not isinstance(req, dict):
                    raise ValueError("request body must be a JSON object")
                slices = req.get("slices")
                if not isinstance(slices, list):
                    raise ValueError("slices must be a JSON array")
                if len(slices) > MAX_SLICES_PER_REQUEST:
                    raise ValueError(f"slices count {len(slices)} exceeds maximum of {MAX_SLICES_PER_REQUEST}")

                validated_slices: list[dict[str, Any]] = []
                for item in slices:
                    if not isinstance(item, dict):
                        raise ValueError("each slice must be a JSON object")
                    label = str(item.get("speaker_label", "")).strip()
                    raw_audio_path = str(item.get("audio_path", "")).strip()
                    if not label or not raw_audio_path:
                        raise ValueError("each slice requires non-empty speaker_label and audio_path")
                    safe_path = validate_slice_audio_path(raw_audio_path, allowed_root)
                    validated_slices.append({
                        **item,
                        "speaker_label": label,
                        "audio_path": safe_path,
                    })

                resp = extract_manifest_slices(
                    validated_slices,
                    embedder=embedder,
                    vad_runner=vad_runner,
                    vad_threshold=vad_threshold,
                    max_total_samples=max_total_samples,
                )
                self._send_json(HTTPStatus.OK, resp)
            except FileNotFoundError as exc:
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": str(exc)})
            except ValueError as exc:
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": str(exc)})
            except Exception as exc:
                self._send_json(HTTPStatus.INTERNAL_SERVER_ERROR, {"error": str(exc)})

    return ThreadingHTTPServer((host, port), Handler)
