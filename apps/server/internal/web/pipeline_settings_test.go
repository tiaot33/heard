package web

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPipelineSettingsCardsAndSessionAudioRefineButtonNodeVM(t *testing.T) {
	jsRaw, err := fs.ReadFile(staticEmbedFS, "static/app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	htmlRaw, err := fs.ReadFile(staticEmbedFS, "static/index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	if strings.Contains(string(htmlRaw), "CrispASR") {
		t.Fatalf("index.html still contains stale CrispASR label")
	}
	if strings.Contains(string(jsRaw), "CrispASR") {
		t.Fatalf("app.js still contains stale CrispASR label")
	}

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	script := `
const assert = require("node:assert/strict");
const fs = require("node:fs");
const vm = require("node:vm");

// Parse real element IDs and initial class lists strictly from index.html so
// document.getElementById returns null for any non-existent ID.
const html = fs.readFileSync(process.argv[3], "utf8");
const htmlElementClasses = new Map();
for (const m of html.matchAll(/<[a-zA-Z][^>]*\bid="([^"]+)"[^>]*>/g)) {
  const tag = m[0];
  const id = m[1];
  const clsMatch = /\bclass="([^"]*)"/.exec(tag);
  const classes = clsMatch ? clsMatch[1].trim().split(/\s+/).filter(Boolean) : [];
  htmlElementClasses.set(id, classes);
}
assert.ok(htmlElementClasses.size > 40, "expected to parse real DOM IDs from index.html");

function makeClassList(initial = []) {
  const set = new Set(initial);
  return {
    _set: set,
    add: (...cs) => cs.forEach((c) => { if (c) set.add(c); }),
    remove: (...cs) => cs.forEach((c) => set.delete(c)),
    toggle: (c, force) => {
      if (force === undefined) {
        if (set.has(c)) { set.delete(c); return false; }
        set.add(c); return true;
      }
      if (force) set.add(c); else set.delete(c);
      return Boolean(force);
    },
    contains: (c) => set.has(c),
  };
}

function makeEl(id = "", initialClasses = []) {
  const classList = makeClassList(initialClasses);
  const el = {
    id,
    value: "",
    checked: false,
    disabled: false,
    textContent: "",
    placeholder: "",
    title: "",
    dataset: {},
    style: {},
    children: [],
    listeners: {},
    classList,
    get className() {
      return Array.from(classList._set).join(" ");
    },
    set className(val) {
      classList._set.clear();
      for (const c of String(val || "").trim().split(/\s+/).filter(Boolean)) {
        classList._set.add(c);
      }
    },
    setAttribute(k, v) { this[k] = v; },
    getAttribute(k) { return this[k] || ""; },
    removeAttribute(k) { delete this[k]; },
    addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); },
    appendChild(child) { this.children.push(child); return child; },
    replaceChildren(...nodes) { this.children = nodes; },
    querySelectorAll() { return []; },
    querySelector() { return null; },
    pause() {},
    load() {},
    reset() {},
    isConnected: true,
  };
  return el;
}

const byId = new Map();
const getEl = (id) => {
  if (!htmlElementClasses.has(id)) return null;
  if (!byId.has(id)) byId.set(id, makeEl(id, htmlElementClasses.get(id)));
  return byId.get(id);
};

// Strictness check: unknown IDs MUST return null instead of auto-fabricating fake nodes.
assert.equal(getEl("does-not-exist-in-index-html"), null);
assert.equal(getEl("src-asr-mode"), null, "legacy src-asr-mode ID must no longer exist");

// Wire segmented buttons and tabs so querySelectorAll works realistically.
const modeAutoBtn = getEl("corr-mode-auto");
assert.ok(modeAutoBtn);
modeAutoBtn.dataset.corrAudioMode = "auto";
const modeManualBtn = getEl("corr-mode-manual");
assert.ok(modeManualBtn);
modeManualBtn.dataset.corrAudioMode = "manual";

const rerunCorrectBtn = getEl("rerun-correct-btn");
assert.ok(rerunCorrectBtn);
rerunCorrectBtn.dataset.rerunStage = "correct";
getEl("detail-rerun-bar").querySelectorAll = (sel) =>
  sel === "[data-rerun-stage]" ? [rerunCorrectBtn] : [];

const tabSettings = makeEl("", ["tab"]);
tabSettings.dataset.tab = "settings";
const tabSessions = makeEl("", ["tab"]);
tabSessions.dataset.tab = "sessions";
const panelSettings = getEl("panel-settings");
panelSettings.dataset.panel = "settings";
const panelSessions = getEl("panel-sessions");
panelSessions.dataset.panel = "sessions";

function makeStorage() {
  const map = new Map();
  return {
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => map.set(k, String(v)),
    removeItem: (k) => map.delete(k),
  };
}

const sessionStorage = makeStorage();
const localStorage = makeStorage();
sessionStorage.setItem("heard_bearer_token", "vm-tok");

let capsAudioGrounded = true;
let putPayloads = [];
let testPayloads = [];
let rerunPayloads = [];
let nextLocalInferTestDetails = {
  device: "metal",
  asr_backend: "mlx/vibevoice/VibeVoice-ASR-8bit",
  diarizer_backend: "mlx/native",
  aligner_backend: "mlx/Qwen3-ForcedAligner-0.6B-bf16",
};

let settingsSnapshot = {
  asr_mode: "seed_asr",
  asr_mode_source: "db",
  seed_asr: {
    api_key_configured: true,
    api_key_masked: "••••abcd",
    api_key_source: "db",
    resource_id: "volc.seedasr.auc",
    resource_id_source: "default",
    base_url: "https://openspeech.bytedance.com/api/v3/auc/bigmodel",
    base_url_source: "default",
  },
  local_infer: {
    url: "http://127.0.0.1:8090",
    url_source: "env_locked",
    api_key_configured: false,
    api_key_masked: "",
    api_key_source: "default",
    node: {
      online: true,
      device: "metal",
      asr_backend: "mlx/vibevoice/VibeVoice-ASR-8bit",
      diarizer_backend: "mlx/native",
      aligner_backend: "mlx/Qwen3-ForcedAligner-0.6B-bf16",
    },
  },
  llm: {
    base_url: "https://api.example.com/v1",
    base_url_source: "yaml",
    api_key_configured: true,
    api_key_masked: "••••9999",
    api_key_source: "env_locked",
    model: "gemini-2.5-flash",
    model_source: "yaml",
    reasoning_effort: "",
    reasoning_effort_source: "default",
  },
  correction: {
    enabled: true,
    enabled_source: "db",
    audio_grounded: true,
    audio_grounded_source: "db",
    audio_mode: "manual",
    audio_mode_source: "db",
    base_url: "",
    base_url_effective: "https://api.example.com/v1",
    base_url_source: "default",
    api_key_configured: false,
    api_key_effective_configured: true,
    api_key_masked: "",
    api_key_source: "default",
    model: "",
    model_effective: "gemini-2.5-flash",
    model_source: "default",
    reasoning_effort: "",
    reasoning_effort_effective: "",
    reasoning_effort_source: "default",
  },
  readiness: {
    asr_configured: true,
    asr_backend: "seed_asr",
    seed_asr_ready: true,
    local_infer_ready: true,
    llm_ready: true,
    correction_ready: true,
    audio_grounded_ready: true,
  },
  updated_at: "2026-12-27T01:20:00Z",
};

const nodeText = (el) => (el.children || []).map((c) => c.textContent || "").join(" | ");

const fetchFn = async (url, opts = {}) => {
  const method = (opts.method || "GET").toUpperCase();
  if (url.startsWith("/api/v1/capabilities")) {
    return {
      ok: true,
      status: 200,
      text: async () => JSON.stringify({
        asr_configured: true,
        asr_backend: "seed_asr",
        correction_enabled: true,
        correction_audio_grounded: capsAudioGrounded,
        correction_audio_mode: "manual",
      }),
    };
  }
  if (url === "/api/v1/settings/pipeline" && method === "GET") {
    return { ok: true, status: 200, text: async () => JSON.stringify(settingsSnapshot) };
  }
  if (url === "/api/v1/settings/pipeline" && method === "PUT") {
    const parsed = JSON.parse(opts.body || "{}");
    putPayloads.push(parsed);
    return { ok: true, status: 200, text: async () => JSON.stringify(settingsSnapshot) };
  }
  if (url === "/api/v1/settings/pipeline/test" && method === "POST") {
    const parsed = JSON.parse(opts.body || "{}");
    testPayloads.push(parsed);
    if (parsed.target === "local_infer") {
      return {
        ok: true,
        status: 200,
        text: async () => JSON.stringify({
          ok: true,
          target: "local_infer",
          latency_ms: 19,
          message: "连接成功",
          details: nextLocalInferTestDetails,
        }),
      };
    }
    return {
      ok: true,
      status: 200,
      text: async () => JSON.stringify({ ok: true, target: parsed.target, latency_ms: 42, message: "连接与鉴权通过" }),
    };
  }
  if (url.startsWith("/api/v1/sessions/sess-1/rerun") && method === "POST") {
    rerunPayloads.push(JSON.parse(opts.body || "{}"));
    return { ok: true, status: 200, text: async () => JSON.stringify({ job_id: "job-rerun-1" }) };
  }
  if (url === "/api/v1/sessions/sess-1" && method === "GET") {
    return {
      ok: true,
      status: 200,
      text: async () => JSON.stringify({
        session_id: "sess-1",
        title: "需求讨论",
        status: "done",
        asr_provider: "seed_asr",
        correction_mode: "audio_grounded",
        audio_assets: [],
        speakers: [],
        tags: [],
        key_conclusions: [],
      }),
    };
  }
  if (url.startsWith("/api/v1/sessions/sess-1/transcript")) {
    return { ok: true, status: 200, text: async () => JSON.stringify({ entries: [], page: 1, total_pages: 0 }) };
  }
  if (url.startsWith("/api/v1/sessions")) {
    return {
      ok: true,
      status: 200,
      text: async () => JSON.stringify({
        sessions: [{ session_id: "sess-1", title: "需求讨论", status: "done", started_at: "2026-12-27T01:00:00Z" }],
      }),
    };
  }
  if (url.startsWith("/api/v1/web/audio-session")) {
    return { ok: true, status: 200, text: async () => JSON.stringify({ session_id: "as-1", expires_in_seconds: 3600 }) };
  }
  if (url.startsWith("/api/v1/stats")) {
    return { ok: true, status: 200, text: async () => JSON.stringify({ session_count: 1, total_duration_ms: 60000 }) };
  }
  return { ok: true, status: 200, text: async () => JSON.stringify({ count: 0, speakers: [], enabled: false }) };
};

const document = {
  readyState: "complete",
  visibilityState: "visible",
  getElementById: getEl,
  createElement: () => makeEl(),
  querySelectorAll: (sel) => {
    if (sel === ".tab") return [tabSettings, tabSessions];
    if (sel === ".panel") return [panelSettings, panelSessions];
    if (sel === "[data-corr-audio-mode]") return [modeAutoBtn, modeManualBtn];
    if (sel === "[data-rerun-stage]") return [rerunCorrectBtn];
    return [];
  },
  addEventListener() {},
};

const sandbox = {
  window: {},
  document,
  sessionStorage,
  localStorage,
  fetch: fetchFn,
  Headers: class Headers {
    constructor(init = {}) { this.map = new Map(Object.entries(init)); }
    set(k, v) { this.map.set(k, v); }
    get(k) { return this.map.get(k); }
  },
  URLSearchParams,
  console,
  setTimeout: () => 1,
  clearTimeout: () => {},
  Date,
  Intl,
  Number,
  Math,
  JSON,
  Uint32Array,
  Uint8Array,
  Int32Array,
  DataView,
};
sandbox.window = sandbox;

const code = fs.readFileSync(process.argv[2], "utf8");
vm.runInNewContext(code, sandbox);

(async () => {
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));

  // Switch to settings tab -> loads /api/v1/settings/pipeline
  tabSettings.listeners.click[0]();
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));

  assert.equal(getEl("tier-radio-seed").checked, true, "tier 1 radio should be checked");
  assert.equal(getEl("cfg-seed-api-key").value, "", "password input must never contain plaintext key");
  assert.match(getEl("hint-seed-api-key").textContent, /••••abcd/, "masked hint should display");
  assert.equal(getEl("cfg-local-url").disabled, true, "env_locked local_infer.url must be disabled");
  assert.equal(getEl("src-local-url").textContent, "环境变量锁定", "env_locked badge text");
  assert.equal(getEl("cfg-llm-api-key").disabled, true, "env_locked llm.api_key must be disabled");
  assert.equal(getEl("cfg-corr-audio-grounded").checked, true, "tier 3 audio_grounded should be checked");
  assert.equal(modeManualBtn.classList.contains("active"), true, "manual mode button should be active");

  // E1: asr_mode_source badge must sit on the active Tier 1 card, NOT on the unchecked disabled row.
  assert.equal(getEl("src-asr-mode-seed").textContent, "Web 已保存");
  assert.equal(getEl("src-asr-mode-seed").classList.contains("hidden"), false);
  assert.equal(getEl("src-asr-mode-local").classList.contains("hidden"), true);
  assert.equal(getEl("src-asr-mode-disabled").classList.contains("hidden"), true);
  assert.equal(getEl("src-asr-mode-disabled").textContent, "");

  // E2: Tier 2 inline node status must show real MLX aligner_backend when present.
  const statusWithAligner = nodeText(getEl("tier-local-node-status"));
  assert.match(statusWithAligner, /mlx\/vibevoice\/VibeVoice-ASR-8bit/);
  assert.match(statusWithAligner, /词级对齐：mlx\/Qwen3-ForcedAligner-0\.6B-bf16/);

  // Save with blank key fields -> PUT must omit blank api_key, untouched defaults, and env_locked fields.
  await getEl("pipeline-settings-form").listeners.submit[0]({ preventDefault() {} });
  await new Promise((r) => setImmediate(r));
  assert.equal(putPayloads.length, 1);
  assert.equal(putPayloads[0].asr_mode, "seed_asr");
  assert.equal(putPayloads[0].seed_asr, undefined, "untouched default seed_asr fields with blank key should be omitted");
  assert.equal(putPayloads[0].local_infer, undefined, "env_locked local_infer.url with blank key should be omitted");
  assert.equal(putPayloads[0].llm.api_key, undefined, "env_locked llm api_key must be omitted");

  // Connectivity test button triggers POST /api/v1/settings/pipeline/test and renders diagnostic message.
  await getEl("test-seed-btn").listeners.click[0]();
  await new Promise((r) => setImmediate(r));
  assert.equal(testPayloads.length, 1);
  assert.equal(testPayloads[0].target, "seed_asr");
  assert.match(getEl("test-seed-result").textContent, /连接与鉴权通过/);

  // E2: local_infer test WITHOUT aligner_backend must NOT claim ForcedAligner and must say 未启用.
  nextLocalInferTestDetails = {
    device: "metal",
    asr_backend: "mlx/vibevoice/VibeVoice-ASR-8bit",
  };
  await getEl("test-local-btn").listeners.click[0]();
  await new Promise((r) => setImmediate(r));
  const statusWithoutAligner = nodeText(getEl("tier-local-node-status"));
  assert.match(statusWithoutAligner, /mlx\/vibevoice\/VibeVoice-ASR-8bit/);
  assert.doesNotMatch(statusWithoutAligner, /ForcedAligner/);
  assert.match(statusWithoutAligner, /词级对齐：未启用/);

  // Switch to sessions tab, open sess-1 -> verify ASR/correction badges + 音频精校 button reusing /rerun.
  tabSessions.listeners.click[0]();
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  const sessItemBtn = getEl("sessions-list").children.find((n) => n.listeners && n.listeners.click);
  assert.ok(sessItemBtn, "session list button should exist");
  sessItemBtn.listeners.click[0]();
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));

  assert.equal(getEl("detail-asr-badge").textContent, "Seed-ASR 2.0");
  assert.equal(getEl("detail-corr-badge").textContent, "已音频精校");
  assert.equal(rerunCorrectBtn.textContent, "音频精校", "rerun button must be labeled 音频精校 when audio_grounded is enabled");

  await rerunCorrectBtn.listeners.click[0]();
  await new Promise((r) => setImmediate(r));
  assert.equal(rerunPayloads.length, 1);
  assert.equal(rerunPayloads[0].stage, "correct");

  // E1 clean-server regression: saving ONLY Tier 1 from default state must omit all
  // untouched LLM / Tier 3 / local_infer fields and never stamp empty fields Web 已保存.
  settingsSnapshot = {
    asr_mode: "disabled",
    asr_mode_source: "default",
    seed_asr: {
      api_key_configured: false,
      api_key_masked: "",
      api_key_source: "default",
      resource_id: "volc.seedasr.auc",
      resource_id_source: "default",
      base_url: "https://openspeech.bytedance.com/api/v3/auc/bigmodel",
      base_url_source: "default",
    },
    local_infer: {
      url: "http://127.0.0.1:8090",
      url_source: "default",
      api_key_configured: false,
      api_key_masked: "",
      api_key_source: "default",
      node: {
        online: true,
        device: "metal",
        asr_backend: "mlx/vibevoice/VibeVoice-ASR-8bit",
      },
    },
    llm: {
      base_url: "",
      base_url_source: "default",
      api_key_configured: false,
      api_key_masked: "",
      api_key_source: "default",
      model: "",
      model_source: "default",
      reasoning_effort: "",
      reasoning_effort_source: "default",
    },
    correction: {
      enabled: false,
      enabled_source: "default",
      audio_grounded: false,
      audio_grounded_source: "default",
      audio_mode: "auto",
      audio_mode_source: "default",
      base_url: "",
      base_url_effective: "",
      base_url_source: "default",
      api_key_configured: false,
      api_key_effective_configured: false,
      api_key_masked: "",
      api_key_source: "default",
      model: "",
      model_effective: "",
      model_source: "default",
      reasoning_effort: "",
      reasoning_effort_effective: "",
      reasoning_effort_source: "default",
    },
    readiness: {
      asr_configured: false,
      asr_backend: "",
      seed_asr_ready: false,
      local_infer_ready: true,
      llm_ready: false,
      correction_ready: false,
      audio_grounded_ready: false,
    },
  };
  tabSettings.listeners.click[0]();
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));

  // Online node without aligner_backend on initial GET render must show 词级对齐：未启用.
  assert.match(nodeText(getEl("tier-local-node-status")), /词级对齐：未启用/);
  assert.doesNotMatch(nodeText(getEl("tier-local-node-status")), /ForcedAligner/);

  // Select Tier 1 + fill API key only.
  getEl("tier-radio-seed").checked = true;
  getEl("tier-radio-local").checked = false;
  getEl("tier-radio-disabled").checked = false;
  getEl("cfg-seed-api-key").value = "volc-clean-tier1-key-9999";

  // Simulate backend response after Tier 1-only save: only asr_mode & seed_asr.api_key are db.
  settingsSnapshot = {
    ...settingsSnapshot,
    asr_mode: "seed_asr",
    asr_mode_source: "db",
    seed_asr: {
      ...settingsSnapshot.seed_asr,
      api_key_configured: true,
      api_key_masked: "••••9999",
      api_key_source: "db",
    },
    readiness: {
      ...settingsSnapshot.readiness,
      asr_configured: true,
      asr_backend: "seed_asr",
      seed_asr_ready: true,
    },
  };

  await getEl("pipeline-settings-form").listeners.submit[0]({ preventDefault() {} });
  await new Promise((r) => setImmediate(r));
  assert.equal(putPayloads.length, 2);
  assert.deepEqual(putPayloads[1], {
    asr_mode: "seed_asr",
    seed_asr: { api_key: "volc-clean-tier1-key-9999" },
  }, "Tier 1-only save must NOT send untouched default LLM/Tier 3/local_infer fields");

  // Verify badges after Tier 1-only save: active Tier 1 shows Web 已保存; empty fields & disabled row stay hidden.
  assert.equal(getEl("src-asr-mode-seed").textContent, "Web 已保存");
  assert.equal(getEl("src-asr-mode-seed").classList.contains("hidden"), false);
  assert.equal(getEl("src-seed-api-key").textContent, "Web 已保存");
  assert.equal(getEl("src-seed-api-key").classList.contains("hidden"), false);
  for (const hiddenBadgeId of [
    "src-asr-mode-disabled",
    "src-asr-mode-local",
    "src-seed-resource-id",
    "src-seed-base-url",
    "src-local-url",
    "src-local-api-key",
    "src-llm-provider",
    "src-llm-base-url",
    "src-llm-api-key",
    "src-llm-model",
    "src-llm-reasoning-effort",
    "src-corr-enabled",
    "src-corr-audio-grounded",
    "src-corr-audio-mode",
    "src-corr-provider",
    "src-corr-base-url",
    "src-corr-api-key",
    "src-corr-model",
    "src-corr-reasoning-effort",
  ]) {
    const node = getEl(hiddenBadgeId);
    assert.ok(node, "expected real badge ID in index.html: " + hiddenBadgeId);
    assert.equal(node.classList.contains("hidden"), true, hiddenBadgeId + " must stay hidden when untouched default");
    assert.equal(node.textContent, "", hiddenBadgeId + " must not display Web 已保存");
  }

  // Inferred legacy cloud ASR (openai_compat) with default local_infer.url must NOT
  // flip to disabled OR local_infer when editing LLM and saving.
  settingsSnapshot.asr_mode = "openai_compat";
  settingsSnapshot.asr_mode_source = "default";
  settingsSnapshot.local_infer.url = "http://127.0.0.1:8090";
  settingsSnapshot.local_infer.url_source = "default";
  settingsSnapshot.readiness.asr_backend = "openai_compat";
  tabSettings.listeners.click[0]();
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));

  assert.equal(getEl("tier-radio-seed").checked, false, "legacy mode must not check seed radio");
  assert.equal(getEl("tier-radio-local").checked, false, "legacy mode must not check local radio");
  assert.equal(getEl("tier-radio-disabled").checked, false, "legacy mode must not check disabled radio");
  assert.equal(getEl("settings-legacy-asr-note").classList.contains("hidden"), false, "legacy note should be visible");

  getEl("cfg-llm-model").value = "gpt-4o";
  await getEl("pipeline-settings-form").listeners.submit[0]({ preventDefault() {} });
  await new Promise((r) => setImmediate(r));
  assert.equal(putPayloads.length, 3);
  assert.equal(putPayloads[2].asr_mode, undefined, "saving LLM while on inferred legacy openai_compat must omit asr_mode");
  assert.equal(putPayloads[2].local_infer, undefined, "saving LLM while local_infer.url_source is default must omit default local_infer.url");
  assert.equal(putPayloads[2].llm.model, "gpt-4o");

  // Explicitly selecting Tier 2 (local_infer) MUST include local_infer.url even when url_source is default.
  getEl("tier-radio-local").checked = true;
  await getEl("pipeline-settings-form").listeners.submit[0]({ preventDefault() {} });
  await new Promise((r) => setImmediate(r));
  assert.equal(putPayloads.length, 4);
  assert.equal(putPayloads[3].asr_mode, "local_infer");
  assert.equal(putPayloads[3].local_infer.url, "http://127.0.0.1:8090");

  // Switching LLM provider to Gemini updates Base URL label to optional and sends provider="gemini".
  getEl("cfg-llm-provider").value = "gemini";
  getEl("cfg-llm-provider").listeners.change[0]();
  assert.match(getEl("llm-base-url-label").textContent, /可选/);
  getEl("cfg-llm-api-key").value = "AIza-vm-test-key";
  getEl("cfg-llm-model").value = "gemini-2.5-flash";
  await getEl("pipeline-settings-form").listeners.submit[0]({ preventDefault() {} });
  await new Promise((r) => setImmediate(r));
  assert.equal(putPayloads.length, 5);
  assert.equal(putPayloads[4].llm.provider, "gemini");
  assert.equal(putPayloads[4].llm.api_key, "AIza-vm-test-key");
  assert.equal(putPayloads[4].correction, undefined, "untouched correction must not write default provider");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	tmpDir := t.TempDir()
	jsPath := filepath.Join(tmpDir, "app.js")
	htmlPath := filepath.Join(tmpDir, "index.html")
	scriptPath := filepath.Join(tmpDir, "test.js")
	if err := os.WriteFile(jsPath, jsRaw, 0o600); err != nil {
		t.Fatalf("write temp app.js: %v", err)
	}
	if err := os.WriteFile(htmlPath, htmlRaw, 0o600); err != nil {
		t.Fatalf("write temp index.html: %v", err)
	}
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		t.Fatalf("write temp test.js: %v", err)
	}

	cmd := exec.CommandContext(t.Context(), nodeBin, scriptPath, jsPath, htmlPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node VM test failed: %v\noutput:\n%s", err, string(out))
	}
}

func TestOpsLocalInferMLXCardControlsAndProbeRefreshNodeVM(t *testing.T) {
	jsRaw, err := fs.ReadFile(staticEmbedFS, "static/app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	htmlRaw, err := fs.ReadFile(staticEmbedFS, "static/index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	script := `
const assert = require("node:assert/strict");
const fs = require("node:fs");
const vm = require("node:vm");

const html = fs.readFileSync(process.argv[3], "utf8");
const htmlElementClasses = new Map();
for (const m of html.matchAll(/<[a-zA-Z][^>]*\bid="([^"]+)"[^>]*>/g)) {
  const tag = m[0];
  const id = m[1];
  const clsMatch = /\bclass="([^"]*)"/.exec(tag);
  const classes = clsMatch ? clsMatch[1].trim().split(/\s+/).filter(Boolean) : [];
  htmlElementClasses.set(id, classes);
}

