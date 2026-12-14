"""Speaker embedding extraction, sub-window outlier filtering, and L2 normalization."""

from __future__ import annotations

import base64
from pathlib import Path
from typing import Any, Protocol

import numpy as np

from .audio import TARGET_SAMPLE_RATE, compute_fbank_80, load_audio_16k_mono
from .vad import EnergyVAD, SileroOnnxVAD, VADRunner, collect_speech_waveform

MIN_USABLE_SPEECH_MS = 1500
SUBWINDOW_TRIGGER_MS = 12000
SUBWINDOW_MIN_MS = 6000
SUBWINDOW_MAX_MS = 10000
SUBWINDOW_MIN_COUNT = 3
SUBWINDOW_MAX_COUNT = 5
OUTLIER_MEDIAN_DROP = 0.15
OUTLIER_ABS_FLOOR = 0.45
LOW_CONSISTENCY_FLOOR = 0.35


class EmbeddingBackend(Protocol):
    model_id: str
    dim: int

    def embed_window(self, speech_16k: np.ndarray) -> np.ndarray: ...


def l2_normalize(vec: np.ndarray) -> np.ndarray:
    arr = np.asarray(vec, dtype=np.float32).reshape(-1)
    if arr.size == 0 or not np.all(np.isfinite(arr)):
        raise ValueError("embedding vector is empty or contains non-finite values")
    norm = float(np.linalg.norm(arr.astype(np.float64)))
    if norm <= 0.0 or not np.isfinite(norm):
        raise ValueError("embedding vector has zero norm")
    return (arr.astype(np.float64) / norm).astype(np.float32)


def encode_vector_f32_b64(vec: np.ndarray) -> str:
    norm = l2_normalize(vec)
    return base64.b64encode(norm.astype("<f4", copy=False).tobytes()).decode("ascii")


