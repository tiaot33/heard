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

func TestHTTPAPILifelogTimelineSearchStatsAndPatchKind(t *testing.T) {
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
		"tok-life",
		16<<20,
		nil,
		WithService(appSvc),
		WithWebUI(filepath.Join(dataDir, "archive")),
	)

	for _, row := range []struct {
		id, kind, st, et, text string
	}{
		{"s-meet", db.SessionKindMeeting, "2026-12-13T02:00:00Z", "2026-12-13T03:00:00Z", "讨论季度产品发布计划"},
		{"s-noise", db.SessionKindMediaOrNoise, "2026-12-13T04:00:00Z", "2026-12-13T04:10:00Z", "背景视频讨论季度产品发布计划"},
	} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, summary, created_at, updated_at)
			VALUES (?, ?, ?, 'offline_bean', ?, ?, 60000, 'done', ?, ?, ?)
		`, row.id, row.id, row.kind, row.st, row.et, row.text, row.st, row.et); err != nil {
			t.Fatalf("seed session: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES (?, 0, 'spk_0', 'mixed', 1000, 4000, ?, 0.95, ?)
		`, row.id, row.text, row.st); err != nil {
			t.Fatalf("seed segment: %v", err)
		}
	}

	reqJSON := func(method, target string, body []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer tok-life")
		if len(body) > 0 {
			r.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		return rec
	}

	rec := reqJSON(http.MethodGet, "/api/v1/sessions?date=2026-12-13&timezone=Asia/Shanghai", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET sessions status = %d: %s", rec.Code, rec.Body.String())
	}
	var listOut service.ListSessionsOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &listOut); err != nil {
		t.Fatalf("unmarshal listOut: %v", err)
	}
	if len(listOut.Sessions) != 1 || listOut.Sessions[0].SessionID != "s-meet" || listOut.HiddenNoiseCount != 1 {
		t.Fatalf("unexpected listOut: %+v", listOut)
	}

	rec = reqJSON(http.MethodGet, "/api/v1/search?q=%E5%AD%A3%E5%BA%A6%E4%BA%A7%E5%93%81&date=2026-12-13&timezone=Asia/Shanghai", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET search status = %d: %s", rec.Code, rec.Body.String())
	}
	var searchOut service.SearchMemoriesOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &searchOut); err != nil {
		t.Fatalf("unmarshal searchOut: %v", err)
	}
	if searchOut.Total != 1 || searchOut.HiddenNoiseCount != 1 || searchOut.Results[0].SessionID != "s-meet" || searchOut.Results[0].StartAt != "2026-12-13T02:00:01Z" {
		t.Fatalf("unexpected searchOut: %+v", searchOut)
	}

	rec = reqJSON(http.MethodGet, "/api/v1/search?q=%E5%AD%A3%E5%BA%A6%E4%BA%A7%E5%93%81&include_noise=true", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET search include_noise status = %d: %s", rec.Code, rec.Body.String())
	}
	var searchOutWithNoise service.SearchMemoriesOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &searchOutWithNoise); err != nil {
		t.Fatalf("unmarshal searchOut include_noise: %v", err)
	}
	if searchOutWithNoise.Total != 2 || searchOutWithNoise.HiddenNoiseCount != 0 {
		t.Fatalf("include_noise search = (%d, hidden=%d), want (2, 0)", searchOutWithNoise.Total, searchOutWithNoise.HiddenNoiseCount)
	}

	rec = reqJSON(http.MethodPatch, "/api/v1/sessions/s-noise", []byte(`{"kind":"conversation"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH kind status = %d: %s", rec.Code, rec.Body.String())
	}
	var ov service.SessionOverview
	if err := json.Unmarshal(rec.Body.Bytes(), &ov); err != nil {
		t.Fatalf("unmarshal overview: %v", err)
	}
	if ov.Kind != db.SessionKindConversation {
		t.Fatalf("patched kind = %q, want conversation", ov.Kind)
	}

	rec = reqJSON(http.MethodPatch, "/api/v1/sessions/s-noise", []byte(`{"kind":"invalid"}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid PATCH kind status = %d, want 400", rec.Code)
	}

	rec = reqJSON(http.MethodGet, "/api/v1/sessions?include_noise=notabool", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid include_noise status = %d, want 400", rec.Code)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('a-active', 's-meet', 'primary', 'offline_bean', 'mono_mixed', 'wav', '2026-12-13T02:00:00Z', '2026-12-13T03:00:00Z', 60000, 'sha-active', 128, 'archive/2026/12/a.wav', '{}', '2026-12-13T02:00:00Z')
	`); err != nil {
		t.Fatalf("seed active asset: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, created_at, updated_at)
		VALUES ('j-active', 's-meet', 'a-active', 'transcribe', 'processing', 'transcribing', '2026-12-13T02:00:00Z', '2026-12-13T02:00:00Z')
	`); err != nil {
		t.Fatalf("seed active job: %v", err)
	}
	rec = reqJSON(http.MethodPatch, "/api/v1/sessions/s-meet", []byte(`{"kind":"conversation"}`))
	if rec.Code != http.StatusConflict {
		t.Fatalf("PATCH kind during active job status = %d, want 409: %s", rec.Code, rec.Body.String())
	}
}
