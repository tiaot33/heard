# `heard` Verification Feature Map

This directory is the maintained source for verifying the user-facing behavior of `heard` (`apps/server` embedded React + `@ui-sdk/react` Web UI, UI SDK Agent Bridge / WebMCP, HTTP API, SQLite persistence, and optional `heard-local-infer` + multimodal refinement boundaries). Read this index before driving the app, then follow the matching feature file(s).

## Baseline preconditions

- Build the embedded frontend first (`cd apps/server/web && npm run build`) and launch an isolated `heard` instance at `http://127.0.0.1:18087` using a disposable data directory `/tmp/heard-verify-run/data` and dummy token `verify-dummy-token-001` (YAML `asr.provider: disabled`, `pipeline.short_episode_max_duration: 0s`) per `../SKILL.md`.
- Record the host `:8090` listener baseline before launch and never connect to or stop any host `:8090` service.
- Run the **Doctor** check in `../SKILL.md` and confirm `:18087/healthz`, strict CSP header (`style-src 'self'; script-src 'self'`), `401` unauthenticated gate, and authenticated `/api/v1/capabilities`.
- Start optional `:18091` (`heard-local-infer`, read-only model cache, `auto_download: false`) and `:18092` (`mock-multimodal-llm.py`) only when required by a feature's `Preconditions:`.
- Never drive an instance not started by this verification run.

## Driving conventions

- Prefer `browser-mcp` against `http://127.0.0.1:18087`; if host Chrome password-manager extensions trigger `not_debuggable: attach failed: Cannot access a chrome-extension:// URL of different extension` on `AuthScreen` (`#heard-auth-token`) submit, close the tab with `session_finish` and switch cleanly to isolated headless Chrome (`--remote-debugging-port=19222`) via `../scripts/cdp-drive.mjs`.
- Use the stable `id`, `data-testid`, ARIA labels, hash routes (`#/sessions`, `#/settings`, `#/drafts`, `#/speakers`, `#/digests`, `#/stats`, `#/usage`, `#/ops/queue`), and `window.__HEARD_AGENT__` from `apps/server/web/src/` rather than brittle coordinates or legacy DOM IDs.
- For React controlled `<input>` elements in `cdp-drive.mjs --eval`, set values via `Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value").set.call(el, val)` followed by `el.dispatchEvent(new Event("input", { bubbles: true }))`.
- Always run `window.scrollTo(0, 0)` before full-page screenshots (`cdp-drive.mjs --screenshot` does this automatically) and check zero horizontal overflow on both desktop (`1440×1080`) and mobile (`390×844`).
- Never leak dummy secrets into DOM `outerHTML`, `<input>.value`, `window.__HEARD_AGENT__.agent.snapshot()`, API responses, logs, or screenshots.

## Proof and skip reporting

- Capture the user action, resulting UI state (including full-page reload where persistence matters), and backend/SQLite side effects.
- Save all screenshots and logs under `/tmp/heard-verify-evidence/` (outside `/tmp/heard-verify-run/` so Cleanup never removes proof).
- If a precondition is unmet (for example, cached GGUF/ONNX models are absent on the machine), report the feature as skipped/blocked with the exact unmet precondition — never weaken the journey to force a pass.

## Feature entry contract

Each feature file starts with an H1 title and one summary paragraph, then uses exactly four H2 sections in this order:

1. `Sub-features` — short IDs with one line per user-visible behavior.
2. `How to get to it (user POV)` — every user entry point.
3. `Driving it with browser-mcp (or headless Chrome CDP)` — `Preconditions:` followed by labeled action/command/result bullets.
4. `Gotchas` — empirical traps that can waste or invalidate a run.

## Features

- [Auth & Unconfigured ASR Banner](./auth-and-unconfigured-banner.md) — standalone `AuthScreen` isolation, empty/invalid token localized Chinese errors, valid Bearer connection, unconfigured ASR banner auto-hide on `#/settings`, `env_locked` state, and empty-form validation.
- [Tier 1: Seed-ASR 2.0](./tier1-seed-asr.md) — secret masking (`••••XXXX`), `data-agent-secret` hygiene, blank-key preservation on re-save, cross-origin test/save guard, and clean `Web 已保存` source tags.
- [Tier 2: Local CrispASR](./tier2-local-crispasr.md) — inline `aligner_backend` & WeSpeaker status, zero-restart hot-swap, `#/ops/queue` compute node strip, and explicit `disabled` override persistence across unrelated saves.
- [Tier 3: Audio-Grounded Refinement](./tier3-audio-refinement.md) — Ogg Opus (`format: "ogg"`, `OggS`) `input_audio` probe & 4-minute 16kHz Ogg Opus window contract, `auto`/`manual` mode persistence.
- [Session Detail, Words & Voiceprint](./session-detail-and-voiceprint.md) — global Upload drawer audio upload, `words_json` DB monotonicity & default API omission, WeSpeaker 256-dim extraction, overflow-menu `重跑音频精校` rerun, and raw-text immutability.
- [Cross-Module Flows & Agent Bridge](./cross-module-and-agent-bridge.md) — all 6 cross-module drilldown links (Stats unknown-app/window, Digests citations/speakers, Speakers sessions, Session pending drafts focus, Usage/Ops queue jumps, Global Upload drawer), UI SDK Agent Bridge / WebMCP state & actions, strict CSP zero errors, and dual-viewport screenshots.
