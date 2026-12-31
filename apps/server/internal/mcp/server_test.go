package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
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

	// Anchor the 1h fixture at now (not now-2h) so [st, et] always overlaps the
	// current UTC calendar day/week/month, including Monday 00:00-02:00 UTC and
	// midnight rollovers.
	now := time.Now().UTC().Truncate(time.Second)
	st := now.Format(time.RFC3339)
	et := now.Add(time.Hour).Format(time.RFC3339)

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
	`, st, et, st, st); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES
			('sess-mcp-1', '[我]', '我', 800000, 5, 0.4, ?),
			('sess-mcp-1', 'spk_1', '', 1200000, 5, 0.6, ?)
	`, st, st); err != nil {
		t.Fatalf("seed speakers: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES
			('sess-mcp-1', 0, '[我]', 'left', 1000, 5000, '今天我们核对一下最终报价方案和交付排期。', 0.96, ?),
			('sess-mcp-1', 1, 'spk_1', 'right', 6000, 14000, '你好，我是张三，这次报价控制在十二万元以内。', 0.95, ?)
	`, st, st); err != nil {
		t.Fatalf("seed segments: %v", err)
	}
	blob := pipeline.EncodeFloat32Blob([]float32{1, 0, 0, 0})
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
		VALUES ('chunk-mcp-1', 'sess-mcp-1', 0, 1000, 14000, '["[我]","spk_1"]', '[我]: 今天我们核对一下最终报价方案和交付排期。\nspk_1: 你好，我是张三，这次报价控制在十二万元以内。', 'test-emb', 4, ?, ?)
	`, blob, st); err != nil {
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
		"get_pipeline_status",
		"get_session_overview",
		"get_transcript_page",
		"get_voice_stats",
		"list_sessions",
		"list_speakers",
		"manage_hotwords",
		"propose_edit",
		"relisten_audio_excerpt",
		"search_memories",
	}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("registered tools = %v, want %v", names, wantNames)
	}
	for _, roTool := range []string{
		"get_pipeline_status",
		"get_session_overview",
		"get_transcript_page",
		"get_voice_stats",
		"list_sessions",
		"list_speakers",
		"relisten_audio_excerpt",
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

func TestMCPNewToolsStrictSchemaTimezoneAndErrorSanitization(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()

	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	now := time.Now().UTC()
	shLoc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation Asia/Shanghai: %v", err)
	}
	shNow := now.In(shLoc)
	shMidnight := time.Date(shNow.Year(), shNow.Month(), shNow.Day(), 0, 0, 0, 0, shLoc)
	inTodayStart := shMidnight.Add(15 * time.Minute).UTC().Format(time.RFC3339)
	inTodayEnd := shMidnight.Add(45 * time.Minute).UTC().Format(time.RFC3339)
	prevDayStart := shMidnight.Add(-45 * time.Minute).UTC().Format(time.RFC3339)
	prevDayEnd := shMidnight.Add(-15 * time.Minute).UTC().Format(time.RFC3339)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (
			id, title, kind, source_type, source_app, started_at, ended_at, duration_ms, status,
			summary, key_conclusions_json, tags_json, created_at, updated_at
		) VALUES
			('s-today', '跨时区今日复盘', 'media_or_noise', 'desktop_macos', 'feishu', ?, ?, 1800000, 'done',
			 '摘要专有词：量子存储架构蓝图', '["结论专有词：切换至混合冷热分层"]', '["架构"]', ?, ?),
			('s-prev', '跨时区昨日深夜', 'meeting', 'desktop_macos', 'feishu', ?, ?, 1200000, 'done',
			 '昨日会议', '[]', '[]', ?, ?),
			('s-queued', '未完成会话', 'meeting', 'desktop_macos', 'feishu', ?, ?, 3600000, 'queued',
			 '', '[]', '[]', ?, ?);
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('a-q', 's-queued', 'primary', 'desktop_macos', 'dual_me_remote', ?, ?, 3600000, 'sha-q', 100, 'archive/q.ogg', '{}', ?);
		INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
		VALUES
			('spk-me', '我', 1, '本人', ?, ?),
			('spk-li', '李四', 0, '商务对接', ?, ?);
		INSERT INTO session_speakers (session_id, speaker_label, speaker_id, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES
			('s-today', '[我]', 'spk-me', '我', 900000, 4, 0.5, ?),
			('s-today', 'spk_1', 'spk-li', '李四', 900000, 4, 0.5, ?);
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, failed_stage, attempts, max_attempts, last_error, created_at, updated_at)
		VALUES
			('job-run', 's-queued', 'a-q', 'process', 'processing', 'transcribing', '', 1, 3, '', ?, ?),
			('job-fail', 's-queued', 'a-q', 'voiceprint', 'failed', 'failed', 'embedding', 3, 3, 'sqlite error: no such column at /tmp/secret.db', ?, ?);
	`, inTodayStart, inTodayEnd, inTodayEnd, inTodayEnd,
		prevDayStart, prevDayEnd, prevDayEnd, prevDayEnd,
		inTodayStart, inTodayEnd, inTodayEnd, inTodayEnd,
		inTodayStart, inTodayEnd, inTodayEnd,
		inTodayEnd, inTodayEnd, inTodayEnd, inTodayEnd,
		inTodayEnd, inTodayEnd,
		inTodayEnd, inTodayEnd, inTodayEnd, inTodayEnd); err != nil {
		t.Fatalf("seed mcp test data: %v", err)
	}

	svc, err := service.New(store, nil, service.WithRuntimeStatus(func() service.PipelineRuntimeStatus {
		return service.PipelineRuntimeStatus{
			ASRConfigured:    true,
			ASRBackend:       "local_infer",
			LocalInferActive: true,
			LocalInferOnline: true,
			LLMConfigured:    true,
		}
	}))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(NewStreamableHTTPHandler(svc, logger))
	defer ts.Close()

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test-new-tools", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &sdkmcp.StreamableClientTransport{Endpoint: ts.URL}, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer session.Close()

	// 1. Inspect propose_edit strict typed JSON Schema from tools/list.
	toolsRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var proposeSchemaBytes []byte
	for _, tl := range toolsRes.Tools {
		switch tl.Name {
		case "propose_edit":
			proposeSchemaBytes, err = json.Marshal(tl.InputSchema)
			if err != nil {
				t.Fatalf("marshal propose_edit schema: %v", err)
			}
		case "search_memories", "list_sessions":
			rawSchema, mErr := json.Marshal(tl.InputSchema)
			if mErr != nil {
				t.Fatalf("marshal %s schema: %v", tl.Name, mErr)
			}
			s := string(rawSchema)
			if strings.Contains(s, "defaults to UTC") || !strings.Contains(s, "defaults to server timezone") {
				t.Fatalf("%s timezone schema description is stale: %s", tl.Name, s)
			}
		}
	}
	schemaStr := string(proposeSchemaBytes)
	for _, want := range []string{`"rename_speaker"`, `"update_title"`, `"update_summary"`, `"update_kind"`, `"update_tags"`, `"media_or_noise"`, `"additionalProperties":false`, `"allOf"`} {
		if !strings.Contains(schemaStr, want) {
			t.Fatalf("propose_edit InputSchema missing %s: %s", want, schemaStr)
		}
	}

	// 2. list_speakers tool.
	spkRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "list_speakers",
		Arguments: map[string]any{"query": "商务"},
	})
	if err != nil {
		t.Fatalf("call list_speakers: %v", err)
	}
	spkOut := decodeToolJSON[service.ListSpeakersOutput](t, spkRes)
	if spkOut.Total != 1 || len(spkOut.Speakers) != 1 || spkOut.Speakers[0].DisplayName != "李四" {
		t.Fatalf("unexpected list_speakers output: %+v", spkOut)
	}

	// 3. get_pipeline_status tool (including sanitized failed job error summary).
	pipeRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "get_pipeline_status",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("call get_pipeline_status: %v", err)
	}
	pipeOut := decodeToolJSON[service.PipelineStatusOutput](t, pipeRes)
	if pipeOut.Healthy || pipeOut.Jobs.Processing != 1 || pipeOut.Jobs.Failed != 1 || pipeOut.Runtime == nil || !pipeOut.Runtime.LocalInferOnline {
		t.Fatalf("unexpected get_pipeline_status output: %+v", pipeOut)
	}
	if len(pipeOut.RecentFailed) != 1 || strings.Contains(strings.ToLower(pipeOut.RecentFailed[0].ErrorSummary), "sqlite") {
		t.Fatalf("failed job error leaked sqlite details: %+v", pipeOut.RecentFailed)
	}
	if pipeOut.RecentFailed[0].Stage != "embedding" || pipeOut.RecentFailed[0].FailedStage != "embedding" {
		t.Fatalf("expected get_pipeline_status recent_failed to report real failed_stage 'embedding', got %+v", pipeOut.RecentFailed[0])
	}

	// 4. propose_edit schema validation rejects unknown fields & invalid kind before applying.
	badCases := []map[string]any{
		{
			"session_id": "s-today",
			"edit_type":  "update_kind",
			"payload":    map[string]any{"kind": "invalid_kind"},
			"reason":     "bad kind",
		},
		{
			"session_id": "s-today",
			"edit_type":  "update_kind",
			"payload":    map[string]any{"kind": "meeting", "unknown_field": 1},
			"reason":     "unknown field",
		},
		{
			"session_id": "s-today",
			"edit_type":  "update_tags",
			"payload":    map[string]any{"tags": "not-an-array"},
			"reason":     "wrong type",
		},
	}
	for i, args := range badCases {
		res, callErr := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: "propose_edit", Arguments: args})
		if callErr == nil && (res == nil || !res.IsError) {
			t.Fatalf("bad case %d should fail schema validation, got res=%+v", i, res)
		}
	}

	// 5. propose_edit update_kind (rescue media_or_noise -> meeting) & update_tags, then approve.
	kindRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "propose_edit",
		Arguments: map[string]any{
			"session_id": "s-today",
			"edit_type":  "update_kind",
			"payload":    map[string]any{"kind": "meeting"},
			"reason":     "救回误判噪声的正式会议",
		},
	})
	if err != nil {
		t.Fatalf("call propose_edit update_kind: %v", err)
	}
	kindDraft := decodeToolJSON[service.ProposeEditOutput](t, kindRes)
	if _, err := svc.ApproveDraft(ctx, kindDraft.DraftID); err != nil {
		t.Fatalf("ApproveDraft update_kind: %v", err)
	}

	tagsRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "propose_edit",
		Arguments: map[string]any{
			"session_id": "s-today",
			"edit_type":  "update_tags",
			"payload":    map[string]any{"tags": []string{"架构", "存储"}},
			"reason":     "补充存储标签",
		},
	})
	if err != nil {
		t.Fatalf("call propose_edit update_tags: %v", err)
	}
	tagsDraft := decodeToolJSON[service.ProposeEditOutput](t, tagsRes)
	if _, err := svc.ApproveDraft(ctx, tagsDraft.DraftID); err != nil {
		t.Fatalf("ApproveDraft update_tags: %v", err)
	}

	// 6. search_memories finds summary-only and key_conclusions-only keywords on rescued session.
	for _, kw := range []string{"量子存储架构蓝图", "混合冷热分层"} {
		srRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
			Name:      "search_memories",
			Arguments: map[string]any{"query": kw},
		})
		if err != nil {
			t.Fatalf("call search_memories(%q): %v", kw, err)
		}
		srOut := decodeToolJSON[service.SearchMemoriesOutput](t, srRes)
		if srOut.Total != 1 || srOut.Results[0].SessionID != "s-today" {
			t.Fatalf("search_memories(%q) = %+v, want s-today", kw, srOut)
		}
	}

	// 7. get_voice_stats with timezone Asia/Shanghai counts only today's completed session (excludes s-prev & s-queued).
	vsRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "get_voice_stats",
		Arguments: map[string]any{"period": "day", "timezone": "Asia/Shanghai"},
	})
	if err != nil {
		t.Fatalf("call get_voice_stats Asia/Shanghai: %v", err)
	}
	vsOut := decodeToolJSON[service.VoiceStatsOutput](t, vsRes)
	if vsOut.SessionCount != 1 || vsOut.TotalDurationMs != 1800000 || !strings.HasSuffix(vsOut.From, "+08:00") {
		t.Fatalf("unexpected Asia/Shanghai voice stats: %+v", vsOut)
	}

	// 8. MCP SQL/DB error sanitization: drop a required table to force a real SQLite error and verify zero SQL/sqlite leakage.
	if _, err := store.Writer().ExecContext(ctx, `DROP TABLE speakers`); err != nil {
		t.Fatalf("drop speakers table for error sanitization test: %v", err)
	}
	errRes, errCall := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "list_speakers",
		Arguments: map[string]any{},
	})
	var errText string
	if errCall != nil {
		errText = errCall.Error()
	} else if errRes != nil && errRes.IsError && len(errRes.Content) > 0 {
		if tc, ok := errRes.Content[0].(*sdkmcp.TextContent); ok {
			errText = tc.Text
		}
	}
	if errText == "" {
		t.Fatalf("expected sanitized MCP error after dropping speakers table, got res=%+v err=%v", errRes, errCall)
	}
	lowerErr := strings.ToLower(errText)
	for _, forbidden := range []string{"sqlite", "no such table", "select ", "speakers", dataDir} {
		if strings.Contains(lowerErr, strings.ToLower(forbidden)) {
			t.Fatalf("MCP error leaked internal detail %q: %q", forbidden, errText)
		}
	}
}

func TestMCPGetTranscriptPageDoesNotLeakRawSources(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "mcp-raw-guard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	nowStr := db.FormatTimestamp(time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC))
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES ('s-mcp-raw', 'MCP防泄漏验证', 'meeting', 'desktop_macos', ?, ?, 6000, 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO raw_transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, words_json, created_at)
			VALUES ('s-mcp-raw', 'a-1', 0, 'spk_0', 'right', 0, 6000, '原始整句不应泄漏进MCP响应体', 0.9, '', ?)
		`, nowStr)
		if err != nil {
			return err
		}
		rawID, _ := res.LastInsertId()
		_, err = tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, source_raw_id, refinement_kind, manual_edited, created_at)
			VALUES
				('s-mcp-raw', 'a-1', 0, 'spk_0', 'right', 0, 3000, '拆分前半句', '', 0.9, ?, 'split', 0, ?),
				('s-mcp-raw', 'a-1', 1, 'spk_1', 'right', 3000, 6000, '拆分后半句', '', 0.9, ?, 'split', 0, ?)
		`, rawID, nowStr, rawID, nowStr)
		return err
	}); err != nil {
		t.Fatalf("seed s-mcp-raw: %v", err)
	}

	svc, err := service.New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	ts := httptest.NewServer(NewStreamableHTTPHandler(svc, nil))
	t.Cleanup(ts.Close)

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &sdkmcp.StreamableClientTransport{Endpoint: ts.URL}, nil)
	if err != nil {
		t.Fatalf("connect MCP: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	listRes, err := session.ListTools(ctx, &sdkmcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var transcriptTool *sdkmcp.Tool
	for _, tool := range listRes.Tools {
		if tool.Name == "get_transcript_page" {
			transcriptTool = tool
			break
		}
	}
	if transcriptTool == nil {
		t.Fatal("get_transcript_page tool not found")
	}
	inSchemaBytes, _ := json.Marshal(transcriptTool.InputSchema)
	if strings.Contains(string(inSchemaBytes), "include_raw_sources") {
		t.Fatalf("get_transcript_page InputSchema leaked include_raw_sources: %s", string(inSchemaBytes))
	}
	outSchemaBytes, _ := json.Marshal(transcriptTool.OutputSchema)
	if strings.Contains(string(outSchemaBytes), "raw_sources") || strings.Contains(string(outSchemaBytes), "transcript_version") {
		t.Fatalf("get_transcript_page OutputSchema leaked HTTP-only field: %s", string(outSchemaBytes))
	}

	pageRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "get_transcript_page",
		Arguments: map[string]any{"session_id": "s-mcp-raw", "page": 1},
	})
	if err != nil {
		t.Fatalf("call get_transcript_page: %v", err)
	}
	for _, c := range pageRes.Content {
		if tc, ok := c.(*sdkmcp.TextContent); ok {
			if strings.Contains(tc.Text, "raw_sources") || strings.Contains(tc.Text, "transcript_version") || strings.Contains(tc.Text, "原始整句不应泄漏进MCP响应体") {
				t.Fatalf("MCP get_transcript_page response leaked HTTP-only field: %s", tc.Text)
			}
		}
	}
	pageOut := decodeToolJSON[service.TranscriptPageOutput](t, pageRes)
	if len(pageOut.Entries) != 2 || pageOut.Entries[0].Channel != "right" || pageOut.Entries[0].RefinementKind != "split" || pageOut.Entries[0].SourceRawID <= 0 || len(pageOut.RawSources) != 0 {
		t.Fatalf("unexpected MCP transcript page output: %+v", pageOut)
	}
}
