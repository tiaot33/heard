package service

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	json "encoding/json/v2"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

func makeSineWAV(sampleRate int, durationMs int, freqHz float64) []byte {
	numSamples := max(1, sampleRate*durationMs/1000)
	dataSize := uint32(numSamples * 2)
	buf := new(bytes.Buffer)
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36)+dataSize)
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(buf, binary.LittleEndian, uint32(sampleRate*2))
	_ = binary.Write(buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(buf, binary.LittleEndian, dataSize)
	for i := range numSamples {
		v := int16(12000 * math.Sin(2*math.Pi*freqHz*float64(i)/float64(sampleRate)))
		_ = binary.Write(buf, binary.LittleEndian, v)
	}
	return buf.Bytes()
}

func TestRelistenAudioExcerptGuardrailsOggOpusAndReadOnly(t *testing.T) {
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

	// Write a 12-second real WAV archive file (representing a VAD-sliced raw recording).
	relPath := "archive/2026/12/relisten-src.wav"
	absPath := filepath.Join(dataDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	wavBytes := makeSineWAV(16000, 12000, 440)
	if err := os.WriteFile(absPath, wavBytes, 0o600); err != nil {
		t.Fatalf("write wav: %v", err)
	}

	startStr := "2026-12-26T08:00:00Z"
	endStr := "2026-12-26T08:00:08Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (
			id, title, kind, source_type, source_app, started_at, ended_at, duration_ms,
			status, summary, created_at, updated_at
		) VALUES (
			'sess-rel-1', '报价核对会议', 'meeting', 'desktop_macos', 'tencent_meeting',
			?, ?, 8000, 'done', '原摘要', ?, ?
		)
	`, startStr, endStr, endStr, endStr); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	// Episode occupies [3000ms, 11000ms) inside the 12s raw file -> tests source_offset_ms conversion!
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (
			id, session_id, chunk_index, is_final_chunk, role, source_type, source_app,
			channel_layout, sample_rate_hz, codec, started_at, ended_at, duration_ms,
			sha256, byte_size, storage_path, original_filename, meta_json,
			source_offset_ms, source_end_ms, created_at
		) VALUES (
			'asset-rel-1', 'sess-rel-1', 0, 1, 'primary', 'desktop_macos', 'tencent_meeting',
			'mono_mixed', 16000, 'wav', ?, ?, 8000,
			'sha-rel-1', ?, ?, 'relisten-src.wav', '{}',
			3000, 11000, ?
		)
	`, startStr, endStr, len(wavBytes), relPath, endStr); err != nil {
		t.Fatalf("seed asset: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES
			('sess-rel-1', '[我]', '我', 4000, 4, 0.5, ?),
			('sess-rel-1', 'spk_1', '李四', 4000, 4, 0.5, ?)
	`, endStr, endStr); err != nil {
		t.Fatalf("seed speakers: %v", err)
	}

	// Seed 9 segments so ±3 context sentences around segment seq=4 are clearly verifiable.
	segsSeed := []struct {
		seq   int
		spk   string
		start int64
		end   int64
		text  string
	}{
		{0, "[我]", 0, 800, "前文第0句不该进3句窗口"},
		{1, "spk_1", 800, 1600, "前文第1句"},
		{2, "[我]", 1600, 2400, "前文第2句"},
		{3, "spk_1", 2400, 3200, "前文第3句"},
		{4, "spk_1", 3200, 4800, "这次预算大概是[Hard Speech]万左右"},
		{5, "[我]", 4800, 5600, "后文第1句"},
		{6, "spk_1", 5600, 6400, "后文第2句"},
		{7, "[我]", 6400, 7200, "后文第3句"},
		{8, "spk_1", 7200, 8000, "后文第4句不该进3句窗口"},
	}
	for _, sg := range segsSeed {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES ('sess-rel-1', 'asset-rel-1', ?, ?, 'mono', ?, ?, ?, 0.9, ?)
		`, sg.seq, sg.spk, sg.start, sg.end, sg.text, endStr); err != nil {
			t.Fatalf("seed seg %d: %v", sg.seq, err)
		}
	}

	var (
		llmHits        atomic.Int32
		capturedFormat string
		capturedMagic  string
		capturedPrompt string
	)
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		llmHits.Add(1)
		var payload struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		if err := json.UnmarshalRead(r.Body, &payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(payload.Messages) >= 2 {
			if parts, ok := payload.Messages[1].Content.([]any); ok {
				for _, rawPart := range parts {
					m, _ := rawPart.(map[string]any)
					switch m["type"] {
					case "text":
						capturedPrompt, _ = m["text"].(string)
					case "input_audio":
						ia, _ := m["input_audio"].(map[string]any)
						capturedFormat, _ = ia["format"].(string)
						b64, _ := ia["data"].(string)
						decoded, err := base64.StdEncoding.DecodeString(b64)
						if err == nil && len(decoded) >= 4 {
							capturedMagic = string(decoded[:4])
						}
					}
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "gemini-2.5-flash",
			"usage": {
				"prompt_tokens": 900,
				"completion_tokens": 120,
				"prompt_tokens_details": {"audio_tokens": 300}
			},
			"choices": [{
				"message": {
					"content": "{\"excerpt_transcript\":\"这次预算大概是十五万左右\",\"answer\":\"原声中李四说预算大概是十五万左右。\",\"confidence\":\"high\",\"notes\":\"原声清晰，ASR将十五万误标为[Hard Speech]。\"}"
				}
			}]
		}`))
	}))
	defer mockServer.Close()

	llmClient, err := provider.NewOpenAICompatLLM(provider.OpenAICompatLLMConfig{
		BaseURL: mockServer.URL,
		APIKey:  "dummy-key",
		Model:   "gemini-2.5-flash",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM: %v", err)
	}

	svc, err := New(store, nil,
		WithDataDir(dataDir),
		WithFFmpegBin("ffmpeg"),
		WithLLM(llmClient, llmClient),
	)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	// 1. Guardrail: >60s rejected, start_ms >= end_ms rejected, negative start_ms rejected.
	for _, bad := range []RelistenAudioExcerptInput{
		{SessionID: "sess-rel-1", StartMs: 0, EndMs: 60001, Question: "超60秒"},
		{SessionID: "sess-rel-1", StartMs: 3000, EndMs: 3000, Question: "起止相等"},
		{SessionID: "sess-rel-1", StartMs: 4000, EndMs: 3000, Question: "起点大于终点"},
		{SessionID: "sess-rel-1", StartMs: -1, EndMs: 2000, Question: "负数起点"},
		{SessionID: "sess-rel-1", StartMs: 0, EndMs: 2000, Question: "   "},
	} {
		_, err := svc.RelistenAudioExcerpt(ctx, bad)
		var valErr *ValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("expected ValidationError for %+v, got %v", bad, err)
		}
	}
	if llmHits.Load() != 0 {
		t.Fatalf("validation failures must not invoke LLM, got %d hits", llmHits.Load())
	}

	// 2. Normal relisten: Ogg Opus (OggS) payload + ±3 context sentences + usage_events + DB read-only.
	out, err := svc.RelistenAudioExcerpt(ctx, RelistenAudioExcerptInput{
		SessionID: "sess-rel-1",
		StartMs:   3200,
		EndMs:     4800,
		Question:  "李四说的预算金额具体是多少？",
	})
	if err != nil {
		t.Fatalf("RelistenAudioExcerpt normal: %v", err)
	}
	if llmHits.Load() != 1 {
		t.Fatalf("llmHits = %d, want 1", llmHits.Load())
	}
	if capturedFormat != "ogg" || capturedMagic != "OggS" {
		t.Fatalf("expected Ogg Opus payload (format=ogg, magic=OggS), got format=%q magic=%q", capturedFormat, capturedMagic)
	}
	for _, want := range []string{"前文第1句", "前文第2句", "前文第3句", "后文第1句", "后文第2句", "后文第3句", "李四说的预算金额具体是多少"} {
		if !strings.Contains(capturedPrompt, want) {
			t.Fatalf("prompt missing expected context %q:\n%s", want, capturedPrompt)
		}
	}
	for _, unwanted := range []string{"前文第0句不该进3句窗口", "后文第4句不该进3句窗口"} {
		if strings.Contains(capturedPrompt, unwanted) {
			t.Fatalf("prompt included out-of-window context %q:\n%s", unwanted, capturedPrompt)
		}
	}
	if out.ExcerptTranscript != "这次预算大概是十五万左右" || out.Confidence != "high" || out.AudioDurationMs != 1600 {
		t.Fatalf("unexpected relisten output: %+v", out)
	}

	// Verify DB transcript_segments is 100% untouched!
	segsAfter, err := store.ListTranscriptSegments(ctx, "sess-rel-1")
	if err != nil {
		t.Fatalf("ListTranscriptSegments: %v", err)
	}
	if segsAfter[4].Text != "这次预算大概是[Hard Speech]万左右" || segsAfter[4].CorrectedText != "" {
		t.Fatalf("relisten mutated transcript segment! got text=%q corrected=%q", segsAfter[4].Text, segsAfter[4].CorrectedText)
	}

	// Verify usage_events recorded stage='relisten' with audio_duration_ms and tokens.
	byStage, err := store.AggregateUsageByStage(ctx, "", "")
	if err != nil {
		t.Fatalf("AggregateUsageByStage: %v", err)
	}
	foundRelisten := false
	for _, row := range byStage {
		if row.Stage == db.UsageStageRelisten && row.Calls == 1 && row.AudioDurationMs == 1600 && row.AudioInputTokens == 300 && row.InputTokens == 600 && row.OutputTokens == 120 {
			foundRelisten = true
		}
	}
	if !foundRelisten {
		t.Fatalf("expected usage_events row for stage=relisten, got %+v", byStage)
	}

	// 3. Budget circuit breaker blocks relisten before invoking LLM.
	if _, err := svc.UpdateUsageBudget(ctx, UpdateUsageBudgetRequest{DailyCostLimitUSD: 0.00001}); err != nil {
		t.Fatalf("UpdateUsageBudget: %v", err)
	}
	_, err = svc.RelistenAudioExcerpt(ctx, RelistenAudioExcerptInput{
		SessionID: "sess-rel-1",
		StartMs:   3200,
		EndMs:     4800,
		Question:  "预算超限测试",
	})
	var coded *CodedError
	if !errors.As(err, &coded) || coded.Code != ErrCodeBudgetExceeded {
		t.Fatalf("expected budget_exceeded CodedError, got %v", err)
	}
	if llmHits.Load() != 1 {
		t.Fatalf("budget exceeded must not invoke LLM, hits=%d", llmHits.Load())
	}
	// Clear budget limit for subsequent tests.
	if _, err := svc.UpdateUsageBudget(ctx, UpdateUsageBudgetRequest{}); err != nil {
		t.Fatalf("clear budget: %v", err)
	}

	// 4. Unconfigured multimodal relisten LLM returns structured relisten_unconfigured error.
	svc.UpdateLLM(llmClient, nil)
	_, err = svc.RelistenAudioExcerpt(ctx, RelistenAudioExcerptInput{
		SessionID: "sess-rel-1",
		StartMs:   3200,
		EndMs:     4800,
		Question:  "未配置模型测试",
	})
	if !errors.As(err, &coded) || coded.Code != ErrCodeRelistenUnconfigured {
		t.Fatalf("expected relisten_unconfigured CodedError, got %v", err)
	}
	svc.UpdateLLM(llmClient, llmClient)

	// 5. Missing file on disk (out-of-band delete) returns structured audio_pruned (not 500).
	if err := os.Remove(absPath); err != nil {
		t.Fatalf("remove archive file: %v", err)
	}
	_, err = svc.RelistenAudioExcerpt(ctx, RelistenAudioExcerptInput{
		SessionID: "sess-rel-1",
		StartMs:   3200,
		EndMs:     4800,
		Question:  "磁盘缺失测试",
	})
	if !errors.As(err, &coded) || coded.Code != ErrCodeAudioPruned || !errors.Is(err, ErrGone) {
		t.Fatalf("expected audio_pruned CodedError on missing file, got %v", err)
	}

	// 6. PruneSessionsAudioWithUnlink marks session pruned & unlinks disk -> returns structured audio_pruned.
	relPath2 := "archive/2026/12/relisten-pruned.wav"
	absPath2 := filepath.Join(dataDir, filepath.FromSlash(relPath2))
	if err := os.WriteFile(absPath2, wavBytes, 0o600); err != nil {
		t.Fatalf("write wav2: %v", err)
	}
	oldTime := time.Now().UTC().AddDate(0, 0, -40).Format(time.RFC3339)
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (
			id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at
		) VALUES ('sess-rel-pruned', '旧噪声', 'media_or_noise', 'manual_import', ?, ?, 8000, 'done', ?, ?)
	`, oldTime, oldTime, oldTime, oldTime); err != nil {
		t.Fatalf("seed pruned session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (
			id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout,
			started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at
		) VALUES ('asset-rel-pruned', 'sess-rel-pruned', 0, 1, 'primary', 'manual_import', 'mono_mixed', ?, ?, 8000, 'sha-rel-pruned', ?, ?, '{}', ?)
	`, oldTime, oldTime, len(wavBytes), relPath2, oldTime); err != nil {
		t.Fatalf("seed pruned asset: %v", err)
	}

	cutoff := time.Now().UTC().AddDate(0, 0, -1)
	pruneRes, err := store.PruneSessionsAudioWithUnlink(ctx, []string{"media_or_noise"}, &cutoff, time.Now().UTC(), func(sp string) (bool, int64, error) {
		p := filepath.Join(dataDir, filepath.FromSlash(sp))
		info, stErr := os.Stat(p)
		if stErr != nil {
			return false, 0, stErr
		}
		if rmErr := os.Remove(p); rmErr != nil {
			return false, 0, rmErr
		}
		return true, info.Size(), nil
	})
	if err != nil || pruneRes.SessionsPruned != 1 {
		t.Fatalf("PruneSessionsAudioWithUnlink: res=%+v err=%v", pruneRes, err)
	}

	_, err = svc.RelistenAudioExcerpt(ctx, RelistenAudioExcerptInput{
		SessionID: "sess-rel-pruned",
		StartMs:   0,
		EndMs:     2000,
		Question:  "已清理原声测试",
	})
	if !errors.As(err, &coded) || coded.Code != ErrCodeAudioPruned {
		t.Fatalf("expected audio_pruned CodedError after PruneSessionsAudioWithUnlink, got %v", err)
	}
}

func TestRelistenAudioExcerptCrossChunkStitch(t *testing.T) {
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

	chunk0Rel := "archive/2026/12/chunk-0.wav"
	chunk1Rel := "archive/2026/12/chunk-1.wav"
	chunk0Abs := filepath.Join(dataDir, filepath.FromSlash(chunk0Rel))
	chunk1Abs := filepath.Join(dataDir, filepath.FromSlash(chunk1Rel))
	if err := os.MkdirAll(filepath.Dir(chunk0Abs), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	wav0 := makeSineWAV(16000, 4000, 330)
	wav1 := makeSineWAV(16000, 4000, 660)
	if err := os.WriteFile(chunk0Abs, wav0, 0o600); err != nil {
		t.Fatalf("write chunk0: %v", err)
	}
	if err := os.WriteFile(chunk1Abs, wav1, 0o600); err != nil {
		t.Fatalf("write chunk1: %v", err)
	}

	t0 := "2026-12-26T10:00:00Z"
	t1 := "2026-12-26T10:00:04Z"
	t2 := "2026-12-26T10:00:08Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (
			id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at
		) VALUES ('sess-multi', '多切片会议', 'meeting', 'desktop_macos', ?, ?, 8000, 'done', ?, ?)
	`, t0, t2, t2, t2); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (
			id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout,
			sample_rate_hz, codec, started_at, ended_at, duration_ms,
			sha256, byte_size, storage_path, meta_json, created_at
		) VALUES
			('chunk-0', 'sess-multi', 0, 0, 'primary', 'desktop_macos', 'mono_mixed', 16000, 'wav', ?, ?, 4000, 'sha-c0', ?, ?, '{}', ?),
			('chunk-1', 'sess-multi', 1, 1, 'primary', 'desktop_macos', 'mono_mixed', 16000, 'wav', ?, ?, 4000, 'sha-c1', ?, ?, '{}', ?)
	`, t0, t1, len(wav0), chunk0Rel, t2, t1, t2, len(wav1), chunk1Rel, t2); err != nil {
		t.Fatalf("seed chunks: %v", err)
	}

	var gotMagic string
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
							gotMagic = string(raw[:4])
						}
					}
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "gemini-2.5-flash",
			"usage": {"prompt_tokens": 300, "completion_tokens": 50},
			"choices": [{"message": {"content": "{\"excerpt_transcript\":\"跨切片无缝复听内容\",\"answer\":\"已完整核实跨切片原声。\",\"confidence\":\"high\",\"notes\":\"清晰\"}"}}]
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
	svc, err := New(store, nil,
		WithDataDir(dataDir),
		WithFFmpegBin("ffmpeg"),
		WithLLM(llmClient, llmClient),
	)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	// Straddle [2500ms, 5500ms) across chunk-0 [0..4000) and chunk-1 [4000..8000).
	out, err := svc.RelistenAudioExcerpt(ctx, RelistenAudioExcerptInput{
		SessionID: "sess-multi",
		StartMs:   2500,
		EndMs:     5500,
		Question:  "跨切片处的原话是什么？",
	})
	if err != nil {
		t.Fatalf("RelistenAudioExcerpt cross-chunk: %v", err)
	}
	if gotMagic != "OggS" || out.AudioDurationMs != 3000 || out.ExcerptTranscript != "跨切片无缝复听内容" {
		t.Fatalf("unexpected cross-chunk result: magic=%q out=%+v", gotMagic, out)
	}
}

func TestRelistenAudioExcerptOverlappingChunksDedupAndCap(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()

	// Part 1: Planner unit test for exact Codex P2 case:
	// two 60s chunks overlapping by 1s (02:00:00Z + 02:00:59Z), request [0, 60000).
	c0Rel := "archive/2026/12/ov-0.wav"
	c1Rel := "archive/2026/12/ov-1.wav"
	for _, rel := range []string{c0Rel, c1Rel} {
		abs := filepath.Join(dataDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(abs, makeSineWAV(16000, 4000, 440), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	sess60 := db.Session{ID: "sess-ov-60", StartedAt: "2026-12-28T02:00:00Z"}
	assets60 := []db.AudioAsset{
		{ID: "a-0", SessionID: "sess-ov-60", ChunkIndex: 0, StartedAt: "2026-12-28T02:00:00Z", DurationMs: 60000, StoragePath: c0Rel},
		{ID: "a-1", SessionID: "sess-ov-60", ChunkIndex: 1, StartedAt: "2026-12-28T02:00:59Z", DurationMs: 60000, StoragePath: c1Rel},
	}
	plans60, err := planRelistenAudioSlices(sess60, assets60, map[string]bool{}, dataDir, 0, 60000)
	if err != nil {
		t.Fatalf("planRelistenAudioSlices(0..60000): %v", err)
	}
	var total60 int64
	for _, p := range plans60 {
		total60 += p.fileEndMs - p.fileStartMs
	}
	if len(plans60) != 1 || total60 != 60000 {
		t.Fatalf("expected 1 deduplicated slice totaling 60000ms (never 61000ms), got %d slices totaling %dms: %+v", len(plans60), total60, plans60)
	}

	// Part 2: End-to-end with real ffmpeg across two 4s chunks overlapping by 1s ([0..4000) and [3000..7000)).
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}

	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	wav0 := makeSineWAV(16000, 4000, 330)
	wav1 := makeSineWAV(16000, 4000, 660)
	_ = os.WriteFile(filepath.Join(dataDir, filepath.FromSlash(c0Rel)), wav0, 0o600)
	_ = os.WriteFile(filepath.Join(dataDir, filepath.FromSlash(c1Rel)), wav1, 0o600)

	t0 := "2026-12-28T02:00:00Z"
	t1 := "2026-12-28T02:00:03Z"
	t2 := "2026-12-28T02:00:07Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (
			id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at
		) VALUES ('sess-ov-e2e', '重叠切片会议', 'meeting', 'desktop_macos', ?, ?, 7000, 'done', ?, ?)
	`, t0, t2, t2, t2); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (
			id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout,
			sample_rate_hz, codec, started_at, ended_at, duration_ms,
			sha256, byte_size, storage_path, meta_json, created_at
		) VALUES
			('ov-0', 'sess-ov-e2e', 0, 0, 'primary', 'desktop_macos', 'mono_mixed', 16000, 'wav', ?, '2026-12-28T02:00:04Z', 4000, 'sha-ov0', ?, ?, '{}', ?),
			('ov-1', 'sess-ov-e2e', 1, 1, 'primary', 'desktop_macos', 'mono_mixed', 16000, 'wav', ?, ?, 4000, 'sha-ov1', ?, ?, '{}', ?)
	`, t0, len(wav0), c0Rel, t2, t1, t2, len(wav1), c1Rel, t2); err != nil {
		t.Fatalf("seed overlapping chunks: %v", err)
	}

	mockGateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "gemini-2.5-flash",
			"usage": {"prompt_tokens": 200, "completion_tokens": 40},
			"choices": [{"message": {"content": "{\"excerpt_transcript\":\"去重后无重复拼接\",\"answer\":\"准确核实。\",\"confidence\":\"high\",\"notes\":\"清晰\"}"}}]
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
	svc, err := New(store, nil, WithDataDir(dataDir), WithFFmpegBin("ffmpeg"), WithLLM(llmClient, llmClient))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	// Request [1000, 6000) across overlapping [0..4000) and [3000..7000):
	// must deduplicate [3000..4000) so actual audio_duration_ms is 5000ms (NOT 6000ms).
	out, err := svc.RelistenAudioExcerpt(ctx, RelistenAudioExcerptInput{
		SessionID: "sess-ov-e2e",
		StartMs:   1000,
		EndMs:     6000,
		Question:  "重叠区间是否去重？",
	})
	if err != nil {
		t.Fatalf("RelistenAudioExcerpt overlapping: %v", err)
	}
	if out.AudioDurationMs != 5000 {
		t.Fatalf("AudioDurationMs = %d, want 5000 (overlap must be deduplicated)", out.AudioDurationMs)
	}
}
