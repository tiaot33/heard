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
