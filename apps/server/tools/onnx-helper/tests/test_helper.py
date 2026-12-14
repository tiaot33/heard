"""Unit tests for heard-onnx-helper (pure NumPy + stdlib, zero model downloads)."""

from __future__ import annotations

import base64
import io
import json
import threading
import urllib.request
import wave
from pathlib import Path

import numpy as np
import pytest

from calibrate import SampleItem, compute_eer, evaluate_embeddings, recommend_thresholds
from heard_onnx_helper.audio import TARGET_SAMPLE_RATE, compute_fbank_80
from heard_onnx_helper.cli import main as cli_main
from heard_onnx_helper.embed import (
    aggregate_subwindow_embeddings,
    encode_vector_f32_b64,
    l2_normalize,
    process_slice_waveform,
    split_subwindows,
)
from heard_onnx_helper.server import create_sidecar_server
from heard_onnx_helper.vad import EnergyVAD, SpeechSegment


def _write_wav(path: Path, samples: np.ndarray, sr: int = TARGET_SAMPLE_RATE) -> None:
    pcm = np.clip(samples * 32767.0, -32768, 32767).astype("<i2")
    with wave.open(str(path), "wb") as wf:
        wf.setnchannels(1)
        wf.setsampwidth(2)
        wf.setframerate(sr)
        wf.writeframes(pcm.tobytes())


class _FakeEmbedder:
    def __init__(self, model_id: str = "mock-campplus-v1", dim: int = 4) -> None:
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


def test_cli_vad_and_embed_json_contracts(tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]) -> None:
    wav_path = tmp_path / "speech.wav"
    t = np.linspace(0.0, 3.0, TARGET_SAMPLE_RATE * 3, dtype=np.float32)
    tone = 0.25 * np.sin(2.0 * np.pi * 440.0 * t)
    _write_wav(wav_path, tone)

    rc = cli_main(["--input", str(wav_path), "--threshold", "0.5", "--threads", "1"])
    assert rc == 0
    vad_out = json.loads(capsys.readouterr().out)
    assert "segments" in vad_out and len(vad_out["segments"]) >= 1
    assert vad_out["segments"][0]["end_ms"] > vad_out["segments"][0]["start_ms"]

    manifest_path = tmp_path / "manifest.json"
    manifest_path.write_text(
        json.dumps({"slices": [{"speaker_label": "spk_0", "audio_path": str(wav_path), "source_type": "offline_bean"}]}),
        encoding="utf-8",
    )
    monkeypatch.setattr("heard_onnx_helper.cli.OnnxSpeakerEmbedder", lambda *a, **kw: _FakeEmbedder("campplus-test", 4))
    rc = cli_main(["embed", "--manifest", str(manifest_path), "--model", "dummy.onnx", "--threads", "1"])
    assert rc == 0
    embed_out = json.loads(capsys.readouterr().out)
    assert embed_out["model_id"] == "campplus-test"
    assert embed_out["dim"] == 4
    assert len(embed_out["results"]) == 1
    assert embed_out["results"][0]["status"] == "ok"
    assert embed_out["results"][0]["speech_ms"] >= 1500


