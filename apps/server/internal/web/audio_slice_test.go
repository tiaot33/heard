package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

func TestHandleStreamAudioServerSideSliceAndRange(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobeBin, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}

	fx := newTestFixture(t)
	fx.handler.sliceCache = newAudioSliceCache(filepath.Join(t.TempDir(), "slice-cache"))
	ctx := t.Context()

	// Create a 20-second Ogg Opus raw recording representing a long wearable bean recording.
	rawRel := filepath.Join("2026", "12", "long-bean.ogg")
	rawFull := filepath.Join(fx.archiveDir, rawRel)
	if err := os.MkdirAll(filepath.Dir(rawFull), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	if out, err := exec.CommandContext(ctx, ffmpegBin,
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=20",
		"-c:a", "libopus", "-b:a", "48k", rawFull,
	).CombinedOutput(); err != nil {
		t.Fatalf("synthesize ogg opus: %v\n%s", err, string(out))
	}
	rawBytes, err := os.ReadFile(rawFull)
	if err != nil {
		t.Fatalf("read raw ogg: %v", err)
	}
	sum := sha256.Sum256(rawBytes)

	// Insert a 6-second logical episode [5000ms, 11000ms) referencing the 20-second raw file.
	if _, err := fx.store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
		VALUES ('sess-sliced', 'Lunch Episode', 'offline_bean', '2026-12-18T04:00:05Z', '2026-12-18T04:00:11Z', 6000, 'asset-sliced', 'done', '2026-12-18T04:00:11Z', '2026-12-18T04:00:11Z')
	`); err != nil {
		t.Fatalf("insert sliced session: %v", err)
	}
	if _, err := fx.store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, source_offset_ms, source_end_ms, sha256, byte_size, storage_path, original_filename, meta_json, created_at)
		VALUES ('asset-sliced', 'sess-sliced', 0, 1, 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', '2026-12-18T04:00:05Z', '2026-12-18T04:00:11Z', 6000, 5000, 11000, ?, ?, 'archive/2026/12/long-bean.ogg', 'anker_long.ogg', '{}', '2026-12-18T04:00:11Z')
	`, hex.EncodeToString(sum[:]), len(rawBytes)); err != nil {
		t.Fatalf("insert sliced asset: %v", err)
	}

	// 1. Invalid slice query param returns 400.
	badReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-sliced/audio?asset_id=asset-sliced&slice=banana", nil)
	badReq.Header.Set("Authorization", "Bearer "+fx.token)
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("GET invalid slice: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid slice param status = %d, want 400", badResp.StatusCode)
	}

	// 2. Without slice=1, legacy raw stream behavior is preserved.
	fullReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-sliced/audio?asset_id=asset-sliced", nil)
	fullReq.Header.Set("Authorization", "Bearer "+fx.token)
	fullResp, err := http.DefaultClient.Do(fullReq)
	if err != nil {
		t.Fatalf("GET full audio: %v", err)
	}
	fullBody, _ := io.ReadAll(fullResp.Body)
	_ = fullResp.Body.Close()
	if fullResp.StatusCode != http.StatusOK || fullResp.Header.Get("X-Heard-Audio-Sliced") != "" {
		t.Fatalf("full audio status=%d sliced=%q", fullResp.StatusCode, fullResp.Header.Get("X-Heard-Audio-Sliced"))
	}
	if !bytes.Equal(fullBody, rawBytes) {
		t.Fatalf("full audio body length %d != raw %d", len(fullBody), len(rawBytes))
	}

	// 3. With slice=1, server returns only the 6-second cropped Ogg Opus episode starting at 00:00.
	sliceReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-sliced/audio?asset_id=asset-sliced&slice=1", nil)
	sliceReq.Header.Set("Authorization", "Bearer "+fx.token)
	sliceResp, err := http.DefaultClient.Do(sliceReq)
	if err != nil {
		t.Fatalf("GET sliced audio: %v", err)
	}
	slicedBody, _ := io.ReadAll(sliceResp.Body)
	_ = sliceResp.Body.Close()
	if sliceResp.StatusCode != http.StatusOK {
		t.Fatalf("GET sliced audio status = %d, want 200", sliceResp.StatusCode)
	}
	if got := sliceResp.Header.Get("X-Heard-Audio-Sliced"); got != "1" {
		t.Fatalf("X-Heard-Audio-Sliced = %q, want 1", got)
	}
	if got := sliceResp.Header.Get("Content-Type"); got != "audio/ogg" {
		t.Fatalf("sliced Content-Type = %q, want audio/ogg", got)
	}
	if !bytes.HasPrefix(slicedBody, []byte("OggS")) {
		t.Fatalf("sliced audio missing OggS header")
	}
	if len(slicedBody) >= len(rawBytes) {
		t.Fatalf("sliced audio size %d should be smaller than full 20s raw file %d", len(slicedBody), len(rawBytes))
	}

	slicedOut := filepath.Join(t.TempDir(), "out.ogg")
	if err := os.WriteFile(slicedOut, slicedBody, 0o600); err != nil {
		t.Fatalf("write sliced out: %v", err)
	}
	probeOut, err := exec.CommandContext(ctx, ffprobeBin,
		"-v", "error", "-show_entries", "format=duration,start_time", "-of", "json", slicedOut,
	).Output()
	if err != nil {
		t.Fatalf("ffprobe sliced out: %v", err)
	}
	var probe struct {
		Format struct {
			Duration  string `json:"duration"`
			StartTime string `json:"start_time"`
		} `json:"format"`
	}
	if err := json.Unmarshal(probeOut, &probe); err != nil {
		t.Fatalf("unmarshal ffprobe: %v", err)
	}
	durSec, err := strconv.ParseFloat(probe.Format.Duration, 64)
	if err != nil || durSec < 5.5 || durSec > 6.5 {
		t.Fatalf("sliced episode duration = %q (%.3fs), want ~6.0s (not 20s)", probe.Format.Duration, durSec)
	}
	startSec, err := strconv.ParseFloat(probe.Format.StartTime, 64)
	if err != nil || startSec > 0.1 {
		t.Fatalf("sliced episode start_time = %q, want ~0.0s", probe.Format.StartTime)
	}

	// 4. Subsequent HTTP Range request hits slice cache and returns 206 Partial Content.
	rangeReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-sliced/audio?asset_id=asset-sliced&slice=1", nil)
	rangeReq.Header.Set("Authorization", "Bearer "+fx.token)
	rangeReq.Header.Set("Range", "bytes=0-127")
	rangeResp, err := http.DefaultClient.Do(rangeReq)
	if err != nil {
		t.Fatalf("GET sliced audio range: %v", err)
	}
	rangeBody, _ := io.ReadAll(rangeResp.Body)
	_ = rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("sliced range status = %d, want 206", rangeResp.StatusCode)
	}
	if len(rangeBody) != 128 || !bytes.Equal(rangeBody, slicedBody[:128]) {
		t.Fatalf("sliced range body mismatch (len=%d)", len(rangeBody))
	}
}

