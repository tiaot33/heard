# Auth and Unconfigured ASR Banner

Authentication isolates the entire embedded Web UI behind a standalone split `AuthScreen` until the Bearer token validates, then guides first-time users with a context-aware unconfigured-ASR banner directly to `#/settings`.

## Sub-features

- `auth-nav-isolation` hides all navigation (`aside[aria-label="主导航侧栏"]`) and data views while unauthenticated; `window.__HEARD_AGENT__.getState().authenticated` is `false`.
- `auth-empty-token` rejects blank token submission on the client with a clear Chinese alert in `[data-testid="auth-error-banner"]`.
- `auth-invalid-token` rejects a wrong Bearer token with HTTP `401` and displays a localized Chinese alert (never bare `"unauthorized"`).
- `auth-valid-connect` connects with the valid token, persists to `localStorage` or `sessionStorage` per `#heard-remember-token`, reveals `aside[aria-label="主导航侧栏"]`, and survives full page reload without leaking the token into `location.href`.
- `asr-unconfigured-banner` displays `[data-testid="asr-unconfigured-banner"]` when `asr_configured: false`, jumps straight to `#/settings` via `前往方案配置 →`, and automatically hides itself on `#/settings`.
- `asr-env-locked-banner` shows `[data-testid="env-locked-notice"]` (`环境变量锁定`) and disables ASR tier radios when `HEARD_ASR_PROVIDER=disabled` is set in the environment.
- `settings-empty-tier1-validation` blocks saving Tier 1 (`seed_asr`) without an API key with HTTP `400` and a Chinese validation error in `[data-testid="settings-save-error"]`.

## How to get to it (user POV)

- Open `http://127.0.0.1:18087/` while disconnected (standalone `AuthScreen` renders `连接个人语音记忆库`).
- Enter token into `#heard-auth-token`, optionally toggle `#heard-remember-token` (`在这台设备上记住登录状态`), and click `验证并进入控制台`.
- After connecting with `asr.provider: disabled`, click `前往方案配置 →` inside `[data-testid="asr-unconfigured-banner"]` or navigate to `#/settings` via the rail gear icon (`[aria-label="系统设置与运维"]`).

## Driving it with browser-mcp (or headless Chrome CDP)

Preconditions:

- Isolated `heard` is healthy on `http://127.0.0.1:18087` with an empty SQLite database, `auth_token: "verify-dummy-token-001"`, and YAML `asr.provider: disabled`.
- Doctor check passed (`GET /api/v1/capabilities` returns `401` without auth and `"asr_configured": false` with auth).
- Headless Chrome CDP is running on `:19222` (or `browser-mcp` is attached without extension interference).

- **Unauthenticated isolation & empty token check.** Navigate to `http://127.0.0.1:18087/`, verify `aside[aria-label="主导航侧栏"]` does NOT exist, and submit with `#heard-auth-token` empty. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --url http://127.0.0.1:18087/ --eval 'document.querySelector("form button[type=submit]").click();' --wait-for 'document.querySelector("[data-testid=\"auth-error-banner\"]")?.textContent?.includes("请输入访问令牌") && !document.querySelector("aside[aria-label=\"主导航侧栏\"]")'`
  `[data-testid="auth-error-banner"]` displays `请输入访问令牌后再连接。` and the navigation rail remains completely absent.
