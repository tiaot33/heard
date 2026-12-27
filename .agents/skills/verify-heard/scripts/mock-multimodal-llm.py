#!/usr/bin/env python3
"""Isolated pure-stdlib mock OpenAI multimodal LLM server for verify-heard.

Validates that audio-grounded probes and correction requests send OpenAI
`type: "input_audio"` parts with `format: "ogg"` and valid `OggS` magic bytes
(matching PR #98/#99), records every request to a JSONL audit log, and returns
deterministic sparse-correction and summary JSON without external network calls.
"""

import argparse
import base64
import json
import sys
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


def make_handler(log_path: str):
    class MockLLMHandler(BaseHTTPRequestHandler):
        def log_message(self, fmt, *args):
            sys.stderr.write(f"[mock-llm] {self.address_string()} - {fmt % args}\n")

        def _send_json(self, status: int, obj: dict):
            raw = json.dumps(obj, ensure_ascii=False).encode("utf-8")
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def do_GET(self):
            if self.path == "/healthz":
                self._send_json(200, {"status": "ok", "service": "mock-llm"})
                return
            self._send_json(404, {"error": "not found"})

        def do_POST(self):
            if self.path not in ("/v1/chat/completions", "/chat/completions"):
                self._send_json(404, {"error": f"unsupported path {self.path}"})
                return

            length = int(self.headers.get("Content-Length", "0"))
            body_bytes = self.rfile.read(length)
            try:
                req = json.loads(body_bytes.decode("utf-8"))
            except Exception as exc:
                self._send_json(400, {"error": {"message": f"invalid json: {exc}"}})
                return

            messages = req.get("messages") or []
            sys_text = ""
            user_text = ""
            audio_parts = []
            for m in messages:
                role = m.get("role", "")
                content = m.get("content")
                if isinstance(content, str):
                    if role == "system":
                        sys_text += content
                    elif role == "user":
                        user_text += content
                elif isinstance(content, list):
                    for part in content:
                        if not isinstance(part, dict):
                            continue
                        if part.get("type") == "text":
                            user_text += str(part.get("text", ""))
                        elif part.get("type") == "input_audio":
                            ia = part.get("input_audio") or {}
                            fmt = str(ia.get("format", ""))
                            data_b64 = str(ia.get("data", ""))
                            decoded = base64.b64decode(data_b64) if data_b64 else b""
                            magic = decoded[:4].decode("latin1") if len(decoded) >= 4 else ""
                            audio_parts.append(
                                {
                                    "format": fmt,
                                    "decoded_bytes": len(decoded),
                                    "magic": magic,
                                    "valid_ogg": fmt == "ogg" and magic == "OggS",
                                }
                            )

            # Enforce PR #98/#99 Ogg Opus contract on any input_audio payload
            for ap in audio_parts:
                if not ap["valid_ogg"]:
                    self._send_json(
                        400,
                        {
                            "error": {
                                "message": (
                                    f"expected Ogg Opus input_audio (format='ogg', magic='OggS'), "
                                    f"got format={ap['format']!r} magic={ap['magic']!r}"
                                )
                            }
                        },
                    )
                    return

            if (
                "连通性检测" in sys_text
                or user_text.strip() == "ping"
                or '{"ok":true}' in user_text
            ):
                kind = "probe_audio" if audio_parts else "probe_text"
                reply_content = json.dumps({"ok": True})
            elif "edits" in sys_text or "错字" in sys_text or "稀疏" in sys_text:
                kind = "correction"
                edits = []
                if "测试" in user_text:
                    edits.append({"seq": 0, "from": "测试", "to": "实测"})
                reply_content = json.dumps({"edits": edits}, ensure_ascii=False)
            else:
                kind = "summarize"
                reply_content = json.dumps(
                    {
                        "kind": "meeting",
                        "title": "隔离验收测试会议",
                        "summary": "两位说话人进行了中英混合双人对话，完成本地 CrispASR 转写与多模态 Ogg Opus 稀疏校对验证。",
                        "key_conclusions": [
                            "本地 CrispASR 输出词级时间戳并入库 words_json",
                            "多模态精校使用 Ogg Opus input_audio 载荷完成稀疏校对",
                        ],
                        "tags": ["verify", "e2e"],
                    },
                    ensure_ascii=False,
                )

            entry = {
                "ts": datetime.now(timezone.utc).isoformat(),
                "path": self.path,
                "model": req.get("model", ""),
                "kind": kind,
                "audio_parts": audio_parts,
                "user_text_len": len(user_text),
            }
            if log_path:
                with open(log_path, "a", encoding="utf-8") as fh:
                    fh.write(json.dumps(entry, ensure_ascii=False) + "\n")

            self._send_json(
                200,
                {
                    "id": "chatcmpl-verify-mock",
                    "object": "chat.completion",
                    "model": req.get("model", "mock-multimodal"),
                    "choices": [
                        {
                            "index": 0,
                            "message": {"role": "assistant", "content": reply_content},
                            "finish_reason": "stop",
                        }
                    ],
                },
            )

    return MockLLMHandler


def main():
    parser = argparse.ArgumentParser(description="Mock multimodal OpenAI LLM for verify-heard")
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=18092)
    parser.add_argument("--log", default="", help="Optional JSONL audit log path")
    args = parser.parse_args()

    srv = ThreadingHTTPServer((args.host, args.port), make_handler(args.log))
    sys.stderr.write(f"[mock-llm] listening on http://{args.host}:{args.port}\n")
    sys.stderr.flush()
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        srv.server_close()


if __name__ == "__main__":
    main()