function makeClassList(initial = []) {
  const set = new Set(initial);
  return {
    _set: set,
    add: (...cs) => cs.forEach((c) => { if (c) set.add(c); }),
    remove: (...cs) => cs.forEach((c) => set.delete(c)),
    toggle: (c, force) => {
      if (force === undefined) {
        if (set.has(c)) { set.delete(c); return false; }
        set.add(c); return true;
      }
      if (force) set.add(c); else set.delete(c);
      return Boolean(force);
    },
    contains: (c) => set.has(c),
  };
}

function makeEl(id = "", initialClasses = []) {
  const classList = makeClassList(initialClasses);
  const el = {
    id,
    value: "",
    checked: false,
    disabled: false,
    textContent: "",
    placeholder: "",
    title: "",
    dataset: {},
    style: {},
    children: [],
    listeners: {},
    classList,
    get className() {
      return Array.from(classList._set).join(" ");
    },
    set className(val) {
      classList._set.clear();
      for (const c of String(val || "").trim().split(/\s+/).filter(Boolean)) {
        classList._set.add(c);
      }
    },
    setAttribute(k, v) { this[k] = v; },
    getAttribute(k) { return this[k] || ""; },
    removeAttribute(k) { delete this[k]; },
    addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); },
    appendChild(child) { this.children.push(child); return child; },
    replaceChildren(...nodes) { this.children = nodes; },
    querySelectorAll() { return []; },
    querySelector() { return null; },
    pause() {},
    load() {},
    reset() {},
    isConnected: true,
  };
  return el;
}

