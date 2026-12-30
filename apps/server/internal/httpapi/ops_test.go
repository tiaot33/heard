package httpapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/config"
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/service"
	"github.com/tiaot33/heard/apps/server/internal/web"
)

type stubEmbedder struct {
	vec []float32
}

func (e stubEmbedder) Embed(_ context.Context, texts []string) (provider.EmbeddingResult, error) {
	vecs := make([][]float32, len(texts))
	for i := range texts {
		vecs[i] = e.vec
	}
	return provider.EmbeddingResult{
		Model:   "stub-embed-v1",
		Dim:     len(e.vec),
		Vectors: vecs,
	}, nil
}

func encodeFloat32Vec(vec []float32) []byte {
	buf := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return buf
}

func setupOpsAPITest(t *testing.T, withWebHandler bool) (*httptest.Server, *db.Store, string, string) {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()
	archiveDir := filepath.Join(dataDir, "archive")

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
	appSvc, err := service.New(store, stubEmbedder{vec: []float32{1, 0, 0, 0}})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	const token = "ops-api-secret-token"
	var handler *Handler
	if withWebHandler {
		webH, err := web.New(web.Config{
			Service:    appSvc,
			ArchiveDir: archiveDir,
			AuthToken:  token,
			Logger:     logger,
		})
		if err != nil {
			t.Fatalf("web.New: %v", err)
		}
		handler = NewHandler(ingestSvc, token, 10<<20, logger, WithService(appSvc), WithWebHandler(webH))
	} else {
		handler = NewHandler(ingestSvc, token, 10<<20, logger, WithService(appSvc), WithWebUI(archiveDir))
	}
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts, store, archiveDir, token
}

func TestSearchAPIMemoryHybridAuthAndValidation(t *testing.T) {
	ts, store, _, token := setupOpsAPITest(t, true)
	ctx := t.Context()

	const tsTime = "2026-12-12T10:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, summary, tags_json, created_at, updated_at)
		VALUES ('sess-s1', '混合检索评审', 'desktop_macos', 'feishu', ?, ?, 60000, 'done', '讨论混合检索', '[]', ?, ?)
	`, tsTime, tsTime, tsTime, tsTime); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES ('sess-s1', 'spk_1', '李四', 30000, 1, 1.0, ?)
	`, tsTime); err != nil {
		t.Fatalf("seed speaker: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES ('sess-s1', 0, 'spk_1', 'right', 12000, 18000, '飞书妙记混合检索需要支持时间戳跳转。', 0.98, ?)
	`, tsTime); err != nil {
		t.Fatalf("seed segment: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
		VALUES ('chk-1', 'sess-s1', 0, 12000, 18000, '["spk_1"]', '飞书妙记混合检索需要支持时间戳跳转。', 'stub-embed-v1', 4, ?, ?)
	`, encodeFloat32Vec([]float32{1, 0, 0, 0}), tsTime); err != nil {
		t.Fatalf("seed chunk: %v", err)
	}

	unauthResp, err := http.Get(ts.URL + "/api/v1/search?q=%E6%B7%B7%E5%90%88%E6%A3%80%E7%B4%A2")
	if err != nil {
		t.Fatalf("unauth GET /api/v1/search: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth search status = %d, want 401", unauthResp.StatusCode)
	}

	client := &http.Client{Transport: bearerRoundTripper{token: token}}

	for _, badPath := range []string{
		"/api/v1/search",
		"/api/v1/search?q=%20%20",
		"/api/v1/search?q=test&limit=0",
		"/api/v1/search?q=test&limit=abc",
		"/api/v1/search?q=%ZZ",
	} {
		resp, err := client.Get(ts.URL + badPath)
		if err != nil {
			t.Fatalf("GET %s: %v", badPath, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("GET %s status = %d, want 400", badPath, resp.StatusCode)
		}
	}

	resp, err := client.Get(ts.URL + "/api/v1/search?q=%E6%B7%B7%E5%90%88%E6%A3%80%E7%B4%A2&speaker=%E6%9D%8E%E5%9B%9B&limit=10")
	if err != nil {
		t.Fatalf("GET /api/v1/search: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/search status = %d, want 200; body=%s", resp.StatusCode, raw)
	}
	var out service.SearchMemoriesOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal search output: %v", err)
	}
	if out.Total != 1 || len(out.Results) != 1 {
		t.Fatalf("expected 1 hybrid hit, got %+v", out)
	}
	hit := out.Results[0]
	if hit.SessionID != "sess-s1" || hit.MatchType != "hybrid" || hit.Speaker != "李四" || hit.StartMs != 12000 {
		t.Fatalf("unexpected search hit: %+v", hit)
	}
}

