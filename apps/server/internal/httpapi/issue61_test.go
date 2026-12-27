package httpapi

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	json "encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/service"
	"github.com/tiaot33/heard/apps/server/internal/web"
)

func TestIssue61UploadCorrupt422Stalled408AndUnifiedJobID(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	archiveDir := filepath.Join(dataDir, "archive")
	inboxDir := filepath.Join(dataDir, "inbox")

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
	webH, err := web.New(web.Config{
		Service:    appSvc,
		ArchiveDir: archiveDir,
		AuthToken:  "tok-61",
		Logger:     logger,
	})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}

	h := NewHandler(
		ingestSvc,
		"tok-61",
		10<<20,
		logger,
		WithService(appSvc),
		WithWebHandler(webH),
		WithInboxDir(inboxDir),
		WithUploadReadIdleTimeout(150*time.Millisecond),
	)
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)

	// 1. Corrupt .ogg with valid-looking metadata -> HTTP 422 + 0 DB rows + 0 .tmp residue.
	corruptPayload := []byte("definitely-corrupt-audio-bytes-not-ogg-opus")
	corruptSum := sha256.Sum256(corruptPayload)
	corruptMeta := `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","codec":"ogg_opus","sample_rate_hz":48000,"started_at":"2026-12-15T10:00:00Z","duration_ms":5000,"sha256":"` + hex.EncodeToString(corruptSum[:]) + `"}`
	body, ct := makeMultipartUpload(t, corruptMeta, "corrupt.ogg", corruptPayload, false)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ingest/upload", body)
	req.Header.Set("Authorization", "Bearer tok-61")
	req.Header.Set("Content-Type", ct)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("corrupt upload req: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("corrupt upload status = %d, want 422; body=%s", resp.StatusCode, raw)
	}

	var sessCnt int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessCnt)
	if sessCnt != 0 {
		t.Fatalf("expected 0 sessions after 422 corrupt upload, got %d", sessCnt)
	}
	tmpFiles, _ := os.ReadDir(filepath.Join(archiveDir, ".tmp"))
	if len(tmpFiles) != 0 {
		t.Fatalf("expected 0 .tmp files after 422 upload, got %d", len(tmpFiles))
	}

	// 2. Stalled upload body -> HTTP 408 Request Timeout (NOT 400) + 0 .tmp residue.
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("--stallbound\r\nContent-Disposition: form-data; name=\"audio\"; filename=\"stall.ogg\"\r\n\r\npartial-bytes"))
		time.Sleep(500 * time.Millisecond)
		_ = pw.Close()
	}()
	stallReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ingest/upload", pr)
	stallReq.ContentLength = -1
	stallReq.Header.Set("Authorization", "Bearer tok-61")
	stallReq.Header.Set("Content-Type", "multipart/form-data; boundary=stallbound")
	stallResp, err := http.DefaultClient.Do(stallReq)
	if err != nil {
		t.Fatalf("stalled upload req: %v", err)
	}
	stallRaw, _ := io.ReadAll(stallResp.Body)
	_ = stallResp.Body.Close()
	if stallResp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("stalled upload status = %d, want 408; body=%s", stallResp.StatusCode, stallRaw)
	}
	tmpFiles, _ = os.ReadDir(filepath.Join(archiveDir, ".tmp"))
	if len(tmpFiles) != 0 {
		t.Fatalf("expected 0 .tmp files after 408 stalled upload, got %d", len(tmpFiles))
	}

	// 3. Valid upload -> GET /api/v1/jobs/{id} returns canonical "job_id" (not "id"), and session detail inlines job status.
	validWAV := makeMinimalTestWAV(2, 16000, 1000, 0x71)
	validSum := sha256.Sum256(validWAV)
	validMeta := `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","codec":"wav","started_at":"2026-12-15T10:30:00Z","duration_ms":1000,"sha256":"` + hex.EncodeToString(validSum[:]) + `"}`
	vBody, vCT := makeMultipartUpload(t, validMeta, "good.wav", validWAV, false)
	vReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ingest/upload", vBody)
	vReq.Header.Set("Authorization", "Bearer tok-61")
	vReq.Header.Set("Content-Type", vCT)
	vResp, err := http.DefaultClient.Do(vReq)
	if err != nil {
		t.Fatalf("valid upload: %v", err)
	}
	vRaw, _ := io.ReadAll(vResp.Body)
	_ = vResp.Body.Close()
	if vResp.StatusCode != http.StatusCreated {
		t.Fatalf("valid upload status = %d, want 201; body=%s", vResp.StatusCode, vRaw)
	}
	var upRes ingest.Result
	if err := json.Unmarshal(vRaw, &upRes); err != nil {
		t.Fatalf("unmarshal upload: %v", err)
	}

	// Check GET /api/v1/jobs/{job_id} JSON keys: MUST have "job_id", MUST NOT have legacy "id".
	jobReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/jobs/"+upRes.JobID, nil)
	jobReq.Header.Set("Authorization", "Bearer tok-61")
	jobResp, err := http.DefaultClient.Do(jobReq)
	if err != nil {
		t.Fatalf("GET job: %v", err)
	}
	jobRaw, _ := io.ReadAll(jobResp.Body)
	_ = jobResp.Body.Close()
	if jobResp.StatusCode != http.StatusOK {
		t.Fatalf("GET job status = %d, want 200; body=%s", jobResp.StatusCode, jobRaw)
	}
	var jobMap map[string]any
	if err := json.Unmarshal(jobRaw, &jobMap); err != nil {
		t.Fatalf("unmarshal job map: %v", err)
	}
	if jobMap["job_id"] != upRes.JobID {
		t.Fatalf("GET /api/v1/jobs/{id} job_id = %v, want %q (body=%s)", jobMap["job_id"], upRes.JobID, jobRaw)
	}
	if _, hasLegacyID := jobMap["id"]; hasLegacyID {
		t.Fatalf("GET /api/v1/jobs/{id} must not expose legacy 'id' key: %s", jobRaw)
	}

	// Fail the job while in "transcribing" stage and confirm Session detail inlines job with failed_stage + error_message.
	claimed, ok, err := store.ClaimNextJob(ctx, time.Now().UTC(), 5*time.Minute)
	if err != nil || !ok {
		t.Fatalf("ClaimNextJob: %v", err)
	}
	_ = store.UpdateJobStage(ctx, claimed.ID, claimed.LeaseToken, "transcribing", time.Now().UTC())
	_ = store.FailJob(ctx, claimed.ID, claimed.LeaseToken, "asr provider failed", time.Now().UTC())

	detReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/sessions/"+upRes.SessionID, nil)
	detReq.Header.Set("Authorization", "Bearer tok-61")
	detResp, err := http.DefaultClient.Do(detReq)
	if err != nil {
		t.Fatalf("GET session detail: %v", err)
	}
	detRaw, _ := io.ReadAll(detResp.Body)
	_ = detResp.Body.Close()
	if detResp.StatusCode != http.StatusOK {
		t.Fatalf("GET session detail status = %d, want 200; body=%s", detResp.StatusCode, detRaw)
	}
	var detOut web.SessionDetailResponse
	if err := json.Unmarshal(detRaw, &detOut); err != nil {
		t.Fatalf("unmarshal session detail: %v", err)
	}
	if detOut.Job == nil || detOut.Job.JobID != upRes.JobID || detOut.Job.Status != "failed" || detOut.Job.FailedStage != "transcribing" || detOut.Job.ErrorMessage != "asr provider failed" {
		t.Fatalf("unexpected inline session job: %+v", detOut.Job)
	}
}

