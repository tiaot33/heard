package web

import (
	json "encoding/json/v2"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/service"
)

func TestWebDuplicateFoldingEndpointsAndStaticControls(t *testing.T) {
	fx := newTestFixture(t)
	ctx := t.Context()

	if _, err := fx.store.Writer().ExecContext(ctx, `
		UPDATE sessions SET duplicate_of_session_id = 'sess-1' WHERE id = 'sess-2'
	`); err != nil {
		t.Fatalf("mark sess-2 duplicate: %v", err)
	}

	doGet := func(path string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+fx.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, raw
	}

	code, raw := doGet("/api/v1/sessions")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/sessions status = %d: %s", code, raw)
	}
	var listDef service.ListSessionsOutput
	if err := json.Unmarshal(raw, &listDef); err != nil {
		t.Fatalf("unmarshal listDef: %v", err)
	}
	if len(listDef.Sessions) != 1 || listDef.Sessions[0].SessionID != "sess-1" || listDef.HiddenDuplicateCount != 1 {
		t.Fatalf("listDef = %+v", listDef)
	}

	code, raw = doGet("/api/v1/sessions?include_duplicates=true")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/sessions include_duplicates status = %d: %s", code, raw)
	}
	var listAll service.ListSessionsOutput
	if err := json.Unmarshal(raw, &listAll); err != nil {
		t.Fatalf("unmarshal listAll: %v", err)
	}
	if len(listAll.Sessions) != 2 || listAll.HiddenDuplicateCount != 0 {
		t.Fatalf("listAll = %+v", listAll)
	}

	code, raw = doGet("/api/v1/stats?granularity=week")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/stats status = %d: %s", code, raw)
	}
	var stDef service.VoiceStatsOutput
	if err := json.Unmarshal(raw, &stDef); err != nil {
		t.Fatalf("unmarshal stDef: %v", err)
	}
	if stDef.SessionCount != 1 || stDef.HiddenDuplicateCount != 1 {
		t.Fatalf("stDef = %+v", stDef)
	}

	code, raw = doGet("/api/v1/stats?granularity=week&include_duplicates=true")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/stats include_duplicates status = %d: %s", code, raw)
	}
	var stAll service.VoiceStatsOutput
	if err := json.Unmarshal(raw, &stAll); err != nil {
		t.Fatalf("unmarshal stAll: %v", err)
	}
	if stAll.SessionCount != 2 || stAll.HiddenDuplicateCount != 0 {
		t.Fatalf("stAll = %+v", stAll)
	}

	for _, badPath := range []string{
		"/api/v1/sessions?include_duplicates=bogus",
		"/api/v1/stats?include_duplicates=bogus",
	} {
		code, _ = doGet(badPath)
		if code != http.StatusBadRequest {
			t.Fatalf("GET %s status = %d, want 400", badPath, code)
		}
	}

	code, raw = doGet("/api/v1/sessions/sess-1")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/sessions/sess-1 status = %d: %s", code, raw)
	}
	var detail SessionDetailResponse
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatalf("unmarshal detail: %v", err)
	}
	if len(detail.DuplicateSessions) != 1 || detail.DuplicateSessions[0].SessionID != "sess-2" {
		t.Fatalf("detail duplicate_sessions = %+v", detail.DuplicateSessions)
	}

	indexResp, err := http.Get(fx.ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	indexHTML, _ := io.ReadAll(indexResp.Body)
	_ = indexResp.Body.Close()
	for _, token := range []string{"filter-include-duplicates", "显示重复副本", "detail-undeduplicate-btn", "detail-duplicate-sessions"} {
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
	for _, token := range []string{"include_duplicates", "undeduplicate", "duplicate_sessions", "duplicate_of_session_id", "updateFoldControls", "renderDetailDuplicateInfo(merged)", "sessionQuerySeq", "sessionMutSeq"} {
		if !strings.Contains(string(jsBody), token) {
			t.Fatalf("app.js missing %q", token)
		}
	}
	if strings.Contains(string(jsBody), "updateNoiseFoldBar") {
		t.Fatal("app.js still references removed updateNoiseFoldBar")
	}
	if strings.Count(string(jsBody), "renderDetailDuplicateInfo(detail);") != 1 {
		t.Fatalf("expected exactly 1 renderDetailDuplicateInfo(detail); call, got %d", strings.Count(string(jsBody), "renderDetailDuplicateInfo(detail);"))
	}
}

func TestWebAppJSStateSyncRaces(t *testing.T) {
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

function makeEl(tag, id = "") {
  const listeners = new Map();
  let _classList = makeClassList("");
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
    setAttribute() {},
    removeAttribute() {},
    focus() {},
    pause() {},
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

const tabBtns = ["stats", "sessions", "drafts", "hotwords", "ops"].map((t) => {
  const b = makeEl("button");
  b.dataset.tab = t;
  return b;
});
const panels = ["stats", "sessions", "drafts", "hotwords", "ops"].map((t) => {
  const p = makeEl("section");
  p.dataset.panel = t;
  return p;
});

const storage = new Map();
const sessionStorage = {
  getItem: (k) => (storage.has(k) ? storage.get(k) : null),
  setItem: (k, v) => storage.set(k, String(v)),
  removeItem: (k) => storage.delete(k),
};

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

function jsonResp(obj, status = 200) {
  return {
    ok: status >= 200 && status < 300,
    status,
    text: async () => JSON.stringify(obj),
  };
}

let fetchHandler = async () => jsonResp({});
const ctx = {
  console,
  setTimeout,
  clearTimeout,
  URLSearchParams,
  Headers,
  Date,
  Intl,
  Number,
  String,
  Boolean,
  Array,
  Object,
  Math,
  JSON,
  Promise,
  Error,
  RegExp,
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

const flushMicrotasks = async () => {
  await new Promise((r) => setTimeout(r, 0));
  await new Promise((r) => setTimeout(r, 0));
};

function collectTexts(node, out = []) {
  if (!node) return out;
  if (node.textContent) out.push(node.textContent);
  for (const ch of node.children || []) collectTexts(ch, out);
  return out;
}

(async () => {
  vm.runInNewContext(appSource, ctx);

  // Connect token
  fetchHandler = async (url) => {
    if (url.startsWith("/api/v1/stats")) return jsonResp({ total_duration_ms: 0, session_count: 0, total_turns: 0 });
    if (url === "/api/v1/web/audio-session") return jsonResp({ session_id: "as-1" });
    if (url.startsWith("/api/v1/drafts")) return jsonResp({ drafts: [] });
    if (url.startsWith("/api/v1/sessions")) return jsonResp({ sessions: [], hidden_noise_count: 0, hidden_duplicate_count: 0 });
    return jsonResp({});
  };
  getEl("token-input").value = "tok-1";
  await getEl("auth-form").dispatch("submit");
  await flushMicrotasks();

  // --- Scenario 1 (P2 #13): Cleared search stale response must NOT overwrite list hidden badges ---
  const slowSearch = deferred();
  fetchHandler = async (url) => {
    if (url.startsWith("/api/v1/search")) return slowSearch.promise;
    if (url.startsWith("/api/v1/sessions")) {
      return jsonResp({
        sessions: [{ session_id: "s-list", title: "List Session", kind: "meeting", status: "done", started_at: "2026-12-14T10:00:00Z", duration_ms: 60000 }],
        hidden_noise_count: 2,
        hidden_duplicate_count: 4,
      });
    }
    return jsonResp({});
  };
  getEl("filter-search").value = "budget";
  const searchP = getEl("sessions-filter-form").dispatch("submit");
  await flushMicrotasks();

  // Clear search box while search is still in flight
  getEl("filter-search").value = "";
  await getEl("filter-search").dispatch("input");
  await flushMicrotasks();
  assert.strictEqual(getEl("duplicate-count-badge").textContent, "4");
  assert.strictEqual(getEl("noise-count-badge").textContent, "2");

  // Resolve slow search afterward; must be ignored!
  slowSearch.resolve(jsonResp({ results: [], hidden_noise_count: 0, hidden_duplicate_count: 0 }));
  await searchP;
  await flushMicrotasks();
  assert.strictEqual(getEl("duplicate-count-badge").textContent, "4", "stale search must not clobber duplicate badge");
  assert.strictEqual(getEl("noise-count-badge").textContent, "2", "stale search must not clobber noise badge");
  assert.ok(collectTexts(getEl("sessions-list")).includes("List Session"), "stale search must not overwrite session list");

  // --- Scenario 2 (P2 #12): Stale edit response finishing AFTER newer undeduplicate must NOT revert duplicate_of_session_id ---
  const staleEditResp = deferred();
  const undedupResp = deferred();
  let serverDupOf = "dual-1";
  let serverTitle = "Old Title";
  fetchHandler = async (url, opts) => {
    if (url === "/api/v1/sessions/s-dup" && (!opts.method || opts.method === "GET")) {
      return jsonResp({
        session_id: "s-dup", title: serverTitle, kind: "conversation", status: "done",
        duplicate_of_session_id: serverDupOf, started_at: "2026-12-14T10:00:00Z", duration_ms: 60000,
        tags: [], audio_assets: [], speakers: [], key_conclusions: [],
      });
    }
    if (url.startsWith("/api/v1/sessions/s-dup/transcript")) return jsonResp({ entries: [], total_pages: 1, started_at: "2026-12-14T10:00:00Z" });
    if (url === "/api/v1/sessions/s-dup" && opts.method === "PATCH") {
      const body = JSON.parse(opts.body);
      if (body.undeduplicate) {
        serverDupOf = "";
        return undedupResp.promise;
      }
      serverTitle = body.title || serverTitle;
      return staleEditResp.promise;
    }
    if (url.startsWith("/api/v1/sessions?")) {
      return jsonResp({
        sessions: [{
          session_id: "s-dup", title: serverTitle, kind: "conversation", status: "done",
          duplicate_of_session_id: serverDupOf, started_at: "2026-12-14T10:00:00Z", duration_ms: 60000,
        }],
        hidden_noise_count: 0,
        hidden_duplicate_count: serverDupOf ? 1 : 0,
      });
    }
    return jsonResp({});
  };

  // Load s-dup into list & select it
  await getEl("sessions-filter-form").dispatch("submit");
  await flushMicrotasks();
  const firstCard = getEl("sessions-list").children.find((c) => c.tagName === "BUTTON");
  assert.ok(firstCard, "expected session card button");
  await firstCard.dispatch("click");
  await flushMicrotasks();
  assert.strictEqual(getEl("detail-duplicate-banner").classList.contains("hidden"), false);

  // Open edit form and submit (in flight)
  await getEl("detail-edit-btn").dispatch("click");
  getEl("detail-edit-title-input").value = "Renamed Title";
  const editP = getEl("detail-edit-form").dispatch("submit");
  await flushMicrotasks();

  // Click undeduplicate while edit is still in flight; undeduplicate resolves FIRST
  const undedupP = getEl("detail-undeduplicate-btn").dispatch("click");
  undedupResp.resolve(jsonResp({
    session_id: "s-dup", title: "Renamed Title", kind: "conversation", status: "done",
    duplicate_of_session_id: "", tags: [], speakers: [], key_conclusions: [],
  }));
  await undedupP;
  await flushMicrotasks();
  assert.strictEqual(getEl("detail-duplicate-banner").classList.contains("hidden"), true);

  // Now stale edit resolves with stale duplicate_of_session_id: "dual-1"
  staleEditResp.resolve(jsonResp({
    session_id: "s-dup", title: "Renamed Title", kind: "conversation", status: "done",
    duplicate_of_session_id: "dual-1", tags: [], speakers: [], key_conclusions: [],
  }));
  await editP;
  await flushMicrotasks();
  assert.strictEqual(getEl("detail-duplicate-banner").classList.contains("hidden"), true, "stale edit must not re-show duplicate banner");
  assert.ok(!collectTexts(getEl("sessions-list")).includes("重复副本"), "stale edit must not re-add duplicate badge in list");

  // --- Scenario 3 (P2 #11): Deleting secondary union dual (0 direct children) & mid-flight selection switch still refresh query ---
  let listFetchCount = 0;
  const deleteResp = deferred();
  const undedupSwitchResp = deferred();
  fetchHandler = async (url, opts) => {
    if (url.startsWith("/api/v1/sessions?")) {
      listFetchCount++;
      return jsonResp({
        sessions: [
          { session_id: "dual-sec", title: "Secondary Dual", kind: "meeting", status: "done", started_at: "2026-12-14T10:00:00Z", duration_ms: 60000 },
          { session_id: "other-sess", title: "Other Session", kind: "meeting", status: "done", duplicate_of_session_id: "dual-pri", started_at: "2026-12-14T10:05:00Z", duration_ms: 60000 },
        ],
        hidden_noise_count: 0,
        hidden_duplicate_count: 0,
      });
    }
    if (url === "/api/v1/sessions/dual-sec" && (!opts.method || opts.method === "GET")) {
      return jsonResp({
        session_id: "dual-sec", title: "Secondary Dual", kind: "meeting", status: "done",
        duplicate_sessions: [], duplicate_of_session_id: "", audio_assets: [], speakers: [], key_conclusions: [],
      });
    }
    if (url === "/api/v1/sessions/other-sess" && (!opts.method || opts.method === "GET")) {
      return jsonResp({
        session_id: "other-sess", title: "Other Session", kind: "meeting", status: "done",
        duplicate_sessions: [], duplicate_of_session_id: "dual-pri", audio_assets: [], speakers: [], key_conclusions: [],
      });
    }
    if (url.includes("/transcript")) return jsonResp({ entries: [], total_pages: 1, started_at: "2026-12-14T10:00:00Z" });
    if (url === "/api/v1/sessions/dual-sec" && opts.method === "DELETE") return deleteResp.promise;
    if (url === "/api/v1/sessions/other-sess" && opts.method === "PATCH") return undedupSwitchResp.promise;
    if (url.startsWith("/api/v1/drafts")) return jsonResp({ drafts: [] });
    return jsonResp({});
  };

  await getEl("sessions-filter-form").dispatch("submit");
  await flushMicrotasks();
  const cards = getEl("sessions-list").children.filter((c) => c.tagName === "BUTTON");
  await cards[0].dispatch("click");
  await flushMicrotasks();

  // Delete secondary union dual with 0 direct children
  await getEl("detail-delete-btn").dispatch("click");
  const beforeDeleteFetches = listFetchCount;
  const delP = getEl("detail-delete-confirm-btn").dispatch("click");
  await flushMicrotasks();
  // Switch selection mid-flight!
  await cards[1].dispatch("click");
  await flushMicrotasks();
  deleteResp.resolve(jsonResp({ deleted: true, files_deleted: 1 }));
  await delP;
  await flushMicrotasks();
  assert.ok(listFetchCount > beforeDeleteFetches, "delete must always refresh session query even with 0 direct children and mid-flight switch");

  // Undeduplicate other-sess and switch away mid-flight
  const beforeUndedupFetches = listFetchCount;
  const uP = getEl("detail-undeduplicate-btn").dispatch("click");
  await flushMicrotasks();
  await cards[0].dispatch("click");
  await flushMicrotasks();
  undedupSwitchResp.resolve(jsonResp({ session_id: "other-sess", duplicate_of_session_id: "", audio_assets: [], speakers: [], key_conclusions: [] }));
  await uP;
  await flushMicrotasks();
  assert.ok(listFetchCount > beforeUndedupFetches, "undeduplicate must always refresh session query even if selection switched mid-flight");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	cmd := exec.CommandContext(t.Context(), nodeBin, "-e", script, appJSPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Web UI state-sync race test failed: %v\noutput:\n%s", err, string(out))
	}
}
