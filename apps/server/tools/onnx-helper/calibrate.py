#!/usr/bin/env python3
"""Stage 0 offline calibration CLI comparing candidate Apache-2.0 ONNX voiceprint models."""

from __future__ import annotations

import argparse
import base64
import json
import time
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Any

from heard_onnx_helper.cli import enforce_thread_env

if TYPE_CHECKING:
    import numpy as np

SUPPORTED_CANDIDATES = (
    "WeSpeaker-CN-Celeb-ResNet34-LM",
    "WeSpeaker-SimAM-ResNet100",
    "WeSpeaker-ResNet293-LM",
    "ReDimNet2",
    "TitaNet-Large",
)


@dataclass(frozen=True)
class SampleItem:
    sample_id: str
    speaker: str
    device: str
    audio_path: str


def summarize_scores(scores: list[float]) -> dict[str, float | int]:
    if not scores:
        return {"count": 0, "min": 0.0, "p10": 0.0, "median": 0.0, "p90": 0.0, "max": 0.0}
    import numpy as np

    arr = np.asarray(scores, dtype=np.float64)
    return {
        "count": int(arr.size),
        "min": round(float(np.min(arr)), 4),
        "p10": round(float(np.percentile(arr, 10)), 4),
        "median": round(float(np.median(arr)), 4),
        "p90": round(float(np.percentile(arr, 90)), 4),
        "max": round(float(np.max(arr)), 4),
    }


def compute_eer(target_scores: list[float], imposter_scores: list[float]) -> tuple[float | None, float | None]:
    """Compute Equal Error Rate (EER) and its operating threshold, or (None, None) if data is insufficient."""
    if not target_scores or not imposter_scores:
        return None, None
    import numpy as np

    pos = np.asarray(target_scores, dtype=np.float64)
    neg = np.asarray(imposter_scores, dtype=np.float64)
    thresholds = np.unique(np.concatenate([pos, neg]))
    best_diff = 2.0
    best_eer = 1.0
    best_th = float(thresholds[0])
    for th in thresholds:
        frr = float(np.mean(pos < th))
        far = float(np.mean(neg >= th))
        diff = abs(far - frr)
        if diff < best_diff:
            best_diff = diff
            best_eer = 0.5 * (far + frr)
            best_th = float(th)
    return round(best_eer, 4), round(best_th, 4)


def recommend_thresholds(
    same_device: list[float],
    cross_device: list[float],
    imposter: list[float],
) -> dict[str, float] | None:
    """Recommend T_high, T_low, and margin from empirical cosine distributions, or None if insufficient."""
    positives = same_device + cross_device
    if not positives or not imposter:
        return None
    import numpy as np

    imp_p95 = float(np.percentile(imposter, 95))
    imp_max = float(np.max(imposter))
    pos_p10 = float(np.percentile(positives, 10))
    same_p25 = float(np.percentile(same_device, 25)) if same_device else pos_p10

    t_low = max(imp_p95 + 0.05, min(pos_p10, (imp_max + pos_p10) * 0.5))
    t_high = max(t_low + 0.10, min(0.92, max(imp_max + 0.12, same_p25)))
    t_low = round(max(0.30, min(0.85, t_low)), 3)
    t_high = round(max(t_low + 0.06, min(0.95, t_high)), 3)
    margin = round(max(0.05, min(0.20, (t_high - t_low) * 0.5)), 3)
    return {"T_high": t_high, "T_low": t_low, "margin": margin}


def top_k_mean(scores: list[float], top_k: int = 3) -> float:
    if not scores:
        return 0.0
    k = min(max(1, top_k), len(scores))
    top = sorted(scores, reverse=True)[:k]
    return float(sum(top) / k)


def score_gallery_fused(
    probe_vec: np.ndarray,
    probe_device: str,
    gallery: list[tuple[SampleItem, np.ndarray]],
    top_k: int = 3,
) -> dict[str, tuple[float, bool]]:
    """Score a probe against a multi-prototype gallery using the exact fusion formula in Go matcher.go."""
    import numpy as np

    k = max(1, top_k)
    probe_dev = probe_device.strip()
    groups: dict[str, tuple[list[float], list[float]]] = {}
    for item, vec in gallery:
        sim = float(np.clip(np.dot(probe_vec, vec), -1.0, 1.0))
        same_scores, all_scores = groups.setdefault(item.speaker, ([], []))
        all_scores.append(sim)
        if probe_dev and item.device.strip() == probe_dev:
            same_scores.append(sim)

    out: dict[str, tuple[float, bool]] = {}
    for speaker, (same_scores, all_scores) in groups.items():
        all_score = top_k_mean(all_scores, k)
        score = all_score
        same_device = False
        if same_scores:
            same_score = top_k_mean(same_scores, k)
            w = min(len(same_scores), k) / float(k)
            blended = w * same_score + (1.0 - w) * all_score
            if blended > score:
                score = blended
            same_device = same_score >= all_score
        out[speaker] = (round(score, 4), same_device)
    return out


