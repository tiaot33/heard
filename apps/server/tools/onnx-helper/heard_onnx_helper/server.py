"""HTTP sidecar exposing GET /healthz and POST /v1/audio/speaker-embeddings (multipart audio bytes)."""

from __future__ import annotations

import email.policy
import hmac
import ipaddress
import json
import socket
import tempfile
import threading
from email.message import Message
from email.parser import BytesHeaderParser
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

from .audio import TARGET_SAMPLE_RATE, safe_audio_suffix
from .embed import (
    DEFAULT_MAX_SLICE_AUDIO_SAMPLES,
    AudioDecodeError,
    AudioFileSlice,
    AudioLimitError,
    EmbeddingBackend,
    extract_audio_file_slices,
)
from .vad import VADRunner

SERVICE_NAME = "heard-onnx-helper"
SPEAKER_EMBEDDINGS_PATH = "/v1/audio/speaker-embeddings"
MAX_REQUEST_BODY_BYTES = 96 << 20  # 96 MiB (fits up to 64 x 30s 16 kHz mono slices)
MAX_SLICES_PER_REQUEST = 64
MAX_TOTAL_AUDIO_SECONDS = 3600
MAX_TOTAL_AUDIO_SAMPLES = TARGET_SAMPLE_RATE * MAX_TOTAL_AUDIO_SECONDS
MAX_SLICE_AUDIO_SAMPLES = DEFAULT_MAX_SLICE_AUDIO_SAMPLES
MAX_META_PART_BYTES = 1 << 20  # 1 MiB
MAX_PART_HEADER_BYTES = 16 << 10  # 16 KiB
MAX_MULTIPART_PARTS = MAX_SLICES_PER_REQUEST + 8
DEFAULT_REQUEST_TIMEOUT_SECONDS = 30.0
_STREAM_CHUNK_BYTES = 64 << 10


class _UnsupportedMediaTypeError(Exception):
    pass


class _PayloadTooLargeError(Exception):
    pass


def is_loopback_host(host: str) -> bool:
    h = (host or "").strip().lower()
    if h == "localhost":
        return True
    try:
        return ipaddress.ip_address(h).is_loopback
    except ValueError:
        return False


def _extract_multipart_boundary(content_type: str) -> bytes:
    raw_ct = (content_type or "").strip()
    if not raw_ct:
        raise _UnsupportedMediaTypeError("Content-Type must be multipart/form-data")
    msg = Message()
    msg["content-type"] = raw_ct
    if msg.get_content_type() != "multipart/form-data":
        raise _UnsupportedMediaTypeError("Content-Type must be multipart/form-data")
    boundary = msg.get_param("boundary")
    if not isinstance(boundary, str) or not boundary.strip():
        raise ValueError("multipart/form-data missing boundary parameter")
    return boundary.strip().encode("latin-1")


