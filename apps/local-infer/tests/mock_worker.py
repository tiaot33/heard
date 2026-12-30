"""Deterministic mock worker subprocess for fast, GPU-free HTTP & Go compat tests."""

from __future__ import annotations

import json
import os
import sys
import time
from pathlib import Path


def main() -> int:
    delay_sec = float(os.environ.get("MOCK_WORKER_DELAY_SEC", "0"))
    pid_file = os.environ.get("MOCK_WORKER_PID_FILE", "")
    marker_file = os.environ.get("MOCK_WORKER_MARKER_FILE", "")
    if pid_file:
        Path(pid_file).write_text(str(os.getpid()), encoding="utf-8")

    models_loaded = False
    for raw_line in sys.stdin:
        line = raw_line.strip()
        if not line:
            continue
        req = json.loads(line)
        req_id = req.get("id", "")
        cmd = req.get("cmd")
        if cmd == "preload":
            models_loaded = True
            resp = {"id": req_id, "ok": True, "models_loaded": True}
        elif cmd == "transcribe":
            models_loaded = True
            if marker_file:
                with Path(marker_file).open("a", encoding="utf-8") as fh:
                    fh.write(f"started:{req_id}\n")
            if delay_sec > 0:
                time.sleep(delay_sec)
            dur = float(req.get("duration_sec", 2.0))
            hotwords = req.get("hotwords") or []
            hw_str = ",".join(hotwords)
            mid = max(0.5, dur * 0.5)
            segs = [
                {
                    "start": 0.10,
                    "end": round(mid, 3),
                    "speaker": "Speaker 0",
                    "text": f"我们先过一下接口 [hotwords:{hw_str}]" if hw_str else "我们先过一下接口",
                    "confidence": 0.94,
                    "words": [
                        {"word": "我们", "start": 0.10, "end": 0.30},
                        {"word": "接口", "start": 0.31, "end": round(min(mid, 0.50), 3)},
                    ],
                },
                {
                    "start": round(mid + 0.05, 3),
                    "end": round(max(dur, mid + 0.1), 3),
                    "speaker": "Speaker 1",
                    "text": "同意，马上跟进。",
                    "confidence": 0.91,
                    "words": [
                        {"word": "同意", "start": round(mid + 0.05, 3), "end": round(mid + 0.25, 3)},
                    ],
                },
            ]
            resp = {
                "id": req_id,
                "ok": True,
                "models_loaded": models_loaded,
                "segments": segs,
                "metrics": {"asr_ms": 12.0, "align_ms": 3.0, "aligned_segments": 2, "fallback_segments": 0},
            }
        else:
            resp = {"id": req_id, "ok": False, "error": f"unknown cmd {cmd}"}
        sys.stdout.write(json.dumps(resp, ensure_ascii=False) + "\n")
        sys.stdout.flush()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
