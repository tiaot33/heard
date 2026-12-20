"""Silero VAD ONNX runner (streaming O(1)-RAM & batch) compatible with heard's vad.silero_bin CLI contract."""

from __future__ import annotations

from collections import deque
from collections.abc import Iterable, Iterator
from dataclasses import dataclass
from pathlib import Path
from typing import Protocol

import numpy as np

from .audio import TARGET_SAMPLE_RATE

SILERO_WINDOW_SAMPLES = 512
SILERO_FRAME_MS = 32.0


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
    """Streaming hysteresis state machine yielding finalized segments in O(1) memory."""

    def __init__(
        self,
        frame_ms: float = SILERO_FRAME_MS,
        threshold: float = 0.5,
        min_speech_ms: int = 250,
        min_silence_ms: int = 300,
        pad_ms: int = 60,
    ) -> None:
        self._frame_ms = float(frame_ms)
        self._threshold = float(threshold)
        self._neg_threshold = max(0.05, self._threshold - 0.15)
        self._min_speech_ms = int(min_speech_ms)
        self._min_silence_frames = max(1, int(round(min_silence_ms / self._frame_ms)))
        self._pad_ms = int(pad_ms)

        self._frame_idx = 0
        self._triggered = False
        self._start_frame = 0
        self._silence_run = 0
        self._pending: deque[tuple[int, int]] = deque()
        self._tail: SpeechSegment | None = None

    def _merge_one(self, s_ms: int, e_ms: int) -> SpeechSegment | None:
        if e_ms - s_ms < self._min_speech_ms:
            return None
        if self._tail is None:
            self._tail = SpeechSegment(s_ms, e_ms)
            return None
        if s_ms <= self._tail.end_ms:
            self._tail = SpeechSegment(self._tail.start_ms, max(self._tail.end_ms, e_ms))
            return None
        emitted = self._tail
        self._tail = SpeechSegment(s_ms, e_ms)
        return emitted

    def _flush_confirmed(self, guaranteed_ms: int) -> Iterator[SpeechSegment]:
        while self._pending and self._pending[0][1] <= guaranteed_ms:
            s_ms, raw_e_ms = self._pending.popleft()
            emitted = self._merge_one(s_ms, raw_e_ms)
            if emitted is not None:
                yield emitted

    def feed(self, prob: float) -> Iterator[SpeechSegment]:
        i = self._frame_idx
        self._frame_idx += 1

        if not self._triggered:
            if prob >= self._threshold:
                self._triggered = True
                self._start_frame = i
                self._silence_run = 0
            elif self._pending:
                yield from self._flush_confirmed(int(i * self._frame_ms))
        else:
            if prob < self._neg_threshold:
                self._silence_run += 1
                if self._silence_run >= self._min_silence_frames:
                    end_frame = i - self._silence_run + 1
                    s_ms = max(0, int(round(self._start_frame * self._frame_ms)) - self._pad_ms)
                    raw_e_ms = int(round(end_frame * self._frame_ms)) + self._pad_ms
                    self._pending.append((s_ms, raw_e_ms))
                    self._triggered = False
                    self._silence_run = 0
                    yield from self._flush_confirmed(int(i * self._frame_ms))
            else:
                self._silence_run = 0

    def finalize(self, total_ms: int) -> Iterator[SpeechSegment]:
        if total_ms <= 0 or self._frame_idx == 0:
            self._pending.clear()
            self._tail = None
            return
        if self._triggered:
            s_ms = max(0, int(round(self._start_frame * self._frame_ms)) - self._pad_ms)
            self._pending.append((s_ms, total_ms))
            self._triggered = False

        while self._pending:
            s_ms, raw_e_ms = self._pending.popleft()
            e_ms = min(total_ms, raw_e_ms)
            emitted = self._merge_one(s_ms, e_ms)
            if emitted is not None:
                yield emitted

        if self._tail is not None:
            emitted = self._tail
            self._tail = None
            yield emitted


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
    """Single-threaded ONNX Runtime Silero VAD supporting v4 and v5 model signatures in O(1) memory."""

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
