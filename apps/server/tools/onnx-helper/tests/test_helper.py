"""Unit and regression tests for heard-onnx-helper (pure NumPy + stdlib, zero model downloads)."""

from __future__ import annotations

import base64
import concurrent.futures
import errno
import http.client
import io
import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import tracemalloc
import urllib.error
import urllib.request
import wave
from pathlib import Path
from types import SimpleNamespace

import numpy as np
import pytest

from calibrate import SampleItem, compute_eer, evaluate_embeddings, recommend_thresholds
from heard_onnx_helper.audio import (
    TARGET_SAMPLE_RATE,
    AudioInvalidError,
    AudioTooLongError,
    compute_fbank_80,
    decode_audio_bytes_16k_mono,
    iter_audio_16k_mono_chunks,
    load_audio_16k_mono,
)
from heard_onnx_helper.cli import _write_segments_json_stream, main as cli_main, resolve_threads
from heard_onnx_helper.embed import (
    DEFAULT_SPEAKER_MODEL_FAMILY,
    DEFAULT_SPEAKER_MODEL_ID,
    OnnxSpeakerEmbedder,
    aggregate_subwindow_embeddings,
    build_vad_runner,
    encode_vector_f32_b64,
    l2_normalize,
    process_slice_waveform,
    split_subwindows,
)
from heard_onnx_helper.server import (
    SERVICE_NAME,
    SPEAKER_EMBEDDINGS_PATH,
    create_sidecar_server,
    stream_parse_multipart_form_data,
)
from heard_onnx_helper.vad import (
    DEFAULT_VAD_MIN_SILENCE_MS,
    DEFAULT_VAD_MIN_SPEECH_MS,
    DEFAULT_VAD_PAD_MS,
    SILERO_FRAME_MS,
    EnergyVAD,
    SileroOnnxVAD,
    SpeechSegment,
    segments_from_frame_probs,
)


def _wav_bytes(samples: np.ndarray, sr: int = TARGET_SAMPLE_RATE) -> bytes:
    pcm = np.clip(samples * 32767.0, -32768, 32767).astype("<i2")
    buf = io.BytesIO()
    with wave.open(buf, "wb") as wf:
        wf.setnchannels(1)
        wf.setsampwidth(2)
        wf.setframerate(sr)
        wf.writeframes(pcm.tobytes())
    return buf.getvalue()


def _write_wav(path: Path, samples: np.ndarray, sr: int = TARGET_SAMPLE_RATE) -> None:
    path.write_bytes(_wav_bytes(samples, sr=sr))


def _build_multipart(
    meta: dict,
    files: dict[str, tuple[str, bytes]],
    boundary: str = "heard-test-boundary-0123456789",
) -> tuple[str, bytes]:
    lines: list[bytes] = []
    b_bound = boundary.encode("ascii")

    lines.append(b"--" + b_bound + b"\r\n")
    lines.append(b'Content-Disposition: form-data; name="meta"\r\n')
    lines.append(b"Content-Type: application/json\r\n\r\n")
    lines.append(json.dumps(meta).encode("utf-8") + b"\r\n")

    for field, (filename, payload) in files.items():
        lines.append(b"--" + b_bound + b"\r\n")
        lines.append(
            f'Content-Disposition: form-data; name="{field}"; filename="{filename}"\r\n'.encode("utf-8")
        )
        lines.append(b"Content-Type: application/octet-stream\r\n\r\n")
        lines.append(payload + b"\r\n")

    lines.append(b"--" + b_bound + b"--\r\n")
    return f"multipart/form-data; boundary={boundary}", b"".join(lines)


class _FakeEmbedder:
    def __init__(self, model_id: str = "wespeaker-cnceleb-resnet34-lm", dim: int = 4) -> None:
        self.model_id = model_id
        self.dim = dim

    def embed_window(self, speech_16k: np.ndarray) -> np.ndarray:
        energy = float(np.mean(np.abs(speech_16k)))
        return l2_normalize(np.array([1.0, energy, 0.0, 0.0], dtype=np.float32))


class _FixedVAD:
    def __init__(self, segs: list[SpeechSegment]) -> None:
        self._segs = segs

    def detect(self, waveform: np.ndarray, threshold: float = 0.5) -> list[SpeechSegment]:
        return self._segs

    def detect_stream(self, chunk_iter, threshold: float = 0.5) -> list[SpeechSegment]:
        for _ in chunk_iter:
            pass
        return self._segs


def test_thread_env_enforced_before_numpy_import() -> None:
    helper_root = str(Path(__file__).resolve().parents[1])
    code = (
        "import os, sys; "
        "import heard_onnx_helper.cli as cli; "
        "assert 'numpy' not in sys.modules, 'numpy imported eagerly by cli'; "
        "assert 'heard_onnx_helper.audio' not in sys.modules, 'audio imported eagerly by cli'; "
        "assert 'heard_onnx_helper.embed' not in sys.modules, 'embed imported eagerly by cli'; "
        "assert 'heard_onnx_helper.server' not in sys.modules, 'server imported eagerly by cli'; "
        "cli._enforce_thread_env(1); "
        "expected = ['OMP_NUM_THREADS','OPENBLAS_NUM_THREADS','MKL_NUM_THREADS',"
        "'NUMEXPR_NUM_THREADS','VECLIB_MAXIMUM_THREADS','ORT_INTRA_OP_NUM_THREADS','ORT_INTER_OP_NUM_THREADS']; "
        "vals = {k: os.environ.get(k) for k in expected}; "
        "assert all(v == '1' for v in vals.values()), f'bad env: {vals}'; "
        "assert 'numpy' not in sys.modules; "
        "print('OK')"
    )
    env = {k: v for k, v in os.environ.items() if not k.endswith("_THREADS")}
    env["PYTHONPATH"] = helper_root
    proc = subprocess.run([sys.executable, "-c", code], env=env, capture_output=True, text=True, check=False)
    assert proc.returncode == 0, f"stderr={proc.stderr} stdout={proc.stdout}"
    assert proc.stdout.strip() == "OK"


def test_l2_normalize_and_b64_roundtrip() -> None:
    vec = np.array([3.0, 4.0, 0.0, 0.0], dtype=np.float32)
    b64 = encode_vector_f32_b64(vec)
    decoded = np.frombuffer(base64.b64decode(b64), dtype="<f4")
    assert decoded.shape == (4,)
    assert np.allclose(decoded, [0.6, 0.8, 0.0, 0.0], atol=1e-5)

    with pytest.raises(ValueError):
        l2_normalize(np.zeros((4,), dtype=np.float32))
    with pytest.raises(ValueError):
        l2_normalize(np.array([np.nan, 1.0], dtype=np.float32))


def test_insufficient_speech_rejected() -> None:
    wav = np.full((TARGET_SAMPLE_RATE * 2,), 0.2, dtype=np.float32)
    res = process_slice_waveform(
        "spk_short",
        wav,
        vad_runner=_FixedVAD([SpeechSegment(0, 800)]),
        embedder=_FakeEmbedder(),
    )
    assert res["status"] == "insufficient_speech"
    assert res["speech_ms"] == 800
    assert "vector_f32_b64" not in res


def test_subwindow_outlier_filtering_drops_crosstalk() -> None:
    w1 = np.array([0.99, 0.14, 0.0, 0.0], dtype=np.float32)
    w2 = np.array([0.98, -0.19, 0.0, 0.0], dtype=np.float32)
    w3 = np.array([1.00, 0.02, 0.0, 0.0], dtype=np.float32)
    outlier = np.array([0.0, 1.0, 0.0, 0.0], dtype=np.float32)

    avg, dropped, consistency, status = aggregate_subwindow_embeddings([w1, w2, outlier, w3])
    assert status == "ok"
    assert dropped == 1
    assert consistency > 0.90
    assert avg is not None and float(avg[0]) > 0.98


def test_subwindow_low_consistency_rejected() -> None:
    avg, dropped, consistency, status = aggregate_subwindow_embeddings(
        [
            np.array([1, 0, 0, 0], dtype=np.float32),
            np.array([0, 1, 0, 0], dtype=np.float32),
            np.array([0, 0, 1, 0], dtype=np.float32),
            np.array([0, 0, 0, 1], dtype=np.float32),
        ]
    )
    assert status == "low_consistency"
    assert avg is None
    assert consistency < 0.35


def test_split_subwindows_and_fbank() -> None:
    wav_24s = np.sin(np.linspace(0, 1000, TARGET_SAMPLE_RATE * 24, dtype=np.float32)) * 0.2
    wins = split_subwindows(wav_24s)
    assert 3 <= len(wins) <= 5
    feats = compute_fbank_80(wins[0][: TARGET_SAMPLE_RATE * 2])
    assert feats.ndim == 2 and feats.shape[1] == 80 and feats.shape[0] > 100
    assert DEFAULT_SPEAKER_MODEL_FAMILY == "WeSpeaker"


