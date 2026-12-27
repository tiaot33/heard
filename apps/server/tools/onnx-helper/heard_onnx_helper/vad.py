"""Silero VAD ONNX runner (streaming O(1)-RAM & batch) compatible with heard's vad.silero_bin CLI contract."""

from __future__ import annotations

import math
from collections import deque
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

DEFAULT_NEARFIELD_ABS_DB = -26.0
DEFAULT_NEARFIELD_SNR_DB = 10.0
DEFAULT_NEARFIELD_MIN_LOUD_MS = 400
DEFAULT_NEARFIELD_WINDOW_SEC = 18.0
DEFAULT_NEARFIELD_NOISE_WINDOW_SEC = 45.0

_DB_HIST_MIN = -120.0
_DB_HIST_STEP = 0.5
_DB_HIST_BINS = 241  # [-120.0, 0.0] dBFS inclusive at 0.5 dB resolution
_NOISE_FLOOR_CLAMP_MIN_DB = -90.0


@dataclass(frozen=True)
class SpeechSegment:
    start_ms: int
    end_ms: int

    def to_dict(self) -> dict[str, int]:
        return {"start_ms": self.start_ms, "end_ms": self.end_ms}


@dataclass(frozen=True)
class NearfieldConfig:
    """Dual-threshold local-SNR near-field filter configuration.

    An anchor speech segment requires BOTH:
    - p90_db >= abs_db AND p90_db - local_noise_floor_db >= snr_db
    - sustained duration >= min_loud_ms of frames meeting max(abs_db, noise_floor_db + snr_db)

    Approved anchors open +/- window_sec keep windows; non-anchor segments overlapping
    any keep window are preserved (e.g. softer conversation partners near the wearer).
    """

    abs_db: float = DEFAULT_NEARFIELD_ABS_DB
    snr_db: float = DEFAULT_NEARFIELD_SNR_DB
    min_loud_ms: int = DEFAULT_NEARFIELD_MIN_LOUD_MS
    window_sec: float = DEFAULT_NEARFIELD_WINDOW_SEC
    noise_window_sec: float = DEFAULT_NEARFIELD_NOISE_WINDOW_SEC

    def normalized(self) -> NearfieldConfig:
        abs_db = float(self.abs_db)
        if not math.isfinite(abs_db):
            abs_db = DEFAULT_NEARFIELD_ABS_DB
        abs_db = max(-90.0, min(0.0, abs_db))

        snr_db = float(self.snr_db)
        if not math.isfinite(snr_db) or snr_db < 0.0:
            snr_db = DEFAULT_NEARFIELD_SNR_DB
        snr_db = min(60.0, snr_db)

        min_loud_ms = max(0, int(self.min_loud_ms))

        window_sec = float(self.window_sec)
        if not math.isfinite(window_sec) or window_sec < 0.0:
            window_sec = DEFAULT_NEARFIELD_WINDOW_SEC

        noise_window_sec = float(self.noise_window_sec)
        if not math.isfinite(noise_window_sec) or noise_window_sec <= 0.0:
            noise_window_sec = DEFAULT_NEARFIELD_NOISE_WINDOW_SEC
        noise_window_sec = max(1.0, min(600.0, noise_window_sec))

        return NearfieldConfig(
            abs_db=abs_db,
            snr_db=snr_db,
            min_loud_ms=min_loud_ms,
            window_sec=window_sec,
            noise_window_sec=noise_window_sec,
        )


@dataclass(frozen=True)
class NearfieldVADResult:
    segments: list[SpeechSegment]
    nearfield_windows: list[SpeechSegment]


def _frame_rms_db(frame: np.ndarray) -> float:
    n = int(frame.size)
    if n == 0:
        return _DB_HIST_MIN
    mean_sq = float(np.dot(frame, frame)) / n
    if not math.isfinite(mean_sq) or mean_sq <= 1e-12:
        return _DB_HIST_MIN
    db = 10.0 * math.log10(mean_sq)
    return max(_DB_HIST_MIN, min(0.0, db))


def _db_to_bin(db: float) -> int:
    if not math.isfinite(db):
        return 0
    idx = int(round((db - _DB_HIST_MIN) / _DB_HIST_STEP))
    if idx < 0:
        return 0
    if idx >= _DB_HIST_BINS:
        return _DB_HIST_BINS - 1
    return idx


def _bin_to_db(idx: int) -> float:
    return _DB_HIST_MIN + idx * _DB_HIST_STEP


