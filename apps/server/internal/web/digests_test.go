package web

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmbeddedWebIncludesDigestsTab(t *testing.T) {
	htmlBytes, err := staticEmbedFS.ReadFile("static/index.html")
	if err != nil {
		t.Fatalf("read embedded index.html: %v", err)
	}
	html := string(htmlBytes)
	for _, needle := range []string{
		`data-tab="digests"`,
		`id="panel-digests"`,
		`data-digest-period="daily"`,
		`data-digest-period="weekly"`,
		`id="digest-date-input"`,
		`id="digest-generate-btn"`,
		`id="digest-cache-badge"`,
		`id="digest-conclusions-list"`,
		`id="digest-followups-list"`,
		`id="digest-voicenotes-list"`,
		`id="digest-speakers-list"`,
	} {
		if !strings.Contains(html, needle) {
			t.Fatalf("embedded index.html missing %q", needle)
		}
	}

	jsBytes, err := staticEmbedFS.ReadFile("static/app.js")
	if err != nil {
		t.Fatalf("read embedded app.js: %v", err)
	}
	js := string(jsBytes)
	for _, needle := range []string{
		"/api/v1/digests",
		"/api/v1/digests/generate",
		"jumpToSession",
	} {
		if !strings.Contains(js, needle) {
			t.Fatalf("embedded app.js missing %q", needle)
		}
	}
}

func TestDigestDelayedGenerateResponseDoesNotOverwriteSwitchedPeriodNodeVM(t *testing.T) {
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
    dataset: {},
    children: [],
    listeners: {},
    style: {},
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
    focus() {},
    isConnected: true,
  };
  return el;
}

const byId = new Map();
const getEl = (id) => {
  if (!byId.has(id)) byId.set(id, makeEl(id));
  return byId.get(id);
};

const dailyBtn = makeEl("btn-daily");
dailyBtn.dataset.digestPeriod = "daily";
dailyBtn.classList.add("active");
const weeklyBtn = makeEl("btn-weekly");
weeklyBtn.dataset.digestPeriod = "weekly";
const digestsTab = makeEl("tab-digests");
digestsTab.dataset.tab = "digests";
const digestsPanel = makeEl("panel-digests");
digestsPanel.dataset.panel = "digests";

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
sessionStorage.setItem("heard_bearer_token", "tok-92-vm");

let resolveDailyGenerate = null;
const fetch = async (url, opts = {}) => {
  const jsonResp = (obj) => ({ ok: true, status: 200, text: async () => JSON.stringify(obj) });
  if (url === "/api/v1/capabilities") {
    return jsonResp({ version: "0.1.3", asr_configured: true, llm_configured: true });
  }
  if (url.startsWith("/api/v1/drafts/count")) {
    return jsonResp({ total: 0 });
  }
  if (url.startsWith("/api/v1/stats")) {
    return jsonResp({ total_duration_ms: 0, session_count: 0, by_kind: {}, by_source_type: {}, by_source_app: {}, top_tags: [] });
  }
  if (url.startsWith("/api/v1/digests?period=daily")) {
    return jsonResp({
      period_type: "daily",
      period_key: "2026-12-28",
      date: "2026-12-28",
      from: "2026-12-28T00:00:00+08:00",
      to: "2026-12-29T00:00:00+08:00",
      timezone: "Asia/Shanghai",
      cached: false,
      stale: false,
      eligible_session_count: 2,
    });
  }
  if (url.startsWith("/api/v1/digests?period=weekly")) {
    return jsonResp({
      period_type: "weekly",
      period_key: "2026-W53",
      date: "2026-12-28",
      from: "2026-12-28T00:00:00+08:00",
      to: "2027-01-04T00:00:00+08:00",
      timezone: "Asia/Shanghai",
      cached: true,
      stale: false,
      eligible_session_count: 3,
      session_count: 3,
      generated_at: "2026-12-28T08:00:00Z",
      digest: {
        overview: "周简报总览内容",
        main_conclusions: [],
        follow_ups: [],
        voice_notes: [],
        top_speakers: [],
        sessions: [],
      },
    });
  }
  if (url === "/api/v1/digests/generate") {
    return await new Promise((resolve) => {
      resolveDailyGenerate = () => resolve(jsonResp({
        period_type: "daily",
        period_key: "2026-12-28",
        date: "2026-12-28",
        from: "2026-12-28T00:00:00+08:00",
        to: "2026-12-29T00:00:00+08:00",
        timezone: "Asia/Shanghai",
        cached: true,
        from_cache: false,
        stale: false,
        eligible_session_count: 2,
        session_count: 2,
        generated_at: "2026-12-28T08:01:00Z",
        digest: {
          overview: "迟到的日简报内容-不应覆盖周简报",
          main_conclusions: [],
          follow_ups: [],
          voice_notes: [],
          top_speakers: [],
          sessions: [],
        },
      }));
    });
  }
  return jsonResp({});
};

