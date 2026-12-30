"""End-to-end compatibility test running unmodified apps/server Go client against Python MLX server."""

from __future__ import annotations

import asyncio
import os
import platform
import shutil
import socket
import subprocess
import sys
import wave
from pathlib import Path

import httpx
import numpy as np
import pytest
import uvicorn

from heard_local_infer.config import load_config
from heard_local_infer.server import create_app

REPO_ROOT = Path(__file__).resolve().parent.parent.parent.parent
MOCK_WORKER = Path(__file__).resolve().parent / "mock_worker.py"
HAS_GO = shutil.which("go") is not None
HAS_FFMPEG = shutil.which("ffmpeg") is not None

GO_COMPAT_TEST = r"""package provider

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLocalInferMLXGoCompat(t *testing.T) {
	baseURL := os.Getenv("TEST_LOCAL_INFER_URL")
	apiKey := os.Getenv("TEST_LOCAL_INFER_API_KEY")
	speechWav := os.Getenv("TEST_SPEECH_WAV")
	silenceWav := os.Getenv("TEST_SILENCE_WAV")
	corruptWav := os.Getenv("TEST_CORRUPT_WAV")
	badExt := os.Getenv("TEST_BAD_EXT")
	webmPath := os.Getenv("TEST_SPEECH_WEBM")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1. /healthz probe must pass ProbeLocalInferHealthDetail with service=="heard-local-infer".
	health, err := ProbeLocalInferHealthDetail(ctx, baseURL, &http.Client{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("ProbeLocalInferHealthDetail failed: %v", err)
	}
	if health.Service != LocalInferServiceIdentity {
		t.Fatalf("health.Service = %q, want %q", health.Service, LocalInferServiceIdentity)
	}
	if !strings.HasPrefix(health.ASRBackend, "mlx/") {
		t.Fatalf("health.ASRBackend = %q, want mlx/* prefix", health.ASRBackend)
	}
	if health.Runtime == nil || health.Runtime.Backend != "mlx" {
		t.Fatalf("health.Runtime = %+v, want backend=mlx", health.Runtime)
	}

	// 2. Concurrent dual-track: left (verbose_json, no speaker) + right (diarized_json, spk_0/spk_1 + words).
	leftClient, err := NewOpenAICompatASR(OpenAICompatASRConfig{
		ProviderName: "local_infer",
		BaseURL:      baseURL + "/v1",
		APIKey:       apiKey,
		Model:        "heard-local-infer",
		Timeout:      20 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR left: %v", err)
	}
	rightClient, err := NewOpenAICompatASR(OpenAICompatASRConfig{
		ProviderName:  "local_infer",
		BaseURL:       baseURL + "/v1",
		APIKey:        apiKey,
		Model:         "heard-local-infer",
		AlwaysDiarize: true,
		Timeout:       20 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR right: %v", err)
	}

	var (
		wg               sync.WaitGroup
		leftSegs, rSegs  []ASRSegment
		leftErr, rErr    error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		leftSegs, leftErr = leftClient.Transcribe(ctx, ASRRequest{
			AudioPath: speechWav,
			Diarize:   false,
			Hotwords:  []string{"CoreAudio", "Tailscale"},
		})
	}()
	go func() {
		defer wg.Done()
		rSegs, rErr = rightClient.Transcribe(ctx, ASRRequest{
			AudioPath: speechWav,
			Diarize:   true,
			Hotwords:  []string{"CoreAudio", "Tailscale"},
		})
	}()
	wg.Wait()
	if leftErr != nil {
		t.Fatalf("left Transcribe failed: %v", leftErr)
	}
	if rErr != nil {
		t.Fatalf("right Transcribe failed: %v", rErr)
	}
	if len(leftSegs) == 0 || leftSegs[0].Speaker != "" {
		t.Fatalf("left verbose_json expected non-empty segments with empty speaker, got %+v", leftSegs)
	}
	if len(rSegs) != 2 || rSegs[0].Speaker != "spk_0" || rSegs[1].Speaker != "spk_1" {
		t.Fatalf("right diarized_json expected spk_0/spk_1, got %+v", rSegs)
	}
	if !strings.Contains(rSegs[0].Text, "CoreAudio,Tailscale") {
		t.Fatalf("hotwords not forwarded: %q", rSegs[0].Text)
	}
	if len(rSegs[0].Words) == 0 {
		t.Fatalf("expected aligned words on diarized segment, got %+v", rSegs[0])
	}

	// 3. Compressed .webm Opus upload must decode & transcribe cleanly.
	if webmPath != "" {
		wSegs, err := rightClient.Transcribe(ctx, ASRRequest{AudioPath: webmPath, Diarize: true})
		if err != nil || len(wSegs) == 0 {
			t.Fatalf("webm transcribe failed: segs=%+v err=%v", wSegs, err)
		}
	}

	// 4. Silence returns empty segments cleanly.
	silSegs, err := rightClient.Transcribe(ctx, ASRRequest{AudioPath: silenceWav, Diarize: true})
	if err != nil || len(silSegs) != 0 {
		t.Fatalf("silence expected 0 segments, got %+v err=%v", silSegs, err)
	}

	// 5. Error contracts: 401/415/400 are non-retryable APIErrors.
	badAuth, _ := NewOpenAICompatASR(OpenAICompatASRConfig{
		ProviderName: "local_infer",
		BaseURL:      baseURL + "/v1",
		APIKey:       "wrong-key",
		Model:        "heard-local-infer",
	})
	_, err = badAuth.Transcribe(ctx, ASRRequest{AudioPath: speechWav})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 401 || apiErr.IsRetryable() {
		t.Fatalf("expected non-retryable 401 APIError, got %v", err)
	}

	_, err = rightClient.Transcribe(ctx, ASRRequest{AudioPath: badExt})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 415 || apiErr.IsRetryable() {
		t.Fatalf("expected non-retryable 415 APIError, got %v", err)
	}

	_, err = rightClient.Transcribe(ctx, ASRRequest{AudioPath: corruptWav})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 || apiErr.IsRetryable() {
		t.Fatalf("expected non-retryable 400 APIError, got %v", err)
	}
}
"""


