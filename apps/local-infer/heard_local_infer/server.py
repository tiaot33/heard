from __future__ import annotations

import asyncio
import hmac
import json
import logging
import os
import shutil
import signal
import sys
import time
import uuid
from collections import deque
from contextlib import asynccontextmanager, suppress
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from fastapi import FastAPI, Request
from fastapi.responses import JSONResponse
from python_multipart.multipart import MultipartParser, parse_options_header
from starlette.requests import ClientDisconnect

from heard_local_infer.config import SERVICE_IDENTITY, Config
from heard_local_infer.pipeline import (
    AudioTooLongError,
    InvalidAudioError,
    UnsupportedMediaError,
    decode_audio_to_24k_wav,
    format_transcription_response,
    parse_hotwords,
    validate_audio_filename,
    validate_response_format,
)

logger = logging.getLogger("heard_local_infer")
RETRY_AFTER_SEC = "5"
MAX_TEXT_FIELD_BYTES = 64 * 1024


class ClientDisconnectedError(Exception):
    """Raised when the HTTP client disconnects before completion (HTTP 499)."""


class UploadTooLargeError(Exception):
    """Raised when streaming upload exceeds max_upload_bytes (HTTP 413)."""


class UploadTimeoutError(Exception):
    """Raised when streaming upload stalls past upload_timeout_sec (HTTP 408)."""


class QueueBusyError(Exception):
    """Raised when single-slot queue is saturated (HTTP 503)."""


class ShuttingDownError(Exception):
    """Raised when server is shutting down (HTTP 503)."""


class WorkerBusyError(Exception):
    """Raised when unload is requested while inference is active (HTTP 409)."""


def _openai_error(
    status_code: int,
    error_type: str,
    message: str,
    *,
    headers: dict[str, str] | None = None,
) -> JSONResponse:
    return JSONResponse(
        status_code=status_code,
        content={"error": {"message": message, "type": error_type}},
        headers=headers,
    )


class FifoSlotLimiter:
    """Single active inference slot with bounded FIFO wait queue."""

    def __init__(self, max_queue_size: int) -> None:
        self.max_queue_size = max(0, int(max_queue_size))
        self.active = 0
        self.waiters: deque[asyncio.Future[None]] = deque()
        self.shutting_down = False

    @property
    def queued(self) -> int:
        return sum(1 for fut in self.waiters if not fut.done())

    async def acquire(self) -> None:
        if self.shutting_down:
            raise ShuttingDownError("server is shutting down; retry after backoff")
        if self.active == 0 and not self.waiters:
            self.active = 1
            return
        if self.queued >= self.max_queue_size:
            raise QueueBusyError("inference worker and queue are saturated; retry after backoff")

        loop = asyncio.get_running_loop()
        fut: asyncio.Future[None] = loop.create_future()
        self.waiters.append(fut)
        try:
            await fut
        except BaseException:
            with suppress(ValueError):
                self.waiters.remove(fut)
            if fut.done() and not fut.cancelled() and fut.exception() is None:
                # Was already promoted right as cancellation hit; release slot cleanly.
                self.release()
            raise

    def release(self) -> None:
        while self.waiters:
            nxt = self.waiters.popleft()
            if not nxt.done():
                if self.shutting_down:
                    nxt.set_exception(
                        ShuttingDownError("server is shutting down; retry after backoff")
                    )
                    continue
                nxt.set_result(None)
                return
        self.active = 0

    def begin_shutdown(self) -> None:
        self.shutting_down = True
        while self.waiters:
            nxt = self.waiters.popleft()
            if not nxt.done():
                nxt.set_exception(
                    ShuttingDownError("server is shutting down; retry after backoff")
                )


