package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/pipeline"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/service"
)

type stubEmbedder struct{}

func (stubEmbedder) Embed(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
	return provider.EmbeddingResult{
		Model:   "test-emb",
		Dim:     4,
		Vectors: [][]float32{{1, 0, 0, 0}},
	}, nil
}

type mcpFixture struct {
	svc        *service.Service
	jobID      string
	secretPath string
	secretHash string
}

func setupMCPFixture(t *testing.T) mcpFixture {
	t.Helper()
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
		INSERT INTO sessions (
			id, title, source_type, source_app, started_at, ended_at, duration_ms, status,
			summary, key_conclusions_json, action_items_json, tags_json, stats_json, created_at, updated_at
		) VALUES (
			'sess-mcp-1', '季度报价评审会', 'desktop_macos', 'tencent_meeting', ?, ?, 3600000, 'done',
			'评审了 Q4 硬件与云服务报价方案。', '["确认采用纯 Go 服务端方案"]',
			'[{"task":"发送最终报价单","owner":"spk_1","deadline":"周五"}]',
			'["报价","架构"]',
			'{"total_audio_duration_ms":3600000,"total_spoken_ms":2000000,"self_talk_ms":800000,"self_talk_ratio":0.4,"remote_talk_ms":1200000,"speaker_count":2,"turn_count":10,"segment_count":2}',
			?, ?
		)
	`, st, et, et, et); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES
			('sess-mcp-1', '[我]', '我', 800000, 5, 0.4, ?),
			('sess-mcp-1', 'spk_1', '', 1200000, 5, 0.6, ?)
	`, et, et); err != nil {
		t.Fatalf("seed speakers: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES
			('sess-mcp-1', 0, '[我]', 'left', 1000, 5000, '今天我们核对一下最终报价方案和交付排期。', 0.96, ?),
			('sess-mcp-1', 1, 'spk_1', 'right', 6000, 14000, '你好，我是张三，这次报价控制在十二万元以内。', 0.95, ?)
	`, et, et); err != nil {
		t.Fatalf("seed segments: %v", err)
	}
	blob := pipeline.EncodeFloat32Blob([]float32{1, 0, 0, 0})
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
		VALUES ('chunk-mcp-1', 'sess-mcp-1', 0, 1000, 14000, '["[我]","spk_1"]', '[我]: 今天我们核对一下最终报价方案和交付排期。\nspk_1: 你好，我是张三，这次报价控制在十二万元以内。', 'test-emb', 4, ?, ?)
	`, blob, et); err != nil {
		t.Fatalf("seed chunk: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	audioBytes := []byte("RIFF-mcp-seeded-job-audio")
	audioSum := sha256.Sum256(audioBytes)
	ingestRes, err := ingestSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "manual_import",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     "2026-12-01T08:00:00Z",
		DurationMs:    new(int64(4000)),
		SHA256:        hex.EncodeToString(audioSum[:]),
	}, "seeded.wav", bytes.NewReader(audioBytes))
	if err != nil {
		t.Fatalf("seed ingest job: %v", err)
	}

	secretContent := []byte("TOP-SECRET-SERVER-FILE")
	secretPath := filepath.Join(dataDir, "secret.txt")
	if err := os.WriteFile(secretPath, secretContent, 0o600); err != nil {
		t.Fatalf("write secret file: %v", err)
	}
	secretSum := sha256.Sum256(secretContent)

	svc, err := service.New(store, stubEmbedder{})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	return mcpFixture{
		svc:        svc,
		jobID:      ingestRes.JobID,
		secretPath: secretPath,
		secretHash: hex.EncodeToString(secretSum[:]),
	}
}

func decodeToolJSON[T any](t *testing.T, res *sdkmcp.CallToolResult) T {
	t.Helper()
	if res.IsError {
		t.Fatalf("tool returned error result: %+v", res.Content)
	}
	if len(res.Content) == 0 {
		t.Fatal("tool returned empty content")
	}
	tc, ok := res.Content[0].(*sdkmcp.TextContent)
	if !ok {
		t.Fatalf("expected TextContent, got %T", res.Content[0])
	}
	var out T
	if err := json.Unmarshal([]byte(tc.Text), &out); err != nil {
		t.Fatalf("unmarshal tool output %q: %v", tc.Text, err)
	}
	return out
}

