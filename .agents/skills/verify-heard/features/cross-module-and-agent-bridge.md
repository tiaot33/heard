# Cross-Module Flows, Agent Bridge / WebMCP & Responsive Shell

Verifies all 6 cross-module navigation/drilldown links end-to-end, Phase 0 placeholder cleanup, UI SDK Agent Bridge / WebMCP state & action safety, strict CSP compliance, and zero-overflow rendering across desktop (`1440×1080`) and mobile (`390×844`).

## Sub-features

- `stats-drilldown-full-params` clicking `source_app` (including `未标注应用` -> `source_app=unknown`), `source_type`, `kind`, or `tag` on `#/stats` navigates to `#/sessions` with `from`, `to`, `granularity`, and the dimension filter genuinely applied to `GET /api/v1/sessions` and shown as clearable chips in `[data-testid="rail-active-chips"]`.
- `digests-citation-and-speaker` clicking a citation chip on `#/digests` lands directly on `#/sessions/:id`; clicking a participant lands on `#/sessions?speaker=...` and filters the timeline without requiring a search query `q`.
- `speakers-sessions-drilldown` clicking `查看 N 场会话` on `#/speakers` navigates to `#/sessions?speaker=...` with real filtered sessions and clearable speaker chip.
- `session-pending-drafts-focus` clicking `[data-testid="pending-drafts-chip"]` in session detail navigates to `#/drafts?session_id=:id`, auto-focuses the session's pending draft in the inspector, and renders `[data-testid="drafts-session-focus-banner"]`.
- `usage-and-ops-session-links` clicking a linked session in `#/usage` call ledger or `#/ops/queue` jobs table navigates directly to `#/sessions/:id`.
- `global-upload-drawer` clicking `上传` from any route opens the non-blocking Upload drawer without losing the current route, uploads audio, and offers `直达会话` / `查看队列`.
- `filter-popover-no-placeholder-toast` clicking `[aria-label="筛选条件"]` on `#/sessions` opens `[data-testid="desktop-filter-popover"]` cleanly with ZERO Phase 0 placeholder toast.
- `agent-bridge-and-csp` verifies `window.__HEARD_AGENT__.getState()`, `window.__HEARD_AGENT__.navigate(...)`, `window.__HEARD_AGENT__.agent.snapshot()` / `act()`, zero secret leakage, zero console errors, and zero CSP violations under `style-src 'self'; script-src 'self'`.

## How to get to it (user POV)

- Navigate across `#/stats`, `#/digests`, `#/speakers`, `#/sessions`, `#/drafts`, `#/settings`, `#/usage`, and `#/ops/queue` using the left rail, `⌘K` command menu, or `window.__HEARD_AGENT__.navigate(...)`.
- Open the global `上传` button from any route (desktop rail footer, desktop collapsed topbar, or mobile topbar).

## Driving it with browser-mcp (or headless Chrome CDP)

Preconditions:

- Isolated `heard` is running on `http://127.0.0.1:18087` and authenticated in the browser.
- Database contains at least 2 completed sessions (one with a named `source_app` and bound speaker + pending draft, one with empty `source_app` so `未标注应用` appears in `#/stats`).

- **Verify strict CSP & Agent Bridge baseline.** On `#/sessions`, check `window.__HEARD_AGENT__` state and verify zero CSP errors and zero inline `style=` / `onclick=` in initial HTML:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --url 'http://127.0.0.1:18087/#/sessions' --wait-for 'Boolean(window.__HEARD_AGENT__?.getState().authenticated)' --eval '(() => ({ state: window.__HEARD_AGENT__.getState(), sdkCount: window.__HEARD_AGENT__.agent.snapshot().length, overflow: document.documentElement.scrollWidth > window.innerWidth }))()'`
  Confirm `authenticated: true`, `sdkCount > 0`, `overflow: false`, and zero console/page errors.
- **Verify sidebar filter icon has no Phase 0 toast.** Click `[aria-label="筛选条件"]` on `#/sessions`, assert `[data-testid="desktop-filter-popover"]` opens and `document.body.textContent` does NOT include `Phase 1`.
- **Verify Stats → Sessions drilldown (including `未标注应用` & rolling window).** Open `#/stats?granularity=7d`, click `未标注应用`, assert URL contains `source_app=unknown`, `granularity=7d`, `from=`, `to=`, `[data-testid="rail-active-chips"]` shows `未标注应用` and `近 7 天`, and clicking `清空` restores all sessions.
- **Verify Speakers / Digests → Sessions speaker filter without `q`.** Open `#/speakers`, click `查看 N 场会话`, assert URL is `#/sessions?speaker=...`, `[data-testid="rail-active-chips"]` shows `说话人: ...`, and the list is filtered without typing into search.
- **Verify Session Detail → Drafts focus.** Open a session with pending drafts, click `[data-testid="pending-drafts-chip"]`, assert URL is `#/drafts?session_id=...` and `[data-testid="drafts-session-focus-banner"]` is visible with the matching draft focused.
- **Verify Usage / Ops Queue → Session Detail & Global Upload Drawer.** Navigate to `#/usage` and `#/ops/queue`, click a linked session to land on `#/sessions/:id`; click `上传` while on `#/settings` to confirm the Upload drawer opens while `location.hash` remains `#/settings`.
- **Verify dual-viewport zero overflow.** Capture desktop (`1440×1080`) and mobile (`390×844`) screenshots across core routes into `/tmp/heard-verify-evidence/`, confirming `document.documentElement.scrollWidth <= window.innerWidth` on every screen.

## Gotchas

- **Empty database vs seeded data:** Stats dimension rows (`未标注应用`, `source_type`, `tag`) and session pending drafts require at least one completed session (and pending draft) in the isolated SQLite DB; seed via real Web UI upload or `POST /api/v1/ingest/upload` + API draft creation on the isolated `:18087` server.
- **Mobile bottom dock:** On mobile (`390×844`), entering `#/sessions/:id` intentionally hides the floating Liquid Glass bottom nav via `useHideMobileBottomNav` so the docked mini-player never overlaps the bottom dock.