class WorkerManager:
    """Manages the isolated MLX inference subprocess with idle unload and SIGKILL abort."""

    def __init__(self, cfg: Config, worker_cmd: list[str] | None = None) -> None:
        self.cfg = cfg
        self.worker_cmd = worker_cmd or [
            sys.executable,
            "-m",
            "heard_local_infer.worker",
            "--asr-model",
            cfg.models.asr_model,
            "--aligner-model",
            cfg.models.aligner_model,
            "--max-tokens-per-sec",
            str(cfg.models.max_tokens_per_sec),
            "--repetition-penalty",
            str(cfg.models.repetition_penalty),
            "--prefill-step-size",
            str(cfg.models.prefill_step_size),
            "--auto-download",
            "1" if cfg.models.auto_download else "0",
        ]
        self._proc: asyncio.subprocess.Process | None = None
        self._stderr_task: asyncio.Task[None] | None = None
        self._models_loaded = False
        self._last_used = 0.0
        self._busy = False
        self._io_lock = asyncio.Lock()

    @property
    def models_loaded(self) -> bool:
        return self._models_loaded and self._proc is not None and self._proc.returncode is None

    async def _ensure_started(self) -> asyncio.subprocess.Process:
        if self._proc is not None and self._proc.returncode is None:
            return self._proc
        self._models_loaded = False
        proc = await asyncio.create_subprocess_exec(
            *self.worker_cmd,
            stdin=asyncio.subprocess.PIPE,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.PIPE,
            limit=16 * 1024 * 1024,
            start_new_session=(os.name != "nt"),
        )
        self._proc = proc
        self._last_used = time.monotonic()
        self._stderr_task = asyncio.create_task(self._drain_stderr(proc))
        logger.info("spawned MLX worker pid=%s", proc.pid)
        return proc

    async def _drain_stderr(self, proc: asyncio.subprocess.Process) -> None:
        if proc.stderr is None:
            return
        with suppress(OSError, asyncio.CancelledError):
            while line := await proc.stderr.readline():
                text = line.decode("utf-8", errors="replace").rstrip()
                if text:
                    logger.info("%s", text)

    async def kill(self, reason: str = "shutdown") -> None:
        proc = self._proc
        self._proc = None
        self._models_loaded = False
        if proc is None:
            return
        if proc.returncode is None:
            logger.info("stopping MLX worker pid=%s reason=%s", proc.pid, reason)
            try:
                if os.name != "nt":
                    os.killpg(proc.pid, signal.SIGKILL)
                else:
                    proc.kill()
            except ProcessLookupError:
                pass
            with suppress(BaseException):
                await asyncio.wait_for(proc.wait(), timeout=2.0)
        if self._stderr_task is not None:
            self._stderr_task.cancel()
            with suppress(BaseException):
                await self._stderr_task
            self._stderr_task = None

    async def unload_if_idle(self) -> bool:
        if self._busy:
            raise WorkerBusyError("cannot unload while an inference job is active")
        was_running = self._proc is not None and self._proc.returncode is None
        await self.kill(reason="manual_unload")
        return was_running

    async def check_idle_unload(self) -> None:
        idle_sec = self.cfg.server.idle_unload_sec
        if idle_sec <= 0 or self._busy or self._proc is None:
            return
        if self._proc.returncode is not None:
            self._proc = None
            self._models_loaded = False
            return
        if (time.monotonic() - self._last_used) >= idle_sec:
            await self.kill(reason="idle_unload")

    async def _rpc(self, payload: dict[str, Any]) -> dict[str, Any]:
        async with self._io_lock:
            self._busy = True
            try:
                proc = await self._ensure_started()
                assert proc.stdin is not None and proc.stdout is not None
                req_id = uuid.uuid4().hex
                payload = {"id": req_id, **payload}
                proc.stdin.write((json.dumps(payload, ensure_ascii=False) + "\n").encode("utf-8"))
                await proc.stdin.drain()
                raw = await proc.stdout.readline()
                if not raw:
                    rc = await proc.wait()
                    self._proc = None
                    self._models_loaded = False
                    raise RuntimeError(f"MLX worker exited unexpectedly (code={rc})")
                resp = json.loads(raw.decode("utf-8"))
                self._last_used = time.monotonic()
                if resp.get("models_loaded") is True:
                    self._models_loaded = True
                if not resp.get("ok"):
                    raise RuntimeError(str(resp.get("error") or "MLX worker failed"))
                return resp
            except asyncio.CancelledError:
                await self.kill(reason="cancelled")
                raise
            finally:
                self._busy = False
                self._last_used = time.monotonic()

    async def preload(self) -> None:
        await self._rpc({"cmd": "preload"})

    async def transcribe(
        self,
        *,
        wav_path: Path,
        duration_sec: float,
        hotwords: list[str],
        language: str | None,
    ) -> dict[str, Any]:
        return await self._rpc(
            {
                "cmd": "transcribe",
                "wav_path": str(wav_path),
                "duration_sec": duration_sec,
                "hotwords": hotwords,
                "language": language,
            }
        )


