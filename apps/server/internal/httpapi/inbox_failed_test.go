package httpapi

import (
	json "encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/service"
)

func setupInboxFailedTest(t *testing.T) (*httptest.Server, *db.Store, string, string, *atomic.Int32) {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()
	archiveDir := filepath.Join(dataDir, "archive")
	inboxDir := filepath.Join(dataDir, "inbox")
	if err := os.MkdirAll(filepath.Join(inboxDir, ".failed"), 0o755); err != nil {
		t.Fatalf("mkdir inbox/.failed: %v", err)
	}

	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, archiveDir, logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	appSvc, err := service.New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	var wakeCount atomic.Int32
	const token = "inbox-failed-test-token"
	handler := NewHandler(
		ingestSvc,
		token,
		10<<20,
		logger,
		WithService(appSvc),
		WithInboxDir(inboxDir),
		WithJobsWake(func() { wakeCount.Add(1) }),
	)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts, store, inboxDir, token, &wakeCount
}

func TestListJobsIncludesSessionTitle(t *testing.T) {
	ts, store, _, token, _ := setupInboxFailedTest(t)
	ctx := t.Context()
	const nowStr = "2026-12-20T09:00:00Z"

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, summary, tags_json, created_at, updated_at)
		VALUES ('sess-title-1', 'Q2 产品路线图评审', 'desktop_macos', 'feishu', ?, ?, 60000, 'failed', '', '[]', ?, ?)
	`, nowStr, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, chunk_index, is_final_chunk, role, source_type, source_app, channel_layout, sample_rate_hz, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, original_filename, meta_json, created_at)
		VALUES ('asset-t1', 'sess-title-1', 0, 1, 'primary', 'desktop_macos', 'feishu', 'dual_me_remote', 16000, 'wav', ?, ?, 60000, 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 1024, 'archive/a.wav', 'a.wav', '{}', ?)
	`, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("insert asset: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, failed_stage, attempts, max_attempts, last_error, created_at, updated_at)
		VALUES ('job-with-title', 'sess-title-1', 'asset-t1', 'transcribe', 'failed', 'failed', 'asr', 3, 3, 'timeout', ?, ?)
	`, nowStr, nowStr); err != nil {
		t.Fatalf("insert job with session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO raw_recordings (id, source_type, source_app, device_name, channel_layout, sample_rate_hz, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, original_filename, meta_json, status, created_at, updated_at)
		VALUES ('raw-t1', 'offline_bean', 'plaud', 'plaud', 'mono_mixed', 16000, 'mp3', ?, ?, 1800000, 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb', 2048, 'archive/r.mp3', 'r.mp3', '{}', 'queued', ?, ?)
	`, nowStr, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("insert raw recording: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, raw_recording_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
		VALUES ('job-raw-only', NULL, NULL, 'raw-t1', 'slice', 'queued', 'queued', 0, 3, ?, ?)
	`, nowStr, nowStr); err != nil {
		t.Fatalf("insert raw job: %v", err)
	}

	client := &http.Client{Transport: bearerRoundTripper{token: token}}
	resp, err := client.Get(ts.URL + "/api/v1/jobs?limit=20")
	if err != nil {
		t.Fatalf("GET /api/v1/jobs: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/jobs status=%d body=%s", resp.StatusCode, body)
	}

	var out struct {
		Jobs []service.JobItem `json:"jobs"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("unmarshal jobs: %v", err)
	}
	byID := make(map[string]service.JobItem, len(out.Jobs))
	for _, j := range out.Jobs {
		byID[j.JobID] = j
	}
	if got := byID["job-with-title"].SessionTitle; got != "Q2 产品路线图评审" {
		t.Fatalf("job-with-title session_title = %q, want %q", got, "Q2 产品路线图评审")
	}
	if got := byID["job-raw-only"].SessionTitle; got != "" {
		t.Fatalf("job-raw-only session_title = %q, want empty", got)
	}
}

