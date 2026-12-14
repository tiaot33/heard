package web

import (
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWebVoiceprintStaticControlsAndNodeVM(t *testing.T) {
	fx := newTestFixture(t)

	indexResp, err := http.Get(fx.ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	indexHTML, _ := io.ReadAll(indexResp.Body)
	_ = indexResp.Body.Close()
	for _, token := range []string{
		`data-tab="speakers"`,
		"说话人与声纹",
		`id="panel-speakers"`,
		`id="speakers-datalist"`,
		`id="drafts-batch-bar"`,
		`id="voiceprint-ops-card"`,
		`id="vp-backfill-btn"`,
	} {
		if !strings.Contains(string(indexHTML), token) {
			t.Fatalf("index.html missing %q", token)
		}
	}

	jsResp, err := http.Get(fx.ts.URL + "/assets/app.js")
	if err != nil {
		t.Fatalf("GET /assets/app.js: %v", err)
	}
	jsBody, _ := io.ReadAll(jsResp.Body)
	_ = jsResp.Body.Close()
	for _, token := range []string{
		"RESOLUTION_SOURCE_LABELS",
		"声纹提取 (voiceprint)",
		"/api/v1/speakers",
		"/api/v1/voiceprint/status",
		"/api/v1/voiceprint/backfill",
		"/api/v1/drafts/batch-review",
		"playInlineSamplePreview",
	} {
		if !strings.Contains(string(jsBody), token) {
			t.Fatalf("app.js missing %q", token)
		}
	}

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	appJSPath, err := filepath.Abs("static/app.js")
	if err != nil {
		t.Fatalf("abs app.js: %v", err)
	}

	if out, err := exec.CommandContext(t.Context(), nodeBin, "--check", appJSPath).CombinedOutput(); err != nil {
		t.Fatalf("node --check app.js failed: %v\n%s", err, string(out))
	}

	script := `
const fs = require("fs");
const vm = require("vm");
const assert = require("assert");

const appSource = fs.readFileSync(process.argv[1], "utf8");

function makeClassList(initial = "") {
  const set = new Set(String(initial).split(/\s+/).filter(Boolean));
  return {
    add(...cls) { cls.forEach((c) => set.add(c)); },
    remove(...cls) { cls.forEach((c) => set.delete(c)); },
    toggle(c, force) {
      if (force === undefined) {
        if (set.has(c)) { set.delete(c); return false; }
        set.add(c); return true;
      }
      if (force) set.add(c); else set.delete(c);
      return Boolean(force);
    },
    contains(c) { return set.has(c); },
    toString() { return Array.from(set).join(" "); },
  };
}

function makeEl(tag, id = "") {
  const listeners = new Map();
  let _classList = makeClassList("");
  const attrs = new Map();
  const node = {
    tagName: String(tag).toUpperCase(),
    id,
    value: "",
    checked: false,
    disabled: false,
    textContent: "",
    dataset: {},
    style: {},
    children: [],
    get className() { return _classList.toString(); },
    set className(v) { _classList = makeClassList(v); },
    get classList() { return _classList; },
    appendChild(child) { this.children.push(child); return child; },
    replaceChildren(...items) { this.children = [...items]; },
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    removeAttribute(k) { attrs.delete(k); },
    querySelector(sel) {
      if (sel === "audio.inline-preview-audio") {
        return this.children.find((c) => c.tagName === "AUDIO") || null;
      }
      return null;
    },
    focus() {},
    pause() {},
    play() { return Promise.resolve(); },
    load() {},
    addEventListener(type, fn) {
      if (!listeners.has(type)) listeners.set(type, []);
      listeners.get(type).push(fn);
    },
    async dispatch(type, evt = {}) {
      const e = { preventDefault() {}, target: node, ...evt };
      for (const fn of listeners.get(type) || []) {
        await fn(e);
      }
    },
  };
  return node;
}

const byId = new Map();
function getEl(id) {
  if (!byId.has(id)) byId.set(id, makeEl("div", id));
  return byId.get(id);
}

const tabNames = ["stats", "sessions", "drafts", "speakers", "hotwords", "ops", "upload"];
const tabBtns = tabNames.map((t) => { const b = makeEl("button"); b.dataset.tab = t; return b; });
const panels = tabNames.map((t) => { const p = makeEl("section"); p.dataset.panel = t; return p; });

const storage = new Map();
const sessionStorage = {
  getItem: (k) => (storage.has(k) ? storage.get(k) : null),
  setItem: (k, v) => storage.set(k, String(v)),
  removeItem: (k) => storage.delete(k),
};

function jsonResp(obj, status = 200) {
  return { ok: status >= 200 && status < 300, status, text: async () => JSON.stringify(obj) };
}

let calls = [];
let fetchHandler = async (url, opts) => {
  calls.push({ url, method: opts.method || "GET", body: opts.body || "" });
  if (url.startsWith("/api/v1/stats")) return jsonResp({ total_duration_ms: 60000, session_count: 1, total_turns: 4, self_talk_duration_ms: 30000, remote_talk_duration_ms: 30000, self_talk_ratio: 0.5 });
  if (url === "/api/v1/web/audio-session") return jsonResp({ session_id: "as-1" });
  if (url === "/api/v1/speakers") {
    return jsonResp({
      speakers: [
        { speaker_id: "spk-self", display_name: "我", is_self: true, session_count: 3, verified_embedding_count: 2, embeddings_by_source_type: { desktop_macos: 1, offline_bean: 1 } },
        { speaker_id: "spk-a", display_name: "张三", is_self: false, session_count: 2, verified_embedding_count: 1, embeddings_by_source_type: { offline_bean: 1 } },
      ],
    });
  }
  if (url === "/api/v1/speakers/spk-self/embeddings") {
    return jsonResp({
      embeddings: [
        { id: "emb-1", speaker_id: "spk-self", session_id: "s-1", session_title: "周会", speaker_label: "[我]", source_type: "desktop_macos", model_id: "campplus-v1", speech_ms: 12000, quality_score: 0.91, sample_start_ms: 1000, sample_end_ms: 6000 },
      ],
    });
  }
  if (url.startsWith("/api/v1/drafts?status=pending_review") || url === "/api/v1/drafts") {
    return jsonResp({
      drafts: [
        {
          draft_id: "d-vp-1",
          session_id: "s-1",
          edit_type: "rename_speaker",
          status: "pending_review",
          source: "voiceprint",
          diff_preview: "spk_1 -> 张三",
          reason: "声纹匹配",
          payload_json: JSON.stringify({ speaker_label: "spk_1", display_name: "张三", confidence: 0.84, speech_ms: 12000, conflict: true, llm_hint: "李四", sample_start_ms: 2000, sample_end_ms: 7000 }),
          voiceprint: { speaker_label: "spk_1", display_name: "张三", confidence: 0.84, speech_ms: 12000, conflict: true, llm_hint: "李四", sample_start_ms: 2000, sample_end_ms: 7000, candidates: [{ speaker_id: "spk-a", display_name: "张三", score: 0.84, same_device: true }] },
        },
      ],
    });
  }
  if (url === "/api/v1/drafts/batch-review") return jsonResp({ action: "approve", processed: 1, drafts: [] });
  if (url === "/api/v1/voiceprint/status") return jsonResp({ enabled: true, mode: "cli", model_id: "campplus-v1", health: { ok: true, mode: "cli", message: "ready" }, verified_embeddings: 3, unmatched_embeddings: 2, pending_backfill_sessions: 1, active_jobs: 0, failed_jobs: 0 });
  if (url === "/api/v1/voiceprint/backfill") return jsonResp({ enqueued_count: 1, skipped_count: 0, model_id: "campplus-v1" });
  if (url.startsWith("/api/v1/jobs")) return jsonResp({ jobs: [{ job_id: "j-vp-1", session_id: "s-1", job_type: "voiceprint", status: "done", stage: "done", attempts: 1, max_attempts: 3 }] });
  if (url === "/api/v1/pullsync/status") return jsonResp({ sources: [] });
  if (url.startsWith("/api/v1/sessions?")) return jsonResp({ sessions: [{ session_id: "s-1", title: "Bean Meeting", kind: "conversation", status: "done", started_at: "2026-12-14T10:00:00Z", duration_ms: 30000 }] });
  if (url === "/api/v1/sessions/s-1") {
    return jsonResp({
      session_id: "s-1", title: "Bean Meeting", kind: "conversation", status: "done",
      started_at: "2026-12-14T10:00:00Z", duration_ms: 30000, tags: [], key_conclusions: [], audio_assets: [],
      speakers: [
        { speaker_label: "spk_0", speaker_id: "spk-self", display_name: "我", is_self: true, resolution_source: "voiceprint", confidence: 0.86, talk_duration_ms: 15000, turn_count: 2, talk_ratio: 0.5 },
        { speaker_label: "[我]", speaker_id: "spk-self", display_name: "我", is_self: true, resolution_source: "dual_track", confidence: 1.0, talk_duration_ms: 15000, turn_count: 2, talk_ratio: 0.5 },
      ],
    });
  }
  if (url.startsWith("/api/v1/sessions/s-1/transcript")) return jsonResp({ entries: [], total_pages: 1, started_at: "2026-12-14T10:00:00Z" });
  return jsonResp({});
};

const ctx = {
  console, setTimeout, clearTimeout, URLSearchParams, Headers, Date, Intl,
  Number, String, Boolean, Array, Object, Math, JSON, Promise, Error, RegExp, Set, Map,
  sessionStorage,
  window: {},
  document: {
    readyState: "complete",
    getElementById: (id) => getEl(id),
    createElement: (tag) => makeEl(tag),
    createTextNode: (t) => ({ nodeType: 3, textContent: String(t) }),
    querySelectorAll: (sel) => {
      if (sel === ".tab") return tabBtns;
      if (sel === ".panel") return panels;
      return [];
    },
    addEventListener() {},
  },
  fetch: (url, opts) => fetchHandler(url, opts || {}),
};
ctx.window = ctx;

function collectTexts(node, out = []) {
  if (!node) return out;
  if (node.textContent) out.push(node.textContent);
  for (const ch of node.children || []) collectTexts(ch, out);
  return out;
}

const flush = async () => {
  await new Promise((r) => setTimeout(r, 0));
  await new Promise((r) => setTimeout(r, 0));
};

(async () => {
  vm.runInNewContext(appSource, ctx);
  getEl("token-input").value = "tok-vp";
  await getEl("auth-form").dispatch("submit");
  await flush();

  assert.strictEqual(getEl("speakers-datalist").children.length, 2, "speakers datalist should have 2 options");

  await tabBtns.find((b) => b.dataset.tab === "speakers").dispatch("click");
  await flush();
  const spkTexts = collectTexts(getEl("speakers-list")).join(" ");
  assert.ok(spkTexts.includes("规范本人 (is_self)"), "self speaker should show canonical badge");
  assert.ok(spkTexts.includes("张三"), "directory should include 张三");

  await tabBtns.find((b) => b.dataset.tab === "drafts").dispatch("click");
  await flush();
  const draftTexts = collectTexts(getEl("drafts-list")).join(" ");
  assert.ok(draftTexts.includes("声纹相似度 0.84"), "draft card should show voiceprint confidence");
  assert.ok(draftTexts.includes("冲突提示"), "draft card should highlight LLM conflict");
  assert.ok(draftTexts.includes("试听代表片段"), "draft card should show sample preview button");

  getEl("drafts-select-all").checked = true;
  await getEl("drafts-select-all").dispatch("change");
  await flush();
  assert.strictEqual(getEl("drafts-batch-approve-btn").disabled, false, "batch approve should enable when selected");
  await getEl("drafts-batch-approve-btn").dispatch("click");
  await flush();
  assert.ok(calls.some((c) => c.url === "/api/v1/drafts/batch-review" && c.method === "POST"), "expected POST /api/v1/drafts/batch-review");

  await tabBtns.find((b) => b.dataset.tab === "ops").dispatch("click");
  await flush();
  const opsTexts = collectTexts(getEl("voiceprint-ops-card")).join(" ");
  assert.ok(opsTexts.includes("campplus-v1") && opsTexts.includes("健康"), "ops card should show model and health");
  const jobsTexts = collectTexts(getEl("jobs-list")).join(" ");
  assert.ok(jobsTexts.includes("声纹提取 (voiceprint)"), "jobs table should label voiceprint job type");
  await getEl("vp-backfill-btn").dispatch("click");
  await flush();
  assert.ok(calls.some((c) => c.url === "/api/v1/voiceprint/backfill" && c.method === "POST"), "expected POST /api/v1/voiceprint/backfill");

  await tabBtns.find((b) => b.dataset.tab === "sessions").dispatch("click");
  await flush();
  const firstSessionBtn = getEl("sessions-list").children.find((c) => c.tagName === "BUTTON");
  await firstSessionBtn.dispatch("click");
  await flush();
  const detailSpkTexts = collectTexts(getEl("detail-speakers")).join(" ");
  assert.ok(detailSpkTexts.includes("声纹自动 0.86"), "single-track self should display voiceprint confidence badge");
  assert.ok(detailSpkTexts.includes("物理双轨"), "dual-track [我] should display dual_track badge");
  assert.ok(detailSpkTexts.includes("我 (spk_0) ✎"), "single-track self spk_0 must remain editable");
  assert.ok(!detailSpkTexts.includes("[我] ✎"), "physical dual-track [我] must remain locked");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.CommandContext(t.Context(), nodeBin, "-e", script, appJSPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Web UI voiceprint Node VM test failed: %v\noutput:\n%s", err, string(out))
	}
}

func TestWebVoiceprintRegressionFixesNodeVM(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	appJSPath, err := filepath.Abs("static/app.js")
	if err != nil {
		t.Fatalf("abs app.js: %v", err)
	}

	script := `
const fs = require("fs");
const vm = require("vm");
const assert = require("assert");

const appSource = fs.readFileSync(process.argv[1], "utf8");

function makeClassList(initial = "") {
  const set = new Set(String(initial).split(/\s+/).filter(Boolean));
  return {
    add(...cls) { cls.forEach((c) => set.add(c)); },
    remove(...cls) { cls.forEach((c) => set.delete(c)); },
    toggle(c, force) {
      if (force === undefined) {
        if (set.has(c)) { set.delete(c); return false; }
        set.add(c); return true;
      }
      if (force) set.add(c); else set.delete(c);
      return Boolean(force);
    },
    contains(c) { return set.has(c); },
    toString() { return Array.from(set).join(" "); },
  };
}

const allAudios = [];

function makeEl(tag, id = "") {
  const listeners = new Map();
  let _classList = makeClassList("");
  const attrs = new Map();
  let _src = "";
  const node = {
    tagName: String(tag).toUpperCase(),
    id,
    value: "",
    checked: false,
    disabled: false,
    textContent: "",
    dataset: {},
    style: {},
    children: [],
    isConnected: true,
    paused: true,
    currentTime: 0,
    pauseCalls: 0,
    loadCalls: 0,
    get src() { return _src; },
    set src(v) { _src = String(v || ""); attrs.set("src", _src); },
    get className() { return _classList.toString(); },
    set className(v) { _classList = makeClassList(v); },
    get classList() { return _classList; },
    appendChild(child) {
      child.isConnected = this.isConnected;
      this.children.push(child);
      if (child.tagName === "AUDIO") allAudios.push(child);
      return child;
    },
    replaceChildren(...items) {
      const disconnectSubtree = (n) => {
        if (!n) return;
        n.isConnected = false;
        for (const ch of n.children || []) disconnectSubtree(ch);
      };
      for (const old of this.children) disconnectSubtree(old);
      this.children = [...items];
      for (const it of items) it.isConnected = this.isConnected;
    },
    setAttribute(k, v) { attrs.set(k, String(v)); if (k === "src") _src = String(v); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    removeAttribute(k) { attrs.delete(k); if (k === "src") _src = ""; },
    querySelector(sel) {
      if (sel === "audio.inline-preview-audio") {
        return this.children.find((c) => c.tagName === "AUDIO") || null;
      }
      return null;
    },
    focus() {},
    pause() { this.paused = true; this.pauseCalls += 1; },
    play() { this.paused = false; return Promise.resolve(); },
    load() { this.loadCalls += 1; },
    addEventListener(type, fn) {
      if (!listeners.has(type)) listeners.set(type, []);
      listeners.get(type).push(fn);
    },
    async dispatch(type, evt = {}) {
      const e = { preventDefault() {}, target: node, ...evt };
      for (const fn of listeners.get(type) || []) {
        await fn(e);
      }
    },
  };
  return node;
}

const byId = new Map();
function getEl(id) {
  if (!byId.has(id)) byId.set(id, makeEl("div", id));
  return byId.get(id);
}

const tabNames = ["stats", "sessions", "drafts", "speakers", "hotwords", "ops", "upload"];
const tabBtns = tabNames.map((t) => { const b = makeEl("button"); b.dataset.tab = t; return b; });
const panels = tabNames.map((t) => { const p = makeEl("section"); p.dataset.panel = t; return p; });

const storage = new Map();
const sessionStorage = {
  getItem: (k) => (storage.has(k) ? storage.get(k) : null),
  setItem: (k, v) => storage.set(k, String(v)),
  removeItem: (k) => storage.delete(k),
};

function jsonResp(obj, status = 200) {
  return { ok: status >= 200 && status < 300, status, text: async () => JSON.stringify(obj) };
}

const manyDrafts = [];
for (let i = 0; i < 105; i++) {
  manyDrafts.push({
    draft_id: "d-" + i,
    session_id: "s-1",
    edit_type: "rename_speaker",
    status: "pending_review",
    source: "voiceprint",
    diff_preview: "spk_" + i + " -> 张三",
    reason: "声纹匹配",
    payload_json: JSON.stringify({ speaker_label: "spk_" + i, display_name: "张三", sample_start_ms: 0, sample_end_ms: 4000 }),
    voiceprint: { speaker_label: "spk_" + i, display_name: "张三", confidence: 0.85, speech_ms: 4000, sample_end_ms: 4000 },
  });
}

let batchBodies = [];
let audioSessionCalls = 0;
let fetchHandler = async (url, opts) => {
  if (url.startsWith("/api/v1/stats")) return jsonResp({ total_duration_ms: 60000, session_count: 1 });
  if (url === "/api/v1/web/audio-session") {
    if (opts.method === "POST") audioSessionCalls += 1;
    return jsonResp({ session_id: "as-" + audioSessionCalls });
  }
  if (url === "/api/v1/speakers") return jsonResp({ speakers: [] });
  if (url.startsWith("/api/v1/drafts?status=pending_review") || url === "/api/v1/drafts") {
    return jsonResp({ drafts: manyDrafts });
  }
  if (url === "/api/v1/drafts/batch-review") {
    const parsed = JSON.parse(opts.body || "{}");
    batchBodies.push(parsed);
    assert.ok(parsed.draft_ids.length <= 100, "batch chunk must not exceed 100");
    return jsonResp({ action: parsed.action, processed: parsed.draft_ids.length, retroactive_drafts_created: 2, drafts: [] });
  }
  if (url === "/api/v1/sessions/s-1") {
    return jsonResp({
      session_id: "s-1",
      started_at: "2026-12-14T10:00:00Z",
      audio_assets: [
        { asset_id: "a-chunk-0", role: "primary", started_at: "2026-12-14T10:00:00Z", duration_ms: 3000 },
        { asset_id: "a-chunk-1", role: "primary", started_at: "2026-12-14T10:00:03Z", duration_ms: 0 },
      ],
    });
  }
  if (url.startsWith("/api/v1/sessions?")) return jsonResp({ sessions: [] });
  return jsonResp({});
};

const ctx = {
  console, setTimeout, clearTimeout, URLSearchParams, Headers, Date, Intl,
  Number, String, Boolean, Array, Object, Math, JSON, Promise, Error, RegExp, Set, Map,
  sessionStorage,
  window: {},
  document: {
    readyState: "complete",
    getElementById: (id) => getEl(id),
    createElement: (tag) => makeEl(tag),
    createTextNode: (t) => ({ nodeType: 3, textContent: String(t) }),
    querySelectorAll: (sel) => {
      if (sel === ".tab") return tabBtns;
      if (sel === ".panel") return panels;
      if (sel === "audio.inline-preview-audio") return allAudios.filter((a) => a.isConnected && a.classList.contains("inline-preview-audio"));
      return [];
    },
    addEventListener() {},
  },
  fetch: (url, opts) => fetchHandler(url, opts || {}),
};
ctx.window = ctx;

function findButtons(node, out = []) {
  if (!node) return out;
  if (node.tagName === "BUTTON") out.push(node);
  for (const ch of node.children || []) findButtons(ch, out);
  return out;
}

const flush = async () => {
  for (let i = 0; i < 6; i++) await new Promise((r) => setTimeout(r, 0));
};

(async () => {
  vm.runInNewContext(appSource, ctx);
  getEl("token-input").value = "tok-reg";
  await getEl("auth-form").dispatch("submit");
  await flush();

  await tabBtns.find((b) => b.dataset.tab === "drafts").dispatch("click");
  await flush();

  const previewBtns = findButtons(getEl("drafts-list")).filter((b) => b.textContent.includes("试听代表片段"));
  assert.strictEqual(previewBtns.length, 105, "0ms-start drafts must render preview button");

  await previewBtns[0].dispatch("click");
  await flush();
  assert.strictEqual(allAudios.length, 1, "inline preview audio created");
  const inlineAudio = allAudios[0];
  assert.ok(inlineAudio.getAttribute("src").includes("asset_id=a-chunk-0"), "inline preview picked first chunk");
  const prevSessionCalls = audioSessionCalls;
  await inlineAudio.onerror();
  await flush();
  assert.strictEqual(audioSessionCalls, prevSessionCalls + 1, "inline preview error must refresh audio session cookie once");

  getEl("drafts-select-all").checked = true;
  await getEl("drafts-select-all").dispatch("change");
  await flush();
  assert.strictEqual(inlineAudio.isConnected, false, "re-render should detach previous inline preview audio");
  assert.ok(inlineAudio.pauseCalls >= 1, "re-render must pause detached inline preview audio");
  assert.strictEqual(inlineAudio.getAttribute("src"), null, "re-render must clear detached inline preview audio src");
  await getEl("drafts-batch-approve-btn").dispatch("click");
  await flush();
  assert.strictEqual(batchBodies.length, 2, "105 selected drafts must be chunked into 2 requests");
  assert.strictEqual(batchBodies[0].draft_ids.length, 100);
  assert.strictEqual(batchBodies[1].draft_ids.length, 5);
  assert.ok(getEl("global-alert").textContent.includes("已批量批准 105 条草稿") && getEl("global-alert").textContent.includes("新增 4 条"), "batch summary alert must persist after reload");

  const previewBtnsAfter = findButtons(getEl("drafts-list")).filter((b) => b.textContent.includes("试听代表片段"));
  await previewBtnsAfter[0].dispatch("click");
  await flush();
  const secondAudio = allAudios[allAudios.length - 1];
  await getEl("disconnect-btn").dispatch("click");
  await flush();
  assert.ok(secondAudio.pauseCalls >= 1, "disconnect must pause inline preview audio");
  assert.strictEqual(secondAudio.getAttribute("src"), null, "disconnect must clear inline preview audio src");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.CommandContext(t.Context(), nodeBin, "-e", script, appJSPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Web UI voiceprint regression Node VM test failed: %v\noutput:\n%s", err, string(out))
	}
}