@dataclass(slots=True)
class ParsedMultipart:
    file_path: Path | None = None
    filename: str | None = None
    content_type: str | None = None
    fields: dict[str, str] = field(default_factory=dict)


async def stream_parse_multipart(
    request: Request,
    req_dir: Path,
    *,
    max_upload_bytes: int,
    upload_timeout_sec: float,
) -> ParsedMultipart:
    content_type_header = request.headers.get("content-type", "")
    ctype, params = parse_options_header(content_type_header.encode("latin-1"))
    if ctype != b"multipart/form-data" or b"boundary" not in params:
        raise InvalidAudioError("Content-Type must be multipart/form-data with boundary")

    parsed = ParsedMultipart()
    cur_headers: dict[str, str] = {}
    cur_header_name = bytearray()
    cur_header_val = bytearray()
    cur_field_name: str | None = None
    cur_is_file = False
    cur_file_handle = None
    cur_field_buf = bytearray()
    uploaded_file_bytes = 0
    stream_error: Exception | None = None

    def on_part_begin() -> None:
        nonlocal cur_headers, cur_field_name, cur_is_file, cur_file_handle, cur_field_buf
        cur_headers = {}
        cur_field_name = None
        cur_is_file = False
        cur_file_handle = None
        cur_field_buf = bytearray()

    def on_header_field(data: bytes, start: int, end: int) -> None:
        cur_header_name.extend(data[start:end])

    def on_header_value(data: bytes, start: int, end: int) -> None:
        cur_header_val.extend(data[start:end])

    def on_header_end() -> None:
        name = cur_header_name.decode("latin-1").strip().lower()
        val = cur_header_val.decode("latin-1").strip()
        cur_headers[name] = val
        cur_header_name.clear()
        cur_header_val.clear()

    def on_headers_finished() -> None:
        nonlocal cur_field_name, cur_is_file, cur_file_handle
        disp = cur_headers.get("content-disposition", "")
        _, dparams = parse_options_header(disp.encode("latin-1"))
        raw_name = dparams.get(b"name", b"").decode("utf-8", errors="replace")
        raw_filename = dparams.get(b"filename")
        cur_field_name = raw_name
        if raw_name == "file" or raw_filename is not None:
            cur_is_file = True
            if raw_name == "file" and parsed.file_path is None:
                parsed.filename = (
                    raw_filename.decode("utf-8", errors="replace")
                    if raw_filename is not None
                    else ""
                )
                parsed.content_type = cur_headers.get("content-type", "")
                ext = Path(parsed.filename).suffix.lower()
                safe_ext = ext if (ext.startswith(".") and ext[1:].isalnum() and len(ext) <= 8) else ".bin"
                dest = req_dir / f"upload{safe_ext}"
                parsed.file_path = dest
                cur_file_handle = dest.open("wb")

    def on_part_data(data: bytes, start: int, end: int) -> None:
        nonlocal uploaded_file_bytes, stream_error
        if stream_error is not None:
            return
        chunk = data[start:end]
        if cur_is_file:
            if cur_file_handle is not None:
                uploaded_file_bytes += len(chunk)
                if uploaded_file_bytes > max_upload_bytes:
                    stream_error = UploadTooLargeError(
                        f"upload exceeds max_upload_bytes ({max_upload_bytes})"
                    )
                    return
                cur_file_handle.write(chunk)
        elif cur_field_name:
            if len(cur_field_buf) + len(chunk) > MAX_TEXT_FIELD_BYTES:
                stream_error = InvalidAudioError(f"form field {cur_field_name!r} too large")
                return
            cur_field_buf.extend(chunk)

    def on_part_end() -> None:
        nonlocal cur_file_handle
        if cur_file_handle is not None:
            cur_file_handle.close()
            cur_file_handle = None
        elif cur_field_name and not cur_is_file:
            parsed.fields[cur_field_name] = cur_field_buf.decode("utf-8", errors="replace")

    parser = MultipartParser(
        params[b"boundary"],
        {
            "on_part_begin": on_part_begin,
            "on_header_field": on_header_field,
            "on_header_value": on_header_value,
            "on_header_end": on_header_end,
            "on_headers_finished": on_headers_finished,
            "on_part_data": on_part_data,
            "on_part_end": on_part_end,
        },
    )

    stream = request.stream()
    try:
        while True:
            try:
                chunk = await asyncio.wait_for(stream.__anext__(), timeout=upload_timeout_sec)
            except StopAsyncIteration:
                break
            except TimeoutError as exc:
                raise UploadTimeoutError(
                    f"upload stalled for more than {upload_timeout_sec:.0f}s"
                ) from exc
            if chunk:
                parser.write(chunk)
                if stream_error is not None:
                    raise stream_error
        parser.finalize()
        if stream_error is not None:
            raise stream_error
    finally:
        if cur_file_handle is not None:
            cur_file_handle.close()

    return parsed