def evaluate_gallery_fused(
    samples: list[SampleItem],
    vectors: dict[str, np.ndarray],
    top_k: int = 3,
) -> dict[str, Any]:
    """Leave-one-out gallery evaluation aligned with Go voiceprint.ScoreGallery."""
    valid = [(s, vectors[s.sample_id]) for s in samples if s.sample_id in vectors]
    same_device: list[float] = []
    cross_device: list[float] = []
    imposter: list[float] = []

    for idx, (probe, probe_vec) in enumerate(valid):
        gallery = valid[:idx] + valid[idx + 1 :]
        if not gallery:
            continue
        scored = score_gallery_fused(probe_vec, probe.device, gallery, top_k=top_k)
        for speaker, (score, used_same_device) in scored.items():
            if speaker == probe.speaker:
                if used_same_device:
                    same_device.append(score)
                else:
                    cross_device.append(score)
            else:
                imposter.append(score)

    eer_all, eer_th = compute_eer(same_device + cross_device, imposter)
    eer_cross, _ = compute_eer(cross_device, imposter)
    return {
        "top_k": max(1, top_k),
        "status": "ok" if eer_all is not None else "insufficient_data",
        "cross_device_status": "ok" if eer_cross is not None else "insufficient_data",
        "same_device": summarize_scores(same_device),
        "cross_device": summarize_scores(cross_device),
        "imposter": summarize_scores(imposter),
        "eer_all": eer_all,
        "eer_cross_device": eer_cross,
        "eer_threshold": eer_th,
        "recommended": recommend_thresholds(same_device, cross_device, imposter),
    }


def evaluate_embeddings(
    samples: list[SampleItem],
    vectors: dict[str, np.ndarray],
    top_k: int = 3,
) -> dict[str, Any]:
    import numpy as np

    same_device: list[float] = []
    cross_device: list[float] = []
    imposter: list[float] = []

    valid = [s for s in samples if s.sample_id in vectors]
    for i in range(len(valid)):
        for j in range(i + 1, len(valid)):
            a, b = valid[i], valid[j]
            sim = float(np.clip(np.dot(vectors[a.sample_id], vectors[b.sample_id]), -1.0, 1.0))
            if a.speaker == b.speaker:
                if a.device == b.device:
                    same_device.append(sim)
                else:
                    cross_device.append(sim)
            else:
                imposter.append(sim)

    eer_all, eer_th = compute_eer(same_device + cross_device, imposter)
    eer_cross, _ = compute_eer(cross_device, imposter)
    gallery_eval = evaluate_gallery_fused(samples, vectors, top_k=top_k)
    return {
        "status": "ok" if eer_all is not None else "insufficient_data",
        "cross_device_status": "ok" if eer_cross is not None else "insufficient_data",
        "same_device": summarize_scores(same_device),
        "cross_device": summarize_scores(cross_device),
        "imposter": summarize_scores(imposter),
        "eer_all": eer_all,
        "eer_cross_device": eer_cross,
        "eer_threshold": eer_th,
        "recommended": gallery_eval["recommended"] or recommend_thresholds(same_device, cross_device, imposter),
        "gallery_eval": gallery_eval,
    }


def benchmark_model(
    name: str,
    model_path: str,
    samples: list[SampleItem],
    vad_model_path: str,
    threads: int = 1,
) -> dict[str, Any]:
    import numpy as np

    from heard_onnx_helper.audio import load_audio_16k_mono
    from heard_onnx_helper.embed import OnnxSpeakerEmbedder, build_vad_runner, process_slice_waveform

    embedder = OnnxSpeakerEmbedder(model_path, model_id=name, threads=threads)
    vad = build_vad_runner(vad_model_path, threads=threads)
    vectors: dict[str, np.ndarray] = {}
    latencies_ms: list[float] = []

    for s in samples:
        wav = load_audio_16k_mono(s.audio_path)
        t0 = time.perf_counter()
        res = process_slice_waveform(s.sample_id, wav, vad, embedder)
        elapsed_ms = (time.perf_counter() - t0) * 1000.0
        latencies_ms.append(elapsed_ms)
        if res.get("status") == "ok" and res.get("vector_f32_b64"):
            raw = base64.b64decode(res["vector_f32_b64"])
            vectors[s.sample_id] = np.frombuffer(raw, dtype="<f4").copy()

    report = evaluate_embeddings(samples, vectors)
    report["model"] = name
    report["model_path"] = model_path
    report["embedded_count"] = len(vectors)
    report["total_samples"] = len(samples)
    report["mean_latency_ms"] = round(float(np.mean(latencies_ms)), 1) if latencies_ms else 0.0
    report["p95_latency_ms"] = round(float(np.percentile(latencies_ms, 95)), 1) if latencies_ms else 0.0
    return report


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Stage 0 offline calibration for Apache-2.0 ONNX voiceprint models "
        f"(candidates: {', '.join(SUPPORTED_CANDIDATES)})"
    )
    parser.add_argument(
        "--dataset",
        required=True,
        help="Path to JSON dataset: [{\"id\":..., \"speaker\":..., \"device\":..., \"audio_path\":...}]",
    )
    parser.add_argument(
        "--model",
        action="append",
        required=True,
        metavar="NAME=PATH",
        help="Candidate model specification (repeatable), e.g. WeSpeaker=/models/cnceleb_resnet34_LM.onnx",
    )
    parser.add_argument("--vad-model", required=True, help="Path to silero_vad.onnx")
    parser.add_argument("--threads", type=int, default=1, help="Single-thread benchmark default (1)")
    args = parser.parse_args(argv)
    enforce_thread_env(args.threads)

    raw_items = json.loads(Path(args.dataset).read_text(encoding="utf-8"))
    samples = [
        SampleItem(
            sample_id=str(it["id"]),
            speaker=str(it["speaker"]),
            device=str(it["device"]),
            audio_path=str(it["audio_path"]),
        )
        for it in raw_items
    ]

    reports = []
    for spec in args.model:
        if "=" not in spec:
            raise ValueError(f"--model must use NAME=PATH format, got {spec!r}")
        name, path = spec.split("=", 1)
        reports.append(benchmark_model(name.strip(), path.strip(), samples, args.vad_model, args.threads))

    print(json.dumps({"reports": reports}, indent=2, ensure_ascii=False))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
