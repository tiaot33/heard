"""Audio decoding (16 kHz mono float32) and log-Mel filterbank extraction in pure NumPy."""

from __future__ import annotations

import math
import subprocess
import wave
from pathlib import Path

import numpy as np

TARGET_SAMPLE_RATE = 16000


def load_audio_16k_mono(audio_path: str | Path, ffmpeg_bin: str = "ffmpeg") -> np.ndarray:
    """Decode any audio file into 16 kHz mono float32 samples in [-1.0, 1.0]."""
    path = Path(audio_path)
    if not path.is_file():
        raise FileNotFoundError(f"audio file not found: {path}")

    if path.suffix.lower() == ".wav":
        try:
            with wave.open(str(path), "rb") as wf:
                sr = wf.getframerate()
                ch = wf.getnchannels()
                sw = wf.getsampwidth()
                if sr == TARGET_SAMPLE_RATE and ch == 1 and sw == 2:
                    raw = wf.readframes(wf.getnframes())
                    return np.frombuffer(raw, dtype="<i2").astype(np.float32) / 32768.0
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
    proc = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=False)
    if proc.returncode != 0:
        err = proc.stderr.decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"ffmpeg decode failed ({proc.returncode}): {err}")
    if not proc.stdout:
        return np.zeros((0,), dtype=np.float32)
    return np.clip(np.frombuffer(proc.stdout, dtype="<f4").copy(), -1.0, 1.0)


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
    """Compute Kaldi-style 80-dim log-Mel filterbank features with CMVN (shape [T, 80])."""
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