def parse_multipart_form_data(content_type: str, body: bytes) -> dict[str, tuple[bytes, str]]:
    """Binary-safe RFC 7578 multipart/form-data parser without deprecated cgi module."""
    boundary = _extract_multipart_boundary(content_type)
    delimiter = b"--" + boundary
    crlf_delim = b"\r\n" + delimiter
    lf_delim = b"\n" + delimiter

    pos = body.find(delimiter)
    if pos < 0:
        raise ValueError("multipart body missing opening boundary")
    pos += len(delimiter)

    header_parser = BytesHeaderParser(policy=email.policy.default)
    parts: dict[str, tuple[bytes, str]] = {}
    closed = False

    while pos < len(body):
        if body[pos : pos + 2] == b"--":
            closed = True
            break
        if body[pos : pos + 2] == b"\r\n":
            pos += 2
        elif body[pos : pos + 1] == b"\n":
            pos += 1
        else:
            raise ValueError("malformed multipart boundary line ending")

        hdr_end = body.find(b"\r\n\r\n", pos)
        sep_len = 4
        if hdr_end < 0:
            hdr_end = body.find(b"\n\n", pos)
            sep_len = 2
        if hdr_end < 0:
            raise ValueError("malformed multipart part headers")

        headers = header_parser.parsebytes(body[pos:hdr_end])
        body_start = hdr_end + sep_len

        next_crlf = body.find(crlf_delim, body_start)
        next_lf = body.find(lf_delim, body_start)
        if next_crlf >= 0 and (next_lf < 0 or next_crlf <= next_lf):
            part_end = next_crlf
            pos = next_crlf + len(crlf_delim)
        elif next_lf >= 0:
            part_end = next_lf
            pos = next_lf + len(lf_delim)
        else:
            raise ValueError("truncated multipart body (missing next boundary)")

        name = headers.get_param("name", header="content-disposition")
        filename = headers.get_filename() or ""
        if not isinstance(name, str) or not name.strip():
            raise ValueError("multipart part missing required name parameter")
        if name in parts:
            raise ValueError(f"duplicate multipart part name {name!r}")
        parts[name] = (body[body_start:part_end], str(filename))

    if not closed:
        raise ValueError("truncated multipart body (missing closing boundary)")
    return parts


class _BoundedBodyStream:
    """Fixed Content-Length streaming reader that never buffers the full request body."""

    def __init__(self, rfile: Any, content_length: int) -> None:
        self._rfile = rfile
        self._remaining = content_length
        self.eof = False

    def read(self, size: int = _STREAM_CHUNK_BYTES) -> bytes:
        if self._remaining <= 0:
            self.eof = True
            return b""
        to_read = min(max(1, size), self._remaining)
        chunk = self._rfile.read(to_read)
        if not chunk:
            raise ValueError("unexpected EOF while reading request body")
        self._remaining -= len(chunk)
        if self._remaining == 0:
            self.eof = True
        return chunk


class _ChunkedBodyStream:
    """Streaming HTTP/1.1 Transfer-Encoding: chunked reader enforcing max_bytes."""

    def __init__(self, rfile: Any, max_bytes: int) -> None:
        self._rfile = rfile
        self._max_bytes = max_bytes
        self._total_read = 0
        self._chunk_remaining = 0
        self.eof = False

    def _next_chunk(self) -> bool:
        size_line = self._rfile.readline(65536)
        if not size_line:
            raise ValueError("unexpected EOF in chunked transfer encoding")
        raw_size = size_line.split(b";", 1)[0].strip()
        try:
            chunk_size = int(raw_size, 16)
        except ValueError as exc:
            raise ValueError("invalid chunk size in chunked transfer encoding") from exc
        if chunk_size < 0:
            raise ValueError("negative chunk size")
        if chunk_size == 0:
            while True:
                trailer = self._rfile.readline(65536)
                if not trailer or trailer in (b"\r\n", b"\n"):
                    break
            self.eof = True
            return False
        if self._total_read + chunk_size > self._max_bytes:
            raise _PayloadTooLargeError("request body exceeds maximum allowed size")
        self._chunk_remaining = chunk_size
        return True

    def read(self, size: int = _STREAM_CHUNK_BYTES) -> bytes:
        if self.eof:
            return b""
        if self._chunk_remaining == 0:
            if not self._next_chunk():
                return b""
        to_read = min(max(1, size), self._chunk_remaining)
        chunk = self._rfile.read(to_read)
        if not chunk:
            raise ValueError("unexpected EOF while reading chunked request body")
        self._chunk_remaining -= len(chunk)
        self._total_read += len(chunk)
        if self._chunk_remaining == 0:
            line_end = self._rfile.readline(4)
            if line_end not in (b"\r\n", b"\n"):
                raise ValueError("malformed chunk terminator")
        return chunk


