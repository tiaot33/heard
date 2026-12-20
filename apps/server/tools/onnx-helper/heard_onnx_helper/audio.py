"""Audio decoding (16 kHz mono float32, batch & streaming) and log-Mel filterbank extraction in pure NumPy."""

from __future__ import annotations

import io
import math
import subprocess
import tempfile
import threading
import wave
from collections.abc import Iterator
from pathlib import Path

import numpy as np

TARGET_SAMPLE_RATE = 16000
DEFAULT_STREAM_CHUNK_SAMPLES = 512 * 128  # 65,536 samples (~4.1 s, 256 KiB float32)
_MAX_FFMPEG_STDERR_BYTES = 8192
_SAFE_AUDIO_SUFFIXES = frozenset({".wav", ".ogg", ".opus", ".webm", ".m4a", ".mp4", ".mp3", ".flac", ".aac"})


class AudioInvalidError(ValueError):
    """Raised when input audio is empty, corrupt, or cannot be decoded."""


class AudioTooLongError(AudioInvalidError):
    """Raised when decoded PCM audio exceeds the configured sample budget."""


def safe_audio_suffix(filename: str) -> str:
    suffix = Path(filename).suffix.lower() if filename else ""
    return suffix if suffix in _SAFE_AUDIO_SUFFIXES else ".bin"


def _drain_stream_bounded(stream: io.BufferedReader | None, out: bytearray, limit: int) -> None:
    if stream is None:
        return
    try:
        while True:
            chunk = stream.read(4096)
            if not chunk:
                break
            remain = limit - len(out)
            if remain > 0:
                out.extend(chunk[:remain])
    finally:
        try:
            stream.close()
        except OSError:
            pass


def iter_audio_16k_mono_chunks(
    audio_path: str | Path,
    chunk_samples: int = DEFAULT_STREAM_CHUNK_SAMPLES,
    ffmpeg_bin: str = "ffmpeg",
    max_samples: int = 0,
) -> Iterator[np.ndarray]:
    """Stream any audio file as fixed-size 16 kHz mono float32 chunks in [-1.0, 1.0] with O(1) memory."""
    path = Path(audio_path)
    if not path.is_file():
        raise FileNotFoundError(f"audio file not found: {path}")

    limit = max(0, int(max_samples))
    block_samples = max(512, int(chunk_samples))
    if limit > 0:
        block_samples = min(block_samples, max(512, limit + 1))
    emitted_samples = 0

    if path.suffix.lower() == ".wav":
        try:
            with wave.open(str(path), "rb") as wf:
                sr = wf.getframerate()
                ch = wf.getnchannels()
                sw = wf.getsampwidth()
                if sr == TARGET_SAMPLE_RATE and ch == 1 and sw == 2:
                    if limit > 0 and wf.getnframes() > limit:
                        raise AudioTooLongError(
                            f"decoded audio exceeds maximum allowed {limit} samples"
                        )
                    while True:
                        raw = wf.readframes(block_samples)
                        if not raw:
                            break
                        if len(raw) % 2 != 0:
                            raise AudioInvalidError("truncated 16-bit PCM WAV data")
                        n_samples = len(raw) // 2
                        if limit > 0 and emitted_samples + n_samples > limit:
                            raise AudioTooLongError(
                                f"decoded audio exceeds maximum allowed {limit} samples"
                            )
                        emitted_samples += n_samples
                        yield np.frombuffer(raw, dtype="<i2").astype(np.float32) / 32768.0
                    return
        except EOFError as exc:
            raise AudioInvalidError(f"truncated WAV audio: {exc}") from exc
        except wave.Error:
            pass

    cmd = [
        ffmpeg_bin,
        "-hide_banner",
        "-loglevel",
        "error",
        "-nostdin",
        "-i",
        str(path),
        "-vn",
        "-ac",
        "1",
        "-ar",
        str(TARGET_SAMPLE_RATE),
        "-f",
        "f32le",
        "-",
    ]
    proc = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    stderr_buf = bytearray()
    stderr_thread = threading.Thread(
        target=_drain_stream_bounded,
        args=(proc.stderr, stderr_buf, _MAX_FFMPEG_STDERR_BYTES),
        daemon=True,
    )
    stderr_thread.start()

    bytes_per_chunk = block_samples * 4
    remainder = b""
    completed_eof = False
    try:
        assert proc.stdout is not None
        while True:
            data = proc.stdout.read(bytes_per_chunk)
            if not data:
                completed_eof = True
                break
            if remainder:
                data = remainder + data
            aligned = (len(data) // 4) * 4
            remainder = data[aligned:]
            if aligned > 0:
                n_samples = aligned // 4
                if limit > 0 and emitted_samples + n_samples > limit:
                    raise AudioTooLongError(
                        f"decoded audio exceeds maximum allowed {limit} samples"
                    )
                arr = np.frombuffer(data[:aligned], dtype="<f4").copy()
                np.clip(arr, -1.0, 1.0, out=arr)
                emitted_samples += n_samples
                yield arr
    finally:
        if proc.stdout is not None:
            try:
                proc.stdout.close()
            except OSError:
                pass
        if not completed_eof and proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=2.0)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
        else:
            proc.wait()
        stderr_thread.join(timeout=2.0)

    if completed_eof and proc.returncode != 0:
        err = stderr_buf.decode("utf-8", errors="replace").strip()
        if proc.returncode < 0:
            raise RuntimeError(f"ffmpeg terminated by signal {-proc.returncode}: {err}")
        raise AudioInvalidError(f"ffmpeg decode failed ({proc.returncode}): {err}")