func TestSessionPatchSpeakerRenameAndConfinedDeleteAPI(t *testing.T) {
	ts, store, archiveDir, token := setupOpsAPITest(t, true)
	ctx := t.Context()

	subDir := filepath.Join(archiveDir, "2026", "12")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	exclPath := filepath.Join(subDir, "excl.wav")
	sharedPath := filepath.Join(subDir, "shared.wav")
	outsidePath := filepath.Join(t.TempDir(), "outside.wav")
	for _, f := range []string{exclPath, sharedPath, outsidePath} {
		if err := os.WriteFile(f, []byte("AUDIO-DATA"), 0o600); err != nil {
			t.Fatalf("write %s: %v", f, err)
		}
	}

	const tsTime = "2026-12-12T10:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, summary, tags_json, created_at, updated_at)
		VALUES
			('sess-a', '原标题', 'desktop_macos', 'feishu', ?, ?, 60000, 'done', '原摘要', '["旧"]', ?, ?),
			('sess-b', '保留会话', 'manual_import', '', ?, ?, 60000, 'done', '保留', '[]', ?, ?)
	`, tsTime, tsTime, tsTime, tsTime, tsTime, tsTime, tsTime, tsTime); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}

	addAsset := func(id, sessID, sp string) {
		sum := sha256.Sum256([]byte(id))
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES (?, ?, 'primary', 'manual_import', 'mono_mixed', 'wav', ?, ?, 60000, ?, 10, ?, '{}', ?)
		`, id, sessID, tsTime, tsTime, hex.EncodeToString(sum[:]), sp, tsTime); err != nil {
			t.Fatalf("seed asset %s: %v", id, err)
		}
	}
	addAsset("asset-excl", "sess-a", "archive/2026/12/excl.wav")
	addAsset("asset-shared-a", "sess-a", "archive/2026/12/shared.wav")
	addAsset("asset-shared-b", "sess-b", "archive/2026/12/shared.wav")
	addAsset("asset-trav", "sess-a", "archive/2026/../../heard.db")
	addAsset("asset-outside", "sess-a", outsidePath)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES ('sess-a', 'spk_1', '', 30000, 1, 1.0, ?)
	`, tsTime); err != nil {
		t.Fatalf("seed speaker: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES ('sess-a', 0, 'spk_1', 'right', 0, 4000, '原始逐字稿不可修改。', 0.99, ?)
	`, tsTime); err != nil {
		t.Fatalf("seed segment: %v", err)
	}

	client := &http.Client{Transport: bearerRoundTripper{token: token}}

	// Audio cookie alone must be rejected on all new write endpoints.
	mintResp, err := client.Post(ts.URL+"/api/v1/web/audio-session", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("mint audio session: %v", err)
	}
	_ = mintResp.Body.Close()
	var audioCookie *http.Cookie
	for _, c := range mintResp.Cookies() {
		if c.Name == web.AudioSessionCookieName {
			audioCookie = c
		}
	}
	if audioCookie == nil {
		t.Fatalf("missing audio cookie")
	}
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/search?q=test", ""},
		{http.MethodPatch, "/api/v1/sessions/sess-a", `{"title":"x"}`},
		{http.MethodPut, "/api/v1/sessions/sess-a/speakers/spk_1", `{"display_name":"x"}`},
		{http.MethodDelete, "/api/v1/sessions/sess-a", `{}`},
		{http.MethodGet, "/api/v1/jobs", ""},
		{http.MethodPost, "/api/v1/jobs/j1/retry", `{}`},
	} {
		req, _ := http.NewRequestWithContext(ctx, tc.method, ts.URL+tc.path, strings.NewReader(tc.body))
		req.AddCookie(audioCookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("cookie %s %s: %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("cookie-only %s %s status = %d, want 401", tc.method, tc.path, resp.StatusCode)
		}
	}

	doReq := func(method, path, body string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, method, ts.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, raw
	}

	for _, badBody := range []string{
		`{"transcript":"hack"}`,
		`{"transcript_segments":[{"text":"hack"}]}`,
		`{"text":"hack"}`,
		`{"unknown_field":1}`,
		`{"summary":"a","summary_md":"b"}`,
		`{"todos":[{"task":"已移除"}]}`,
		`{"action_items":[{"task":"已移除"}]}`,
		`{}`,
	} {
		code, raw := doReq(http.MethodPatch, "/api/v1/sessions/sess-a", badBody)
		if code != http.StatusBadRequest {
			t.Fatalf("PATCH %s status = %d, want 400; body=%s", badBody, code, raw)
		}
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
		VALUES ('job-active-patch', 'sess-a', 'asset-excl', 'transcribe', 'processing', 'summarize', 1, 3, ?, ?)
	`, tsTime, tsTime); err != nil {
		t.Fatalf("seed active job for patch conflict test: %v", err)
	}
	code, raw := doReq(http.MethodPatch, "/api/v1/sessions/sess-a", `{"summary_md":"处理中改纪要"}`)
	if code != http.StatusConflict {
		t.Fatalf("PATCH summary during active job status = %d, want 409; body=%s", code, raw)
	}
	code, raw = doReq(http.MethodPatch, "/api/v1/sessions/sess-a", `{"key_conclusions":["处理中改结论"]}`)
	if code != http.StatusConflict {
		t.Fatalf("PATCH key_conclusions during active job status = %d, want 409; body=%s", code, raw)
	}
	code, raw = doReq(http.MethodPatch, "/api/v1/sessions/sess-a", `{"title":"处理中改标题"}`)
	if code != http.StatusOK {
		t.Fatalf("PATCH title during active job status = %d, want 200; body=%s", code, raw)
	}
	if _, err := store.Writer().ExecContext(ctx, `UPDATE jobs SET status = 'done' WHERE id = 'job-active-patch'`); err != nil {
		t.Fatalf("mark job done: %v", err)
	}

	code, raw = doReq(http.MethodPatch, "/api/v1/sessions/sess-a", `{"title":"新标题","tags":["新标签","架构"],"summary_md":"新纪要内容","key_conclusions":["跟进发布"]}`)
	if code != http.StatusOK {
		t.Fatalf("PATCH valid status = %d, want 200; body=%s", code, raw)
	}
	var updated service.SessionOverview
	if err := json.Unmarshal(raw, &updated); err != nil {
		t.Fatalf("unmarshal updated session: %v", err)
	}
	if updated.Title != "新标题" || updated.Summary != "新纪要内容" || len(updated.Tags) != 2 || len(updated.KeyConclusions) != 1 {
		t.Fatalf("unexpected updated session: %+v", updated)
	}

	// Verify raw transcript untouched.
	var segText string
	if err := store.Reader().QueryRowContext(ctx, `SELECT text FROM transcript_segments WHERE session_id = 'sess-a' AND seq = 0`).Scan(&segText); err != nil {
		t.Fatalf("read segment text: %v", err)
	}
	if segText != "原始逐字稿不可修改。" {
		t.Fatalf("raw transcript text changed to %q", segText)
	}

	// Rename speaker.
	code, raw = doReq(http.MethodPut, "/api/v1/sessions/sess-a/speakers/spk_1", `{"display_name":"王五"}`)
	if code != http.StatusOK {
		t.Fatalf("PUT rename speaker status = %d, want 200; body=%s", code, raw)
	}
	var renameOut service.RenameSpeakerOutput
	if err := json.Unmarshal(raw, &renameOut); err != nil {
		t.Fatalf("unmarshal renameOut: %v", err)
	}
	if renameOut.DisplayName != "王五" || renameOut.SpeakerLabel != "spk_1" {
		t.Fatalf("unexpected renameOut: %+v", renameOut)
	}

	code, _ = doReq(http.MethodPut, "/api/v1/sessions/sess-a/speakers/%5B%E6%88%91%5D", `{"display_name":"不能改"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("PUT self speaker status = %d, want 400", code)
	}

	// Delete missing session -> 404.
	code, _ = doReq(http.MethodDelete, "/api/v1/sessions/does-not-exist", `{}`)
	if code != http.StatusNotFound {
		t.Fatalf("DELETE missing session status = %d, want 404", code)
	}

	// Delete sess-a -> deletes exclusive file, preserves shared & outside & traversal files.
	code, raw = doReq(http.MethodDelete, "/api/v1/sessions/sess-a", `{}`)
	if code != http.StatusOK {
		t.Fatalf("DELETE sess-a status = %d, want 200; body=%s", code, raw)
	}
	var delOut service.DeleteSessionOutput
	if err := json.Unmarshal(raw, &delOut); err != nil {
		t.Fatalf("unmarshal delOut: %v", err)
	}
	if !delOut.Deleted || delOut.FilesDeleted != 1 || delOut.FilesSkipped != 2 {
		t.Fatalf("unexpected delOut: %+v", delOut)
	}
	if _, err := os.Stat(exclPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected exclusive file deleted, err=%v", err)
	}
	for _, kept := range []string{sharedPath, outsidePath, store.Path()} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s to remain intact, err=%v", kept, err)
		}
	}

	// Subsequent DELETE returns 404.
	code, _ = doReq(http.MethodDelete, "/api/v1/sessions/sess-a", `{}`)
	if code != http.StatusNotFound {
		t.Fatalf("second DELETE sess-a status = %d, want 404", code)
	}
}

