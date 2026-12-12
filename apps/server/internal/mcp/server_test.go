package mcp

import (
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

func setupMCPFixture(t *testing.T) (*service.Service, string) {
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
	svc, err := service.New(store, ingestSvc, stubEmbedder{})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	audioPath := filepath.Join(dataDir, "mcp-ingest.wav")
	if err := os.WriteFile(audioPath, []byte("RIFF-mcp-test-audio-bytes"), 0o600); err != nil {
		t.Fatalf("write test audio: %v", err)
	}
	return svc, audioPath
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

func runAll8ToolsFlow(t *testing.T, session *sdkmcp.ClientSession, audioPath string) {
	t.Helper()
	ctx := t.Context()

	toolsRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var names []string
	for _, tool := range toolsRes.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	wantNames := []string{
		"get_job_status",
		"get_session_overview",
		"get_transcript_page",
		"get_voice_stats",
		"ingest_audio",
		"list_sessions",
		"propose_edit",
		"search_memories",
	}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("registered tools = %v, want %v", names, wantNames)
	}

	// Step 1: get_voice_stats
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

	// Step 2: search_memories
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

	// Step 3: get_session_overview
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

	// Step 4: get_transcript_page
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

	// Step 5: propose_edit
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

	// Also verify list_sessions, ingest_audio, get_job_status
	listRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "list_sessions",
		Arguments: map[string]any{"limit": 10},
	})
	if err != nil {
		t.Fatalf("call list_sessions: %v", err)
	}
	listOut := decodeToolJSON[service.ListSessionsOutput](t, listRes)
	if len(listOut.Sessions) != 1 || listOut.Sessions[0].SessionID != sessionID {
		t.Fatalf("unexpected list_sessions output: %+v", listOut)
	}

	rawAudio, err := os.ReadFile(audioPath)
	if err != nil {
		t.Fatalf("read test audio: %v", err)
	}
	sum := sha256.Sum256(rawAudio)
	ingestRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "ingest_audio",
		Arguments: map[string]any{
			"file_path": audioPath,
			"meta": map[string]any{
				"schema_version": "1.0",
				"source_type":    "manual_import",
				"channel_layout": "mono_mixed",
				"codec":          "wav",
				"started_at":     "2026-12-01T08:00:00Z",
				"duration_ms":    4000,
				"sha256":         hex.EncodeToString(sum[:]),
			},
		},
	})
	if err != nil {
		t.Fatalf("call ingest_audio: %v", err)
	}
	ingestOut := decodeToolJSON[service.IngestAudioOutput](t, ingestRes)
	if ingestOut.JobID == "" || ingestOut.Status != "queued" {
		t.Fatalf("unexpected ingest_audio output: %+v", ingestOut)
	}

	jobRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "get_job_status",
		Arguments: map[string]any{"job_id": ingestOut.JobID},
	})
	if err != nil {
		t.Fatalf("call get_job_status: %v", err)
	}
	jobOut := decodeToolJSON[service.JobStatusOutput](t, jobRes)
	if jobOut.JobID != ingestOut.JobID || jobOut.Status != "queued" {
		t.Fatalf("unexpected get_job_status output: %+v", jobOut)
	}
}

func TestMCPStdioPipeAll8ToolsAnd5StepFlow(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	svc, audioPath := setupMCPFixture(t)

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	srvErrCh := make(chan error, 1)
	go func() {
		srvErrCh <- RunIO(ctx, svc, c2sR, s2cW)
	}()

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test-stdio-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &sdkmcp.IOTransport{Reader: s2cR, Writer: c2sW}, nil)
	if err != nil {
		t.Fatalf("stdio client.Connect: %v", err)
	}

	runAll8ToolsFlow(t, session, audioPath)

	_ = session.Close()
	cancel()
	select {
	case <-srvErrCh:
	case <-time.After(3 * time.Second):
		t.Fatal("RunIO did not exit after client closed")
	}
}

func TestMCPStreamableHTTPAll8ToolsAnd5StepFlow(t *testing.T) {
	ctx := t.Context()
	svc, audioPath := setupMCPFixture(t)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(NewStreamableHTTPHandler(svc, logger))
	defer ts.Close()

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test-http-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &sdkmcp.StreamableClientTransport{
		Endpoint: ts.URL,
	}, nil)
	if err != nil {
		t.Fatalf("Streamable HTTP client.Connect: %v", err)
	}
	defer session.Close()

	runAll8ToolsFlow(t, session, audioPath)
}
