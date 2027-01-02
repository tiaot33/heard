---
name: verify-heard
description: "Drive and verify the real `heard` self-hosted personal audio memory stack end-to-end — embedded Web UI, Go HTTP API (`apps/server`), SQLite persistence, optional `heard-local-infer` CrispASR/WeSpeaker sidecar, and multimodal Ogg Opus refinement — in an isolated temporary runtime without touching any host `:8090` service or user data. Use when verifying UI flows, runtime hot-swap, secret redaction, audio ingestion/refinement, or post-merge regressions in `tiaot33/heard`."
---

# Verify `heard`

Black-box verification recipe for `tiaot33/heard`. Every command runs against isolated ports and temporary data under `/tmp/heard-verify-run` while persisting proof artifacts in `/tmp/heard-verify-evidence`.

**Surfaces covered:**
- Primary: `apps/server` embedded React + `@ui-sdk/react` Web UI (`http://127.0.0.1:18087`, built from `apps/server/web/` into `apps/server/internal/web/dist/` and embedded via `//go:embed dist/*`), UI SDK Agent Bridge / WebMCP (`window.__HEARD_AGENT__`), and HTTP API (`/healthz`, `/api/v1/*`) + SQLite (`heard.db`) side effects.
- Optional local compute sidecar: `apps/local-infer` (`http://127.0.0.1:18091`, reusing `~/.cache/heard-local-infer` read-only with `auto_download: false`).
- Optional multimodal LLM boundary: `.agents/skills/verify-heard/scripts/mock-multimodal-llm.py` (`http://127.0.0.1:18092`, pure Python stdlib) validating `type: "input_audio"`, `format: "ogg"`, and `OggS` magic bytes.
- Out of scope here: native desktop capture (`apps/recorder`, `apps/desktop` — use `/cua-driver` when desktop UI changes) and paid public cloud calls.

**Hard isolation rule:** NEVER touch host `127.0.0.1:8090`, real `data/`, or real API keys. Always record the pre-run `:8090` listener state before launching and verify it is unchanged during Doctor and Cleanup.

---

## Launch

### 1. Prepare directories and record host `:8090` baseline

```sh
RUN_DIR=/tmp/heard-verify-run
EVIDENCE_DIR=/tmp/heard-verify-evidence
mkdir -p "$RUN_DIR/pids" "$RUN_DIR/data" "$RUN_DIR/local-infer-tmp" "$RUN_DIR/chrome-profile" "$EVIDENCE_DIR"

# Record pre-existing :8090 state (empty if nothing is listening, or PID if a host service runs)
lsof -t -iTCP:8090 -sTCP:LISTEN > "$RUN_DIR/host-8090.pid" 2>/dev/null || true
```

### 2. Build embedded Web UI (`dist/*`) and Go binary into `/tmp/heard-verify-run`

`apps/server/internal/web/dist/` is untracked and embedded at compile time via `//go:embed dist/*`; always build the frontend before compiling `heard`:

```sh
(cd apps/server/web && ([ -d node_modules ] || npm ci) && npm run build)
(cd apps/server && go build -o "$RUN_DIR/heard" ./cmd/heard)

# Optional: only needed when driving Tier 2 (local-infer) or full audio pipeline
cargo build --manifest-path apps/local-infer/Cargo.toml --target-dir "$RUN_DIR/cargo-target"
```

### 3. Write isolated config and start `heard` on `127.0.0.1:18087`

Use YAML `asr.provider: disabled` (NOT `HEARD_ASR_PROVIDER=disabled`) when you need Web hot-swap to remain editable while preventing loopback auto-discovery of `:8090`. To specifically verify the `env_locked` UI state (`环境变量锁定`), start with `HEARD_ASR_PROVIDER=disabled` in the environment instead.

```sh
cat > "$RUN_DIR/heard.yaml" <<'EOF'
server:
  listen_addr: "127.0.0.1:18087"
  data_dir: "/tmp/heard-verify-run/data"
  auth_token: "verify-dummy-token-001"
asr:
  provider: "disabled"
pipeline:
  short_episode_max_duration: "0s"
EOF
chmod 600 "$RUN_DIR/heard.yaml"

"$RUN_DIR/heard" serve --config "$RUN_DIR/heard.yaml" > "$RUN_DIR/heard.log" 2>&1 &
echo $! > "$RUN_DIR/pids/heard.pid"
```

### 4. Optional: start `heard-local-infer` on `127.0.0.1:18091` (read-only cache reuse)

