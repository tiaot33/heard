package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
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

func makeMinimalTestWAV(channels uint16, sampleRate uint32, durationMs int, seed byte) []byte {
	bitsPerSample := uint16(16)
	blockAlign := channels * (bitsPerSample / 8)
	byteRate := sampleRate * uint32(blockAlign)
	numSamples := max(1, int(uint64(sampleRate)*uint64(durationMs)/1000))
	dataSize := uint32(numSamples) * uint32(blockAlign)

	buf := new(bytes.Buffer)
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36)+dataSize)
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(buf, binary.LittleEndian, channels)
	_ = binary.Write(buf, binary.LittleEndian, sampleRate)
	_ = binary.Write(buf, binary.LittleEndian, byteRate)
	_ = binary.Write(buf, binary.LittleEndian, blockAlign)
	_ = binary.Write(buf, binary.LittleEndian, bitsPerSample)
	buf.WriteString("data")
	_ = binary.Write(buf, binary.LittleEndian, dataSize)
	payload := bytes.Repeat([]byte{seed, seed ^ 0x55}, int(dataSize)/2+1)
	buf.Write(payload[:dataSize])
	return buf.Bytes()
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
			summary, key_conclusions_json, tags_json, stats_json, created_at, updated_at
		) VALUES (
			'sess-mcp-1', '季度报价评审会', 'desktop_macos', 'tencent_meeting', ?, ?, 3600000, 'done',
			'评审了 Q4 硬件与云服务报价方案。', '["确认采用纯 Go 服务端方案"]',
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
	audioBytes := makeMinimalTestWAV(1, 16000, 100, 0x81)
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
		"get_session_overview",
		"get_transcript_page",
		"get_voice_stats",
		"list_sessions",
		"manage_hotwords",
		"propose_edit",
		"search_memories",
	}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("registered tools = %v, want %v", names, wantNames)
	}
	for _, roTool := range []string{
		"get_session_overview",
		"get_transcript_page",
		"get_voice_stats",
		"list_sessions",
		"search_memories",
	} {
		if !readOnlyByTool[roTool] {
			t.Fatalf("tool %q must declare ReadOnlyHint=true", roTool)
		}
	}
	for _, writeTool := range []string{"propose_edit", "manage_hotwords"} {
		if readOnlyByTool[writeTool] {
			t.Fatalf("write tool %q must not declare ReadOnlyHint=true", writeTool)
		}
	}

	removedCalls := []struct {
		name string
		args map[string]any
	}{
		{"get_job_status", map[string]any{"job_id": fx.jobID}},
		{"list_drafts", map[string]any{}},
		{"list_hotwords", map[string]any{}},
		{"add_hotwords", map[string]any{"words": []string{"Test"}}},
		{"delete_hotwords", map[string]any{"words": []string{"Test"}}},
		{"ingest_audio", map[string]any{
			"file_path": fx.secretPath,
			"meta": map[string]any{
				"schema_version": "1.0",
				"source_type":    "manual_import",
				"channel_layout": "mono_mixed",
				"codec":          "wav",
				"started_at":     "2026-12-01T08:00:00Z",
				"sha256":         strings.Repeat("0", 64),
			},
		}},
	}
	for _, tc := range removedCalls {
		res, callErr := session.CallTool(ctx, &sdkmcp.CallToolParams{
			Name:      tc.name,
			Arguments: tc.args,
		})
		if callErr == nil && (res == nil || !res.IsError) {
			t.Fatalf("calling removed tool %q must fail, got res=%+v err=%v", tc.name, res, callErr)
		}
		if callErr != nil && strings.Contains(callErr.Error(), fx.secretHash) {
			t.Fatalf("%s error leaked secret hash: %v", tc.name, callErr)
		}
		if res != nil {
			for _, c := range res.Content {
				if tcContent, ok := c.(*sdkmcp.TextContent); ok && strings.Contains(tcContent.Text, fx.secretHash) {
					t.Fatalf("%s response leaked secret hash: %s", tc.name, tcContent.Text)
				}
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
	if ovOut.Title != "季度报价评审会" || ovOut.TranscriptTotalPages != 1 || ovOut.PendingDraftsCount != 0 || len(ovOut.PendingDrafts) != 0 {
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
	if len(pageOut.Entries) != 2 || pageOut.Entries[1].SpeakerLabel != "spk_1" || pageOut.StartedAt == "" || pageOut.Entries[0].StartAt == "" || pageOut.Entries[0].EndAt == "" {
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

	todoRes, todoErr := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "propose_edit",
		Arguments: map[string]any{
			"session_id": sessionID,
			"edit_type":  "update_todos",
			"payload":    map[string]any{"action_items": []map[string]any{{"task": "测试"}}},
			"reason":     "旧类型测试",
		},
	})
	if todoErr == nil && (todoRes == nil || !todoRes.IsError) {
		t.Fatalf("expected error for removed update_todos edit_type, got %+v", todoRes)
	}

	dupRes, dupErr := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "propose_edit",
		Arguments: map[string]any{
			"session_id": sessionID,
			"edit_type":  "update_title",
			"payload":    map[string]any{"title": "  Q4 报价评审终版  "},
			"reason":     "重复提交",
		},
	})
	if dupErr == nil && (dupRes == nil || !dupRes.IsError) {
		t.Fatalf("expected error for duplicate pending draft, got %+v", dupRes)
	}

	ovBeforeRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "get_session_overview",
		Arguments: map[string]any{"session_id": sessionID},
	})
	if err != nil {
		t.Fatalf("call get_session_overview with pending drafts: %v", err)
	}
	ovBefore := decodeToolJSON[service.SessionOverview](t, ovBeforeRes)
	if ovBefore.PendingDraftsCount != 2 || len(ovBefore.PendingDrafts) != 2 {
		t.Fatalf("expected 2 inline pending_drafts, got count=%d drafts=%+v", ovBefore.PendingDraftsCount, ovBefore.PendingDrafts)
	}

	if _, err := fx.svc.ApproveDraft(ctx, edit2Out.DraftID); err != nil {
		t.Fatalf("ApproveDraft: %v", err)
	}

	ovAfterOneRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "get_session_overview",
		Arguments: map[string]any{"session_id": sessionID},
	})
	if err != nil {
		t.Fatalf("call get_session_overview after approving one draft: %v", err)
	}
	ovAfterOne := decodeToolJSON[service.SessionOverview](t, ovAfterOneRes)
	if ovAfterOne.Title != "Q4 报价评审终版" || ovAfterOne.PendingDraftsCount != 1 || len(ovAfterOne.PendingDrafts) != 1 || ovAfterOne.PendingDrafts[0].DraftID != editOut.DraftID {
		t.Fatalf("unexpected overview after approving one draft: %+v", ovAfterOne)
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

	hwEmptyRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "manage_hotwords",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("call manage_hotwords empty: %v", err)
	}
	hwEmpty := decodeToolJSON[service.ManageHotwordsOutput](t, hwEmptyRes)
	if hwEmpty.Added != 0 || hwEmpty.Deleted != 0 || hwEmpty.Total != 0 || len(hwEmpty.Hotwords) != 0 {
		t.Fatalf("expected empty hotwords, got %+v", hwEmpty)
	}

	hwAddRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "manage_hotwords",
		Arguments: map[string]any{"add": []string{"  Deepgram  ", "CoreAudio", "Deepgram", "张三"}},
	})
	if err != nil {
		t.Fatalf("call manage_hotwords add: %v", err)
	}
	hwAdd := decodeToolJSON[service.ManageHotwordsOutput](t, hwAddRes)
	if hwAdd.Added != 3 || hwAdd.Deleted != 0 || hwAdd.Total != 3 {
		t.Fatalf("manage_hotwords add = %+v, want added=3 deleted=0 total=3", hwAdd)
	}

	hwDelRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "manage_hotwords",
		Arguments: map[string]any{"delete": []string{" Deepgram ", "NotPresent"}},
	})
	if err != nil {
		t.Fatalf("call manage_hotwords delete: %v", err)
	}
	hwDel := decodeToolJSON[service.ManageHotwordsOutput](t, hwDelRes)
	if hwDel.Added != 0 || hwDel.Deleted != 1 || hwDel.Total != 2 {
		t.Fatalf("manage_hotwords delete = %+v, want added=0 deleted=1 total=2", hwDel)
	}

	hwCombinedRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "manage_hotwords",
		Arguments: map[string]any{
			"add":    []string{"SQLite", "CoreAudio", "  Anker  "},
			"delete": []string{"张三"},
		},
	})
	if err != nil {
		t.Fatalf("call manage_hotwords combined: %v", err)
	}
	hwCombined := decodeToolJSON[service.ManageHotwordsOutput](t, hwCombinedRes)
	if hwCombined.Added != 2 || hwCombined.Deleted != 1 || hwCombined.Total != 3 {
		t.Fatalf("manage_hotwords combined = %+v, want added=2 deleted=1 total=3", hwCombined)
	}

	hwInvalidRes, hwInvalidErr := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "manage_hotwords",
		Arguments: map[string]any{"add": []string{"   "}},
	})
	if hwInvalidErr == nil && (hwInvalidRes == nil || !hwInvalidRes.IsError) {
		t.Fatalf("expected error for invalid manage_hotwords add, got %+v", hwInvalidRes)
	}
}