const byId = new Map();
const getEl = (id) => {
  if (!htmlElementClasses.has(id)) return null;
  if (!byId.has(id)) byId.set(id, makeEl(id, htmlElementClasses.get(id)));
  return byId.get(id);
};

function deepText(node) {
  if (!node) return "";
  const parts = [];
  if (node.textContent) parts.push(String(node.textContent));
  for (const child of node.children || []) {
    const sub = deepText(child);
    if (sub) parts.push(sub);
  }
  return parts.join(" | ");
}

function findDescendant(root, pred) {
  if (!root) return null;
  if (pred(root)) return root;
  for (const child of root.children || []) {
    const found = findDescendant(child, pred);
    if (found) return found;
  }
  return null;
}

const tabOps = makeEl("", ["tab"]);
tabOps.dataset.tab = "ops";
const tabStats = makeEl("", ["tab", "active"]);
tabStats.dataset.tab = "stats";
const panelOps = getEl("panel-ops");
panelOps.dataset.panel = "ops";
const panelStats = getEl("panel-stats");
panelStats.dataset.panel = "stats";

function makeStorage() {
  const map = new Map();
  return {
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => map.set(k, String(v)),
    removeItem: (k) => map.delete(k),
  };
}

const sessionStorage = makeStorage();
const localStorage = makeStorage();
sessionStorage.setItem("heard_bearer_token", "vm-ops-tok");