func TestIssue61DraftsLimitCountInboxFailedAndRawRecordingsAPIs(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	archiveDir := filepath.Join(dataDir, "archive")
	inboxDir := filepath.Join(dataDir, "inbox")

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

	tsStr := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC).Format(time.RFC3339)
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES ('s-drafts', 'Drafts', 'manual_import', ?, ?, 10000, 'done', ?, ?)
		`, tsStr, tsStr, tsStr, tsStr); err != nil {
			return err
		}
		for i := range 8 {
			id := "d-" + string(rune('a'+i))
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, created_at)
				VALUES (?, 's-drafts', 'update_title', '{"title":"T"}', 'old -> T', 'reason', 'pending_review', 'external', ?)
			`, id, tsStr); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO raw_recordings (
				id, sha256, archive_sha256, storage_path, byte_size, original_filename,
				source_type, source_app, device_name, channel_layout, codec,
				started_at, ended_at, duration_ms, meta_json, status, episode_count, created_at, updated_at
			) VALUES
			('raw-empty-1', 'sha-raw-1', 'sha-raw-1', 'archive/2026/12/r1.ogg', 4096, 'quiet_bean.ogg',
			 'offline_bean', 'plaud', 'plaud', 'mono_mixed', 'ogg_opus', ?, ?, 1800000, '{}', 'done', 0, ?, ?),
			('raw-ok-1', 'sha-raw-2', 'sha-raw-2', 'archive/2026/12/r2.ogg', 8192, 'talk_bean.ogg',
			 'offline_bean', 'anker_work', 'anker_work', 'mono_mixed', 'ogg_opus', ?, ?, 1800000, '{}', 'done', 2, ?, ?)
		`, tsStr, tsStr, tsStr, tsStr, tsStr, tsStr, tsStr, tsStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}

	// Seed inbox/.failed files (root + plaud subdir + sidecar).
	if err := os.MkdirAll(filepath.Join(inboxDir, ".failed", "plaud"), 0o755); err != nil {
		t.Fatalf("mkdir inbox/.failed: %v", err)
	}
	_ = os.WriteFile(filepath.Join(inboxDir, ".failed", "broken_root.ogg"), []byte("bad"), 0o644)
	_ = os.WriteFile(filepath.Join(inboxDir, ".failed", "plaud", "bad_plaud.ogg"), []byte("bad-plaud"), 0o644)
	_ = os.WriteFile(filepath.Join(inboxDir, ".failed", "plaud", "bad_plaud.ogg.meta.json"), []byte("{}"), 0o644)

	h := NewHandler(ingestSvc, "tok-61", 10<<20, logger, WithService(appSvc), WithInboxDir(inboxDir))
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)

	doGET := func(path string) (int, []byte) {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer tok-61")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, b
	}

	// 1. GET /api/v1/drafts?status=pending_review&limit=5 honors limit and reports total=8.
	code, raw := doGET("/api/v1/drafts?status=pending_review&limit=5")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/drafts?limit=5 = %d, body=%s", code, raw)
	}
	var draftsOut struct {
		Drafts []service.EditDraftItem `json:"drafts"`
		Total  int                     `json:"total"`
	}
	if err := json.Unmarshal(raw, &draftsOut); err != nil {
		t.Fatalf("unmarshal drafts: %v", err)
	}
	if len(draftsOut.Drafts) != 5 || draftsOut.Total != 8 {
		t.Fatalf("drafts len=%d total=%d, want 5 and 8", len(draftsOut.Drafts), draftsOut.Total)
	}

	// 2. GET /api/v1/drafts/count returns lightweight count=8.
	code, raw = doGET("/api/v1/drafts/count?status=pending_review")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/drafts/count = %d, body=%s", code, raw)
	}
	var countOut struct {
		Count  int    `json:"count"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &countOut); err != nil {
		t.Fatalf("unmarshal drafts count: %v", err)
	}
	if countOut.Count != 8 || countOut.Status != "pending_review" {
		t.Fatalf("drafts count = %+v, want count=8 status=pending_review", countOut)
	}

	// 3. GET /api/v1/raw-recordings?status=done_empty filters to done_empty items.
	code, raw = doGET("/api/v1/raw-recordings?status=done_empty")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/raw-recordings?status=done_empty = %d, body=%s", code, raw)
	}
	var rawOut struct {
		RawRecordings []service.RawRecordingItem `json:"raw_recordings"`
	}
	if err := json.Unmarshal(raw, &rawOut); err != nil {
		t.Fatalf("unmarshal raw recordings: %v", err)
	}
	if len(rawOut.RawRecordings) != 1 || rawOut.RawRecordings[0].RawRecordingID != "raw-empty-1" || rawOut.RawRecordings[0].EffectiveStatus != "done_empty" || !rawOut.RawRecordings[0].DoneEmpty {
		t.Fatalf("unexpected done_empty raw_recordings: %+v", rawOut.RawRecordings)
	}

	// 4. GET /api/v1/inbox/failed lists both root and subdir failed files (excluding sidecar as separate item, marking has_sidecar=true).
	code, raw = doGET("/api/v1/inbox/failed")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/inbox/failed = %d, body=%s", code, raw)
	}
	var failedOut struct {
		Items []InboxFailedItem `json:"items"`
	}
	if err := json.Unmarshal(raw, &failedOut); err != nil {
		t.Fatalf("unmarshal inbox failed: %v", err)
	}
	if len(failedOut.Items) != 2 {
		t.Fatalf("inbox failed items len = %d, want 2: %+v", len(failedOut.Items), failedOut.Items)
	}
	var sawPlaud bool
	for _, it := range failedOut.Items {
		if it.Path == "plaud/bad_plaud.ogg" && it.Subdir == "plaud" && it.HasSidecar {
			sawPlaud = true
		}
		if strings.HasSuffix(it.Name, ".meta.json") {
			t.Fatalf("sidecar file should not appear as standalone failed audio item: %+v", it)
		}
	}
	if !sawPlaud {
		t.Fatalf("expected plaud/bad_plaud.ogg with has_sidecar=true, got %+v", failedOut.Items)
	}
}