Only start when verifying Tier 2 (`tier2-local-crispasr`) or real audio transcription + WeSpeaker voiceprint extraction (`session-detail-and-voiceprint`). Requires cached CrispASR `v0.8.61`, GGUF, and ONNX models in `~/.cache/heard-local-infer`.

```sh
CACHE_ROOT="$HOME/.cache/heard-local-infer"
cat > "$RUN_DIR/local-infer.yaml" <<EOF
server:
  listen_addr: "127.0.0.1:18091"
  temp_dir: "$RUN_DIR/local-infer-tmp"
  preload: false
models:
  cache_dir: "$CACHE_ROOT/models"
  native_lib_dir: "$CACHE_ROOT/native/onnxruntime-osx-arm64-1.22.0/lib"
  crispasr_bin: "$CACHE_ROOT/crispasr/v0.8.61/crispasr"
  auto_download: false
  backend: "vibevoice"
  model_file: "vibevoice-asr-q4_k.gguf"
  aligner_file: "qwen3-forced-aligner-0.6b-q4_k.gguf"
  diarize_method: "native"
  vad_file: "silero_vad.onnx"
  voiceprint_model_id: "wespeaker-cnceleb-resnet34-lm-v1"
  voiceprint_file: "cnceleb_resnet34_LM.onnx"
EOF

"$RUN_DIR/cargo-target/debug/heard-local-infer" --config "$RUN_DIR/local-infer.yaml" > "$RUN_DIR/local-infer.log" 2>&1 &
echo $! > "$RUN_DIR/pids/local-infer.pid"
```

### 5. Optional: start Mock Multimodal LLM on `127.0.0.1:18092`