func TestJobsListAndRetryAPI(t *testing.T) {
	ts, store, _, token := setupOpsAPITest(t, false)
	ctx := t.Context()

	const tsTime = "2026-12-12T10:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('sess-j', 'Job Test', 'manual_import', ?, ?, 60000, 'failed', ?, ?)
	`, tsTime, tsTime, tsTime, tsTime); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	for i, st := range []struct {
		id     string
		status string
		errMsg string
	}{
		{"job-failed", "failed", "asr timeout"},
		{"job-done", "done", ""},
		{"job-proc", "processing", ""},
	} {
		assetID := fmt.Sprintf("asset-%d", i)
		sum := sha256.Sum256([]byte(assetID))
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES (?, 'sess-j', 'primary', 'manual_import', 'mono_mixed', 'wav', ?, ?, 60000, ?, 10, 'archive/2026/12/a.wav', '{}', ?)
		`, assetID, tsTime, tsTime, hex.EncodeToString(sum[:]), tsTime); err != nil {
			t.Fatalf("seed asset: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, last_error, created_at, updated_at)
			VALUES (?, 'sess-j', ?, 'transcribe', ?, ?, 3, 3, ?, ?, ?)
		`, st.id, assetID, st.status, st.status, st.errMsg, tsTime, tsTime); err != nil {
			t.Fatalf("seed job %s: %v", st.id, err)
		}
	}

	client := &http.Client{Transport: bearerRoundTripper{token: token}}

	resp, err := client.Get(ts.URL + "/api/v1/jobs?status=failed&limit=10")
	if err != nil {
		t.Fatalf("GET /api/v1/jobs?status=failed: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/jobs status = %d, want 200; body=%s", resp.StatusCode, raw)
	}
	var listOut struct {
		Jobs []service.JobItem `json:"jobs"`
	}
	if err := json.Unmarshal(raw, &listOut); err != nil {
		t.Fatalf("unmarshal jobs list: %v", err)
	}
	if len(listOut.Jobs) != 1 || listOut.Jobs[0].JobID != "job-failed" || listOut.Jobs[0].LastError != "asr timeout" {
		t.Fatalf("unexpected failed jobs list: %+v", listOut.Jobs)
	}

	// Retry failed -> 200.
	retryResp, err := client.Post(ts.URL+"/api/v1/jobs/job-failed/retry", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST retry failed job: %v", err)
	}
	retryRaw, _ := io.ReadAll(retryResp.Body)
	_ = retryResp.Body.Close()
	if retryResp.StatusCode != http.StatusOK {
		t.Fatalf("POST retry failed job status = %d, want 200; body=%s", retryResp.StatusCode, retryRaw)
	}
	var retried service.JobItem
	if err := json.Unmarshal(retryRaw, &retried); err != nil {
		t.Fatalf("unmarshal retried job: %v", err)
	}
	if retried.Status != "queued" || retried.Attempts != 0 || retried.LastError != "" {
		t.Fatalf("unexpected retried job: %+v", retried)
	}

	// Retry done / processing / already-queued -> 409.
	for _, jobID := range []string{"job-done", "job-proc", "job-failed"} {
		r, err := client.Post(ts.URL+"/api/v1/jobs/"+jobID+"/retry", "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatalf("POST retry %s: %v", jobID, err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusConflict {
			t.Fatalf("POST retry %s status = %d, want 409", jobID, r.StatusCode)
		}
	}

	// Retry missing -> 404.
	missResp, err := client.Post(ts.URL+"/api/v1/jobs/no-such-job/retry", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST retry missing: %v", err)
	}
	_ = missResp.Body.Close()
	if missResp.StatusCode != http.StatusNotFound {
		t.Fatalf("POST retry missing status = %d, want 404", missResp.StatusCode)
	}
}

func TestOpsStatusAndBulkRetryFailedJobsAPI(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ingSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	appSvc, err := service.New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	const tsTime = "2026-12-20T12:00:00Z"
	for _, stmt := range []string{
		`INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		 VALUES ('s-b1', 'Fail 1', 'desktop_macos', '` + tsTime + `', '` + tsTime + `', 5000, 'failed', '` + tsTime + `', '` + tsTime + `'),
		        ('s-b2', 'Fail 2', 'desktop_macos', '` + tsTime + `', '` + tsTime + `', 5000, 'failed', '` + tsTime + `', '` + tsTime + `')`,
		`INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		 VALUES ('a-b1', 's-b1', 'primary', 'desktop_macos', 'mono_mixed', '` + tsTime + `', '` + tsTime + `', 5000, 'sha-b1', 100, 'archive/2026/12/b1.ogg', '{}', '` + tsTime + `'),
		        ('a-b2', 's-b2', 'primary', 'desktop_macos', 'mono_mixed', '` + tsTime + `', '` + tsTime + `', 5000, 'sha-b2', 100, 'archive/2026/12/b2.ogg', '{}', '` + tsTime + `')`,
		`INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, last_error, created_at, updated_at)
		 VALUES ('j-b1', 's-b1', 'a-b1', 'transcribe', 'failed', 'failed', 3, 3, 'err 1', '` + tsTime + `', '` + tsTime + `'),
		        ('j-b2', 's-b2', 'a-b2', 'transcribe', 'failed', 'failed', 3, 3, 'err 2', '` + tsTime + `', '` + tsTime + `')`,
	} {
		if _, err := store.Writer().ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed failed jobs: %v", err)
		}
	}

	wokeCount := 0
	probedCount := 0
	legacyNodeMode := false
	h := NewHandler(
		ingSvc,
		"ops-secret",
		10<<20,
		nil,
		WithService(appSvc),
		WithJobsWake(func() { wokeCount++ }),
		WithLocalInferProbe(func(context.Context) { probedCount++ }),
		WithCapabilities(func() Capabilities {
			node := &LocalInferNodeStatus{
				Configured:    true,
				Active:        true,
				Online:        true,
				URL:           "http://100.64.0.10:8090",
				Device:        "metal",
				ModelsLoaded:  true,
				ActiveJobs:    1,
				QueuedJobs:    0,
				MaxQueueSize:  1,
				QueueDepth:    0,
				LastCheckedAt: tsTime,
			}
			if !legacyNodeMode {
				node.ASRBackend = "crispasr/vibevoice/vibevoice-asr-q4_k.gguf"
				node.DiarizerBackend = "crispasr/native"
				node.AlignerBackend = "crispasr/qwen3-forced-aligner-0.6b-q4_k.gguf"
				node.Runtime = &LocalInferRuntimeStatus{
					Backend:          "vibevoice",
					Threads:          0,
					Preload:          false,
					IdleUnloadSec:    180,
					MaxUploadBytes:   512 << 20,
					UploadTimeoutSec: 120,
					AutoDownload:     true,
				}
			}
			return Capabilities{
				Version:           "test",
				ASRConfigured:     true,
				ASRBackend:        "local_infer",
				LocalInferActive:  true,
				LocalInferOnline:  true,
				VoiceprintEnabled: true,
				LocalInfer:        node,
			}
		}),
	)

	// GET /api/v1/ops/status requires auth.
	unauthReq := httptest.NewRequest(http.MethodGet, "/api/v1/ops/status", nil)
	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth ops/status = %d, want 401", unauthRec.Code)
	}

	// Authenticated GET /api/v1/ops/status returns live node snapshot including runtime & pipeline.
	opsReq := httptest.NewRequest(http.MethodGet, "/api/v1/ops/status", nil)
	opsReq.Header.Set("Authorization", "Bearer ops-secret")
	opsRec := httptest.NewRecorder()
	h.ServeHTTP(opsRec, opsReq)
	if opsRec.Code != http.StatusOK {
		t.Fatalf("ops/status = %d, want 200; body=%s", opsRec.Code, opsRec.Body.String())
	}
	var opsSt OpsStatus
	if err := json.Unmarshal(opsRec.Body.Bytes(), &opsSt); err != nil {
		t.Fatalf("decode ops/status: %v", err)
	}
	if opsSt.LocalInfer == nil || !opsSt.LocalInfer.Online || opsSt.LocalInfer.Device != "metal" || opsSt.LocalInfer.ActiveJobs != 1 {
		t.Fatalf("unexpected ops/status payload: %+v", opsSt)
	}
	if opsSt.LocalInfer.AlignerBackend != "crispasr/qwen3-forced-aligner-0.6b-q4_k.gguf" || opsSt.LocalInfer.Runtime == nil || opsSt.LocalInfer.Runtime.Backend != "vibevoice" || opsSt.LocalInfer.Runtime.IdleUnloadSec != 180 {
		t.Fatalf("expected aligner_backend & runtime passthrough in ops/status, got %+v", opsSt.LocalInfer)
	}
	var rawFullEnvelope struct {
		LocalInfer map[string]any `json:"local_infer"`
	}
	if err := json.Unmarshal(opsRec.Body.Bytes(), &rawFullEnvelope); err != nil {
		t.Fatalf("decode raw full ops/status envelope: %v", err)
	}
	for _, removedKey := range []string{"vad_backend", "voiceprint_model_id", "voiceprint_dim", "pipeline"} {
		if _, exists := rawFullEnvelope.LocalInfer[removedKey]; exists {
			t.Fatalf("expected removed ONNX/VAD/voiceprint key %q to be absent from ops/status, got %v", removedKey, rawFullEnvelope.LocalInfer)
		}
	}
	if probedCount != 0 {
		t.Fatalf("plain ops/status should not trigger on-demand probe, probedCount=%d", probedCount)
	}

	// Explicit probe=1 triggers on-demand health check hook; legacy local-infer omits absent fields cleanly.
	legacyNodeMode = true
	probeReq := httptest.NewRequest(http.MethodGet, "/api/v1/ops/status?probe=1", nil)
	probeReq.Header.Set("Authorization", "Bearer ops-secret")
	probeRec := httptest.NewRecorder()
	h.ServeHTTP(probeRec, probeReq)
	if probeRec.Code != http.StatusOK || probedCount != 1 {
		t.Fatalf("ops/status?probe=1 status=%d probedCount=%d", probeRec.Code, probedCount)
	}
	var rawEnvelope struct {
		LocalInfer map[string]any `json:"local_infer"`
	}
	if err := json.Unmarshal(probeRec.Body.Bytes(), &rawEnvelope); err != nil {
		t.Fatalf("decode raw ops/status envelope: %v", err)
	}
	for _, omittedKey := range []string{"runtime", "asr_backend", "diarizer_backend", "aligner_backend"} {
		if _, exists := rawEnvelope.LocalInfer[omittedKey]; exists {
			t.Fatalf("legacy local-infer ops/status must omit local_infer.%s, body=%s", omittedKey, probeRec.Body.String())
		}
	}

	// POST /api/v1/jobs/retry-failed requeues both failed jobs and wakes worker.
	bulkReq := httptest.NewRequest(http.MethodPost, "/api/v1/jobs/retry-failed", strings.NewReader(`{}`))
	bulkReq.Header.Set("Authorization", "Bearer ops-secret")
	bulkRec := httptest.NewRecorder()
	h.ServeHTTP(bulkRec, bulkReq)
	if bulkRec.Code != http.StatusOK {
		t.Fatalf("retry-failed status = %d, want 200; body=%s", bulkRec.Code, bulkRec.Body.String())
	}
	var bulkOut service.RetryAllFailedJobsOutput
	if err := json.Unmarshal(bulkRec.Body.Bytes(), &bulkOut); err != nil {
		t.Fatalf("decode retry-failed: %v", err)
	}
	if bulkOut.RetriedCount != 2 || len(bulkOut.JobIDs) != 2 || wokeCount != 1 {
		t.Fatalf("unexpected retry-failed output: %+v (wokeCount=%d)", bulkOut, wokeCount)
	}
}

func TestOpsStoragePruneBackupAndJobEchoEndpoints(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	archiveDir := filepath.Join(dataDir, "archive")
	backupDir := filepath.Join(dataDir, "backups")

	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ingestSvc, err := ingest.NewService(store, archiveDir, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	appSvc, err := service.New(store, nil, service.WithStorageOps(service.StorageOpsConfig{
		ArchiveDir:      archiveDir,
		BackupDir:       backupDir,
		BackupKeepCount: 2,
	}))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	const token = "ops-storage-secret"
	handler := NewHandler(ingestSvc, token, 10<<20, slog.New(slog.DiscardHandler),
		WithService(appSvc),
		WithWebUI(archiveDir),
	)
	ts := httptest.NewServer(handler)
	defer ts.Close()

	// Seed a noise session with a real file and a normal session with echo metrics + job.
	noiseAbs := filepath.Join(archiveDir, "2026", "12", "noise.ogg")
	if err := os.MkdirAll(filepath.Dir(noiseAbs), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	if err := os.WriteFile(noiseAbs, []byte("OggS-fake-noise-audio-payload"), 0o644); err != nil {
		t.Fatalf("write noise file: %v", err)
	}
	now := "2026-12-20T09:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, echo_detected, echo_segments_removed, echo_bleed_ratio, created_at, updated_at)
		VALUES
			('s-echo', '外放会议', 'meeting', 'desktop_macos', ?, ?, 60000, 'a-echo', 'done', 1, 4, 0.5, ?, ?),
			('s-noise', '电视背景音', 'media_or_noise', 'offline_bean', ?, ?, 60000, 'a-noise', 'done', 0, 0, 0, ?, ?)
	`, now, now, now, now, now, now, now, now); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES
			('a-echo', 's-echo', 'primary', 'desktop_macos', 'dual_me_remote', 'ogg_opus', ?, ?, 60000, 'sha-e', 100, '', '{}', ?),
			('a-noise', 's-noise', 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 60000, 'sha-n', 29, 'archive/2026/12/noise.ogg', '{}', ?)
	`, now, now, now, now, now, now); err != nil {
		t.Fatalf("seed assets: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
		VALUES ('job-echo', 's-echo', 'a-echo', 'transcribe', 'done', 'done', 1, 3, ?, ?)
	`, now, now); err != nil {
		t.Fatalf("seed job: %v", err)
	}

	doJSON := func(method, path, body string) (*http.Response, []byte) {
		t.Helper()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req, _ := http.NewRequestWithContext(ctx, method, ts.URL+path, r)
		req.Header.Set("Authorization", "Bearer "+token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, raw
	}

	// 1. GET /api/v1/jobs/job-echo exposes echo metrics.
	jobResp, jobBody := doJSON(http.MethodGet, "/api/v1/jobs/job-echo", "")
	if jobResp.StatusCode != http.StatusOK {
		t.Fatalf("GET job status=%d body=%s", jobResp.StatusCode, jobBody)
	}
	var jobPayload db.Job
	if err := json.Unmarshal(jobBody, &jobPayload); err != nil {
		t.Fatalf("decode job: %v", err)
	}
	if !jobPayload.EchoDetected || jobPayload.EchoSegmentsRemoved != 4 || jobPayload.EchoBleedRatio != 0.5 {
		t.Fatalf("job echo fields mismatch: %+v", jobPayload)
	}

	// 2. GET /api/v1/ops/storage reports media_or_noise bytes.
	stResp, stBody := doJSON(http.MethodGet, "/api/v1/ops/storage", "")
	if stResp.StatusCode != http.StatusOK {
		t.Fatalf("GET storage status=%d body=%s", stResp.StatusCode, stBody)
	}
	var bd service.StorageBreakdown
	if err := json.Unmarshal(stBody, &bd); err != nil {
		t.Fatalf("decode storage breakdown: %v", err)
	}
	if bd.Categories[db.StorageCategoryMediaOrNoise].Files != 1 || bd.Categories[db.StorageCategoryMediaOrNoise].Bytes != 29 {
		t.Fatalf("unexpected noise storage breakdown: %+v", bd)
	}

	// 3. POST /api/v1/ops/storage/prune rejects normal, succeeds for media_or_noise.
	badPrune, _ := doJSON(http.MethodPost, "/api/v1/ops/storage/prune", `{"categories":["normal"]}`)
	if badPrune.StatusCode != http.StatusBadRequest {
		t.Fatalf("prune normal status=%d, want 400", badPrune.StatusCode)
	}
	pruneResp, pruneBody := doJSON(http.MethodPost, "/api/v1/ops/storage/prune", `{"categories":["media_or_noise"]}`)
	if pruneResp.StatusCode != http.StatusOK {
		t.Fatalf("POST prune status=%d body=%s", pruneResp.StatusCode, pruneBody)
	}
	var pr service.PruneStorageOutput
	if err := json.Unmarshal(pruneBody, &pr); err != nil {
		t.Fatalf("decode prune response: %v", err)
	}
	if pr.SessionsPruned != 1 || pr.FilesDeleted != 1 || pr.BytesFreed != 29 {
		t.Fatalf("unexpected prune result: %+v", pr)
	}

	// 4. Streaming pruned audio returns 410 Gone.
	audioResp, _ := doJSON(http.MethodGet, "/api/v1/sessions/s-noise/audio", "")
	if audioResp.StatusCode != http.StatusGone {
		t.Fatalf("GET pruned audio status=%d, want 410", audioResp.StatusCode)
	}

	// 5. POST /api/v1/ops/backup + GET /api/v1/ops/backups with rotation.
	for range 3 {
		bResp, bBody := doJSON(http.MethodPost, "/api/v1/ops/backup", `{}`)
		if bResp.StatusCode != http.StatusOK {
			t.Fatalf("POST backup status=%d body=%s", bResp.StatusCode, bBody)
		}
	}
	listResp, listBody := doJSON(http.MethodGet, "/api/v1/ops/backups", "")
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("GET backups status=%d body=%s", listResp.StatusCode, listBody)
	}
	var listPayload struct {
		Backups []service.BackupInfo `json:"backups"`
	}
	if err := json.Unmarshal(listBody, &listPayload); err != nil {
		t.Fatalf("decode backups list: %v", err)
	}
	if len(listPayload.Backups) != 2 {
		t.Fatalf("len(backups) = %d, want 2 after keep_count=2 rotation", len(listPayload.Backups))
	}
}

