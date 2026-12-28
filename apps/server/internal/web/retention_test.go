package web

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRetentionOpsEmbeddedAssets(t *testing.T) {
	htmlRaw, err := fs.ReadFile(staticEmbedFS, "static/index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	html := string(htmlRaw)
	for _, needle := range []string{
		`id="retention-ops-card"`,
		`id="retention-schedule-form"`,
		`id="retention-enabled-toggle"`,
		`id="retention-cron-input"`,
		`id="retention-dry-run-btn"`,
		`id="retention-run-now-btn"`,
		`id="retention-run-confirm"`,
		`id="retention-dry-run-panel"`,
		`id="retention-presets-list"`,
		`id="retention-custom-rules-list"`,
		`id="retention-rule-form"`,
		`id="retention-expr-details"`,
		`id="retention-rule-expr"`,
		`id="retention-expr-status"`,
	} {
		if !strings.Contains(html, needle) {
			t.Fatalf("index.html missing %q", needle)
		}
	}

	jsRaw, err := fs.ReadFile(staticEmbedFS, "static/app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	js := string(jsRaw)
	for _, needle := range []string{
		"/api/v1/ops/retention/rules",
		"/api/v1/ops/retention/dry-run",
		"/api/v1/ops/retention/run",
		"loadRetentionRules",
		"renderRetentionPanel",
		"validateRetentionExprLive",
		"handleConfirmRetentionRun",
		"invalidateRetentionPreviewAndConfirm",
		"retentionPreviewSeq",
	} {
		if !strings.Contains(js, needle) {
			t.Fatalf("app.js missing %q", needle)
		}
	}
}

func TestRetentionConfirmBarInvalidationOnRuleMutation(t *testing.T) {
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
    tagName: "",
    type: "",
    value: "",
    checked: false,
    disabled: false,
    textContent: "",
    className: "",
    dataset: {},
    children: [],
    listeners: {},
    style: {},
    classList: makeClassList(id === "retention-run-confirm" || id === "retention-dry-run-panel" || id === "retention-rule-form-wrap" ? ["hidden"] : []),
    setAttribute(k, v) { this[k] = v; },
    getAttribute(k) { return this[k] || ""; },
    removeAttribute(k) { delete this[k]; },
    addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); },
    appendChild(child) { this.children.push(child); return child; },
    replaceChildren(...nodes) { this.children = nodes; },
    querySelectorAll() { return []; },
    querySelector() { return null; },
    focus() {},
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

function findCheckboxes(node, out = []) {
  if (!node) return out;
  if (node.type === "checkbox") out.push(node);
  for (const ch of node.children || []) findCheckboxes(ch, out);
  return out;
}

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
localStorage.setItem("heard_bearer_token", "tok-ret");
localStorage.setItem("heard_remember_token", "1");

let rulesState = [
  { id: "preset_conversation_90d", name: "90 天前普通对话删原声留文字", enabled: true, priority: 10, older_than_days: 90, kinds: ["conversation"], source_types: [], only_self_not_participated: false, exclude_tags: ["keep_audio"], is_preset: true },
  { id: "preset_unparticipated_30d", name: "30 天前我未参与对话删原声", enabled: false, priority: 20, older_than_days: 30, kinds: [], source_types: [], only_self_not_participated: true, exclude_tags: ["keep_audio"], is_preset: true },
];
let deferredDryRunResolve = null;

const fetch = async (url, opts = {}) => {
  const method = opts.method || "GET";
  const jsonResp = (obj) => ({ ok: true, status: 200, text: async () => JSON.stringify(obj) });
  if (url === "/api/v1/web/audio-session") return jsonResp({ ok: true, session_id: "as-1", expires_in_seconds: 3600 });
  if (url === "/api/v1/capabilities") return jsonResp({ asr_configured: true });
  if (url.startsWith("/api/v1/drafts/count")) return jsonResp({ count: 0 });
  if (url.startsWith("/api/v1/stats")) return jsonResp({ total_duration_ms: 0, session_count: 0 });
  if (url === "/api/v1/ops/retention/rules" && method === "GET") {
    return jsonResp({ config: { enabled: false, cron_expr: "0 3 * * *", timezone: "Asia/Shanghai" }, rules: rulesState, protected_tag: "keep_audio" });
  }
  if (url === "/api/v1/ops/retention/rules" && method === "PUT") {
    const body = JSON.parse(opts.body || "{}");
    if (body.rule) {
      rulesState = rulesState.map((r) => (r.id === body.rule.id ? { ...r, ...body.rule } : r));
    }
    return jsonResp({ config: { enabled: false, cron_expr: "0 3 * * *", timezone: "Asia/Shanghai" }, rules: rulesState, protected_tag: "keep_audio" });
  }
  if (url === "/api/v1/ops/retention/dry-run" && method === "POST") {
    if (deferredDryRunResolve === "defer") {
      return await new Promise((resolve) => {
        deferredDryRunResolve = () => resolve(jsonResp({ evaluated_sessions: 10, matched_sessions: 1, estimated_files_deleted: 1, estimated_bytes_freed: 1024, skipped_guardrails: {}, rule_matches: [], samples: [] }));
      });
    }
    return jsonResp({ evaluated_sessions: 10, matched_sessions: 1, estimated_files_deleted: 1, estimated_bytes_freed: 1024, skipped_guardrails: {}, rule_matches: [], samples: [] });
  }
  return jsonResp({});
};

const document = {
  readyState: "complete",
  visibilityState: "visible",
  activeElement: null,
  getElementById: getEl,
  createElement: (tag) => { const n = makeEl(""); n.tagName = String(tag).toUpperCase(); return n; },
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
  // Load retention rules into panel.
  await getEl("retention-refresh-btn").listeners.click[0]();
  await new Promise((r) => setTimeout(r, 20));

  // 1. Open confirm bar via "立即执行" -> confirm bar & dry-run panel become visible with "预计清理 1 条".
  await getEl("retention-run-now-btn").listeners.click[0]();
  assert.equal(getEl("retention-run-confirm").classList.contains("hidden"), false, "confirm bar must open");
  assert.match(getEl("retention-run-confirm-text").textContent, /预计清理 1 条/);
  assert.equal(getEl("retention-dry-run-panel").classList.contains("hidden"), false, "dry-run panel must open");

  // 2. Toggle second preset ON -> stale confirm bar AND dry-run preview MUST close immediately!
  const cbs = findCheckboxes(getEl("retention-presets-list"));
  assert.equal(cbs.length, 2);
  cbs[1].checked = true;
  await cbs[1].listeners.change[0]();
  assert.equal(getEl("retention-run-confirm").classList.contains("hidden"), true, "toggling rule must close stale confirm bar");
  assert.equal(getEl("retention-dry-run-panel").classList.contains("hidden"), true, "toggling rule must clear stale dry-run preview");

  // 3. In-flight slow dry-run from openRetentionRunConfirm must be discarded if refresh/mutation happens before it resolves!
  deferredDryRunResolve = "defer";
  const pendingConfirm = getEl("retention-run-now-btn").listeners.click[0]();
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(typeof deferredDryRunResolve, "function", "dry-run request should be in-flight");
  // Trigger refresh invalidation while preview is still in-flight.
  getEl("retention-refresh-btn").listeners.click[0]();
  deferredDryRunResolve();
  await pendingConfirm;
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(getEl("retention-run-confirm").classList.contains("hidden"), true, "stale in-flight confirm preview must NOT re-open confirm bar");
  assert.equal(getEl("retention-dry-run-panel").classList.contains("hidden"), true, "stale in-flight preview must NOT re-open dry-run panel");

  // 4. In-flight draft expr validation ("校验并预览此规则") must also be invalidated when rules mutate/refresh!
  deferredDryRunResolve = "defer";
  getEl("retention-rule-name").value = "Draft";
  getEl("retention-rule-days").value = "30";
  getEl("retention-rule-priority").value = "100";
  getEl("retention-rule-expr").value = "age_days >= 30";
  const pendingDraftPreview = getEl("retention-expr-validate-btn").listeners.click[0]();
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(typeof deferredDryRunResolve, "function", "draft expr preview should be in-flight");
  getEl("retention-refresh-btn").listeners.click[0]();
  deferredDryRunResolve();
  await pendingDraftPreview;
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(getEl("retention-dry-run-panel").classList.contains("hidden"), true, "stale in-flight draft expr preview must NOT resurrect dry-run panel");
  console.log("RETENTION_WEB_VM_OK");
})().catch((e) => { console.error(e); process.exit(1); });
`
	appJSPath := filepath.Join(t.TempDir(), "app.js")
	if err := os.WriteFile(appJSPath, jsRaw, 0o600); err != nil {
		t.Fatalf("write temp app.js: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), nodeBin, "-e", script, appJSPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("retention Web VM test failed: %v\noutput:\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "RETENTION_WEB_VM_OK") {
		t.Fatalf("unexpected Web VM output: %s", string(out))
	}
}
