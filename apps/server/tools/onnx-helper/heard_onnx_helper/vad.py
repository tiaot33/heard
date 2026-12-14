"""Silero VAD ONNX runner compatible with heard's vad.silero_bin CLI contract."""

from __future__ import annotations

from dataclasses import dataclass
from pathlib import Path
from typing import Protocol

import numpy as np

from .audio import TARGET_SAMPLE_RATE


@dataclass(frozen=True)
class SpeechSegment:
    start_ms: int
    end_ms: int

    def to_dict(self) -> dict[str, int]:
        return {"start_ms": self.start_ms, "end_ms": self.end_ms}


class VADRunner(Protocol):
    def detect(self, waveform: np.ndarray, threshold: float = 0.5) -> list[SpeechSegment]: ...


def segments_from_frame_probs(
    probs: np.ndarray,
    frame_ms: float,
    total_ms: int,
    threshold: float = 0.5,
    min_speech_ms: int = 250,
    min_silence_ms: int = 300,
    pad_ms: int = 60,
) -> list[SpeechSegment]:
    """Convert per-frame speech probabilities into merged speech intervals."""
    if probs.size == 0 or total_ms <= 0:
        return []
    neg_threshold = max(0.05, threshold - 0.15)
    min_silence_frames = max(1, int(round(min_silence_ms / frame_ms)))

    triggered = False
    start_frame = 0
    silence_run = 0
    raw: list[tuple[int, int]] = []

    for i, p in enumerate(probs):
        if not triggered:
            if p >= threshold:
                triggered = True
                start_frame = i
                silence_run = 0
        else:
            if p < neg_threshold:
                silence_run += 1
                if silence_run >= min_silence_frames:
                    end_frame = i - silence_run + 1
                    s_ms = max(0, int(round(start_frame * frame_ms)) - pad_ms)
                    e_ms = min(total_ms, int(round(end_frame * frame_ms)) + pad_ms)
                    if e_ms - s_ms >= min_speech_ms:
                        raw.append((s_ms, e_ms))
                    triggered = False
                    silence_run = 0
            else:
                silence_run = 0

    if triggered:
        s_ms = max(0, int(round(start_frame * frame_ms)) - pad_ms)
        e_ms = total_ms
        if e_ms - s_ms >= min_speech_ms:
            raw.append((s_ms, e_ms))

    if not raw:
        return []

    merged: list[SpeechSegment] = []
    cur_s, cur_e = raw[0]
    for s_ms, e_ms in raw[1:]:
        if s_ms <= cur_e:
            cur_e = max(cur_e, e_ms)
        else:
            merged.append(SpeechSegment(cur_s, cur_e))
            cur_s, cur_e = s_ms, e_ms
    merged.append(SpeechSegment(cur_s, cur_e))
    return merged


class EnergyVAD:
    """Pure-NumPy RMS energy VAD fallback when no Silero ONNX file is passed."""

    def detect(self, waveform: np.ndarray, threshold: float = 0.5) -> list[SpeechSegment]:
        wav = np.asarray(waveform, dtype=np.float32).reshape(-1)
        if wav.size == 0:
            return []
        win = 512  # 32 ms at 16 kHz
        n_frames = wav.size // win
        if n_frames == 0:
            return []
        frames = wav[: n_frames * win].reshape(n_frames, win)
        rms = np.sqrt(np.mean(frames * frames, axis=1) + 1e-12)
        rms_thresh = 0.008 * max(0.2, min(2.0, threshold * 2.0))
        probs = np.clip(rms / max(rms_thresh, 1e-6) * threshold, 0.0, 1.0)
        total_ms = int(round(wav.size * 1000.0 / TARGET_SAMPLE_RATE))
        return segments_from_frame_probs(probs, frame_ms=32.0, total_ms=total_ms, threshold=threshold)


class SileroOnnxVAD:
    """Single-threaded ONNX Runtime Silero VAD supporting v4 and v5 model signatures."""

    def __init__(self, model_path: str | Path, threads: int = 1) -> None:
        import onnxruntime as ort  # type: ignore

        opts = ort.SessionOptions()
        opts.intra_op_num_threads = max(1, int(threads))
        opts.inter_op_num_threads = 1
        opts.log_severity_level = 3
        self._sess = ort.InferenceSession(
            str(model_path), sess_options=opts, providers=["CPUExecutionProvider"]
        )
        self._init_io_specs()

    def _init_io_specs(self) -> None:
        inputs = list(self._sess.get_inputs())
        self._input_names = [inp.name for inp in inputs]
        self._is_v5 = "state" in self._input_names
        self._sr_rank = 0
        for inp in inputs:
            if inp.name == "sr":
                shape = list(inp.shape) if inp.shape is not None else []
                self._sr_rank = len(shape)
                break

    def detect(self, waveform: np.ndarray, threshold: float = 0.5) -> list[SpeechSegment]:
        wav = np.asarray(waveform, dtype=np.float32).reshape(-1)
        if wav.size == 0:
            return []
        chunk = 512
        context_size = 64 if self._is_v5 else 0
        if self._sr_rank >= 1:
            sr_arr = np.array([TARGET_SAMPLE_RATE], dtype=np.int64)
        else:
            sr_arr = np.array(TARGET_SAMPLE_RATE, dtype=np.int64)

        if self._is_v5:
            state = np.zeros((2, 1, 128), dtype=np.float32)
            ctx = np.zeros((1, context_size), dtype=np.float32)
        else:
            h = np.zeros((2, 1, 64), dtype=np.float32)
            c = np.zeros((2, 1, 64), dtype=np.float32)

        n_chunks = (wav.size + chunk - 1) // chunk
        probs = np.zeros((n_chunks,), dtype=np.float32)
        for i in range(n_chunks):
            seg = wav[i * chunk : (i + 1) * chunk]
            if seg.size < chunk:
                seg = np.pad(seg, (0, chunk - seg.size))
            x = seg.reshape(1, chunk)
            if self._is_v5:
                x_in = np.concatenate([ctx, x], axis=1)
                ctx = x[:, -context_size:]
                out, state = self._sess.run(None, {"input": x_in, "state": state, "sr": sr_arr})
            else:
                out, h, c = self._sess.run(None, {"input": x, "sr": sr_arr, "h": h, "c": c})
            probs[i] = float(np.asarray(out).reshape(-1)[0])

        total_ms = int(round(wav.size * 1000.0 / TARGET_SAMPLE_RATE))
        return segments_from_frame_probs(probs, frame_ms=32.0, total_ms=total_ms, threshold=threshold)


def collect_speech_waveform(waveform: np.ndarray, segments: list[SpeechSegment]) -> tuple[np.ndarray, int]:
    """Concatenate detected speech segments and return (speech_wav, speech_ms)."""
    wav = np.asarray(waveform, dtype=np.float32).reshape(-1)
    if wav.size == 0 or not segments:
        return np.zeros((0,), dtype=np.float32), 0
    parts: list[np.ndarray] = []
    total_samples = 0
    for seg in segments:
        s_idx = max(0, int(round(seg.start_ms * TARGET_SAMPLE_RATE / 1000.0)))
        e_idx = min(wav.size, int(round(seg.end_ms * TARGET_SAMPLE_RATE / 1000.0)))
        if e_idx > s_idx:
            parts.append(wav[s_idx:e_idx])
            total_samples += e_idx - s_idx
    if not parts:
        return np.zeros((0,), dtype=np.float32), 0
    speech = np.concatenate(parts)
    speech_ms = int(round(total_samples * 1000.0 / TARGET_SAMPLE_RATE))
    return speech, speech_ms
