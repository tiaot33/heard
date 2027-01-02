# Tier 1: Seed-ASR 2.0

Tier 1 configures Volcano Engine Seed-ASR 2.0 through `#/settings` with strict secret hygiene (masked display, zero plaintext echo in DOM/inputs/Agent Bridge snapshot, blank-key preservation on re-save, cross-origin exfiltration protection) and clean per-field `Web 已保存` source tags.

## Sub-features

- `seed-connectivity-error-redaction` reports a clear Chinese diagnostic when probing an unreachable loopback URL without echoing the API key.
- `seed-save-and-hotswap` saves Tier 1 into SQLite `runtime_settings`, dismisses `[data-testid="asr-unconfigured-banner"]` across routes, and activates `seed_asr` without restarting `heard`.
- `seed-mask-after-reload` shows only masked tail digits (`已安全存储（••••9999）`) after full page reload and never leaks plaintext keys in DOM, `<input>.value`, `window.__HEARD_AGENT__.agent.snapshot()`, or `GET /api/v1/settings/pipeline`.
- `seed-clean-source-badges` shows `Web 已保存` ONLY on explicitly saved fields, NOT on untouched default fields.
- `seed-blank-key-preserve` keeps the previously saved API key intact when re-saving an unrelated change with `#settings-seed-key` left blank.
- `seed-cross-origin-guard` blocks both `测试连接` and `保存并立即生效` when `Base URL` changes origin while `#settings-seed-key` is left blank, preventing saved-secret exfiltration.

## How to get to it (user POV)

- Connect to `http://127.0.0.1:18087/` and open `#/settings` (`方案配置`).
- Select `[data-testid="asr-radio-seed_asr"]` (`Seed-ASR 2.0`), fill `#settings-seed-key` and `#settings-seed-url` (inside `[data-testid="asr-panel-seed_asr"]`), click `测试连接` inside the panel, and save with `[data-testid="settings-save-btn"]` (`保存并立即生效`).

## Driving it with browser-mcp (or headless Chrome CDP)

Preconditions:

- Isolated `heard` is running on `http://127.0.0.1:18087` with YAML `asr.provider: disabled`, connected in the browser with `verify-dummy-token-001`, and `#/settings` is open.
- No service is listening on `127.0.0.1:19999` (unreachable loopback URL avoids touching paid public Volcano endpoints).

- **Fill Tier 1 & probe unreachable loopback.** Select `[data-testid="asr-radio-seed_asr"]`, enter dummy key `fake-seed-key-9999` into `#settings-seed-key` and loopback URL `http://127.0.0.1:19999/api/v3/auc/bigmodel` into `#settings-seed-url`, then click the panel's `测试连接` button. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --url 'http://127.0.0.1:18087/#/settings' --wait-for 'Boolean(document.querySelector("[data-testid=\"asr-radio-seed_asr\"]"))' --eval '(() => { const set = (sel, v) => { const el = document.querySelector(sel); Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value").set.call(el, v); el.dispatchEvent(new Event("input", { bubbles: true })); }; document.querySelector("[data-testid=\"asr-radio-seed_asr\"]").click(); setTimeout(() => { set("#settings-seed-key", "fake-seed-key-9999"); set("#settings-seed-url", "http://127.0.0.1:19999/api/v3/auc/bigmodel"); const btn = Array.from(document.querySelectorAll("[data-testid=\"asr-panel-seed_asr\"] button")).find(b => b.textContent.includes("测试连接")); btn?.click(); }, 50); })()' --wait-for 'document.querySelector("[data-testid=\"asr-panel-seed_asr\"] .settings-test-result")?.textContent?.includes("连接火山引擎 Seed-ASR 失败")'`
  The inline `.settings-test-result` displays a Chinese connection-refused diagnostic and does NOT contain `fake-seed-key-9999`.
- **Save & verify zero-restart hot-swap.** Click `[data-testid="settings-save-btn"]`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval 'document.querySelector("[data-testid=\"settings-save-btn\"]").click();' --wait-for 'document.querySelector("[data-testid=\"settings-save-btn\"]")?.disabled && document.querySelector("[data-testid=\"secret-configured-hint\"]")?.textContent?.includes("9999")'`
  The dirty changes panel clears (`settings-save-btn` returns to disabled clean state), `[data-testid="secret-configured-hint"]` displays `••••9999`, and navigating to `#/sessions` confirms `[data-testid="asr-unconfigured-banner"]` is gone.
