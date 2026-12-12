package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"fmt"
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
)

type bearerRoundTripper struct {
	token string
	base  http.RoundTripper
}

func (b bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.Header.Set("Authorization", "Bearer "+b.token)
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(cloned)
}

func TestStreamableHTTPMCPBearerAuthAnd5StepFlowPlusDraftAPI(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()

	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	now := time.Now().UTC()
	st := now.Add(-2 * time.Hour).Format(time.RFC3339)
	et := now.Add(-1 * time.Hour).Format(time.RFC3339)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, summary, tags_json, created_at, updated_at)
		VALUES ('sess-http-1', '商务评审', 'desktop_macos', 'tencent_meeting', ?, ?, 3600000, 'done', '讨论报价与交付。', '["报价"]', ?, ?)
	`, st, et, et, et); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES
			('sess-http-1', '[我]', '我', 600000, 3, 0.5, ?),
			('sess-http-1', 'spk_1', '', 600000, 3, 0.5, ?)
	`, et, et); err != nil {
		t.Fatalf("seed speakers: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES
			('sess-http-1', 0, '[我]', 'left', 0, 4000, '请确认最终报价方案。', 0.96, ?),
			('sess-http-1', 1, 'spk_1', 'right', 5000, 9000, '我是张三，报价方案已确认。', 0.95, ?)
	`, et, et); err != nil {
		t.Fatalf("seed segments: %v", err)
	}

	hashSegments := func() string {
		rows, err := store.Reader().QueryContext(ctx, `
			SELECT id, session_id, seq, speaker_label, start_ms, end_ms, text
			FROM transcript_segments ORDER BY id ASC
		`)
		if err != nil {
			t.Fatalf("query segments: %v", err)
		}
		defer rows.Close()
		h := sha256.New()
		for rows.Next() {
			var id, startMs, endMs int64
			var seq int
			var sid, lbl, txt string
			if err := rows.Scan(&id, &sid, &seq, &lbl, &startMs, &endMs, &txt); err != nil {
				t.Fatalf("scan segment: %v", err)
			}
			fmt.Fprintf(h, "%d|%s|%d|%s|%d|%d|%s\n", id, sid, seq, lbl, startMs, endMs, txt)
		}
		return hex.EncodeToString(h.Sum(nil))
	}
	beforeHash := hashSegments()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	appSvc, err := service.New(store, ingestSvc, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	const token = "mcp-secret-token"
	handler := NewHandler(ingestSvc, token, 10<<20, logger, WithService(appSvc))
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	// 1. Unauthenticated /mcp and /api/v1/drafts MUST return 401
	unauthMCP, err := http.Post(ts.URL+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	if err != nil {
		t.Fatalf("unauth POST /mcp: %v", err)
	}
	_ = unauthMCP.Body.Close()
	if unauthMCP.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth POST /mcp status = %d, want 401", unauthMCP.StatusCode)
	}

	unauthDrafts, err := http.Get(ts.URL + "/api/v1/drafts")
	if err != nil {
		t.Fatalf("unauth GET /api/v1/drafts: %v", err)
	}
	_ = unauthDrafts.Body.Close()
	if unauthDrafts.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth GET /api/v1/drafts status = %d, want 401", unauthDrafts.StatusCode)
	}

	// 2. Authenticated Streamable HTTP MCP client runs 5-step flow
	httpClient := &http.Client{
		Transport: bearerRoundTripper{token: token},
	}
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "auth-http-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &sdkmcp.StreamableClientTransport{
		Endpoint:   ts.URL + "/mcp",
		HTTPClient: httpClient,
	}, nil)
	if err != nil {
		t.Fatalf("authenticated MCP Connect: %v", err)
	}
	defer session.Close()

	callJSON := func(tool string, args map[string]any, dst any) {
		t.Helper()
		res, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("CallTool %s: %v", tool, err)
		}
		if res.IsError || len(res.Content) == 0 {
			t.Fatalf("CallTool %s error/empty: %+v", tool, res)
		}
		tc := res.Content[0].(*sdkmcp.TextContent)
		if err := json.Unmarshal([]byte(tc.Text), dst); err != nil {
			t.Fatalf("unmarshal %s output: %v", tool, err)
		}
	}

	var statsOut service.VoiceStatsOutput
	callJSON("get_voice_stats", map[string]any{"period": "week"}, &statsOut)
	if statsOut.SessionCount != 1 {
		t.Fatalf("unexpected voice stats: %+v", statsOut)
	}

	var searchOut service.SearchMemoriesOutput
	callJSON("search_memories", map[string]any{"query": "报价方案"}, &searchOut)
	if searchOut.Total == 0 {
		t.Fatalf("expected search hits")
	}

	var ovOut service.SessionOverview
	callJSON("get_session_overview", map[string]any{"session_id": searchOut.Results[0].SessionID}, &ovOut)
	if ovOut.Title != "商务评审" {
		t.Fatalf("unexpected overview: %+v", ovOut)
	}

	var pageOut service.TranscriptPageOutput
	callJSON("get_transcript_page", map[string]any{"session_id": ovOut.SessionID, "page": 1}, &pageOut)
	if len(pageOut.Entries) != 2 {
		t.Fatalf("unexpected transcript page: %+v", pageOut)
	}

	var editOut service.ProposeEditOutput
	callJSON("propose_edit", map[string]any{
		"session_id": ovOut.SessionID,
		"edit_type":  "rename_speaker",
		"payload":    map[string]any{"speaker_label": "spk_1", "display_name": "张三"},
		"reason":     "自我介绍",
	}, &editOut)
	if editOut.Status != "pending_review" || editOut.DraftID == "" {
		t.Fatalf("unexpected propose_edit output: %+v", editOut)
	}

	// 3. Review draft via HTTP API (/api/v1/drafts -> approve -> conflict on 2nd approve)
	listResp, err := httpClient.Get(ts.URL + "/api/v1/drafts?session_id=sess-http-1&status=pending_review")
	if err != nil {
		t.Fatalf("GET /api/v1/drafts: %v", err)
	}
	listRaw, _ := io.ReadAll(listResp.Body)
	_ = listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/drafts status = %d, want 200; body=%s", listResp.StatusCode, listRaw)
	}
	var listBody struct {
		Drafts []service.EditDraftItem `json:"drafts"`
	}
	if err := json.Unmarshal(listRaw, &listBody); err != nil || len(listBody.Drafts) != 1 {
		t.Fatalf("unexpected drafts list: err=%v body=%s", err, listRaw)
	}

	approveResp, err := httpClient.Post(ts.URL+"/api/v1/drafts/"+editOut.DraftID+"/approve", "application/json", nil)
	if err != nil {
		t.Fatalf("POST approve: %v", err)
	}
	approveRaw, _ := io.ReadAll(approveResp.Body)
	_ = approveResp.Body.Close()
	if approveResp.StatusCode != http.StatusOK {
		t.Fatalf("approve status = %d, want 200; body=%s", approveResp.StatusCode, approveRaw)
	}

	// Second approve returns 409 Conflict
	approveAgain, err := httpClient.Post(ts.URL+"/api/v1/drafts/"+editOut.DraftID+"/approve", "application/json", nil)
	if err != nil {
		t.Fatalf("POST second approve: %v", err)
	}
	_ = approveAgain.Body.Close()
	if approveAgain.StatusCode != http.StatusConflict {
		t.Fatalf("second approve status = %d, want 409", approveAgain.StatusCode)
	}

	// Verify transcript_segments untouched AND projected get_transcript_page now shows 张三
	if afterHash := hashSegments(); beforeHash != afterHash {
		t.Fatalf("transcript_segments mutated after HTTP draft approval")
	}
	var pageAfter service.TranscriptPageOutput
	callJSON("get_transcript_page", map[string]any{"session_id": ovOut.SessionID, "page": 1}, &pageAfter)
	if pageAfter.Entries[1].Speaker != "张三" || pageAfter.Entries[1].SpeakerLabel != "spk_1" {
		t.Fatalf("expected projected speaker 张三 after approval, got %+v", pageAfter.Entries[1])
	}
}
