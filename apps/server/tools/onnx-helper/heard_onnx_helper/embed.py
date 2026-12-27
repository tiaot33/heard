"""Speaker embedding extraction (Apache-2.0 WeSpeaker default, 2D/3D auto frontend), sub-window outlier filtering, and L2 normalization."""

from __future__ import annotations

import base64
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Protocol

import numpy as np

from .audio import (
    TARGET_SAMPLE_RATE,
    AudioInvalidError,
    AudioTooLongError,
    compute_fbank_80,
    decode_audio_bytes_16k_mono,
    load_audio_16k_mono,
)
from .vad import SileroOnnxVAD, VADRunner, collect_speech_waveform

DEFAULT_SPEAKER_MODEL_FAMILY = "WeSpeaker"
DEFAULT_SPEAKER_MODEL_FILENAME = "cnceleb_resnet34_LM.onnx"
DEFAULT_SPEAKER_MODEL_ID = "wespeaker-cnceleb-resnet34-lm-v1"

MIN_USABLE_SPEECH_MS = 1500
SUBWINDOW_TRIGGER_MS = 12000
SUBWINDOW_MIN_MS = 6000
SUBWINDOW_MAX_MS = 10000
SUBWINDOW_MIN_COUNT = 3
SUBWINDOW_MAX_COUNT = 5
OUTLIER_MEDIAN_DROP = 0.15
OUTLIER_ABS_FLOOR = 0.45
LOW_CONSISTENCY_FLOOR = 0.35


DEFAULT_MAX_SLICE_AUDIO_SECONDS = 180
DEFAULT_MAX_SLICE_AUDIO_SAMPLES = TARGET_SAMPLE_RATE * DEFAULT_MAX_SLICE_AUDIO_SECONDS


class EmbeddingBackend(Protocol):
    model_id: str
    dim: int

    def embed_window(self, speech_16k: np.ndarray) -> np.ndarray: ...


@dataclass(frozen=True)
class AudioBytesSlice:
    speaker_label: str
    audio_bytes: bytes
    filename: str = ""
    source_type: str = ""


@dataclass(frozen=True)
class AudioFileSlice:
    speaker_label: str
    audio_path: Path
    source_type: str = ""


class AudioLimitError(ValueError):
    """Raised when decoded audio exceeds per-slice or total request duration limits."""


class AudioDecodeError(RuntimeError):
    """Raised when uploaded audio bytes cannot be decoded as valid audio."""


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


def _slice_sample_budget(max_slice_samples: int, max_total_samples: int, total_samples: int) -> int:
    limit = max_slice_samples if max_slice_samples > 0 else 0
    if max_total_samples > 0:
        remaining = max_total_samples - total_samples
        if remaining <= 0:
            raise AudioLimitError("total audio duration exceeds maximum allowed limit")
        limit = remaining if limit <= 0 else min(limit, remaining)
    return limit


def extract_manifest_slices(
    slices: list[dict[str, Any]],
    embedder: EmbeddingBackend,
    vad_runner: VADRunner,
    vad_threshold: float = 0.5,
    max_total_samples: int = 0,
    max_slice_samples: int = DEFAULT_MAX_SLICE_AUDIO_SAMPLES,
    ffmpeg_bin: str = "ffmpeg",
) -> dict[str, Any]:
    if vad_runner is None:
        raise ValueError("vad_runner is required")
    results: list[dict[str, Any]] = []
    detected_dim = int(embedder.dim)
    total_samples = 0

    for item in slices:
        if not isinstance(item, dict):
            raise ValueError("each slice must be a JSON object")
        raw_label = item.get("speaker_label")
        raw_audio_path = item.get("audio_path")
        if not isinstance(raw_label, str) or not isinstance(raw_audio_path, str):
            raise ValueError("each slice requires string speaker_label and audio_path")
        label = raw_label.strip()
        audio_path = raw_audio_path.strip()
        if not label or not audio_path:
            raise ValueError("each slice requires non-empty speaker_label and audio_path")
        slice_limit = _slice_sample_budget(max_slice_samples, max_total_samples, total_samples)
        try:
            wav = load_audio_16k_mono(audio_path, ffmpeg_bin=ffmpeg_bin, max_samples=slice_limit)
        except AudioTooLongError as exc:
            raise AudioLimitError(f"slice {label!r}: {exc}") from exc
        except AudioInvalidError as exc:
            raise AudioDecodeError(f"decode slice {label!r}: {exc}") from exc
        total_samples += int(wav.size)
        if max_total_samples > 0 and total_samples > max_total_samples:
            raise AudioLimitError("total audio duration exceeds maximum allowed limit")
        res = process_slice_waveform(label, wav, vad_runner, embedder, vad_threshold=vad_threshold)
        del wav
        if res.get("status") == "ok" and detected_dim <= 0:
            raw = base64.b64decode(res["vector_f32_b64"])
            detected_dim = len(raw) // 4
        results.append(res)

    return {
        "model_id": embedder.model_id,
        "dim": detected_dim,
        "results": results,
    }