def _fill_buffer(buf: bytearray, stream: Any, min_bytes: int) -> None:
    while len(buf) < min_bytes:
        chunk = stream.read(_STREAM_CHUNK_BYTES)
        if not chunk:
            break
        buf.extend(chunk)


def stream_parse_multipart_form_data(
    content_type: str,
    stream: Any,
    spool_dir: Path,
    max_parts: int = MAX_MULTIPART_PARTS,
) -> tuple[bytes | None, dict[str, tuple[Path, str, int]]]:
    """Stream-parse RFC 7578 multipart/form-data directly into spooled files with O(chunk) RAM."""
    boundary = _extract_multipart_boundary(content_type)
    delimiter = b"--" + boundary
    crlf_delim = b"\r\n" + delimiter
    lf_delim = b"\n" + delimiter
    keep_tail = len(crlf_delim) - 1

    buf = bytearray()

    # Locate opening boundary while discarding any optional preamble in O(chunk) RAM.
    while True:
        pos = buf.find(delimiter)
        if pos >= 0:
            del buf[: pos + len(delimiter)]
            break
        if len(buf) > len(delimiter) - 1:
            del buf[: -(len(delimiter) - 1)]
        chunk = stream.read(_STREAM_CHUNK_BYTES)
        if not chunk:
            raise ValueError("multipart body missing opening boundary")
        buf.extend(chunk)

    header_parser = BytesHeaderParser(policy=email.policy.default)
    meta_bytes: bytes | None = None
    file_parts: dict[str, tuple[Path, str, int]] = {}
    seen_names: set[str] = set()
    closed = False

    while True:
        _fill_buffer(buf, stream, 2)
        if len(buf) < 2:
            raise ValueError("truncated multipart body (missing closing boundary)")
        if buf[:2] == b"--":
            del buf[:2]
            closed = True
            break
        if buf[:2] == b"\r\n":
            del buf[:2]
        elif buf[:1] == b"\n":
            del buf[:1]
        else:
            raise ValueError("malformed multipart boundary line ending")

        if len(seen_names) >= max_parts:
            raise ValueError(f"multipart part count exceeds maximum of {max_parts}")

        # Read part headers up to CRLFCRLF or LFLF.
        while True:
            hdr_crlf = buf.find(b"\r\n\r\n")
            hdr_lf = buf.find(b"\n\n")
            if hdr_crlf >= 0 and (hdr_lf < 0 or hdr_crlf <= hdr_lf):
                hdr_end = hdr_crlf
                sep_len = 4
                break
            if hdr_lf >= 0:
                hdr_end = hdr_lf
                sep_len = 2
                break
            if len(buf) > MAX_PART_HEADER_BYTES:
                raise ValueError("multipart part headers exceed maximum allowed size")
            chunk = stream.read(_STREAM_CHUNK_BYTES)
            if not chunk:
                raise ValueError("malformed multipart part headers")
            buf.extend(chunk)

        if hdr_end > MAX_PART_HEADER_BYTES:
            raise ValueError("multipart part headers exceed maximum allowed size")

        headers = header_parser.parsebytes(bytes(buf[:hdr_end]))
        del buf[: hdr_end + sep_len]

        name = headers.get_param("name", header="content-disposition")
        filename = headers.get_filename() or ""
        if not isinstance(name, str) or not name.strip():
            raise ValueError("multipart part missing required name parameter")
        if name in seen_names:
            raise ValueError(f"duplicate multipart part name {name!r}")
        seen_names.add(name)

        if name == "meta":
            meta_buf = bytearray()
            while True:
                next_crlf = buf.find(crlf_delim)
                next_lf = buf.find(lf_delim)
                if next_crlf >= 0 and (next_lf < 0 or next_crlf <= next_lf):
                    if len(meta_buf) + next_crlf > MAX_META_PART_BYTES:
                        raise ValueError("multipart 'meta' part exceeds maximum allowed size")
                    meta_buf.extend(buf[:next_crlf])
                    del buf[: next_crlf + len(crlf_delim)]
                    break
                if next_lf >= 0:
                    if len(meta_buf) + next_lf > MAX_META_PART_BYTES:
                        raise ValueError("multipart 'meta' part exceeds maximum allowed size")
                    meta_buf.extend(buf[:next_lf])
                    del buf[: next_lf + len(lf_delim)]
                    break
                if len(buf) > keep_tail:
                    flush_len = len(buf) - keep_tail
                    if len(meta_buf) + flush_len > MAX_META_PART_BYTES:
                        raise ValueError("multipart 'meta' part exceeds maximum allowed size")
                    meta_buf.extend(buf[:flush_len])
                    del buf[:flush_len]
                chunk = stream.read(_STREAM_CHUNK_BYTES)
                if not chunk:
                    raise ValueError("truncated multipart body (missing next boundary)")
                buf.extend(chunk)
            meta_bytes = bytes(meta_buf)
        else:
            suffix = safe_audio_suffix(str(filename))
            part_path: Path | None = None
            written = 0
            try:
                tf = tempfile.NamedTemporaryFile(
                    prefix="heard-vp-part-",
                    suffix=suffix,
                    dir=str(spool_dir),
                    delete=False,
                )
                part_path = Path(tf.name)
                with tf:
                    while True:
                        next_crlf = buf.find(crlf_delim)
                        next_lf = buf.find(lf_delim)
                        if next_crlf >= 0 and (next_lf < 0 or next_crlf <= next_lf):
                            if next_crlf > 0:
                                tf.write(buf[:next_crlf])
                                written += next_crlf
                            del buf[: next_crlf + len(crlf_delim)]
                            break
                        if next_lf >= 0:
                            if next_lf > 0:
                                tf.write(buf[:next_lf])
                                written += next_lf
                            del buf[: next_lf + len(lf_delim)]
                            break
                        if len(buf) > keep_tail:
                            flush_len = len(buf) - keep_tail
                            tf.write(buf[:flush_len])
                            written += flush_len
                            del buf[:flush_len]
                        chunk = stream.read(_STREAM_CHUNK_BYTES)
                        if not chunk:
                            raise ValueError("truncated multipart body (missing next boundary)")
                        buf.extend(chunk)
            except Exception:
                if part_path is not None:
                    try:
                        part_path.unlink(missing_ok=True)
                    except OSError:
                        pass
                raise
            file_parts[name] = (part_path, str(filename), written)

    if not closed:
        raise ValueError("truncated multipart body (missing closing boundary)")

    # Drain any remaining epilogue bytes (e.g. trailing CRLF) so HTTP/1.1 keep-alive stays aligned.
    while stream.read(_STREAM_CHUNK_BYTES):
        pass

    return meta_bytes, file_parts