def load_audio_16k_mono(
    audio_path: str | Path,
    ffmpeg_bin: str = "ffmpeg",
    max_samples: int = 0,
    chunk_samples: int = DEFAULT_STREAM_CHUNK_SAMPLES,
) -> np.ndarray:
    """Decode an audio file into a 16 kHz mono float32 array in [-1.0, 1.0]."""
    limit = max(0, int(max_samples))
    chunks: list[np.ndarray] = []
    total = 0
    for chunk in iter_audio_16k_mono_chunks(
        audio_path,
        chunk_samples=chunk_samples,
        ffmpeg_bin=ffmpeg_bin,
        max_samples=limit,
    ):
        total += int(chunk.size)
        if limit > 0 and total > limit:
            raise AudioTooLongError(f"decoded audio exceeds maximum allowed {limit} samples")
        chunks.append(chunk)
    if not chunks:
        return np.zeros((0,), dtype=np.float32)
    if len(chunks) == 1:
        return chunks[0]
    return np.concatenate(chunks)


def decode_audio_bytes_16k_mono(
    data: bytes,
    filename: str = "",
    ffmpeg_bin: str = "ffmpeg",
    max_samples: int = 0,
    chunk_samples: int = DEFAULT_STREAM_CHUNK_SAMPLES,
) -> np.ndarray:
    """Decode in-memory audio bytes into 16 kHz mono float32 samples without requiring shared file paths."""
    if not data:
        raise AudioInvalidError("audio payload is empty")

    limit = max(0, int(max_samples))
    block_samples = max(512, int(chunk_samples))
    if limit > 0:
        block_samples = min(block_samples, max(512, limit + 1))

    if len(data) >= 12 and data[:4] == b"RIFF" and data[8:12] == b"WAVE":
        try:
            with wave.open(io.BytesIO(data), "rb") as wf:
                sr = wf.getframerate()
                ch = wf.getnchannels()
                sw = wf.getsampwidth()
                if sr == TARGET_SAMPLE_RATE and ch == 1 and sw == 2:
                    if limit > 0 and wf.getnframes() > limit:
                        raise AudioTooLongError(
                            f"decoded audio exceeds maximum allowed {limit} samples"
                        )
                    chunks: list[np.ndarray] = []
                    total = 0
                    while True:
                        raw = wf.readframes(block_samples)
                        if not raw:
                            break
                        if len(raw) % 2 != 0:
                            raise AudioInvalidError("truncated 16-bit PCM WAV data")
                        n_samples = len(raw) // 2
                        if limit > 0 and total + n_samples > limit:
                            raise AudioTooLongError(
                                f"decoded audio exceeds maximum allowed {limit} samples"
                            )
                        total += n_samples
                        chunks.append(np.frombuffer(raw, dtype="<i2").astype(np.float32) / 32768.0)
                    if not chunks:
                        return np.zeros((0,), dtype=np.float32)
                    if len(chunks) == 1:
                        return chunks[0]
                    return np.concatenate(chunks)
        except EOFError as exc:
            raise AudioInvalidError(f"truncated WAV audio: {exc}") from exc
        except wave.Error:
            pass

    suffix = safe_audio_suffix(filename)

    tmp_path: Path | None = None
    try:
        tf = tempfile.NamedTemporaryFile(prefix="heard-vp-bytes-", suffix=suffix, delete=False)
        tmp_path = Path(tf.name)
        with tf:
            tf.write(data)
        return load_audio_16k_mono(
            tmp_path,
            ffmpeg_bin=ffmpeg_bin,
            max_samples=limit,
            chunk_samples=chunk_samples,
        )
    finally:
        if tmp_path is not None:
            try:
                tmp_path.unlink(missing_ok=True)
            except OSError:
                pass


