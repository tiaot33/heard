package web

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestPipelineSettingsCardsAndSessionAudioRefineButtonNodeVM(t *testing.T) {
	jsRaw, err := fs.ReadFile(staticEmbedFS, "static/app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	script := `
const assert = require("node:assert/strict");
const fs = require("node:fs");
const vm = require("node:vm");

function makeClassList(initial = []) {
  const set = new Set(initial);
  return {
    add: (...cs) => cs.forEach((c) => set.add(c)),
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

function makeEl(id = "") {
  const el = {
    id,
    value: "",
    checked: false,
    disabled: false,
    textContent: "",
    className: "",
    placeholder: "",
    title: "",
    dataset: {},
    style: {},
    children: [],
    listeners: {},
    classList: makeClassList(),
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
  if (!byId.has(id)) byId.set(id, makeEl(id));
  return byId.get(id);
};

// Wire segmented buttons and tabs so querySelectorAll works realistically.
const modeAutoBtn = getEl("corr-mode-auto");
modeAutoBtn.dataset.corrAudioMode = "auto";
const modeManualBtn = getEl("corr-mode-manual");
modeManualBtn.dataset.corrAudioMode = "manual";

const rerunCorrectBtn = getEl("rerun-correct-btn");
rerunCorrectBtn.dataset.rerunStage = "correct";
getEl("detail-rerun-bar").querySelectorAll = (sel) =>
  sel === "[data-rerun-stage]" ? [rerunCorrectBtn] : [];

const tabSettings = makeEl("tab-settings");
tabSettings.dataset.tab = "settings";
const tabSessions = makeEl("tab-sessions");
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

const settingsSnapshot = {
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
    node: { online: true, device: "Metal", asr_backend: "VibeVoice-ASR + ForcedAligner" },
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

  // Save with blank key fields -> PUT must omit blank api_key and env_locked fields.
  await getEl("pipeline-settings-form").listeners.submit[0]({ preventDefault() {} });
  await new Promise((r) => setImmediate(r));
  assert.equal(putPayloads.length, 1);
  assert.equal(putPayloads[0].asr_mode, "seed_asr");
  assert.equal(putPayloads[0].seed_asr.api_key, undefined, "blank seed api_key must be omitted");
  assert.equal(putPayloads[0].local_infer, undefined, "env_locked local_infer.url with blank key should be omitted");
  assert.equal(putPayloads[0].llm.api_key, undefined, "env_locked llm api_key must be omitted");

  // Connectivity test button triggers POST /api/v1/settings/pipeline/test and renders diagnostic message.
  await getEl("test-seed-btn").listeners.click[0]();
  await new Promise((r) => setImmediate(r));
  assert.equal(testPayloads.length, 1);
  assert.equal(testPayloads[0].target, "seed_asr");
  assert.match(getEl("test-seed-result").textContent, /连接与鉴权通过/);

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
  assert.equal(putPayloads.length, 2);
  assert.equal(putPayloads[1].asr_mode, undefined, "saving LLM while on inferred legacy openai_compat must omit asr_mode");
  assert.equal(putPayloads[1].local_infer, undefined, "saving LLM while local_infer.url_source is default must omit default local_infer.url");
  assert.equal(putPayloads[1].llm.model, "gpt-4o");

  // Explicitly selecting Tier 2 (local_infer) MUST include local_infer.url even when url_source is default.
  getEl("tier-radio-local").checked = true;
  await getEl("pipeline-settings-form").listeners.submit[0]({ preventDefault() {} });
  await new Promise((r) => setImmediate(r));
  assert.equal(putPayloads.length, 3);
  assert.equal(putPayloads[2].asr_mode, "local_infer");
  assert.equal(putPayloads[2].local_infer.url, "http://127.0.0.1:8090");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	tmpDir := t.TempDir()
	jsPath := filepath.Join(tmpDir, "app.js")
	scriptPath := filepath.Join(tmpDir, "test.js")
	if err := os.WriteFile(jsPath, jsRaw, 0o600); err != nil {
		t.Fatalf("write temp app.js: %v", err)
	}
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		t.Fatalf("write temp test.js: %v", err)
	}

	cmd := exec.CommandContext(t.Context(), nodeBin, scriptPath, jsPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node VM test failed: %v\noutput:\n%s", err, string(out))
	}
}