def _prepare_go_harness(tmp_path: Path, test_go: str) -> Path:
    server_src = REPO_ROOT / "apps" / "server"
    harness = tmp_path / "go-harness"
    provider_dst = harness / "internal" / "provider"
    provider_dst.mkdir(parents=True)
    shutil.copy2(server_src / "go.mod", harness / "go.mod")
    if (server_src / "go.sum").is_file():
        shutil.copy2(server_src / "go.sum", harness / "go.sum")
    for f in (server_src / "internal" / "provider").glob("*.go"):
        if not f.name.endswith("_test.go"):
            shutil.copy2(f, provider_dst / f.name)
    (provider_dst / "local_infer_mlx_compat_test.go").write_text(test_go, encoding="utf-8")
    return harness


def _write_wav(path: Path, duration_sec: float, silent: bool = False) -> None:
    n = int(duration_sec * 16000)
    samples = np.zeros(n, dtype=np.int16) if silent else (np.sin(np.linspace(0, 180 * np.pi, n)) * 5000).astype(np.int16)
    with wave.open(str(path), "wb") as wf:
        wf.setnchannels(1)
        wf.setsampwidth(2)
        wf.setframerate(16000)
        wf.writeframes(samples.tobytes())


@pytest.mark.asyncio
@pytest.mark.skipif(not (HAS_GO and HAS_FFMPEG), reason="go and ffmpeg required for Go compat test")
async def test_go_openai_asr_client_end_to_end_compatibility(tmp_path: Path):
    cfg = load_config(
        yaml_text=f'server:\n  listen_addr: "127.0.0.1:0"\n  temp_dir: "{tmp_path / "tmp"}"\nauth:\n  api_key: "go-e2e-secret"\n',
        env={},
        auto_discover=False,
    )
    app = create_app(cfg, worker_cmd=[sys.executable, str(MOCK_WORKER)])

    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    sock.bind(("127.0.0.1", 0))
    port = sock.getsockname()[1]
    sock.listen(64)

    server = uvicorn.Server(uvicorn.Config(app, host="127.0.0.1", port=port, log_level="error", access_log=False))
    srv_task = asyncio.create_task(server.serve(sockets=[sock]))
    base_url = f"http://127.0.0.1:{port}"

    async with httpx.AsyncClient(base_url=base_url) as client:
        for _ in range(50):
            try:
                if (await client.get("/healthz")).status_code == 200:
                    break
            except Exception:
                await asyncio.sleep(0.05)

    try:
        speech_wav = tmp_path / "speech.wav"
        silence_wav = tmp_path / "silence.wav"
        corrupt_wav = tmp_path / "corrupt.wav"
        bad_ext = tmp_path / "notes.txt"
        speech_webm = tmp_path / "speech.webm"

        _write_wav(speech_wav, 2.0, silent=False)
        _write_wav(silence_wav, 1.0, silent=True)
        corrupt_wav.write_bytes(b"NOT_A_WAV_FILE_12345")
        bad_ext.write_text("hello", encoding="utf-8")

        webm_res = await asyncio.to_thread(
            subprocess.run,
            ["ffmpeg", "-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-i", str(speech_wav), "-c:a", "libopus", str(speech_webm)],
            check=False,
            capture_output=True,
        )
        webm_arg = str(speech_webm) if webm_res.returncode == 0 else ""

        harness = _prepare_go_harness(tmp_path, GO_COMPAT_TEST)
        env = {
            **os.environ,
            "TEST_LOCAL_INFER_URL": base_url,
            "TEST_LOCAL_INFER_API_KEY": "go-e2e-secret",
            "TEST_SPEECH_WAV": str(speech_wav),
            "TEST_SILENCE_WAV": str(silence_wav),
            "TEST_CORRUPT_WAV": str(corrupt_wav),
            "TEST_BAD_EXT": str(bad_ext),
            "TEST_SPEECH_WEBM": webm_arg,
        }
        proc = await asyncio.to_thread(
            subprocess.run,
            ["go", "test", "-v", "-count=1", "-run", "TestLocalInferMLXGoCompat", "./internal/provider/..."],
            cwd=harness,
            env=env,
            capture_output=True,
            text=True,
        )
        assert proc.returncode == 0, f"Go compat test failed:\nSTDOUT:\n{proc.stdout}\nSTDERR:\n{proc.stderr}"
    finally:
        server.should_exit = True
        await srv_task
        sock.close()