def extract_audio_bytes_slices(
    slices: list[AudioBytesSlice],
    embedder: EmbeddingBackend,
    vad_runner: VADRunner,
    vad_threshold: float = 0.5,
    max_total_samples: int = 0,
    max_slice_samples: int = DEFAULT_MAX_SLICE_AUDIO_SAMPLES,
    ffmpeg_bin: str = "ffmpeg",
) -> dict[str, Any]:
    """Extract speaker embeddings directly from in-memory audio bytes without local shared paths."""
    if vad_runner is None:
        raise ValueError("vad_runner is required")
    results: list[dict[str, Any]] = []
    detected_dim = int(embedder.dim)
    total_samples = 0

    for sl in slices:
        if not isinstance(sl.speaker_label, str):
            raise ValueError("each slice requires string speaker_label")
        label = sl.speaker_label.strip()
        if not label:
            raise ValueError("each slice requires non-empty speaker_label")
        slice_limit = _slice_sample_budget(max_slice_samples, max_total_samples, total_samples)
        try:
            wav = decode_audio_bytes_16k_mono(
                sl.audio_bytes,
                filename=sl.filename,
                ffmpeg_bin=ffmpeg_bin,
                max_samples=slice_limit,
            )
        except AudioTooLongError as exc:
            raise AudioLimitError(f"slice {label!r}: {exc}") from exc
        except AudioInvalidError as exc:
            raise AudioDecodeError(f"decode slice {label!r}: {exc}") from exc
        total_samples += int(wav.size)
        if max_total_samples > 0 and total_samples > max_total_samples:
            raise AudioLimitError("total audio duration exceeds maximum allowed limit")
        res = process_slice_waveform(label, wav, vad_runner, embedder, vad_threshold=vad_threshold)
        del wav
        if res.get("status") == "ok" and detected_dim <= 0:
            raw = base64.b64decode(res["vector_f32_b64"])
            detected_dim = len(raw) // 4
        results.append(res)

    return {
        "model_id": embedder.model_id,
        "dim": detected_dim,
        "results": results,
    }


def extract_audio_file_slices(
    slices: list[AudioFileSlice],
    embedder: EmbeddingBackend,
    vad_runner: VADRunner,
    vad_threshold: float = 0.5,
    max_total_samples: int = 0,
    max_slice_samples: int = DEFAULT_MAX_SLICE_AUDIO_SAMPLES,
    ffmpeg_bin: str = "ffmpeg",
) -> dict[str, Any]:
    """Extract speaker embeddings from spooled slice files with per-slice decoded PCM caps."""
    if vad_runner is None:
        raise ValueError("vad_runner is required")
    results: list[dict[str, Any]] = []
    detected_dim = int(embedder.dim)
    total_samples = 0

    for sl in slices:
        if not isinstance(sl.speaker_label, str):
            raise ValueError("each slice requires string speaker_label")
        label = sl.speaker_label.strip()
        if not label:
            raise ValueError("each slice requires non-empty speaker_label")
        slice_limit = _slice_sample_budget(max_slice_samples, max_total_samples, total_samples)
        try:
            wav = load_audio_16k_mono(
                sl.audio_path,
                ffmpeg_bin=ffmpeg_bin,
                max_samples=slice_limit,
            )
        except AudioTooLongError as exc:
            raise AudioLimitError(f"slice {label!r}: {exc}") from exc
        except AudioInvalidError as exc:
            raise AudioDecodeError(f"decode slice {label!r}: {exc}") from exc
        total_samples += int(wav.size)
        if max_total_samples > 0 and total_samples > max_total_samples:
            raise AudioLimitError("total audio duration exceeds maximum allowed limit")
        res = process_slice_waveform(label, wav, vad_runner, embedder, vad_threshold=vad_threshold)
        del wav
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


def _is_positive_int(val: Any) -> bool:
    return isinstance(val, int) and not isinstance(val, bool) and val > 0


