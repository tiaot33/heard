"""Isolated MLX inference worker subprocess (JSON-lines over stdin/stdout).

Running MLX inside a dedicated child process lets the HTTP server:
1. Keep models warm across back-to-back requests (zero reload overhead during a meeting).
2. Reclaim 100% of Metal GPU & RAM on idle_unload_sec by terminating the worker.
3. Abort in-flight Metal inference immediately via SIGKILL when a client disconnects.
"""

from __future__ import annotations

import argparse
import json
import os
import sys
import time
import wave
from pathlib import Path
from typing import Any

import numpy as np
from scipy.signal import resample_poly

from heard_local_infer.pipeline import (
    MAX_ALIGN_SEGMENT_SEC,
    compute_max_new_tokens,
    contains_alignment_placeholder,
    detect_aligner_language,
    detect_token_repetition_loop,
    looks_like_vibevoice_json,
    parse_vibevoice_segments,
    validate_monotonic_words,
)

ALIGN_PAD_SEC = 0.16
RETRY_REPETITION_PENALTY = 1.08
RETRY_REPETITION_CONTEXT_SIZE = 32
RETRY_TEMPERATURE = 0.2
RETRY_TOP_P = 0.95


def _log(msg: str) -> None:
    print(f"[mlx-worker] {msg}", file=sys.stderr, flush=True)


