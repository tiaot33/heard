# Tier 2: Local CrispASR (`heard-local-infer`)

Tier 2 connects `heard` to an isolated `heard-local-infer` node, surfaces live device / ASR / word-level aligner (`aligner_backend`) / WeSpeaker voiceprint status inline in `#/settings` and `#/ops/queue`, hot-swaps ASR + voiceprint without restarting the server, and preserves an explicit `disabled` ASR override across unrelated settings saves.

## Sub-features

- `local-infer-probe-with-aligner` tests connectivity to `:18091` inside `[data-testid="asr-panel-local_infer"]` and shows device, `asr_backend`, inline `aligner_backend` status, and WeSpeaker voiceprint info.
- `local-infer-hotswap` switches `asr_mode` to `local_infer` in-process with zero restart, updating `/api/v1/capabilities` (`asr_backend: "local_infer"`, `local_infer_active: true`) and `/api/v1/voiceprint/status` (`enabled: true`, `mode: "http"`, `model_id: "wespeaker-cnceleb-resnet34-lm-v1"`).
- `local-infer-ops-strip` reflects live node status, `asr_backend`, and `aligner_backend` inside `#/ops/queue` (`section[aria-label="本地推理算力节点"]`) and `#/ops/engines`.
- `disabled-override-persistence` preserves an explicit `[data-testid="asr-radio-disabled"]` (`暂不启用转写`) choice in SQLite across subsequent unrelated saves (such as editing Base LLM) instead of silently reverting to loopback `:8090` auto-discovery.

## How to get to it (user POV)

- Connect to `http://127.0.0.1:18087/` and open `#/settings` (`方案配置`).
- Select `[data-testid="asr-radio-local_infer"]` (`本地推理节点 (local-infer)`), enter `http://127.0.0.1:18091` in `#settings-local-url`, click `测试连接` inside `[data-testid="asr-panel-local_infer"]`, then click `[data-testid="settings-save-btn"]` (`保存并立即生效`).
- Navigate to `#/ops/queue` and `#/ops/engines` to inspect the live compute-node strip and engine details.

## Driving it with browser-mcp (or headless Chrome CDP)

Preconditions:

- Isolated `heard` is running on `:18087` and connected in the browser.
- Isolated `heard-local-infer` is running on `127.0.0.1:18091` (read-only cache reuse, `auto_download: false`) and Doctor confirms `:18091/healthz` returns `asr_backend`, `aligner_backend`, `vad_backend`, and `voiceprint_model_id`.
- Host `:8090` baseline is unchanged.

- **Probe `:18091` and verify inline `aligner_backend` status.** Open `#/settings`, select `[data-testid="asr-radio-local_infer"]`, fill `#settings-local-url` with `http://127.0.0.1:18091`, and click `测试连接`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --url 'http://127.0.0.1:18087/#/settings' --wait-for 'Boolean(document.querySelector("[data-testid=\"asr-radio-local_infer\"]"))' --eval '(() => { document.querySelector("[data-testid=\"asr-radio-local_infer\"]").click(); setTimeout(() => { const u = document.querySelector("#settings-local-url"); Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value").set.call(u, "http://127.0.0.1:18091"); u.dispatchEvent(new Event("input", { bubbles: true })); const btn = Array.from(document.querySelectorAll("[data-testid=\"asr-panel-local_infer\"] button")).find(b => b.textContent.includes("测试连接")); btn?.click(); }, 50); })()' --wait-for 'document.querySelector("[data-testid=\"asr-panel-local_infer\"] .settings-test-result")?.textContent?.includes("在线")'`
  The panel's test result and node telemetry display online status, `asr_backend`, and `aligner_backend`.
- **Save & prove zero-restart hot-swap.** Click `[data-testid="settings-save-btn"]`, wait for save completion, and verify API readbacks:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval 'document.querySelector("[data-testid=\"settings-save-btn\"]").click();' --wait-for 'document.querySelector("[data-testid=\"settings-save-btn\"]")?.disabled' --screenshot /tmp/heard-verify-evidence/tier2-local-saved.png`
  Wait ~1s for background `ProbeOnce` to bring monitor online, then verify:
  `curl -sf -H 'Authorization: Bearer verify-dummy-token-001' http://127.0.0.1:18087/api/v1/capabilities | grep -q '"local_infer_active":true'`
  `curl -sf -H 'Authorization: Bearer verify-dummy-token-001' http://127.0.0.1:18087/api/v1/settings/pipeline | grep -q '"aligner_backend"'`
  `curl -sf -H 'Authorization: Bearer verify-dummy-token-001' http://127.0.0.1:18087/api/v1/voiceprint/status | grep -q '"enabled":true'`
- **Check Ops compute-node strip.** Navigate to `#/ops/queue` (`window.__HEARD_AGENT__.navigate({ route: "ops", opsSubtab: "queue" })`) and confirm `section[aria-label="本地推理算力节点"]` displays `在线待命` (or `推理中`) along with `http://127.0.0.1:18091` and the `asr_backend` / `aligner_backend` stack.
- **Verify explicit `disabled` override persistence.** On an instance started WITHOUT explicit YAML `asr.provider` (default auto-discovery mode), select `[data-testid="asr-radio-disabled"]` and save -> confirm `GET /api/v1/settings/pipeline` reports `"asr_mode":"disabled","asr_mode_source":"db"` -> then modify an unrelated field (e.g. `#settings-llm-model`) and save again -> confirm `asr_mode` stays `"disabled"` and its source tag keeps `Web 已保存` instead of falling back to auto-discovery.

## Gotchas

- **Cached model precondition:** If `~/.cache/heard-local-infer` does not contain CrispASR `v0.8.61`, `vibevoice-asr-q4_k.gguf`, `qwen3-forced-aligner-0.6b-q4_k.gguf`, `silero_vad.onnx`, and `cnceleb_resnet34_LM.onnx`, report this feature blocked rather than enabling `auto_download: true` during verification.
- **Brief probe window after hot-swap:** `LocalInferMonitor.Reconfigure` resets `online: false` until the background `ProbeOnce` finishes (usually `<500ms` on loopback). Poll `/api/v1/voiceprint/status` for `enabled: true` instead of reading synchronously at `t=0ms`.
- **Never point `#settings-local-url` at `127.0.0.1:8090`:** Always use the isolated `:18091` instance.
