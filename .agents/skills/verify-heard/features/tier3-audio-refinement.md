# Tier 3: Audio-Grounded Refinement (Ogg Opus)

Tier 3 layers multimodal audio-grounded refinement onto Tier 1 or Tier 2 using 4-minute 16kHz Ogg Opus audio windows, verifies model `input_audio` support with a silent Ogg Opus probe (`format: "ogg"`, `OggS` header), and persists the `auto` vs `manual` execution mode.

## Sub-features

- `llm-base-connectivity` tests and saves Base LLM (`#settings-llm-url`, `#settings-llm-key`, `#settings-llm-model`) for summary and default correction inheritance.
- `audio-grounded-radio-selection` selecting `[data-testid="corr-radio-audio_grounded"]` reveals `[data-testid="audio-trigger-mode-panel"]` with `[data-testid="audio-mode-auto"]` and `[data-testid="audio-mode-manual"]`.
- `ogg-opus-input-audio-probe` clicking `测试精校模型` sends a valid ~100ms silent Ogg Opus payload (`type: "input_audio"`, `format: "ogg"`, decoded `OggS` magic bytes — NEVER MP3/`ID3`) and reports `支持 input_audio 音频输入`.
- `audio-mode-persistence` toggling between `[data-testid="audio-mode-manual"]` (`仅手动按需`) and `[data-testid="audio-mode-auto"]` (`自动全量`), saving, and performing a full reload persists `manual` and `auto` accurately in SQLite and `/api/v1/capabilities`.

## How to get to it (user POV)

- Open `#/settings` (`方案配置`).
- Configure Step 2 Base LLM (`#settings-llm-model`, `#settings-llm-key`, `#settings-llm-url`) and click `测试 LLM 连接`.
- In Step 3 校对增强, select `[data-testid="corr-radio-audio_grounded"]`, choose `[data-testid="audio-mode-auto"]` or `[data-testid="audio-mode-manual"]`, click `测试精校模型`, and click `[data-testid="settings-save-btn"]` (`保存并立即生效`).

## Driving it with browser-mcp (or headless Chrome CDP)

Preconditions:

- Isolated `heard` is running on `:18087` and connected in the browser.
- Mock multimodal LLM (`../scripts/mock-multimodal-llm.py`) is running on `127.0.0.1:18092` logging to `/tmp/heard-verify-evidence/mock-llm-requests.jsonl` and Doctor confirms `:18092/healthz` returns `{"status":"ok","service":"mock-llm"}`.

- **Configure & test Base LLM.** Open `#/settings`, fill `#settings-llm-url` (`http://127.0.0.1:18092/v1`), `#settings-llm-key` (`fake-llm-1234`), and `#settings-llm-model` (`mock-gemini`), then click `测试 LLM 连接`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --url 'http://127.0.0.1:18087/#/settings' --wait-for 'Boolean(document.querySelector("#settings-llm-model"))' --eval '(() => { const set = (sel, v) => { const el = document.querySelector(sel); Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value").set.call(el, v); el.dispatchEvent(new Event("input", { bubbles: true })); }; set("#settings-llm-url", "http://127.0.0.1:18092/v1"); set("#settings-llm-key", "fake-llm-1234"); set("#settings-llm-model", "mock-gemini"); const btn = Array.from(document.querySelectorAll("button")).find(b => b.textContent.includes("测试 LLM")); btn?.click(); })()' --wait-for 'Array.from(document.querySelectorAll(".settings-test-result")).some(el => el.textContent.includes("LLM 连接测试通过"))'`
  The LLM test result reports `LLM 连接测试通过（模型：mock-gemini）`.
- **Enable Tier 3 & probe Ogg Opus `input_audio`.** Select `[data-testid="corr-radio-audio_grounded"]` and click `测试精校模型`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval '(() => { document.querySelector("[data-testid=\"corr-radio-audio_grounded\"]").click(); setTimeout(() => { const btn = Array.from(document.querySelectorAll("button")).find(b => b.textContent.includes("测试精校")); btn?.click(); }, 50); })()' --wait-for 'Array.from(document.querySelectorAll(".settings-test-result")).some(el => el.textContent.includes("支持 input_audio 音频输入"))'`
  Verify mock LLM audit log confirms `format: "ogg"`, `magic: "OggS"`, `valid_ogg: true`:
  `grep '"probe_audio"' /tmp/heard-verify-evidence/mock-llm-requests.jsonl | grep -q '"valid_ogg": true'`
- **Toggle `manual`, save, and reload.** Click `[data-testid="audio-mode-manual"]`, click `[data-testid="settings-save-btn"]`, reload `#/settings`, and confirm `[data-testid="audio-mode-manual"]` has `aria-checked="true"` (or `data-active="true"`) and `GET /api/v1/capabilities` reports `"correction_audio_mode":"manual"`.
- **Toggle back to `auto`, save, reload, and capture proof.** Click `[data-testid="audio-mode-auto"]`, click `[data-testid="settings-save-btn"]`, reload `#/settings`, verify `auto` is selected, and zero `fake-llm-1234` appears in DOM, `<input>.value`, `window.__HEARD_AGENT__.agent.snapshot()`, or API:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval 'document.querySelector("[data-testid=\"audio-mode-auto\"]").click(); setTimeout(() => document.querySelector("[data-testid=\"settings-save-btn\"]").click(), 50);' --wait-for 'document.querySelector("[data-testid=\"settings-save-btn\"]")?.disabled' --reload --wait-for 'Boolean(document.querySelector("[data-testid=\"audio-mode-auto\"]"))' --eval '(() => { const secret = "fake-llm-1234"; return { htmlLeak: document.documentElement.outerHTML.includes(secret), inputLeak: Array.from(document.querySelectorAll("input")).some(i => i.value.includes(secret)), agentLeak: JSON.stringify(window.__HEARD_AGENT__?.agent.snapshot() || []).includes(secret) }; })()' --screenshot /tmp/heard-verify-evidence/tier3-audio-refinement-saved.png`

## Gotchas

- **Ogg Opus vs legacy MP3:** Both the connectivity probe (`provider.SilentProbeOggOpusBytes()`) and pipeline 4-minute windows MUST send `format: "ogg"` with `OggS` headers. `mock-multimodal-llm.py` intentionally rejects `format: "mp3"` with HTTP `400` to catch any regression back to `libmp3lame`/MP3.
- **Secret redaction:** Never print or keep `fake-llm-1234` in `#settings-llm-key` after reload; the input carries `data-agent-secret` and must render empty with `[data-testid="secret-configured-hint"]` showing `••••1234`.