def test_missing_vad_model_fails_fast_nonzero(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    wav_path = tmp_path / "speech.wav"
    _write_wav(wav_path, np.ones((TARGET_SAMPLE_RATE,), dtype=np.float32) * 0.2)
    empty_model = tmp_path / "empty.onnx"
    empty_model.write_bytes(b"")

    with pytest.raises(FileNotFoundError):
        build_vad_runner("")
    with pytest.raises(FileNotFoundError):
        build_vad_runner(str(tmp_path / "missing_silero.onnx"))
    with pytest.raises(FileNotFoundError):
        build_vad_runner(str(empty_model))

    rc_missing_flag = cli_main(["--input", str(wav_path), "--threshold", "0.5", "--threads", "1"])
    assert rc_missing_flag != 0
    assert "silero VAD model" in capsys.readouterr().err

    rc_missing_file = cli_main(
        ["vad", "--input", str(wav_path), "--model", str(tmp_path / "does_not_exist.onnx"), "--threads", "1"]
    )
    assert rc_missing_file != 0
    assert "not found" in capsys.readouterr().err


def test_streaming_vad_parity_with_batch_and_bounded_memory(tmp_path: Path) -> None:
    class _StatefulFakeSileroV5:
        """Simulates Silero v5 RNN state + 64-sample context dependency so any chunk drift breaks parity."""

        def get_inputs(self) -> list[SimpleNamespace]:
            return [
                SimpleNamespace(name="input", shape=[1, 576]),
                SimpleNamespace(name="state", shape=[2, 1, 128]),
                SimpleNamespace(name="sr", shape=[]),
            ]

        def run(self, _outputs: object, feed: dict[str, np.ndarray]) -> list[np.ndarray]:
            x_in = feed["input"]
            assert x_in.shape == (1, 576)
            state = feed["state"]
            energy = float(np.sqrt(np.mean(x_in * x_in)))
            prev = float(state[0, 0, 0])
            prob = min(1.0, 0.7 * (energy * 5.0) + 0.3 * prev)
            next_state = state.copy()
            next_state[0, 0, 0] = prob
            return [np.array([[prob]], dtype=np.float32), next_state]

    class _StatefulFakeSileroV4:
        def get_inputs(self) -> list[SimpleNamespace]:
            return [
                SimpleNamespace(name="input", shape=[1, 512]),
                SimpleNamespace(name="sr", shape=[]),
                SimpleNamespace(name="h", shape=[2, 1, 64]),
                SimpleNamespace(name="c", shape=[2, 1, 64]),
            ]

        def run(self, _outputs: object, feed: dict[str, np.ndarray]) -> list[np.ndarray]:
            x = feed["input"]
            assert x.shape == (1, 512)
            h = feed["h"]
            c = feed["c"]
            energy = float(np.sqrt(np.mean(x * x)))
            prob = min(1.0, energy * 6.0)
            return [np.array([[prob]], dtype=np.float32), h, c]

    class _StatefulFakeSileroV4X:
        """Simulates sherpa-onnx / local-infer Silero v4 signature: ('x', 'h', 'c') without 'sr'."""

        def get_inputs(self) -> list[SimpleNamespace]:
            return [
                SimpleNamespace(name="x", shape=[1, 512]),
                SimpleNamespace(name="h", shape=[2, 1, 64]),
                SimpleNamespace(name="c", shape=[2, 1, 64]),
            ]

        def run(self, _outputs: object, feed: dict[str, np.ndarray]) -> list[np.ndarray]:
            assert set(feed.keys()) == {"x", "h", "c"}
            x = feed["x"]
            assert x.shape == (1, 512)
            energy = float(np.sqrt(np.mean(x * x)))
            prob = min(1.0, energy * 6.0)
            return [np.array([[prob]], dtype=np.float32), feed["h"], feed["c"]]

    # Build audio with 2 speech bursts separated by silence and non-512-aligned length (103,777 samples).
    sr = TARGET_SAMPLE_RATE
    parts = [
        np.zeros((sr // 2,), dtype=np.float32),
        np.full((sr * 2,), 0.25, dtype=np.float32),
        np.zeros((sr,), dtype=np.float32),
        np.full((int(sr * 1.5),), 0.25, dtype=np.float32),
        np.zeros((sr + 337,), dtype=np.float32),
    ]
    full_wav = np.concatenate(parts)

    def _irregular_chunks(wav: np.ndarray):
        sizes = [137, 511, 513, 1024, 73, 4096, 512, 2000]
        pos = 0
        idx = 0
        while pos < wav.size:
            n = sizes[idx % len(sizes)]
            idx += 1
            yield wav[pos : pos + n]
            pos += n

    for sess_cls in (_StatefulFakeSileroV5, _StatefulFakeSileroV4, _StatefulFakeSileroV4X):
        vad = SileroOnnxVAD.__new__(SileroOnnxVAD)
        vad._sess = sess_cls()
        vad._init_io_specs()

        batch_segs = vad.detect(full_wav, threshold=0.5)
        stream_segs = vad.detect_stream(_irregular_chunks(full_wav), threshold=0.5)
        assert len(batch_segs) == 2
        assert stream_segs == batch_segs

    # Verify streaming WAV and Ogg chunk iterators match load_audio_16k_mono.
    wav_path = tmp_path / "pattern.wav"
    _write_wav(wav_path, full_wav)
    streamed_chunks = list(iter_audio_16k_mono_chunks(wav_path, chunk_samples=2048))
    assert len(streamed_chunks) > 10
    assert all(c.size <= 2048 for c in streamed_chunks)
    assert np.allclose(np.concatenate(streamed_chunks), load_audio_16k_mono(wav_path), atol=1e-6)

    if shutil.which("ffmpeg"):
        ogg_path = tmp_path / "pattern.ogg"
        subprocess.run(
            ["ffmpeg", "-hide_banner", "-loglevel", "error", "-y", "-i", str(wav_path), "-c:a", "libopus", "-b:a", "24k", str(ogg_path)],
            check=True,
        )
        ogg_chunks = list(iter_audio_16k_mono_chunks(ogg_path, chunk_samples=4096))
        assert len(ogg_chunks) > 5
        assert all(c.size <= 4096 for c in ogg_chunks)
        assert np.allclose(np.concatenate(ogg_chunks), load_audio_16k_mono(ogg_path), atol=1e-6)

    # Verify bounded memory when streaming 10 minutes of synthetic audio (9.6M samples = 38.4 MB if buffered).
    vad_v5 = SileroOnnxVAD.__new__(SileroOnnxVAD)
    vad_v5._sess = _StatefulFakeSileroV5()
    vad_v5._init_io_specs()

    def _ten_minute_stream():
        silent_block = np.zeros((16000,), dtype=np.float32)  # 1s block (64 KB)
        speech_block = np.full((16000,), 0.25, dtype=np.float32)
        for sec in range(600):
            yield speech_block if (sec % 60 == 10) else silent_block

    tracemalloc.start()
    try:
        segs_10m = vad_v5.detect_stream(_ten_minute_stream(), threshold=0.5)
        _, peak_bytes = tracemalloc.get_traced_memory()
    finally:
        tracemalloc.stop()

    assert len(segs_10m) == 10
    assert peak_bytes < 4 * 1024 * 1024, f"streaming VAD peak memory too high: {peak_bytes} bytes"


def test_cli_vad_and_embed_json_contracts(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    wav_path = tmp_path / "speech.wav"
    t = np.linspace(0.0, 3.0, TARGET_SAMPLE_RATE * 3, dtype=np.float32)
    tone = 0.25 * np.sin(2.0 * np.pi * 440.0 * t)
    _write_wav(wav_path, tone)

    monkeypatch.setattr("heard_onnx_helper.embed.build_vad_runner", lambda *a, **kw: EnergyVAD())
    rc = cli_main(["--input", str(wav_path), "--model", "mock_silero.onnx", "--threshold", "0.5", "--threads", "1"])
    assert rc == 0
    vad_out = json.loads(capsys.readouterr().out)
    assert "segments" in vad_out and len(vad_out["segments"]) >= 1
    assert vad_out["segments"][0]["end_ms"] > vad_out["segments"][0]["start_ms"]

    manifest_path = tmp_path / "manifest.json"
    manifest_path.write_text(
        json.dumps({"slices": [{"speaker_label": "spk_0", "audio_path": str(wav_path), "source_type": "offline_bean"}]}),
        encoding="utf-8",
    )
    monkeypatch.setattr(
        "heard_onnx_helper.embed.OnnxSpeakerEmbedder",
        lambda *a, **kw: _FakeEmbedder("wespeaker-cnceleb-resnet34-lm", 4),
    )
    rc = cli_main(
        [
            "embed",
            "--manifest",
            str(manifest_path),
            "--model",
            "cnceleb_resnet34_LM.onnx",
            "--vad-model",
            "mock_silero.onnx",
            "--threads",
            "1",
        ]
    )
    assert rc == 0
    embed_out = json.loads(capsys.readouterr().out)
    assert embed_out["model_id"] == "wespeaker-cnceleb-resnet34-lm"
    assert embed_out["dim"] == 4
    assert len(embed_out["results"]) == 1
    assert embed_out["results"][0]["status"] == "ok"
    assert embed_out["results"][0]["speech_ms"] >= 1500


def test_http_sidecar_bytes_protocol_healthz_auth_and_limits() -> None:
    with pytest.raises(ValueError, match="non-loopback"):
        create_sidecar_server("0.0.0.0", 0, _FakeEmbedder(), EnergyVAD())

    t = np.linspace(0.0, 2.5, int(TARGET_SAMPLE_RATE * 2.5), dtype=np.float32)
    sample_wav = _wav_bytes(0.2 * np.sin(2.0 * np.pi * 330.0 * t))

    srv = create_sidecar_server(
        "127.0.0.1",
        0,
        _FakeEmbedder("wespeaker-cnceleb-resnet34-lm", 4),
        EnergyVAD(),
        api_key="secret-token",
        max_total_samples=TARGET_SAMPLE_RATE * 4,
    )
    port = srv.server_address[1]
    thread = threading.Thread(target=srv.serve_forever, daemon=True)
    thread.start()
    try:
        # 1. GET /healthz returns service identity, model_id, and dim.
        with urllib.request.urlopen(f"http://127.0.0.1:{port}/healthz") as resp:
            assert resp.status == 200
            health = json.loads(resp.read().decode("utf-8"))
            assert health["status"] == "ok"
            assert health["service"] == SERVICE_NAME
            assert health["model_id"] == "wespeaker-cnceleb-resnet34-lm"
            assert health["dim"] == 4

        # 2. Legacy /embed is completely removed (404).
        legacy_req = urllib.request.Request(
            f"http://127.0.0.1:{port}/embed",
            data=b'{"slices":[]}',
            headers={"Content-Type": "application/json", "Authorization": "Bearer secret-token"},
            method="POST",
        )
        with pytest.raises(urllib.error.HTTPError) as exc_info:
            urllib.request.urlopen(legacy_req)
        assert exc_info.value.code == 404

        # 3. Valid multipart bytes request with Bearer token -> 200 OK.
        ct, body = _build_multipart(
            {"slices": [{"speaker_label": "spk_0", "field": "file_0", "source_type": "desktop_macos"}]},
            {"file_0": ("spk_0.wav", sample_wav)},
        )
        req = urllib.request.Request(
            f"http://127.0.0.1:{port}{SPEAKER_EMBEDDINGS_PATH}",
            data=body,
            headers={"Content-Type": ct, "Authorization": "Bearer secret-token"},
            method="POST",
        )
        with urllib.request.urlopen(req) as resp:
            assert resp.status == 200
            data = json.loads(resp.read().decode("utf-8"))
            assert data["model_id"] == "wespeaker-cnceleb-resnet34-lm"
            assert data["dim"] == 4
            assert len(data["results"]) == 1
            assert data["results"][0]["status"] == "ok"
            assert data["results"][0]["speech_ms"] >= 1500

        # 4. Missing/wrong auth -> 401.
        req_unauth = urllib.request.Request(
            f"http://127.0.0.1:{port}{SPEAKER_EMBEDDINGS_PATH}",
            data=body,
            headers={"Content-Type": ct},
            method="POST",
        )
        with pytest.raises(urllib.error.HTTPError) as exc_info:
            urllib.request.urlopen(req_unauth)
        assert exc_info.value.code == 401

        # 5. Wrong Content-Type -> 415.
        req_json = urllib.request.Request(
            f"http://127.0.0.1:{port}{SPEAKER_EMBEDDINGS_PATH}",
            data=b'{"slices":[]}',
            headers={"Content-Type": "application/json", "Authorization": "Bearer secret-token"},
            method="POST",
        )
        with pytest.raises(urllib.error.HTTPError) as exc_info:
            urllib.request.urlopen(req_json)
        assert exc_info.value.code == 415

        # 6. > 64 slices -> 400.
        ct_many, body_many = _build_multipart(
            {"slices": [{"speaker_label": f"s_{i}", "field": "file_0"} for i in range(65)]},
            {"file_0": ("s.wav", sample_wav)},
        )
        req_many = urllib.request.Request(
            f"http://127.0.0.1:{port}{SPEAKER_EMBEDDINGS_PATH}",
            data=body_many,
            headers={"Content-Type": ct_many, "Authorization": "Bearer secret-token"},
            method="POST",
        )
        with pytest.raises(urllib.error.HTTPError) as exc_info:
            urllib.request.urlopen(req_many)
        assert exc_info.value.code == 400

        # 7. Missing referenced binary part -> 400.
        ct_missing, body_missing = _build_multipart(
            {"slices": [{"speaker_label": "spk_0", "field": "file_missing"}]},
            {"file_0": ("s.wav", sample_wav)},
        )
        req_missing = urllib.request.Request(
            f"http://127.0.0.1:{port}{SPEAKER_EMBEDDINGS_PATH}",
            data=body_missing,
            headers={"Content-Type": ct_missing, "Authorization": "Bearer secret-token"},
            method="POST",
        )
        with pytest.raises(urllib.error.HTTPError) as exc_info:
            urllib.request.urlopen(req_missing)
        assert exc_info.value.code == 400

        # 8. Exceeding max_total_samples (2 x 2.5s = 5s > 4s limit) -> 422.
        ct_dur, body_dur = _build_multipart(
            {
                "slices": [
                    {"speaker_label": "s_0", "field": "file_0"},
                    {"speaker_label": "s_1", "field": "file_1"},
                ]
            },
            {"file_0": ("s0.wav", sample_wav), "file_1": ("s1.wav", sample_wav)},
        )
        req_dur = urllib.request.Request(
            f"http://127.0.0.1:{port}{SPEAKER_EMBEDDINGS_PATH}",
            data=body_dur,
            headers={"Content-Type": ct_dur, "Authorization": "Bearer secret-token"},
            method="POST",
        )
        with pytest.raises(urllib.error.HTTPError) as exc_info:
            urllib.request.urlopen(req_dur)
        assert exc_info.value.code == 422
    finally:
        srv.shutdown()
        srv.server_close()
        thread.join(timeout=2)


def test_http_sidecar_four_concurrent_multipart_requests_serialized() -> None:
    t = np.linspace(0.0, 2.0, TARGET_SAMPLE_RATE * 2, dtype=np.float32)
    sample_wav = _wav_bytes(0.2 * np.sin(2.0 * np.pi * 440.0 * t))

    class _ConcurrencyCheckingEmbedder:
        model_id = "wespeaker-concurrent-test"
        dim = 4

        def __init__(self) -> None:
            self._guard = threading.Lock()
            self.active = 0
            self.max_active = 0
            self.calls = 0

        def embed_window(self, speech_16k: np.ndarray) -> np.ndarray:
            with self._guard:
                self.active += 1
                self.calls += 1
                if self.active > self.max_active:
                    self.max_active = self.active
            try:
                time.sleep(0.03)
                return l2_normalize(np.array([0.8, 0.6, 0.0, 0.0], dtype=np.float32))
            finally:
                with self._guard:
                    self.active -= 1

    emb = _ConcurrencyCheckingEmbedder()
    srv = create_sidecar_server("127.0.0.1", 0, emb, EnergyVAD())
    port = srv.server_address[1]
    thread = threading.Thread(target=srv.serve_forever, daemon=True)
    thread.start()

    def _send_one(idx: int) -> tuple[int, dict]:
        ct, body = _build_multipart(
            {"slices": [{"speaker_label": f"spk_{idx}", "field": "file_0", "source_type": "desktop_macos"}]},
            {"file_0": (f"spk_{idx}.wav", sample_wav)},
        )
        if idx == 3:
            # Exercise HTTP/1.1 Transfer-Encoding: chunked (what Go io.Pipe multipart sends).
            conn = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
            try:
                conn.putrequest("POST", SPEAKER_EMBEDDINGS_PATH)
                conn.putheader("Content-Type", ct)
                conn.putheader("Transfer-Encoding", "chunked")
                conn.endheaders()
                step = 4096
                for off in range(0, len(body), step):
                    chunk = body[off : off + step]
                    conn.send(f"{len(chunk):x}\r\n".encode("ascii") + chunk + b"\r\n")
                conn.send(b"0\r\n\r\n")
                resp = conn.getresponse()
                raw = resp.read()
                return resp.status, json.loads(raw.decode("utf-8"))
            finally:
                conn.close()

        req = urllib.request.Request(
            f"http://127.0.0.1:{port}{SPEAKER_EMBEDDINGS_PATH}",
            data=body,
            headers={"Content-Type": ct},
            method="POST",
        )
        with urllib.request.urlopen(req, timeout=10) as resp:
            return resp.status, json.loads(resp.read().decode("utf-8"))

    try:
        with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
            futs = [pool.submit(_send_one, i) for i in range(4)]
            outcomes = [f.result() for f in futs]

        for idx, (status, data) in enumerate(outcomes):
            assert status == 200
            assert data["model_id"] == "wespeaker-concurrent-test"
            assert data["results"][0]["speaker_label"] == f"spk_{idx}"
            assert data["results"][0]["status"] == "ok"

        assert emb.calls == 4
        assert emb.max_active == 1, f"ONNX embedder ran concurrently: max_active={emb.max_active}"
    finally:
        srv.shutdown()
        srv.server_close()
        thread.join(timeout=2)


def test_onnx_embedder_2d_raw_waveform_and_3d_fbank_auto_detection() -> None:
    wav = np.sin(np.linspace(0.0, 50.0, TARGET_SAMPLE_RATE * 2, dtype=np.float32)) * 0.2

    # Case 1: 2D raw waveform [1, N] (e.g. ReDimNet2).
    captured_2d: dict[str, np.ndarray] = {}

    class _FakeRaw2DSession:
        def get_inputs(self) -> list[SimpleNamespace]:
            return [SimpleNamespace(name="wav", shape=[1, "num_samples"], type="tensor(float)")]

        def get_outputs(self) -> list[SimpleNamespace]:
            return [SimpleNamespace(name="embs", shape=[1, 192])]

        def run(self, _outputs: object, feed: dict[str, np.ndarray]) -> list[np.ndarray]:
            captured_2d.update(feed)
            return [np.ones((1, 192), dtype=np.float32)]

    emb_2d = OnnxSpeakerEmbedder.__new__(OnnxSpeakerEmbedder)
    emb_2d.model_id = "redimnet2-test"
    emb_2d._sess = _FakeRaw2DSession()
    emb_2d._init_io_specs()
    assert emb_2d.frontend_mode == "raw_waveform"
    vec_2d = emb_2d.embed_window(wav)
    assert vec_2d.shape == (192,)
    assert captured_2d["wav"].shape == (1, wav.size)
    assert np.allclose(captured_2d["wav"][0], wav)

    # Case 2: 3D Kaldi Fbank [B, T, 80] (WeSpeaker cnceleb_resnet34_LM.onnx).
    captured_btf: dict[str, np.ndarray] = {}

    class _FakeWeSpeakerBTFSession:
        def get_inputs(self) -> list[SimpleNamespace]:
            return [SimpleNamespace(name="feats", shape=["B", "T", 80], type="tensor(float)")]

        def get_outputs(self) -> list[SimpleNamespace]:
            return [SimpleNamespace(name="embs", shape=["B", 256])]

        def run(self, _outputs: object, feed: dict[str, np.ndarray]) -> list[np.ndarray]:
            captured_btf.update(feed)
            return [np.ones((1, 256), dtype=np.float32)]

    emb_btf = OnnxSpeakerEmbedder.__new__(OnnxSpeakerEmbedder)
    emb_btf.model_id = "wespeaker-cnceleb-resnet34-lm"
    emb_btf._sess = _FakeWeSpeakerBTFSession()
    emb_btf._init_io_specs()
    assert emb_btf.frontend_mode == "fbank_btf"
    assert emb_btf.num_mel_bins == 80
    vec_btf = emb_btf.embed_window(wav)
    assert vec_btf.shape == (256,)
    assert captured_btf["feats"].ndim == 3 and captured_btf["feats"].shape[0] == 1 and captured_btf["feats"].shape[2] == 80

    # Case 3: 3D Kaldi Fbank [B, 80, T] + length input (TitaNet style).
    captured_bft: dict[str, np.ndarray] = {}

    class _FakeMultiInputBFTSession:
        def get_inputs(self) -> list[SimpleNamespace]:
            return [
                SimpleNamespace(name="audio_signal", shape=["batch", 80, "time"], type="tensor(float)"),
                SimpleNamespace(name="length", shape=["batch"], type="tensor(int64)"),
            ]

        def get_outputs(self) -> list[SimpleNamespace]:
            return [SimpleNamespace(name="embs", shape=["batch", 4])]

        def run(self, _outputs: object, feed: dict[str, np.ndarray]) -> list[np.ndarray]:
            captured_bft.update(feed)
            return [np.array([[1.0, 0.0, 0.0, 0.0]], dtype=np.float32)]

    emb_bft = OnnxSpeakerEmbedder.__new__(OnnxSpeakerEmbedder)
    emb_bft.model_id = "titanet-test"
    emb_bft._sess = _FakeMultiInputBFTSession()
    emb_bft._init_io_specs()
    assert emb_bft.frontend_mode == "fbank_bft"
    vec_bft = emb_bft.embed_window(wav)
    assert vec_bft.shape == (4,)
    assert captured_bft["audio_signal"].shape[1] == 80
    assert int(captured_bft["length"][0]) == captured_bft["audio_signal"].shape[2]

    # Case 4: Unsupported rank fails fast.
    class _FakeBadRankSession:
        def get_inputs(self) -> list[SimpleNamespace]:
            return [SimpleNamespace(name="x", shape=[1, 1, 80, 100], type="tensor(float)")]

        def get_outputs(self) -> list[SimpleNamespace]:
            return [SimpleNamespace(name="embs", shape=[1, 4])]

    emb_bad = OnnxSpeakerEmbedder.__new__(OnnxSpeakerEmbedder)
    emb_bad.model_id = "bad"
    emb_bad._sess = _FakeBadRankSession()
    with pytest.raises(ValueError, match="unsupported ONNX speaker input rank"):
        emb_bad._init_io_specs()


def test_vad_sr_rank_and_decode_bytes() -> None:
    captured_vad_sr_shapes: list[tuple[int, ...]] = []

    class _FakeRank1SRSession:
        def get_inputs(self) -> list[SimpleNamespace]:
            return [
                SimpleNamespace(name="input", shape=[1, 576]),
                SimpleNamespace(name="state", shape=[2, 1, 128]),
                SimpleNamespace(name="sr", shape=[1]),
            ]

        def run(self, _outputs: object, feed: dict[str, np.ndarray]) -> list[np.ndarray]:
            captured_vad_sr_shapes.append(tuple(feed["sr"].shape))
            return [np.array([[0.9]], dtype=np.float32), feed["state"]]

    vad = SileroOnnxVAD.__new__(SileroOnnxVAD)
    vad._sess = _FakeRank1SRSession()
    vad._init_io_specs()
    segs = vad.detect(np.ones((TARGET_SAMPLE_RATE,), dtype=np.float32) * 0.2)
    assert len(segs) >= 1
    assert captured_vad_sr_shapes and all(sh == (1,) for sh in captured_vad_sr_shapes)

    raw_wav = _wav_bytes(np.full((TARGET_SAMPLE_RATE,), 0.25, dtype=np.float32))
    decoded = decode_audio_bytes_16k_mono(raw_wav, filename="clip.wav")
    assert decoded.shape == (TARGET_SAMPLE_RATE,)
    assert np.allclose(decoded, 0.25, atol=1e-3)


def test_calibrate_eer_and_threshold_recommendations() -> None:
    samples = [
        SampleItem("me_pc_1", "me", "desktop_macos", ""),
        SampleItem("me_pc_2", "me", "desktop_macos", ""),
        SampleItem("me_bean_1", "me", "offline_bean", ""),
        SampleItem("alice_1", "alice", "offline_bean", ""),
    ]
    vecs = {
        "me_pc_1": l2_normalize(np.array([1.0, 0.0, 0.0, 0.0], dtype=np.float32)),
        "me_pc_2": l2_normalize(np.array([0.97, 0.24, 0.0, 0.0], dtype=np.float32)),
        "me_bean_1": l2_normalize(np.array([0.85, 0.52, 0.0, 0.0], dtype=np.float32)),
        "alice_1": l2_normalize(np.array([0.0, 0.0, 1.0, 0.0], dtype=np.float32)),
    }
    report = evaluate_embeddings(samples, vecs)
    assert report["same_device"]["count"] == 1
    assert report["cross_device"]["count"] == 2
    assert report["imposter"]["count"] == 3
    assert report["eer_all"] == 0.0
    rec = report["recommended"]
    assert 0.30 <= rec["T_low"] < rec["T_high"] <= 0.95
    assert rec["margin"] >= 0.05

    eer, th = compute_eer([0.8, 0.9], [0.1, 0.2])
    assert eer == 0.0 and th > 0.2
    rec2 = recommend_thresholds([0.88, 0.91], [0.70, 0.74], [0.15, 0.25, 0.30])
    assert rec2 is not None and rec2["T_low"] < rec2["T_high"]


def test_calibrate_insufficient_data_reports_null() -> None:
    empty_report = evaluate_embeddings([], {})
    assert empty_report["status"] == "insufficient_data"
    assert empty_report["cross_device_status"] == "insufficient_data"
    assert empty_report["eer_all"] is None
    assert empty_report["eer_cross_device"] is None
    assert empty_report["eer_threshold"] is None
    assert empty_report["recommended"] is None

    same_only_samples = [
        SampleItem("m1", "me", "desktop_macos", ""),
        SampleItem("m2", "me", "desktop_macos", ""),
        SampleItem("a1", "alice", "desktop_macos", ""),
    ]
    same_only_vecs = {
        "m1": l2_normalize(np.array([1.0, 0.0, 0.0, 0.0], dtype=np.float32)),
        "m2": l2_normalize(np.array([0.99, 0.14, 0.0, 0.0], dtype=np.float32)),
        "a1": l2_normalize(np.array([0.0, 0.0, 1.0, 0.0], dtype=np.float32)),
    }
    partial_report = evaluate_embeddings(same_only_samples, same_only_vecs)
    assert partial_report["status"] == "ok"
    assert partial_report["eer_all"] == 0.0
    assert partial_report["recommended"] is not None
    assert partial_report["cross_device_status"] == "insufficient_data"
    assert partial_report["eer_cross_device"] is None


def test_zero_lgpl_dependencies_clean() -> None:
    root = Path(__file__).resolve().parents[1]
    pyproject_text = (root / "pyproject.toml").read_text(encoding="utf-8")
    audio_text = (root / "heard_onnx_helper" / "audio.py").read_text(encoding="utf-8")
    dockerfile_text = (root.parents[1] / "Dockerfile").read_text(encoding="utf-8")
    assert not (root.parents[1] / "Dockerfile.onnx").exists()
    assert "soundfile" not in pyproject_text.lower()
    assert "soundfile" not in audio_text.lower()
    assert "libsndfile" not in dockerfile_text.lower()
    assert "/models/silero_vad.onnx" in dockerfile_text
    assert "/models/cnceleb_resnet34_LM.onnx" in dockerfile_text
    assert "sha256sum -c" in dockerfile_text


def test_oversized_compressed_audio_aborts_early_without_full_pcm(tmp_path: Path) -> None:
    if not shutil.which("ffmpeg"):
        pytest.skip("ffmpeg not installed")

    ogg_path = tmp_path / "long_compressed.ogg"
    # 60s of mono 24kbps Ogg Opus (~180 KB on disk, would be ~3.84 MiB float32 PCM if fully decoded).
    subprocess.run(
        [
            "ffmpeg",
            "-hide_banner",
            "-loglevel",
            "error",
            "-y",
            "-f",
            "lavfi",
            "-i",
            "sine=frequency=440:duration=60",
            "-ac",
            "1",
            "-c:a",
            "libopus",
            "-b:a",
            "24k",
            str(ogg_path),
        ],
        check=True,
    )

    max_samples = TARGET_SAMPLE_RATE * 2  # 2s cap (~128 KiB float32 PCM)
    tracemalloc.start()
    try:
        with pytest.raises(AudioTooLongError):
            load_audio_16k_mono(ogg_path, max_samples=max_samples, chunk_samples=4096)
        _, peak_bytes = tracemalloc.get_traced_memory()
    finally:
        tracemalloc.stop()

    assert peak_bytes < 1 * 1024 * 1024, f"oversized decode allocated too much RAM: {peak_bytes} bytes"

    # Verify HTTP sidecar rejects oversized compressed slice with HTTP 422.
    ogg_bytes = ogg_path.read_bytes()
    srv = create_sidecar_server(
        "127.0.0.1",
        0,
        _FakeEmbedder(),
        EnergyVAD(),
        max_slice_samples=max_samples,
    )
    port = srv.server_address[1]
    thread = threading.Thread(target=srv.serve_forever, daemon=True)
    thread.start()
    try:
        ct, body = _build_multipart(
            {"slices": [{"speaker_label": "spk_0", "field": "file_0"}]},
            {"file_0": ("long.ogg", ogg_bytes)},
        )
        req = urllib.request.Request(
            f"http://127.0.0.1:{port}{SPEAKER_EMBEDDINGS_PATH}",
            data=body,
            headers={"Content-Type": ct},
            method="POST",
        )
        with pytest.raises(urllib.error.HTTPError) as exc_info:
            urllib.request.urlopen(req, timeout=10)
        assert exc_info.value.code == 422
    finally:
        srv.shutdown()
        srv.server_close()
        thread.join(timeout=2)


def test_http_sidecar_concurrency_gate_before_body_parse_and_streaming_ram(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    # 1. Streaming multipart parser spools a 4 MiB part with O(chunk) Python heap usage.
    big_payload = b"A" * (4 * 1024 * 1024)
    ct_big, raw_big = _build_multipart(
        {"slices": [{"speaker_label": "spk_0", "field": "file_0"}]},
        {"file_0": ("big.ogg", big_payload)},
    )
    raw_stream = io.BytesIO(raw_big)
    del big_payload, raw_big

    tracemalloc.start()
    try:
        meta_bytes, file_parts = stream_parse_multipart_form_data(ct_big, raw_stream, tmp_path)
        _, peak_bytes = tracemalloc.get_traced_memory()
    finally:
        tracemalloc.stop()

    assert meta_bytes is not None
    assert file_parts["file_0"][2] == 4 * 1024 * 1024
    assert file_parts["file_0"][0].stat().st_size == 4 * 1024 * 1024
    assert peak_bytes < 1 * 1024 * 1024, f"streaming multipart peak RAM too high: {peak_bytes} bytes"

    # 2. Concurrency gate is acquired BEFORE parsing a second concurrent request body.
    import heard_onnx_helper.server as server_mod

    entered_embed = threading.Event()
    release_embed = threading.Event()
    parse_calls = 0
    parse_lock = threading.Lock()
    orig_stream_parse = server_mod.stream_parse_multipart_form_data

    def _counting_parse(*args, **kwargs):
        nonlocal parse_calls
        with parse_lock:
            parse_calls += 1
        return orig_stream_parse(*args, **kwargs)

    monkeypatch.setattr(server_mod, "stream_parse_multipart_form_data", _counting_parse)

    class _BlockingEmbedder:
        model_id = "gate-test"
        dim = 4

        def embed_window(self, speech_16k: np.ndarray) -> np.ndarray:
            if not entered_embed.is_set():
                entered_embed.set()
                release_embed.wait(timeout=5.0)
            return l2_normalize(np.array([1.0, 0.0, 0.0, 0.0], dtype=np.float32))

    t = np.linspace(0.0, 2.0, TARGET_SAMPLE_RATE * 2, dtype=np.float32)
    sample_wav = _wav_bytes(0.2 * np.sin(2.0 * np.pi * 440.0 * t))
    ct, body = _build_multipart(
        {"slices": [{"speaker_label": "spk_0", "field": "file_0"}]},
        {"file_0": ("s0.wav", sample_wav)},
    )

    srv = create_sidecar_server("127.0.0.1", 0, _BlockingEmbedder(), EnergyVAD())
    port = srv.server_address[1]
    thread = threading.Thread(target=srv.serve_forever, daemon=True)
    thread.start()

    def _post() -> int:
        req = urllib.request.Request(
            f"http://127.0.0.1:{port}{SPEAKER_EMBEDDINGS_PATH}",
            data=body,
            headers={"Content-Type": ct},
            method="POST",
        )
        with urllib.request.urlopen(req, timeout=10) as resp:
            return resp.status

    try:
        with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
            f1 = pool.submit(_post)
            assert entered_embed.wait(timeout=5.0)
            f2 = pool.submit(_post)
            time.sleep(0.15)
            # While request 1 holds the concurrency gate, request 2 must NOT have entered body parsing.
            with parse_lock:
                assert parse_calls == 1, f"second request parsed body before acquiring gate: parse_calls={parse_calls}"
            release_embed.set()
            assert f1.result(timeout=5.0) == 200
            assert f2.result(timeout=5.0) == 200
            with parse_lock:
                assert parse_calls == 2
    finally:
        release_embed.set()
        srv.shutdown()
        srv.server_close()
        thread.join(timeout=2)


def test_temp_file_unlinked_on_write_error_and_http_422_vs_500(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    created_paths: list[Path] = []
    real_ntf = tempfile.NamedTemporaryFile

    class _FailingWriteFile:
        def __init__(self, inner) -> None:
            self._inner = inner
            self.name = inner.name

        def write(self, _data: bytes) -> int:
            raise OSError(errno.ENOSPC, "No space left on device")

        def __enter__(self):
            return self

        def __exit__(self, exc_type, exc, tb) -> None:
            self._inner.close()

    def _mock_ntf(*args, **kwargs):
        kwargs["dir"] = str(tmp_path)
        inner = real_ntf(*args, **kwargs)
        created_paths.append(Path(inner.name))
        return _FailingWriteFile(inner)

    monkeypatch.setattr("heard_onnx_helper.audio.tempfile.NamedTemporaryFile", _mock_ntf)
    with pytest.raises(OSError) as os_exc:
        decode_audio_bytes_16k_mono(b"OggS-fake-payload", filename="slice.ogg")
    assert os_exc.value.errno == errno.ENOSPC
    assert len(created_paths) == 1
    assert not created_paths[0].exists(), "partial temp file leaked after ENOSPC write error"
    monkeypatch.undo()

    # HTTP 422 for corrupt audio vs HTTP 500 for missing ffmpeg runtime error.
    if shutil.which("ffmpeg"):
        srv_ok = create_sidecar_server("127.0.0.1", 0, _FakeEmbedder(), EnergyVAD())
        port_ok = srv_ok.server_address[1]
        t_ok = threading.Thread(target=srv_ok.serve_forever, daemon=True)
        t_ok.start()
        try:
            ct_bad, body_bad = _build_multipart(
                {"slices": [{"speaker_label": "spk_0", "field": "file_0"}]},
                {"file_0": ("corrupt.ogg", b"not-valid-audio-data")},
            )
            req_bad = urllib.request.Request(
                f"http://127.0.0.1:{port_ok}{SPEAKER_EMBEDDINGS_PATH}",
                data=body_bad,
                headers={"Content-Type": ct_bad},
                method="POST",
            )
            with pytest.raises(urllib.error.HTTPError) as exc_info:
                urllib.request.urlopen(req_bad, timeout=10)
            assert exc_info.value.code == 422
        finally:
            srv_ok.shutdown()
            srv_ok.server_close()
            t_ok.join(timeout=2)

    srv_env = create_sidecar_server(
        "127.0.0.1",
        0,
        _FakeEmbedder(),
        EnergyVAD(),
        ffmpeg_bin="/nonexistent/heard-missing-ffmpeg-binary",
    )
    port_env = srv_env.server_address[1]
    t_env = threading.Thread(target=srv_env.serve_forever, daemon=True)
    t_env.start()
    try:
        ct_ogg, body_ogg = _build_multipart(
            {"slices": [{"speaker_label": "spk_0", "field": "file_0"}]},
            {"file_0": ("clip.ogg", b"OggS-needs-ffmpeg")},
        )
        req_env = urllib.request.Request(
            f"http://127.0.0.1:{port_env}{SPEAKER_EMBEDDINGS_PATH}",
            data=body_ogg,
            headers={"Content-Type": ct_ogg},
            method="POST",
        )
        with pytest.raises(urllib.error.HTTPError) as exc_info:
            urllib.request.urlopen(req_env, timeout=10)
        assert exc_info.value.code == 500
    finally:
        srv_env.shutdown()
        srv_env.server_close()
        t_env.join(timeout=2)


def test_http_sidecar_rejects_duplicate_parts_and_non_string_fields() -> None:
    t = np.linspace(0.0, 2.0, TARGET_SAMPLE_RATE * 2, dtype=np.float32)
    sample_wav = _wav_bytes(0.2 * np.sin(2.0 * np.pi * 440.0 * t))

    srv = create_sidecar_server("127.0.0.1", 0, _FakeEmbedder(), EnergyVAD())
    port = srv.server_address[1]
    thread = threading.Thread(target=srv.serve_forever, daemon=True)
    thread.start()
    try:
        def _post_raw(content_type: str, raw_body: bytes) -> int:
            req = urllib.request.Request(
                f"http://127.0.0.1:{port}{SPEAKER_EMBEDDINGS_PATH}",
                data=raw_body,
                headers={"Content-Type": content_type},
                method="POST",
            )
            with pytest.raises(urllib.error.HTTPError) as exc_info:
                urllib.request.urlopen(req, timeout=10)
            return exc_info.value.code

        # 1. Duplicate multipart part name ("file_0" twice) -> 400.
        boundary = "dup-part-boundary"
        b_bound = boundary.encode("ascii")
        meta_json = json.dumps({"slices": [{"speaker_label": "spk_0", "field": "file_0"}]}).encode("utf-8")
        dup_file_body = b"".join(
            [
                b"--" + b_bound + b"\r\n",
                b'Content-Disposition: form-data; name="meta"\r\n\r\n',
                meta_json + b"\r\n",
                b"--" + b_bound + b"\r\n",
                b'Content-Disposition: form-data; name="file_0"; filename="a.wav"\r\n\r\n',
                sample_wav + b"\r\n",
                b"--" + b_bound + b"\r\n",
                b'Content-Disposition: form-data; name="file_0"; filename="b.wav"\r\n\r\n',
                sample_wav + b"\r\n",
                b"--" + b_bound + b"--\r\n",
            ]
        )
        assert _post_raw(f"multipart/form-data; boundary={boundary}", dup_file_body) == 400

        # 2. Duplicate "meta" part -> 400.
        dup_meta_body = b"".join(
            [
                b"--" + b_bound + b"\r\n",
                b'Content-Disposition: form-data; name="meta"\r\n\r\n',
                meta_json + b"\r\n",
                b"--" + b_bound + b"\r\n",
                b'Content-Disposition: form-data; name="meta"\r\n\r\n',
                meta_json + b"\r\n",
                b"--" + b_bound + b"\r\n",
                b'Content-Disposition: form-data; name="file_0"; filename="a.wav"\r\n\r\n',
                sample_wav + b"\r\n",
                b"--" + b_bound + b"--\r\n",
            ]
        )
        assert _post_raw(f"multipart/form-data; boundary={boundary}", dup_meta_body) == 400

        # 3. Non-string / null / missing required JSON fields -> 400.
        bad_metas = [
            {"slices": [{"speaker_label": None, "field": "file_0"}]},
            {"slices": [{"speaker_label": 123, "field": "file_0"}]},
            {"slices": [{"field": "file_0"}]},
            {"slices": [{"speaker_label": "spk_0", "field": None}]},
            {"slices": [{"speaker_label": "spk_0", "field": ["file_0"]}]},
            {"slices": [{"speaker_label": "spk_0", "field": "file_0", "source_type": 42}]},
        ]
        for bad_meta in bad_metas:
            ct_bad, body_bad = _build_multipart(bad_meta, {"file_0": ("s0.wav", sample_wav)})
            assert _post_raw(ct_bad, body_bad) == 400, f"expected 400 for {bad_meta}"
    finally:
        srv.shutdown()
        srv.server_close()
        thread.join(timeout=2)


def test_streaming_vad_incremental_emission_before_stream_exhausted() -> None:
    sr = TARGET_SAMPLE_RATE
    blocks = [
        np.full((sr,), 0.25, dtype=np.float32),      # 0..1s speech #1
        np.zeros((sr,), dtype=np.float32),           # 1..2s silence
        np.full((sr,), 0.25, dtype=np.float32),      # 2..3s speech #2
        np.zeros((sr,), dtype=np.float32),           # 3..4s silence
        np.full((sr,), 0.25, dtype=np.float32),      # 4..5s speech #3
        np.zeros((sr,), dtype=np.float32),           # 5..6s silence
    ]
    pulled = 0

    def _tracked_blocks():
        nonlocal pulled
        for blk in blocks:
            pulled += 1
            yield blk

    vad = EnergyVAD()
    gen = vad.iter_detect_stream(_tracked_blocks(), threshold=0.5)
    first_seg = next(gen)
    # Segment #1 must be yielded as soon as segment #2 starts/closes, BEFORE the whole stream is consumed.
    assert pulled < len(blocks), f"expected incremental emission before EOF, pulled={pulled}/{len(blocks)}"
    rest = list(gen)
    all_segs = [first_seg, *rest]
    assert len(all_segs) == 3

    buf = io.StringIO()
    _write_segments_json_stream(all_segs, buf)
    parsed = json.loads(buf.getvalue())
    assert parsed == {"segments": [s.to_dict() for s in all_segs]}

    empty_buf = io.StringIO()
    _write_segments_json_stream([], empty_buf)
    assert json.loads(empty_buf.getvalue()) == {"segments": []}


def test_calibrate_enforces_thread_env_before_numpy_import(tmp_path: Path) -> None:
    helper_root = str(Path(__file__).resolve().parents[1])
    dataset_path = tmp_path / "dataset.json"
    dataset_path.write_text("[]", encoding="utf-8")
    code = f"""
import os, sys
import calibrate
assert 'numpy' not in sys.modules, 'numpy imported eagerly by calibrate'
observed = {{}}
def fake_bench(name, path, samples, vad, threads):
    observed['numpy_loaded'] = 'numpy' in sys.modules
    observed['env'] = {{k: os.environ.get(k) for k in (
        'OMP_NUM_THREADS', 'OPENBLAS_NUM_THREADS', 'MKL_NUM_THREADS',
        'NUMEXPR_NUM_THREADS', 'VECLIB_MAXIMUM_THREADS',
        'ORT_INTRA_OP_NUM_THREADS', 'ORT_INTER_OP_NUM_THREADS')}}
    return {{'model': name}}
calibrate.benchmark_model = fake_bench
rc = calibrate.main(['--dataset', {str(dataset_path)!r}, '--model', 'W=/m.onnx', '--vad-model', '/v.onnx', '--threads', '2'])
assert rc == 0
assert observed['numpy_loaded'] is False, 'numpy loaded before benchmark_model'
for k, v in observed['env'].items():
    want = '1' if k == 'ORT_INTER_OP_NUM_THREADS' else '2'
    assert v == want, f'{{k}}={{v!r}}, want {{want!r}}'
print('CALIBRATE_OK')
"""
    env = dict(os.environ)
    for key in (
        "OMP_NUM_THREADS",
        "OPENBLAS_NUM_THREADS",
        "MKL_NUM_THREADS",
        "NUMEXPR_NUM_THREADS",
        "VECLIB_MAXIMUM_THREADS",
        "ORT_INTRA_OP_NUM_THREADS",
        "ORT_INTER_OP_NUM_THREADS",
    ):
        env[key] = "16"
    env["PYTHONPATH"] = helper_root
    proc = subprocess.run([sys.executable, "-c", code], env=env, capture_output=True, text=True, check=False)
    assert proc.returncode == 0, f"stderr={proc.stderr} stdout={proc.stdout}"
    assert "CALIBRATE_OK" in proc.stdout


def test_http_sidecar_stalled_client_times_out_and_releases_gate() -> None:
    t = np.linspace(0.0, 2.0, TARGET_SAMPLE_RATE * 2, dtype=np.float32)
    sample_wav = _wav_bytes(0.2 * np.sin(2.0 * np.pi * 440.0 * t))

    srv = create_sidecar_server(
        "127.0.0.1",
        0,
        _FakeEmbedder("gate-timeout-model", 4),
        EnergyVAD(),
        request_timeout=0.25,
    )
    port = srv.server_address[1]
    thread = threading.Thread(target=srv.serve_forever, daemon=True)
    thread.start()

    stalled_sock = socket.create_connection(("127.0.0.1", port), timeout=5.0)
    try:
        # Send valid POST headers with a large Content-Length and stall midway through the body.
        stalled_req = (
            f"POST {SPEAKER_EMBEDDINGS_PATH} HTTP/1.1\r\n"
            f"Host: 127.0.0.1:{port}\r\n"
            "Content-Type: multipart/form-data; boundary=stall-boundary\r\n"
            "Content-Length: 10000\r\n"
            "\r\n"
            "--stall-boundary\r\n"
        ).encode("ascii")
        stalled_sock.sendall(stalled_req)
        time.sleep(0.05)

        # A healthy second client must succeed promptly once the stalled client times out and releases the gate.
        ct, body = _build_multipart(
            {"slices": [{"speaker_label": "spk_0", "field": "file_0"}]},
            {"file_0": ("s0.wav", sample_wav)},
        )
        t0 = time.monotonic()
        req = urllib.request.Request(
            f"http://127.0.0.1:{port}{SPEAKER_EMBEDDINGS_PATH}",
            data=body,
            headers={"Content-Type": ct},
            method="POST",
        )
        with urllib.request.urlopen(req, timeout=5.0) as resp:
            assert resp.status == 200
            data = json.loads(resp.read().decode("utf-8"))
            assert data["model_id"] == "gate-timeout-model"
            assert data["results"][0]["status"] == "ok"
        elapsed = time.monotonic() - t0
        assert elapsed < 3.0, f"healthy request blocked too long behind stalled client: {elapsed:.2f}s"

        stalled_sock.settimeout(2.0)
        stalled_resp = stalled_sock.recv(4096)
        assert b"408" in stalled_resp, f"expected 408 Request Timeout for stalled client, got {stalled_resp!r}"
    finally:
        stalled_sock.close()
        srv.shutdown()
        srv.server_close()
        thread.join(timeout=2)


def test_http_sidecar_inference_value_error_returns_500_not_400() -> None:
    t = np.linspace(0.0, 2.0, TARGET_SAMPLE_RATE * 2, dtype=np.float32)
    sample_wav = _wav_bytes(0.2 * np.sin(2.0 * np.pi * 440.0 * t))

    class _ZeroNormEmbedder:
        model_id = "bad-embedder"
        dim = 4

        def embed_window(self, speech_16k: np.ndarray) -> np.ndarray:
            # Triggers ValueError("embedding vector has zero norm") inside aggregate_subwindow_embeddings -> l2_normalize.
            return np.zeros((4,), dtype=np.float32)

    srv = create_sidecar_server("127.0.0.1", 0, _ZeroNormEmbedder(), EnergyVAD())
    port = srv.server_address[1]
    thread = threading.Thread(target=srv.serve_forever, daemon=True)
    thread.start()
    try:
        ct, body = _build_multipart(
            {"slices": [{"speaker_label": "spk_0", "field": "file_0"}]},
            {"file_0": ("s0.wav", sample_wav)},
        )
        req = urllib.request.Request(
            f"http://127.0.0.1:{port}{SPEAKER_EMBEDDINGS_PATH}",
            data=body,
            headers={"Content-Type": ct},
            method="POST",
        )
        with pytest.raises(urllib.error.HTTPError) as exc_info:
            urllib.request.urlopen(req, timeout=10)
        assert exc_info.value.code == 500
    finally:
        srv.shutdown()
        srv.server_close()
        thread.join(timeout=2)


def test_truncated_wav_422_and_signal_killed_ffmpeg_500(tmp_path: Path) -> None:
    # 1. Truncated WAV triggering EOFError in wave.open -> AudioInvalidError -> HTTP 422.
    trunc_wav = tmp_path / "truncated.wav"
    trunc_bytes = b"RIFF\x24\x00"
    trunc_wav.write_bytes(trunc_bytes)

    with pytest.raises(AudioInvalidError):
        load_audio_16k_mono(trunc_wav)

    trunc_fmt = tmp_path / "truncated_fmt.wav"
    trunc_fmt.write_bytes(b"RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00")
    with pytest.raises(AudioInvalidError):
        load_audio_16k_mono(trunc_fmt)

    srv_wav = create_sidecar_server("127.0.0.1", 0, _FakeEmbedder(), EnergyVAD())
    port_wav = srv_wav.server_address[1]
    t_wav = threading.Thread(target=srv_wav.serve_forever, daemon=True)
    t_wav.start()
    try:
        ct_t, body_t = _build_multipart(
            {"slices": [{"speaker_label": "spk_0", "field": "file_0"}]},
            {"file_0": ("truncated.wav", trunc_bytes)},
        )
        req_t = urllib.request.Request(
            f"http://127.0.0.1:{port_wav}{SPEAKER_EMBEDDINGS_PATH}",
            data=body_t,
            headers={"Content-Type": ct_t},
            method="POST",
        )
        with pytest.raises(urllib.error.HTTPError) as exc_info:
            urllib.request.urlopen(req_t, timeout=10)
        assert exc_info.value.code == 422
    finally:
        srv_wav.shutdown()
        srv_wav.server_close()
        t_wav.join(timeout=2)

    # 2. Signal-terminated ffmpeg (returncode < 0) -> RuntimeError -> HTTP 500 (not 422).
    if os.name != "nt":
        sigkill_ffmpeg = tmp_path / "sigkill-ffmpeg.sh"
        sigkill_ffmpeg.write_text("#!/bin/sh\nkill -9 $$\n", encoding="utf-8")
        sigkill_ffmpeg.chmod(0o755)

        fake_ogg = tmp_path / "clip.ogg"
        fake_ogg.write_bytes(b"OggS-fake")
        with pytest.raises(RuntimeError, match="terminated by signal") as rt_exc:
            load_audio_16k_mono(fake_ogg, ffmpeg_bin=str(sigkill_ffmpeg))
        assert not isinstance(rt_exc.value, AudioInvalidError)

        srv_sig = create_sidecar_server(
            "127.0.0.1",
            0,
            _FakeEmbedder(),
            EnergyVAD(),
            ffmpeg_bin=str(sigkill_ffmpeg),
        )
        port_sig = srv_sig.server_address[1]
        t_sig = threading.Thread(target=srv_sig.serve_forever, daemon=True)
        t_sig.start()
        try:
            ct_s, body_s = _build_multipart(
                {"slices": [{"speaker_label": "spk_0", "field": "file_0"}]},
                {"file_0": ("clip.ogg", b"OggS-fake")},
            )
            req_s = urllib.request.Request(
                f"http://127.0.0.1:{port_sig}{SPEAKER_EMBEDDINGS_PATH}",
                data=body_s,
                headers={"Content-Type": ct_s},
                method="POST",
            )
            with pytest.raises(urllib.error.HTTPError) as exc_info:
                urllib.request.urlopen(req_s, timeout=10)
            assert exc_info.value.code == 500
        finally:
            srv_sig.shutdown()
            srv_sig.server_close()
            t_sig.join(timeout=2)


def test_silero_vad_aligned_defaults_and_hysteresis_parity() -> None:
    assert DEFAULT_VAD_MIN_SPEECH_MS == 150
    assert DEFAULT_VAD_MIN_SILENCE_MS == 800
    assert DEFAULT_VAD_PAD_MS == 200
    assert DEFAULT_SPEAKER_MODEL_ID == "wespeaker-cnceleb-resnet34-lm-v1"

    # 1. Short noise blip (32 ms) MUST be filtered BEFORE 200 ms padding is applied.
    blip_probs = np.array([0.05] * 20 + [0.90] + [0.05] * 40, dtype=np.float32)
    blip_total_ms = int(round(blip_probs.size * SILERO_FRAME_MS))
    assert segments_from_frame_probs(blip_probs, SILERO_FRAME_MS, blip_total_ms) == []

    # 4 frames (128 ms <= 150 ms) is also rejected before padding; 5 frames (160 ms > 150 ms) survives.
    short_probs = np.array([0.05] * 10 + [0.90] * 4 + [0.05] * 40, dtype=np.float32)
    assert segments_from_frame_probs(short_probs, SILERO_FRAME_MS, int(round(short_probs.size * SILERO_FRAME_MS))) == []
    valid_probs = np.array([0.05] * 10 + [0.90] * 5 + [0.05] * 40, dtype=np.float32)
    valid_segs = segments_from_frame_probs(valid_probs, SILERO_FRAME_MS, int(round(valid_probs.size * SILERO_FRAME_MS)))
    assert valid_segs == [SpeechSegment(120, 680)]

    # 2. Midband grey-zone probabilities in [neg_threshold, threshold) must NOT reset silence timer
    # (matches upstream Silero VAD / transcribe.cpp v0.6.0 exact bounds [120, 1160] ms).
    grey = [0.05] * 10 + [0.90] * 20 + [0.40 if (i % 3 == 2) else 0.05 for i in range(80)]
    grey_probs = np.array(grey, dtype=np.float32)
    grey_segs = segments_from_frame_probs(grey_probs, SILERO_FRAME_MS, int(round(grey_probs.size * SILERO_FRAME_MS)))
    assert grey_segs == [SpeechSegment(120, 1160)]

    # 3. neg_threshold floor is max(0.01, th - 0.15): at th=0.10, neg_threshold=0.01 (not 0.05).
    # Probabilities at 0.03 stay in the grey zone (>= 0.01) so silence never triggers.
    low_th_probs = np.array([0.0] * 5 + [0.20] * 6 + [0.03] * 40, dtype=np.float32)
    low_total_ms = int(round(low_th_probs.size * SILERO_FRAME_MS))
    low_segs = segments_from_frame_probs(low_th_probs, SILERO_FRAME_MS, low_total_ms, threshold=0.10)
    assert low_segs == [SpeechSegment(0, low_total_ms)]

    # 4. Symmetric gap-splitting padding when silence < 2 * pad_ms.
    # Speech1: 10..20 (320..640 ms), silence: 20..28 (256 ms >= 200 ms), speech2: 28..38 (896..1216 ms).
    # With pad_ms=200 (2*pad=400 > 256), half=128 -> [120, 768] and [768, 1416].
    split_probs = np.array([0.05] * 10 + [0.90] * 10 + [0.05] * 8 + [0.90] * 10 + [0.05] * 20, dtype=np.float32)
    split_segs = segments_from_frame_probs(
        split_probs,
        SILERO_FRAME_MS,
        int(round(split_probs.size * SILERO_FRAME_MS)),
        min_speech_ms=150,
        min_silence_ms=200,
        pad_ms=200,
    )
    assert split_segs == [SpeechSegment(120, 768), SpeechSegment(768, 1416)]


def test_threads_propagation_via_flag_and_env_for_vad_embed_serve(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    wav_path = tmp_path / "speech.wav"
    t = np.linspace(0.0, 2.5, int(TARGET_SAMPLE_RATE * 2.5), dtype=np.float32)
    _write_wav(wav_path, 0.25 * np.sin(2.0 * np.pi * 440.0 * t))

    manifest_path = tmp_path / "manifest.json"
    manifest_path.write_text(
        json.dumps({"slices": [{"speaker_label": "spk_0", "audio_path": str(wav_path)}]}),
        encoding="utf-8",
    )

    # 1. Default and env resolution
    monkeypatch.delenv("HEARD_ONNX_THREADS", raising=False)
    assert resolve_threads(None) == 1
    monkeypatch.setenv("HEARD_ONNX_THREADS", "2")
    assert resolve_threads(None) == 2
    assert resolve_threads(4) == 4
    with pytest.raises(ValueError):
        resolve_threads(0)

    # 2. vad respects HEARD_ONNX_THREADS=2 and explicit --threads 3
    vad_seen: list[tuple[int, str | None, str | None]] = []

    def _fake_vad_builder(_path: str | None, threads: int = 1):
        vad_seen.append((threads, os.environ.get("OMP_NUM_THREADS"), os.environ.get("ORT_INTRA_OP_NUM_THREADS")))
        return EnergyVAD()

    monkeypatch.setattr("heard_onnx_helper.embed.build_vad_runner", _fake_vad_builder)
    assert cli_main(["vad", "--input", str(wav_path), "--model", "mock.onnx"]) == 0
    _ = capsys.readouterr()
    assert cli_main(["vad", "--input", str(wav_path), "--model", "mock.onnx", "--threads", "3"]) == 0
    _ = capsys.readouterr()
    assert vad_seen == [(2, "2", "2"), (3, "3", "3")]
    assert os.environ.get("ORT_INTER_OP_NUM_THREADS") == "1"

    # 3. embed propagates threads=2 to both OnnxSpeakerEmbedder and build_vad_runner
    embed_seen: list[int] = []
    vad_embed_seen: list[int] = []

    def _fake_embedder_ctor(*_args, **kwargs):
        embed_seen.append(int(kwargs["threads"]))
        return _FakeEmbedder(DEFAULT_SPEAKER_MODEL_ID, 4)

    def _fake_vad_for_embed(_path: str | None, threads: int = 1):
        vad_embed_seen.append(int(threads))
        return EnergyVAD()

    monkeypatch.setattr("heard_onnx_helper.embed.OnnxSpeakerEmbedder", _fake_embedder_ctor)
    monkeypatch.setattr("heard_onnx_helper.embed.build_vad_runner", _fake_vad_for_embed)
    assert cli_main(["embed", "--manifest", str(manifest_path), "--model", "m.onnx", "--vad-model", "v.onnx"]) == 0
    embed_out = json.loads(capsys.readouterr().out)
    assert embed_out["model_id"] == "wespeaker-cnceleb-resnet34-lm-v1"
    assert embed_seen == [2]
    assert vad_embed_seen == [2]

    # 4. serve propagates threads=2 via HEARD_ONNX_THREADS to both models and sidecar startup
    serve_embed_seen: list[int] = []
    serve_vad_seen: list[int] = []

    class _NoopServer:
        def serve_forever(self) -> None:
            return

        def server_close(self) -> None:
            return

    monkeypatch.setattr(
        "heard_onnx_helper.embed.OnnxSpeakerEmbedder",
        lambda *_a, **kw: (serve_embed_seen.append(int(kw["threads"])) or _FakeEmbedder(DEFAULT_SPEAKER_MODEL_ID, 4)),
    )
    monkeypatch.setattr(
        "heard_onnx_helper.embed.build_vad_runner",
        lambda _p, threads=1: (serve_vad_seen.append(int(threads)) or EnergyVAD()),
    )
    monkeypatch.setattr("heard_onnx_helper.server.create_sidecar_server", lambda **_kw: _NoopServer())
    assert cli_main(["serve", "--model", "m.onnx", "--vad-model", "v.onnx"]) == 0
    assert serve_embed_seen == [2]
    assert serve_vad_seen == [2]


def test_nearfield_snr_suppresses_steady_cafeteria_and_keeps_nearfield_speech() -> None:
    from heard_onnx_helper.vad import (
        NearfieldConfig,
        SILERO_FRAME_MS,
        segments_from_frame_probs_nearfield,
    )

    frame_ms = SILERO_FRAME_MS
    frames_per_sec = int(round(1000.0 / frame_ms))

    # 1. Steady cafeteria ambient noise (-14 dBFS) with distant chatter peaks at -10 dBFS (SNR = +4 dB < +10 dB).
    total_sec = 40
    n_frames = total_sec * frames_per_sec
    probs = np.full((n_frames,), 0.05, dtype=np.float32)
    dbs = np.full((n_frames,), -14.0, dtype=np.float32)
    # Two distant speech bursts at 8..11s and 24..27s (-10 dBFS, would pass old absolute -24 dBFS threshold).
    for s_sec, e_sec in ((8, 11), (24, 27)):
        s_i, e_i = s_sec * frames_per_sec, e_sec * frames_per_sec
        probs[s_i:e_i] = 0.9
        dbs[s_i:e_i] = -10.0

    cafeteria_only = segments_from_frame_probs_nearfield(
        probs,
        dbs,
        frame_ms=frame_ms,
        total_ms=total_sec * 1000,
        nearfield=NearfieldConfig(abs_db=-26.0, snr_db=10.0, min_loud_ms=400, window_sec=18.0, noise_window_sec=45.0),
    )
    assert cafeteria_only.segments == [], f"expected cafeteria noise suppressed, got {cafeteria_only.segments}"
    assert cafeteria_only.nearfield_windows == []

    # 2. Same cafeteria (-14 dBFS) + wearer speaks close to mic (-2 dBFS, SNR = +12 dB >= +10 dB) for 1.5s at 15..16.5s.
    probs2 = probs.copy()
    dbs2 = dbs.copy()
    s_nf, e_nf = int(15 * frames_per_sec), int(16.5 * frames_per_sec)
    probs2[s_nf:e_nf] = 0.95
    dbs2[s_nf:e_nf] = -2.0

    cafeteria_with_near = segments_from_frame_probs_nearfield(
        probs2,
        dbs2,
        frame_ms=frame_ms,
        total_ms=total_sec * 1000,
        nearfield=NearfieldConfig(abs_db=-26.0, snr_db=10.0, min_loud_ms=400, window_sec=18.0, noise_window_sec=45.0),
    )
    assert len(cafeteria_with_near.nearfield_windows) == 1
    assert any(seg.start_ms <= 15_500 and seg.end_ms >= 16_000 for seg in cafeteria_with_near.segments)


def test_nearfield_tight_window_abs_threshold_and_min_loud_duration() -> None:
    from heard_onnx_helper.vad import (
        NearfieldConfig,
        SILERO_FRAME_MS,
        segments_from_frame_probs_nearfield,
    )

    frame_ms = SILERO_FRAME_MS
    frames_per_sec = int(round(1000.0 / frame_ms))
    total_sec = 90
    n_frames = total_sec * frames_per_sec
    probs = np.full((n_frames,), 0.02, dtype=np.float32)
    dbs = np.full((n_frames,), -55.0, dtype=np.float32)

    def _mark(start_s: float, end_s: float, db: float) -> None:
        s_i = int(round(start_s * frames_per_sec))
        e_i = int(round(end_s * frames_per_sec))
        probs[s_i:e_i] = 0.92
        dbs[s_i:e_i] = db

    # 1. Near-field anchor at 10..12s (-20 dBFS, 2000ms >= 400ms, SNR +35dB).
    _mark(10.0, 12.0, -20.0)
    # 2. Softer conversation partner at 24..26s (-31 dBFS, 12s after anchor -> inside +/-18s keep window).
    _mark(24.0, 26.0, -31.0)
    # 3. Distant chatter at 42..44s (-31 dBFS, 30s after anchor -> outside +/-18s window, would have survived +/-45s).
    _mark(42.0, 44.0, -31.0)
    # 4. Brief loud cough/click at 70..70.25s (-12 dBFS, 250ms < 400ms -> NOT an anchor).
    _mark(70.0, 70.25, -12.0)

    res = segments_from_frame_probs_nearfield(
        probs,
        dbs,
        frame_ms=frame_ms,
        total_ms=total_sec * 1000,
        nearfield=NearfieldConfig(abs_db=-26.0, snr_db=10.0, min_loud_ms=400, window_sec=18.0, noise_window_sec=45.0),
    )
    assert len(res.nearfield_windows) == 1
    w = res.nearfield_windows[0]
    assert w.start_ms == 0
    assert 29_500 <= w.end_ms <= 30_600, f"unexpected tight window end: {w}"
    # Anchor (10..12s) and partner (24..26s) kept; 42..44s distant chatter and 70s short cough dropped.
    assert len(res.segments) == 2, f"expected 2 kept segments, got {res.segments}"
    assert res.segments[0].start_ms <= 10_200 and res.segments[0].end_ms >= 11_800
    assert res.segments[1].start_ms <= 24_200 and res.segments[1].end_ms >= 25_800


def test_nearfield_streaming_o1_incremental_emission_and_cli_compat(tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]) -> None:
    from heard_onnx_helper.vad import NearfieldConfig

    sr = TARGET_SAMPLE_RATE
    # Build 120s stream: quiet office (-55 dBFS) + anchor at 5..7s (-14 dBFS) + distant chatter at 90..92s (-32 dBFS).
    # Note: 0.2 amplitude sine RMS ~ 0.141 -> -17 dBFS; 0.002 -> -54 dBFS; 0.035 -> -32 dBFS.
    t1 = np.linspace(0.0, 1.0, sr, endpoint=False, dtype=np.float32)
    quiet_1s = (0.002 * np.sin(2.0 * np.pi * 200.0 * t1)).astype(np.float32)
    near_1s = (0.20 * np.sin(2.0 * np.pi * 440.0 * t1)).astype(np.float32)
    far_1s = (0.030 * np.sin(2.0 * np.pi * 440.0 * t1)).astype(np.float32)

    blocks: list[np.ndarray] = []
    for sec in range(120):
        if sec in (5, 6):
            blocks.append(near_1s)
        elif sec in (90, 91):
            blocks.append(far_1s)
        else:
            blocks.append(quiet_1s)

    pulled = 0

    def _tracked_blocks():
        nonlocal pulled
        for blk in blocks:
            pulled += 1
            yield blk

    vad = EnergyVAD()
    windows_out = []
    gen = vad.iter_detect_stream(
        _tracked_blocks(),
        threshold=0.5,
        nearfield=NearfieldConfig(abs_db=-26.0, snr_db=10.0, min_loud_ms=400, window_sec=18.0, noise_window_sec=45.0),
        nearfield_windows_out=windows_out,
    )
    first_seg = next(gen)
    # Streaming O(1) guarantee: anchor at 5..7s must be emitted well before consuming all 120 blocks!
    assert pulled < len(blocks), f"expected incremental nearfield emission before EOF, pulled={pulled}/{len(blocks)}"
    rest = list(gen)
    kept = [first_seg, *rest]
    assert len(kept) == 1, f"expected only near-field anchor kept, got {kept}"
    assert kept[0].start_ms <= 5_200 and kept[0].end_ms >= 6_800
    assert len(windows_out) == 1
    assert windows_out[0].start_ms == 0 and windows_out[0].end_ms < 26_000

    # CLI backward compatibility: default (without --nearfield-filter) emits ONLY {"segments": [...]} with both segments.
    wav_path = tmp_path / "near_and_far.wav"
    wav_path.write_bytes(_wav_bytes(np.concatenate(blocks)))
    monkeypatch.setattr("heard_onnx_helper.embed.build_vad_runner", lambda _p, threads=1: EnergyVAD())

    assert cli_main(["vad", "--input", str(wav_path), "--model", "mock.onnx"]) == 0
    plain_out = json.loads(capsys.readouterr().out)
    assert set(plain_out.keys()) == {"segments"}
    assert len(plain_out["segments"]) == 2

    # CLI with --nearfield-filter (including direct `--input ...` shorthand) emits filtered segments + nearfield_windows.
    assert (
        cli_main(
            [
                "--input",
                str(wav_path),
                "--model",
                "mock.onnx",
                "--nearfield-filter",
                "--nearfield-abs-db",
                "-26",
                "--nearfield-snr-db",
                "10",
                "--nearfield-min-loud-ms",
                "400",
                "--nearfield-window-sec",
                "18",
                "--nearfield-noise-window-sec",
                "45",
            ]
        )
        == 0
    )
    nf_out = json.loads(capsys.readouterr().out)
    assert set(nf_out.keys()) == {"segments", "nearfield_windows"}
    assert len(nf_out["segments"]) == 1
    assert len(nf_out["nearfield_windows"]) == 1
    assert nf_out["segments"][0]["start_ms"] <= 5_200
    assert nf_out["nearfield_windows"][0]["end_ms"] < 26_000


def test_nearfield_sustained_monologue_and_high_speech_ratio_short_clip_preserved() -> None:
    """Regression for P1-1: sustained near-field speech must not raise its own p20 noise floor."""
    from heard_onnx_helper.vad import (
        NearfieldConfig,
        SILERO_FRAME_MS,
        segments_from_frame_probs_nearfield,
    )

    frame_ms = SILERO_FRAME_MS
    fps = int(round(1000.0 / frame_ms))
    nf_cfg = NearfieldConfig(abs_db=-26.0, snr_db=10.0, min_loud_ms=400, window_sec=18.0, noise_window_sec=45.0)

    # 1. 140s clip: 0..10s quiet (-55 dBFS), 10..100s continuous near-field monologue (-20 dBFS), 100..140s quiet.
    s_idx = lambda sec: int(round(sec * 1000.0 / frame_ms))
    n140 = s_idx(140)
    probs140 = np.full((n140,), 0.02, dtype=np.float32)
    dbs140 = np.full((n140,), -55.0, dtype=np.float32)
    probs140[s_idx(10) : s_idx(100)] = 0.92
    dbs140[s_idx(10) : s_idx(100)] = -20.0

    res140 = segments_from_frame_probs_nearfield(probs140, dbs140, frame_ms=frame_ms, total_ms=140_000, nearfield=nf_cfg)
    assert len(res140.segments) == 1, f"expected 90s continuous monologue preserved, got {res140}"
    assert res140.segments[0].start_ms <= 10_200 and res140.segments[0].end_ms >= 99_800
    assert len(res140.nearfield_windows) == 1

    # 2. Short 10s clip with 90% speech (0..9s at -20 dBFS, 9..10s at -55 dBFS).
    n10 = 10 * fps
    probs10 = np.full((n10,), 0.02, dtype=np.float32)
    dbs10 = np.full((n10,), -55.0, dtype=np.float32)
    probs10[0 : 9 * fps] = 0.92
    dbs10[0 : 9 * fps] = -20.0
    res10 = segments_from_frame_probs_nearfield(probs10, dbs10, frame_ms=frame_ms, total_ms=10_000, nearfield=nf_cfg)
    assert len(res10.segments) == 1, f"expected 90%-speech short clip preserved, got {res10}"

    # 3. Cold-start 100% speech clip: near-field (-20 dBFS) kept via absolute fallback, distant (-32 dBFS) rejected.
    probs_all = np.full((n10,), 0.92, dtype=np.float32)
    res_cold_near = segments_from_frame_probs_nearfield(
        probs_all, np.full((n10,), -20.0, dtype=np.float32), frame_ms=frame_ms, total_ms=10_000, nearfield=nf_cfg
    )
    assert len(res_cold_near.segments) == 1
    res_cold_far = segments_from_frame_probs_nearfield(
        probs_all, np.full((n10,), -32.0, dtype=np.float32), frame_ms=frame_ms, total_ms=10_000, nearfield=nf_cfg
    )
    assert res_cold_far.segments == []


def test_nearfield_requires_contiguous_min_loud_ms_not_scattered_spikes() -> None:
    """Regression for P2-3: scattered 128ms loud transients must not accumulate to 400ms."""
    from heard_onnx_helper.vad import (
        NearfieldConfig,
        SILERO_FRAME_MS,
        segments_from_frame_probs_nearfield,
    )

    frame_ms = SILERO_FRAME_MS
    fps = int(round(1000.0 / frame_ms))
    nf_cfg = NearfieldConfig(abs_db=-26.0, snr_db=10.0, min_loud_ms=400, window_sec=18.0, noise_window_sec=45.0)

    n_frames = 20 * fps
    probs = np.full((n_frames,), 0.02, dtype=np.float32)
    dbs = np.full((n_frames,), -55.0, dtype=np.float32)
    # 4s speech segment at 5..9s (124 frames) with -30 dBFS base + four scattered 128ms (4-frame) -12 dBFS spikes
    # (16 frames = 12.9% >= p90 and 512ms total >= 400ms cumulatively, yet max contiguous run is only 128ms < 400ms).
    probs[5 * fps : 9 * fps] = 0.9
    dbs[5 * fps : 9 * fps] = -30.0
    for offset in (10, 40, 70, 100):
        s = 5 * fps + offset
        dbs[s : s + 4] = -12.0  # 4 * 32ms = 128ms each

    res_scattered = segments_from_frame_probs_nearfield(
        probs, dbs, frame_ms=frame_ms, total_ms=20_000, nearfield=nf_cfg
    )
    assert res_scattered.segments == [], f"scattered 128ms spikes should not trigger 400ms anchor: {res_scattered}"
    assert res_scattered.nearfield_windows == []

    # Contrast: a single contiguous 448ms (14-frame, 11.3% >= p90) -20 dBFS burst inside the same 4s segment DOES trigger anchor.
    dbs_cont = np.full((n_frames,), -55.0, dtype=np.float32)
    dbs_cont[5 * fps : 9 * fps] = -30.0
    s_cont = 6 * fps
    dbs_cont[s_cont : s_cont + 14] = -20.0
    res_cont = segments_from_frame_probs_nearfield(
        probs, dbs_cont, frame_ms=frame_ms, total_ms=20_000, nearfield=nf_cfg
    )
    assert len(res_cont.segments) == 1
    assert len(res_cont.nearfield_windows) == 1


def test_nearfield_eof_pending_segments_trim_stale_pre_transition_noise_floor() -> None:
    """Regression for P2-4: EOF segments after quiet->cafeteria transition use local [mid-W/2, total]."""
    from heard_onnx_helper.vad import (
        NearfieldConfig,
        SILERO_FRAME_MS,
        segments_from_frame_probs_nearfield,
    )

    frame_ms = SILERO_FRAME_MS
    fps = int(round(1000.0 / frame_ms))
    nf_cfg = NearfieldConfig(abs_db=-26.0, snr_db=10.0, min_loud_ms=400, window_sec=18.0, noise_window_sec=45.0)

    # 0..20s quiet office (-55 dBFS), 20..45s cafeteria (-14 dBFS), 42..44s distant cafeteria voice (-10 dBFS).
    n_frames = 45 * fps
    probs = np.full((n_frames,), 0.02, dtype=np.float32)
    dbs = np.full((n_frames,), -55.0, dtype=np.float32)
    dbs[20 * fps :] = -14.0
    probs[42 * fps : 44 * fps] = 0.9
    dbs[42 * fps : 44 * fps] = -10.0

    res_far = segments_from_frame_probs_nearfield(probs, dbs, frame_ms=frame_ms, total_ms=45_000, nearfield=nf_cfg)
    assert res_far.segments == [], f"EOF distant cafeteria voice must be suppressed, got {res_far}"

    # Contrast: near-field voice (-2 dBFS, SNR +12 dB over -14 dBFS cafeteria) at 42..44s IS kept.
    dbs_near = dbs.copy()
    dbs_near[42 * fps : 44 * fps] = -2.0
    res_near = segments_from_frame_probs_nearfield(
        probs, dbs_near, frame_ms=frame_ms, total_ms=45_000, nearfield=nf_cfg
    )
    assert len(res_near.segments) == 1
    assert res_near.segments[0].start_ms <= 42_200 and res_near.segments[0].end_ms >= 43_800
