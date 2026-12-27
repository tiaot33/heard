# `heard` Verification Feature Map

This directory is the maintained source for verifying the user-facing behavior of `heard` (`apps/server` Web UI, HTTP API, SQLite persistence, and optional `heard-local-infer` + multimodal refinement boundaries). Read this index before driving the app, then follow the matching feature file(s).

## Baseline preconditions

- Launch an isolated `heard` instance at `http://127.0.0.1:18087` using a disposable data directory `/tmp/heard-verify-run/data` and dummy token `verify-dummy-token-001` (YAML `asr.provider: disabled`, `pipeline.short_episode_max_duration: 0s`) per `../SKILL.md`.
- Record the host `:8090` listener baseline before launch and never connect to or stop any host `:8090` service.
- Run the **Doctor** check in `../SKILL.md` and confirm `:18087/healthz`, `401` unauthenticated gate, and authenticated `/api/v1/capabilities`.
- Start optional `:18091` (`heard-local-infer`, read-only model cache, `auto_download: false`) and `:18092` (`mock-multimodal-llm.py`) only when required by a feature's `Preconditions:`.
- Never drive an instance not started by this verification run.

## Driving conventions

- Prefer `browser-mcp` against `http://127.0.0.1:18087`; if host Chrome password-manager extensions trigger `not_debuggable: attach failed: Cannot access a chrome-extension:// URL of different extension` on `#auth-form` submit, close the tab with `session_finish` and switch cleanly to isolated headless Chrome (`--remote-debugging-port=19222`) via `../scripts/cdp-drive.mjs`.
- Use the exact element IDs and `data-tab` attributes from `apps/server/internal/web/static/index.html` rather than brittle text matches or coordinates.
- Always run `window.scrollTo(0, 0)` before full-page screenshots (`cdp-drive.mjs --screenshot` does this automatically) so the sticky `.topbar` does not cover mid-page content.
- Never leak dummy secrets into DOM `outerHTML`, `<input>.value`, API responses, logs, or screenshots.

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

- [Auth & Unconfigured ASR Banner](./auth-and-unconfigured-banner.md) — empty/invalid token errors, valid Bearer connection, unconfigured ASR banner navigation, `env_locked` state, and empty-form validation.
- [Tier 1: Seed-ASR 2.0](./tier1-seed-asr.md) — secret masking (`••••XXXX`), blank-key preservation on re-save, cross-origin test/save guard, and clean `Web 已保存` badges (post-PR #99).
- [Tier 2: Local CrispASR](./tier2-local-crispasr.md) — inline `aligner_backend` & WeSpeaker status (post-PR #99), zero-restart hot-swap, and explicit `disabled` override persistence across unrelated saves (post-PR #99).
- [Tier 3: Audio-Grounded Refinement](./tier3-audio-refinement.md) — Ogg Opus (`format: "ogg"`, `OggS`) `input_audio` probe & 4-minute 16kHz Ogg Opus window contract (post-PR #98/#99), `auto`/`manual` mode persistence.
- [Session Detail, Words & Voiceprint](./session-detail-and-voiceprint.md) — real audio upload, `words_json` DB monotonicity & default API omission, WeSpeaker 256-dim extraction, `#rerun-correct-btn` (`音频精校`) rerun, and raw-text immutability.