def _read_wav_float32_16k(wav_24k_path: Path) -> np.ndarray:
    with wave.open(str(wav_24k_path), "rb") as wf:
        raw = wf.readframes(wf.getnframes())
        sr = wf.getframerate()
    samples = np.frombuffer(raw, dtype=np.int16).astype(np.float32) / 32768.0
    if sr == 16000:
        return samples
    if sr == 24000:
        return resample_poly(samples, 2, 3).astype(np.float32, copy=False)
    gcd = int(np.gcd(sr, 16000))
    return resample_poly(samples, 16000 // gcd, sr // gcd).astype(np.float32, copy=False)


class MlxWorker:
    def __init__(
        self,
        *,
        asr_model: str,
        aligner_model: str,
        max_tokens_per_sec: float,
        repetition_penalty: float,
        prefill_step_size: int,
        auto_download: bool,
    ) -> None:
        self.asr_model_id = asr_model
        self.aligner_model_id = aligner_model.strip()
        self.max_tokens_per_sec = max_tokens_per_sec
        self.repetition_penalty = repetition_penalty
        self.prefill_step_size = prefill_step_size
        self.auto_download = auto_download
        self._asr = None
        self._aligner = None

        if not auto_download:
            os.environ["HF_HUB_OFFLINE"] = "1"

    def _ensure_asr(self) -> Any:
        if self._asr is None:
            from mlx_audio.stt import load

            t0 = time.perf_counter()
            _log(f"loading ASR model {self.asr_model_id}")
            self._asr = load(self.asr_model_id)
            _log(f"loaded ASR model in {time.perf_counter() - t0:.2f}s")
        return self._asr

    def _ensure_aligner(self) -> Any | None:
        if not self.aligner_model_id:
            return None
        if self._aligner is None:
            from mlx_audio.stt import load

            t0 = time.perf_counter()
            _log(f"loading aligner model {self.aligner_model_id}")
            self._aligner = load(self.aligner_model_id)
            _log(f"loaded aligner model in {time.perf_counter() - t0:.2f}s")
        return self._aligner

    def preload(self) -> dict[str, Any]:
        self._ensure_asr()
        if self.aligner_model_id:
            self._ensure_aligner()
        return {"models_loaded": True}

    def _stream_decode_with_guard(
        self,
        model: Any,
        *,
        input_ids: Any,
        speech_features: Any,
        acoustic_input_mask: Any,
        max_tokens: int,
        temperature: float,
        top_p: float,
        repetition_penalty: float,
        repetition_context_size: int,
    ) -> dict[str, Any]:
        from mlx_audio.lm.sample_utils import make_logits_processors, make_sampler

        sampler = make_sampler(temperature, top_p, 0.0, min_tokens_to_keep=1, top_k=0)
        logits_processors = make_logits_processors(
            repetition_penalty=repetition_penalty,
            repetition_context_size=repetition_context_size,
        )

        generated_tokens: list[int] = []
        loop_info: tuple[int, int] | None = None
        for token, _ in model.stream_generate(
            input_ids=input_ids,
            speech_features=speech_features,
            acoustic_input_mask=acoustic_input_mask,
            max_tokens=max_tokens,
            sampler=sampler,
            logits_processors=logits_processors,
            prefill_step_size=self.prefill_step_size,
            verbose=False,
        ):
            tok_id = int(token.item()) if hasattr(token, "item") else int(token)
            generated_tokens.append(tok_id)
            if len(generated_tokens) >= 24 and (len(generated_tokens) % 8 == 0):
                loop_info = detect_token_repetition_loop(generated_tokens)
                if loop_info is not None:
                    break

        hit_max_tokens = len(generated_tokens) >= max_tokens
        gen_count = len(generated_tokens)
        if loop_info is not None:
            period, tail_len = loop_info
            keep = max(0, len(generated_tokens) - tail_len)
            decode_tokens = generated_tokens[:keep]
        else:
            period = 0
            decode_tokens = generated_tokens

        text = model.tokenizer.decode(decode_tokens, skip_special_tokens=True).strip()
        segments, complete_json = parse_vibevoice_segments(text)
        return {
            "text": text,
            "segments": segments,
            "complete_json": complete_json,
            "looped": loop_info is not None,
            "loop_period": period,
            "hit_max_tokens": hit_max_tokens,
            "generation_tokens": gen_count,
        }

    def transcribe(self, req: dict[str, Any]) -> dict[str, Any]:
        import mlx.core as mx

        wav_path = Path(req["wav_path"])
        duration_sec = float(req["duration_sec"])
        hotwords = list(req.get("hotwords") or [])
        language = req.get("language")

        model = self._ensure_asr()
        max_tokens = compute_max_new_tokens(duration_sec, self.max_tokens_per_sec)

        t_asr0 = time.perf_counter()
        prompt_tokens = 0
        generation_tokens = 0
        retried = False
        can_stream = (
            not getattr(model, "is_streaming_model", False)
            and hasattr(model, "_preprocess_audio")
            and hasattr(model, "encode_speech")
            and hasattr(model, "_build_prompt_tokens")
            and hasattr(model, "stream_generate")
        )

        if can_stream:
            from mlx_audio.stt.utils import merge_hotwords

            context = merge_hotwords(None, hotwords or None)
            audio_tensor = model._preprocess_audio(str(wav_path), sampling_rate=None)
            speech_features = model.encode_speech(audio_tensor, verbose=False)
            audio_duration = audio_tensor.shape[1] / 24000.0
            input_ids, acoustic_input_mask = model._build_prompt_tokens(
                speech_features, audio_duration, context
            )
            prompt_tokens = int(input_ids.shape[1])

            pass1 = self._stream_decode_with_guard(
                model,
                input_ids=input_ids,
                speech_features=speech_features,
                acoustic_input_mask=acoustic_input_mask,
                max_tokens=max_tokens,
                temperature=0.0,
                top_p=1.0,
                repetition_penalty=self.repetition_penalty,
                repetition_context_size=100,
            )
            chosen = pass1
            generation_tokens = pass1["generation_tokens"]

            needs_retry = pass1["looped"] or (not pass1["complete_json"] and pass1["hit_max_tokens"])
            if needs_retry:
                retried = True
                _log(
                    f"repetition/truncation guard tripped on pass 1 "
                    f"(looped={pass1['looped']} period={pass1['loop_period']} "
                    f"gen_tokens={pass1['generation_tokens']}/{max_tokens} "
                    f"salvaged={len(pass1['segments'])}); retrying decode with mild penalty"
                )
                mx.clear_cache()
                pass2 = self._stream_decode_with_guard(
                    model,
                    input_ids=input_ids,
                    speech_features=speech_features,
                    acoustic_input_mask=acoustic_input_mask,
                    max_tokens=max_tokens,
                    temperature=RETRY_TEMPERATURE,
                    top_p=RETRY_TOP_P,
                    repetition_penalty=max(self.repetition_penalty, RETRY_REPETITION_PENALTY),
                    repetition_context_size=RETRY_REPETITION_CONTEXT_SIZE,
                )
                generation_tokens += pass2["generation_tokens"]
                _log(
                    f"retry decode finished (looped={pass2['looped']} "
                    f"complete={pass2['complete_json']} segments={len(pass2['segments'])} "
                    f"gen_tokens={pass2['generation_tokens']})"
                )
                # Prefer clean non-looped pass 2; else take whichever salvaged more coverage.
                p2_end = max((s["end"] for s in pass2["segments"]), default=0.0)
                p1_end = max((s["end"] for s in pass1["segments"]), default=0.0)
                if (not pass2["looped"] and pass2["segments"]) or (
                    len(pass2["segments"]) > len(pass1["segments"])
                    or (len(pass2["segments"]) == len(pass1["segments"]) and p2_end > p1_end)
                ):
                    chosen = pass2

            raw_segs = chosen["segments"]
            fallback_text = chosen["text"]
        else:
            out = model.generate(
                str(wav_path),
                hotwords=hotwords or None,
                max_tokens=max_tokens,
                temperature=0.0,
                repetition_penalty=self.repetition_penalty,
                prefill_step_size=self.prefill_step_size,
                verbose=False,
            )
            prompt_tokens = int(getattr(out, "prompt_tokens", 0) or 0)
            generation_tokens = int(getattr(out, "generation_tokens", 0) or 0)
            fallback_text = str(getattr(out, "text", "") or "").strip()
            raw_segs = list(getattr(out, "segments", None) or [])
            if not raw_segs and fallback_text:
                raw_segs, _ = parse_vibevoice_segments(fallback_text)

        asr_ms = (time.perf_counter() - t_asr0) * 1000.0
        mx.clear_cache()

        if not raw_segs and fallback_text and not looks_like_vibevoice_json(fallback_text):
            raw_segs = [{"start": 0.0, "end": duration_sec, "speaker_id": 0, "text": fallback_text}]

        segments: list[dict[str, Any]] = []
        for s in raw_segs:
            if not isinstance(s, dict):
                continue
            text = str(s.get("text") or s.get("content") or "").strip()
            if not text:
                continue
            start = float(s.get("start", s.get("start_time", 0.0)))
            end = float(s.get("end", s.get("end_time", start)))
            seg: dict[str, Any] = {
                "start": start,
                "end": max(start, end),
                "speaker": s.get("speaker", s.get("speaker_id")),
                "text": text,
            }
            if "confidence" in s and s["confidence"] is not None:
                seg["confidence"] = s["confidence"]
            segments.append(seg)

        align_ms = 0.0
        aligned_segments = 0
        fallback_segments = 0
        if self.aligner_model_id and segments:
            alignable_indices = [
                idx
                for idx, seg in enumerate(segments)
                if not contains_alignment_placeholder(seg["text"])
                and 0.05 <= (seg["end"] - seg["start"]) <= MAX_ALIGN_SEGMENT_SEC
            ]
            if alignable_indices:
                t_al0 = time.perf_counter()
                try:
                    aligner = self._ensure_aligner()
                    audio_16k = _read_wav_float32_16k(wav_path)
                    total_samples = len(audio_16k)
                    for idx in alignable_indices:
                        seg = segments[idx]
                        slice_start = max(0.0, seg["start"] - ALIGN_PAD_SEC)
                        slice_end = min(duration_sec, seg["end"] + ALIGN_PAD_SEC)
                        i0 = max(0, round(slice_start * 16000))
                        i1 = min(total_samples, round(slice_end * 16000))
                        if i1 - i0 < 400:
                            fallback_segments += 1
                            continue
                        try:
                            lang_name = detect_aligner_language(seg["text"], language)
                            res = aligner.generate(
                                audio_16k[i0:i1],
                                text=seg["text"],
                                language=lang_name,
                            )
                            items = getattr(res, "items", None) or []
                            shifted = [
                                {
                                    "word": str(it.text),
                                    "start": slice_start + float(it.start_time),
                                    "end": slice_start + float(it.end_time),
                                }
                                for it in items
                            ]
                            valid = validate_monotonic_words(shifted, duration_sec)
                            if valid:
                                seg["words"] = valid
                                aligned_segments += 1
                            else:
                                fallback_segments += 1
                        except Exception as exc:
                            _log(f"aligner fallback on segment {idx}: {exc}")
                            fallback_segments += 1
                    mx.clear_cache()
                except Exception as exc:
                    _log(f"aligner stage skipped due to error: {exc}")
                    fallback_segments = len(alignable_indices)
                align_ms = (time.perf_counter() - t_al0) * 1000.0

        return {
            "segments": segments,
            "models_loaded": True,
            "metrics": {
                "asr_ms": round(asr_ms, 1),
                "align_ms": round(align_ms, 1),
                "aligned_segments": aligned_segments,
                "fallback_segments": fallback_segments,
                "prompt_tokens": prompt_tokens,
                "generation_tokens": generation_tokens,
                "retried": retried,
            },
        }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--asr-model", required=True)
    parser.add_argument("--aligner-model", default="")
    parser.add_argument("--max-tokens-per-sec", type=float, default=14.0)
    parser.add_argument("--repetition-penalty", type=float, default=1.0)
    parser.add_argument("--prefill-step-size", type=int, default=2048)
    parser.add_argument("--auto-download", choices=("0", "1"), default="1")
    args = parser.parse_args(argv)

    worker = MlxWorker(
        asr_model=args.asr_model,
        aligner_model=args.aligner_model,
        max_tokens_per_sec=args.max_tokens_per_sec,
        repetition_penalty=args.repetition_penalty,
        prefill_step_size=args.prefill_step_size,
        auto_download=(args.auto_download == "1"),
    )

    for raw_line in sys.stdin:
        line = raw_line.strip()
        if not line:
            continue
        req_id = ""
        try:
            req = json.loads(line)
            req_id = str(req.get("id", ""))
            cmd = req.get("cmd")
            if cmd == "ping":
                resp = {"id": req_id, "ok": True, "models_loaded": worker._asr is not None}
            elif cmd == "preload":
                resp = {"id": req_id, "ok": True, **worker.preload()}
            elif cmd == "transcribe":
                resp = {"id": req_id, "ok": True, **worker.transcribe(req)}
            else:
                resp = {"id": req_id, "ok": False, "error": f"unknown worker command: {cmd!r}"}
        except Exception as exc:
            resp = {"id": req_id, "ok": False, "error": str(exc)}
        sys.stdout.write(json.dumps(resp, ensure_ascii=False) + "\n")
        sys.stdout.flush()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
