package mcp

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/pipeline"
	"github.com/tiaot33/heard/apps/server/internal/service"
)

func TestMCPDuplicateFoldingTools(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "mcp_dedup.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	blob := pipeline.EncodeFloat32Blob([]float32{1, 0, 0, 0})
	for _, r := range []struct {
		id, dupOf, srcType, st, et, text string
	}{
		{"mcp-dual", "", "desktop_macos", "2026-12-14T02:00:00Z", "2026-12-14T02:30:00Z", "探讨混合检索与重复副本折叠协议"},
		{"mcp-dup", "mcp-dual", "offline_bean", "2026-12-14T02:01:00Z", "2026-12-14T02:31:00Z", "探讨混合检索与重复副本折叠协议"},
	} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, duplicate_of_session_id, source_type, started_at, ended_at, duration_ms, status, summary, created_at, updated_at)
			VALUES (?, ?, 'meeting', ?, ?, ?, ?, 1800000, 'done', ?, ?, ?)
		`, r.id, r.id, r.dupOf, r.srcType, r.st, r.et, r.text, r.st, r.et); err != nil {
			t.Fatalf("seed session %s: %v", r.id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES (?, 0, 'spk_0', 'mixed', 1000, 6000, ?, 0.95, ?)
		`, r.id, r.text, r.st); err != nil {
			t.Fatalf("seed segment %s: %v", r.id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
			VALUES (?, ?, 0, 1000, 6000, '["spk_0"]', ?, 'test-emb', 4, ?, ?)
		`, "ch-"+r.id, r.id, r.text, blob, r.st); err != nil {
			t.Fatalf("seed chunk %s: %v", r.id, err)
		}
	}

	svc, err := service.New(store, stubEmbedder{})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	ts := httptest.NewServer(NewStreamableHTTPHandler(svc, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer ts.Close()

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test-dedup-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &sdkmcp.StreamableClientTransport{Endpoint: ts.URL}, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer session.Close()

	// list_sessions default vs include_duplicates.
	res, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "list_sessions",
		Arguments: map[string]any{"date": "2026-12-14", "timezone": "UTC"},
	})
	if err != nil {
		t.Fatalf("list_sessions default: %v", err)
	}
	listDef := decodeToolJSON[service.ListSessionsOutput](t, res)
	if len(listDef.Sessions) != 1 || listDef.HiddenDuplicateCount != 1 {
		t.Fatalf("MCP list_sessions default = %+v", listDef)
	}

	res, err = session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "list_sessions",
		Arguments: map[string]any{"date": "2026-12-14", "timezone": "UTC", "include_duplicates": true},
	})
	if err != nil {
		t.Fatalf("list_sessions include_duplicates: %v", err)
	}
	listAll := decodeToolJSON[service.ListSessionsOutput](t, res)
	if len(listAll.Sessions) != 2 || listAll.HiddenDuplicateCount != 0 {
		t.Fatalf("MCP list_sessions include_duplicates = %+v", listAll)
	}

	// search_memories default vs include_duplicates.
	res, err = session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "search_memories",
		Arguments: map[string]any{"query": "重复副本折叠"},
	})
	if err != nil {
		t.Fatalf("search_memories default: %v", err)
	}
	srDef := decodeToolJSON[service.SearchMemoriesOutput](t, res)
	if srDef.Total != 1 || srDef.HiddenDuplicateCount != 1 {
		t.Fatalf("MCP search_memories default = %+v", srDef)
	}

	res, err = session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "search_memories",
		Arguments: map[string]any{"query": "重复副本折叠", "include_duplicates": true},
	})
	if err != nil {
		t.Fatalf("search_memories include_duplicates: %v", err)
	}
	srAll := decodeToolJSON[service.SearchMemoriesOutput](t, res)
	if srAll.Total != 2 || srAll.HiddenDuplicateCount != 0 {
		t.Fatalf("MCP search_memories include_duplicates = %+v", srAll)
	}

	// get_voice_stats default vs include_duplicates.
	res, err = session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "get_voice_stats",
		Arguments: map[string]any{
			"period": "custom",
			"from":   "2026-12-14T00:00:00Z",
			"to":     "2026-12-14T23:59:59Z",
		},
	})
	if err != nil {
		t.Fatalf("get_voice_stats default: %v", err)
	}
	stDef := decodeToolJSON[service.VoiceStatsOutput](t, res)
	if stDef.SessionCount != 1 || stDef.HiddenDuplicateCount != 1 {
		t.Fatalf("MCP get_voice_stats default = %+v", stDef)
	}

	res, err = session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "get_voice_stats",
		Arguments: map[string]any{
			"period":             "custom",
			"from":               "2026-12-14T00:00:00Z",
			"to":                 "2026-12-14T23:59:59Z",
			"include_duplicates": true,
		},
	})
	if err != nil {
		t.Fatalf("get_voice_stats include_duplicates: %v", err)
	}
	stAll := decodeToolJSON[service.VoiceStatsOutput](t, res)
	if stAll.SessionCount != 2 || stAll.HiddenDuplicateCount != 0 {
		t.Fatalf("MCP get_voice_stats include_duplicates = %+v", stAll)
	}

	// get_session_overview exposes duplicate_sessions on primary and duplicate_of_session_id on child.
	res, err = session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "get_session_overview",
		Arguments: map[string]any{"session_id": "mcp-dual"},
	})
	if err != nil {
		t.Fatalf("get_session_overview primary: %v", err)
	}
	ovPrimary := decodeToolJSON[service.SessionOverview](t, res)
	if len(ovPrimary.DuplicateSessions) != 1 || ovPrimary.DuplicateSessions[0].SessionID != "mcp-dup" {
		t.Fatalf("MCP primary overview duplicate_sessions = %+v", ovPrimary.DuplicateSessions)
	}

	res, err = session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "get_session_overview",
		Arguments: map[string]any{"session_id": "mcp-dup"},
	})
	if err != nil {
		t.Fatalf("get_session_overview dup: %v", err)
	}
	ovDup := decodeToolJSON[service.SessionOverview](t, res)
	if ovDup.DuplicateOfSessionID != "mcp-dual" {
		t.Fatalf("MCP dup overview duplicate_of_session_id = %q, want mcp-dual", ovDup.DuplicateOfSessionID)
	}
}
