"""Silero VAD ONNX runner (streaming O(1)-RAM & batch) compatible with heard's vad.silero_bin CLI contract."""

from __future__ import annotations

import math
from collections.abc import Iterable, Iterator
from dataclasses import dataclass
from pathlib import Path
from typing import Protocol

import numpy as np

from .audio import TARGET_SAMPLE_RATE

SILERO_WINDOW_SAMPLES = 512
SILERO_FRAME_MS = 32.0
DEFAULT_VAD_THRESHOLD = 0.5
DEFAULT_VAD_MIN_SPEECH_MS = 150
DEFAULT_VAD_MIN_SILENCE_MS = 800
DEFAULT_VAD_PAD_MS = 200


@dataclass(frozen=True)
class SpeechSegment:
    start_ms: int
    end_ms: int

    def to_dict(self) -> dict[str, int]:
        return {"start_ms": self.start_ms, "end_ms": self.end_ms}


class VADRunner(Protocol):
    def detect(self, waveform: np.ndarray, threshold: float = 0.5) -> list[SpeechSegment]: ...
    def iter_detect_stream(
        self, chunk_iter: Iterable[np.ndarray], threshold: float = 0.5
    ) -> Iterator[SpeechSegment]: ...
    def detect_stream(
        self, chunk_iter: Iterable[np.ndarray], threshold: float = 0.5
    ) -> list[SpeechSegment]: ...


