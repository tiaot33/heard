# Session Detail, Word Timestamps, and Voiceprint

Uploading a real multi-speaker audio clip exercises the full pipeline end-to-end: CrispASR VibeVoice + Qwen3-ForcedAligner word timestamps (`words_json`), WeSpeaker 256-dim voiceprint extraction, multimodal Ogg Opus refinement, inline Diff rendering, on-demand `重跑音频精校` reruns, and strict raw-text immutability.

## Sub-features

- `upload-and-process` uploads a synthesized 2-speaker Ogg Opus audio file via the global Upload drawer (or `#/upload`) and transitions the session through `done`.
- `words-json-storage-and-omission` stores strictly monotonic `words_json` in SQLite `transcript_segments` while omitting `words` / `words_json` from default `GET /api/v1/sessions` and `GET /api/v1/sessions/:id/transcript` responses.
- `wespeaker-256d-voiceprint` extracts 256-dim (`1024 B` BLOB) embeddings into SQLite `speaker_embeddings` and surfaces unclaimed voices in `#/speakers` (`未归属簇` tab).
- `audio-grounded-diff-and-immutability` applies audio-grounded refinement while preserving immutable raw transcript rows in `raw_transcript_segments` / `transcript_segments.text`; session detail displays `音频精校` badge in `[data-testid="session-detail-header"]` and inline Diff via `[data-testid="toolbar-toggle-diffs-btn"]`.
- `rerun-audio-refinement` triggering `更多操作` -> `重跑音频精校` enqueues `rerun_correct` without rerunning ASR, sends a fresh Ogg Opus `input_audio` request based on immutable raw baseline, and preserves raw `text`, `start_ms`, `end_ms`, `words_json`, and `speaker_label` baseline integrity.

## How to get to it (user POV)

- Click `上传` in the rail footer (or open `#/upload`), attach an audio file to `input[aria-label="选择要批量上传的音频文件"]`, click `开始上传`, then click `直达会话` (or `查看队列`).
- Open `#/sessions`, select the completed session in `[data-testid="rail-timeline-list"]`, inspect `[data-testid="session-detail-header"]`, toggle diffs via `[data-testid="toolbar-toggle-diffs-btn"]`, and trigger `重跑音频精校` from the header overflow menu (`[aria-label="更多操作"]`).
- Open `#/speakers` (`[data-testid="speakers-workbench"]`) and select the `未归属簇` tab.

## Driving it with browser-mcp (or headless Chrome CDP)

Preconditions:

- Isolated `heard` (`:18087`), `heard-local-infer` (`:18091` with VibeVoice + Qwen3-ForcedAligner + Silero VAD + WeSpeaker), and `mock-multimodal-llm.py` (`:18092`) are all running and healthy.
- Tier 2 (`http://127.0.0.1:18091`) + Base LLM (`http://127.0.0.1:18092/v1`) + Tier 3 (`auto`, Ogg Opus) are saved and active in `#/settings`.
- `ffmpeg` and macOS `say` (or another 2-speaker speech clip with `"测试"` in utterance 0) are available.

- **Synthesize a 2-speaker Ogg Opus sample into `/tmp/heard-verify-run/`.** Run:
  ```sh
  say -v Tingting "大家好，今天我们先测试一下本地语音转写和词级时间戳对齐功能，顺便确认一下中英文混合效果，比如 OpenAI 和 CrispASR。" -o /tmp/heard-verify-run/spk0.aiff
  say -v "Eddy (中文（中国大陆）)" "没问题，我这边也补充一句较长的中文和英文混合发言，确保声纹切片足够长，能够触发 WeSpeaker 二百五十六维向量提取。" -o /tmp/heard-verify-run/spk1.aiff
  ffmpeg -y -i /tmp/heard-verify-run/spk0.aiff -i /tmp/heard-verify-run/spk1.aiff \
    -filter_complex "[0:a]apad=pad_dur=0.6[a0];[a0][1:a]concat=n=2:v=0:a=1[out]" \
    -map "[out]" -ac 1 -ar 16000 -c:a libopus -b:a 32k /tmp/heard-verify-run/sample-2spk.ogg
  ```
