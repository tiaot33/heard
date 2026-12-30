from __future__ import annotations

import asyncio
import os
import shutil
import socket
import sys
import time
import wave
from contextlib import asynccontextmanager
from pathlib import Path

import httpx
import numpy as np
import pytest
import uvicorn

from heard_local_infer.config import load_config
from heard_local_infer.server import create_app

MOCK_WORKER = Path(__file__).resolve().parent / "mock_worker.py"
HAS_FFMPEG = shutil.which("ffmpeg") is not None


def make_wav_bytes(duration_sec: float = 1.0, silent: bool = False, sample_rate: int = 16000) -> bytes:
    n = int(duration_sec * sample_rate)
    if silent:
        samples = np.zeros(n, dtype=np.int16)
    else:
        samples = (np.sin(np.linspace(0, 200 * np.pi, n)) * 6000).astype(np.int16)
    import io

    buf = io.BytesIO()
    with wave.open(buf, "wb") as wf:
        wf.setnchannels(1)
        wf.setsampwidth(2)
        wf.setframerate(sample_rate)
        wf.writeframes(samples.tobytes())
    return buf.getvalue()


@asynccontextmanager
async def run_test_server(
    tmp_path: Path,
    *,
    api_key: str = "test-secret",
    max_queue_size: int = 1,
    max_upload_bytes: int = 10 * 1024 * 1024,
    upload_timeout_sec: int = 30,
    idle_unload_sec: int = 180,
    worker_delay_sec: float = 0.0,
    pid_file: Path | None = None,
):
    yaml_text = f"""
server:
  listen_addr: "127.0.0.1:0"
  temp_dir: "{tmp_path / 'tmp'}"
  max_queue_size: {max_queue_size}
  max_upload_bytes: {max_upload_bytes}
  upload_timeout_sec: {upload_timeout_sec}
  idle_unload_sec: {idle_unload_sec}
auth:
  api_key: "{api_key}"
"""
    cfg = load_config(yaml_text=yaml_text, env={}, auto_discover=False)
    env_script = f"""
import os, runpy
os.environ['MOCK_WORKER_DELAY_SEC'] = {str(worker_delay_sec)!r}
os.environ['MOCK_WORKER_PID_FILE'] = {str(pid_file or '')!r}
runpy.run_path({str(MOCK_WORKER)!r}, run_name='__main__')
"""
    app = create_app(cfg, worker_cmd=[sys.executable, "-c", env_script])

    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    sock.bind(("127.0.0.1", 0))
    port = sock.getsockname()[1]
    sock.listen(64)

    config = uvicorn.Config(app, host="127.0.0.1", port=port, log_level="error", access_log=False)
    server = uvicorn.Server(config)
    task = asyncio.create_task(server.serve(sockets=[sock]))

    base_url = f"http://127.0.0.1:{port}"
    async with httpx.AsyncClient(base_url=base_url, timeout=15.0) as client:
        for _ in range(50):
            try:
                r = await client.get("/healthz")
                if r.status_code == 200:
                    break
            except Exception:
                await asyncio.sleep(0.05)
        try:
            yield client, base_url, app
        finally:
            server.should_exit = True
            await task
            sock.close()


@pytest.mark.asyncio
async def test_healthz_contract_no_secrets_and_removed_endpoints_404(tmp_path: Path):
    async with run_test_server(tmp_path, api_key="super-secret-xyz") as (client, _, _):
        r = await client.get("/healthz")
        assert r.status_code == 200
        raw = r.text
        data = r.json()
        assert data["service"] == "heard-local-infer"
        assert data["status"] == "ok"
        assert data["asr_backend"].startswith("mlx/vibevoice/")
        assert data["diarizer_backend"] == "mlx/native"
        assert data["aligner_backend"].startswith("mlx/")
        assert data["models_loaded"] is False
        assert data["runtime"]["backend"] == "mlx"
        for forbidden in ("super-secret-xyz", str(tmp_path), "vad_backend", "voiceprint"):
            assert forbidden not in raw

        # Legacy ONNX endpoints must stay gone (404)
        assert (await client.post("/v1/audio/vad")).status_code == 404
        assert (await client.post("/v1/audio/speaker-embeddings")).status_code == 404


