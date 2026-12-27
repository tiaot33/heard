package web

import (
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestIssue61TrustedProxyTailscaleCGNAT(t *testing.T) {
	cases := []struct {
		addr string
		want bool
	}{
		{"100.64.1.2:12345", true},
		{"100.64.0.1:443", true},
		{"100.127.255.254:8080", true},
		{"100.63.255.255:12345", false},
		{"100.128.0.1:12345", false},
		{"127.0.0.1:8080", true},
		{"10.0.0.1:8080", true},
		{"192.168.1.5:8080", true},
		{"8.8.8.8:12345", false},
		{"[fd7a:115c:a1e0::1]:8080", true},
	}
	for _, tc := range cases {
		if got := isTrustedProxyAddr(tc.addr); got != tc.want {
			t.Fatalf("isTrustedProxyAddr(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}

func TestIssue61WebStaticNoLegacyJobStatusAndPersistentLoginNodeVM(t *testing.T) {
	jsRaw, err := fs.ReadFile(staticEmbedFS, "static/app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	if bytes.Contains(jsRaw, []byte("job_status")) {
		t.Fatalf("app.js must not reference nonexistent res.job_status field")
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
localStorage.setItem("heard_bearer_token", "persisted-tok");
localStorage.setItem("heard_remember_token", "1");

const calls = [];
const fetch = async (url, opts = {}) => {
  calls.push({ url, method: opts.method || "GET" });
  const jsonResp = (obj) => ({ ok: true, status: 200, text: async () => JSON.stringify(obj) });
  if (url.startsWith("/api/v1/stats")) return jsonResp({ total_duration_ms: 1000, session_count: 1, total_turns: 1, self_talk_ratio: 0.5, self_talk_duration_ms: 500, remote_talk_duration_ms: 500 });
  if (url === "/api/v1/web/audio-session") return jsonResp({ ok: true, session_id: "as-persist", expires_in_seconds: 3600 });
  if (url === "/api/v1/capabilities") return jsonResp({ asr_configured: true });
  if (url.startsWith("/api/v1/drafts/count")) return jsonResp({ count: 3, status: "pending_review" });
  if (url === "/api/v1/speakers") return jsonResp({ speakers: [] });
  if (url.startsWith("/api/v1/jobs")) return jsonResp({ jobs: [{ job_id: "j-1", session_id: "s-1", job_type: "transcribe", status: "failed", stage: "failed", failed_stage: "transcribing", attempts: 3, max_attempts: 3, last_error: "boom" }] });
  if (url.startsWith("/api/v1/raw-recordings")) return jsonResp({ raw_recordings: [{ raw_recording_id: "r-1", original_filename: "quiet.ogg", source_type: "offline_bean", status: "done", effective_status: "done_empty", done_empty: true, episode_count: 0 }] });
  if (url === "/api/v1/inbox/failed") return jsonResp({ items: [{ path: "plaud/bad.ogg", name: "bad.ogg", subdir: "plaud", byte_size: 123, has_sidecar: true }] });
  if (url === "/api/v1/pullsync/status") return jsonResp({ sources: [{ source: "plaud", enabled: true, deleted_count: 2, failed_count: 1 }] });
  return jsonResp({});
};

const document = {
  readyState: "complete",
  visibilityState: "visible",
  getElementById: getEl,
  createElement: (tag) => makeEl(tag),
  querySelectorAll: () => [],
  addEventListener: () => {},
};

const ctx = {
  document,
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
  await new Promise((r) => setTimeout(r, 40));
  // Auto-connected using persisted localStorage token and used lightweight /api/v1/drafts/count!
  assert.equal(getEl("conn-badge").textContent, "已连接");
  assert.equal(getEl("remember-token-checkbox").checked, true);
  assert.equal(getEl("drafts-badge").textContent, "3");
  assert.ok(calls.some((c) => c.url.startsWith("/api/v1/drafts/count")), "expected lightweight /api/v1/drafts/count call");

  // Disconnect clears BOTH sessionStorage and localStorage.
  await getEl("disconnect-btn").listeners.click[0]();
  assert.equal(sessionStorage.getItem("heard_bearer_token"), null);
  assert.equal(localStorage.getItem("heard_bearer_token"), null);
  console.log("ISSUE61_WEB_VM_OK");
})().catch((e) => { console.error(e); process.exit(1); });
`
	appJSPath := filepath.Join(t.TempDir(), "app.js")
	if err := os.WriteFile(appJSPath, jsRaw, 0o600); err != nil {
		t.Fatalf("write temp app.js: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), nodeBin, "-e", script, appJSPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Issue #61 Web VM test failed: %v\noutput:\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "ISSUE61_WEB_VM_OK") {
		t.Fatalf("unexpected VM output: %s", string(out))
	}
}

func TestIssue105DelayedSkipResponseDoesNotOverwriteSwitchedSessionNodeVM(t *testing.T) {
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
getEl("detail-skip-confirm").classList.add("hidden");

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
sessionStorage.setItem("heard_bearer_token", "tok-105");

let resolveSkipA = null;
const detailFetchCounts = { "s-a": 0, "s-b": 0 };
const sessionsData = [
  { session_id: "s-a", title: "Session A", status: "processing", started_at: "2026-12-18T10:00:00Z", duration_ms: 60000, source_type: "offline_bean" },
  { session_id: "s-b", title: "Session B", status: "done", started_at: "2026-12-18T11:00:00Z", duration_ms: 60000, source_type: "offline_bean" },
];

const fetch = async (url, opts = {}) => {
  const jsonResp = (obj) => ({ ok: true, status: 200, text: async () => JSON.stringify(obj) });
  if (url === "/api/v1/sessions/s-a/skip") {
    return await new Promise((resolve) => {
      resolveSkipA = () => resolve(jsonResp({ session_id: "s-a", session_status: "failed", cancelled_job_ids: ["j-a"] }));
    });
  }
  if (url === "/api/v1/sessions/s-a") {
    detailFetchCounts["s-a"] += 1;
    return jsonResp({ session_id: "s-a", title: "Session A", status: "processing", started_at: "2026-12-18T10:00:00Z", duration_ms: 60000, audio_assets: [], job: { job_id: "j-a", status: "processing", stage: "transcribing" } });
  }
  if (url === "/api/v1/sessions/s-b") {
    detailFetchCounts["s-b"] += 1;
    return jsonResp({ session_id: "s-b", title: "Session B", status: "done", started_at: "2026-12-18T11:00:00Z", duration_ms: 60000, audio_assets: [], summary: "B summary" });
  }
  if (url.startsWith("/api/v1/sessions/s-a/transcript") || url.startsWith("/api/v1/sessions/s-b/transcript")) {
    return jsonResp({ entries: [], page: 1, total_pages: 0 });
  }
  if (url.startsWith("/api/v1/sessions?")) return jsonResp({ sessions: sessionsData, has_more: false });
  if (url.startsWith("/api/v1/stats")) return jsonResp({ total_duration_ms: 1000, session_count: 2 });
  if (url === "/api/v1/web/audio-session") return jsonResp({ ok: true, session_id: "as-1", expires_in_seconds: 3600 });
  if (url === "/api/v1/capabilities") return jsonResp({ asr_configured: true });
  if (url.startsWith("/api/v1/drafts/count")) return jsonResp({ count: 0 });
  if (url.startsWith("/api/v1/speakers")) return jsonResp({ speakers: [] });
  return jsonResp({});
};

const document = {
  readyState: "complete",
  visibilityState: "visible",
  getElementById: getEl,
  createElement: (tag) => makeEl(tag),
  querySelectorAll: () => [],
  addEventListener: () => {},
};

const ctx = {
  document, sessionStorage, localStorage, fetch, Headers, URLSearchParams,
  setTimeout, clearTimeout, Intl, Date, Math, Number, String, Array, Object,
  JSON, Promise, Set, Map, RegExp, Error, encodeURIComponent, console,
};
vm.createContext(ctx);
vm.runInContext(fs.readFileSync(process.argv[1], "utf8"), ctx);

function findSessionBtn(title) {
  return getEl("sessions-list").children.find((c) => c.className && c.className.includes("session-item") &&
    c.children.some((h) => h.children && h.children.some((t) => t.textContent === title)));
}

(async () => {
  await new Promise((r) => setTimeout(r, 40));
  // Load sessions via filter form submit.
  await getEl("sessions-filter-form").listeners.submit[0]({ preventDefault() {} });
  await new Promise((r) => setTimeout(r, 30));

  // Click Session A, open skip confirm, click confirm (stays in-flight).
  const btnA = findSessionBtn("Session A");
  assert.ok(btnA, "Session A button not found");
  await btnA.listeners.click[0]();
  await new Promise((r) => setTimeout(r, 30));
  assert.equal(getEl("detail-title").textContent, "Session A");

  const skipBtn = getEl("detail-job-banner").children.find((c) => c.id === "detail-skip-btn");
  assert.ok(skipBtn, "detail-skip-btn not found");
  skipBtn.listeners.click[0]();
  const skipPromise = getEl("detail-skip-confirm-btn").listeners.click[0]();
  await new Promise((r) => setTimeout(r, 20));
  assert.ok(resolveSkipA, "skip A request should be in flight");

  // While Skip A is still in flight, user switches to Session B.
  const btnB = findSessionBtn("Session B");
  assert.ok(btnB, "Session B button not found");
  await btnB.listeners.click[0]();
  await new Promise((r) => setTimeout(r, 30));
  assert.equal(getEl("detail-title").textContent, "Session B");

  const fetchABefore = detailFetchCounts["s-a"];
  // Now Skip A resolves late.
  resolveSkipA();
  await skipPromise;
  await new Promise((r) => setTimeout(r, 30));

  // UI MUST remain on Session B and MUST NOT re-fetch/re-select Session A!
  assert.equal(getEl("detail-title").textContent, "Session B", "delayed skip A overwrote Session B");
  assert.equal(detailFetchCounts["s-a"], fetchABefore, "delayed skip A must not re-select Session A");
  console.log("ISSUE105_DELAYED_SKIP_VM_OK");
})().catch((e) => { console.error(e); process.exit(1); });
`
	appJSPath := filepath.Join(t.TempDir(), "app.js")
	if err := os.WriteFile(appJSPath, jsRaw, 0o600); err != nil {
		t.Fatalf("write temp app.js: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), nodeBin, "-e", script, appJSPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Issue #105 delayed skip Web VM test failed: %v\noutput:\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "ISSUE105_DELAYED_SKIP_VM_OK") {
		t.Fatalf("unexpected VM output: %s", string(out))
	}
}