let opsStatusURLs = [];
let pausePayloads = [];
let resumeCalls = 0;
let unloadCalls = 0;
let unloadNextMode = "unloaded"; // "unloaded" | "already_unloaded" | "busy409"

let currentNode = {
  configured: true,
  discovered: false,
  active: true,
  online: true,
  url: "http://127.0.0.1:8090",
  device: "metal",
  asr_backend: "mlx/vibevoice/VibeVoice-ASR-8bit",
  diarizer_backend: "mlx/native",
  aligner_backend: "mlx/Qwen3-ForcedAligner-0.6B-bf16",
  models_loaded: true,
  active_jobs: 0,
  queued_jobs: 1,
  max_queue_size: 1,
  queue_depth: 1,
  paused: false,
  runtime: {
    backend: "mlx",
    threads: 0,
    preload: false,
    idle_unload_sec: 180,
    max_upload_bytes: 536870912,
    upload_timeout_sec: 120,
    auto_download: true,
  },
  last_checked_at: "2026-12-30T00:30:00Z",
};

const fetchFn = async (url, opts = {}) => {
  const method = (opts.method || "GET").toUpperCase();
  if (url === "/api/v1/ops/status" || url === "/api/v1/ops/status?probe=1") {
    opsStatusURLs.push(url);
    return {
      ok: true,
      status: 200,
      text: async () => JSON.stringify({
        asr_configured: true,
        asr_backend: "local_infer",
        voiceprint_enabled: true,
        local_infer: currentNode,
      }),
    };
  }
  if (url === "/api/v1/ops/local-infer/pause" && method === "POST") {
    const body = JSON.parse(opts.body || "{}");
    pausePayloads.push(body);
    currentNode = {
      ...currentNode,
      paused: true,
      paused_at: "2026-12-30T00:35:00Z",
      pause_reason: body.reason || "手动暂停",
      active_jobs: 0,
      models_loaded: body.abort_in_flight ? false : currentNode.models_loaded,
    };
    return {
      ok: true,
      status: 200,
      text: async () => JSON.stringify({
        status: "ok",
        paused: true,
        paused_at: currentNode.paused_at,
        reason: currentNode.pause_reason,
        aborted_jobs: body.abort_in_flight ? 1 : 0,
        local_infer: currentNode,
      }),
    };
  }
  if (url === "/api/v1/ops/local-infer/resume" && method === "POST") {
    resumeCalls++;
    currentNode = {
      ...currentNode,
      paused: false,
      paused_at: "",
      pause_reason: "",
    };
    return {
      ok: true,
      status: 200,
      text: async () => JSON.stringify({
        status: "ok",
        paused: false,
        woken_jobs: 2,
        local_infer: currentNode,
      }),
    };
  }
  if (url === "/api/v1/ops/local-infer/unload" && method === "POST") {
    unloadCalls++;
    if (unloadNextMode === "busy409") {
      return {
        ok: false,
        status: 409,
        text: async () => JSON.stringify({ error: "cannot unload while an inference job is active" }),
      };
    }
    const wasLoaded = unloadNextMode === "unloaded";
    currentNode = { ...currentNode, models_loaded: false };
    return {
      ok: true,
      status: 200,
      text: async () => JSON.stringify({ status: "ok", unloaded: wasLoaded }),
    };
  }
  if (url.startsWith("/api/v1/capabilities")) {
    return {
      ok: true,
      status: 200,
      text: async () => JSON.stringify({
        asr_configured: true,
        asr_backend: "local_infer",
        local_infer_active: true,
        local_infer_online: currentNode.online,
        local_infer: currentNode,
      }),
    };
  }
  if (url.startsWith("/api/v1/jobs")) {
    return { ok: true, status: 200, text: async () => JSON.stringify({ jobs: [] }) };
  }
  return { ok: true, status: 200, text: async () => JSON.stringify({ count: 0, items: [], backups: [], rules: [] }) };
};