Only start when verifying Tier 3 (`tier3-audio-refinement`) or full audio correction/summary (`session-detail-and-voiceprint`). Validates OpenAI `input_audio` payloads use `format: "ogg"` with valid `OggS` magic bytes (post-PR #98/#99).

```sh
python3 .agents/skills/verify-heard/scripts/mock-multimodal-llm.py \
  --port 18092 \
  --log "$EVIDENCE_DIR/mock-llm-requests.jsonl" \
  > "$RUN_DIR/mock-llm.log" 2>&1 &
echo $! > "$RUN_DIR/pids/mock-llm.pid"
```

### 6. Wait for usable readiness (not just open sockets)

```sh
# heard is ready when /healthz is ok AND authenticated /api/v1/capabilities responds with JSON
for i in $(seq 1 30); do
  if curl -sf http://127.0.0.1:18087/healthz | grep -q '"ok"' && \
     curl -sf -H 'Authorization: Bearer verify-dummy-token-001' http://127.0.0.1:18087/api/v1/capabilities | grep -q '"asr_configured"'; then
    echo "heard :18087 ready"
    break
  fi
  sleep 0.5
done

# Optional local-infer readiness (verify aligner_backend and voiceprint fields are populated)
if [ -f "$RUN_DIR/pids/local-infer.pid" ]; then
  for i in $(seq 1 30); do
    if curl -sf http://127.0.0.1:18091/healthz | grep -q '"asr_backend"'; then
      echo "local-infer :18091 ready"
      break
    fi
    sleep 0.5
  done
fi

# Optional mock-llm readiness
if [ -f "$RUN_DIR/pids/mock-llm.pid" ]; then
  for i in $(seq 1 20); do
    if curl -sf http://127.0.0.1:18092/healthz | grep -q '"mock-llm"'; then
      echo "mock-llm :18092 ready"
      break
    fi
    sleep 0.2
  done
fi
```

---

## Doctor

Run this read-only pre-flight check before driving any feature, and whenever anything looks wrong:

```sh
RUN_DIR=/tmp/heard-verify-run
TOKEN="verify-dummy-token-001"

# 1. Tracked PIDs match listening sockets
HEARD_PID=$(cat "$RUN_DIR/pids/heard.pid")
kill -0 "$HEARD_PID" && lsof -a -p "$HEARD_PID" -iTCP:18087 -sTCP:LISTEN -n -P

# 2. Host :8090 untouched compared to pre-run baseline
diff -u "$RUN_DIR/host-8090.pid" <(lsof -t -iTCP:8090 -sTCP:LISTEN 2>/dev/null || true) && echo "host :8090 untouched"

# 3. Health + strict CSP + auth gate (401 unauthenticated, 200 authenticated)
curl -sf http://127.0.0.1:18087/healthz; echo ""
curl -sI http://127.0.0.1:18087/ | grep -i "content-security-policy"
UNAUTH_CODE=$(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:18087/api/v1/capabilities)
test "$UNAUTH_CODE" = "401" && echo "auth gate ok (401)"
curl -sf -H "Authorization: Bearer $TOKEN" http://127.0.0.1:18087/api/v1/capabilities; echo ""

# 4. Optional local-infer health contract (includes aligner_backend from PR #99)
if [ -f "$RUN_DIR/pids/local-infer.pid" ]; then
  LI_PID=$(cat "$RUN_DIR/pids/local-infer.pid")
  kill -0 "$LI_PID" && lsof -a -p "$LI_PID" -iTCP:18091 -sTCP:LISTEN -n -P
  curl -sf http://127.0.0.1:18091/healthz; echo ""
fi

# 5. Optional mock LLM health
if [ -f "$RUN_DIR/pids/mock-llm.pid" ]; then
  curl -sf http://127.0.0.1:18092/healthz; echo ""
fi
```

Doctor fails if any tracked PID is dead, `:18087` is owned by a different PID, `:8090` changed, CSP header is missing, unauthenticated `/api/v1/capabilities` does not return `401`, or SQLite failed to initialize.

---

## Drive

Read [`features/README.md`](./features/README.md) first, then follow the exact feature file(s) matching your change.

### Primary harness: `browser-mcp`

Prefer `browser-mcp` for driving `http://127.0.0.1:18087` when host Chrome attaches cleanly:
- Open `http://127.0.0.1:18087/` in a dedicated tab (`open_tab` / `navigate_tab`), drive controls by stable `id`, `data-testid`, ARIA roles/labels, hash routes (`#/sessions`, `#/settings`, `#/drafts`, `#/speakers`, `#/hotwords`, `#/digests`, `#/stats`, `#/usage`, `#/ops/queue`), and `window.__HEARD_AGENT__` via `tab_act` / `js`, observe state via `tab_observe`, and close the tab via `session_finish`.

### Empirical fallback: isolated headless Chrome CDP

**Known host-Chrome trap:** When the host Chrome profile has password-manager or new-tab extensions installed, submitting the `AuthScreen` form (which contains `<input id="heard-auth-token" type="password">`) can cause Chrome to revoke debugger attachment with `not_debuggable: attach failed: Cannot access a chrome-extension:// URL of different extension`.

When that occurs, immediately finish the `browser-mcp` tab (`session_finish`) and launch an isolated headless Chrome instance with extensions disabled:

```sh
RUN_DIR=/tmp/heard-verify-run
"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" \
  --headless=new \
  --disable-extensions \
  --no-first-run \
  --no-default-browser-check \
  --window-size=1440,1080 \
  --user-data-dir="$RUN_DIR/chrome-profile" \
  --remote-debugging-port=19222 \
  about:blank > "$RUN_DIR/chrome.log" 2>&1 &
echo $! > "$RUN_DIR/pids/chrome.pid"

for i in $(seq 1 20); do
  curl -sf http://127.0.0.1:19222/json/version >/dev/null && break
  sleep 0.25
done
```

**React controlled input helper (important!):** Because the new Web UI is built with React 19 controlled inputs, plain `el.value = "..."` will NOT trigger React's `onChange`. In `cdp-drive.mjs --eval`, always set input values via the native `HTMLInputElement.prototype.value` setter before dispatching `input` / `change`:

```js
const setReactInput = (el, value) => {
  const proto = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value");
  proto.set.call(el, value);
  el.dispatchEvent(new Event("input", { bubbles: true }));
};
```

Drive it with the shipped zero-dependency Node 22+ CDP helper (`.agents/skills/verify-heard/scripts/cdp-drive.mjs`):

```sh
# Example: connect through standalone AuthScreen, verify AppShell + Agent Bridge, and save screenshot
node .agents/skills/verify-heard/scripts/cdp-drive.mjs \
  --port 19222 \
  --url http://127.0.0.1:18087/ \
  --eval '(() => { const el = document.querySelector("#heard-auth-token"); Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value").set.call(el, "verify-dummy-token-001"); el.dispatchEvent(new Event("input", { bubbles: true })); document.querySelector("form button[type=submit]").click(); })()' \
  --wait-for 'Boolean(document.querySelector("aside[aria-label=\"主导航侧栏\"]") && window.__HEARD_AGENT__?.getState().authenticated)' \
  --screenshot /tmp/heard-verify-evidence/connected.png
```

**Mandatory screenshot rules:**
- Before capturing screenshots, ensure scroll containers (`window` and `.heard-scroll`) are at top (`window.scrollTo(0, 0)` is built into `cdp-drive.mjs --screenshot`).
- For responsive verification (desktop `1440×1080` and mobile `390×844`), verify zero horizontal overflow (`document.documentElement.scrollWidth <= window.innerWidth`).

### Key routes, Agent Bridge & stable selectors (`apps/server/web/src/`)

| Area | Routes / Selectors / Bridge APIs |
|---|---|
| **Hash Routes** | `#/sessions`, `#/sessions/:id`, `#/digests`, `#/stats`, `#/drafts`, `#/speakers`, `#/hotwords`, `#/settings`, `#/usage`, `#/ops/queue`, `#/ops/storage`, `#/ops/engines`, `#/ops/sync`, `#/upload` |
| **Agent Bridge / WebMCP** | `window.__HEARD_AGENT__.getState()`, `window.__HEARD_AGENT__.navigate(target)`, `window.__HEARD_AGENT__.agent.snapshot()`, `window.__HEARD_AGENT__.agent.query(...)`, `window.__HEARD_AGENT__.agent.act(...)`; WebMCP registers `snapshot` / `query` / `act` via `document.modelContext.registerTool` when available |
| **AuthScreen (Isolated)** | `#heard-auth-token` (`data-agent-secret`), `#heard-remember-token`, `[data-testid="auth-error-banner"]`, `form button[type="submit"]` |
| **AppShell & Banners** | `aside[aria-label="主导航侧栏"]`, `[aria-label="已连接，点击断开"]`, `[data-testid="mobile-disconnect-btn"]`, `[data-testid="rail-drafts-badge"]`, `[data-testid="asr-unconfigured-banner"]`, `[data-testid="budget-tripped-banner"]`, `nav[aria-label="系统设置与运维二级导航"]` |
| **Settings — Tier 1 (Seed-ASR)** | `[data-testid="settings-page"]`, `[data-testid="asr-radio-seed_asr"]`, `[data-testid="asr-panel-seed_asr"]`, `#settings-seed-key` (`[data-testid="input-seed-api-key"]`, `data-agent-secret`), `#settings-seed-res`, `#settings-seed-url`, `[data-testid="secret-configured-hint"]`, `.settings-source-tag` |
| **Settings — Tier 2 (local-infer)** | `[data-testid="asr-radio-local_infer"]`, `[data-testid="asr-panel-local_infer"]`, `#settings-local-url`, `#settings-local-key` (`[data-testid="input-local-infer-api-key"]`), `[data-testid="asr-radio-disabled"]`, `[data-testid="env-locked-notice"]` |
| **Settings — Base LLM & Tier 3** | `#settings-llm-model`, `#settings-llm-key` (`[data-testid="input-llm-api-key"]`), `#settings-llm-url`, `[data-testid="corr-radio-off"]`, `[data-testid="corr-radio-text_sparse"]`, `[data-testid="corr-radio-audio_grounded"]`, `[data-testid="audio-mode-auto"]`, `[data-testid="audio-mode-manual"]`, `[data-testid="settings-save-btn"]`, `[data-testid="settings-revert-btn"]`, `[data-testid="settings-save-error"]` |
| **Sessions & Filter** | `[data-testid="sessions-rail-slot"]`, `[data-testid="rail-active-chips"]`, `[data-testid="desktop-filter-popover"]`, `#sess-filter-app`, `#sess-filter-speaker`, `#sess-filter-tag`, `#sess-filter-date`, `[data-testid="desktop-session-workbench"]`, `[data-testid="session-detail-header"]`, `[data-testid="pending-drafts-chip"]`, `[data-testid="toolbar-toggle-diffs-btn"]`, `[data-testid="transcript-list"]` |
| **Digests, Stats, Drafts, Speakers, Usage, Ops, Upload** | `[data-testid="digest-timezone"]`, `[data-testid="stats-timezone"]`, `[data-testid="stats-drafts-card"]`, `[data-testid="drafts-workbench"]`, `[data-testid="drafts-session-focus-banner"]`, `[data-testid="speakers-workbench"]`, `[data-testid="usage-page"]`, `input[aria-label="选择要批量上传的音频文件"]` |

---

## Evidence

Store all proof artifacts in `/tmp/heard-verify-evidence/` (a separate directory outside `/tmp/heard-verify-run/` so Cleanup never deletes evidence).

Proof standards:
1. **Exercise the real user path** — click real Web UI buttons/forms and upload via the UI; do not bypass UI validation with internal DB writes.
2. **Capture action + resulting state + persistence** — capture before/after actions, full-page screenshots after `location.reload()` where persistence matters, console error counts (`0`), CSP violation counts (`0`), and relevant API/DB readbacks.
3. **Verify side effects** — check SQLite tables (`runtime_settings`, `transcript_segments.words_json`, `speaker_embeddings`, `sessions`) with `sqlite3 /tmp/heard-verify-run/data/heard.db` and check mock LLM request logs (`mock-llm-requests.jsonl`) when testing Tier 3.
4. **Verify zero plaintext secrets** — scan `document.documentElement.outerHTML`, all `<input>.value`, `JSON.stringify(window.__HEARD_AGENT__?.agent.snapshot())`, `GET /api/v1/settings/pipeline`, `heard.log`, and screenshots to confirm zero dummy API keys appear unmasked.
5. **Mocks only at production external boundaries** — only mock external paid LLMs (`:18092`) or use an unreachable loopback URL (`http://127.0.0.1:19999/...`) for paid cloud ASR connectivity errors.

---

## Cleanup

Tear down ONLY the PIDs created by this run. **NEVER** use `pkill` or `killall` by process name (doing so can kill a user's running `heard` or `heard-local-infer` on `:8090` or their host Chrome).

```sh
RUN_DIR=/tmp/heard-verify-run
EVIDENCE_DIR=/tmp/heard-verify-evidence

# 1. Kill only tracked PIDs
for pidfile in "$RUN_DIR"/pids/*.pid; do
  [ -f "$pidfile" ] || continue
  pid=$(cat "$pidfile")
  if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
    kill "$pid" 2>/dev/null || true
    for _ in $(seq 1 20); do
      kill -0 "$pid" 2>/dev/null || break
      sleep 0.1
    done
    kill -9 "$pid" 2>/dev/null || true
  fi
done

# 2. Verify test ports are released and host :8090 is untouched
for port in 18087 18091 18092 19222; do
  if lsof -iTCP:"$port" -sTCP:LISTEN -n -P >/dev/null 2>&1; then
    echo "ERROR: port $port still listening!" >&2
    exit 1
  fi
done
diff -u "$RUN_DIR/host-8090.pid" <(lsof -t -iTCP:8090 -sTCP:LISTEN 2>/dev/null || true) && echo "host :8090 untouched"

# 3. Remove temp runtime dir (NEVER remove EVIDENCE_DIR)
rm -rf "$RUN_DIR"

# 4. Confirm evidence survives and repo tree is clean
ls -la "$EVIDENCE_DIR"
git status --short
```

---

## Helpers

All shipped helper scripts are directly executable:

1. **`.agents/skills/verify-heard/scripts/mock-multimodal-llm.py`** — Pure Python stdlib mock OpenAI `/v1/chat/completions` server for Tier 3 & audio-grounded correction verification. Validates `input_audio` payloads use `format: "ogg"` and decode to `OggS` magic bytes, logs structured audit entries to `--log`, and returns deterministic sparse correction & summary JSON.
   ```sh
   python3 .agents/skills/verify-heard/scripts/mock-multimodal-llm.py --port 18092 --log /tmp/heard-verify-evidence/mock-llm-requests.jsonl
   ```
2. **`.agents/skills/verify-heard/scripts/cdp-drive.mjs`** — Zero-dependency Node 22+ Chrome DevTools Protocol driver for isolated headless Chrome (`--remote-debugging-port=19222`). Supports `--url`, `--reload`, `--eval`, `--wait-for`, `--upload <selector>=<path>`, `--screenshot <path>` (always scrolls to `(0, 0)` first), and prints console/page error counts.
   ```sh
   node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --url http://127.0.0.1:18087/ --eval '...' --screenshot /tmp/heard-verify-evidence/out.png
   ```

---

## Maintenance

Use `/maintain-verification-skill` periodically (or after major Web UI / API / health-contract changes) to keep this skill and [`features/`](./features/README.md) honest. During maintenance, strictly separate:
- **Doc / selector drift** (update the skill or feature map),
- **Harness gap** (fix the test scaffolding), and
- **Real product regression** (report it — NEVER weaken a journey or silently edit product code during verification upkeep).