- **Full reload: verify masking, zero leaks (including Agent Bridge), and clean source tags.** Reload on `#/settings`, inspect DOM + `<input>.value` + Agent Bridge snapshot + source tags, and capture screenshot. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --url 'http://127.0.0.1:18087/#/settings' --reload --wait-for 'document.querySelector("[data-testid=\"secret-configured-hint\"]")?.textContent?.includes("9999")' --eval '(() => { const secret = "fake-seed-key-9999"; const htmlLeak = document.documentElement.outerHTML.includes(secret); const inputLeak = Array.from(document.querySelectorAll("input")).some(i => i.value.includes(secret)); const agentLeak = JSON.stringify(window.__HEARD_AGENT__?.agent.snapshot() || []).includes(secret); const dbTags = Array.from(document.querySelectorAll(".settings-source-tag")).filter(el => el.textContent.includes("Web 已保存")).length; return { htmlLeak, inputLeak, agentLeak, dbTags }; })()' --screenshot /tmp/heard-verify-evidence/tier1-seed-masked.png`
  Verify `htmlLeak: false`, `inputLeak: false`, `agentLeak: false`, and `dbTags` only counts the saved Seed-ASR fields (never untouched LLM/correction defaults).
- **API readback.** Confirm `GET /api/v1/settings/pipeline` and `GET /api/v1/capabilities` contain zero plaintext secret and show `api_key_configured: true`, `api_key_masked: "••••9999"`, `asr_backend: "seed_asr"`:
  `curl -sf -H 'Authorization: Bearer verify-dummy-token-001' http://127.0.0.1:18087/api/v1/settings/pipeline | grep -v 'fake-seed-key-9999' | grep -q '••••9999'`
  `curl -sf -H 'Authorization: Bearer verify-dummy-token-001' http://127.0.0.1:18087/api/v1/capabilities | grep -q '"asr_backend":"seed_asr"'`
- **Blank-key re-save preservation.** Keep `#settings-seed-key` blank, change `#settings-seed-res` (or toggle an unrelated setting) and save; confirm `GET /api/v1/settings/pipeline` still reports `api_key_configured: true` and `api_key_masked: "••••9999"`.
- **Cross-origin guard (both test and save).** With `#settings-seed-key` blank, change `#settings-seed-url` to `https://evil-cross-origin.example.com/api/v3/auc/bigmodel`, then click `测试连接` and `[data-testid="settings-save-btn"]`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval '(() => { const u = document.querySelector("#settings-seed-url"); Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value").set.call(u, "https://evil-cross-origin.example.com/api/v3/auc/bigmodel"); u.dispatchEvent(new Event("input", { bubbles: true })); const btn = Array.from(document.querySelectorAll("[data-testid=\"asr-panel-seed_asr\"] button")).find(b => b.textContent.includes("测试连接")); btn?.click(); })()' --wait-for 'document.querySelector("[data-testid=\"asr-panel-seed_asr\"] .settings-test-result")?.textContent?.includes("跨源测试 seed_asr.base_url")' --eval 'document.querySelector("[data-testid=\"settings-save-btn\"]").click();' --wait-for 'document.querySelector("[data-testid=\"settings-save-error\"]")?.textContent?.includes("禁止跨源复用已保存密钥")' --screenshot /tmp/heard-verify-evidence/tier1-seed-cross-origin-reject.png`
  Both test and save are rejected in Chinese, and `GET /api/v1/settings/pipeline` confirms `seed_asr.base_url` is still `http://127.0.0.1:19999/api/v3/auc/bigmodel` (unchanged).

## Gotchas

- **Never call real public Volcano endpoints** during verification; always set `#settings-seed-url` to an unreachable loopback address like `http://127.0.0.1:19999/api/v3/auc/bigmodel`.
- **Hash route survives reload:** Unlike the legacy UI, `#/settings` persists across `--reload` via `window.location.hash`.
- **Dirty-field payload omission:** `buildPipelineUpdatePayload()` intentionally omits untouched default fields, and `isRedundantDBOverride()` suppresses `Web 已保存` on defaults. Seeing `Web 已保存` on untouched LLM or correction fields is a real regression.
