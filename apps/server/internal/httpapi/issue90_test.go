package httpapi

import (
	"context"
	"database/sql"
	json "encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/service"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

func TestIssue90HTTPAndMCPEndToEnd(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	archiveDir := filepath.Join(dataDir, "archive")
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ing, err := ingest.NewService(store, archiveDir, logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	nowStr := db.FormatTimestamp(now)
	appSvc, err := service.New(store, nil, service.WithVoiceprint(service.VoiceprintConfig{
		Mode:                 "local",
		ModelID:              "wespeaker-v1",
		Thresholds:           voiceprint.DefaultMatchThresholds(),
		MaxSamplesPerSpeaker: 20,
	}))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	const token = "issue90-test-token"
	h := NewHandler(ing, token, 10<<20, logger, WithService(appSvc), WithWebUI(archiveDir))
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)

	// Seed 2 sessions: s-mine (participated) and s-other (self_participated=0).
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, item := range []struct {
			id, title, layout string
			selfPart          int
		}{
			{"s-mine", "架构复盘", "mono_mixed", 1},
			{"s-other", "旁听会议", "dual_me_remote", 0},
		} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, self_participated, created_at, updated_at)
				VALUES (?, ?, 'meeting', 'desktop_macos', ?, ?, 15000, ?, 'done', ?, ?, ?)
			`, item.id, item.title, nowStr, nowStr, "a-"+item.id, item.selfPart, nowStr, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
				VALUES (?, ?, 'primary', 'desktop_macos', ?, ?, ?, 15000, ?, 100, 'archive/a.ogg', '{}', ?)
			`, "a-"+item.id, item.id, item.layout, nowStr, nowStr, "sha-"+item.id, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, created_at)
				VALUES (?, ?, 0, 'spk_0', 'mixed', 0, 5000, '请确认欧神贝斯与飞书秒记的星火协议。', '', ?)
			`, item.id, "a-"+item.id, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
				VALUES (?, 'spk_0', '', 5000, 1, 1.0, ?)
			`, item.id, nowStr); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}

	req := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		httpReq := httptest.NewRequest(method, path, r)
		httpReq.Header.Set("Authorization", "Bearer "+token)
		if body != "" {
			httpReq.Header.Set("Content-Type", "application/json")
		}
		h.ServeHTTP(rec, httpReq)
		return rec
	}

	// 1. PATCH /api/v1/sessions/{id}/transcript/{seq} across 2 sessions mines OceanBase and ignores second term.
	for _, sid := range []string{"s-mine", "s-other"} {
		rec := req(http.MethodPatch, "/api/v1/sessions/"+sid+"/transcript/0", `{"corrected_text":"请确认OceanBase与飞书秒记的星火协议。"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH transcript %s = %d: %s", sid, rec.Code, rec.Body.String())
		}
	}
	// Also seed a second suggestion "CrispASR" to verify /ignore endpoint.
	if err := store.RecordCorrectionGlossaryHits(ctx, "s-mine", []db.CorrectionGlossaryHit{{From: "克里斯普", To: "CrispASR", Occurrences: 1}}, now); err != nil {
		t.Fatalf("seed CrispASR 1: %v", err)
	}
	if err := store.RecordCorrectionGlossaryHits(ctx, "s-other", []db.CorrectionGlossaryHit{{From: "克里斯普", To: "CrispASR", Occurrences: 1}}, now); err != nil {
		t.Fatalf("seed CrispASR 2: %v", err)
	}

	sugRec := req(http.MethodGet, "/api/v1/hotwords/suggestions", "")
	if sugRec.Code != http.StatusOK {
		t.Fatalf("GET suggestions = %d: %s", sugRec.Code, sugRec.Body.String())
	}
	var sugResp struct {
		Suggestions []db.HotwordSuggestion `json:"suggestions"`
	}
	if err := json.Unmarshal(sugRec.Body.Bytes(), &sugResp); err != nil {
		t.Fatalf("decode suggestions: %v", err)
	}
	if len(sugResp.Suggestions) != 2 {
		t.Fatalf("expected 2 suggestions, got %+v", sugResp.Suggestions)
	}

	accRec := req(http.MethodPost, "/api/v1/hotwords/suggestions/accept", `{"term":"OceanBase"}`)
	if accRec.Code != http.StatusOK {
		t.Fatalf("POST accept = %d: %s", accRec.Code, accRec.Body.String())
	}
	ignRec := req(http.MethodPost, "/api/v1/hotwords/suggestions/ignore", `{"term":"CrispASR"}`)
	if ignRec.Code != http.StatusOK {
		t.Fatalf("POST ignore = %d: %s", ignRec.Code, ignRec.Body.String())
	}
	sugRec2 := req(http.MethodGet, "/api/v1/hotwords/suggestions", "")
	if err := json.Unmarshal(sugRec2.Body.Bytes(), &sugResp); err != nil {
		t.Fatalf("decode suggestions 2: %v", err)
	}
	if len(sugResp.Suggestions) != 0 {
		t.Fatalf("expected 0 suggestions after accept+ignore, got %+v", sugResp.Suggestions)
	}

	// 2. GET /api/v1/sessions default folds s-other; query params expand and filter; invalid returns 400.
	defListRec := req(http.MethodGet, "/api/v1/sessions", "")
	if defListRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/sessions = %d: %s", defListRec.Code, defListRec.Body.String())
	}
	var listOut service.ListSessionsOutput
	if err := json.Unmarshal(defListRec.Body.Bytes(), &listOut); err != nil {
		t.Fatalf("decode default list: %v", err)
	}
	if len(listOut.Sessions) != 1 || listOut.Sessions[0].SessionID != "s-mine" || !listOut.Sessions[0].SelfParticipated || listOut.HiddenNotParticipatedCount != 1 {
		t.Fatalf("unexpected default sessions list: %+v", listOut)
	}

	expRec := req(http.MethodGet, "/api/v1/sessions?include_not_participated=1", "")
	if err := json.Unmarshal(expRec.Body.Bytes(), &listOut); err != nil {
		t.Fatalf("decode expanded list: %v", err)
	}
	if len(listOut.Sessions) != 2 {
		t.Fatalf("expected 2 sessions with include_not_participated=1, got %+v", listOut)
	}

	allRec := req(http.MethodGet, "/api/v1/sessions?self_participated=all", "")
	if err := json.Unmarshal(allRec.Body.Bytes(), &listOut); err != nil {
		t.Fatalf("decode self_participated=all list: %v", err)
	}
	if len(listOut.Sessions) != 2 {
		t.Fatalf("expected 2 sessions with self_participated=all, got %+v", listOut)
	}

	badRec := req(http.MethodGet, "/api/v1/sessions?include_not_participated=bogus", "")
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid include_not_participated status = %d, want 400", badRec.Code)
	}
	badSP := req(http.MethodGet, "/api/v1/sessions?self_participated=maybe", "")
	if badSP.Code != http.StatusBadRequest {
		t.Fatalf("invalid self_participated status = %d, want 400", badSP.Code)
	}

	// 3. GET /api/v1/search still finds s-other and exposes self_participated=false.
	srRec := req(http.MethodGet, "/api/v1/search?q=%E6%98%9F%E7%81%AB%E5%8D%8F%E8%AE%AE", "")
	if srRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/search = %d: %s", srRec.Code, srRec.Body.String())
	}
	var srOut service.SearchMemoriesOutput
	if err := json.Unmarshal(srRec.Body.Bytes(), &srOut); err != nil {
		t.Fatalf("decode search output: %v", err)
	}
	if len(srOut.Results) != 2 {
		t.Fatalf("expected search to return both s-mine and s-other, got %+v", srOut.Results)
	}

	// 4. MCP client over Streamable HTTP: search_memories & get_session_overview find s-other with self_participated=false!
	mcpClient := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	transport := &sdkmcp.StreamableClientTransport{
		Endpoint: ts.URL + "/mcp",
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				cloned := r.Clone(r.Context())
				cloned.Header.Set("Authorization", "Bearer "+token)
				return http.DefaultTransport.RoundTrip(cloned)
			}),
		},
	}
	mcpSess, err := mcpClient.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("MCP Connect: %v", err)
	}
	defer mcpSess.Close()

	srRes, err := mcpSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "search_memories",
		Arguments: map[string]any{"query": "星火协议"},
	})
	if err != nil {
		t.Fatalf("MCP search_memories: %v", err)
	}
	srBytes, _ := json.Marshal(srRes.StructuredContent)
	if !strings.Contains(string(srBytes), `"session_id":"s-other"`) || !strings.Contains(string(srBytes), `"self_participated":false`) {
		t.Fatalf("MCP search_memories missing s-other or self_participated=false: %s", string(srBytes))
	}

	ovRes, err := mcpSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "get_session_overview",
		Arguments: map[string]any{"session_id": "s-other"},
	})
	if err != nil {
		t.Fatalf("MCP get_session_overview(s-other): %v", err)
	}
	ovBytes, _ := json.Marshal(ovRes.StructuredContent)
	if !strings.Contains(string(ovBytes), `"self_participated":false`) {
		t.Fatalf("MCP get_session_overview missing self_participated=false: %s", string(ovBytes))
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

var _ = context.Background
