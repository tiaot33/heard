from __future__ import annotations

import math
import subprocess
import sys
import wave
from pathlib import Path

import numpy as np
import pytest

from heard_local_infer.config import (
    DEFAULT_ALIGNER_MODEL,
    DEFAULT_ASR_MODEL,
    ConfigError,
    is_loopback_host,
    load_config,
    parse_listen_addr,
)
from heard_local_infer.pipeline import (
    MAX_NEW_TOKENS_CEILING,
    MIN_MAX_NEW_TOKENS,
    UnsupportedMediaError,
    compute_max_new_tokens,
    contains_alignment_placeholder,
    detect_aligner_language,
    detect_token_repetition_loop,
    format_transcription_response,
    inspect_24k_wav,
    is_placeholder_segment,
    looks_like_vibevoice_json,
    normalize_speaker_key,
    parse_hotwords,
    parse_vibevoice_segments,
    validate_audio_filename,
    validate_monotonic_words,
)

REPO_APP_DIR = Path(__file__).resolve().parent.parent


def write_pcm16_wav(path: Path, samples: np.ndarray, sample_rate: int = 24000) -> None:
    with wave.open(str(path), "wb") as wf:
        wf.setnchannels(1)
        wf.setsampwidth(2)
        wf.setframerate(sample_rate)
        wf.writeframes(samples.astype(np.int16).tobytes())


def test_config_defaults_and_precedence():
    cfg = load_config(auto_discover=False, env={})
    assert cfg.server.listen_addr == "127.0.0.1:8090"
    assert cfg.is_loopback
    assert cfg.auth.api_key == ""
    assert cfg.models.asr_model == DEFAULT_ASR_MODEL == "mlx-community/VibeVoice-ASR-8bit"
    assert cfg.models.aligner_model == DEFAULT_ALIGNER_MODEL == "mlx-community/Qwen3-ForcedAligner-0.6B-bf16"

    yaml_text = """
server:
  listen_addr: "127.0.0.1:9001"
  idle_unload_sec: 90
auth:
  api_key: "yaml-key"
models:
  asr_model: "mlx-community/VibeVoice-ASR-4bit"
  aligner_model: ""
"""
    cfg2 = load_config(
        yaml_text=yaml_text,
        env={"LOCAL_INFER_API_KEY": "env-key", "LOCAL_INFER_IDLE_UNLOAD_SEC": "45"},
        cli_overrides={"listen_addr": "127.0.0.1:9002", "api_key": "cli-key"},
        auto_discover=False,
    )
    assert cfg2.server.listen_addr == "127.0.0.1:9002"
    assert cfg2.auth.api_key == "cli-key"
    assert cfg2.server.idle_unload_sec == 45
    assert cfg2.models.asr_model == "mlx-community/VibeVoice-ASR-4bit"
    assert cfg2.models.aligner_model == ""
    assert cfg2.aligner_backend_label is None


def test_config_rejects_non_loopback_without_api_key():
    with pytest.raises(ConfigError, match="api_key"):
        load_config(yaml_text='server:\n  listen_addr: "0.0.0.0:8090"\n', env={}, auto_discover=False)


def test_config_rejects_unknown_and_legacy_keys():
    with pytest.raises(ConfigError, match=r"models\.asr_model"):
        load_config(yaml_text='models:\n  model_file: "vibevoice-asr-q8_0.gguf"\n', env={}, auto_discover=False)
    with pytest.raises(ConfigError, match="Silero VAD"):
        load_config(yaml_text="vad:\n  threshold: 0.5\n", env={}, auto_discover=False)
    with pytest.raises(ConfigError, match="unknown config key"):
        load_config(yaml_text="server:\n  bogus_field: 1\n", env={}, auto_discover=False)


def test_config_example_yaml_loads_cleanly():
    example = REPO_APP_DIR / "config.example.yaml"
    assert example.is_file()
    cfg = load_config(config_path=str(example), env={}, auto_discover=False)
    assert cfg.is_loopback
    assert cfg.models.asr_model == DEFAULT_ASR_MODEL


def test_cli_fails_fast_with_exit_code_2_on_invalid_config(tmp_path: Path):
    bad = tmp_path / "bad.yaml"
    bad.write_text('server:\n  listen_addr: "0.0.0.0:8090"\n', encoding="utf-8")
    proc = subprocess.run(
        [sys.executable, "-m", "heard_local_infer.cli", "--config", str(bad)],
        check=False,
        capture_output=True,
        text=True,
        env={"PATH": ""},
    )
    assert proc.returncode == 2
    assert "api_key" in proc.stderr


def test_listen_addr_and_loopback_parsing():
    assert parse_listen_addr("127.0.0.1:8090") == ("127.0.0.1", 8090)
    assert parse_listen_addr("[::1]:8090") == ("::1", 8090)
    assert is_loopback_host("127.0.0.1")
    assert is_loopback_host("::1")
    assert is_loopback_host("localhost")
    assert not is_loopback_host("0.0.0.0")
    assert not is_loopback_host("192.168.5.20")


def test_hotword_parsing_multilingual_quotes_and_bounds():
    assert parse_hotwords(None) == []
    assert parse_hotwords('CoreAudio, "Acme, Inc.", 声纹、WeSpeaker；coreaudio\nTailscale') == [
        "CoreAudio",
        "Acme, Inc.",
        "声纹",
        "WeSpeaker",
        "Tailscale",
    ]
    many = ", ".join(f"term{i}" for i in range(400))
    assert len(parse_hotwords(many)) == 256