func TestSkipSessionCancelJobAndResliceRawRecordingAPI(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	archiveDir := filepath.Join(dataDir, "archive")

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
	appSvc, err := service.New(store, nil, service.WithStorageOps(service.StorageOpsConfig{ArchiveDir: archiveDir}))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	var (
		cancelledCalls []db.CancelledJobLease
		wakeCalls      int
	)
	const token = "ops-105-token"
	handler := NewHandler(
		ingestSvc,
		token,
		10<<20,
		logger,
		WithService(appSvc),
		WithWebUI(archiveDir),
		WithJobsCancel(func(leases ...db.CancelledJobLease) { cancelledCalls = append(cancelledCalls, leases...) }),
		WithJobsWake(func() { wakeCalls++ }),
	)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	subDir := filepath.Join(archiveDir, "2026", "12")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	rawPresentFile := filepath.Join(subDir, "bean-day1.ogg")
	if err := os.WriteFile(rawPresentFile, []byte("OggS-DAY1-AUDIO-PAYLOAD"), 0o600); err != nil {
		t.Fatalf("write day1 archive: %v", err)
	}

	const (
		t1 = "2026-12-18T10:00:00Z"
		t2 = "2026-12-19T10:00:00Z"
	)
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO raw_recordings (
			id, sha256, storage_path, byte_size, original_filename, source_type, channel_layout, codec,
			started_at, ended_at, duration_ms, meta_json, status, episode_count, audio_pruned, created_at, updated_at
		) VALUES
			('raw-present', 'sha-rp', 'archive/2026/12/bean-day1.ogg', 23, 'bean-day1.ogg', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 1800000, '{}', 'done', 1, 0, ?, ?),
			('raw-missing', 'sha-rm', 'archive/2026/12/bean-missing.ogg', 23, 'bean-missing.ogg', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 1800000, '{}', 'done', 1, 0, ?, ?)
	`, t1, t1, t1, t1, t2, t2, t2, t2); err != nil {
		t.Fatalf("seed raw_recordings: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO speakers (id, display_name, is_self, created_at, updated_at)
		VALUES ('spk-bob', 'Bob', 0, ?, ?)
	`, t1, t1); err != nil {
		t.Fatalf("seed speaker: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_recording_id, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES
			('s-day1-ep1', 'Day1 Ep1', 'raw-present', 'offline_bean', ?, ?, 600000, 'processing', ?, ?),
			('s-day2-ep1', 'Day2 Ep1', 'raw-missing', 'offline_bean', ?, ?, 600000, 'done', ?, ?),
			('s-cancel-job', 'Cancel By Job', '', 'manual_import', ?, ?, 600000, 'queued', ?, ?)
	`, t1, t1, t1, t1, t2, t2, t2, t2, t2, t2, t2, t2); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, raw_recording_id, created_at)
		VALUES
			('a-d1', 's-day1-ep1', 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 600000, 'sha-ad1', 23, 'archive/2026/12/bean-day1.ogg', '{}', 'raw-present', ?),
			('a-d2', 's-day2-ep1', 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 600000, 'sha-ad2', 23, 'archive/2026/12/bean-missing.ogg', '{}', 'raw-missing', ?),
			('a-cj', 's-cancel-job', 'primary', 'manual_import', 'mono_mixed', 'wav', ?, ?, 600000, 'sha-acj', 23, 'archive/2026/12/cj.wav', '{}', '', ?)
	`, t1, t1, t1, t2, t2, t2, t2, t2, t2); err != nil {
		t.Fatalf("seed assets: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO speaker_embeddings (id, speaker_id, session_id, speaker_label, source_type, model_id, dim, vector_blob, speech_ms, quality_score, verified, sample_start_ms, sample_end_ms, created_at)
		VALUES
			('emb-bob-d1', 'spk-bob', 's-day1-ep1', 'spk_0', 'offline_bean', 'wespeaker-v1', 2, X'0000803F00000000', 5000, 0.92, 1, 1000, 6000, ?),
			('emb-bob-d2', 'spk-bob', 's-day2-ep1', 'spk_0', 'offline_bean', 'wespeaker-v1', 2, X'0000803F00000000', 5000, 0.90, 1, 1000, 6000, ?)
	`, t1, t2); err != nil {
		t.Fatalf("seed speaker embedding: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, lease_until, lease_token, created_at, updated_at)
		VALUES
			('job-d1-active', 's-day1-ep1', 'a-d1', 'transcribe', 'processing', 'transcribing', 1, 3, '2026-12-19T12:00:00Z', 'tok-d1', ?, ?),
			('job-cj', 's-cancel-job', 'a-cj', 'transcribe', 'queued', 'queued', 0, 3, NULL, '', ?, ?)
	`, t1, t1, t2, t2); err != nil {
		t.Fatalf("seed jobs: %v", err)
	}

	// Unauthenticated requests must be rejected with 401.
	for _, path := range []string{
		"/api/v1/jobs/job-cj/cancel",
		"/api/v1/sessions/s-cancel-job/skip",
		"/api/v1/raw-recordings/raw-present/reslice",
	} {
		resp, err := http.Post(ts.URL+path, "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatalf("unauth POST %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauth POST %s status = %d, want 401", path, resp.StatusCode)
		}
	}

	client := &http.Client{Transport: bearerRoundTripper{token: token}}
	doJSON := func(method, path, body string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, method, ts.URL+path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, raw
	}

	// 1. GET /api/v1/raw-recordings reports archive_exists accurately.
	code, rawBody := doJSON(http.MethodGet, "/api/v1/raw-recordings", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/raw-recordings = %d, body=%s", code, rawBody)
	}
	var rawList struct {
		RawRecordings []service.RawRecordingItem `json:"raw_recordings"`
	}
	if err := json.Unmarshal(rawBody, &rawList); err != nil {
		t.Fatalf("unmarshal raw_recordings: %v", err)
	}
	byID := make(map[string]service.RawRecordingItem)
	for _, r := range rawList.RawRecordings {
		byID[r.RawRecordingID] = r
	}
	if !byID["raw-present"].ArchiveExists || byID["raw-missing"].ArchiveExists {
		t.Fatalf("unexpected archive_exists flags: present=%v missing=%v", byID["raw-present"].ArchiveExists, byID["raw-missing"].ArchiveExists)
	}

	// 2. POST /api/v1/jobs/{id}/cancel rejects bad body, cancels active job, triggers cancel+wake, and allows retry.
	if code, _ := doJSON(http.MethodPost, "/api/v1/jobs/job-cj/cancel", `{"unknown":1}`); code != http.StatusBadRequest {
		t.Fatalf("cancel bad body status = %d, want 400", code)
	}
	code, body := doJSON(http.MethodPost, "/api/v1/jobs/job-cj/cancel", `{"reason":"manual skip"}`)
	if code != http.StatusOK {
		t.Fatalf("POST cancel job-cj = %d, body=%s", code, body)
	}
	var cancelledJob service.JobItem
	if err := json.Unmarshal(body, &cancelledJob); err != nil {
		t.Fatalf("unmarshal cancelled job: %v", err)
	}
	if cancelledJob.Status != "failed" || cancelledJob.Stage != "skipped" || cancelledJob.LastError != "manual skip" {
		t.Fatalf("unexpected cancelled job response: %+v", cancelledJob)
	}
	if strings.Contains(string(body), "lease_token") || strings.Contains(string(body), "CancelledLease") {
		t.Fatalf("cancel response leaked internal lease fields: %s", body)
	}
	// Cancelling a queued job has no active lease so jobsCancelFn must NOT be called (only wake).
	if len(cancelledCalls) != 0 || wakeCalls == 0 {
		t.Fatalf("expected 0 cancel lease calls for queued job-cj + wake, got cancelled=%+v wake=%d", cancelledCalls, wakeCalls)
	}
	// Retrying the cancelled job succeeds and returns queued.
	code, body = doJSON(http.MethodPost, "/api/v1/jobs/job-cj/retry", `{}`)
	if code != http.StatusOK {
		t.Fatalf("POST retry cancelled job = %d, body=%s", code, body)
	}
	// Simulate job-cj being actively processed with a lease token, then skip via POST /api/v1/sessions/{id}/skip.
	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE jobs SET status = 'processing', lease_until = '2026-12-20T00:00:00Z', lease_token = 'tok-cj-live' WHERE id = 'job-cj'
	`); err != nil {
		t.Fatalf("mark job-cj processing: %v", err)
	}
	cancelledCalls = nil
	code, body = doJSON(http.MethodPost, "/api/v1/sessions/s-cancel-job/skip", `{}`)
	if code != http.StatusOK {
		t.Fatalf("POST skip session = %d, body=%s", code, body)
	}
	if strings.Contains(string(body), "tok-cj-live") {
		t.Fatalf("skip response leaked internal lease token: %s", body)
	}
	var skipOut service.SkipSessionOutput
	if err := json.Unmarshal(body, &skipOut); err != nil {
		t.Fatalf("unmarshal skip output: %v", err)
	}
	if skipOut.SessionStatus != "failed" || len(skipOut.CancelledJobIDs) != 1 || skipOut.CancelledJobIDs[0] != "job-cj" {
		t.Fatalf("unexpected skip output: %+v", skipOut)
	}
	if len(cancelledCalls) != 1 || cancelledCalls[0] != (db.CancelledJobLease{JobID: "job-cj", LeaseToken: "tok-cj-live"}) {
		t.Fatalf("expected lease-scoped cancel callback for job-cj/tok-cj-live, got %+v", cancelledCalls)
	}

	// 3. POST /api/v1/raw-recordings/{id}/reslice rejects missing archive with 410 Gone and preserves s-day2-ep1.
	code, body = doJSON(http.MethodPost, "/api/v1/raw-recordings/raw-missing/reslice", `{}`)
	if code != http.StatusGone {
		t.Fatalf("reslice missing archive status = %d, want 410; body=%s", code, body)
	}
	if _, err := store.GetSession(ctx, "s-day2-ep1"); err != nil {
		t.Fatalf("s-day2-ep1 must be preserved when archive is missing: %v", err)
	}

	// 4. POST /api/v1/raw-recordings/raw-present/reslice succeeds, deletes s-day1-ep1, cancels job-d1-active
	// with exact lease token, preserves archive file on disk, preserves s-day2-ep1, spk-bob, AND both
	// emb-bob-d1 (detached verified embedding from resliced session!) and emb-bob-d2.
	cancelledCalls = nil
	wakeBefore := wakeCalls
	code, body = doJSON(http.MethodPost, "/api/v1/raw-recordings/raw-present/reslice", `{}`)
	if code != http.StatusOK {
		t.Fatalf("reslice raw-present status = %d, want 200; body=%s", code, body)
	}
	if strings.Contains(string(body), "tok-d1") {
		t.Fatalf("reslice response leaked internal lease token: %s", body)
	}
	var resliceOut service.ResliceRawRecordingOutput
	if err := json.Unmarshal(body, &resliceOut); err != nil {
		t.Fatalf("unmarshal reslice output: %v", err)
	}
	if resliceOut.Status != "queued" || resliceOut.DeletedCount != 1 || resliceOut.SliceJob.JobType != "slice" || resliceOut.SliceJob.Status != "queued" {
		t.Fatalf("unexpected reslice output: %+v", resliceOut)
	}
	if len(cancelledCalls) != 1 || cancelledCalls[0] != (db.CancelledJobLease{JobID: "job-d1-active", LeaseToken: "tok-d1"}) || wakeCalls <= wakeBefore {
		t.Fatalf("expected lease-scoped cancel+wake on reslice, got cancelled=%+v wake=%d->%d", cancelledCalls, wakeBefore, wakeCalls)
	}
	if _, err := os.Stat(rawPresentFile); err != nil {
		t.Fatalf("reslice must NEVER delete archive file on disk: %v", err)
	}
	if _, err := store.GetSession(ctx, "s-day1-ep1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("s-day1-ep1 should be deleted after reslice, got err=%v", err)
	}
	if _, err := store.GetSession(ctx, "s-day2-ep1"); err != nil {
		t.Fatalf("s-day2-ep1 must remain intact: %v", err)
	}

	// 5. Detached verified embedding from resliced session remains listable via API and cleanly deletable without FK error.
	code, embListBody := doJSON(http.MethodGet, "/api/v1/speakers/spk-bob/embeddings", "")
	if code != http.StatusOK {
		t.Fatalf("GET spk-bob embeddings = %d, body=%s", code, embListBody)
	}
	var embList struct {
		Embeddings []service.SpeakerEmbeddingItem `json:"embeddings"`
	}
	if err := json.Unmarshal(embListBody, &embList); err != nil {
		t.Fatalf("unmarshal speaker embeddings: %v", err)
	}
	if len(embList.Embeddings) != 2 {
		t.Fatalf("expected 2 verified embeddings for spk-bob (detached emb-bob-d1 + intact emb-bob-d2), got %+v", embList.Embeddings)
	}
	foundDetached := false
	for _, e := range embList.Embeddings {
		if e.ID == "emb-bob-d1" && e.SessionID == "" && e.Verified {
			foundDetached = true
		}
	}
	if !foundDetached {
		t.Fatalf("expected detached verified emb-bob-d1 with empty session_id, got %+v", embList.Embeddings)
	}
	if code, delBody := doJSON(http.MethodDelete, "/api/v1/voiceprint/embeddings/emb-bob-d1", `{}`); code != http.StatusOK {
		t.Fatalf("DELETE detached embedding emb-bob-d1 = %d, want 200; body=%s", code, delBody)
	}
	var spkCnt, embCnt int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speakers WHERE id = 'spk-bob'`).Scan(&spkCnt)
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speaker_embeddings WHERE id = 'emb-bob-d2' AND verified = 1`).Scan(&embCnt)
	if spkCnt != 1 || embCnt != 1 {
		t.Fatalf("speakers/voiceprint corrupted after reslice + detached delete: spk=%d emb=%d", spkCnt, embCnt)
	}
}

func TestLocalInferPauseResumeUnloadEndpointsAndPersistence(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ingSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	appSvc, err := service.New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	const nodeSecret = "mlx-tailscale-secret-9876"
	var (
		modelsLoaded atomic.Bool
		unloadMode   atomic.Int32 // 0=ok, 1=409 busy, 2=302 redirect, 3=500 echoing secret
		seenAuth     atomic.Value
	)
	modelsLoaded.Store(true)

	mlxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/healthz":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{
				"service":"heard-local-infer",
				"status":"ok",
				"device":"metal",
				"asr_backend":"mlx/vibevoice/VibeVoice-ASR-8bit",
				"diarizer_backend":"mlx/native",
				"aligner_backend":"mlx/Qwen3-ForcedAligner-0.6B-bf16",
				"models_loaded":%t,
				"active_jobs":0,
				"queued_jobs":0,
				"max_queue_size":1,
				"runtime":{"backend":"mlx","threads":0,"preload":false,"idle_unload_sec":180,"max_upload_bytes":536870912,"upload_timeout_sec":120,"auto_download":true}
			}`, modelsLoaded.Load())
		case r.Method == http.MethodPost && r.URL.Path == "/v1/runtime/unload":
			seenAuth.Store(r.Header.Get("Authorization"))
			switch unloadMode.Load() {
			case 0:
				was := modelsLoaded.Swap(false)
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"status":"ok","unloaded":%t}`, was)
			case 1:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"message":"cannot unload while an inference job is active","type":"conflict_error"}}`))
			case 2:
				w.Header().Set("Location", "http://127.0.0.1:9/evil")
				w.WriteHeader(http.StatusFound)
			default:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = fmt.Fprintf(w, `{"error":{"message":"upstream failure with key %s"}}`, nodeSecret)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer mlxSrv.Close()

	baseCfg := config.Config{
		DataDir:          dataDir,
		ASRProvider:      "local_infer",
		LocalInferURL:    mlxSrv.URL,
		LocalInferAPIKey: nodeSecret,
	}
	mon := provider.NewLocalInferMonitor(provider.LocalInferMonitorConfig{
		URL:          mlxSrv.URL,
		Configured:   true,
		ProbeTimeout: time.Second,
	})
	mon.ProbeOnce(ctx)

	settingsMgr, err := NewPipelineSettingsManager(PipelineSettingsManagerConfig{
		Store:             store,
		BaseConfig:        baseCfg,
		LocalInferMonitor: mon,
	})
	if err != nil {
		t.Fatalf("NewPipelineSettingsManager: %v", err)
	}
	if _, err := settingsMgr.LoadInitial(ctx); err != nil {
		t.Fatalf("settingsMgr.LoadInitial: %v", err)
	}

	var (
		abortCalls atomic.Int32
		wakeCalls  atomic.Int32
		fixedNow   = time.Date(2026, 12, 30, 8, 30, 0, 0, time.UTC)
	)
	liOps, err := NewLocalInferOpsManager(LocalInferOpsManagerConfig{
		Store: store,
		Now:   func() time.Time { return fixedNow },
		AbortInFlight: func(_ context.Context, _ time.Time) (int, error) {
			abortCalls.Add(1)
			return 2, nil
		},
		WakeWorker: func() {
			wakeCalls.Add(1)
		},
		ProbeImmediate: func(probeCtx context.Context) {
			mon.ProbeOnce(probeCtx)
		},
	})
	if err != nil {
		t.Fatalf("NewLocalInferOpsManager: %v", err)
	}
	if _, err := liOps.LoadInitial(ctx); err != nil {
		t.Fatalf("liOps.LoadInitial: %v", err)
	}

	h := NewHandler(
		ingSvc,
		"ops-secret",
		10<<20,
		nil,
		WithService(appSvc),
		WithPipelineSettings(settingsMgr),
		WithLocalInferOps(liOps),
		WithCapabilities(func() Capabilities {
			return Capabilities{
				Version:          "test",
				ASRConfigured:    true,
				ASRBackend:       "local_infer",
				LocalInferActive: true,
				LocalInferOnline: mon.IsOnline(),
				LocalInfer:       LocalInferNodeStatusFromStatus(mon.Status()),
			}
		}),
	)

	doReq := func(method, path, body string, authed bool) *httptest.ResponseRecorder {
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rdr)
		if authed {
			req.Header.Set("Authorization", "Bearer ops-secret")
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Auth required on all 3 new endpoints.
	for _, ep := range []string{"/api/v1/ops/local-infer/pause", "/api/v1/ops/local-infer/resume", "/api/v1/ops/local-infer/unload"} {
		if rec := doReq(http.MethodPost, ep, "{}", false); rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauth %s = %d, want 401", ep, rec.Code)
		}
	}

	// 2. Empty body on pause defaults abort_in_flight=true; verify ops/status, capabilities, and settings/pipeline all reflect paused state.
	pauseRec := doReq(http.MethodPost, "/api/v1/ops/local-infer/pause", "", true)
	if pauseRec.Code != http.StatusOK {
		t.Fatalf("pause empty body = %d, want 200; body=%s", pauseRec.Code, pauseRec.Body.String())
	}
	var pauseResp LocalInferPauseResponse
	if err := json.Unmarshal(pauseRec.Body.Bytes(), &pauseResp); err != nil {
		t.Fatalf("decode pauseResp: %v", err)
	}
	if pauseResp.Status != "ok" || !pauseResp.Paused || pauseResp.AbortedJobs != 2 || abortCalls.Load() != 1 ||
		pauseResp.PausedAt != "2026-12-30T08:30:00Z" || pauseResp.LocalInfer == nil || !pauseResp.LocalInfer.Paused || !pauseResp.LocalInfer.Online {
		t.Fatalf("unexpected pauseResp: %+v (local_infer=%+v)", pauseResp, pauseResp.LocalInfer)
	}

	// Update pause with reason and abort_in_flight=false -> preserves paused_at, sets reason, does not call abortInFlight.
	pauseRec2 := doReq(http.MethodPost, "/api/v1/ops/local-infer/pause", `{"abort_in_flight":false,"reason":"剪辑视频释放 GPU"}`, true)
	if pauseRec2.Code != http.StatusOK || abortCalls.Load() != 1 {
		t.Fatalf("pause abort=false status=%d abortCalls=%d body=%s", pauseRec2.Code, abortCalls.Load(), pauseRec2.Body.String())
	}

	for _, checkPath := range []string{"/api/v1/ops/status", "/api/v1/capabilities", "/api/v1/settings/pipeline"} {
		rec := doReq(http.MethodGet, checkPath, "", true)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", checkPath, rec.Code)
		}
		if checkPath == "/api/v1/settings/pipeline" {
			var ps PipelineSettingsResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &ps); err != nil {
				t.Fatalf("decode settings: %v", err)
			}
			if ps.LocalInfer.Node == nil || !ps.LocalInfer.Node.Paused || ps.LocalInfer.Node.PauseReason != "剪辑视频释放 GPU" || ps.LocalInfer.Node.PausedAt != "2026-12-30T08:30:00Z" {
				t.Fatalf("settings.local_infer.node missing pause state: %+v", ps.LocalInfer.Node)
			}
		} else {
			var env struct {
				LocalInfer *LocalInferNodeStatus `json:"local_infer"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("decode %s: %v", checkPath, err)
			}
			if env.LocalInfer == nil || !env.LocalInfer.Paused || env.LocalInfer.PauseReason != "剪辑视频释放 GPU" || !env.LocalInfer.Online {
				t.Fatalf("%s local_infer mismatch: %+v", checkPath, env.LocalInfer)
			}
		}
	}

	// Verify restart persistence via fresh LocalInferOpsManager.LoadInitial.
	restartedOps, err := NewLocalInferOpsManager(LocalInferOpsManagerConfig{Store: store})
	if err != nil {
		t.Fatalf("NewLocalInferOpsManager restart: %v", err)
	}
	reloadedSt, err := restartedOps.LoadInitial(ctx)
	if err != nil || !reloadedSt.Paused || reloadedSt.Reason != "剪辑视频释放 GPU" || reloadedSt.PausedAt != "2026-12-30T08:30:00Z" {
		t.Fatalf("restarted pause state = (%+v, %v)", reloadedSt, err)
	}

	// 3. Seed a queued transcribe job and resume -> clears pause state, wakes queued jobs, wakes worker.
	ts := db.FormatTimestamp(fixedNow)
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-resume-1', '暂停期间录音', 'manual_import', ?, ?, 5000, 'queued', ?, ?)
	`, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (
			id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout,
			sample_rate_hz, codec, started_at, ended_at, duration_ms, sha256, byte_size,
			storage_path, original_filename, meta_json, created_at
		) VALUES (
			'a-resume-1', 's-resume-1', 0, 1, 'primary', 'manual_import', 'mono_mixed',
			16000, 'wav', ?, ?, 5000, '0000000000000000000000000000000000000000000000000000000000000001', 1024,
			'archive/2026/12/a1.wav', 'a1.wav', '{}', ?
		)
	`, ts, ts, ts); err != nil {
		t.Fatalf("seed audio_asset: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
		VALUES ('j-resume-1', 's-resume-1', 'a-resume-1', 'transcribe', 'queued', 'queued', 0, 3, ?, ?)
	`, ts, ts); err != nil {
		t.Fatalf("seed job: %v", err)
	}

	resumeRec := doReq(http.MethodPost, "/api/v1/ops/local-infer/resume", `{}`, true)
	if resumeRec.Code != http.StatusOK {
		t.Fatalf("resume = %d; body=%s", resumeRec.Code, resumeRec.Body.String())
	}
	var resumeResp LocalInferResumeResponse
	if err := json.Unmarshal(resumeRec.Body.Bytes(), &resumeResp); err != nil {
		t.Fatalf("decode resumeResp: %v", err)
	}
	if resumeResp.Status != "ok" || resumeResp.Paused || resumeResp.WokenJobs != 1 || wakeCalls.Load() != 1 ||
		resumeResp.LocalInfer == nil || resumeResp.LocalInfer.Paused || resumeResp.LocalInfer.PausedAt != "" || resumeResp.LocalInfer.PauseReason != "" {
		t.Fatalf("unexpected resumeResp: %+v (local_infer=%+v)", resumeResp, resumeResp.LocalInfer)
	}

	// 4. Unload: 200 OK forwards Bearer key and immediately probes /healthz so models_loaded flips to false.
	unloadRec := doReq(http.MethodPost, "/api/v1/ops/local-infer/unload", `{}`, true)
	if unloadRec.Code != http.StatusOK {
		t.Fatalf("unload 1 = %d; body=%s", unloadRec.Code, unloadRec.Body.String())
	}
	if gotAuth, _ := seenAuth.Load().(string); gotAuth != "Bearer "+nodeSecret {
		t.Fatalf("unload Authorization = %q, want Bearer <nodeSecret>", gotAuth)
	}
	var unloadResp LocalInferUnloadResponse
	if err := json.Unmarshal(unloadRec.Body.Bytes(), &unloadResp); err != nil || !unloadResp.Unloaded || unloadResp.Status != "ok" {
		t.Fatalf("unload 1 resp = (%+v, %v)", unloadResp, err)
	}
	if mon.Status().ModelsLoaded {
		t.Fatal("expected immediate ProbeOnce after unload to refresh models_loaded=false")
	}

	// Second unload when models already unloaded -> 200 OK with unloaded=false.
	unloadRec2 := doReq(http.MethodPost, "/api/v1/ops/local-infer/unload", "", true)
	if unloadRec2.Code != http.StatusOK {
		t.Fatalf("unload 2 = %d; body=%s", unloadRec2.Code, unloadRec2.Body.String())
	}
	if err := json.Unmarshal(unloadRec2.Body.Bytes(), &unloadResp); err != nil || unloadResp.Unloaded {
		t.Fatalf("unload 2 resp = (%+v, %v), want unloaded=false", unloadResp, err)
	}

	// 409 Conflict when busy.
	unloadMode.Store(1)
	if rec := doReq(http.MethodPost, "/api/v1/ops/local-infer/unload", "{}", true); rec.Code != http.StatusConflict {
		t.Fatalf("unload busy = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}

	// 302 Redirect -> never followed -> 502 Bad Gateway.
	unloadMode.Store(2)
	if rec := doReq(http.MethodPost, "/api/v1/ops/local-infer/unload", "{}", true); rec.Code != http.StatusBadGateway {
		t.Fatalf("unload redirect = %d, want 502; body=%s", rec.Code, rec.Body.String())
	}

	// 500 upstream echoing API key -> 502 Bad Gateway with key redacted!
	unloadMode.Store(3)
	rec500 := doReq(http.MethodPost, "/api/v1/ops/local-infer/unload", "{}", true)
	if rec500.Code != http.StatusBadGateway {
		t.Fatalf("unload 500 = %d, want 502; body=%s", rec500.Code, rec500.Body.String())
	}
	if strings.Contains(rec500.Body.String(), nodeSecret) {
		t.Fatalf("unload 502 leaked local_infer API key! body=%s", rec500.Body.String())
	}

	// Unconfigured local_infer -> 400 Bad Request.
	unconfiguredOps, _ := NewLocalInferOpsManager(LocalInferOpsManagerConfig{
		Store:         store,
		ResolveTarget: func() LocalInferTarget { return LocalInferTarget{} },
	})
	hUnconf := NewHandler(ingSvc, "ops-secret", 10<<20, nil, WithService(appSvc), WithLocalInferOps(unconfiguredOps))
	unconfReq := httptest.NewRequest(http.MethodPost, "/api/v1/ops/local-infer/unload", strings.NewReader("{}"))
	unconfReq.Header.Set("Authorization", "Bearer ops-secret")
	unconfRec := httptest.NewRecorder()
	hUnconf.ServeHTTP(unconfRec, unconfReq)
	if unconfRec.Code != http.StatusBadRequest {
		t.Fatalf("unload when unconfigured = %d, want 400; body=%s", unconfRec.Code, unconfRec.Body.String())
	}
}
