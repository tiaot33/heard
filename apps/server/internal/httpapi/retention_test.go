package httpapi

import (
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/service"
)

func TestRetentionHTTPAPIEndToEnd(t *testing.T) {
	ctx := t.Context()
	tmpDir := t.TempDir()
	archiveDir := filepath.Join(tmpDir, "archive")

	store, err := db.Open(ctx, filepath.Join(tmpDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ingestSvc, err := ingest.NewService(store, archiveDir, nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	appSvc, err := service.New(store, nil, service.WithStorageOps(service.StorageOpsConfig{ArchiveDir: archiveDir}))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	const token = "retention-test-token"
	h := NewHandler(ingestSvc, token, 64<<20, nil, WithService(appSvc), WithWebUI(archiveDir))

	// Seed one 100-day old conversation session with a real archive file on disk.
	oldTS := db.FormatTimestamp(time.Now().UTC().AddDate(0, 0, -100))
	relPath := "archive/2026/09/api-test.ogg"
	fullPath := filepath.Join(archiveDir, "2026/09/api-test.ogg")
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(fullPath, make([]byte, 2048), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, summary, tags_json, self_participated, created_at, updated_at)
		VALUES ('s-api-1', 'API Test Session', 'conversation', 'offline_bean', ?, ?, 120000, 'a-api-1', 'done', 'kept summary', '[]', 0, ?, ?)
	`, oldTS, oldTS, oldTS, oldTS); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('a-api-1', 's-api-1', 'primary', 'offline_bean', 'mono_mixed', ?, ?, 120000, 'sha-api-1', 2048, ?, '{}', ?)
	`, oldTS, oldTS, relPath, oldTS); err != nil {
		t.Fatalf("insert asset: %v", err)
	}

	doReq := func(method, target, body string, authed bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if authed {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Auth gate check.
	if rec := doReq(http.MethodGet, "/api/v1/ops/retention/rules", "", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET status = %d, want 401", rec.Code)
	}

	// 2. GET seeds presets.
	rec := doReq(http.MethodGet, "/api/v1/ops/retention/rules", "", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET rules status = %d body=%s", rec.Code, rec.Body.String())
	}
	var st service.RetentionStateOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode GET rules: %v", err)
	}
	if len(st.Rules) != 3 || st.Config.Enabled || st.Config.CronExpr != db.DefaultRetentionCronExpr {
		t.Fatalf("unexpected initial retention state: %+v", st)
	}

	// 3. Dry-Run rejects invalid expr and < 1 day threshold with 400.
	if rec := doReq(http.MethodPost, "/api/v1/ops/retention/dry-run", `{"rule":{"name":"bad","older_than_days":30,"expr":"age_days + 1"}}`, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("non-bool expr dry-run status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodPost, "/api/v1/ops/retention/dry-run", `{"rule":{"name":"zero","older_than_days":0}}`, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("0-day dry-run status = %d, want 400", rec.Code)
	}

	// 4. PUT creates a custom expr rule and enables cron schedule.
	rec = doReq(http.MethodPut, "/api/v1/ops/retention/rules", `{
		"enabled": true,
		"cron_expr": "30 3 * * *",
		"rule": {
			"name": "30d bean custom",
			"enabled": true,
			"priority": 15,
			"older_than_days": 30,
			"kinds": ["conversation"],
			"source_types": ["offline_bean"],
			"only_self_not_participated": true,
			"expr": "age_days >= 30 && !self_participated"
		}
	}`, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT rule status = %d body=%s", rec.Code, rec.Body.String())
	}
	var savedState service.RetentionStateOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &savedState); err != nil {
		t.Fatalf("decode PUT response: %v", err)
	}
	if savedState.SavedRule == nil || savedState.SavedRule.ID == "" || !savedState.Config.Enabled || savedState.Config.CronExpr != "30 3 * * *" {
		t.Fatalf("unexpected savedState: %+v", savedState)
	}
	customID := savedState.SavedRule.ID

	// 5. Dry-Run matches s-api-1 without deleting the file.
	rec = doReq(http.MethodPost, "/api/v1/ops/retention/dry-run", `{}`, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST dry-run status = %d body=%s", rec.Code, rec.Body.String())
	}
	var dr service.RetentionDryRunOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &dr); err != nil {
		t.Fatalf("decode dry-run: %v", err)
	}
	if dr.MatchedSessions != 1 || dr.EstimatedBytesFreed != 2048 || len(dr.Samples) != 1 || dr.Samples[0].SessionID != "s-api-1" {
		t.Fatalf("unexpected dry-run output: %+v", dr)
	}
	if _, err := os.Stat(fullPath); err != nil {
		t.Fatalf("dry-run must not delete archive file: %v", err)
	}

	// 6. Run executes cleanup and removes file on disk while keeping session metadata.
	rec = doReq(http.MethodPost, "/api/v1/ops/retention/run", `{}`, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST run status = %d body=%s", rec.Code, rec.Body.String())
	}
	var runOut service.RetentionRunOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &runOut); err != nil {
		t.Fatalf("decode run output: %v", err)
	}
	if runOut.SessionsPruned != 1 || runOut.FilesDeleted != 1 || runOut.BytesFreed != 2048 {
		t.Fatalf("unexpected run output: %+v", runOut)
	}
	if _, err := os.Stat(fullPath); !os.IsNotExist(err) {
		t.Fatalf("expected file to be deleted after run, err=%v", err)
	}

	// 7. PUT by ID updates the custom rule, then DELETE removes it.
	rec = doReq(http.MethodPut, "/api/v1/ops/retention/rules/"+customID, `{"name":"Renamed Rule","enabled":false,"older_than_days":45}`, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT by ID status = %d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(http.MethodDelete, "/api/v1/ops/retention/rules/"+customID, "", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE by ID status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodDelete, "/api/v1/ops/retention/rules?id="+customID, "", true); rec.Code != http.StatusNotFound {
		t.Fatalf("second DELETE status = %d, want 404", rec.Code)
	}
}
