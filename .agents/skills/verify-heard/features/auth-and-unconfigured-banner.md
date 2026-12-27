# Auth and Unconfigured ASR Banner

Authentication protects the embedded Web UI behind the server's Bearer token and guides first-time users with an unconfigured-ASR banner directly to the pipeline settings screen.

## Sub-features

- `auth-empty-token` rejects blank token submission on the client with a clear Chinese alert.
- `auth-invalid-token` rejects a wrong Bearer token with HTTP `401` and displays the failure alert.
- `auth-valid-connect` connects with the valid token, stores it in `sessionStorage` by default, reveals `#workspace`, and persists across full page reload.
- `asr-unconfigured-banner` displays the yellow setup warning when `asr_configured: false` and jumps straight to the `方案配置` tab via `#asr-banner-goto-settings`.
- `asr-env-locked-banner` shows `环境变量锁定` and disables ASR tier radios when `HEARD_ASR_PROVIDER=disabled` is set in the environment.
- `settings-empty-tier1-validation` blocks saving Tier 1 (`seed_asr`) without an API key with HTTP `400` and a Chinese validation error.

## How to get to it (user POV)

- Open `http://127.0.0.1:18087/` in a browser while disconnected (`#empty-auth-state` visible, `#conn-badge` reads `未连接`).
- Use the top-bar token input (`#token-input`) and `连接` (`#connect-btn`) button.
- After connecting with `asr.provider: disabled`, click `前往方案配置 →` (`#asr-banner-goto-settings`) on the yellow banner (`#asr-unconfigured-banner`) or choose the `方案配置` navigation tab (`[data-tab="settings"]`).

## Driving it with browser-mcp (or headless Chrome CDP)

Preconditions:

- Isolated `heard` is healthy on `http://127.0.0.1:18087` with an empty SQLite database, `auth_token: "verify-dummy-token-001"`, and YAML `asr.provider: disabled`.
- Doctor check passed (`GET /api/v1/capabilities` returns `401` without auth and `"asr_configured": false` with auth).
- Headless Chrome CDP is running on `:19222` (or `browser-mcp` is attached without extension interference).

- **Empty token check.** Navigate to `http://127.0.0.1:18087/` and click `#connect-btn` with `#token-input` empty. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --url http://127.0.0.1:18087/ --eval 'document.querySelector("#connect-btn").click();' --wait-for 'document.querySelector("#global-alert")?.textContent?.includes("请输入 Bearer Token")'`
  `#global-alert` displays `请输入 Bearer Token。` and `#workspace` remains hidden.
- **Wrong token check.** Fill `#token-input` with `wrong-token-000` and click `#connect-btn`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval 'document.querySelector("#token-input").value="wrong-token-000"; document.querySelector("#connect-btn").click();' --wait-for 'document.querySelector("#global-alert")?.textContent?.includes("连接失败")'`
  Server responds `401`, `#global-alert` displays `连接失败：unauthorized`, and `#conn-badge` stays `未连接`.
- **Valid token connect & banner check.** Fill `#token-input` with `verify-dummy-token-001` and click `#connect-btn`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval 'document.querySelector("#token-input").value="verify-dummy-token-001"; document.querySelector("#connect-btn").click();' --wait-for 'document.querySelector("#conn-badge")?.textContent?.includes("已连接") && !document.querySelector("#asr-unconfigured-banner").classList.contains("hidden")' --screenshot /tmp/heard-verify-evidence/auth-unconfigured-banner.png`
  `#conn-badge` reads `已连接`, `#workspace` is visible, and `#asr-unconfigured-banner` displays `未配置转写方案（ASR）：当前录音和收件箱音频仍会正常归档排队，选择并配置云端 Seed-ASR 2.0 或本地 CrispASR 后将自动开始转写。`.
- **Reload session persistence.** Reload the page without re-entering the token. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --reload --wait-for 'document.querySelector("#conn-badge")?.textContent?.includes("已连接")'`
  Session remains connected via `sessionStorage` and the token never appears in `location.href`.
- **Banner jump to Settings.** Click `#asr-banner-goto-settings`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval 'document.querySelector("#asr-banner-goto-settings").click();' --wait-for '!document.querySelector("#panel-settings").classList.contains("hidden") && document.querySelector("#tier-radio-disabled")?.checked'`
  `#panel-settings` becomes active and `#tier-radio-disabled` is selected.
- **Empty Tier 1 save validation.** Select `#tier-radio-seed` with `#cfg-seed-api-key` blank and click `#settings-save-btn`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval 'document.querySelector("#tier-radio-seed").click(); document.querySelector("#settings-save-btn").click();' --wait-for 'document.querySelector("#global-alert")?.textContent?.includes("启用 Seed-ASR 2.0")'`
  `PUT /api/v1/settings/pipeline` returns `400` and `#global-alert` displays `保存方案配置失败：启用 Seed-ASR 2.0（档位 1）时必须填写火山引擎 API Key`.
- **Optional `env_locked` check.** Start a separate temp run with `HEARD_ASR_PROVIDER=disabled` in the environment (instead of YAML), open `方案配置`, and verify `#src-asr-mode-disabled` reads `环境变量锁定` while `#tier-radio-seed`, `#tier-radio-local`, and `#tier-radio-disabled` are all `disabled`.

## Gotchas

- **Host Chrome extension detach:** Submitting `#auth-form` (`<input type="password">`) in a host Chrome profile with password-manager extensions triggers `not_debuggable: attach failed: Cannot access a chrome-extension:// URL of different extension` in `browser-mcp`. Switch to isolated headless Chrome with `--disable-extensions`.
- **`HEARD_ASR_PROVIDER=disabled` vs YAML `asr.provider: disabled`:** Passing `HEARD_ASR_PROVIDER=disabled` locks `asr_mode_source` to `env_locked` and disables all tier radios. Only use the env var when specifically testing the locked UI; use YAML `asr.provider: disabled` for hot-swap tests.
- **Console error check:** The `401` wrong-token probe causes browsers to log a failed resource fetch in DevTools console in some setups; verify zero uncaught `pageExceptions` and zero unexpected `consoleErrors` during the valid-connect and settings flows.
