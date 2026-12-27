# Tier 2: Local CrispASR (`heard-local-infer`)

Tier 2 connects `heard` to an isolated `heard-local-infer` node, surfaces live device / ASR / word-level aligner (`aligner_backend`) / WeSpeaker voiceprint status inline, hot-swaps ASR + voiceprint without restarting the server, and preserves an explicit `disabled` ASR override across unrelated settings saves.

## Sub-features

- `local-infer-probe-with-aligner` (PR #99) tests connectivity to `:18091` and shows device, `asr_backend`, inline `词级对齐：<aligner_backend>` (or `词级对齐：未启用`), and `声纹：wespeaker-...` in `#tier-local-node-status`.
- `local-infer-hotswap` switches `asr_mode` to `local_infer` in-process with zero restart, updating `/api/v1/capabilities` (`asr_backend: "local_infer"`, `local_infer_active: true`) and `/api/v1/voiceprint/status` (`enabled: true`, `mode: "http"`, `model_id: "wespeaker-cnceleb-resnet34-lm-v1"`).
- `local-infer-ops-card` reflects the same `aligner_backend` badge inside `任务与同步` (`[data-tab="ops"]` -> `#compute-node-ops-card`).
- `disabled-override-persistence` (PR #99) preserves an explicit `暂不启用转写（仅归档排队）` (`#tier-radio-disabled`) choice in SQLite across subsequent unrelated saves (such as editing Base LLM) instead of silently reverting to loopback `:8090` auto-discovery.

## How to get to it (user POV)

- Connect to `http://127.0.0.1:18087/` and open `方案配置` (`[data-tab="settings"]`).
- Select `档位 2 · 隐私纯本地（local-infer + CrispASR）` (`#tier-radio-local`), enter `http://127.0.0.1:18091` in `#cfg-local-url`, click `测试连接` (`#test-local-btn`), then click `保存并立即生效` (`#settings-save-btn`).
- Inspect `#tier-local-node-status` in `方案配置` and `#compute-node-ops-card` in `任务与同步` (`[data-tab="ops"]`).

## Driving it with browser-mcp (or headless Chrome CDP)

Preconditions:

- Isolated `heard` is running on `:18087` and connected in the browser.
- Isolated `heard-local-infer` is running on `127.0.0.1:18091` (read-only cache reuse, `auto_download: false`) and Doctor confirms `:18091/healthz` returns `asr_backend`, `aligner_backend`, `vad_backend`, and `voiceprint_model_id`.
- Host `:8090` baseline is unchanged.

- **Probe `:18091` and verify inline `aligner_backend` status.** Open `方案配置`, select `#tier-radio-local`, fill `#cfg-local-url` with `http://127.0.0.1:18091`, and click `#test-local-btn`. Run:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval '(() => { document.querySelector("[data-tab=\"settings\"]").click(); document.querySelector("#tier-radio-local").click(); const u = document.querySelector("#cfg-local-url"); u.value = "http://127.0.0.1:18091"; u.dispatchEvent(new Event("input", {bubbles:true})); document.querySelector("#test-local-btn").click(); })()' --wait-for 'document.querySelector("#test-local-result")?.textContent?.includes("连接成功：heard-local-infer 在线") && document.querySelector("#tier-local-node-status")?.textContent?.includes("词级对齐：")'`
  `#test-local-result` includes `词级对齐：crispasr/qwen3-forced-aligner-0.6b-q4_k.gguf` (when aligner is enabled), and `#tier-local-node-status` shows `节点在线`, `后端：crispasr/vibevoice/...`, `词级对齐：...`, and `声纹：wespeaker-cnceleb-resnet34-lm-v1`.
- **Save & prove zero-restart hot-swap.** Click `#settings-save-btn`, wait for success alert, reload, and verify API readbacks:
  `node .agents/skills/verify-heard/scripts/cdp-drive.mjs --port 19222 --eval 'document.querySelector("#settings-save-btn").click();' --wait-for 'document.querySelector("#global-alert")?.textContent?.includes("热切换生效")' --screenshot /tmp/heard-verify-evidence/tier2-local-saved.png`
  Wait ~1s for background `ProbeOnce` to bring monitor online, then verify:
  `curl -sf -H 'Authorization: Bearer verify-dummy-token-001' http://127.0.0.1:18087/api/v1/capabilities | grep -q '"local_infer_active":true'`
  `curl -sf -H 'Authorization: Bearer verify-dummy-token-001' http://127.0.0.1:18087/api/v1/settings/pipeline | grep -q '"aligner_backend"'`
  `curl -sf -H 'Authorization: Bearer verify-dummy-token-001' http://127.0.0.1:18087/api/v1/voiceprint/status | grep -q '"enabled":true'`
- **Check Ops compute-node card.** Click `[data-tab="ops"]` and confirm `#compute-node-ops-card` renders `在线`, `词级对齐: crispasr/qwen3-forced-aligner-0.6b-q4_k.gguf`, and `声纹: wespeaker-cnceleb-resnet34-lm-v1 (256d)`.
- **Verify explicit `disabled` override persistence (PR #99).** On an instance started WITHOUT explicit YAML `asr.provider` (default auto-discovery mode), select `#tier-radio-disabled` and save -> confirm `GET /api/v1/settings/pipeline` reports `"asr_mode":"disabled","asr_mode_source":"db"` -> then modify an unrelated field (e.g. `#cfg-llm-model`) and save again -> confirm `asr_mode` stays `"disabled"` and `#src-asr-mode-disabled` keeps `Web 已保存` instead of falling back to auto-discovery.

## Gotchas

- **Cached model precondition:** If `~/.cache/heard-local-infer` does not contain CrispASR `v0.8.61`, `vibevoice-asr-q4_k.gguf`, `qwen3-forced-aligner-0.6b-q4_k.gguf`, `silero_vad.onnx`, and `cnceleb_resnet34_LM.onnx`, report this feature blocked rather than enabling `auto_download: true` during verification.
- **Brief probe window after hot-swap:** `LocalInferMonitor.Reconfigure` resets `online: false` until the background `ProbeOnce` finishes (usually `<500ms` on loopback). Poll `/api/v1/voiceprint/status` for `enabled: true` instead of reading synchronously at `t=0ms`.
- **Never point `#cfg-local-url` at `127.0.0.1:8090`:** Always use the isolated `:18091` instance.
