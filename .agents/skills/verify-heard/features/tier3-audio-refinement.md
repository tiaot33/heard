# Tier 3: Audio-Grounded Refinement (Ogg Opus)

Tier 3 layers multimodal audio-grounded sparse correction onto Tier 1 or Tier 2 using 4-minute 16kHz Ogg Opus audio windows, verifies model `input_audio` support with a silent Ogg Opus probe (`format: "ogg"`, `OggS` header), and persists the `auto` vs `manual` execution mode.

## Sub-features

- `llm-base-connectivity` tests and saves Base LLM (`#cfg-llm-base-url`, `#cfg-llm-api-key`, `#cfg-llm-model`) for summary and default correction inheritance.
- `audio-grounded-checkbox-coupling` checking `#cfg-corr-audio-grounded` automatically checks `#cfg-corr-enabled` and unlocks `#corr-mode-auto` / `#corr-mode-manual`.
- `ogg-opus-input-audio-probe` (PR #98/#99) clicking `#test-corr-btn` sends a valid ~100ms silent Ogg Opus payload (`type: "input_audio"`, `format: "ogg"`, decoded `OggS` magic bytes — NEVER MP3/`ID3`) and reports `多模态音频精校测试通过（模型：...，支持 input_audio 音频输入）`.
- `audio-mode-persistence` toggling between `仅手动按需` (`#corr-mode-manual`) and `自动全量` (`#corr-mode-auto`), saving, and performing a full reload persists `manual` and `auto` accurately in SQLite and `/api/v1/capabilities`.

## How to get to it (user POV)

- Open `方案配置` (`[data-tab="settings"]`).
- Configure Base LLM (`#tier-card-llm`), click `测试 LLM 连接` (`#test-llm-btn`).
- In `档位 3 · 顶配音频精校` (`#tier-card-audio`), check `开启多模态带音频稀疏校准` (`#cfg-corr-audio-grounded`), pick `自动全量` (`#corr-mode-auto`) or `仅手动按需` (`#corr-mode-manual`), click `测试精校模型` (`#test-corr-btn`), and click `保存并立即生效` (`#settings-save-btn`).

## Driving it with browser-mcp (or headless Chrome CDP)

Preconditions:

- Isolated `heard` is running on `:18087` and connected in the browser.
- Mock multimodal LLM (`../scripts/mock-multimodal-llm.py`) is running on `127.0.0.1:18092` logging to `/tmp/heard-verify-evidence/mock-llm-requests.jsonl` and Doctor confirms `:18092/healthz` returns `{"status":"ok","service":"mock-llm"}`.

- **Configure & test Base LLM.** Open `方案配置`, fill `#cfg-llm-base-url` (`http://127.0.0.1:18092/v1`), `#cfg-llm-api-key` (`fake-llm-1234`), and `#cfg-llm-model` (`mock-gemini`), then click `#test-llm-btn`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval '(() => { const set = (sel, v) => { const el = document.querySelector(sel); el.value = v; el.dispatchEvent(new Event("input", {bubbles:true})); }; document.querySelector("[data-tab=\"settings\"]").click(); set("#cfg-llm-base-url", "http://127.0.0.1:18092/v1"); set("#cfg-llm-api-key", "fake-llm-1234"); set("#cfg-llm-model", "mock-gemini"); document.querySelector("#test-llm-btn").click(); })()' --wait-for 'document.querySelector("#test-llm-result")?.textContent?.includes("LLM 连接测试通过")'`
  `#test-llm-result` reports `LLM 连接测试通过（模型：mock-gemini）。`.
- **Enable Tier 3 & probe Ogg Opus `input_audio`.** Check `#cfg-corr-audio-grounded`, verify `#cfg-corr-enabled` auto-checks and `#cfg-corr-audio-mode-hint` mentions `4 分钟 16kHz Ogg Opus`, then click `#test-corr-btn`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval '(() => { const cb = document.querySelector("#cfg-corr-audio-grounded"); if (!cb.checked) cb.click(); document.querySelector("#test-corr-btn").click(); })()' --wait-for 'document.querySelector("#test-corr-result")?.textContent?.includes("支持 input_audio 音频输入")'`
  Verify mock LLM audit log confirms `format: "ogg"`, `magic: "OggS"`, `valid_ogg: true`:
  `grep '"probe_audio"' /tmp/heard-verify-evidence/mock-llm-requests.jsonl | grep -q '"valid_ogg": true'`
- **Toggle `manual`, save, and reload.** Click `#corr-mode-manual`, click `#settings-save-btn`, reload, re-open `方案配置`, and confirm `#corr-mode-manual` has class `active` and `GET /api/v1/capabilities` reports `"correction_audio_mode":"manual"`.
- **Toggle back to `auto`, save, reload, and capture proof.** Click `#corr-mode-auto`, click `#settings-save-btn`, reload, re-open `方案配置`, verify `#corr-mode-auto` is `active`, `#cfg-corr-audio-mode-hint` mentions `Ogg Opus`, and zero `fake-llm-1234` appears in DOM or API:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval 'document.querySelector("#corr-mode-auto").click(); document.querySelector("#settings-save-btn").click();' --wait-for 'document.querySelector("#global-alert")?.textContent?.includes("热切换生效")' --reload --wait-for 'document.querySelector("#conn-badge")?.textContent?.includes("已连接")' --eval 'document.querySelector("[data-tab=\"settings\"]").click();' --wait-for 'document.querySelector("#corr-mode-auto")?.classList.contains("active")' --screenshot /tmp/heard-verify-evidence/tier3-audio-refinement-saved.png`

## Gotchas

- **Ogg Opus vs legacy MP3:** Post-PR #98/#99, both the connectivity probe (`provider.SilentProbeOggOpusBytes()`) and pipeline 4-minute windows MUST send `format: "ogg"` with `OggS` headers. `mock-multimodal-llm.py` intentionally rejects `format: "mp3"` with HTTP `400` to catch any regression back to `libmp3lame`/MP3.
- **Unchecking `#cfg-corr-enabled` disables audio-grounded save:** Saving with `#cfg-corr-audio-grounded` checked and `#cfg-corr-enabled` unchecked is rejected by backend validation (`开启音频精校（档位 3）时必须同时保持错字校对为开启状态`).
- **Secret redaction:** Never print or keep `fake-llm-1234` in `#cfg-llm-api-key` after reload; the input must render empty with `#hint-llm-api-key` showing `••••1234`.