def test_http_sidecar_healthz_and_embed(tmp_path: Path) -> None:
    wav_path = tmp_path / "sidecar.wav"
    t = np.linspace(0.0, 2.5, int(TARGET_SAMPLE_RATE * 2.5), dtype=np.float32)
    _write_wav(wav_path, 0.2 * np.sin(2.0 * np.pi * 330.0 * t))

    srv = create_sidecar_server("127.0.0.1", 0, _FakeEmbedder("sidecar-v1", 4), EnergyVAD())
    port = srv.server_address[1]
    thread = threading.Thread(target=srv.serve_forever, daemon=True)
    thread.start()
    try:
        with urllib.request.urlopen(f"http://127.0.0.1:{port}/healthz") as resp:
            assert resp.status == 200
            health = json.loads(resp.read().decode("utf-8"))
            assert health["status"] == "ok"
            assert health["model_id"] == "sidecar-v1"

        req = urllib.request.Request(
            f"http://127.0.0.1:{port}/embed",
            data=json.dumps({"slices": [{"speaker_label": "spk_0", "audio_path": str(wav_path), "source_type": "desktop_macos"}]}).encode("utf-8"),
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        with urllib.request.urlopen(req) as resp:
            assert resp.status == 200
            data = json.loads(resp.read().decode("utf-8"))
            assert data["model_id"] == "sidecar-v1"
            assert data["dim"] == 4
            assert data["results"][0]["status"] == "ok"
    finally:
        srv.shutdown()
        srv.server_close()
        thread.join(timeout=2)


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


def test_zero_lgpl_dependencies_clean() -> None:
    root = Path(__file__).resolve().parents[1]
    pyproject_text = (root / "pyproject.toml").read_text(encoding="utf-8")
    audio_text = (root / "heard_onnx_helper" / "audio.py").read_text(encoding="utf-8")
    dockerfile_text = (root.parents[1] / "Dockerfile.onnx").read_text(encoding="utf-8")
    assert "soundfile" not in pyproject_text.lower()
    assert "soundfile" not in audio_text.lower()
    assert "libsndfile" not in dockerfile_text.lower()


def test_sidecar_hardening_loopback_limits_and_allowed_dir(tmp_path: Path) -> None:
    import urllib.error

    with pytest.raises(ValueError, match="non-loopback"):
        create_sidecar_server("0.0.0.0", 0, _FakeEmbedder(), EnergyVAD())

    allowed = tmp_path / "allowed"
    outside = tmp_path / "outside"
    allowed.mkdir()
    outside.mkdir()
    ok_wav = allowed / "ok.wav"
    ext_wav = outside / "secret.wav"
    t = np.linspace(0.0, 2.0, TARGET_SAMPLE_RATE * 2, dtype=np.float32)
    tone = 0.2 * np.sin(2.0 * np.pi * 440.0 * t)
    _write_wav(ok_wav, tone)
    _write_wav(ext_wav, tone)
    symlink_escape = allowed / "escape.wav"
    symlink_escape.symlink_to(ext_wav)

    srv = create_sidecar_server(
        "127.0.0.1",
        0,
        _FakeEmbedder("sidecar-sec", 4),
        EnergyVAD(),
        allowed_dir=allowed,
        max_total_samples=TARGET_SAMPLE_RATE * 3,
    )
    port = srv.server_address[1]
    thread = threading.Thread(target=srv.serve_forever, daemon=True)
    thread.start()
    try:
        def post_slices(slices_payload: list[dict[str, str]]) -> int:
            req = urllib.request.Request(
                f"http://127.0.0.1:{port}/embed",
                data=json.dumps({"slices": slices_payload}).encode("utf-8"),
                headers={"Content-Type": "application/json"},
                method="POST",
            )
            try:
                with urllib.request.urlopen(req) as resp:
                    return resp.status
            except urllib.error.HTTPError as exc:
                return exc.code

        assert post_slices([{"speaker_label": "spk_0", "audio_path": str(ok_wav)}]) == 200
        assert post_slices([{"speaker_label": "spk_0", "audio_path": str(ext_wav)}]) == 400
        assert post_slices([{"speaker_label": "spk_0", "audio_path": str(symlink_escape)}]) == 400
        assert post_slices([{"speaker_label": f"s_{i}", "audio_path": str(ok_wav)} for i in range(65)]) == 400
        assert post_slices([
            {"speaker_label": "s_0", "audio_path": str(ok_wav)},
            {"speaker_label": "s_1", "audio_path": str(ok_wav)},
        ]) == 400
    finally:
        srv.shutdown()
        srv.server_close()
        thread.join(timeout=2)


def test_onnx_multi_input_length_and_vad_sr_rank() -> None:
    from types import SimpleNamespace
    from heard_onnx_helper.embed import OnnxSpeakerEmbedder
    from heard_onnx_helper.vad import SileroOnnxVAD

    captured_embed_feed: dict[str, np.ndarray] = {}

    class _FakeMultiInputSession:
        def get_inputs(self) -> list[SimpleNamespace]:
            return [
                SimpleNamespace(name="audio_signal", shape=["batch", 80, "time"], type="tensor(float)"),
                SimpleNamespace(name="length", shape=["batch"], type="tensor(int64)"),
            ]

        def get_outputs(self) -> list[SimpleNamespace]:
            return [SimpleNamespace(name="embs", shape=["batch", 4])]

        def run(self, _outputs: object, feed: dict[str, np.ndarray]) -> list[np.ndarray]:
            captured_embed_feed.clear()
            captured_embed_feed.update(feed)
            return [np.array([[1.0, 0.0, 0.0, 0.0]], dtype=np.float32)]

    emb = OnnxSpeakerEmbedder.__new__(OnnxSpeakerEmbedder)
    emb.model_id = "titanet-test"
    emb._sess = _FakeMultiInputSession()
    emb._init_io_specs()
    vec = emb.embed_window(np.zeros((TARGET_SAMPLE_RATE * 2,), dtype=np.float32))
    assert vec.shape == (4,)
    assert "audio_signal" in captured_embed_feed and "length" in captured_embed_feed
    assert captured_embed_feed["length"].shape == (1,)
    assert int(captured_embed_feed["length"][0]) == captured_embed_feed["audio_signal"].shape[2]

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