def _validate_multipart_request(
    meta_bytes: bytes | None,
    file_parts: dict[str, tuple[Path, str, int]],
) -> list[AudioFileSlice]:
    if meta_bytes is None:
        raise ValueError("missing required multipart field 'meta'")
    meta = json.loads(meta_bytes.decode("utf-8"))
    if not isinstance(meta, dict):
        raise ValueError("meta must be a JSON object")
    slices = meta.get("slices")
    if not isinstance(slices, list):
        raise ValueError("meta.slices must be a JSON array")
    if len(slices) > MAX_SLICES_PER_REQUEST:
        raise ValueError(
            f"slices count {len(slices)} exceeds maximum of {MAX_SLICES_PER_REQUEST}"
        )

    file_slices: list[AudioFileSlice] = []
    seen_labels: set[str] = set()
    for idx, item in enumerate(slices):
        if not isinstance(item, dict):
            raise ValueError(f"slices[{idx}] must be a JSON object")
        raw_label = item.get("speaker_label")
        raw_field = item.get("field")
        if not isinstance(raw_label, str) or not isinstance(raw_field, str):
            raise ValueError(f"slices[{idx}] speaker_label and field must be strings")
        label = raw_label.strip()
        field = raw_field.strip()
        if not label or not field:
            raise ValueError(f"slices[{idx}] requires non-empty speaker_label and field")
        if "source_type" in item:
            raw_source_type = item["source_type"]
            if not isinstance(raw_source_type, str):
                raise ValueError(f"slices[{idx}] source_type must be a string")
            source_type = raw_source_type.strip()
        else:
            source_type = ""
        if label in seen_labels:
            raise ValueError(f"duplicate speaker_label {label!r}")
        seen_labels.add(label)
        audio_part = file_parts.get(field)
        if audio_part is None or audio_part[2] <= 0:
            raise ValueError(f"missing or empty multipart audio field {field!r}")
        file_slices.append(
            AudioFileSlice(
                speaker_label=label,
                audio_path=audio_part[0],
                source_type=source_type,
            )
        )
    return file_slices


