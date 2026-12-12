package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tiaot33/heard/apps/server/internal/cli"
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

func TestStreamableHTTPMCPAllowsReverseProxiedHostHeader(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()

	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	appSvc, err := service.New(store, ingestSvc, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	const token = "proxy-secret-token"
	handler := NewHandler(ingestSvc, token, 10<<20, logger, WithService(appSvc))
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"proxy-test","version":"1.0"}}}`

	// 1. Authenticated request with reverse-proxied Host header must return 200 OK (not 403 Forbidden).
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(initBody))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Host = "heard.example.com"
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp behind reverse proxy: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reverse-proxied authenticated POST /mcp status = %d, want 200; body=%s", resp.StatusCode, body)
	}

	// 2. Unauthenticated request with reverse-proxied Host header must still return 401 Unauthorized.
	unauthReq, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(initBody))
	if err != nil {
		t.Fatalf("NewRequest unauth: %v", err)
	}
	unauthReq.Host = "heard.example.com"
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	if err != nil {
		t.Fatalf("unauth POST /mcp: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth reverse-proxied POST /mcp status = %d, want 401", unauthResp.StatusCode)
	}
}

func TestDraftHTTPApproveRejectBodyValidationAndLimits(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()

	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-body', 'Body Test', 'desktop_macos', 'zoom', '2026-12-12T09:00:00Z', '2026-12-12T10:00:00Z', 3600000, 'done', '2026-12-12T10:00:00Z', '2026-12-12T10:00:00Z')
	`); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	appSvc, err := service.New(store, ingestSvc, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	draft, err := appSvc.ProposeEditRawPayload(ctx, "s-body", "update_title", []byte(`{"title":"新标题"}`), "测试校验")
	if err != nil {
		t.Fatalf("ProposeEdit: %v", err)
	}

	const token = "draft-body-token"
	handler := NewHandler(ingestSvc, token, 10<<20, logger, WithService(appSvc))
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	client := &http.Client{Transport: bearerRoundTripper{token: token}}

	badCases := []struct {
		name       string
		action     string
		body       string
		wantStatus int
	}{
		{name: "unknown_field", action: "approve", body: `{"unexpected":true}`, wantStatus: http.StatusBadRequest},
		{name: "malformed_json", action: "reject", body: `{not json`, wantStatus: http.StatusBadRequest},
		{name: "null_body", action: "approve", body: `null`, wantStatus: http.StatusBadRequest},
		{name: "array_body", action: "reject", body: `[]`, wantStatus: http.StatusBadRequest},
		{name: "oversized_2MiB", action: "approve", body: `{"k":"` + strings.Repeat("x", 2<<20) + `"}`, wantStatus: http.StatusRequestEntityTooLarge},
	}

	for _, tc := range badCases {
		resp, err := client.Post(ts.URL+"/api/v1/drafts/"+draft.DraftID+"/"+tc.action, "application/json", strings.NewReader(tc.body))
		if err != nil {
			t.Fatalf("%s POST failed: %v", tc.name, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.wantStatus {
			t.Fatalf("%s status = %d, want %d", tc.name, resp.StatusCode, tc.wantStatus)
		}
	}

	// Empty JSON object {} must succeed and approve the still-pending draft.
	okResp, err := client.Post(ts.URL+"/api/v1/drafts/"+draft.DraftID+"/approve", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("valid {} POST failed: %v", err)
	}
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("valid {} approve status = %d, want 200", okResp.StatusCode)
	}
}

func TestConcurrentCLIIngestDoesNotDeleteInFlightServerUpload(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()

	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	serverIngest, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	// 1. Server stages an in-flight upload into archive/.tmp/.
	serverPayload := []byte("RIFF-in-flight-server-upload-payload")
	serverHash := sha256.Sum256(serverPayload)
	staged, err := serverIngest.StageStream(bytes.NewReader(serverPayload), "server.wav")
	if err != nil {
		t.Fatalf("StageStream: %v", err)
	}
	t.Cleanup(staged.Cleanup)

	// 2. Concurrent local `heard ingest --json` CLI runs against the SAME dataDir.
	cliAudioPath := filepath.Join(dataDir, "cli-other.wav")
	cliPayload := []byte("RIFF-cli-concurrent-ingest-payload")
	if err := os.WriteFile(cliAudioPath, cliPayload, 0o600); err != nil {
		t.Fatalf("write cli audio: %v", err)
	}
	cliHash := sha256.Sum256(cliPayload)
	cliMeta := `{"schema_version":"1.0","source_type":"manual_import","channel_layout":"mono_mixed","codec":"wav","started_at":"2026-12-12T08:00:00Z","duration_ms":2000,"sha256":"` + hex.EncodeToString(cliHash[:]) + `"}`

	var stdout, stderr bytes.Buffer
	err = cli.Run(ctx, []string{"ingest", "--file", cliAudioPath, "--meta", cliMeta, "--json"}, cli.IO{
		Getenv: func(k string) string {
			if k == "HEARD_DATA_DIR" {
				return dataDir
			}
			return ""
		},
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		t.Fatalf("concurrent CLI ingest failed: %v (stderr=%s)", err, stderr.String())
	}

	// 3. Server's staged temp file MUST still exist and finish IngestStaged cleanly!
	if _, err := os.Stat(staged.TempPath); err != nil {
		t.Fatalf("CLI ingest deleted server's in-flight staged file %s: %v", staged.TempPath, err)
	}
	res, err := serverIngest.IngestStaged(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "desktop_macos",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     "2026-12-12T11:00:00Z",
		DurationMs:    new(int64(4000)),
		SHA256:        hex.EncodeToString(serverHash[:]),
	}, staged)
	if err != nil {
		t.Fatalf("server IngestStaged failed after concurrent CLI ingest: %v", err)
	}
	if res.JobID == "" || res.Status != "queued" {
		t.Fatalf("unexpected server ingest result: %+v", res)
	}
}