class OnnxSpeakerEmbedder:
    """Zero-PyTorch ONNX Runtime speaker embedding extractor with 2D raw-waveform and 3D Kaldi Fbank auto frontend."""

    def __init__(self, model_path: str | Path, model_id: str = "", threads: int = 1) -> None:
        import onnxruntime as ort  # type: ignore

        path = Path(model_path)
        if not path.is_file() or path.stat().st_size == 0:
            raise FileNotFoundError(f"speaker ONNX model file not found or empty: {path}")
        default_id = (
            DEFAULT_SPEAKER_MODEL_ID
            if path.name.lower() == DEFAULT_SPEAKER_MODEL_FILENAME.lower()
            else path.stem
        )
        self.model_id = model_id.strip() or default_id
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

        length_inp = None
        if len(inputs) >= 2:
            for candidate in inputs:
                if "len" in candidate.name.lower():
                    length_inp = candidate
                    break
            if length_inp is None:
                for candidate in inputs:
                    ctype = str(getattr(candidate, "type", "")).lower()
                    cshape = list(candidate.shape) if candidate.shape is not None else []
                    if "int" in ctype or len(cshape) <= 1:
                        length_inp = candidate
                        break

        primary = next((inp for inp in inputs if inp is not length_inp), inputs[0])

        self._input_name = primary.name
        self._input_shape = list(primary.shape) if primary.shape is not None else []
        self._input_rank = len(self._input_shape)
        self._length_input_name: str | None = length_inp.name if length_inp is not None else None
        self._length_input_rank: int = (
            len(list(length_inp.shape))
            if (length_inp is not None and length_inp.shape is not None)
            else 1
        )
        self._length_input_dtype: Any = (
            _length_dtype_from_ort_type(getattr(length_inp, "type", "tensor(int64)"))
            if length_inp is not None
            else np.int64
        )

        # Auto-detect 2D raw 16 kHz waveform ([B, N]) vs 3D Kaldi Fbank ([B, T, F] / [B, F, T]).
        if self._input_rank == 2:
            self.frontend_mode = "raw_waveform"
            self.num_mel_bins = 0
        elif self._input_rank == 3:
            dim1 = self._input_shape[1]
            dim2 = self._input_shape[2]
            dim1_static = _is_positive_int(dim1)
            dim2_static = _is_positive_int(dim2)
            if dim1_static and not dim2_static:
                self.frontend_mode = "fbank_bft"
                self.num_mel_bins = int(dim1)
            elif dim2_static and not dim1_static:
                self.frontend_mode = "fbank_btf"
                self.num_mel_bins = int(dim2)
            elif dim1_static and dim2_static:
                if int(dim1) == 80 and int(dim2) != 80:
                    self.frontend_mode = "fbank_bft"
                    self.num_mel_bins = 80
                else:
                    self.frontend_mode = "fbank_btf"
                    self.num_mel_bins = int(dim2)
            else:
                self.frontend_mode = "fbank_btf"
                self.num_mel_bins = 80
        else:
            raise ValueError(
                f"unsupported ONNX speaker input rank {self._input_rank} for {self._input_name!r}: {self._input_shape}"
            )

        outputs = list(self._sess.get_outputs())
        if not outputs:
            raise ValueError("ONNX speaker model has no outputs")
        out_idx = 0
        if len(outputs) > 1:
            for idx, candidate in enumerate(outputs):
                if "emb" in candidate.name.lower():
                    out_idx = idx
                    break
        self._output_index = out_idx
        out = outputs[out_idx]
        last_dim = out.shape[-1] if out.shape else 0
        self.dim = int(last_dim) if _is_positive_int(last_dim) else 0

    def embed_window(self, speech_16k: np.ndarray) -> np.ndarray:
        wav = np.asarray(speech_16k, dtype=np.float32).reshape(-1)
        if self.frontend_mode == "raw_waveform":
            x = wav[None, :]  # [1, N]
            seq_len = int(x.shape[1])
        else:
            fbank = compute_fbank_80(wav, num_mel_bins=self.num_mel_bins)  # [T, F]
            if self.frontend_mode == "fbank_bft":
                x = fbank.T[None, :, :]  # [1, F, T]
                seq_len = int(x.shape[2])
            else:
                x = fbank[None, :, :]  # [1, T, F]
                seq_len = int(x.shape[1])

        feed: dict[str, np.ndarray] = {self._input_name: x.astype(np.float32, copy=False)}
        if self._length_input_name is not None:
            if self._length_input_rank == 0:
                feed[self._length_input_name] = np.array(seq_len, dtype=self._length_input_dtype)
            else:
                feed[self._length_input_name] = np.array([seq_len], dtype=self._length_input_dtype)

        outs = self._sess.run(None, feed)
        vec = np.asarray(outs[self._output_index], dtype=np.float32).reshape(-1)
        if self.dim <= 0:
            self.dim = int(vec.size)
        return l2_normalize(vec)


def build_vad_runner(vad_model_path: str | None, threads: int = 1) -> VADRunner:
    """Load Silero ONNX VAD; fail fast when the model path is missing or unreadable."""
    raw = str(vad_model_path or "").strip()
    if not raw:
        raise FileNotFoundError("silero VAD model path is required (pass --model / --vad-model)")
    path = Path(raw)
    if not path.is_file() or path.stat().st_size == 0:
        raise FileNotFoundError(f"silero VAD model file not found or empty: {path}")
    return SileroOnnxVAD(path, threads=threads)