const document = {
  readyState: "complete",
  getElementById: getEl,
  createElement: (tag) => makeEl(tag),
  createElementNS: (_ns, tag) => makeEl(tag),
  querySelector: (sel) => {
    if (sel === "[data-tab=\"digests\"]") return digestsTab;
    return null;
  },
  querySelectorAll: (sel) => {
    if (sel === "[data-digest-period]") return [dailyBtn, weeklyBtn];
    if (sel === ".tab") return [digestsTab];
    if (sel === ".panel") return [digestsPanel];
    return [];
  },
  addEventListener() {},
};

const ctx = {
  document,
  window: { addEventListener() {}, removeEventListener() {}, scrollTo() {}, location: { origin: "http://127.0.0.1:4327" } },
  navigator: {},
  sessionStorage,
  localStorage,
  fetch,
  Headers,
  URLSearchParams,
  setTimeout,
  clearTimeout,
  Intl,
  Date,
  Math,
  Number,
  String,
  Array,
  Object,
  JSON,
  Promise,
  Set,
  Map,
  RegExp,
  Error,
  encodeURIComponent,
  console,
};
vm.createContext(ctx);
vm.runInContext(fs.readFileSync(process.argv[1], "utf8"), ctx);

(async () => {
  await new Promise((r) => setTimeout(r, 30));
  // Open digests tab on daily view.
  digestsTab.listeners.click[0]();
  await new Promise((r) => setTimeout(r, 30));
  assert.equal(getEl("digest-period-label").textContent, "日简报 · 2026-12-28");

  // Trigger daily digest generation (stays in flight).
  getEl("digest-generate-btn").listeners.click[0]();
  await new Promise((r) => setTimeout(r, 15));
  assert.ok(typeof resolveDailyGenerate === "function", "expected daily generate request in flight");

  // Switch to weekly while daily generate is still pending; weekly loads immediately.
  weeklyBtn.listeners.click[0]();
  await new Promise((r) => setTimeout(r, 30));
  assert.equal(weeklyBtn.classList.contains("active"), true);
  assert.equal(getEl("digest-period-label").textContent, "周简报 · 2026-W53");
  assert.equal(getEl("digest-overview-text").textContent, "周简报总览内容");
  assert.equal(getEl("digest-generate-btn").disabled, false);

  // Now resolve the delayed daily generate response -> MUST NOT overwrite weekly view or toast!
  resolveDailyGenerate();
  await new Promise((r) => setTimeout(r, 30));
  assert.equal(weeklyBtn.classList.contains("active"), true);
  assert.equal(getEl("digest-period-label").textContent, "周简报 · 2026-W53");
  assert.equal(getEl("digest-overview-text").textContent, "周简报总览内容");
  assert.equal(getEl("digest-alert").classList.contains("hidden"), true);
  console.log("DIGEST_RACE_VM_OK");
})().catch((e) => { console.error(e); process.exit(1); });
`

	appJSPath := filepath.Join(t.TempDir(), "app.js")
	if err := os.WriteFile(appJSPath, jsRaw, 0o600); err != nil {
		t.Fatalf("write temp app.js: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), nodeBin, "-e", script, appJSPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Digest race Node VM test failed: %v\noutput:\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "DIGEST_RACE_VM_OK") {
		t.Fatalf("unexpected VM output: %s", string(out))
	}
}
