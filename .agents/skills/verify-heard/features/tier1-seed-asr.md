# Tier 1: Seed-ASR 2.0

Tier 1 configures Volcano Engine Seed-ASR 2.0 through the Web UI with strict secret hygiene (masked display, zero plaintext echo, blank-key preservation on re-save, cross-origin exfiltration protection) and clean per-field `Web 已保存` source badges.

## Sub-features

- `seed-connectivity-error-redaction` reports a clear Chinese diagnostic when probing an unreachable loopback URL without echoing the API key.
- `seed-save-and-hotswap` saves Tier 1 into SQLite `runtime_settings`, dismisses `#asr-unconfigured-banner`, and activates `seed_asr` without restarting `heard`.
- `seed-mask-after-reload` shows only masked tail digits (`已配置（••••9999）`) after full page reload and never leaks plaintext keys in DOM, `<input>.value`, or `GET /api/v1/settings/pipeline`.
- `seed-clean-source-badges` (PR #99) shows `Web 已保存` ONLY on explicitly saved fields (`#src-asr-mode-seed`, `#src-seed-api-key`, `#src-seed-base-url`), NOT on untouched default fields (`#src-asr-mode-disabled`, `#src-llm-base-url`, `#src-llm-model`, `#src-corr-audio-grounded`).
- `seed-blank-key-preserve` keeps the previously saved API key intact when re-saving with `#cfg-seed-api-key` left blank.
- `seed-cross-origin-guard` blocks both `测试连接` and `保存并立即生效` when `Base URL` changes origin while `#cfg-seed-api-key` is left blank, preventing saved-secret exfiltration.

## How to get to it (user POV)

- Connect to `http://127.0.0.1:18087/` and open the `方案配置` tab (`[data-tab="settings"]`).
- Select the `档位 1 · 省心纯云端（Seed-ASR 2.0）` radio (`#tier-radio-seed`), expand `高阶参数（Resource ID / Base URL）` (`#tier-seed-advanced`), fill `#cfg-seed-api-key` and `#cfg-seed-base-url`, test with `#test-seed-btn`, and save with `#settings-save-btn`.

## Driving it with browser-mcp (or headless Chrome CDP)

Preconditions:

- Isolated `heard` is running on `http://127.0.0.1:18087` with YAML `asr.provider: disabled`, connected in the browser with `verify-dummy-token-001`, and `方案配置` tab is open.
- No service is listening on `127.0.0.1:19999` (unreachable loopback URL avoids touching paid public Volcano endpoints).

- **Fill Tier 1 & probe unreachable loopback.** Select `#tier-radio-seed`, open `#tier-seed-advanced`, enter dummy key `fake-seed-key-9999` and loopback URL `http://127.0.0.1:19999/api/v3/auc/bigmodel`, and click `#test-seed-btn`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval '(() => { const set = (sel, v) => { const el = document.querySelector(sel); el.value = v; el.dispatchEvent(new Event("input", {bubbles:true})); }; document.querySelector("#tier-radio-seed").click(); document.querySelector("#tier-seed-advanced").open = true; set("#cfg-seed-api-key", "fake-seed-key-9999"); set("#cfg-seed-base-url", "http://127.0.0.1:19999/api/v3/auc/bigmodel"); document.querySelector("#test-seed-btn").click(); })()' --wait-for 'document.querySelector("#test-seed-result")?.textContent?.includes("连接火山引擎 Seed-ASR 失败")'`
  `#test-seed-result` displays a Chinese connection-refused diagnostic and does NOT contain `fake-seed-key-9999`.
- **Save & verify zero-restart hot-swap.** Click `#settings-save-btn`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval 'document.querySelector("#settings-save-btn").click();' --wait-for 'document.querySelector("#global-alert")?.textContent?.includes("热切换生效") && document.querySelector("#asr-unconfigured-banner").classList.contains("hidden")'`
  `#global-alert` confirms in-process hot-swap, `#asr-unconfigured-banner` hides immediately, and `#settings-active-badge` shows `当前生效：Seed-ASR 2.0`.
- **Full reload: verify masking, zero leaks, and clean PR #99 badges.** Reload the page, re-open `方案配置`, inspect DOM + `<input>.value` + badges, and capture screenshot. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --reload --wait-for 'document.querySelector("#conn-badge")?.textContent?.includes("已连接")' --eval 'document.querySelector("[data-tab=\"settings\"]").click();' --wait-for 'document.querySelector("#tier-radio-seed")?.checked && document.querySelector("#hint-seed-api-key")?.textContent?.includes("9999")' --eval '(() => { const secret = "fake-seed-key-9999"; const htmlLeak = document.documentElement.outerHTML.includes(secret); const inputLeak = Array.from(document.querySelectorAll("input")).some(i => i.value.includes(secret)); const shownDbBadges = Array.from(document.querySelectorAll(".source-badge:not(.hidden)")).map(b => [b.id, b.textContent.trim()]); return { htmlLeak, inputLeak, hint: document.querySelector("#hint-seed-api-key").textContent.trim(), shownDbBadges }; })()' --screenshot /tmp/heard-verify-evidence/tier1-seed-masked.png`
  Verify `htmlLeak: false`, `inputLeak: false`, `#hint-seed-api-key` contains `••••9999`, `#src-asr-mode-seed` reads `Web 已保存`, and `#src-asr-mode-disabled` / `#src-llm-base-url` / `#src-llm-model` / `#src-corr-audio-grounded` are NOT in `shownDbBadges` (all hidden).
- **API & DB readback.** Confirm `GET /api/v1/settings/pipeline` and `GET /api/v1/capabilities` contain zero plaintext secret and show `api_key_configured: true`, `api_key_masked: "••••9999"`, `asr_backend: "seed_asr"`:
  `curl -sf -H 'Authorization: Bearer verify-dummy-token-001' http://127.0.0.1:18087/api/v1/settings/pipeline | grep -v 'fake-seed-key-9999' | grep -q '••••9999'`
  `curl -sf -H 'Authorization: Bearer verify-dummy-token-001' http://127.0.0.1:18087/api/v1/capabilities | grep -q '"asr_backend":"seed_asr"'`
- **Blank-key re-save preservation.** Keep `#cfg-seed-api-key` blank and click `#settings-save-btn`; confirm save succeeds and `GET /api/v1/settings/pipeline` still reports `api_key_configured: true` and `api_key_masked: "••••9999"`.
- **Cross-origin guard (both test and save).** With `#cfg-seed-api-key` still blank, expand `#tier-seed-advanced`, change `#cfg-seed-base-url` to `https://evil-cross-origin.example.com/api/v3/auc/bigmodel`, then click `#test-seed-btn` and `#settings-save-btn`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval '(() => { document.querySelector("#tier-seed-advanced").open = true; const u = document.querySelector("#cfg-seed-base-url"); u.value = "https://evil-cross-origin.example.com/api/v3/auc/bigmodel"; u.dispatchEvent(new Event("input", {bubbles:true})); document.querySelector("#test-seed-btn").click(); })()' --wait-for 'document.querySelector("#test-seed-result")?.textContent?.includes("跨源测试 seed_asr.base_url")' --eval 'document.querySelector("#settings-save-btn").click();' --wait-for 'document.querySelector("#global-alert")?.textContent?.includes("禁止跨源复用已保存密钥")' --screenshot /tmp/heard-verify-evidence/tier1-seed-cross-origin-reject.png`
  Both test and save are rejected in Chinese, and `GET /api/v1/settings/pipeline` confirms `seed_asr.base_url` is still `http://127.0.0.1:19999/api/v3/auc/bigmodel` (unchanged).

## Gotchas

- **Never call real public Volcano endpoints** during verification; always set `#cfg-seed-base-url` to an unreachable loopback address like `http://127.0.0.1:19999/api/v3/auc/bigmodel`.
- **Reload resets the active tab to `统计看板`** — after `--reload`, explicitly click `[data-tab="settings"]` before inspecting `#panel-settings` selectors.
- **Dirty-field payload omission (PR #99):** `buildPipelineSettingsPayload()` intentionally omits untouched default fields, and `isRedundantDBOverride()` suppresses `Web 已保存` on defaults. Seeing `Web 已保存` on untouched `#src-llm-base-url` or `#src-asr-mode-disabled` is a real regression.