class _SegmentStreamAccumulator:
    """Streaming Silero VAD hysteresis state machine yielding finalized segments in O(1) memory.

    Matches upstream Silero VAD / transcribe.cpp v0.6.0 semantics:
    - Filters candidate speech spans by unpadded duration (`> min_speech_ms`) BEFORE applying `pad_ms`,
      so brief noise spikes cannot survive by being inflated by padding.
    - Resets silence tracking (`_temp_end_ms`) only when `prob >= threshold` (not on midband
      probabilities in `[neg_threshold, threshold)`).
    - Applies symmetric gap-splitting padding between adjacent spans when `silence < 2 * pad_ms`.
    """

    def __init__(
        self,
        frame_ms: float = SILERO_FRAME_MS,
        threshold: float = DEFAULT_VAD_THRESHOLD,
        min_speech_ms: int = DEFAULT_VAD_MIN_SPEECH_MS,
        min_silence_ms: int = DEFAULT_VAD_MIN_SILENCE_MS,
        pad_ms: int = DEFAULT_VAD_PAD_MS,
    ) -> None:
        self._frame_ms = float(frame_ms)
        th = float(threshold)
        if not math.isfinite(th):
            th = DEFAULT_VAD_THRESHOLD
        self._threshold = min(0.99, max(0.01, th))
        self._neg_threshold = max(0.01, self._threshold - 0.15)
        self._min_speech_ms = max(0, int(min_speech_ms))
        self._min_silence_ms = max(0, int(min_silence_ms))
        self._pad_ms = max(0, int(pad_ms))

        self._frame_idx = 0
        self._triggered = False
        self._cur_start_ms = 0.0
        self._temp_end_ms: float | None = None
        self._prev_raw: tuple[int, int] | None = None
        self._prev_start_ms = 0

    def _accept_raw(self, raw_s: int, raw_e: int) -> Iterator[SpeechSegment]:
        if raw_e <= raw_s:
            return
        if self._prev_raw is None:
            self._prev_start_ms = max(0, raw_s - self._pad_ms)
            self._prev_raw = (raw_s, raw_e)
            return

        _, prev_e = self._prev_raw
        silence = raw_s - prev_e
        if silence < 2 * self._pad_ms:
            half = max(0, silence // 2)
            prev_end = prev_e + half
            if prev_end > self._prev_start_ms:
                yield SpeechSegment(self._prev_start_ms, prev_end)
            self._prev_start_ms = max(0, raw_s - half)
        else:
            prev_end = prev_e + self._pad_ms
            if prev_end > self._prev_start_ms:
                yield SpeechSegment(self._prev_start_ms, prev_end)
            self._prev_start_ms = max(0, raw_s - self._pad_ms)
        self._prev_raw = (raw_s, raw_e)

    def feed(self, prob: float) -> Iterator[SpeechSegment]:
        cur_ms = self._frame_idx * self._frame_ms
        self._frame_idx += 1

        if not math.isfinite(prob):
            prob = 0.0

        # Speech returns after a pending silence start: reset silence timer.
        if prob >= self._threshold and self._temp_end_ms is not None:
            self._temp_end_ms = None

        # Start of speech.
        if prob >= self._threshold and not self._triggered:
            self._triggered = True
            self._cur_start_ms = cur_ms
            self._temp_end_ms = None
            return

        # Silence while in speech.
        if prob < self._neg_threshold and self._triggered:
            if self._temp_end_ms is None:
                self._temp_end_ms = cur_ms
            if cur_ms - self._temp_end_ms >= self._min_silence_ms:
                raw_s = int(round(self._cur_start_ms))
                raw_e = int(round(self._temp_end_ms))
                self._triggered = False
                self._temp_end_ms = None
                if raw_e - raw_s > self._min_speech_ms:
                    yield from self._accept_raw(raw_s, raw_e)

        # Incrementally emit the buffered previous segment once no future segment can fall within
        # 2 * pad_ms of its unpadded end (preserves exact symmetric padding with O(1) memory).
        if (
            not self._triggered
            and self._prev_raw is not None
            and cur_ms >= self._prev_raw[1] + 2 * self._pad_ms
        ):
            prev_end = self._prev_raw[1] + self._pad_ms
            if prev_end > self._prev_start_ms:
                yield SpeechSegment(self._prev_start_ms, prev_end)
            self._prev_raw = None

    def finalize(self, total_ms: int) -> Iterator[SpeechSegment]:
        if total_ms <= 0 or self._frame_idx == 0:
            self._triggered = False
            self._temp_end_ms = None
            self._prev_raw = None
            return
        if self._triggered:
            raw_s = int(round(self._cur_start_ms))
            raw_e = int(total_ms)
            self._triggered = False
            self._temp_end_ms = None
            if raw_e - raw_s > self._min_speech_ms:
                yield from self._accept_raw(raw_s, raw_e)

        if self._prev_raw is not None:
            _, prev_e = self._prev_raw
            end_ms = min(int(total_ms), prev_e + self._pad_ms)
            start_ms = min(self._prev_start_ms, end_ms)
            self._prev_raw = None
            if end_ms > start_ms:
                yield SpeechSegment(start_ms, end_ms)


def segments_from_frame_probs(
    probs: np.ndarray,
    frame_ms: float,
    total_ms: int,
    threshold: float = DEFAULT_VAD_THRESHOLD,
    min_speech_ms: int = DEFAULT_VAD_MIN_SPEECH_MS,
    min_silence_ms: int = DEFAULT_VAD_MIN_SILENCE_MS,
    pad_ms: int = DEFAULT_VAD_PAD_MS,
) -> list[SpeechSegment]:
    """Convert per-frame speech probabilities into merged speech intervals."""
    if probs.size == 0 or total_ms <= 0:
        return []
    acc = _SegmentStreamAccumulator(
        frame_ms=frame_ms,
        threshold=threshold,
        min_speech_ms=min_speech_ms,
        min_silence_ms=min_silence_ms,
        pad_ms=pad_ms,
    )
    out: list[SpeechSegment] = []
    for p in probs:
        out.extend(acc.feed(float(p)))
    out.extend(acc.finalize(total_ms))
    return out


class EnergyVAD:
    """Pure-NumPy RMS energy VAD (explicitly constructed in tests; never used as silent fallback)."""

    def iter_detect_stream(
        self, chunk_iter: Iterable[np.ndarray], threshold: float = 0.5
    ) -> Iterator[SpeechSegment]:
        win = SILERO_WINDOW_SAMPLES
        rms_thresh = 0.008 * max(0.2, min(2.0, threshold * 2.0))
        scale = threshold / max(rms_thresh, 1e-6)
        acc = _SegmentStreamAccumulator(frame_ms=SILERO_FRAME_MS, threshold=threshold)

        pending = np.empty((0,), dtype=np.float32)
        total_samples = 0

        for block in chunk_iter:
            arr = np.asarray(block, dtype=np.float32).reshape(-1)
            if arr.size == 0:
                continue
            total_samples += int(arr.size)
            if pending.size > 0:
                arr = np.concatenate([pending, arr])
                pending = np.empty((0,), dtype=np.float32)
            n_full = arr.size // win
            if n_full > 0:
                frames = arr[: n_full * win].reshape(n_full, win)
                rms = np.sqrt(np.mean(frames * frames, axis=1) + 1e-12)
                probs = np.clip(rms * scale, 0.0, 1.0)
                for p in probs:
                    yield from acc.feed(float(p))
            rem = arr.size - n_full * win
            if rem > 0:
                pending = arr[n_full * win :].copy()

        if total_samples == 0:
            return
        total_ms = int(round(total_samples * 1000.0 / TARGET_SAMPLE_RATE))
        yield from acc.finalize(total_ms)

    def detect_stream(
        self, chunk_iter: Iterable[np.ndarray], threshold: float = 0.5
    ) -> list[SpeechSegment]:
        return list(self.iter_detect_stream(chunk_iter, threshold=threshold))

    def detect(self, waveform: np.ndarray, threshold: float = 0.5) -> list[SpeechSegment]:
        return self.detect_stream((waveform,), threshold=threshold)


class SileroOnnxVAD:
    """CPU ONNX Runtime Silero VAD supporting v4 and v5 model signatures in O(1) memory."""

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
        by_name = {inp.name: inp for inp in inputs}
        self._input_names = list(by_name.keys())
        self._is_v5 = "state" in by_name
        self._has_sr = "sr" in by_name
        self._sr_rank = 0
        if self._has_sr:
            sr_shape = list(by_name["sr"].shape) if by_name["sr"].shape is not None else []
            self._sr_rank = len(sr_shape)

        state_keys = {"state", "h", "c", "sr"}
        audio_inp = next((inp for inp in inputs if inp.name not in state_keys), inputs[0])
        self._audio_input_name = audio_inp.name
        audio_shape = list(audio_inp.shape) if audio_inp.shape is not None else []
        last_dim = audio_shape[-1] if audio_shape else None
        self._context_size = 64 if (self._is_v5 or last_dim == SILERO_WINDOW_SAMPLES + 64) else 0

        def _concrete_shape(name: str, fallback: tuple[int, ...]) -> tuple[int, ...]:
            inp = by_name.get(name)
            if inp is None or not inp.shape:
                return fallback
            return tuple(d if isinstance(d, int) and d > 0 else 1 for d in inp.shape)

        self._state_shape = _concrete_shape("state", (2, 1, 128))
        self._h_shape = _concrete_shape("h", (2, 1, 64))
        self._c_shape = _concrete_shape("c", (2, 1, 64))

    def iter_detect_stream(
        self, chunk_iter: Iterable[np.ndarray], threshold: float = 0.5
    ) -> Iterator[SpeechSegment]:
        chunk = SILERO_WINDOW_SAMPLES
        context_size = self._context_size
        sr_arr = (
            np.array([TARGET_SAMPLE_RATE], dtype=np.int64)
            if self._sr_rank >= 1
            else np.array(TARGET_SAMPLE_RATE, dtype=np.int64)
        )

        ctx = np.zeros((1, context_size), dtype=np.float32) if context_size > 0 else None
        if self._is_v5:
            state = np.zeros(self._state_shape, dtype=np.float32)
            h = c = None
        else:
            state = None
            h = np.zeros(self._h_shape, dtype=np.float32)
            c = np.zeros(self._c_shape, dtype=np.float32)

        acc = _SegmentStreamAccumulator(frame_ms=SILERO_FRAME_MS, threshold=threshold)
        pending = np.empty((0,), dtype=np.float32)
        total_samples = 0

        def _step(frame_512: np.ndarray) -> float:
            nonlocal state, ctx, h, c
            x = frame_512.reshape(1, chunk)
            if ctx is not None:
                x_in = np.concatenate([ctx, x], axis=1)
                ctx = x[:, -context_size:]
            else:
                x_in = x

            feed: dict[str, np.ndarray] = {self._audio_input_name: x_in}
            if self._has_sr:
                feed["sr"] = sr_arr
            if self._is_v5:
                assert state is not None
                feed["state"] = state
                out, state = self._sess.run(None, feed)
            else:
                assert h is not None and c is not None
                feed["h"] = h
                feed["c"] = c
                out, h, c = self._sess.run(None, feed)
            return float(np.asarray(out).reshape(-1)[0])

        for block in chunk_iter:
            arr = np.asarray(block, dtype=np.float32).reshape(-1)
            if arr.size == 0:
                continue
            total_samples += int(arr.size)
            if pending.size > 0:
                arr = np.concatenate([pending, arr])
                pending = np.empty((0,), dtype=np.float32)
            n_full = arr.size // chunk
            for j in range(n_full):
                yield from acc.feed(_step(arr[j * chunk : (j + 1) * chunk]))
            rem = arr.size - n_full * chunk
            if rem > 0:
                pending = arr[n_full * chunk :].copy()

        if total_samples == 0:
            return
        if pending.size > 0:
            padded = np.pad(pending, (0, chunk - pending.size))
            yield from acc.feed(_step(padded))

        total_ms = int(round(total_samples * 1000.0 / TARGET_SAMPLE_RATE))
        yield from acc.finalize(total_ms)

    def detect_stream(
        self, chunk_iter: Iterable[np.ndarray], threshold: float = 0.5
    ) -> list[SpeechSegment]:
        return list(self.iter_detect_stream(chunk_iter, threshold=threshold))

    def detect(self, waveform: np.ndarray, threshold: float = 0.5) -> list[SpeechSegment]:
        return self.detect_stream((waveform,), threshold=threshold)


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