def test_placeholders_speaker_normalization_and_word_monotonicity():
    assert is_placeholder_segment("[Music]")
    assert is_placeholder_segment("  [Hard Speech]. ")
    assert not is_placeholder_segment("正常发言 [Hard Speech]")
    assert contains_alignment_placeholder("正常发言 [Hard Speech]")
    assert not contains_alignment_placeholder("正常发言内容")

    assert normalize_speaker_key("(Speaker 0)") == "num:0"
    assert normalize_speaker_key("SPEAKER_02") == "num:2"
    assert normalize_speaker_key("spk_1") == "num:1"
    assert normalize_speaker_key("B") == "alpha:B"

    # Valid monotonic words clamp minor rounding jitter cleanly
    ok_words = validate_monotonic_words(
        [
            {"word": "你好", "start": 0.10, "end": 0.40},
            {"word": "世界", "start": 0.39, "end": 0.80},
        ],
        duration_sec=1.0,
    )
    assert len(ok_words) == 2
    assert ok_words[1]["start"] >= ok_words[0]["end"]

    # Large backward inversion rejects all words so caller falls back to segment timestamps
    bad_words = validate_monotonic_words(
        [
            {"word": "你好", "start": 1.0, "end": 1.5},
            {"word": "世界", "start": 0.2, "end": 0.5},
        ],
        duration_sec=2.0,
    )
    assert bad_words == []


def test_format_transcription_response_verbose_vs_diarized():
    raw = [
        {"start": 0.1, "end": 1.2, "speaker_id": 2, "text": "第一句"},
        {"start": 1.3, "end": 2.5, "speaker_id": 0, "text": "第二句"},
    ]
    diar = format_transcription_response(raw, 2.5, "diarized_json")
    assert [s["speaker"] for s in diar["segments"]] == ["spk_0", "spk_1"]
    assert diar["text"] == "第一句第二句"

    verb = format_transcription_response(raw, 2.5, "verbose_json")
    assert all("speaker" not in s for s in verb["segments"])


def test_max_new_tokens_scaling_and_audio_inspection(tmp_path: Path):
    assert compute_max_new_tokens(0.0) == MIN_MAX_NEW_TOKENS
    assert compute_max_new_tokens(math.nan) == MIN_MAX_NEW_TOKENS
    assert compute_max_new_tokens(480.0, 14.0) == 6720
    assert compute_max_new_tokens(1200.0, 14.0) == 16800
    assert compute_max_new_tokens(5000.0, 14.0) == MAX_NEW_TOKENS_CEILING

    silent_wav = tmp_path / "silent.wav"
    write_pcm16_wav(silent_wav, np.zeros(24000, dtype=np.int16))
    info_s = inspect_24k_wav(silent_wav)
    assert info_s.is_silent

    tone = (np.sin(np.linspace(0, 200 * np.pi, 24000)) * 8000).astype(np.int16)
    speech_wav = tmp_path / "tone.wav"
    write_pcm16_wav(speech_wav, tone)
    info_t = inspect_24k_wav(speech_wav)
    assert not info_t.is_silent
    assert info_t.duration_sec == pytest.approx(1.0, abs=0.01)

    with pytest.raises(UnsupportedMediaError):
        validate_audio_filename("notes.txt")
    assert detect_aligner_language("今天讨论 MLX 性能") == "Chinese"
    assert detect_aligner_language("Hello world", "en") == "English"


def test_repetition_loop_detector_and_vibevoice_json_salvage():
    # Normal non-repeating stream must not trip
    normal = list(range(1, 200))
    assert detect_token_repetition_loop(normal) is None

    # 2-token repeat (e.g. repeated short phrase) trips within 24 tokens
    loop2 = [10, 20, 30] + [101, 102] * 12
    hit2 = detect_token_repetition_loop(loop2)
    assert hit2 == (2, 24)

    # 4-token repeat trips after 6 repeats
    loop4 = [1, 2, 3] + [7, 8, 9, 10] * 6
    hit4 = detect_token_repetition_loop(loop4)
    assert hit4 == (4, 24)

    # Complete JSON containing brackets inside Content parses cleanly
    clean_json = (
        '[{"Start":0.0,"End":1.45,"Speaker":0,"Content":"就这样，对吧？"},'
        '{"Start":1.45,"End":4.51,"Speaker":0,"Content":"[Unintelligible Speech]"}]'
    )
    segs, complete = parse_vibevoice_segments(clean_json)
    assert complete is True
    assert len(segs) == 2
    assert segs[1]["text"] == "[Unintelligible Speech]"

    # Truncated JSON from repetition loop salvages complete objects and drops corrupted tail
    truncated = (
        '[{"Start":0.0,"End":1.45,"Speaker":0,"Content":"就这样，对吧？"},'
        '{"Start":1.45,"End":4.51,"Speaker":0,"Content":"[Unintelligible Speech]"},'
        '{"Start":4.51,"End":15.0,"Speaker":0,"Content":"再往那边儿，再往那边儿，'
    )
    salvaged, complete2 = parse_vibevoice_segments(truncated)
    assert complete2 is False
    assert len(salvaged) == 2
    assert salvaged[0]["text"] == "就这样，对吧？"
    assert salvaged[1]["text"] == "[Unintelligible Speech]"
    assert looks_like_vibevoice_json(truncated)

    # Unsalvageable truncated JSON must still be recognized so raw JSON is never leaked as text
    broken = '[{"Start":0.0,"End":5.0,"Speaker":0,"Content":"这个这个这个'
    segs3, complete3 = parse_vibevoice_segments(broken)
    assert segs3 == []
    assert complete3 is False
    assert looks_like_vibevoice_json(broken)
