package mcp

import (
	"encoding/base64"
	json "encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/service"
)

func TestMCPRelistenAudioExcerptEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}

	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	relPath := "archive/2026/12/mcp-relisten.wav"
	absPath := filepath.Join(dataDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	wavBytes := makeMinimalTestWAV(1, 16000, 6000, 0x33)
	if err := os.WriteFile(absPath, wavBytes, 0o600); err != nil {
		t.Fatalf("write wav: %v", err)
	}

	nowStr := time.Now().UTC().Format(time.RFC3339)
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (
			id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at
		) VALUES ('sess-mcp-rel', '合同条款核对', 'meeting', 'desktop_macos', ?, ?, 6000, 'done', ?, ?)
	`, nowStr, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (
			id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout,
			sample_rate_hz, codec, started_at, ended_at, duration_ms,
			sha256, byte_size, storage_path, meta_json, created_at
		) VALUES (
			'asset-mcp-rel', 'sess-mcp-rel', 0, 1, 'primary', 'desktop_macos', 'mono_mixed',
			16000, 'wav', ?, ?, 6000, 'sha-mcp-rel', ?, ?, '{}', ?
		)
	`, nowStr, nowStr, len(wavBytes), relPath, nowStr); err != nil {
		t.Fatalf("seed asset: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES
			('sess-mcp-rel', 'asset-mcp-rel', 0, '[我]', 'mono', 0, 1500, '先确认付款周期。', 0.95, ?),
			('sess-mcp-rel', 'asset-mcp-rel', 1, 'spk_1', 'mono', 1500, 3500, '回款是[Hard Speech]天内完成。', 0.80, ?),
			('sess-mcp-rel', 'asset-mcp-rel', 2, '[我]', 'mono', 3500, 5000, '好的没问题。', 0.96, ?)
	`, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("seed segments: %v", err)
	}

	var gotOggMagic string
	mockGateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []struct {
				Content any `json:"content"`
			} `json:"messages"`
		}
		_ = json.UnmarshalRead(r.Body, &payload)
		if len(payload.Messages) >= 2 {
			if parts, ok := payload.Messages[1].Content.([]any); ok {
				for _, p := range parts {
					m, _ := p.(map[string]any)
					if m["type"] == "input_audio" {
						ia, _ := m["input_audio"].(map[string]any)
						b64, _ := ia["data"].(string)
						if raw, err := base64.StdEncoding.DecodeString(b64); err == nil && len(raw) >= 4 {
							gotOggMagic = string(raw[:4])
						}
					}
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "gemini-2.5-flash",
			"usage": {"prompt_tokens": 420, "completion_tokens": 60, "prompt_tokens_details": {"audio_tokens": 120}},
			"choices": [{"message": {"content": "{\"excerpt_transcript\":\"回款是三十天内完成。\",\"answer\":\"对方明确说是三十天内完成回款。\",\"confidence\":\"high\",\"notes\":\"人声清晰。\"}"}}]
		}`))
	}))
	defer mockGateway.Close()

	llmClient, err := provider.NewOpenAICompatLLM(provider.OpenAICompatLLMConfig{
		BaseURL: mockGateway.URL,
		APIKey:  "dummy-key",
		Model:   "gemini-2.5-flash",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM: %v", err)
	}

	svc, err := service.New(store, stubEmbedder{},
		service.WithDataDir(dataDir),
		service.WithFFmpegBin("ffmpeg"),
		service.WithLLM(llmClient, llmClient),
	)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	httpSrv := httptest.NewServer(NewStreamableHTTPHandler(svc, logger))
	defer httpSrv.Close()

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &sdkmcp.StreamableClientTransport{Endpoint: httpSrv.URL}, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer session.Close()

	// 1. >60s rejected.
	overRes, overErr := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "relisten_audio_excerpt",
		Arguments: map[string]any{
			"session_id": "sess-mcp-rel",
			"start_ms":   0,
			"end_ms":     60001,
			"question":   "超过60秒",
		},
	})
	if overErr == nil && (overRes == nil || !overRes.IsError) {
		t.Fatalf("expected >60s to fail, got res=%+v", overRes)
	}

	// 2. Normal relisten succeeds with OggS payload and preserves transcript read-only.
	okRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "relisten_audio_excerpt",
		Arguments: map[string]any{
			"session_id": "sess-mcp-rel",
			"start_ms":   1500,
			"end_ms":     3500,
			"question":   "回款周期是几天？",
		},
	})
	if err != nil {
		t.Fatalf("CallTool relisten_audio_excerpt: %v", err)
	}
	out := decodeToolJSON[service.RelistenAudioExcerptOutput](t, okRes)
	if gotOggMagic != "OggS" {
		t.Fatalf("expected OggS magic sent to multimodal gateway, got %q", gotOggMagic)
	}
	if out.ExcerptTranscript != "回款是三十天内完成。" || out.Confidence != "high" {
		t.Fatalf("unexpected relisten MCP output: %+v", out)
	}
	segsAfter, err := store.ListTranscriptSegments(ctx, "sess-mcp-rel")
	if err != nil || segsAfter[1].Text != "回款是[Hard Speech]天内完成。" || segsAfter[1].CorrectedText != "" {
		t.Fatalf("MCP relisten must not mutate transcript_segments: err=%v seg=%+v", err, segsAfter[1])
	}

	// 3. Delete audio on disk -> returns structured audio_pruned error (IsError=true, no path leak).
	if err := os.Remove(absPath); err != nil {
		t.Fatalf("remove wav: %v", err)
	}
	prunedRes, prunedErr := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "relisten_audio_excerpt",
		Arguments: map[string]any{
			"session_id": "sess-mcp-rel",
			"start_ms":   1500,
			"end_ms":     3500,
			"question":   "原声删除后复听",
		},
	})
	if prunedErr != nil {
		t.Fatalf("expected structured MCP tool error result, got transport error: %v", prunedErr)
	}
	if prunedRes == nil || !prunedRes.IsError || len(prunedRes.Content) == 0 {
		t.Fatalf("expected IsError=true result for audio_pruned, got %+v", prunedRes)
	}
	tc, ok := prunedRes.Content[0].(*sdkmcp.TextContent)
	if !ok {
		t.Fatalf("expected TextContent, got %T", prunedRes.Content[0])
	}
	if strings.Contains(tc.Text, dataDir) {
		t.Fatalf("MCP error leaked dataDir path: %s", tc.Text)
	}
	var errObj struct {
		ErrorCode string `json:"error_code"`
		Message   string `json:"message"`
	}
	if err := json.Unmarshal([]byte(tc.Text), &errObj); err != nil || errObj.ErrorCode != "audio_pruned" {
		t.Fatalf("expected structured JSON with error_code=audio_pruned, got %q (err=%v)", tc.Text, err)
	}
}