@pytest.mark.asyncio
@pytest.mark.skipif(
    os.environ.get("LIVE_MLX_TEST") != "1"
    or platform.system() != "Darwin"
    or platform.machine() != "arm64"
    or not HAS_FFMPEG,
    reason="Set LIVE_MLX_TEST=1 on Apple Silicon macOS with cached MLX models to run live E2E test",
)
async def test_live_mlx_vibevoice_and_forced_aligner_e2e(tmp_path: Path):
    aiff = tmp_path / "live.aiff"
    wav = tmp_path / "live.wav"
    await asyncio.to_thread(
        subprocess.run,
        ["say", "-v", "Tingting", "-o", str(aiff), "今天我们来测试苹果芯片上的本地语音转写和词级时间戳对齐。"],
        check=True,
    )
    await asyncio.to_thread(
        subprocess.run,
        ["ffmpeg", "-y", "-loglevel", "error", "-i", str(aiff), "-ar", "24000", "-ac", "1", "-c:a", "pcm_s16le", str(wav)],
        check=True,
    )

    cfg = load_config(
        yaml_text=f'server:\n  listen_addr: "127.0.0.1:0"\n  temp_dir: "{tmp_path / "tmp"}"\n  idle_unload_sec: 10\n',
        env={},
        auto_discover=False,
    )
    app = create_app(cfg)

    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    sock.bind(("127.0.0.1", 0))
    port = sock.getsockname()[1]
    sock.listen(64)

    server = uvicorn.Server(uvicorn.Config(app, host="127.0.0.1", port=port, log_level="error", access_log=False))
    srv_task = asyncio.create_task(server.serve(sockets=[sock]))
    base_url = f"http://127.0.0.1:{port}"

    try:
        async with httpx.AsyncClient(base_url=base_url, timeout=120.0) as client:
            for _ in range(50):
                try:
                    if (await client.get("/healthz")).status_code == 200:
                        break
                except Exception:
                    await asyncio.sleep(0.05)

            r = await client.post(
                "/v1/audio/transcriptions",
                files={"file": ("live.wav", wav.read_bytes(), "audio/wav")},
                data={"response_format": "diarized_json", "language": "zh", "prompt": "MLX, 词级时间戳"},
            )
            assert r.status_code == 200, r.text
            body = r.json()
            assert body["text"].strip()
            assert len(body["segments"]) >= 1
            seg0 = body["segments"][0]
            assert seg0["speaker"] == "spk_0"
            assert len(seg0.get("words") or []) >= 5
            hz = (await client.get("/healthz")).json()
            assert hz["models_loaded"] is True
    finally:
        server.should_exit = True
        await srv_task
        sock.close()