def _hz_to_mel(hz: np.ndarray | float) -> np.ndarray:
    return 2595.0 * np.log10(1.0 + np.asarray(hz, dtype=np.float64) / 700.0)


def _mel_to_hz(mel: np.ndarray) -> np.ndarray:
    return 700.0 * (10.0 ** (mel / 2595.0) - 1.0)


def _mel_filterbank(
    sample_rate: int = TARGET_SAMPLE_RATE,
    n_fft: int = 512,
    n_mels: int = 80,
    fmin: float = 20.0,
    fmax: float = 7600.0,
) -> np.ndarray:
    mel_pts = np.linspace(_hz_to_mel(fmin), _hz_to_mel(fmax), n_mels + 2)
    hz_pts = _mel_to_hz(mel_pts)
    bins = np.floor((n_fft + 1) * hz_pts / sample_rate).astype(int)
    fb = np.zeros((n_mels, n_fft // 2 + 1), dtype=np.float32)
    for m in range(1, n_mels + 1):
        left, center, right = bins[m - 1], bins[m], bins[m + 1]
        if center > left:
            fb[m - 1, left:center] = (np.arange(left, center) - left) / float(center - left)
        if right > center:
            fb[m - 1, center:right] = (right - np.arange(center, right)) / float(right - center)
    return fb


def compute_fbank_80(
    waveform: np.ndarray,
    sample_rate: int = TARGET_SAMPLE_RATE,
    num_mel_bins: int = 80,
    frame_length_ms: float = 25.0,
    frame_shift_ms: float = 10.0,
    preemphasis: float = 0.97,
) -> np.ndarray:
    """Compute Kaldi-style log-Mel filterbank features with CMVN (shape [T, num_mel_bins])."""
    wav = np.asarray(waveform, dtype=np.float32).reshape(-1)
    frame_len = int(round(sample_rate * frame_length_ms / 1000.0))
    frame_shift = int(round(sample_rate * frame_shift_ms / 1000.0))
    if wav.size < frame_len:
        wav = np.pad(wav, (0, frame_len - wav.size))

    num_frames = 1 + (wav.size - frame_len) // frame_shift
    idx = np.arange(frame_len)[None, :] + np.arange(num_frames)[:, None] * frame_shift
    frames = wav[idx].astype(np.float32, copy=True)

    frames -= frames.mean(axis=1, keepdims=True)
    if preemphasis > 0.0:
        frames[:, 1:] -= preemphasis * frames[:, :-1]
        frames[:, 0] *= 1.0 - preemphasis

    n = np.arange(frame_len, dtype=np.float32)
    povey = np.power(0.5 - 0.5 * np.cos(2.0 * math.pi * n / (frame_len - 1)), 0.85)
    frames *= povey[None, :]

    n_fft = 1 << (frame_len - 1).bit_length()
    spec = np.fft.rfft(frames, n=n_fft, axis=1)
    power = (spec.real ** 2 + spec.imag ** 2).astype(np.float32)

    fb = _mel_filterbank(sample_rate=sample_rate, n_fft=n_fft, n_mels=num_mel_bins)
    mel_energies = np.maximum(power @ fb.T, 1e-10)
    feats = np.log(mel_energies).astype(np.float32)
    feats -= feats.mean(axis=0, keepdims=True)
    return feats