- **Wrong token check.** Fill `#heard-auth-token` with `wrong-token-000` (using native value setter) and submit. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval '(() => { const el = document.querySelector("#heard-auth-token"); Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value").set.call(el, "wrong-token-000"); el.dispatchEvent(new Event("input", { bubbles: true })); document.querySelector("form button[type=submit]").click(); })()' --wait-for 'document.querySelector("[data-testid=\"auth-error-banner\"]")?.textContent?.includes("访问令牌无效")'`
  Server responds `401`, `[data-testid="auth-error-banner"]` shows a localized Chinese error (never bare `unauthorized`), and `window.__HEARD_AGENT__.getState().authenticated` stays `false`.
- **Valid token connect & banner check.** Fill `#heard-auth-token` with `verify-dummy-token-001` and submit. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval '(() => { const el = document.querySelector("#heard-auth-token"); Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value").set.call(el, "verify-dummy-token-001"); el.dispatchEvent(new Event("input", { bubbles: true })); document.querySelector("form button[type=submit]").click(); })()' --wait-for 'Boolean(document.querySelector("aside[aria-label=\"主导航侧栏\"]") && document.querySelector("[data-testid=\"asr-unconfigured-banner\"]") && window.__HEARD_AGENT__?.getState().authenticated)' --screenshot /tmp/heard-verify-evidence/auth-unconfigured-banner.png`
  AppShell renders, `[data-testid="asr-unconfigured-banner"]` is visible on `#/sessions`, and `location.href` never contains the token.
- **Reload session persistence.** Reload the page without re-entering the token. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --reload --wait-for 'Boolean(document.querySelector("aside[aria-label=\"主导航侧栏\"]") && window.__HEARD_AGENT__?.getState().authenticated)'`
  Session stays connected and zero plaintext token appears in `location.href`.
- **Banner jump to Settings (auto-hides banner).** Click `前往方案配置 →` inside `[data-testid="asr-unconfigured-banner"]`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval 'document.querySelector("[data-testid=\"asr-unconfigured-banner\"] button").click();' --wait-for 'location.hash === "#/settings" && Boolean(document.querySelector("[data-testid=\"settings-page\"]")) && !document.querySelector("[data-testid=\"asr-unconfigured-banner\"]")'`
  `[data-testid="settings-page"]` opens, `[data-testid="asr-unconfigured-banner"]` auto-hides on `#/settings`, and `[data-testid="asr-radio-disabled"]` is selected.
- **Empty Tier 1 save validation.** Select `[data-testid="asr-radio-seed_asr"]` with `#settings-seed-key` blank and click `[data-testid="settings-save-btn"]`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval 'document.querySelector("[data-testid=\"asr-radio-seed_asr\"]").click();' --wait-for '!document.querySelector("[data-testid=\"settings-save-btn\"]")?.disabled' --eval 'document.querySelector("[data-testid=\"settings-save-btn\"]").click();' --wait-for 'document.querySelector("[data-testid=\"settings-save-error\"]")?.textContent?.includes("Seed-ASR 2.0")'`
  `PUT /api/v1/settings/pipeline` returns `400` and `[data-testid="settings-save-error"]` displays the Chinese validation message.
- **Optional `env_locked` check.** Start a separate temp run with `HEARD_ASR_PROVIDER=disabled` in the environment (instead of YAML), open `#/settings`, and verify `[data-testid="env-locked-notice"]` is visible, `.settings-source-tag[data-locked="true"]` reads `环境变量锁定`, and `[data-testid="asr-radio-seed_asr"]`, `[data-testid="asr-radio-local_infer"]`, `[data-testid="asr-radio-disabled"]` are all disabled.

## Gotchas

- **Host Chrome extension detach:** Submitting `AuthScreen` (`<input id="heard-auth-token" type="password">`) in a host Chrome profile with password-manager extensions triggers `not_debuggable: attach failed: Cannot access a chrome-extension:// URL of different extension` in `browser-mcp`. Switch to isolated headless Chrome with `--disable-extensions`.
- **`HEARD_ASR_PROVIDER=disabled` vs YAML `asr.provider: disabled`:** Passing `HEARD_ASR_PROVIDER=disabled` locks `asr_mode_source` to `env_locked` and disables all tier radios. Only use the env var when specifically testing the locked UI; use YAML `asr.provider: disabled` for hot-swap tests.
- **Console error check:** The `401` wrong-token probe causes browsers to log a failed resource fetch in DevTools console in some setups; verify zero uncaught `pageExceptions`, zero CSP violations, and zero unexpected `consoleErrors` during the valid-connect and settings flows.