def create_sidecar_server(
    host: str,
    port: int,
    embedder: EmbeddingBackend,
    vad_runner: VADRunner,
    vad_threshold: float = 0.5,
    allow_non_loopback: bool = False,
    api_key: str = "",
    max_total_samples: int = MAX_TOTAL_AUDIO_SAMPLES,
    max_request_body_bytes: int = MAX_REQUEST_BODY_BYTES,
    max_slice_samples: int = MAX_SLICE_AUDIO_SAMPLES,
    ffmpeg_bin: str = "ffmpeg",
    request_timeout: float = DEFAULT_REQUEST_TIMEOUT_SECONDS,
) -> ThreadingHTTPServer:
    if not allow_non_loopback and not is_loopback_host(host):
        raise ValueError(
            f"refusing to bind voiceprint sidecar to non-loopback host {host!r}; "
            "pass --allow-non-loopback to override"
        )
    if vad_runner is None:
        raise ValueError("vad_runner is required")

    expected_api_key = (api_key or "").strip()
    effective_timeout = (
        float(request_timeout) if request_timeout and request_timeout > 0 else DEFAULT_REQUEST_TIMEOUT_SECONDS
    )
    infer_sem = threading.Semaphore(1)

    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"
        timeout = effective_timeout

        def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
            return

        def _send_json(self, status: int, payload: dict[str, Any], close: bool = False) -> None:
            raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
            try:
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                if close:
                    self.send_header("Connection", "close")
                    self.close_connection = True
                self.end_headers()
                self.wfile.write(raw)
            except (BrokenPipeError, ConnectionResetError, TimeoutError, OSError):
                self.close_connection = True

        def _check_auth(self) -> bool:
            if not expected_api_key:
                return True
            auth = (self.headers.get("Authorization") or "").strip()
            prefix = "Bearer "
            if len(auth) <= len(prefix) or auth[: len(prefix)].lower() != "bearer ":
                return False
            token = auth[len(prefix) :].strip()
            return hmac.compare_digest(token, expected_api_key)

        def _open_body_stream(self) -> _BoundedBodyStream | _ChunkedBodyStream:
            te = (self.headers.get("Transfer-Encoding") or "").lower()
            if "chunked" in te:
                return _ChunkedBodyStream(self.rfile, max_request_body_bytes)
            raw_len = self.headers.get("Content-Length")
            if raw_len is None:
                raise ValueError("missing Content-Length or Transfer-Encoding: chunked")
            try:
                length = int(raw_len)
            except ValueError as exc:
                raise ValueError("invalid Content-Length") from exc
            if length <= 0:
                raise ValueError("invalid request body size")
            if length > max_request_body_bytes:
                raise _PayloadTooLargeError("request body exceeds maximum allowed size")
            return _BoundedBodyStream(self.rfile, length)

        def do_GET(self) -> None:  # noqa: N802
            if self.path.split("?", 1)[0] == "/healthz":
                self._send_json(
                    HTTPStatus.OK,
                    {
                        "status": "ok",
                        "service": SERVICE_NAME,
                        "model_id": embedder.model_id,
                        "dim": embedder.dim,
                    },
                )
                return
            self._send_json(HTTPStatus.NOT_FOUND, {"error": "not found"})

        def do_POST(self) -> None:  # noqa: N802
            if self.path.split("?", 1)[0] != SPEAKER_EMBEDDINGS_PATH:
                self._send_json(HTTPStatus.NOT_FOUND, {"error": "not found"}, close=True)
                return
            if not self._check_auth():
                self._send_json(HTTPStatus.UNAUTHORIZED, {"error": "unauthorized"}, close=True)
                return

            content_type = self.headers.get("Content-Type", "")
            try:
                _extract_multipart_boundary(content_type)
            except _UnsupportedMediaTypeError as exc:
                self._send_json(HTTPStatus.UNSUPPORTED_MEDIA_TYPE, {"error": str(exc)}, close=True)
                return
            except ValueError as exc:
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": str(exc)}, close=True)
                return

            try:
                body_stream = self._open_body_stream()
            except _PayloadTooLargeError as exc:
                self._send_json(HTTPStatus.REQUEST_ENTITY_TOO_LARGE, {"error": str(exc)}, close=True)
                return
            except ValueError as exc:
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": str(exc)}, close=True)
                return

            status: int = HTTPStatus.INTERNAL_SERVER_ERROR
            payload: dict[str, Any] = {"error": "internal server error"}
            close_conn = True

            # Acquire the concurrency gate BEFORE reading/parsing request bodies to bound in-flight memory,
            # and release it BEFORE writing response bytes back to the client.
            with infer_sem:
                with tempfile.TemporaryDirectory(prefix="heard-vp-req-") as req_tmp_dir:
                    file_slices: list[AudioFileSlice] | None = None
                    try:
                        meta_bytes, file_parts = stream_parse_multipart_form_data(
                            content_type, body_stream, Path(req_tmp_dir)
                        )
                        file_slices = _validate_multipart_request(meta_bytes, file_parts)
                    except _PayloadTooLargeError as exc:
                        status = HTTPStatus.REQUEST_ENTITY_TOO_LARGE
                        payload = {"error": str(exc)}
                        close_conn = True
                    except (TimeoutError, socket.timeout):
                        status = HTTPStatus.REQUEST_TIMEOUT
                        payload = {"error": "request body read timed out"}
                        close_conn = True
                    except (ValueError, json.JSONDecodeError, UnicodeDecodeError) as exc:
                        status = HTTPStatus.BAD_REQUEST
                        payload = {"error": str(exc)}
                        close_conn = not body_stream.eof
                    except Exception as exc:
                        status = HTTPStatus.INTERNAL_SERVER_ERROR
                        payload = {"error": str(exc)}
                        close_conn = not body_stream.eof

                    if file_slices is not None:
                        try:
                            resp = extract_audio_file_slices(
                                file_slices,
                                embedder=embedder,
                                vad_runner=vad_runner,
                                vad_threshold=vad_threshold,
                                max_total_samples=max_total_samples,
                                max_slice_samples=max_slice_samples,
                                ffmpeg_bin=ffmpeg_bin,
                            )
                            status = HTTPStatus.OK
                            payload = resp
                            close_conn = False
                        except (AudioLimitError, AudioDecodeError) as exc:
                            status = HTTPStatus.UNPROCESSABLE_ENTITY
                            payload = {"error": str(exc)}
                            close_conn = not body_stream.eof
                        except Exception as exc:
                            status = HTTPStatus.INTERNAL_SERVER_ERROR
                            payload = {"error": str(exc)}
                            close_conn = not body_stream.eof

            self._send_json(status, payload, close=close_conn)

    return ThreadingHTTPServer((host, port), Handler)