def _hist_percentile(hist: list[int], total: int, pct: float) -> float:
    if total <= 0:
        return _DB_HIST_MIN
    target = max(1, int(math.ceil(total * pct / 100.0)))
    acc = 0
    for idx, cnt in enumerate(hist):
        acc += cnt
        if acc >= target:
            return _bin_to_db(idx)
    return 0.0


def _hist_count_ge_db(hist: list[int], thresh_db: float) -> int:
    if not math.isfinite(thresh_db):
        return 0
    # Use ceiling to the nearest 0.5 dB bin with a tiny epsilon so exact bin hits count.
    start_bin = int(math.ceil((thresh_db - _DB_HIST_MIN - 1e-9) / _DB_HIST_STEP))
    if start_bin <= 0:
        return sum(hist)
    if start_bin >= _DB_HIST_BINS:
        return 0
    return sum(hist[start_bin:])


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
        track_energy: bool = False,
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
        self._track_energy = bool(track_energy)

        self._frame_idx = 0
        self._triggered = False
        self._cur_start_ms = 0.0
        self._temp_end_ms: float | None = None
        self._prev_raw: tuple[int, int] | None = None
        self._prev_start_ms = 0

        self._cur_hist: list[int] | None = None
        self._cur_hist_count = 0
        self._sil_hist: list[int] | None = None
        self._sil_hist_count = 0
        self._prev_hist: list[int] | None = None
        self._prev_hist_count = 0
        self.last_emitted_hists: list[tuple[list[int], int]] = []

    def _reset_active_hist(self) -> None:
        self._cur_hist = None
        self._cur_hist_count = 0
        self._sil_hist = None
        self._sil_hist_count = 0

    def _emit_segment(
        self, start_ms: int, end_ms: int, hist: list[int] | None, count: int
    ) -> Iterator[SpeechSegment]:
        if end_ms > start_ms:
            if self._track_energy:
                self.last_emitted_hists.append((hist if hist is not None else [0] * _DB_HIST_BINS, count))
            yield SpeechSegment(start_ms, end_ms)

    def _accept_raw(
        self, raw_s: int, raw_e: int, hist: list[int] | None, count: int
    ) -> Iterator[SpeechSegment]:
        if raw_e <= raw_s:
            return
        if self._prev_raw is None:
            self._prev_start_ms = max(0, raw_s - self._pad_ms)
            self._prev_raw = (raw_s, raw_e)
            self._prev_hist = hist
            self._prev_hist_count = count
            return

        _, prev_e = self._prev_raw
        silence = raw_s - prev_e
        if silence < 2 * self._pad_ms:
            half = max(0, silence // 2)
            prev_end = prev_e + half
            yield from self._emit_segment(self._prev_start_ms, prev_end, self._prev_hist, self._prev_hist_count)
            self._prev_start_ms = max(0, raw_s - half)
        else:
            prev_end = prev_e + self._pad_ms
            yield from self._emit_segment(self._prev_start_ms, prev_end, self._prev_hist, self._prev_hist_count)
            self._prev_start_ms = max(0, raw_s - self._pad_ms)
        self._prev_raw = (raw_s, raw_e)
        self._prev_hist = hist
        self._prev_hist_count = count

    def feed(self, prob: float, frame_db_bin: int | None = None) -> Iterator[SpeechSegment]:
        cur_ms = self._frame_idx * self._frame_ms
        self._frame_idx += 1

        if not math.isfinite(prob):
            prob = 0.0

        # Speech returns after a pending silence start: reset silence timer.
        if prob >= self._threshold and self._temp_end_ms is not None:
            self._temp_end_ms = None
            if self._track_energy and self._sil_hist is not None and self._sil_hist_count > 0:
                if self._cur_hist is None:
                    self._cur_hist = [0] * _DB_HIST_BINS
                for i, c in enumerate(self._sil_hist):
                    if c:
                        self._cur_hist[i] += c
                self._cur_hist_count += self._sil_hist_count
                self._sil_hist = None
                self._sil_hist_count = 0

        # Start of speech.
        if prob >= self._threshold and not self._triggered:
            self._triggered = True
            self._cur_start_ms = cur_ms
            self._temp_end_ms = None
            if self._track_energy:
                self._cur_hist = [0] * _DB_HIST_BINS
                self._cur_hist_count = 0
                self._sil_hist = None
                self._sil_hist_count = 0
                if frame_db_bin is not None:
                    self._cur_hist[frame_db_bin] += 1
                    self._cur_hist_count += 1
            return

        # Record energy for frames inside an active candidate speech segment.
        if self._triggered and self._track_energy and frame_db_bin is not None:
            if prob < self._neg_threshold or self._temp_end_ms is not None:
                if self._sil_hist is None:
                    self._sil_hist = [0] * _DB_HIST_BINS
                self._sil_hist[frame_db_bin] += 1
                self._sil_hist_count += 1
            else:
                if self._cur_hist is None:
                    self._cur_hist = [0] * _DB_HIST_BINS
                self._cur_hist[frame_db_bin] += 1
                self._cur_hist_count += 1

        # Silence while in speech.
        if prob < self._neg_threshold and self._triggered:
            if self._temp_end_ms is None:
                self._temp_end_ms = cur_ms
            if cur_ms - self._temp_end_ms >= self._min_silence_ms:
                raw_s = int(round(self._cur_start_ms))
                raw_e = int(round(self._temp_end_ms))
                seg_hist = self._cur_hist
                seg_count = self._cur_hist_count
                self._triggered = False
                self._temp_end_ms = None
                self._reset_active_hist()
                if raw_e - raw_s > self._min_speech_ms:
                    yield from self._accept_raw(raw_s, raw_e, seg_hist, seg_count)

        # Incrementally emit the buffered previous segment once no future segment can fall within
        # 2 * pad_ms of its unpadded end (preserves exact symmetric padding with O(1) memory).
        if (
            not self._triggered
            and self._prev_raw is not None
            and cur_ms >= self._prev_raw[1] + 2 * self._pad_ms
        ):
            prev_end = self._prev_raw[1] + self._pad_ms
            prev_hist = self._prev_hist
            prev_count = self._prev_hist_count
            self._prev_raw = None
            self._prev_hist = None
            self._prev_hist_count = 0
            yield from self._emit_segment(self._prev_start_ms, prev_end, prev_hist, prev_count)

    def finalize(self, total_ms: int) -> Iterator[SpeechSegment]:
        if total_ms <= 0 or self._frame_idx == 0:
            self._triggered = False
            self._temp_end_ms = None
            self._prev_raw = None
            self._prev_hist = None
            self._prev_hist_count = 0
            self._reset_active_hist()
            return
        if self._triggered:
            raw_s = int(round(self._cur_start_ms))
            raw_e = int(total_ms)
            seg_hist = self._cur_hist
            seg_count = self._cur_hist_count
            self._triggered = False
            self._temp_end_ms = None
            self._reset_active_hist()
            if raw_e - raw_s > self._min_speech_ms:
                yield from self._accept_raw(raw_s, raw_e, seg_hist, seg_count)

        if self._prev_raw is not None:
            _, prev_e = self._prev_raw
            end_ms = min(int(total_ms), prev_e + self._pad_ms)
            start_ms = min(self._prev_start_ms, end_ms)
            prev_hist = self._prev_hist
            prev_count = self._prev_hist_count
            self._prev_raw = None
            self._prev_hist = None
            self._prev_hist_count = 0
            yield from self._emit_segment(start_ms, end_ms, prev_hist, prev_count)


@dataclass
class _PendingNearfieldSeg:
    seg: SpeechSegment
    mid_ms: float
    hist: list[int]
    count: int


class _NearfieldStreamFilter:
    """Streaming O(1)-memory local-noise-floor relative-SNR near-field filter.

    Deliberate bound: tracks frame RMS dB in a fixed 0.5 dB histogram (241 bins) over a
    bounded sliding noise window (`noise_window_sec`, default 45s) and buffers only
    segments within the centered lookahead (`noise_window_sec/2`) plus backward anchor
    propagation window (`window_sec`, default 18s). Re-evaluate only if sub-0.5 dB
    resolution is ever needed.
    """

    def __init__(
        self,
        acc: _SegmentStreamAccumulator,
        cfg: NearfieldConfig,
        frame_ms: float = SILERO_FRAME_MS,
    ) -> None:
        self._acc = acc
        self._cfg = cfg.normalized()
        self._frame_ms = float(frame_ms)
        self._window_ms = int(round(self._cfg.window_sec * 1000.0))
        self._noise_window_ms = self._cfg.noise_window_sec * 1000.0
        self._half_noise_ms = self._noise_window_ms * 0.5
        self._noise_cap = max(1, int(round(self._noise_window_ms / self._frame_ms)))

        self._noise_ring: deque[int] = deque()
        self._noise_hist = [0] * _DB_HIST_BINS
        self._noise_total = 0

        self._unevaluated: deque[_PendingNearfieldSeg] = deque()
        self._awaiting: deque[SpeechSegment] = deque()
        self._anchor_windows: list[SpeechSegment] = []
        self._win_cursor = 0

    @property
    def nearfield_windows(self) -> list[SpeechSegment]:
        return list(self._anchor_windows)

    def _current_noise_floor_db(self) -> float:
        p20 = _hist_percentile(self._noise_hist, self._noise_total, 20.0)
        return max(_NOISE_FLOOR_CLAMP_MIN_DB, p20)

    def _add_anchor_window(self, start_ms: int, end_ms: int) -> None:
        w_start = max(0, start_ms - self._window_ms)
        w_end = max(w_start, end_ms + self._window_ms)
        if not self._anchor_windows:
            self._anchor_windows.append(SpeechSegment(w_start, w_end))
            return
        last = self._anchor_windows[-1]
        if w_start <= last.end_ms:
            if w_end > last.end_ms:
                self._anchor_windows[-1] = SpeechSegment(last.start_ms, w_end)
        else:
            self._anchor_windows.append(SpeechSegment(w_start, w_end))

    def _evaluate_pending(self, ps: _PendingNearfieldSeg) -> None:
        noise_floor_db = self._current_noise_floor_db()
        eff_thresh = max(self._cfg.abs_db, noise_floor_db + self._cfg.snr_db)
        p90_db = _hist_percentile(ps.hist, ps.count, 90.0)
        loud_ms = _hist_count_ge_db(ps.hist, eff_thresh) * self._frame_ms
        if ps.count > 0 and p90_db >= eff_thresh and loud_ms >= self._cfg.min_loud_ms:
            self._add_anchor_window(ps.seg.start_ms, ps.seg.end_ms)
        self._awaiting.append(ps.seg)

    def _overlaps_anchor_window(self, seg: SpeechSegment) -> bool:
        wins = self._anchor_windows
        while self._win_cursor < len(wins) and wins[self._win_cursor].end_ms < seg.start_ms:
            self._win_cursor += 1
        if self._win_cursor < len(wins):
            w = wins[self._win_cursor]
            if w.start_ms <= seg.end_ms and seg.start_ms <= w.end_ms:
                return True
        return False

    def _earliest_unevaluated_start_ms(self, cur_ms: float) -> int:
        if self._unevaluated:
            return self._unevaluated[0].seg.start_ms
        if self._acc._prev_raw is not None:
            return self._acc._prev_start_ms
        if self._acc._triggered:
            return max(0, int(round(self._acc._cur_start_ms)) - self._acc._pad_ms)
        return max(0, int(round(cur_ms)) - self._acc._pad_ms)

    def _flush_decided(self, cur_ms: float) -> Iterator[SpeechSegment]:
        cutoff_ms = self._earliest_unevaluated_start_ms(cur_ms) - self._window_ms
        while self._awaiting and self._awaiting[0].end_ms < cutoff_ms:
            seg = self._awaiting.popleft()
            if self._overlaps_anchor_window(seg):
                yield seg

    def _drain_acc_emitted(self, emitted: Iterable[SpeechSegment]) -> None:
        hists = self._acc.last_emitted_hists
        for seg in emitted:
            hist, cnt = hists.pop(0) if hists else ([0] * _DB_HIST_BINS, 0)
            self._unevaluated.append(
                _PendingNearfieldSeg(
                    seg=seg,
                    mid_ms=0.5 * (seg.start_ms + seg.end_ms),
                    hist=hist,
                    count=cnt,
                )
            )

    def feed_frame(self, prob: float, frame_db: float) -> Iterator[SpeechSegment]:
        b = _db_to_bin(frame_db)
        if len(self._noise_ring) >= self._noise_cap:
            old_b = self._noise_ring.popleft()
            self._noise_hist[old_b] -= 1
            self._noise_total -= 1
        self._noise_ring.append(b)
        self._noise_hist[b] += 1
        self._noise_total += 1

        cur_ms = self._acc._frame_idx * self._frame_ms
        self._drain_acc_emitted(self._acc.feed(prob, frame_db_bin=b))

        center_ms = cur_ms - self._half_noise_ms
        while self._unevaluated and self._unevaluated[0].mid_ms <= center_ms:
            self._evaluate_pending(self._unevaluated.popleft())

        yield from self._flush_decided(cur_ms)

    def finalize(self, total_ms: int) -> Iterator[SpeechSegment]:
        self._drain_acc_emitted(self._acc.finalize(total_ms))
        while self._unevaluated:
            self._evaluate_pending(self._unevaluated.popleft())

        if total_ms > 0 and self._anchor_windows:
            clamped: list[SpeechSegment] = []
            for w in self._anchor_windows:
                s = max(0, min(total_ms, w.start_ms))
                e = max(s, min(total_ms, w.end_ms))
                if e <= s:
                    continue
                if clamped and s <= clamped[-1].end_ms:
                    clamped[-1] = SpeechSegment(clamped[-1].start_ms, max(clamped[-1].end_ms, e))
                else:
                    clamped.append(SpeechSegment(s, e))
            self._anchor_windows = clamped
            self._win_cursor = 0

        while self._awaiting:
            seg = self._awaiting.popleft()
            if self._overlaps_anchor_window(seg):
                yield seg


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


def segments_from_frame_probs_nearfield(
    probs: np.ndarray,
    frame_dbs: np.ndarray,
    frame_ms: float,
    total_ms: int,
    nearfield: NearfieldConfig | None = None,
    threshold: float = DEFAULT_VAD_THRESHOLD,
    min_speech_ms: int = DEFAULT_VAD_MIN_SPEECH_MS,
    min_silence_ms: int = DEFAULT_VAD_MIN_SILENCE_MS,
    pad_ms: int = DEFAULT_VAD_PAD_MS,
) -> NearfieldVADResult:
    """Convert per-frame speech probabilities and RMS dB values into near-field filtered segments."""
    if probs.size == 0 or total_ms <= 0:
        return NearfieldVADResult(segments=[], nearfield_windows=[])
    nf_cfg = (nearfield or NearfieldConfig()).normalized()
    acc = _SegmentStreamAccumulator(
        frame_ms=frame_ms,
        threshold=threshold,
        min_speech_ms=min_speech_ms,
        min_silence_ms=min_silence_ms,
        pad_ms=pad_ms,
        track_energy=True,
    )
    nf = _NearfieldStreamFilter(acc, nf_cfg, frame_ms=frame_ms)
    out: list[SpeechSegment] = []
    n = min(int(probs.size), int(frame_dbs.size))
    for i in range(n):
        out.extend(nf.feed_frame(float(probs[i]), float(frame_dbs[i])))
    out.extend(nf.finalize(total_ms))
    return NearfieldVADResult(segments=out, nearfield_windows=nf.nearfield_windows)


class EnergyVAD:
    """Pure-NumPy RMS energy VAD (explicitly constructed in tests; never used as silent fallback)."""

    def iter_detect_stream(
        self,
        chunk_iter: Iterable[np.ndarray],
        threshold: float = 0.5,
        nearfield: NearfieldConfig | None = None,
        nearfield_windows_out: list[SpeechSegment] | None = None,
    ) -> Iterator[SpeechSegment]:
        win = SILERO_WINDOW_SAMPLES
        rms_thresh = 0.008 * max(0.2, min(2.0, threshold * 2.0))
        scale = threshold / max(rms_thresh, 1e-6)
        acc = _SegmentStreamAccumulator(
            frame_ms=SILERO_FRAME_MS,
            threshold=threshold,
            track_energy=nearfield is not None,
        )
        nf = _NearfieldStreamFilter(acc, nearfield, frame_ms=SILERO_FRAME_MS) if nearfield is not None else None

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
                mean_sq = np.mean(frames * frames, axis=1)
                rms = np.sqrt(mean_sq + 1e-12)
                probs = np.clip(rms * scale, 0.0, 1.0)
                if nf is not None:
                    dbs = np.clip(10.0 * np.log10(np.maximum(mean_sq, 1e-12)), _DB_HIST_MIN, 0.0)
                    for p, db in zip(probs, dbs):
                        yield from nf.feed_frame(float(p), float(db))
                else:
                    for p in probs:
                        yield from acc.feed(float(p))
            rem = arr.size - n_full * win
            if rem > 0:
                pending = arr[n_full * win :].copy()

        if total_samples == 0:
            if nf is not None and nearfield_windows_out is not None:
                nearfield_windows_out.clear()
            return
        total_ms = int(round(total_samples * 1000.0 / TARGET_SAMPLE_RATE))
        if nf is not None:
            yield from nf.finalize(total_ms)
            if nearfield_windows_out is not None:
                nearfield_windows_out[:] = nf.nearfield_windows
        else:
            yield from acc.finalize(total_ms)

    def detect_stream(
        self,
        chunk_iter: Iterable[np.ndarray],
        threshold: float = 0.5,
        nearfield: NearfieldConfig | None = None,
    ) -> list[SpeechSegment]:
        return list(self.iter_detect_stream(chunk_iter, threshold=threshold, nearfield=nearfield))

    def detect_stream_with_nearfield(
        self,
        chunk_iter: Iterable[np.ndarray],
        threshold: float = 0.5,
        nearfield: NearfieldConfig | None = None,
    ) -> NearfieldVADResult:
        nf_cfg = (nearfield or NearfieldConfig()).normalized()
        windows: list[SpeechSegment] = []
        segs = list(
            self.iter_detect_stream(
                chunk_iter,
                threshold=threshold,
                nearfield=nf_cfg,
                nearfield_windows_out=windows,
            )
        )
        return NearfieldVADResult(segments=segs, nearfield_windows=windows)

    def detect(
        self,
        waveform: np.ndarray,
        threshold: float = 0.5,
        nearfield: NearfieldConfig | None = None,
    ) -> list[SpeechSegment]:
        return self.detect_stream((waveform,), threshold=threshold, nearfield=nearfield)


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
        self,
        chunk_iter: Iterable[np.ndarray],
        threshold: float = 0.5,
        nearfield: NearfieldConfig | None = None,
        nearfield_windows_out: list[SpeechSegment] | None = None,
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

        acc = _SegmentStreamAccumulator(
            frame_ms=SILERO_FRAME_MS,
            threshold=threshold,
            track_energy=nearfield is not None,
        )
        nf = _NearfieldStreamFilter(acc, nearfield, frame_ms=SILERO_FRAME_MS) if nearfield is not None else None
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
                frame = arr[j * chunk : (j + 1) * chunk]
                prob = _step(frame)
                if nf is not None:
                    yield from nf.feed_frame(prob, _frame_rms_db(frame))
                else:
                    yield from acc.feed(prob)
            rem = arr.size - n_full * chunk
            if rem > 0:
                pending = arr[n_full * chunk :].copy()

        if total_samples == 0:
            if nf is not None and nearfield_windows_out is not None:
                nearfield_windows_out.clear()
            return
        if pending.size > 0:
            padded = np.pad(pending, (0, chunk - pending.size))
            prob = _step(padded)
            if nf is not None:
                yield from nf.feed_frame(prob, _frame_rms_db(pending))
            else:
                yield from acc.feed(prob)

        total_ms = int(round(total_samples * 1000.0 / TARGET_SAMPLE_RATE))
        if nf is not None:
            yield from nf.finalize(total_ms)
            if nearfield_windows_out is not None:
                nearfield_windows_out[:] = nf.nearfield_windows
        else:
            yield from acc.finalize(total_ms)

    def detect_stream(
        self,
        chunk_iter: Iterable[np.ndarray],
        threshold: float = 0.5,
        nearfield: NearfieldConfig | None = None,
    ) -> list[SpeechSegment]:
        return list(self.iter_detect_stream(chunk_iter, threshold=threshold, nearfield=nearfield))

    def detect_stream_with_nearfield(
        self,
        chunk_iter: Iterable[np.ndarray],
        threshold: float = 0.5,
        nearfield: NearfieldConfig | None = None,
    ) -> NearfieldVADResult:
        nf_cfg = (nearfield or NearfieldConfig()).normalized()
        windows: list[SpeechSegment] = []
        segs = list(
            self.iter_detect_stream(
                chunk_iter,
                threshold=threshold,
                nearfield=nf_cfg,
                nearfield_windows_out=windows,
            )
        )
        return NearfieldVADResult(segments=segs, nearfield_windows=windows)

    def detect(
        self,
        waveform: np.ndarray,
        threshold: float = 0.5,
        nearfield: NearfieldConfig | None = None,
    ) -> list[SpeechSegment]:
        return self.detect_stream((waveform,), threshold=threshold, nearfield=nearfield)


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