func TestWebBrowserPreviewUsesCroppedAudioEndpointsNodeVM(t *testing.T) {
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

const createdAudios = [];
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
    title: "",
    dataset: {},
    style: {},
    children: [],
    isConnected: true,
    readyState: 4,
    networkState: 1,
    currentTime: 0,
    get src() { return attrs.get("src") || ""; },
    set src(v) { attrs.set("src", String(v)); },
    get className() { return _classList.toString(); },
    set className(v) { _classList = makeClassList(v); },
    get classList() { return _classList; },
    appendChild(child) {
      child.isConnected = true;
      this.children.push(child);
      if (child.tagName === "AUDIO") createdAudios.push(child);
      return child;
    },
    replaceChildren(...items) {
      for (const prev of this.children) prev.isConnected = false;
      this.children = [...items];
      for (const it of items) it.isConnected = true;
    },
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
  return { ok: status >= 200 && status < 300, status, headers: new Headers({ "content-type": "application/json" }), text: async () => JSON.stringify(obj) };
}

let fetchedUrls = [];
let blobCounter = 0;
let revokedUrls = [];
const mockURL = {
  createObjectURL: () => "blob:preview-" + (++blobCounter),
  revokeObjectURL: (u) => revokedUrls.push(u),
};

let fetchHandler = async (url) => {
  fetchedUrls.push(url);
  if (url.startsWith("/api/v1/sessions/s-lunch/audio-preview?")) {
    return {
      ok: true,
      status: 200,
      headers: new Headers({ "content-type": "audio/wav" }),
      blob: async () => ({ size: 160078, type: "audio/wav" }),
    };
  }
  if (url.startsWith("/api/v1/stats")) return jsonResp({ total_duration_ms: 0, session_count: 1, total_turns: 0 });
  if (url === "/api/v1/capabilities") return jsonResp({ asr_configured: true });
  if (url === "/api/v1/web/audio-session") return jsonResp({ session_id: "as-1" });
  if (url.startsWith("/api/v1/drafts")) return jsonResp({ drafts: [], total: 0 });
  if (url === "/api/v1/speakers") return jsonResp({ speakers: [] });
  if (url === "/api/v1/voiceprint/clusters") {
    return jsonResp({
      enabled: true, model_id: "wespeaker-v1", threshold: 0.55,
      total_unmatched: 1, pending_draft_samples: 0, multi_session_clusters: 1, singleton_clusters: 0,
      clusters: [{
        cluster_id: "cl-lunch", session_count: 2, total_speech_ms: 30000, source_types: { offline_bean: 2 },
        representative: { embedding_id: "e-1", session_id: "s-lunch", session_title: "午饭", session_started_at: "2026-12-18T03:55:58Z", speaker_label: "spk_1", source_type: "offline_bean", speech_ms: 30000, quality_score: 0.91, sample_start_ms: 311534, sample_end_ms: 324584, similarity: 1 },
        members: [{ embedding_id: "e-1", session_id: "s-lunch", session_title: "午饭", session_started_at: "2026-12-18T03:55:58Z", speaker_label: "spk_1", source_type: "offline_bean", speech_ms: 30000, quality_score: 0.91, sample_start_ms: 311534, sample_end_ms: 324584, similarity: 1 }],
      }],
    });
  }
  if (url.startsWith("/api/v1/sessions?")) {
    return jsonResp({ sessions: [{ session_id: "s-lunch", title: "午饭", kind: "conversation", status: "done", started_at: "2026-12-18T03:55:58Z", duration_ms: 622616 }] });
  }
  if (url === "/api/v1/sessions/s-lunch") {
    return jsonResp({
      session_id: "s-lunch", title: "午饭", kind: "conversation", status: "done",
      started_at: "2026-12-18T03:55:58Z", duration_ms: 622616, tags: [], key_conclusions: [],
      audio_assets: [{
        asset_id: "a-lunch", role: "primary", codec: "ogg_opus", channel_layout: "mono_mixed",
        started_at: "2026-12-18T03:55:58Z", duration_ms: 622616, byte_size: 146136130,
        source_offset_ms: 6023780, source_end_ms: 6646396,
      }],
      speakers: [{ speaker_label: "spk_1", talk_duration_ms: 284180, turn_count: 44, talk_ratio: 0.5, sample_start_ms: 311534, sample_end_ms: 324584 }],
    });
  }
  if (url.startsWith("/api/v1/sessions/s-lunch/transcript")) return jsonResp({ entries: [], total_pages: 1, started_at: "2026-12-18T03:55:58Z" });
  return jsonResp({});
};