const document = {
  readyState: "complete",
  visibilityState: "visible",
  getElementById: getEl,
  createElement: () => makeEl(),
  querySelectorAll: (sel) => {
    if (sel === ".tab") return [tabStats, tabOps];
    if (sel === ".panel") return [panelStats, panelOps];
    return [];
  },
  addEventListener() {},
};

const sandbox = {
  window: {},
  document,
  sessionStorage,
  localStorage,
  fetch: fetchFn,
  Headers: class Headers {
    constructor(init = {}) { this.map = new Map(Object.entries(init)); }
    set(k, v) { this.map.set(k, v); }
    get(k) { return this.map.get(k); }
  },
  URLSearchParams,
  console,
  setTimeout: () => 1,
  clearTimeout: () => {},
  Date,
  Intl,
  Number,
  Math,
  JSON,
  Uint32Array,
  Uint8Array,
  Int32Array,
  DataView,
};
sandbox.window = sandbox;

const code = fs.readFileSync(process.argv[2], "utf8");
vm.runInNewContext(code, sandbox);

const flush = async () => {
  for (let i = 0; i < 6; i++) {
    await new Promise((r) => setImmediate(r));
  }
};

(async () => {
  await flush();

  // 1. Switch to Ops tab -> initial load uses /api/v1/ops/status (no ?probe=1).
  tabOps.listeners.click[0]();
  await flush();
  assert.equal(opsStatusURLs.includes("/api/v1/ops/status"), true);
  assert.equal(opsStatusURLs.includes("/api/v1/ops/status?probe=1"), false);

  const card = getEl("compute-node-ops-card");
  const cardTxt = deepText(card);
  assert.match(cardTxt, /在线/);
  assert.match(cardTxt, /显式配置/);
  assert.match(cardTxt, /模型已常驻/);
  assert.match(cardTxt, /设备: metal/);
  assert.match(cardTxt, /1 · ASR/);
  assert.match(cardTxt, /VibeVoice-ASR-8bit · MLX/);
  assert.match(cardTxt, /mlx\/vibevoice\/VibeVoice-ASR-8bit/);
  assert.match(cardTxt, /2 · 场内分离/);
  assert.match(cardTxt, /原生分离 · MLX/);
  assert.match(cardTxt, /3 · 词级对齐/);
  assert.match(cardTxt, /Qwen3-ForcedAligner-0\.6B-bf16 · MLX/);
  assert.match(cardTxt, /Silero VAD 与 WeSpeaker 跨场声纹统一在服务端本机执行。/);
  assert.match(cardTxt, /mlx → metal/);
  assert.match(cardTxt, /180 秒/);
  assert.match(cardTxt, /512\.0 MB/);
  assert.match(cardTxt, /120 秒/);

  // 2. Manual refresh button MUST hit /api/v1/ops/status?probe=1.
  getEl("compute-node-refresh-btn").listeners.click[0]();
  await flush();
  assert.equal(opsStatusURLs[opsStatusURLs.length - 1], "/api/v1/ops/status?probe=1");

  // 3. Unload button: online && models_loaded && active_jobs === 0 -> enabled -> 200 unloaded=true -> feedback "已释放" + probe=1 refresh.
  let unloadBtn = findDescendant(card, (n) => n.dataset && n.dataset.localInferAction === "unload");
  assert.ok(unloadBtn && !unloadBtn.disabled, "unload button should be enabled when models_loaded && idle");
  await unloadBtn.listeners.click[0]();
  await flush();
  assert.equal(unloadCalls, 1);
  assert.match(deepText(card), /已释放/);
  assert.match(deepText(card), /模型待按需加载/);

  // Now models_loaded is false -> unload button must be disabled, but test 409 & already-unloaded flows too.
  unloadBtn = findDescendant(card, (n) => n.dataset && n.dataset.localInferAction === "unload");
  assert.equal(unloadBtn.disabled, true, "unload button must disable once models_loaded=false");

  currentNode = { ...currentNode, models_loaded: true };
  getEl("compute-node-refresh-btn").listeners.click[0]();
  await flush();
  unloadNextMode = "already_unloaded";
  unloadBtn = findDescendant(card, (n) => n.dataset && n.dataset.localInferAction === "unload");
  await unloadBtn.listeners.click[0]();
  await flush();
  assert.match(deepText(card), /模型本就未加载/);

  currentNode = { ...currentNode, models_loaded: true };
  getEl("compute-node-refresh-btn").listeners.click[0]();
  await flush();
  unloadNextMode = "busy409";
  unloadBtn = findDescendant(card, (n) => n.dataset && n.dataset.localInferAction === "unload");
  await unloadBtn.listeners.click[0]();
  await flush();
  assert.match(deepText(card), /任务在途，无法卸载/);

  // 4. Pause with default checked abort_in_flight=true -> renders 已暂停 badge + non-error paused banner.
  const abortToggle = findDescendant(card, (n) => n.dataset && n.dataset.localInferAbortToggle === "1");
  assert.ok(abortToggle && abortToggle.checked === true, "abort_in_flight checkbox must default to checked");
  const pauseBtn = findDescendant(card, (n) => n.dataset && n.dataset.localInferAction === "pause");
  assert.ok(pauseBtn);
  await pauseBtn.listeners.click[0]();
  await flush();

  assert.equal(pausePayloads.length, 1);
  assert.deepEqual(pausePayloads[0], { abort_in_flight: true });
  assert.match(deepText(card), /已暂停/);
  const pausedBanner = getEl("ops-local-infer-paused-banner");
  assert.equal(pausedBanner.classList.contains("hidden"), false, "paused banner must be visible when paused");
  assert.match(deepText(pausedBanner), /本地推理已暂停：录音采集、归档与切片正常，恢复后自动继续转写/);

  // 5. Quick resume button on paused banner -> calls POST /api/v1/ops/local-infer/resume & hides banner.
  const bannerResumeBtn = findDescendant(pausedBanner, (n) => n.dataset && n.dataset.localInferAction === "banner-resume");
  assert.ok(bannerResumeBtn);
  await bannerResumeBtn.listeners.click[0]();
  await flush();
  assert.equal(resumeCalls, 1);
  assert.equal(pausedBanner.classList.contains("hidden"), true, "paused banner must hide after resume");

  // 6. Active inference badge ("推理中") + empty aligner ("未启用") + offline error box.
  currentNode = { ...currentNode, active_jobs: 1, aligner_backend: "" };
  getEl("compute-node-refresh-btn").listeners.click[0]();
  await flush();
  assert.match(deepText(card), /推理中/);
  assert.match(deepText(card), /未启用/);
  unloadBtn = findDescendant(card, (n) => n.dataset && n.dataset.localInferAction === "unload");
  assert.equal(unloadBtn.disabled, true, "unload button must be disabled when active_jobs > 0");

  currentNode = { ...currentNode, online: false, active_jobs: 0, models_loaded: false, last_error: "connection refused" };
  getEl("compute-node-refresh-btn").listeners.click[0]();
  await flush();
  assert.match(deepText(card), /离线（等待自动唤醒）/);
  assert.match(deepText(card), /最近探活错误：connection refused/);
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	tmpDir := t.TempDir()
	jsPath := filepath.Join(tmpDir, "app.js")
	htmlPath := filepath.Join(tmpDir, "index.html")
	scriptPath := filepath.Join(tmpDir, "test_ops.js")
	if err := os.WriteFile(jsPath, jsRaw, 0o600); err != nil {
		t.Fatalf("write temp app.js: %v", err)
	}
	if err := os.WriteFile(htmlPath, htmlRaw, 0o600); err != nil {
		t.Fatalf("write temp index.html: %v", err)
	}
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		t.Fatalf("write temp test_ops.js: %v", err)
	}

	cmd := exec.CommandContext(t.Context(), nodeBin, scriptPath, jsPath, htmlPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ops node VM test failed: %v\noutput:\n%s", err, string(out))
	}
}