- **Upload via Web UI (`#/upload` or global Upload drawer).** Attach `/tmp/heard-verify-run/sample-2spk.ogg` and click `开始上传`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --url 'http://127.0.0.1:18087/#/upload' --wait-for 'Boolean(document.querySelector("input[aria-label=\"选择要批量上传的音频文件\"]"))' --upload 'input[aria-label="选择要批量上传的音频文件"]=/tmp/heard-verify-run/sample-2spk.ogg' --wait-for 'Array.from(document.querySelectorAll("button")).some(b => b.textContent.includes("开始上传"))' --eval 'Array.from(document.querySelectorAll("button")).find(b => b.textContent.includes("开始上传"))?.click();' --wait-for 'document.body.textContent.includes("已入队")'`
- **Wait for pipeline completion (ASR + correction + summary + voiceprint).** Poll SQLite until session `status == "done"` and all jobs (`transcribe`, `voiceprint`, etc.) finish:
  ```sh
  for i in $(seq 1 90); do
    STATUS=$(sqlite3 /tmp/heard-verify-run/data/heard.db "SELECT status FROM sessions LIMIT 1;")
    PENDING=$(sqlite3 /tmp/heard-verify-run/data/heard.db "SELECT COUNT(*) FROM jobs WHERE status IN ('queued','processing');")
    if [ "$STATUS" = "done" ] && [ "$PENDING" = "0" ]; then break; fi
    sleep 1
  done
  ```
- **Verify SQLite `words_json`, API default omission, Ogg Opus correction, and 256-dim voiceprints.** Run:
  ```sh
  DB=/tmp/heard-verify-run/data/heard.db
  # 1. Non-empty words_json + raw text immutable while corrected_text updated
  sqlite3 "$DB" "SELECT seq, speaker_label, length(words_json), text, corrected_text FROM transcript_segments ORDER BY seq;"
  # 2. 256-dim (1024-byte) WeSpeaker embeddings persisted
  sqlite3 "$DB" "SELECT speaker_label, model_id, dim, length(embedding), speech_ms FROM speaker_embeddings ORDER BY speaker_label;"
  # 3. Default list & transcript APIs omit words / words_json
  SID=$(sqlite3 "$DB" "SELECT id FROM sessions LIMIT 1;")
  curl -sf -H 'Authorization: Bearer verify-dummy-token-001' "http://127.0.0.1:18087/api/v1/sessions/$SID/transcript" | grep -q 'words_json' && { echo "ERROR: words_json leaked in default transcript API"; exit 1; } || echo "default transcript omits words_json"
  # 4. Mock LLM received Ogg Opus input_audio correction request
  grep '"kind": "correction"' /tmp/heard-verify-evidence/mock-llm-requests.jsonl | grep -q '"valid_ogg": true'
  ```
- **Inspect session detail & inline Diff.** Open `#/sessions/$SID`, click `[data-testid="toolbar-toggle-diffs-btn"]`, and capture screenshot. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --url "http://127.0.0.1:18087/#/sessions/$SID" --wait-for 'document.querySelector("[data-testid=\"session-detail-header\"]")?.textContent?.includes("音频精校")' --eval 'document.querySelector("[data-testid=\"toolbar-toggle-diffs-btn\"]")?.click();' --screenshot /tmp/heard-verify-evidence/session-detail-diff.png`
- **Trigger `重跑音频精校` & prove raw immutability.** Snapshot `SELECT seq, speaker_label, start_ms, end_ms, text, words_json FROM raw_transcript_segments ORDER BY seq` (or `transcript_segments`) before clicking `[aria-label="更多操作"]` -> `重跑音频精校` -> confirm dialog, wait for the new `rerun_correct` job to reach `done`, and verify:
  1. `mock-llm-requests.jsonl` recorded a 2nd `"kind": "correction"` call with `"valid_ogg": true`.
  2. Immutable raw transcript baseline (`raw_transcript_segments` / `text`, `start_ms`, `end_ms`, `words_json`, `speaker_label`) is byte-for-byte identical to the pre-rerun snapshot.
- **Inspect `#/speakers` unclaimed clusters.** Navigate to `#/speakers?tab=clusters`, wait for `[data-testid="speakers-workbench"]` to render the unclaimed voiceprint clusters, and capture `/tmp/heard-verify-evidence/session-voiceprint-tab.png`.

## Gotchas

- **Use `[aria-label="更多操作"]` overflow menu for `重跑音频精校`:** Session summary or rail items can themselves contain the text `"音频精校"`, so never click an arbitrary text match across the whole page.
- **Voiceprint speech-length floor:** Each speaker needs at least `>= 2.0s` of clean non-overlapping speech (after 150ms boundary trim) to produce a WeSpeaker embedding; keep each synthesized speaker turn at least ~5–8 seconds.
- **Short-episode summary suppression:** `heard` skips LLM summarization for clips shorter than `pipeline.short_episode_max_duration` (default `60s`). Launch `heard` with `pipeline.short_episode_max_duration: "0s"` so short ~18s test audio exercises the full correction + summary pipeline.