def split_subwindows(speech_16k: np.ndarray) -> list[np.ndarray]:
    """Split speech >12s into 3..5 windows of 6..10s; <=12s returns a single window."""
    wav = np.asarray(speech_16k, dtype=np.float32).reshape(-1)
    speech_ms = int(round(wav.size * 1000.0 / TARGET_SAMPLE_RATE))
    if speech_ms <= SUBWINDOW_TRIGGER_MS:
        return [wav]

    n_win = max(SUBWINDOW_MIN_COUNT, min(SUBWINDOW_MAX_COUNT, int(round(speech_ms / 7500.0))))
    win_ms = max(SUBWINDOW_MIN_MS, min(SUBWINDOW_MAX_MS, speech_ms // n_win))
    win_samples = min(wav.size, int(round(win_ms * TARGET_SAMPLE_RATE / 1000.0)))
    if win_samples <= 0:
        return [wav]
    if n_win == 1 or wav.size <= win_samples:
        return [wav]

    stride = (wav.size - win_samples) / float(n_win - 1)
    windows: list[np.ndarray] = []
    for i in range(n_win):
        start = int(round(i * stride))
        end = min(wav.size, start + win_samples)
        windows.append(wav[start:end])
    return windows


def aggregate_subwindow_embeddings(
    window_vectors: list[np.ndarray],
) -> tuple[np.ndarray | None, int, float, str]:
    """Filter outlier sub-windows by pairwise cosine similarity and return (avg_vec, dropped, consistency, status)."""
    if not window_vectors:
        return None, 0, 0.0, "insufficient_speech"

    normed = [l2_normalize(v) for v in window_vectors]
    n = len(normed)
    if n == 1:
        return normed[0], 0, 1.0, "ok"

    mat = np.stack(normed, axis=0).astype(np.float64)
    sim = np.clip(mat @ mat.T, -1.0, 1.0)

    other_means = np.array(
        [(float(sim[i].sum()) - 1.0) / float(n - 1) for i in range(n)],
        dtype=np.float64,
    )
    med = float(np.median(other_means))

    keep_indices: list[int] = []
    if n >= 3:
        for i in range(n):
            is_outlier = (other_means[i] < med - OUTLIER_MEDIAN_DROP) or (
                other_means[i] < OUTLIER_ABS_FLOOR and med >= OUTLIER_ABS_FLOOR
            )
            if not is_outlier:
                keep_indices.append(i)
        if len(keep_indices) < 2:
            top2 = np.argsort(-other_means)[:2].tolist()
            keep_indices = sorted(top2)
    else:
        keep_indices = list(range(n))

    dropped = n - len(keep_indices)
    kept = mat[keep_indices]
    k = kept.shape[0]
    if k >= 2:
        sub_sim = np.clip(kept @ kept.T, -1.0, 1.0)
        consistency = float((sub_sim.sum() - k) / float(k * (k - 1)))
    else:
        consistency = 1.0

    if consistency < LOW_CONSISTENCY_FLOOR:
        return None, dropped, max(0.0, consistency), "low_consistency"

    avg = l2_normalize(kept.mean(axis=0).astype(np.float32))
    return avg, dropped, max(0.0, min(1.0, consistency)), "ok"


def compute_quality_score(speech_ms: int, consistency: float, speech_wav: np.ndarray) -> float:
    dur_score = min(1.0, max(0.0, speech_ms / 15000.0))
    rms = float(np.sqrt(np.mean(np.square(speech_wav.astype(np.float64))) + 1e-12)) if speech_wav.size else 0.0
    energy_score = min(1.0, max(0.0, (rms - 0.005) / 0.06))
    cons_score = max(0.0, min(1.0, consistency))
    score = 0.45 * dur_score + 0.40 * cons_score + 0.15 * energy_score
    return round(max(0.0, min(1.0, score)), 4)


def process_slice_waveform(
    speaker_label: str,
    waveform: np.ndarray,
    vad_runner: VADRunner,
    embedder: EmbeddingBackend,
    vad_threshold: float = 0.5,
) -> dict[str, Any]:
    """Run VAD purification -> sub-windowing -> outlier filtering -> L2 norm for one speaker slice."""
    segments = vad_runner.detect(waveform, threshold=vad_threshold)
    speech_wav, speech_ms = collect_speech_waveform(waveform, segments)
    if speech_ms < MIN_USABLE_SPEECH_MS:
        q = round(min(0.2, max(0.0, speech_ms / float(MIN_USABLE_SPEECH_MS) * 0.2)), 4)
        return {
            "speaker_label": speaker_label,
            "status": "insufficient_speech",
            "speech_ms": speech_ms,
            "window_count": 0,
            "dropped_outliers": 0,
            "quality_score": q,
        }

    windows = split_subwindows(speech_wav)
    win_vecs = [embedder.embed_window(w) for w in windows]
    avg_vec, dropped, consistency, status = aggregate_subwindow_embeddings(win_vecs)
    quality = compute_quality_score(speech_ms, consistency, speech_wav)

    if status != "ok" or avg_vec is None:
        return {
            "speaker_label": speaker_label,
            "status": status,
            "speech_ms": speech_ms,
            "window_count": len(windows),
            "dropped_outliers": dropped,
            "quality_score": quality,
        }

    return {
        "speaker_label": speaker_label,
        "status": "ok",
        "vector_f32_b64": encode_vector_f32_b64(avg_vec),
        "speech_ms": speech_ms,
        "window_count": len(windows),
        "dropped_outliers": dropped,
        "quality_score": quality,
    }


def extract_manifest_slices(
    slices: list[dict[str, Any]],
    embedder: EmbeddingBackend,
    vad_runner: VADRunner | None = None,
    vad_threshold: float = 0.5,
    max_total_samples: int = 0,
) -> dict[str, Any]:
    runner = vad_runner or EnergyVAD()
    results: list[dict[str, Any]] = []
    detected_dim = int(embedder.dim)
    total_samples = 0

    for item in slices:
        if not isinstance(item, dict):
            raise ValueError("each slice must be a JSON object")
        label = str(item.get("speaker_label", "")).strip()
        audio_path = str(item.get("audio_path", "")).strip()
        if not label or not audio_path:
            raise ValueError("each slice requires non-empty speaker_label and audio_path")
        wav = load_audio_16k_mono(audio_path)
        total_samples += int(wav.size)
        if max_total_samples > 0 and total_samples > max_total_samples:
            raise ValueError("total audio duration exceeds maximum allowed limit")
        res = process_slice_waveform(label, wav, runner, embedder, vad_threshold=vad_threshold)
        if res.get("status") == "ok" and detected_dim <= 0:
            raw = base64.b64decode(res["vector_f32_b64"])
            detected_dim = len(raw) // 4
        results.append(res)

    return {
        "model_id": embedder.model_id,
        "dim": detected_dim,
        "results": results,
    }


def _length_dtype_from_ort_type(ort_type: str) -> Any:
    lower = str(ort_type or "").lower()
    if "int32" in lower:
        return np.int32
    if "float" in lower:
        return np.float32
    return np.int64


class OnnxSpeakerEmbedder:
    """Zero-PyTorch ONNX Runtime speaker embedding extractor (supports fbank, raw-waveform, and multi-input models)."""

    def __init__(self, model_path: str | Path, model_id: str = "", threads: int = 1) -> None:
        import onnxruntime as ort  # type: ignore

        path = Path(model_path)
        self.model_id = model_id.strip() or path.stem
        opts = ort.SessionOptions()
        opts.intra_op_num_threads = max(1, int(threads))
        opts.inter_op_num_threads = 1
        opts.log_severity_level = 3
        self._sess = ort.InferenceSession(
            str(path), sess_options=opts, providers=["CPUExecutionProvider"]
        )
        self._init_io_specs()

    def _init_io_specs(self) -> None:
        inputs = list(self._sess.get_inputs())
        if not inputs:
            raise ValueError("ONNX speaker model has no inputs")

        primary = inputs[0]
        length_inp = None
        if len(inputs) >= 2:
            for candidate in inputs:
                cname = candidate.name.lower()
                if "len" in cname:
                    length_inp = candidate
                elif primary is inputs[0] and "len" in primary.name.lower():
                    primary = candidate
            if length_inp is None:
                for candidate in inputs:
                    if candidate is not primary:
                        ctype = str(getattr(candidate, "type", "")).lower()
                        cshape = list(candidate.shape) if candidate.shape is not None else []
                        if "int" in ctype or len(cshape) <= 1:
                            length_inp = candidate
                            break

        self._input_name = primary.name
        self._input_shape = list(primary.shape) if primary.shape is not None else []
        self._input_rank = len(self._input_shape)
        self._length_input_name: str | None = length_inp.name if length_inp is not None else None
        self._length_input_rank: int = len(list(length_inp.shape)) if (length_inp is not None and length_inp.shape is not None) else 1
        self._length_input_dtype: Any = _length_dtype_from_ort_type(getattr(length_inp, "type", "tensor(int64)")) if length_inp is not None else np.int64

        out = self._sess.get_outputs()[0]
        last_dim = out.shape[-1] if out.shape else 0
        self.dim = int(last_dim) if isinstance(last_dim, int) and last_dim > 0 else 0

    def embed_window(self, speech_16k: np.ndarray) -> np.ndarray:
        wav = np.asarray(speech_16k, dtype=np.float32).reshape(-1)
        if self._input_rank == 2:
            x = wav[None, :]
            seq_len = int(x.shape[1])
        else:
            fbank = compute_fbank_80(wav)  # [T, 80]
            if len(self._input_shape) == 3 and isinstance(self._input_shape[1], int) and self._input_shape[1] == 80:
                x = fbank.T[None, :, :]  # [1, 80, T]
                seq_len = int(x.shape[2])
            else:
                x = fbank[None, :, :]  # [1, T, 80]
                seq_len = int(x.shape[1])

        feed: dict[str, np.ndarray] = {self._input_name: x.astype(np.float32, copy=False)}
        if self._length_input_name is not None:
            if self._length_input_rank == 0:
                feed[self._length_input_name] = np.array(seq_len, dtype=self._length_input_dtype)
            else:
                feed[self._length_input_name] = np.array([seq_len], dtype=self._length_input_dtype)

        outs = self._sess.run(None, feed)
        vec = np.asarray(outs[0], dtype=np.float32).reshape(-1)
        if self.dim <= 0:
            self.dim = int(vec.size)
        return l2_normalize(vec)


def build_vad_runner(vad_model_path: str | None, threads: int = 1) -> VADRunner:
    if vad_model_path and str(vad_model_path).strip():
        return SileroOnnxVAD(vad_model_path, threads=threads)
    return EnergyVAD()
