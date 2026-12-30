from __future__ import annotations

import asyncio
import json
import math
import os
import re
import signal
import wave
from contextlib import suppress
from dataclasses import dataclass
from pathlib import Path
from typing import Any

import numpy as np

ALLOWED_AUDIO_EXTENSIONS = {
    ".wav",
    ".ogg",
    ".opus",
    ".webm",
    ".m4a",
    ".mp3",
    ".flac",
    ".aac",
    ".mp4",
    ".mpeg",
    ".mpga",
}

MAX_AUDIO_DURATION_SEC = 6.0 * 3600.0
SILENCE_PEAK_THRESHOLD = 4  # PCM16 peak < 4 (~-78 dBFS)
MIN_SPEECH_DURATION_SEC = 0.05
MAX_ALIGN_SEGMENT_SEC = 110.0

MAX_HOTWORD_TERMS = 256
MAX_HOTWORD_CHARS = 4096

MIN_MAX_NEW_TOKENS = 512
MAX_NEW_TOKENS_CEILING = 32768

KNOWN_PLACEHOLDER_TAGS = (
    "hard speech",
    "environmental sounds",
    "environmental sound",
    "music",
    "laughter",
    "silence",
    "blank_audio",
    "blank audio",
    "no speech",
    "inaudible",
    "applause",
    "noise",
    "background noise",
    "singing",
    "cough",
    "sigh",
    "crosstalk",
    "unintelligible",
)


class UnsupportedMediaError(ValueError):
    """HTTP 415 Unsupported Media Type."""


class InvalidAudioError(ValueError):
    """HTTP 400 Bad Request."""


class AudioTooLongError(ValueError):
    """HTTP 413 Payload Too Large."""


@dataclass(slots=True)
class DecodedAudio:
    wav_24k_path: Path
    duration_sec: float
    is_silent: bool


def validate_response_format(raw: str | None) -> str:
    fmt = (raw or "").strip() or "verbose_json"
    if fmt not in ("verbose_json", "diarized_json"):
        raise InvalidAudioError(
            f"unsupported response_format {fmt!r}; expected verbose_json or diarized_json"
        )
    return fmt


def validate_audio_filename(filename: str | None, content_type: str | None = None) -> str:
    name = (filename or "").strip()
    ext = Path(name).suffix.lower() if name else ""
    if ext:
        if ext not in ALLOWED_AUDIO_EXTENSIONS:
            raise UnsupportedMediaError(
                f"unsupported audio format {ext!r}; allowed: {sorted(ALLOWED_AUDIO_EXTENSIONS)}"
            )
        return ext
    ct = (content_type or "").split(";", 1)[0].strip().lower()
    if ct.startswith("audio/") or ct in ("video/webm", "application/ogg"):
        return ".bin"
    raise UnsupportedMediaError("missing or unsupported audio filename extension")


def parse_hotwords(prompt: str | None) -> list[str]:
    """Parse multilingual hotword prompt (preserving quoted/escaped delimiters)."""
    if not prompt:
        return []
    raw = prompt.replace("\r\n", "\n").replace("\r", "\n")
    terms: list[str] = []
    buf: list[str] = []
    quote: str | None = None
    escaped = False

    def flush() -> None:
        item = "".join(buf).strip()
        buf.clear()
        if item:
            terms.append(item)

    delimiters = {",", "，", "、", ";", "；", "\n"}
    for ch in raw:
        if escaped:
            buf.append(ch)
            escaped = False
            continue
        if ch == "\\" and quote is not None:
            escaped = True
            continue
        if quote is not None:
            if ch == quote:
                quote = None
            else:
                buf.append(ch)
            continue
        if ch in ('"', "'") and not "".join(buf).strip():
            buf.clear()
            quote = ch
            continue
        if ch in delimiters:
            flush()
            continue
        if ord(ch) < 32 and ch != "\t":
            continue
        buf.append(ch)
    flush()

    out: list[str] = []
    seen: set[str] = set()
    total_chars = 0
    for term in terms:
        cleaned = " ".join(term.split()).strip()
        if not cleaned:
            continue
        key = cleaned.lower() if cleaned.isascii() else cleaned
        if key in seen:
            continue
        if len(out) >= MAX_HOTWORD_TERMS:
            break
        added_len = len(cleaned) + (2 if out else 0)
        if total_chars + added_len > MAX_HOTWORD_CHARS:
            break
        seen.add(key)
        out.append(cleaned)
        total_chars += added_len
    return out


