# Session Detail, Word Timestamps, and Voiceprint

Uploading a real multi-speaker audio clip exercises the full pipeline end-to-end: CrispASR VibeVoice + Qwen3-ForcedAligner word timestamps (`words_json`), WeSpeaker 256-dim voiceprint extraction, multimodal Ogg Opus sparse correction, inline Diff rendering, on-demand `#rerun-correct-btn` (`音频精校`) reruns, and strict raw-text immutability.

## Sub-features

- `upload-and-process` uploads a synthesized 2-speaker Ogg Opus audio file via the Web `手动上传` tab and transitions the session through `done`.
- `words-json-storage-and-omission` stores strictly monotonic `words_json` in SQLite `transcript_segments` while omitting `words` / `words_json` from default `GET /api/v1/sessions` and `GET /api/v1/sessions/:id/transcript` responses.
- `wespeaker-256d-voiceprint` extracts 256-dim (`1024 B` BLOB) embeddings into SQLite `speaker_embeddings` and surfaces unclaimed voices in the `说话人与声纹` tab (`#speakers-badge`, `#unmatched-clusters-section`).
- `audio-grounded-diff-and-immutability` applies sparse correction via Ogg Opus `input_audio` into `corrected_text` while keeping raw `text` byte-identical; session detail displays `#detail-asr-badge` (`本地 CrispASR`), `#detail-corr-badge` (`已音频精校`), and red/green inline Diff via `#transcript-diff-toggle`.
- `rerun-audio-refinement` clicking `#rerun-correct-btn` (`音频精校`) enqueues `rerun_correct` without rerunning ASR, sends a fresh Ogg Opus `input_audio` request based on immutable raw `text`, and preserves `text`, `start_ms`, `end_ms`, `words_json`, and `speaker_label` byte-for-byte.

## How to get to it (user POV)

- Open `手动上传` (`[data-tab="upload"]`), attach an audio file (`#file-input`), click `开始上传` (`#upload-submit-btn`).
- Open `会话与时间线` (`[data-tab="sessions"]`), select the completed session card in `#sessions-list`, inspect badges (`#detail-asr-badge`, `#detail-corr-badge`), toggle `显示校对原文` (`#transcript-diff-toggle`), and click `音频精校` (`#rerun-correct-btn`).
- Open `说话人与声纹` (`[data-tab="speakers"]`) to inspect `#speakers-badge` and `#unmatched-clusters-section`.

## Driving it with browser-mcp (or headless Chrome CDP)

Preconditions:

- Isolated `heard` (`:18087`), `heard-local-infer` (`:18091` with VibeVoice + Qwen3-ForcedAligner + Silero VAD + WeSpeaker), and `mock-multimodal-llm.py` (`:18092`) are all running and healthy.
- Tier 2 (`http://127.0.0.1:18091`) + Base LLM (`http://127.0.0.1:18092/v1`) + Tier 3 (`auto`, Ogg Opus) are saved and active in `方案配置`.
- `ffmpeg` and macOS `say` (or another 2-speaker speech clip with `"测试"` in utterance 0) are available.

- **Synthesize a 2-speaker Ogg Opus sample into `/tmp/heard-verify-run/`.** Run:
  ```sh
  say -v Tingting "大家好，今天我们先测试一下本地语音转写和词级时间戳对齐功能，顺便确认一下中英文混合效果，比如 OpenAI 和 CrispASR。" -o /tmp/heard-verify-run/spk0.aiff
  say -v "Eddy (中文（中国大陆）)" "没问题，我这边也补充一句较长的中文和英文混合发言，确保声纹切片足够长，能够触发 WeSpeaker 二百五十六维向量提取。" -o /tmp/heard-verify-run/spk1.aiff
  ffmpeg -y -i /tmp/heard-verify-run/spk0.aiff -i /tmp/heard-verify-run/spk1.aiff \
    -filter_complex "[0:a]apad=pad_dur=0.6[a0];[a0][1:a]concat=n=2:v=0:a=1[out]" \
    -map "[out]" -ac 1 -ar 16000 -c:a libopus -b:a 32k /tmp/heard-verify-run/sample-2spk.ogg
  ```
- **Upload via Web UI.** Open `手动上传`, attach `/tmp/heard-verify-run/sample-2spk.ogg` to `#file-input`, and click `#upload-submit-btn`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval 'document.querySelector("[data-tab=\"upload\"]").click();' --upload '#file-input=/tmp/heard-verify-run/sample-2spk.ogg' --wait-for '!document.querySelector("#upload-submit-btn").disabled' --eval 'document.querySelector("#upload-submit-btn").click();' --wait-for '!document.querySelector("#upload-result").classList.contains("hidden") && document.querySelector("#upload-result").textContent.includes("上传成功")'`
- **Wait for pipeline completion (ASR + correction + summary + voiceprint).** Poll `/api/v1/sessions` and `/api/v1/jobs` until session `status == "done"` and all jobs (`transcribe`, `voiceprint`, etc.) finish:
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
- **Inspect session detail & inline Diff.** Open `会话与时间线`, click the first item in `#sessions-list`, click `#transcript-diff-toggle`, and capture screenshot. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval 'document.querySelector("[data-tab=\"sessions\"]").click();' --wait-for 'document.querySelector("#sessions-list .session-item")' --eval 'document.querySelector("#sessions-list .session-item").click();' --wait-for 'document.querySelector("#detail-corr-badge")?.textContent?.includes("已音频精校") && document.querySelector("#rerun-correct-btn")?.textContent?.trim() === "音频精校"' --eval 'const t = document.querySelector("#transcript-diff-toggle"); if (t && !t.classList.contains("hidden")) t.click();' --screenshot /tmp/heard-verify-evidence/session-detail-diff.png`
- **Trigger `#rerun-correct-btn` (`音频精校`) & prove raw immutability.** Snapshot `SELECT seq, speaker_label, start_ms, end_ms, text, words_json FROM transcript_segments ORDER BY seq` before clicking `#rerun-correct-btn`, click `#rerun-correct-btn`, wait for the new `rerun_correct` job to reach `done`, and verify:
  1. `mock-llm-requests.jsonl` recorded a 2nd `"kind": "correction"` call with `"valid_ogg": true`.
  2. SQLite `text`, `start_ms`, `end_ms`, `words_json`, and `speaker_label` are byte-for-byte identical to the pre-rerun snapshot.
- **Inspect `说话人与声纹` tab.** Click `[data-tab="speakers"]`, wait for `#unmatched-clusters-section` to be visible (with `#speakers-badge` showing the unclaimed count), and capture `/tmp/heard-verify-evidence/session-voiceprint-tab.png`.

## Gotchas

- **Use `#rerun-correct-btn`, NEVER broad text search for `音频精校`:** Session summary cards in `#sessions-list` can themselves contain the text `"音频精校"`, causing text-based selectors to click the wrong element.
- **Voiceprint speech-length floor:** Each speaker needs at least `>= 2.0s` of clean non-overlapping speech (after 150ms boundary trim) to produce a WeSpeaker embedding; keep each synthesized speaker turn at least ~5–8 seconds.
- **Short-episode summary suppression:** `heard` skips LLM summarization for clips shorter than `pipeline.short_episode_max_duration` (default `60s`). Launch `heard` with `pipeline.short_episode_max_duration: "0s"` so short ~18s test audio exercises the full correction + summary pipeline.