func TestMCPStreamableHTTPAllToolsAndSecurity(t *testing.T) {
	ctx := t.Context()
	fx := setupMCPFixture(t)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(NewStreamableHTTPHandler(fx.svc, logger))
	defer ts.Close()

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test-http-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &sdkmcp.StreamableClientTransport{
		Endpoint: ts.URL,
	}, nil)
	if err != nil {
		t.Fatalf("Streamable HTTP client.Connect: %v", err)
	}
	defer session.Close()

	toolsRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	readOnlyByTool := make(map[string]bool, len(toolsRes.Tools))
	var names []string
	for _, tool := range toolsRes.Tools {
		names = append(names, tool.Name)
		if tool.Annotations != nil {
			readOnlyByTool[tool.Name] = tool.Annotations.ReadOnlyHint
		}
	}
	slices.Sort(names)
	wantNames := []string{
		"add_hotwords",
		"delete_hotwords",
		"get_job_status",
		"get_session_overview",
		"get_transcript_page",
		"get_voice_stats",
		"list_drafts",
		"list_hotwords",
		"list_sessions",
		"propose_edit",
		"search_memories",
	}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("registered tools = %v, want %v", names, wantNames)
	}
	if slices.Contains(names, "ingest_audio") {
		t.Fatal("ingest_audio must not be registered on HTTP MCP")
	}
	for _, roTool := range []string{
		"get_job_status",
		"get_session_overview",
		"get_transcript_page",
		"get_voice_stats",
		"list_drafts",
		"list_hotwords",
		"list_sessions",
		"search_memories",
	} {
		if !readOnlyByTool[roTool] {
			t.Fatalf("tool %q must declare ReadOnlyHint=true", roTool)
		}
	}

	// Verify ingest_audio cannot be called to probe or hash arbitrary local server paths.
	ingestRes, ingestErr := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "ingest_audio",
		Arguments: map[string]any{
			"file_path": fx.secretPath,
			"meta": map[string]any{
				"schema_version": "1.0",
				"source_type":    "manual_import",
				"channel_layout": "mono_mixed",
				"codec":          "wav",
				"started_at":     "2026-12-01T08:00:00Z",
				"sha256":         strings.Repeat("0", 64),
			},
		},
	})
	if ingestErr == nil && (ingestRes == nil || !ingestRes.IsError) {
		t.Fatalf("calling removed ingest_audio must fail, got res=%+v err=%v", ingestRes, ingestErr)
	}
	if ingestErr != nil && strings.Contains(ingestErr.Error(), fx.secretHash) {
		t.Fatalf("ingest_audio error leaked secret hash: %v", ingestErr)
	}
	if ingestRes != nil {
		for _, c := range ingestRes.Content {
			if tc, ok := c.(*sdkmcp.TextContent); ok && strings.Contains(tc.Text, fx.secretHash) {
				t.Fatalf("ingest_audio response leaked secret hash: %s", tc.Text)
			}
		}
	}

	statsRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "get_voice_stats",
		Arguments: map[string]any{"period": "week"},
	})
	if err != nil {
		t.Fatalf("call get_voice_stats: %v", err)
	}
	statsOut := decodeToolJSON[service.VoiceStatsOutput](t, statsRes)
	if statsOut.SessionCount != 1 || statsOut.TotalDurationMs != 3600000 {
		t.Fatalf("unexpected voice stats: %+v", statsOut)
	}

	searchRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "search_memories",
		Arguments: map[string]any{"query": "报价方案", "limit": 5},
	})
	if err != nil {
		t.Fatalf("call search_memories: %v", err)
	}
	searchOut := decodeToolJSON[service.SearchMemoriesOutput](t, searchRes)
	if searchOut.Total == 0 || searchOut.Results[0].SessionID != "sess-mcp-1" || searchOut.Results[0].MatchType != "hybrid" {
		t.Fatalf("unexpected search_memories output: %+v", searchOut)
	}
	sessionID := searchOut.Results[0].SessionID

	ovRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "get_session_overview",
		Arguments: map[string]any{"session_id": sessionID},
	})
	if err != nil {
		t.Fatalf("call get_session_overview: %v", err)
	}
	ovOut := decodeToolJSON[service.SessionOverview](t, ovRes)
	if ovOut.Title != "季度报价评审会" || ovOut.TranscriptTotalPages != 1 {
		t.Fatalf("unexpected overview: %+v", ovOut)
	}

	pageRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "get_transcript_page",
		Arguments: map[string]any{"session_id": sessionID, "page": 1, "page_size": 300},
	})
	if err != nil {
		t.Fatalf("call get_transcript_page: %v", err)
	}
	pageOut := decodeToolJSON[service.TranscriptPageOutput](t, pageRes)
	if len(pageOut.Entries) != 2 || pageOut.Entries[1].SpeakerLabel != "spk_1" {
		t.Fatalf("unexpected transcript page: %+v", pageOut)
	}

	editRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "propose_edit",
		Arguments: map[string]any{
			"session_id": sessionID,
			"edit_type":  "rename_speaker",
			"payload":    map[string]any{"speaker_label": "spk_1", "display_name": "张三"},
			"reason":     "原话中自称张三",
		},
	})
	if err != nil {
		t.Fatalf("call propose_edit: %v", err)
	}
	editOut := decodeToolJSON[service.ProposeEditOutput](t, editRes)
	if editOut.Status != "pending_review" || editOut.DraftID == "" {
		t.Fatalf("unexpected propose_edit output: %+v", editOut)
	}

	edit2Res, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "propose_edit",
		Arguments: map[string]any{
			"session_id": sessionID,
			"edit_type":  "update_title",
			"payload":    map[string]any{"title": "Q4 报价评审终版"},
			"reason":     "标题更清晰",
		},
	})
	if err != nil {
		t.Fatalf("call propose_edit 2: %v", err)
	}
	edit2Out := decodeToolJSON[service.ProposeEditOutput](t, edit2Res)

	// list_drafts: default status = pending_review
	draftsRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "list_drafts",
		Arguments: map[string]any{"session_id": sessionID},
	})
	if err != nil {
		t.Fatalf("call list_drafts: %v", err)
	}
	draftsOut := decodeToolJSON[listDraftsOutput](t, draftsRes)
	if draftsOut.Total != 2 || len(draftsOut.Drafts) != 2 {
		t.Fatalf("list_drafts default = %+v, want 2 pending drafts", draftsOut)
	}

	// list_drafts with limit=1
	limitedRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "list_drafts",
		Arguments: map[string]any{"session_id": sessionID, "limit": 1},
	})
	if err != nil {
		t.Fatalf("call list_drafts limit=1: %v", err)
	}
	limitedOut := decodeToolJSON[listDraftsOutput](t, limitedRes)
	if limitedOut.Total != 1 || len(limitedOut.Drafts) != 1 {
		t.Fatalf("list_drafts limit=1 = %+v, want 1 draft", limitedOut)
	}

	// Approve one draft via service, then verify status filters (default, approved, all).
	if _, err := fx.svc.ApproveDraft(ctx, edit2Out.DraftID); err != nil {
		t.Fatalf("ApproveDraft: %v", err)
	}

	pendingRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "list_drafts",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("call list_drafts pending: %v", err)
	}
	pendingOut := decodeToolJSON[listDraftsOutput](t, pendingRes)
	if pendingOut.Total != 1 || pendingOut.Drafts[0].DraftID != editOut.DraftID {
		t.Fatalf("list_drafts pending = %+v, want only %s", pendingOut, editOut.DraftID)
	}

	approvedRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "list_drafts",
		Arguments: map[string]any{"status": "approved"},
	})
	if err != nil {
		t.Fatalf("call list_drafts approved: %v", err)
	}
	approvedOut := decodeToolJSON[listDraftsOutput](t, approvedRes)
	if approvedOut.Total != 1 || approvedOut.Drafts[0].DraftID != edit2Out.DraftID {
		t.Fatalf("list_drafts approved = %+v, want only %s", approvedOut, edit2Out.DraftID)
	}

	allDraftsRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "list_drafts",
		Arguments: map[string]any{"status": "all"},
	})
	if err != nil {
		t.Fatalf("call list_drafts all: %v", err)
	}
	allDraftsOut := decodeToolJSON[listDraftsOutput](t, allDraftsRes)
	if allDraftsOut.Total != 2 {
		t.Fatalf("list_drafts all = %+v, want 2", allDraftsOut)
	}

	// list_drafts validation errors
	badStatusRes, badStatusErr := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "list_drafts",
		Arguments: map[string]any{"status": "bogus"},
	})
	if badStatusErr == nil && !badStatusRes.IsError {
		t.Fatalf("expected error for invalid list_drafts status, got %+v", badStatusRes)
	}

	badLimitRes, badLimitErr := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "list_drafts",
		Arguments: map[string]any{"limit": -5},
	})
	if badLimitErr == nil && !badLimitRes.IsError {
		t.Fatalf("expected error for negative list_drafts limit, got %+v", badLimitRes)
	}

	listRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "list_sessions",
		Arguments: map[string]any{"limit": 10},
	})
	if err != nil {
		t.Fatalf("call list_sessions: %v", err)
	}
	listOut := decodeToolJSON[service.ListSessionsOutput](t, listRes)
	if len(listOut.Sessions) != 2 {
		t.Fatalf("unexpected list_sessions output: %+v", listOut)
	}

	jobRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "get_job_status",
		Arguments: map[string]any{"job_id": fx.jobID},
	})
	if err != nil {
		t.Fatalf("call get_job_status: %v", err)
	}
	jobOut := decodeToolJSON[service.JobStatusOutput](t, jobRes)
	if jobOut.JobID != fx.jobID || jobOut.Status != "queued" {
		t.Fatalf("unexpected get_job_status output: %+v", jobOut)
	}

	// Hotwords tools: list -> add -> list -> delete -> list + validation
	hwEmptyRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "list_hotwords",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("call list_hotwords empty: %v", err)
	}
	hwEmpty := decodeToolJSON[listHotwordsOutput](t, hwEmptyRes)
	if hwEmpty.Total != 0 || len(hwEmpty.Hotwords) != 0 {
		t.Fatalf("expected empty hotwords, got %+v", hwEmpty)
	}

	hwAddRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "add_hotwords",
		Arguments: map[string]any{"words": []string{"  Deepgram  ", "CoreAudio", "Deepgram", "张三"}},
	})
	if err != nil {
		t.Fatalf("call add_hotwords: %v", err)
	}
	hwAdd := decodeToolJSON[service.AddHotwordsOutput](t, hwAddRes)
	if hwAdd.Added != 3 || hwAdd.Total != 3 {
		t.Fatalf("add_hotwords = %+v, want added=3 total=3", hwAdd)
	}

	hwAddDupRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "add_hotwords",
		Arguments: map[string]any{"words": []string{"CoreAudio", "SQLite"}},
	})
	if err != nil {
		t.Fatalf("call add_hotwords dedup: %v", err)
	}
	hwAddDup := decodeToolJSON[service.AddHotwordsOutput](t, hwAddDupRes)
	if hwAddDup.Added != 1 || hwAddDup.Total != 4 {
		t.Fatalf("add_hotwords dedup = %+v, want added=1 total=4", hwAddDup)
	}

	hwListRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "list_hotwords",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("call list_hotwords populated: %v", err)
	}
	hwList := decodeToolJSON[listHotwordsOutput](t, hwListRes)
	if hwList.Total != 4 {
		t.Fatalf("list_hotwords = %+v, want total=4", hwList)
	}

	hwDelRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "delete_hotwords",
		Arguments: map[string]any{"words": []string{" Deepgram ", "NotPresent"}},
	})
	if err != nil {
		t.Fatalf("call delete_hotwords: %v", err)
	}
	hwDel := decodeToolJSON[service.DeleteHotwordsOutput](t, hwDelRes)
	if hwDel.Deleted != 1 || hwDel.Total != 3 {
		t.Fatalf("delete_hotwords = %+v, want deleted=1 total=3", hwDel)
	}

	hwEmptyAddRes, hwEmptyAddErr := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "add_hotwords",
		Arguments: map[string]any{"words": []string{}},
	})
	if hwEmptyAddErr == nil && !hwEmptyAddRes.IsError {
		t.Fatalf("expected error for empty add_hotwords, got %+v", hwEmptyAddRes)
	}

	hwEmptyDelRes, hwEmptyDelErr := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "delete_hotwords",
		Arguments: map[string]any{"words": []string{}},
	})
	if hwEmptyDelErr == nil && !hwEmptyDelRes.IsError {
		t.Fatalf("expected error for empty delete_hotwords, got %+v", hwEmptyDelRes)
	}
}