@pytest.mark.asyncio
@pytest.mark.skipif(not HAS_FFMPEG, reason="ffmpeg required for audio decode tests")
async def test_auth_media_bounds_silence_and_zero_retention(tmp_path: Path):
    async with run_test_server(
        tmp_path, api_key="secret-token", max_upload_bytes=200_000
    ) as (client, _, app):
        wav = make_wav_bytes(1.0, silent=False)
        headers = {"Authorization": "Bearer secret-token"}

        # 401 without or with wrong token
        r_no_auth = await client.post("/v1/audio/transcriptions", files={"file": ("a.wav", wav, "audio/wav")})
        assert r_no_auth.status_code == 401

        # 415 unsupported extension
        r_415 = await client.post(
            "/v1/audio/transcriptions",
            headers=headers,
            files={"file": ("notes.txt", b"hello", "text/plain")},
        )
        assert r_415.status_code == 415

        # 400 corrupt audio
        r_400 = await client.post(
            "/v1/audio/transcriptions",
            headers=headers,
            files={"file": ("bad.wav", b"NOT_A_WAV_FILE_12345", "audio/wav")},
        )
        assert r_400.status_code == 400

        # 413 exceeds max_upload_bytes
        r_413 = await client.post(
            "/v1/audio/transcriptions",
            headers=headers,
            files={"file": ("huge.wav", b"\x00" * 250_000, "audio/wav")},
        )
        assert r_413.status_code == 413

        # Silence short-circuits without spawning MLX worker (models_loaded stays False)
        silent_wav = make_wav_bytes(1.0, silent=True)
        r_sil = await client.post(
            "/v1/audio/transcriptions",
            headers=headers,
            files={"file": ("sil.wav", silent_wav, "audio/wav")},
            data={"response_format": "diarized_json"},
        )
        assert r_sil.status_code == 200
        assert r_sil.json()["segments"] == []
        assert (await client.get("/healthz")).json()["models_loaded"] is False

        # Real transcription populates speakers, words, hotwords, and marks models_loaded=True
        r_ok = await client.post(
            "/v1/audio/transcriptions",
            headers=headers,
            files={"file": ("speech.wav", wav, "audio/wav")},
            data={"response_format": "diarized_json", "prompt": "CoreAudio, Tailscale"},
        )
        assert r_ok.status_code == 200
        body = r_ok.json()
        assert len(body["segments"]) == 2
        assert body["segments"][0]["speaker"] == "spk_0"
        assert body["segments"][1]["speaker"] == "spk_1"
        assert "CoreAudio,Tailscale" in body["segments"][0]["text"]
        assert len(body["segments"][0]["words"]) == 2
        assert (await client.get("/healthz")).json()["models_loaded"] is True

        # Manual unload frees worker cleanly
        r_unload = await client.post("/v1/runtime/unload", headers=headers)
        assert r_unload.status_code == 200
        assert r_unload.json()["unloaded"] is True
        assert (await client.get("/healthz")).json()["models_loaded"] is False

        # Zero temp request directories left behind
        leftovers = list(app.state.instance_tmp.glob("req-*"))
        assert leftovers == []