type slowPostBodyResponseWriter struct {
	http.ResponseWriter
	beforeHeaderDelay time.Duration
	beforeWriteDelay  time.Duration
	headerSlept       bool
	writeSlept        bool
}

func (w *slowPostBodyResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *slowPostBodyResponseWriter) WriteHeader(code int) {
	if !w.headerSlept && w.beforeHeaderDelay > 0 {
		w.headerSlept = true
		time.Sleep(w.beforeHeaderDelay)
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *slowPostBodyResponseWriter) Write(p []byte) (int, error) {
	if !w.writeSlept && w.beforeWriteDelay > 0 {
		w.writeSlept = true
		time.Sleep(w.beforeWriteDelay)
	}
	return w.ResponseWriter.Write(p)
}

func TestUploadReadDeadlineClearedAfterBodyKeepAliveAndStalled408(t *testing.T) {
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

	const idleTimeout = 80 * time.Millisecond
	h := NewHandler(
		ingestSvc,
		"tok-ka",
		10<<20,
		logger,
		WithUploadReadIdleTimeout(idleTimeout),
	)

	// Simulate slow post-body handling and slow response writing on valid uploads
	// (each exceeding idleTimeout) while preserving Unwrap() for ResponseController.
	var delayUpload atomic.Bool
	delayUpload.Store(true)
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if delayUpload.Load() && r.Method == http.MethodPost && r.URL.Path == "/api/v1/ingest/upload" {
			w = &slowPostBodyResponseWriter{
				ResponseWriter:    w,
				beforeHeaderDelay: 120 * time.Millisecond,
				beforeWriteDelay:  120 * time.Millisecond,
			}
		}
		h.ServeHTTP(w, r)
	})
	ts := httptest.NewServer(wrapped)
	t.Cleanup(ts.Close)

	tr := &http.Transport{
		MaxIdleConnsPerHost: 1,
		MaxConnsPerHost:     1,
	}
	t.Cleanup(tr.CloseIdleConnections)
	client := &http.Client{Transport: tr}

	// 1. Valid upload with slow post-body handling/response must still yield 201 Created
	// without tripping the upload read deadline on net/http's keep-alive background reader.
	validWAV := makeMinimalTestWAV(2, 16000, 1000, 0x55)
	validSum := sha256.Sum256(validWAV)
	validMeta := `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","codec":"wav","started_at":"2026-12-15T12:00:00Z","duration_ms":1000,"sha256":"` + hex.EncodeToString(validSum[:]) + `"}`
	body, ct := makeMultipartUpload(t, validMeta, "keepalive.wav", validWAV, false)
	upReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ingest/upload", body)
	upReq.Header.Set("Authorization", "Bearer tok-ka")
	upReq.Header.Set("Content-Type", ct)
	upResp, err := client.Do(upReq)
	if err != nil {
		t.Fatalf("upload req: %v", err)
	}
	upRaw, _ := io.ReadAll(upResp.Body)
	_ = upResp.Body.Close()
	if upResp.StatusCode != http.StatusCreated {
		t.Fatalf("upload status = %d, want 201; body=%s", upResp.StatusCode, upRaw)
	}
	var upRes ingest.Result
	if err := json.Unmarshal(upRaw, &upRes); err != nil {
		t.Fatalf("unmarshal upload result: %v", err)
	}

	// 2. Next GET /api/v1/jobs/{job_id} on the SAME keep-alive connection must return 200 OK
	// (never 500 context canceled from a leaked upload read deadline).
	var reusedConn atomic.Bool
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			reusedConn.Store(info.Reused)
		},
	}
	jobReq, _ := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, ts.URL+"/api/v1/jobs/"+upRes.JobID, nil)
	jobReq.Header.Set("Authorization", "Bearer tok-ka")
	jobResp, err := client.Do(jobReq)
	if err != nil {
		t.Fatalf("GET job req: %v", err)
	}
	jobRaw, _ := io.ReadAll(jobResp.Body)
	_ = jobResp.Body.Close()
	if jobResp.StatusCode != http.StatusOK {
		t.Fatalf("GET job on keep-alive conn status = %d, want 200; body=%s", jobResp.StatusCode, jobRaw)
	}
	if !reusedConn.Load() {
		t.Fatalf("expected GET /api/v1/jobs/%s to reuse the upload keep-alive connection", upRes.JobID)
	}
	var jobMap map[string]any
	if err := json.Unmarshal(jobRaw, &jobMap); err != nil {
		t.Fatalf("unmarshal job response: %v", err)
	}
	if jobMap["job_id"] != upRes.JobID {
		t.Fatalf("job_id = %v, want %q", jobMap["job_id"], upRes.JobID)
	}

	// 3. Stalled mid-body upload must still enforce idleTimeout and return 408 with 0 .tmp residue.
	delayUpload.Store(false)
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("--stallka\r\nContent-Disposition: form-data; name=\"audio\"; filename=\"stall.ogg\"\r\n\r\npartial"))
		time.Sleep(300 * time.Millisecond)
		_ = pw.Close()
	}()
	stallReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ingest/upload", pr)
	stallReq.ContentLength = -1
	stallReq.Header.Set("Authorization", "Bearer tok-ka")
	stallReq.Header.Set("Content-Type", "multipart/form-data; boundary=stallka")
	stallResp, err := client.Do(stallReq)
	if err != nil {
		t.Fatalf("stalled upload req: %v", err)
	}
	stallRaw, _ := io.ReadAll(stallResp.Body)
	_ = stallResp.Body.Close()
	if stallResp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("stalled upload status = %d, want 408; body=%s", stallResp.StatusCode, stallRaw)
	}
	tmpFiles, _ := os.ReadDir(filepath.Join(archiveDir, ".tmp"))
	if len(tmpFiles) != 0 {
		t.Fatalf("expected 0 .tmp files after 408 stalled upload, got %d", len(tmpFiles))
	}
}
