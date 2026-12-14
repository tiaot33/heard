package web

import (
	json "encoding/json/v2"
	"io"
	"net/http"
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
	for _, token := range []string{"include_duplicates", "undeduplicate", "duplicate_sessions", "duplicate_of_session_id", "updateFoldControls", "renderDetailDuplicateInfo(merged)", "wasDuplicate || wasNoise"} {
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
