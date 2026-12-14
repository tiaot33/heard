package httpapi

import (
	"bytes"
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/service"
)

func TestHTTPAPIDuplicateFoldingIncludeDuplicatesAndUndeduplicate(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	appSvc, err := service.New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	handler := NewHandler(
		ingestSvc,
		"tok-dedup",
		16<<20,
		nil,
		WithService(appSvc),
		WithWebUI(filepath.Join(dataDir, "archive")),
	)

	for _, row := range []struct {
		id, dupOf, srcType, st, et, text string
	}{
		{"s-dual", "", "desktop_macos", "2026-12-14T02:00:00Z", "2026-12-14T02:30:00Z", "讨论文本锚点去重和会话折叠接口"},
		{"s-bean", "s-dual", "offline_bean", "2026-12-14T02:01:00Z", "2026-12-14T02:31:00Z", "讨论文本锚点去重和会话折叠接口"},
	} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, duplicate_of_session_id, source_type, started_at, ended_at, duration_ms, status, summary, created_at, updated_at)
			VALUES (?, ?, 'meeting', ?, ?, ?, ?, 1800000, 'done', ?, ?, ?)
		`, row.id, row.id, row.dupOf, row.srcType, row.st, row.et, row.text, row.st, row.et); err != nil {
			t.Fatalf("seed session %s: %v", row.id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES (?, 0, 'spk_0', 'mixed', 1000, 6000, ?, 0.95, ?)
		`, row.id, row.text, row.st); err != nil {
			t.Fatalf("seed segment %s: %v", row.id, err)
		}
	}

	reqJSON := func(method, target string, body []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer tok-dedup")
		if len(body) > 0 {
			r.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		return rec
	}

	// Default list / search / stats hide duplicates and report hidden_duplicate_count = 1.
	rec := reqJSON(http.MethodGet, "/api/v1/sessions?date=2026-12-14&timezone=UTC", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET sessions status = %d: %s", rec.Code, rec.Body.String())
	}
	var listDef service.ListSessionsOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &listDef); err != nil {
		t.Fatalf("unmarshal listDef: %v", err)
	}
	if len(listDef.Sessions) != 1 || listDef.Sessions[0].SessionID != "s-dual" || listDef.HiddenDuplicateCount != 1 {
		t.Fatalf("listDef = %+v, want only s-dual and hidden_duplicate_count=1", listDef)
	}

	rec = reqJSON(http.MethodGet, "/api/v1/sessions?date=2026-12-14&timezone=UTC&include_duplicates=true", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET sessions include_duplicates status = %d: %s", rec.Code, rec.Body.String())
	}
	var listAll service.ListSessionsOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &listAll); err != nil {
		t.Fatalf("unmarshal listAll: %v", err)
	}
	if len(listAll.Sessions) != 2 || listAll.HiddenDuplicateCount != 0 || listAll.Sessions[1].DuplicateOfSessionID != "s-dual" {
		t.Fatalf("listAll = %+v", listAll)
	}

	rec = reqJSON(http.MethodGet, "/api/v1/search?q=%E6%96%87%E6%9C%AC%E9%94%9A%E7%82%B9", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET search default status = %d: %s", rec.Code, rec.Body.String())
	}
	var srDef service.SearchMemoriesOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &srDef); err != nil {
		t.Fatalf("unmarshal srDef: %v", err)
	}
	if srDef.Total != 1 || srDef.HiddenDuplicateCount != 1 {
		t.Fatalf("srDef = (total=%d hiddenDup=%d), want (1, 1)", srDef.Total, srDef.HiddenDuplicateCount)
	}

	rec = reqJSON(http.MethodGet, "/api/v1/search?q=%E6%96%87%E6%9C%AC%E9%94%9A%E7%82%B9&include_duplicates=true", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET search include_duplicates status = %d: %s", rec.Code, rec.Body.String())
	}
	var srAll service.SearchMemoriesOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &srAll); err != nil {
		t.Fatalf("unmarshal srAll: %v", err)
	}
	if srAll.Total != 2 || srAll.HiddenDuplicateCount != 0 {
		t.Fatalf("srAll = (total=%d hiddenDup=%d), want (2, 0)", srAll.Total, srAll.HiddenDuplicateCount)
	}

	rec = reqJSON(http.MethodGet, "/api/v1/stats?granularity=custom&from=2026-12-14T00:00:00Z&to=2026-12-14T23:59:59Z", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET stats default status = %d: %s", rec.Code, rec.Body.String())
	}
	var stDef service.VoiceStatsOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &stDef); err != nil {
		t.Fatalf("unmarshal stDef: %v", err)
	}
	if stDef.SessionCount != 1 || stDef.HiddenDuplicateCount != 1 {
		t.Fatalf("stDef = %+v", stDef)
	}

	rec = reqJSON(http.MethodGet, "/api/v1/stats?granularity=custom&from=2026-12-14T00:00:00Z&to=2026-12-14T23:59:59Z&include_duplicates=true", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET stats include_duplicates status = %d: %s", rec.Code, rec.Body.String())
	}
	var stAll service.VoiceStatsOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &stAll); err != nil {
		t.Fatalf("unmarshal stAll: %v", err)
	}
	if stAll.SessionCount != 2 || stAll.HiddenDuplicateCount != 0 {
		t.Fatalf("stAll = %+v", stAll)
	}

	// Invalid include_duplicates query param returns 400 across all 3 read routes.
	for _, target := range []string{
		"/api/v1/sessions?include_duplicates=notabool",
		"/api/v1/search?q=test&include_duplicates=notabool",
		"/api/v1/stats?include_duplicates=notabool",
	} {
		rec = reqJSON(http.MethodGet, target, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %s status = %d, want 400", target, rec.Code)
		}
	}

	// Detail endpoints expose bidirectional duplicate links.
	rec = reqJSON(http.MethodGet, "/api/v1/sessions/s-dual", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET primary detail status = %d: %s", rec.Code, rec.Body.String())
	}
	var primaryOv service.SessionOverview
	if err := json.Unmarshal(rec.Body.Bytes(), &primaryOv); err != nil {
		t.Fatalf("unmarshal primaryOv: %v", err)
	}
	if len(primaryOv.DuplicateSessions) != 1 || primaryOv.DuplicateSessions[0].SessionID != "s-bean" {
		t.Fatalf("primary duplicate_sessions = %+v", primaryOv.DuplicateSessions)
	}

	// Invalid PATCH undeduplicate values return 400.
	for _, body := range []string{`{"undeduplicate":"true"}`, `{"undeduplicate":false}`} {
		rec = reqJSON(http.MethodPatch, "/api/v1/sessions/s-bean", []byte(body))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("PATCH %s status = %d, want 400", body, rec.Code)
		}
	}

	// Valid PATCH undeduplicate unfolds and resurfaces session.
	rec = reqJSON(http.MethodPatch, "/api/v1/sessions/s-bean", []byte(`{"undeduplicate":true}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH undeduplicate=true status = %d: %s", rec.Code, rec.Body.String())
	}
	var unfolded service.SessionOverview
	if err := json.Unmarshal(rec.Body.Bytes(), &unfolded); err != nil {
		t.Fatalf("unmarshal unfolded: %v", err)
	}
	if unfolded.DuplicateOfSessionID != "" || !unfolded.DedupDismissed {
		t.Fatalf("unfolded = %+v, want duplicate_of='' and dedup_dismissed=true", unfolded)
	}

	rec = reqJSON(http.MethodGet, "/api/v1/sessions?date=2026-12-14&timezone=UTC", nil)
	var listAfter service.ListSessionsOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &listAfter); err != nil {
		t.Fatalf("unmarshal listAfter: %v", err)
	}
	if len(listAfter.Sessions) != 2 || listAfter.HiddenDuplicateCount != 0 {
		t.Fatalf("listAfter = %+v, want 2 sessions and hiddenDup=0", listAfter)
	}
}