async def _run_cancellable_on_disconnect(request: Request, coro: Any) -> Any:
    task = asyncio.create_task(coro)

    async def _watch_disconnect() -> None:
        while not task.done():
            if await request.is_disconnected():
                task.cancel()
                return
            await asyncio.sleep(0.1)

    watcher = asyncio.create_task(_watch_disconnect())
    try:
        return await task
    except asyncio.CancelledError as exc:
        if await request.is_disconnected():
            raise ClientDisconnectedError("client disconnected") from exc
        raise
    finally:
        watcher.cancel()
        with suppress(BaseException):
            await watcher


def create_app(cfg: Config, *, worker_cmd: list[str] | None = None) -> FastAPI:
    limiter = FifoSlotLimiter(cfg.server.max_queue_size)
    worker = WorkerManager(cfg, worker_cmd=worker_cmd)
    instance_tmp = cfg.resolved_temp_dir / f"inst-{uuid.uuid4()}"

    @asynccontextmanager
    async def lifespan(_app: FastAPI):
        instance_tmp.mkdir(parents=True, exist_ok=True)
        if cfg.server.preload:
            try:
                await worker.preload()
            except Exception as exc:
                logger.warning("preload failed (will retry lazily): %s", exc)

        async def _watchdog() -> None:
            interval = max(0.2, min(5.0, cfg.server.idle_unload_sec / 4.0)) if cfg.server.idle_unload_sec > 0 else 5.0
            while True:
                await asyncio.sleep(interval)
                await worker.check_idle_unload()

        watchdog_task = asyncio.create_task(_watchdog())
        try:
            yield
        finally:
            limiter.begin_shutdown()
            watchdog_task.cancel()
            with suppress(BaseException):
                await watchdog_task
            await worker.kill(reason="server_shutdown")
            shutil.rmtree(instance_tmp, ignore_errors=True)

    app = FastAPI(title=SERVICE_IDENTITY, lifespan=lifespan, docs_url=None, redoc_url=None, openapi_url=None)
    app.state.cfg = cfg
    app.state.limiter = limiter
    app.state.worker = worker
    app.state.instance_tmp = instance_tmp

    def _check_auth(request: Request) -> JSONResponse | None:
        expected = cfg.auth.api_key
        if not expected:
            return None
        auth_header = request.headers.get("authorization", "")
        if not auth_header.startswith("Bearer "):
            return _openai_error(401, "authentication_error", "missing or invalid Bearer API key")
        token = auth_header[7:].strip()
        if not hmac.compare_digest(token.encode("utf-8"), expected.encode("utf-8")):
            return _openai_error(401, "authentication_error", "invalid Bearer API key")
        return None

    @app.get("/healthz")
    async def healthz() -> dict[str, Any]:
        body: dict[str, Any] = {
            "service": SERVICE_IDENTITY,
            "status": "ok",
            "device": cfg.device_label,
            "asr_backend": cfg.asr_backend_label,
            "diarizer_backend": "mlx/native",
            "models_loaded": worker.models_loaded,
            "active_jobs": limiter.active,
            "queued_jobs": limiter.queued,
            "max_queue_size": limiter.max_queue_size,
            "runtime": cfg.runtime_snapshot(),
        }
        if cfg.aligner_backend_label:
            body["aligner_backend"] = cfg.aligner_backend_label
        return body

    @app.post("/v1/runtime/unload")
    async def runtime_unload(request: Request) -> JSONResponse:
        if auth_err := _check_auth(request):
            return auth_err
        try:
            unloaded = await worker.unload_if_idle()
        except WorkerBusyError as exc:
            return _openai_error(409, "conflict_error", str(exc))
        return JSONResponse(status_code=200, content={"status": "ok", "unloaded": unloaded})

    @app.post("/v1/audio/transcriptions")
    async def transcriptions(request: Request) -> JSONResponse:
        if auth_err := _check_auth(request):
            return auth_err
        if limiter.shutting_down:
            return _openai_error(
                503,
                "server_shutting_down",
                "server is shutting down; retry after backoff",
                headers={"Retry-After": RETRY_AFTER_SEC},
            )

        content_len = request.headers.get("content-length")
        if content_len:
            try:
                if int(content_len) > cfg.server.max_upload_bytes + (1024 * 1024):
                    return _openai_error(
                        413,
                        "invalid_request_error",
                        f"upload exceeds max_upload_bytes ({cfg.server.max_upload_bytes})",
                    )
            except ValueError:
                pass

        t0 = time.perf_counter()
        req_dir = instance_tmp / f"req-{uuid.uuid4()}"
        req_dir.mkdir(parents=True, exist_ok=True)
        acquired = False
        try:
            parsed = await stream_parse_multipart(
                request,
                req_dir,
                max_upload_bytes=cfg.server.max_upload_bytes,
                upload_timeout_sec=float(cfg.server.upload_timeout_sec),
            )
            if parsed.file_path is None:
                return _openai_error(400, "invalid_request_error", "missing required 'file' field")

            validate_audio_filename(parsed.filename, parsed.content_type)
            resp_format = validate_response_format(parsed.fields.get("response_format"))
            hotwords = parse_hotwords(parsed.fields.get("prompt"))
            language = (parsed.fields.get("language") or "").strip() or None

            # Acquire single-slot FIFO limiter before decoding/inference
            await _run_cancellable_on_disconnect(request, limiter.acquire())
            acquired = True

            wav_24k = req_dir / "input_24k.wav"
            decoded = await _run_cancellable_on_disconnect(
                request,
                decode_audio_to_24k_wav(
                    cfg.server.ffmpeg_bin,
                    parsed.file_path,
                    wav_24k,
                    timeout_sec=float(cfg.server.upload_timeout_sec),
                ),
            )
            if decoded.is_silent:
                return JSONResponse(
                    status_code=200,
                    content={"text": "", "duration": round(decoded.duration_sec, 3), "segments": []},
                )

            result = await _run_cancellable_on_disconnect(
                request,
                worker.transcribe(
                    wav_path=decoded.wav_24k_path,
                    duration_sec=decoded.duration_sec,
                    hotwords=hotwords,
                    language=language,
                ),
            )
            body = format_transcription_response(
                result.get("segments") or [],
                decoded.duration_sec,
                resp_format,
            )
            total_sec = time.perf_counter() - t0
            metrics = result.get("metrics") or {}
            logger.info(
                "completed transcription format=%s audio_sec=%.2f total_sec=%.2f rtf=%.4f "
                "asr_ms=%s align_ms=%s aligned=%s fallback=%s segments=%d",
                resp_format,
                decoded.duration_sec,
                total_sec,
                total_sec / max(decoded.duration_sec, 1e-6),
                metrics.get("asr_ms", 0),
                metrics.get("align_ms", 0),
                metrics.get("aligned_segments", 0),
                metrics.get("fallback_segments", 0),
                len(body["segments"]),
            )
            return JSONResponse(status_code=200, content=body)

        except (ClientDisconnectedError, ClientDisconnect):
            logger.info("aborted transcription: client disconnected")
            return _openai_error(499, "client_closed_request", "client disconnected")
        except UploadTimeoutError as exc:
            return _openai_error(408, "request_timeout", str(exc))
        except (UploadTooLargeError, AudioTooLongError) as exc:
            return _openai_error(413, "invalid_request_error", str(exc))
        except UnsupportedMediaError as exc:
            return _openai_error(415, "unsupported_media_type", str(exc))
        except InvalidAudioError as exc:
            return _openai_error(400, "invalid_request_error", str(exc))
        except (QueueBusyError, ShuttingDownError) as exc:
            err_type = "server_shutting_down" if isinstance(exc, ShuttingDownError) else "server_busy"
            return _openai_error(503, err_type, str(exc), headers={"Retry-After": RETRY_AFTER_SEC})
        except Exception as exc:
            logger.exception("inference failed")
            return _openai_error(500, "server_error", f"inference failure: {exc}")
        finally:
            if acquired:
                limiter.release()
            shutil.rmtree(req_dir, ignore_errors=True)

    return app