async def decode_audio_to_24k_wav(
    ffmpeg_bin: str,
    src_path: Path,
    dst_wav: Path,
    *,
    timeout_sec: float = 120.0,
) -> DecodedAudio:
    if not src_path.is_file() or src_path.stat().st_size == 0:
        raise InvalidAudioError("uploaded audio file is empty")

    proc = await asyncio.create_subprocess_exec(
        ffmpeg_bin,
        "-hide_banner",
        "-loglevel",
        "error",
        "-nostdin",
        "-y",
        "-i",
        str(src_path),
        "-vn",
        "-ac",
        "1",
        "-ar",
        "24000",
        "-c:a",
        "pcm_s16le",
        str(dst_wav),
        stdin=asyncio.subprocess.DEVNULL,
        stdout=asyncio.subprocess.DEVNULL,
        stderr=asyncio.subprocess.PIPE,
        start_new_session=(os.name != "nt"),
    )

    async def _kill_reap() -> None:
        if proc.returncode is None:
            try:
                if os.name != "nt":
                    os.killpg(proc.pid, signal.SIGKILL)
                else:
                    proc.kill()
            except ProcessLookupError:
                pass
            with suppress(OSError, ProcessLookupError):
                await proc.wait()

    try:
        _, stderr_bytes = await asyncio.wait_for(proc.communicate(), timeout=timeout_sec)
    except asyncio.CancelledError:
        await _kill_reap()
        raise
    except TimeoutError as exc:
        await _kill_reap()
        raise InvalidAudioError(f"ffmpeg decode timed out after {timeout_sec:.0f}s") from exc

    if proc.returncode != 0 or not dst_wav.is_file():
        err_msg = (stderr_bytes or b"").decode("utf-8", errors="replace").strip()[:300]
        raise InvalidAudioError(f"failed to decode audio with ffmpeg: {err_msg or 'invalid media'}")

    return inspect_24k_wav(dst_wav)


def inspect_24k_wav(wav_path: Path) -> DecodedAudio:
    try:
        with wave.open(str(wav_path), "rb") as wf:
            n_frames = wf.getnframes()
            sr = wf.getframerate()
            channels = wf.getnchannels()
            sampwidth = wf.getsampwidth()
            if n_frames <= 0 or sr <= 0 or channels != 1 or sampwidth != 2:
                raise InvalidAudioError("decoded audio stream is empty or invalid PCM16 mono")
            duration_sec = n_frames / float(sr)
            if duration_sec > MAX_AUDIO_DURATION_SEC:
                raise AudioTooLongError(
                    f"audio duration {duration_sec:.1f}s exceeds 6-hour maximum ({MAX_AUDIO_DURATION_SEC:.0f}s)"
                )
            # Stream peak check in 1M-sample chunks to keep RAM tiny on multi-hour audio
            peak = 0
            chunk_frames = 1_000_000
            remaining = n_frames
            while remaining > 0:
                raw = wf.readframes(min(remaining, chunk_frames))
                if not raw:
                    break
                arr = np.frombuffer(raw, dtype=np.int16)
                if arr.size:
                    local_peak = int(np.max(np.abs(arr.astype(np.int32))))
                    peak = max(peak, local_peak)
                    if peak >= SILENCE_PEAK_THRESHOLD:
                        break
                remaining -= len(arr)
    except (wave.Error, OSError) as exc:
        raise InvalidAudioError(f"corrupt decoded WAV: {exc}") from exc

    is_silent = duration_sec < MIN_SPEECH_DURATION_SEC or peak < SILENCE_PEAK_THRESHOLD
    return DecodedAudio(wav_24k_path=wav_path, duration_sec=duration_sec, is_silent=is_silent)


def compute_max_new_tokens(duration_sec: float, tokens_per_sec: float = 14.0) -> int:
    if not math.isfinite(duration_sec) or duration_sec <= 0.0:
        return MIN_MAX_NEW_TOKENS
    scaled = math.ceil(duration_sec * max(1.0, tokens_per_sec))
    return max(MIN_MAX_NEW_TOKENS, min(MAX_NEW_TOKENS_CEILING, scaled))