func TestInboxFailedListAggregatesErrAndFiltersErrFiles(t *testing.T) {
	ts, _, inboxDir, token, _ := setupInboxFailedTest(t)
	failedDir := filepath.Join(inboxDir, ".failed")
	plaudDir := filepath.Join(failedDir, "plaud")
	if err := os.MkdirAll(plaudDir, 0o755); err != nil {
		t.Fatalf("mkdir plaud failed dir: %v", err)
	}

	// Direct <name>.err + <name>.meta.json
	if err := os.WriteFile(filepath.Join(failedDir, "corrupt_meeting.opus"), []byte("bad-opus"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(failedDir, "corrupt_meeting.opus.err"), []byte("Ogg Opus tail frame corrupted\nline 2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(failedDir, "corrupt_meeting.opus.meta.json"), []byte(`{"schema_version":"1.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Stem <stem>.err inside plaud subdir
	if err := os.WriteFile(filepath.Join(plaudDir, "bean_clip.m4a"), []byte("bad-m4a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plaudDir, "bean_clip.err"), []byte("moov atom not found"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Orphan .err file should never appear as a row
	if err := os.WriteFile(filepath.Join(failedDir, "orphan.err"), []byte("orphan error"), 0o644); err != nil {
		t.Fatal(err)
	}

	client := &http.Client{Transport: bearerRoundTripper{token: token}}
	resp, err := client.Get(ts.URL + "/api/v1/inbox/failed")
	if err != nil {
		t.Fatalf("GET /api/v1/inbox/failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}

	var out struct {
		Items []InboxFailedItem `json:"items"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out.Items) != 2 {
		t.Fatalf("expected 2 audio items (no .err standalone rows), got %d: %+v", len(out.Items), out.Items)
	}
	byPath := map[string]InboxFailedItem{}
	for _, it := range out.Items {
		byPath[it.Path] = it
	}
	rootItem, ok := byPath["corrupt_meeting.opus"]
	if !ok {
		t.Fatalf("missing corrupt_meeting.opus in %+v", out.Items)
	}
	if rootItem.ErrorMessage != "Ogg Opus tail frame corrupted\nline 2" || !rootItem.HasSidecar {
		t.Fatalf("unexpected root item: %+v", rootItem)
	}
	plaudItem, ok := byPath["plaud/bean_clip.m4a"]
	if !ok {
		t.Fatalf("missing plaud/bean_clip.m4a in %+v", out.Items)
	}
	if plaudItem.ErrorMessage != "moov atom not found" || plaudItem.Subdir != "plaud" {
		t.Fatalf("unexpected plaud item: %+v", plaudItem)
	}
}

func TestInboxFailedRetryAndDeleteLifecycle(t *testing.T) {
	ts, _, inboxDir, token, wakeCount := setupInboxFailedTest(t)
	failedDir := filepath.Join(inboxDir, ".failed")
	plaudFailedDir := filepath.Join(failedDir, "plaud")
	if err := os.MkdirAll(plaudFailedDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// File 1: root retry (with sidecar + .err)
	if err := os.WriteFile(filepath.Join(failedDir, "retry_me.wav"), []byte("wav-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(failedDir, "retry_me.wav.meta.json"), []byte(`{"schema_version":"1.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(failedDir, "retry_me.wav.err"), []byte("transient err"), 0o644); err != nil {
		t.Fatal(err)
	}

	// File 2: plaud subdir delete (with stem .err)
	if err := os.WriteFile(filepath.Join(plaudFailedDir, "drop_me.mp3"), []byte("mp3-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plaudFailedDir, "drop_me.err"), []byte("bad header"), 0o644); err != nil {
		t.Fatal(err)
	}

	client := &http.Client{Transport: bearerRoundTripper{token: token}}

	// Retry File 1
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/inbox/failed/retry_me.wav/retry", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST retry: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST retry status=%d body=%s", resp.StatusCode, body)
	}
	var retryRes InboxFailedRetryResult
	if err := json.Unmarshal(body, &retryRes); err != nil {
		t.Fatalf("unmarshal retry res: %v", err)
	}
	if !retryRes.Retried || retryRes.DestPath != "retry_me.wav" {
		t.Fatalf("unexpected retryRes: %+v", retryRes)
	}
	if wakeCount.Load() < 1 {
		t.Fatalf("expected jobsWakeFn called on retry")
	}
	// Audio & sidecar moved to inbox root, .err removed from .failed
	if _, err := os.Stat(filepath.Join(inboxDir, "retry_me.wav")); err != nil {
		t.Fatalf("expected retry_me.wav moved to inbox: %v", err)
	}
	if _, err := os.Stat(filepath.Join(inboxDir, "retry_me.wav.meta.json")); err != nil {
		t.Fatalf("expected sidecar moved to inbox: %v", err)
	}
	if _, err := os.Stat(filepath.Join(failedDir, "retry_me.wav")); !os.IsNotExist(err) {
		t.Fatalf("expected retry_me.wav removed from .failed")
	}
	if _, err := os.Stat(filepath.Join(failedDir, "retry_me.wav.err")); !os.IsNotExist(err) {
		t.Fatalf("expected retry_me.wav.err cleaned from .failed")
	}

	// Delete File 2 in plaud subdir
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/v1/inbox/failed/drop_me.mp3?subdir=plaud", nil)
	delResp, err := client.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE failed: %v", err)
	}
	delBody, _ := io.ReadAll(delResp.Body)
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE status=%d body=%s", delResp.StatusCode, delBody)
	}
	if _, err := os.Stat(filepath.Join(plaudFailedDir, "drop_me.mp3")); !os.IsNotExist(err) {
		t.Fatalf("expected drop_me.mp3 deleted")
	}
	if _, err := os.Stat(filepath.Join(plaudFailedDir, "drop_me.err")); !os.IsNotExist(err) {
		t.Fatalf("expected drop_me.err deleted")
	}

	// Deleting already-deleted file returns 404
	delReq2, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/v1/inbox/failed/drop_me.mp3?subdir=plaud", nil)
	delResp2, err := client.Do(delReq2)
	if err != nil {
		t.Fatalf("DELETE 404: %v", err)
	}
	_ = delResp2.Body.Close()
	if delResp2.StatusCode != http.StatusNotFound {
		t.Fatalf("DELETE missing status=%d, want 404", delResp2.StatusCode)
	}

	// Retrying nonexistent file returns 404
	retry404Req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/inbox/failed/nonexistent.wav/retry", nil)
	retry404Resp, err := client.Do(retry404Req)
	if err != nil {
		t.Fatalf("POST retry 404: %v", err)
	}
	_ = retry404Resp.Body.Close()
	if retry404Resp.StatusCode != http.StatusNotFound {
		t.Fatalf("POST retry missing status=%d, want 404", retry404Resp.StatusCode)
	}
}

func TestInboxFailedPathTraversalAndSecurityGuards(t *testing.T) {
	ts, _, inboxDir, token, _ := setupInboxFailedTest(t)
	failedDir := filepath.Join(inboxDir, ".failed")

	// Sensitive outside file that must NEVER be touched
	outsideFile := filepath.Join(inboxDir, "keep_me.wav")
	if err := os.WriteFile(outsideFile, []byte("precious-audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Real failed file + .err companion
	if err := os.WriteFile(filepath.Join(failedDir, "sample.wav"), []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(failedDir, "sample.wav.err"), []byte("err text"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink inside .failed pointing outside
	symlinkPath := filepath.Join(failedDir, "evil_link.wav")
	if err := os.Symlink(outsideFile, symlinkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	// Unauthenticated requests must be 401
	unauthReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/v1/inbox/failed/sample.wav", nil)
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth DELETE status=%d, want 401", unauthResp.StatusCode)
	}

	// Use custom client that does NOT follow redirects so ../ path clean tests stay observable
	client := &http.Client{
		Transport: bearerRoundTripper{token: token},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Cases that MUST return 400 Bad Request on both DELETE and POST /retry
	bad400Paths := []struct {
		name    string
		rawSeg  string
		query   string
	}{
		{"encoded_slash_traversal", "..%2Fkeep_me.wav", ""},
		{"encoded_slash_lower", "..%2fkeep_me.wav", ""},
		{"encoded_backslash", "..%5Ckeep_me.wav", ""},
		{"encoded_nul", "sample%00.wav", ""},
		{"encoded_dotdot", "%2e%2e", ""},
		{"embedded_dotdot", "a..b.wav", ""},
		{"hidden_dotfile", ".secret.wav", ""},
		{"direct_err_file", "sample.wav.err", ""},
		{"direct_stem_err", "sample.err", ""},
		{"direct_meta_json", "sample.wav.meta.json", ""},
		{"symlink_target", "evil_link.wav", ""},
		{"invalid_subdir_traversal", "sample.wav", "subdir=.."},
		{"invalid_subdir_unknown", "sample.wav", "subdir=etc"},
	}

	for _, tc := range bad400Paths {
		t.Run("DELETE_"+tc.name, func(t *testing.T) {
			rawURL := ts.URL + "/api/v1/inbox/failed/" + tc.rawSeg
			if tc.query != "" {
				rawURL += "?" + tc.query
			}
			u, err := url.Parse(rawURL)
			if err != nil {
				t.Fatalf("parse url %s: %v", rawURL, err)
			}
			req := &http.Request{Method: http.MethodDelete, URL: u, Header: make(http.Header)}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("DELETE %s: %v", rawURL, err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("DELETE %s status=%d, want 400; body=%s", rawURL, resp.StatusCode, body)
			}
		})

		t.Run("RETRY_"+tc.name, func(t *testing.T) {
			rawURL := ts.URL + "/api/v1/inbox/failed/" + tc.rawSeg + "/retry"
			if tc.query != "" {
				rawURL += "?" + tc.query
			}
			u, err := url.Parse(rawURL)
			if err != nil {
				t.Fatalf("parse url %s: %v", rawURL, err)
			}
			req := &http.Request{Method: http.MethodPost, URL: u, Header: make(http.Header)}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("POST %s: %v", rawURL, err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("POST %s status=%d, want 400; body=%s", rawURL, resp.StatusCode, body)
			}
		})
	}

	// Raw unencoded "../" traversal must never succeed (ServeMux rejects/redirects/404s)
	for _, rawTraversal := range []struct {
		method string
		path   string
	}{
		{http.MethodDelete, "/api/v1/inbox/failed/../keep_me.wav"},
		{http.MethodPost, "/api/v1/inbox/failed/../keep_me.wav/retry"},
	} {
		req, _ := http.NewRequest(rawTraversal.method, ts.URL+rawTraversal.path, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", rawTraversal.method, rawTraversal.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			t.Fatalf("%s %s unexpectedly succeeded with %d", rawTraversal.method, rawTraversal.path, resp.StatusCode)
		}
	}

	// Verify outside file and sample.wav.err are still intact
	data, err := os.ReadFile(outsideFile)
	if err != nil || string(data) != "precious-audio" {
		t.Fatalf("outside file was modified or deleted: err=%v data=%q", err, data)
	}
	if _, err := os.Stat(filepath.Join(failedDir, "sample.wav.err")); err != nil {
		t.Fatalf("sample.wav.err should still exist: %v", err)
	}
}

func TestInboxFailedRetryPreservesDestinationSidecar(t *testing.T) {
	ts, _, inboxDir, token, _ := setupInboxFailedTest(t)
	failedDir := filepath.Join(inboxDir, ".failed")

	// Existing pending recording + stem sidecar in inbox
	if err := os.WriteFile(filepath.Join(inboxDir, "meeting.mp3"), []byte("pending-mp3"), 0o644); err != nil {
		t.Fatal(err)
	}
	const originalMeta = `{"schema_version":"1.0","title_hint":"original inbox metadata"}`
	if err := os.WriteFile(filepath.Join(inboxDir, "meeting.meta.json"), []byte(originalMeta), 0o644); err != nil {
		t.Fatal(err)
	}

	// Failed WAV with its own stem sidecar in .failed
	if err := os.WriteFile(filepath.Join(failedDir, "meeting.wav"), []byte("failed-wav"), 0o644); err != nil {
		t.Fatal(err)
	}
	const failedMeta = `{"schema_version":"1.0","title_hint":"failed recording metadata"}`
	if err := os.WriteFile(filepath.Join(failedDir, "meeting.meta.json"), []byte(failedMeta), 0o644); err != nil {
		t.Fatal(err)
	}

	client := &http.Client{Transport: bearerRoundTripper{token: token}}
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/inbox/failed/meeting.wav/retry", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST retry: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST retry status=%d body=%s", resp.StatusCode, body)
	}
	var out InboxFailedRetryResult
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("unmarshal retry res: %v", err)
	}
	if out.DestPath == "meeting.wav" {
		t.Fatalf("expected non-colliding retry filename when stem sidecar collides, got %q", out.DestPath)
	}

	// Original inbox sidecar must NOT be overwritten
	gotOrigMeta, err := os.ReadFile(filepath.Join(inboxDir, "meeting.meta.json"))
	if err != nil || string(gotOrigMeta) != originalMeta {
		t.Fatalf("original inbox sidecar corrupted: err=%v got=%q", err, string(gotOrigMeta))
	}

	// Retried audio and its paired sidecar must both land cleanly in inbox
	dstAudio := filepath.Join(inboxDir, out.DestPath)
	if _, err := os.Stat(dstAudio); err != nil {
		t.Fatalf("expected retried audio at %s: %v", dstAudio, err)
	}
	dstStem := strings.TrimSuffix(out.DestPath, filepath.Ext(out.DestPath))
	gotFailedMeta, err := os.ReadFile(filepath.Join(inboxDir, dstStem+".meta.json"))
	if err != nil || string(gotFailedMeta) != failedMeta {
		t.Fatalf("retried sidecar missing or wrong: err=%v got=%q", err, string(gotFailedMeta))
	}
}

func TestInboxFailedRetryLongFilenameKeepsSidecar(t *testing.T) {
	ts, _, inboxDir, token, _ := setupInboxFailedTest(t)
	failedDir := filepath.Join(inboxDir, ".failed")

	// 228 + 4 (.wav) = 232 bytes; direct sidecar = 242 bytes (both valid <= 255)
	longName := strings.Repeat("a", 228) + ".wav"
	// Existing file in inbox forces retry suffix allocation
	if err := os.WriteFile(filepath.Join(inboxDir, longName), []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(failedDir, longName), []byte("failed-long"), 0o644); err != nil {
		t.Fatal(err)
	}
	const longMeta = `{"schema_version":"1.0","title_hint":"long recording"}`
	if err := os.WriteFile(filepath.Join(failedDir, longName+".meta.json"), []byte(longMeta), 0o644); err != nil {
		t.Fatal(err)
	}

	client := &http.Client{Transport: bearerRoundTripper{token: token}}
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/inbox/failed/"+longName+"/retry", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST retry long filename: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST retry long filename status=%d body=%s", resp.StatusCode, body)
	}
	var out InboxFailedRetryResult
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out.DestPath) > 255 || len(out.DestPath+".meta.json") > 255 {
		t.Fatalf("dest path + sidecar exceeds 255 bytes: %q (%d)", out.DestPath, len(out.DestPath))
	}
	if _, err := os.Stat(filepath.Join(inboxDir, out.DestPath)); err != nil {
		t.Fatalf("missing retried long audio: %v", err)
	}
	gotMeta, err := os.ReadFile(filepath.Join(inboxDir, out.DestPath+".meta.json"))
	if err != nil || string(gotMeta) != longMeta {
		t.Fatalf("missing or wrong retried long sidecar: err=%v got=%q", err, string(gotMeta))
	}
	if _, err := os.Stat(filepath.Join(failedDir, longName+".meta.json")); !os.IsNotExist(err) {
		t.Fatalf("expected source sidecar moved out of .failed")
	}
}