@pytest.mark.asyncio
@pytest.mark.skipif(not HAS_FFMPEG, reason="ffmpeg required")
async def test_fifo_queue_503_unload_409_and_idle_reclaim(tmp_path: Path):
    pid_file = tmp_path / "worker.pid"
    async with run_test_server(
        tmp_path,
        api_key="",
        max_queue_size=1,
        idle_unload_sec=1,
        worker_delay_sec=0.6,
        pid_file=pid_file,
    ) as (client, _, _):
        wav = make_wav_bytes(1.0)

        async def send_req():
            return await client.post(
                "/v1/audio/transcriptions",
                files={"file": ("s.wav", wav, "audio/wav")},
                data={"response_format": "diarized_json"},
            )

        t1 = asyncio.create_task(send_req())
        await asyncio.sleep(0.12)
        # Active job running -> manual unload returns 409 Conflict
        assert (await client.post("/v1/runtime/unload")).status_code == 409

        t2 = asyncio.create_task(send_req())
        await asyncio.sleep(0.12)
        # 1 active + 1 queued (max_queue_size=1) -> 3rd gets 503 + Retry-After: 5
        r3 = await send_req()
        assert r3.status_code == 503
        assert r3.headers.get("retry-after") == "5"

        r1, r2 = await asyncio.gather(t1, t2)
        assert r1.status_code == 200
        assert r2.status_code == 200
        assert (await client.get("/healthz")).json()["models_loaded"] is True

        # Wait past idle_unload_sec=1 -> worker killed & models_loaded=False
        for _ in range(30):
            if not (await client.get("/healthz")).json()["models_loaded"]:
                break
            await asyncio.sleep(0.1)
        assert (await client.get("/healthz")).json()["models_loaded"] is False


@pytest.mark.asyncio
@pytest.mark.skipif(not HAS_FFMPEG, reason="ffmpeg required")
async def test_client_disconnect_kills_worker_and_releases_slot(tmp_path: Path):
    pid_file = tmp_path / "worker.pid"
    async with run_test_server(
        tmp_path,
        api_key="",
        max_queue_size=1,
        worker_delay_sec=5.0,
        pid_file=pid_file,
    ) as (client, base_url, _):
        wav = make_wav_bytes(1.0)
        # Fire request with short client timeout to force disconnect mid-inference
        async with httpx.AsyncClient(base_url=base_url, timeout=0.4) as short_client:
            with pytest.raises(httpx.ReadTimeout):
                await short_client.post(
                    "/v1/audio/transcriptions",
                    files={"file": ("slow.wav", wav, "audio/wav")},
                )

        # Wait briefly for disconnect monitor to SIGKILL worker and release active slot
        for _ in range(30):
            hz = (await client.get("/healthz")).json()
            if hz["active_jobs"] == 0 and not hz["models_loaded"]:
                break
            await asyncio.sleep(0.1)
        hz = (await client.get("/healthz")).json()
        assert hz["active_jobs"] == 0
        assert hz["queued_jobs"] == 0
        assert hz["models_loaded"] is False
        if pid_file.exists():
            pid = int(pid_file.read_text().strip())
            # Killed worker process must no longer be alive
            deadline = time.monotonic() + 2.0
            alive = True
            while time.monotonic() < deadline:
                try:
                    os.kill(pid, 0)
                    await asyncio.sleep(0.05)
                except ProcessLookupError:
                    alive = False
                    break
            assert not alive


@pytest.mark.asyncio
async def test_upload_timeout_returns_408(tmp_path: Path):
    async with run_test_server(tmp_path, api_key="", upload_timeout_sec=1) as (_, base_url, _):
        boundary = "----heardboundary"
        prefix = (
            f"--{boundary}\r\n"
            'Content-Disposition: form-data; name="file"; filename="slow.wav"\r\n'
            "Content-Type: audio/wav\r\n\r\n"
        ).encode()

        async def stalled_body():
            yield prefix
            await asyncio.sleep(2.5)
            yield b"late"

        async with httpx.AsyncClient(base_url=base_url, timeout=10.0) as client:
            r = await client.post(
                "/v1/audio/transcriptions",
                headers={"Content-Type": f"multipart/form-data; boundary={boundary}"},
                content=stalled_body(),
            )
            assert r.status_code == 408