const ctx = {
  console, setTimeout, clearTimeout, URL: mockURL, URLSearchParams, Headers, Date, Intl,
  Number, String, Boolean, Array, Object, Math, JSON, Promise, Error, RegExp, Set, Map,
  HTMLMediaElement: { NETWORK_LOADING: 2 },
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
  getEl("token-input").value = "tok-preview";
  await getEl("auth-form").dispatch("submit");
  await flush();

  // 1. Cluster preview in Speakers tab MUST call /api/v1/sessions/s-lunch/audio-preview (NOT full /audio).
  await tabBtns.find((b) => b.dataset.tab === "speakers").dispatch("click");
  await flush();
  const playBtn = findButtons(getEl("unmatched-clusters-section")).find((b) => b.textContent.includes("试听代表片段"));
  assert.ok(playBtn, "cluster preview button rendered");
  await playBtn.dispatch("click");
  await flush();
  const previewCall = fetchedUrls.find((u) => u.startsWith("/api/v1/sessions/s-lunch/audio-preview?"));
  assert.ok(previewCall, "cluster preview must fetch cropped /audio-preview endpoint");
  assert.ok(previewCall.includes("start_ms=311534") && previewCall.includes("end_ms=319534") && previewCall.includes("speaker_label=spk_1"),
    "cluster preview query params unexpected: " + previewCall);
  assert.strictEqual(createdAudios.length, 1);
  assert.ok(createdAudios[0].src.startsWith("blob:preview-"), "cluster preview audio must use cropped blob URL, got: " + createdAudios[0].src);

  // 2. Session detail main player for sliced episode MUST use &slice=1 and seek from 00:00 (not +6023.78s).
  await tabBtns.find((b) => b.dataset.tab === "sessions").dispatch("click");
  await flush();
  const sessItem = findButtons(getEl("sessions-list"))[0];
  await sessItem.dispatch("click");
  await flush();
  const detailAudio = getEl("detail-audio");
  assert.strictEqual(detailAudio.src, "/api/v1/sessions/s-lunch/audio?asset_id=a-lunch&slice=1",
    "sliced episode detail player must request &slice=1");
  assert.ok(!getEl("detail-asset-info").textContent.includes("139.4 MB"), "sliced episode info must not show 146MB raw parent file size");

  const spkPreviewBtn = findButtons(getEl("detail-speakers")).find((b) => b.textContent.includes("试听"));
  assert.ok(spkPreviewBtn, "session detail speaker preview button rendered");
  await spkPreviewBtn.dispatch("click");
  await flush();
  assert.ok(Math.abs(detailAudio.currentTime - 311.534) < 0.01,
    "sliced episode seek must be episode-relative (~311.534s), NOT raw-file offset (~6335s); got: " + detailAudio.currentTime);
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.CommandContext(t.Context(), nodeBin, "-e", script, appJSPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Web browser preview Node VM test failed: %v\noutput:\n%s", err, string(out))
	}
}