def detect_token_repetition_loop(
    tokens: list[int],
    *,
    max_period: int = 32,
    min_total_tokens: int = 24,
    min_repeats: int = 6,
) -> tuple[int, int] | None:
    """Detect degenerate consecutive n-gram repetition at the tail of a token stream.

    Returns ``(period, repeated_tail_len)`` when a repeating loop is detected, else ``None``.
    """
    n = len(tokens)
    if n < min_total_tokens:
        return None
    upper_p = min(max_period, n // 5)
    for period in range(1, upper_p + 1):
        need_repeats = 5 if period >= 12 else max(min_repeats, math.ceil(min_total_tokens / period))
        span = period * need_repeats
        if n < span:
            continue
        unit = tokens[n - period : n]
        matched = True
        for k in range(2, need_repeats + 1):
            if tokens[n - k * period : n - (k - 1) * period] != unit:
                matched = False
                break
        if matched:
            # Measure the full contiguous repeat run so caller can strip the degenerate tail.
            total_repeats = need_repeats
            while n >= (total_repeats + 1) * period:
                start = n - (total_repeats + 1) * period
                if tokens[start : start + period] == unit:
                    total_repeats += 1
                else:
                    break
            return period, total_repeats * period
    return None


_STRUCTURED_JSON_RE = re.compile(r'"(?:Start(?:\s+time)?|End(?:\s+time)?|Speaker(?:\s+ID)?|Content)"\s*:')


def looks_like_vibevoice_json(text: str) -> bool:
    s = (text or "").strip()
    if not s:
        return False
    if s.startswith(("[{", "```json")):
        return True
    return bool(_STRUCTURED_JSON_RE.search(s[:512]))


def _map_vibevoice_item(item: Any) -> dict[str, Any] | None:
    if not isinstance(item, dict):
        return None
    text = str(item.get("Content") or item.get("text") or item.get("content") or "").strip()
    if not text:
        return None
    raw_start = item.get("Start", item.get("Start time", item.get("start", item.get("start_time"))))
    raw_end = item.get("End", item.get("End time", item.get("end", item.get("end_time"))))
    if raw_start is None and raw_end is None:
        return None
    try:
        start = float(raw_start if raw_start is not None else 0.0)
        end = float(raw_end if raw_end is not None else start)
    except (TypeError, ValueError):
        return None
    if not math.isfinite(start) or not math.isfinite(end):
        return None
    start = max(0.0, start)
    end = max(start, end)
    seg: dict[str, Any] = {
        "start": start,
        "end": end,
        "speaker": item.get("Speaker", item.get("Speaker ID", item.get("speaker", item.get("speaker_id")))),
        "text": text,
    }
    if item.get("confidence") is not None:
        seg["confidence"] = item["confidence"]
    return seg


def parse_vibevoice_segments(text: str) -> tuple[list[dict[str, Any]], bool]:
    """Parse VibeVoice JSON output robustly, salvaging complete objects even on truncation.

    Returns ``(segments, complete_json)``. Never leaks raw JSON syntax as plain text.
    """
    raw = (text or "").strip()
    if not raw:
        return [], True

    if "```" in raw:
        fence_start = raw.find("```json")
        if fence_start != -1:
            inner = raw[fence_start + 7 :]
            fence_end = inner.find("```")
            raw = (inner[:fence_end] if fence_end != -1 else inner).strip()

    # Fast path: valid complete JSON array or object (handles brackets inside string values cleanly).
    first_arr = raw.find("[")
    first_obj = raw.find("{")
    if first_arr != -1 and (first_obj == -1 or first_arr < first_obj):
        candidate = raw[first_arr:]
    elif first_obj != -1:
        candidate = raw[first_obj:]
    else:
        candidate = raw

    try:
        parsed = json.loads(candidate)
        items = parsed if isinstance(parsed, list) else [parsed] if isinstance(parsed, dict) else []
        segs = [mapped for item in items if (mapped := _map_vibevoice_item(item)) is not None]
        if segs or isinstance(parsed, list):
            return segs, True
    except json.JSONDecodeError:
        pass

    # Salvage path: decode every complete JSON object in order while skipping truncated/looped tails.
    decoder = json.JSONDecoder()
    salvaged: list[dict[str, Any]] = []
    pos = 0
    length = len(raw)
    while pos < length:
        brace = raw.find("{", pos)
        if brace == -1:
            break
        try:
            obj, end_idx = decoder.raw_decode(raw, brace)
        except json.JSONDecodeError:
            pos = brace + 1
            continue
        mapped = _map_vibevoice_item(obj)
        if mapped is not None:
            salvaged.append(mapped)
        pos = max(end_idx, brace + 1)

    return salvaged, False


def is_placeholder_segment(text: str) -> bool:
    trimmed = (text or "").strip()
    if not trimmed:
        return True
    stripped = trimmed.rstrip(".。!！ ")
    if len(stripped) >= 3 and stripped.startswith("[") and stripped.endswith("]"):
        inner = stripped[1:-1].strip()
        if inner and "[" not in inner and "]" not in inner:
            return True
    return False


def contains_alignment_placeholder(text: str) -> bool:
    if is_placeholder_segment(text):
        return True
    lower = (text or "").lower()
    return any(f"[{tag}]" in lower for tag in KNOWN_PLACEHOLDER_TAGS)


def normalize_speaker_key(raw: Any) -> str | None:
    if raw is None:
        return None
    trimmed = str(raw).strip().strip("()").strip()
    if not trimmed:
        return None
    lower = trimmed.lower()
    for prefix in ("speaker", "spk"):
        if lower.startswith(prefix):
            digits = lower[len(prefix) :].lstrip(" _-:").strip()
            if digits.isdigit():
                return f"num:{int(digits)}"
    if lower.isdigit():
        return f"num:{int(lower)}"
    if len(trimmed) <= 3 and trimmed.isascii() and trimmed.isalpha():
        return f"alpha:{trimmed.upper()}"
    return f"raw:{lower}"


def validate_monotonic_words(
    words: list[dict[str, Any]],
    duration_sec: float,
) -> list[dict[str, Any]]:
    if not words:
        return []
    dur = max(0.0, float(duration_sec)) if math.isfinite(duration_sec) else 0.0
    out: list[dict[str, Any]] = []
    prev_end = 0.0
    for w in words:
        word_text = str(w.get("word") or w.get("text") or "").strip()
        try:
            start = float(w["start"])
            end = float(w["end"])
        except (KeyError, TypeError, ValueError):
            return []
        if not word_text or not math.isfinite(start) or not math.isfinite(end):
            return []
        if start < -0.05 or end < start - 0.01:
            return []
        if start + 0.05 < prev_end:
            return []
        s = max(prev_end, max(0.0, start))
        e = max(s, end)
        if dur > 0.0:
            s = min(s, dur)
            e = min(max(s, e), dur)
        out.append({"word": word_text, "start": round(s, 3), "end": round(e, 3)})
        prev_end = e
    return out


def format_transcription_response(
    raw_segments: list[dict[str, Any]],
    duration_sec: float,
    response_format: str,
) -> dict[str, Any]:
    dur = round(max(0.0, float(duration_sec)), 3)
    speaker_map: dict[str, str] = {}
    segments: list[dict[str, Any]] = []

    for seg in raw_segments:
        text = str(seg.get("text") or seg.get("content") or "").strip()
        if not text:
            continue
        try:
            start = float(seg.get("start", seg.get("start_time", 0.0)))
            end = float(seg.get("end", seg.get("end_time", start)))
        except (TypeError, ValueError):
            start, end = 0.0, 0.0
        if not math.isfinite(start):
            start = 0.0
        if not math.isfinite(end):
            end = start
        start = max(0.0, min(start, dur)) if dur > 0 else max(0.0, start)
        end = max(start, min(end, dur)) if dur > 0 else max(start, end)

        item: dict[str, Any] = {
            "start": round(start, 3),
            "end": round(end, 3),
            "text": text,
        }
        if response_format == "diarized_json":
            raw_spk = seg.get("speaker")
            if raw_spk is None:
                raw_spk = seg.get("speaker_id")
            key = normalize_speaker_key(raw_spk) or "num:0"
            if key not in speaker_map:
                speaker_map[key] = f"spk_{len(speaker_map)}"
            item["speaker"] = speaker_map[key]

        conf = seg.get("confidence")
        if isinstance(conf, (int, float)) and math.isfinite(conf):
            item["confidence"] = round(max(0.0, min(1.0, float(conf))), 4)

        raw_words = seg.get("words") or []
        if raw_words:
            valid_words = validate_monotonic_words(raw_words, dur)
            if valid_words:
                item["words"] = valid_words

        segments.append(item)

    full_text = "".join(s["text"] for s in segments)
    return {
        "text": full_text,
        "duration": dur,
        "segments": segments,
    }


def detect_aligner_language(text: str, requested_language: str | None = None) -> str:
    # CJK characters present -> Chinese (Qwen3-ForcedAligner handles mixed ZH+EN cleanly)
    if any("\u4e00" <= ch <= "\u9fff" for ch in text):
        return "Chinese"
    if any("\u3040" <= ch <= "\u30ff" for ch in text):
        return "Japanese"
    if any("\uac00" <= ch <= "\ud7af" for ch in text):
        return "Korean"
    lang = (requested_language or "").strip().lower()
    mapping = {
        "zh": "Chinese",
        "zh-cn": "Chinese",
        "zh-tw": "Chinese",
        "chinese": "Chinese",
        "en": "English",
        "english": "English",
        "ja": "Japanese",
        "japanese": "Japanese",
        "ko": "Korean",
        "korean": "Korean",
        "fr": "French",
        "de": "German",
        "es": "Spanish",
        "ru": "Russian",
    }
    return mapping.get(lang, "English")
