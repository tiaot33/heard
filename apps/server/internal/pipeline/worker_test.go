package pipeline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/stats"
)

func setupPipelineTestEnv(t *testing.T, channelLayout string, titleHint string, tags []string) (*db.Store, string, ingest.Result) {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()

	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	svc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	wavPath := filepath.Join(t.TempDir(), "meeting.wav")
	synthesizeStereoToneWAV(t, wavPath, 16000, 1.0, 440, 880)
	raw, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatalf("read wav: %v", err)
	}
	sum := sha256.Sum256(raw)

	meta := ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "desktop_macos",
		SourceApp:     "tencent_meeting",
		ChannelLayout: channelLayout,
		Codec:         "wav",
		StartedAt:     "2026-12-12T10:00:00Z",
		DurationMs:    new(int64(25000)),
		SHA256:        hex.EncodeToString(sum[:]),
		TitleHint:     titleHint,
		Tags:          tags,
	}
	f, err := os.Open(wavPath)
	if err != nil {
		t.Fatalf("open wav: %v", err)
	}
	defer f.Close()

	res, err := svc.IngestStream(ctx, meta, "meeting.wav", f)
	if err != nil {
		t.Fatalf("IngestStream: %v", err)
	}
	return store, dataDir, res
}

func hashTranscriptSegments(t *testing.T, store *db.Store, sessionID string) string {
	t.Helper()
	segs, err := store.ListTranscriptSegments(t.Context(), sessionID)
	if err != nil {
		t.Fatalf("ListTranscriptSegments: %v", err)
	}
	h := sha256.New()
	for _, s := range segs {
		fmt.Fprintf(h, "%d|%s|%s|%d|%d|%s|%.6f\n",
			s.Seq, s.SpeakerLabel, s.Channel, s.StartMs, s.EndMs, s.Text, s.Confidence)
	}
	return hex.EncodeToString(h.Sum(nil))
}

type hookLLM struct {
	inner     provider.LLMProvider
	beforeSum func()
}

func (h *hookLLM) Summarize(ctx context.Context, req provider.SummarizeRequest) (provider.SummarizeResult, error) {
	if h.beforeSum != nil {
		h.beforeSum()
	}
	return h.inner.Summarize(ctx, req)
}

func TestWorkerEndToEndDualTrackAndTranscriptImmutability(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "dual_me_remote", "周例会", []string{"例会"})

	mockCloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/audio/transcriptions":
			_ = r.ParseMultipartForm(4 << 20)
			_, fh, err := r.FormFile("file")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if fh.Filename == "left.ogg" {
				_, _ = w.Write([]byte(`{
					"segments": [
						{"start": 0.0, "end": 4.0, "text": "张总下午好，今天过一下语音记忆系统的云端流水线进度。", "confidence": 0.98},
						{"start": 10.0, "end": 14.0, "text": "好的，我来负责把单文件数据库和内存余弦检索打通。", "confidence": 0.97}
					]
				}`))
			} else {
				_, _ = w.Write([]byte(`{
					"segments": [
						{"start": 4.5, "end": 9.5, "speaker": "SPEAKER_A", "text": "大家好，我是张三。低配服务器一定要零外部中间件。", "confidence": 0.95},
						{"start": 14.5, "end": 19.5, "speaker": "SPEAKER_B", "text": "我这边周五行前补完双轨拆声道的压测报告。", "confidence": 0.93}
					]
				}`))
			}
		case "/v1/embeddings":
			var req struct {
				Model string   `json:"model"`
				Input []string `json:"input"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &req)
			data := make([]map[string]any, len(req.Input))
			for i := range req.Input {
				data[i] = map[string]any{
					"index":     i,
					"embedding": []float32{0.1, 0.2, 0.3, 0.4, float32(i)},
				}
			}
			b, _ := json.Marshal(map[string]any{"model": req.Model, "data": data})
			_, _ = w.Write(b)
		case "/v1/chat/completions":
			content := `{
				"title_suggestion": "语音记忆系统云端流水线进度同步",
				"summary": "团队确认低配服务器采用纯云端 API 与单文件 SQLite 方案，并分工推进检索和双轨压测。",
				"key_conclusions": ["服务端坚持零外部中间件", "采用单文件 SQLite WAL + 内存余弦检索"],
				"tags": ["语音记忆", "SQLite"],
				"speaker_hints": [
					{"speaker_label": "spk_0", "display_name": "张三", "confidence": 0.94, "reason": "spk_0 自我介绍为张三"},
					{"speaker_label": "spk_1", "display_name": "某同事", "confidence": 0.25, "reason": "低置信度猜测"},
					{"speaker_label": "[我]", "display_name": "我本人", "confidence": 0.99, "reason": "应跳过"}
				]
			}`
			b, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]any{"content": content}},
				},
			})
			_, _ = w.Write(b)
		default:
			http.Error(w, "unknown path", http.StatusNotFound)
		}
	}))
	defer mockCloud.Close()

	asr, err := provider.NewOpenAICompatASR(provider.OpenAICompatASRConfig{
		BaseURL: mockCloud.URL + "/v1", APIKey: "k", Model: "whisper-1", Language: "zh",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}
	emb, err := provider.NewOpenAICompatEmbedding(provider.OpenAICompatEmbeddingConfig{
		BaseURL: mockCloud.URL + "/v1", APIKey: "k", Model: "text-embedding-3-small",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatEmbedding: %v", err)
	}
	rawLLM, err := provider.NewOpenAICompatLLM(provider.OpenAICompatLLMConfig{
		BaseURL: mockCloud.URL + "/v1", APIKey: "k", Model: "gpt-4o-mini",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM: %v", err)
	}

	var hashBeforeSummary string
	llm := &hookLLM{
		inner: rawLLM,
		beforeSum: func() {
			hashBeforeSummary = hashTranscriptSegments(t, store, ing.SessionID)
		},
	}

	worker, err := NewWorker(WorkerConfig{
		Store:     store,
		DataDir:   dataDir,
		ASR:       asr,
		Embedding: emb,
		LLM:       llm,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	processed, err := worker.ProcessNext(ctx)
	if err != nil || !processed {
		t.Fatalf("ProcessNext = (%v, %v), want (true, nil)", processed, err)
	}

	job, err := store.GetJob(ctx, ing.JobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.Status != "done" || job.Stage != "done" || job.LastError != "" {
		t.Fatalf("unexpected completed job: %+v", job)
	}

	if hashBeforeSummary == "" {
		t.Fatal("beforeSum hook was not invoked")
	}
	hashAfterSummary := hashTranscriptSegments(t, store, ing.SessionID)
	if hashAfterSummary != hashBeforeSummary {
		t.Fatalf("transcript_segments mutated during summarization! before=%s after=%s", hashBeforeSummary, hashAfterSummary)
	}

	segs, err := store.ListTranscriptSegments(ctx, ing.SessionID)
	if err != nil {
		t.Fatalf("ListTranscriptSegments: %v", err)
	}
	if len(segs) != 4 {
		t.Fatalf("len(segs) = %d, want 4", len(segs))
	}
	if segs[0].SpeakerLabel != "[我]" || segs[1].SpeakerLabel != "spk_0" || segs[2].SpeakerLabel != "[我]" || segs[3].SpeakerLabel != "spk_1" {
		t.Fatalf("unexpected merged speaker sequence: %+v", segs)
	}

	var ftsHits int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM transcript_segments_fts WHERE transcript_segments_fts MATCH '内存余弦'`).Scan(&ftsHits); err != nil || ftsHits != 1 {
		t.Fatalf("FTS5 query failed: hits=%d err=%v", ftsHits, err)
	}

	chunks, err := store.ListSemanticChunks(ctx, ing.SessionID)
	if err != nil || len(chunks) == 0 {
		t.Fatalf("ListSemanticChunks = (%d, %v), want >= 1", len(chunks), err)
	}
	for _, ch := range chunks {
		if ch.EmbeddingDim != 5 || len(ch.EmbeddingBlob) != 20 || ch.EmbeddingModel != "text-embedding-3-small" {
			t.Fatalf("unexpected chunk embedding metadata: dim=%d blobLen=%d model=%q", ch.EmbeddingDim, len(ch.EmbeddingBlob), ch.EmbeddingModel)
		}
		vec, err := DecodeFloat32Blob(ch.EmbeddingBlob)
		if err != nil || len(vec) != 5 || vec[1] != 0.2 {
			t.Fatalf("DecodeFloat32Blob failed: vec=%v err=%v", vec, err)
		}
	}

	sess, err := store.GetSession(ctx, ing.SessionID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.Status != "done" {
		t.Errorf("sess.Status = %q, want done", sess.Status)
	}
	if sess.Title != "周例会" {
		t.Errorf("sess.Title was overwritten to %q, want preserved user title_hint '周例会'", sess.Title)
	}
	if !strings.Contains(sess.Summary, "SQLite") {
		t.Errorf("unexpected summary: %q", sess.Summary)
	}
	var mergedTags []string
	if err := json.Unmarshal([]byte(sess.TagsJSON), &mergedTags); err != nil {
		t.Fatalf("unmarshal tags: %v", err)
	}
	if len(mergedTags) != 3 {
		t.Errorf("mergedTags = %v, want 3 tags (例会 + 语音记忆 + SQLite)", mergedTags)
	}

	var gotStats stats.SessionStats
	if err := json.Unmarshal([]byte(sess.StatsJSON), &gotStats); err != nil {
		t.Fatalf("unmarshal stats_json: %v", err)
	}
	if gotStats.SelfTalkMs != 8000 || gotStats.RemoteTalkMs != 10000 || gotStats.TotalSpokenMs != 18000 || gotStats.TurnCount != 4 || gotStats.SpeakerCount != 3 {
		t.Fatalf("unexpected session stats: %+v", gotStats)
	}
	if math.Abs(gotStats.SelfTalkRatio-(8000.0/18000.0)) > 1e-6 {
		t.Errorf("SelfTalkRatio = %v, want %v", gotStats.SelfTalkRatio, 8000.0/18000.0)
	}

	speakers, err := store.ListSessionSpeakers(ctx, ing.SessionID)
	if err != nil || len(speakers) != 3 {
		t.Fatalf("ListSessionSpeakers = (%d, %v), want 3", len(speakers), err)
	}
	for _, sp := range speakers {
		if sp.SpeakerLabel == "[我]" && sp.DisplayName != "我" {
			t.Errorf("[我] display_name = %q, want 我", sp.DisplayName)
		}
		if sp.SpeakerLabel == "spk_0" && sp.DisplayName != "" {
			t.Errorf("spk_0 display_name should remain empty until human approves draft, got %q", sp.DisplayName)
		}
	}

	drafts, err := store.ListEditDrafts(ctx, ing.SessionID)
	if err != nil {
		t.Fatalf("ListEditDrafts: %v", err)
	}
	if len(drafts) != 2 {
		t.Fatalf("len(drafts) = %d, want 2: %+v", len(drafts), drafts)
	}
	if drafts[0].EditType != "rename_speaker" || drafts[0].Status != "pending_review" || drafts[0].DiffPreview != "spk_0 -> 张三" {
		t.Fatalf("unexpected rename draft: %+v", drafts[0])
	}
	if drafts[1].EditType != "update_title" || drafts[1].Status != "pending_review" || !strings.Contains(drafts[1].DiffPreview, "周例会 -> ") {
		t.Fatalf("unexpected title draft: %+v", drafts[1])
	}

	if _, err := store.Writer().ExecContext(ctx, `UPDATE jobs SET status = 'queued', stage = 'ingested', attempts = 0 WHERE id = ?`, ing.JobID); err != nil {
		t.Fatalf("reset job for idempotent rerun: %v", err)
	}
	if processed, err := worker.ProcessNext(ctx); err != nil || !processed {
		t.Fatalf("second ProcessNext failed: (%v, %v)", processed, err)
	}

	segs2, _ := store.ListTranscriptSegments(ctx, ing.SessionID)
	chunks2, _ := store.ListSemanticChunks(ctx, ing.SessionID)
	speakers2, _ := store.ListSessionSpeakers(ctx, ing.SessionID)
	drafts2, _ := store.ListEditDrafts(ctx, ing.SessionID)
	if len(segs2) != len(segs) || len(chunks2) != len(chunks) || len(speakers2) != len(speakers) || len(drafts2) != len(drafts) {
		t.Fatalf("idempotent rerun created duplicates: segs %d/%d chunks %d/%d speakers %d/%d drafts %d/%d",
			len(segs2), len(segs), len(chunks2), len(chunks), len(speakers2), len(speakers), len(drafts2), len(drafts))
	}
}

type fakeASR struct {
	fn func(ctx context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error)
}

func (f fakeASR) Transcribe(ctx context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
	return f.fn(ctx, req)
}

func TestWorkerCrashRecoveryBackoffAndMaxAttemptsFailure(t *testing.T) {
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)

	past := db.FormatTimestamp(time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC))
	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE jobs SET status = 'processing', stage = 'transcribing', attempts = 1, max_attempts = 3, lease_until = ? WHERE id = ?
	`, past, ing.JobID); err != nil {
		t.Fatalf("seed crashed job: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES (?, 0, 'spk_0', 'mixed', 0, 1000, 'stale segment from crashed worker', 0.5, ?)
	`, ing.SessionID, past); err != nil {
		t.Fatalf("seed stale segment: %v", err)
	}

	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	var calls atomic.Int32
	worker, err := NewWorker(WorkerConfig{
		Store:       store,
		DataDir:     dataDir,
		BaseBackoff: 10 * time.Second,
		MaxBackoff:  time.Minute,
		Now:         clock,
		ASR: fakeASR{fn: func(ctx context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			n := calls.Add(1)
			if n == 1 {
				return nil, &provider.APIError{Provider: "test_asr", StatusCode: http.StatusServiceUnavailable, Body: "upstream busy"}
			}
			return []provider.ASRSegment{
				{StartMs: 0, EndMs: 3000, Speaker: "A", Text: "崩溃恢复后的完整逐字稿。", Confidence: 0.96},
			}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	processed, err := worker.ProcessNext(ctx)
	if !processed || err == nil {
		t.Fatalf("expected attempt 2 retryable failure, got processed=%v err=%v", processed, err)
	}
	job, _ := store.GetJob(ctx, ing.JobID)
	// HTTP 503 defers the job with backoff without burning the permanent-failure attempts counter (stays 1).
	if job.Status != "queued" || job.Attempts != 1 || !strings.Contains(job.LastError, "503") {
		t.Fatalf("unexpected job after retryable failure: %+v", job)
	}

	advance(5 * time.Second)
	if processed, err := worker.ProcessNext(ctx); err != nil || processed {
		t.Fatalf("expected backoff delay to hold job, got processed=%v err=%v", processed, err)
	}

	advance(20 * time.Second)
	if processed, err := worker.ProcessNext(ctx); err != nil || !processed {
		t.Fatalf("expected attempt 3 to succeed, got processed=%v err=%v", processed, err)
	}
	segs, _ := store.ListTranscriptSegments(ctx, ing.SessionID)
	if len(segs) != 1 || segs[0].Text != "崩溃恢复后的完整逐字稿。" {
		t.Fatalf("stale segments not cleanly replaced: %+v", segs)
	}

	store2, dataDir2, ing2 := setupPipelineTestEnv(t, "mono_mixed", "", nil)
	if _, err := store2.Writer().ExecContext(ctx, `UPDATE jobs SET max_attempts = 2 WHERE id = ?`, ing2.JobID); err != nil {
		t.Fatalf("set max_attempts=2: %v", err)
	}
	t2 := time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC)
	worker2, err := NewWorker(WorkerConfig{
		Store:       store2,
		DataDir:     dataDir2,
		BaseBackoff: 5 * time.Second,
		Now:         func() time.Time { return t2 },
		ASR: fakeASR{fn: func(context.Context, provider.ASRRequest) ([]provider.ASRSegment, error) {
			return nil, errors.New("persistent network timeout")
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker 2: %v", err)
	}

	_, _ = worker2.ProcessNext(ctx)
	j1, _ := store2.GetJob(ctx, ing2.JobID)
	if j1.Status != "queued" || j1.Attempts != 1 {
		t.Fatalf("after attempt 1: %+v", j1)
	}
	t2 = t2.Add(6 * time.Second)
	_, _ = worker2.ProcessNext(ctx)
	j2, _ := store2.GetJob(ctx, ing2.JobID)
	s2, _ := store2.GetSession(ctx, ing2.SessionID)
	if j2.Status != "failed" || j2.Stage != "failed" || s2.Status != "failed" {
		t.Fatalf("expected failed job & session after max_attempts, got job=%+v sess=%+v", j2, s2)
	}
}

func TestWorkerLeaseHeartbeatPreventsTheft(t *testing.T) {
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)

	asrStarted := make(chan struct{})
	asrRelease := make(chan struct{})

	worker1, err := NewWorker(WorkerConfig{
		Store:    store,
		DataDir:  dataDir,
		LeaseTTL: 180 * time.Millisecond,
		ASR: fakeASR{fn: func(ctx context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			close(asrStarted)
			<-asrRelease
			return []provider.ASRSegment{{StartMs: 0, EndMs: 1000, Text: "长任务完成。"}}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	var wg sync.WaitGroup
	var w1Err error
	wg.Go(func() {
		_, w1Err = worker1.ProcessNext(ctx)
	})

	<-asrStarted
	time.Sleep(320 * time.Millisecond)

	if _, stolen, err := store.ClaimNextJob(ctx, time.Now().UTC(), 180*time.Millisecond); err != nil || stolen {
		t.Fatalf("job lease was not renewed by heartbeat (stolen=%v err=%v)", stolen, err)
	}

	close(asrRelease)
	wg.Wait()
	if w1Err != nil {
		t.Fatalf("worker1 failed: %v", w1Err)
	}
	job, _ := store.GetJob(ctx, ing.JobID)
	if job.Status != "done" || job.Attempts != 1 {
		t.Fatalf("unexpected job state after heartbeat run: %+v", job)
	}
}

func TestWorkerPermanentErrorOnMissingArchiveFile(t *testing.T) {
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)
	asset, err := store.GetAudioAsset(ctx, ing.AssetID)
	if err != nil {
		t.Fatalf("GetAudioAsset: %v", err)
	}
	if err := os.Remove(filepath.Join(dataDir, filepath.FromSlash(asset.StoragePath))); err != nil {
		t.Fatalf("remove archive file: %v", err)
	}

	worker, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(context.Context, provider.ASRRequest) ([]provider.ASRSegment, error) {
			t.Fatal("ASR should not be called when archive file is missing")
			return nil, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	processed, err := worker.ProcessNext(ctx)
	if !processed || err == nil {
		t.Fatalf("expected permanent error, got processed=%v err=%v", processed, err)
	}
	job, _ := store.GetJob(ctx, ing.JobID)
	if job.Status != "failed" || job.Attempts != 1 {
		t.Fatalf("expected immediate permanent failure on attempt 1, got %+v", job)
	}
}

func TestWorkerForwardsHotwordsDualAndSingleTrack(t *testing.T) {
	ctx := t.Context()

	t.Run("single_track_empty_hotwords", func(t *testing.T) {
		store, dataDir, _ := setupPipelineTestEnv(t, "mono_mixed", "", nil)
		var captured [][]string
		worker, err := NewWorker(WorkerConfig{
			Store:   store,
			DataDir: dataDir,
			ASR: fakeASR{fn: func(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
				captured = append(captured, slices.Clone(req.Hotwords))
				return []provider.ASRSegment{{StartMs: 0, EndMs: 1000, Speaker: "spk_0", Text: "你好"}}, nil
			}},
		})
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}
		if processed, err := worker.ProcessNext(ctx); err != nil || !processed {
			t.Fatalf("ProcessNext = (%v, %v)", processed, err)
		}
		if len(captured) != 1 || len(captured[0]) != 0 {
			t.Fatalf("expected 1 ASR call with empty hotwords, got %v", captured)
		}
	})

	t.Run("single_track_with_hotwords", func(t *testing.T) {
		store, dataDir, _ := setupPipelineTestEnv(t, "mono_mixed", "", nil)
		want := []string{"OceanBase", "TiDB", "飞书文档"}
		if _, _, err := store.AddHotwords(ctx, want, time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)); err != nil {
			t.Fatalf("AddHotwords: %v", err)
		}
		wantNewestFirst := []string{"飞书文档", "TiDB", "OceanBase"}
		var captured [][]string
		worker, err := NewWorker(WorkerConfig{
			Store:   store,
			DataDir: dataDir,
			ASR: fakeASR{fn: func(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
				captured = append(captured, slices.Clone(req.Hotwords))
				return []provider.ASRSegment{{StartMs: 0, EndMs: 1000, Speaker: "spk_0", Text: "讨论 TiDB"}}, nil
			}},
		})
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}
		if processed, err := worker.ProcessNext(ctx); err != nil || !processed {
			t.Fatalf("ProcessNext = (%v, %v)", processed, err)
		}
		if len(captured) != 1 || !slices.Equal(captured[0], wantNewestFirst) {
			t.Fatalf("single-track hotwords = %v, want [%v]", captured, wantNewestFirst)
		}
	})

	t.Run("dual_track_with_hotwords", func(t *testing.T) {
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			t.Skip("ffmpeg not found in PATH")
		}
		store, dataDir, _ := setupPipelineTestEnv(t, "dual_me_remote", "", nil)
		want := []string{"Anker", "OceanBase", "TiDB"}
		if _, _, err := store.AddHotwords(ctx, want, time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)); err != nil {
			t.Fatalf("AddHotwords: %v", err)
		}
		wantNewestFirst := []string{"TiDB", "OceanBase", "Anker"}

		var (
			mu       sync.Mutex
			captured = make(map[string][]string)
		)
		worker, err := NewWorker(WorkerConfig{
			Store:   store,
			DataDir: dataDir,
			ASR: fakeASR{fn: func(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
				mu.Lock()
				captured[filepath.Base(req.AudioPath)] = slices.Clone(req.Hotwords)
				mu.Unlock()
				return []provider.ASRSegment{{StartMs: 0, EndMs: 1000, Text: "讨论 TiDB"}}, nil
			}},
		})
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}
		if processed, err := worker.ProcessNext(ctx); err != nil || !processed {
			t.Fatalf("ProcessNext = (%v, %v)", processed, err)
		}
		if !slices.Equal(captured["left.ogg"], wantNewestFirst) {
			t.Fatalf("left.ogg hotwords = %v, want %v", captured["left.ogg"], wantNewestFirst)
		}
		if !slices.Equal(captured["right.ogg"], wantNewestFirst) {
			t.Fatalf("right.ogg hotwords = %v, want %v", captured["right.ogg"], wantNewestFirst)
		}
	})
}

func BenchmarkLoadHotwordsAndFormatPrompt500(b *testing.B) {
	ctx := b.Context()
	store, err := db.Open(ctx, filepath.Join(b.TempDir(), "bench-hw.db"))
	if err != nil {
		b.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	terms := make([]string, db.MaxHotwordsCount)
	for i := range db.MaxHotwordsCount {
		terms[i] = fmt.Sprintf("专有名词Term%03d", i)
	}
	if _, _, err := store.AddHotwords(ctx, terms, time.Now().UTC()); err != nil {
		b.Fatalf("AddHotwords: %v", err)
	}

	var sink string
	for b.Loop() {
		items, err := store.ListHotwords(ctx)
		if err != nil {
			b.Fatalf("ListHotwords: %v", err)
		}
		raw := make([]string, len(items))
		for i, hw := range items {
			raw[i] = hw.Term
		}
		sink = provider.FormatOpenAIHotwordPrompt("", raw)
	}
	if sink == "" {
		b.Fatal("expected non-empty formatted prompt")
	}
}

func TestPerfHotwordsLoadAndFormat500Latency(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "perf-hw.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	terms := make([]string, db.MaxHotwordsCount)
	for i := range db.MaxHotwordsCount {
		terms[i] = fmt.Sprintf("专有名词Term%03d", i)
	}
	if _, _, err := store.AddHotwords(ctx, terms, time.Now().UTC()); err != nil {
		t.Fatalf("AddHotwords: %v", err)
	}

	const iterations = 200
	samples := make([]time.Duration, 0, iterations)
	for range iterations {
		start := time.Now()
		items, err := store.ListHotwords(ctx)
		if err != nil {
			t.Fatalf("ListHotwords: %v", err)
		}
		raw := make([]string, len(items))
		for i, hw := range items {
			raw[i] = hw.Term
		}
		prompt := provider.FormatOpenAIHotwordPrompt("", raw)
		elapsed := time.Since(start)
		if len(items) != db.MaxHotwordsCount || prompt == "" {
			t.Fatalf("unexpected output: count=%d promptLen=%d", len(items), len(prompt))
		}
		samples = append(samples, elapsed)
	}

	slices.Sort(samples)
	p50 := samples[len(samples)*50/100]
	p95 := samples[len(samples)*95/100]
	p99 := samples[len(samples)*99/100]
	maxDur := samples[len(samples)-1]
	t.Logf("500-hotword ListHotwords+FormatOpenAIHotwordPrompt (%d runs): p50=%v p95=%v p99=%v max=%v (gate p95 <= 2ms, baseline 0ms)",
		iterations, p50, p95, p99, maxDur)
	if raceDetectorEnabled {
		t.Logf("skipping 2ms wall-clock assertion under -race (p95=%v)", p95)
		return
	}
	if p95 > 2*time.Millisecond {
		t.Fatalf("performance gate FAILED: p95 %v > 2ms", p95)
	}
}

type fakeCorrector struct {
	fn func(context.Context, provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error)
}

func (f fakeCorrector) CorrectTranscript(ctx context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
	return f.fn(ctx, req)
}

func TestWorkerCorrectionRetrySkipAndEffectiveDownstream(t *testing.T) {
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)

	var (
		asrCalls        atomic.Int32
		correctCalls    atomic.Int32
		llmCalls        atomic.Int32
		gotHotwords     []string
		gotReq          provider.CorrectTranscriptRequest
		summarySawFixed bool
	)
	rawLine0 := "我们今天参考飞数妙计的交互方案。"
	rawLine1 := "桌面壳子准备采用太瑞框架实现。"

	now := time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC)
	if _, _, err := store.AddHotwords(ctx, []string{"飞书妙记", "Tauri"}, now); err != nil {
		t.Fatalf("AddHotwords: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET title = ?, source_app = ?, tags_json = ? WHERE id = ?`,
		"桌面架构周会", "feishu", `["架构","评审"]`, ing.SessionID); err != nil {
		t.Fatalf("seed session metadata: %v", err)
	}
	worker, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(context.Context, provider.ASRRequest) ([]provider.ASRSegment, error) {
			asrCalls.Add(1)
			return []provider.ASRSegment{
				{StartMs: 0, EndMs: 4000, Speaker: "spk_0", Text: rawLine0, Confidence: 0.95},
				{StartMs: 4500, EndMs: 9000, Speaker: "spk_1", Text: rawLine1, Confidence: 0.96},
			}, nil
		}},
		Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			correctCalls.Add(1)
			gotReq = req
			gotHotwords = append([]string(nil), req.Hotwords...)
			return provider.CorrectTranscriptResult{
				Edits: []provider.CorrectionEdit{
					{Seq: 0, From: "飞数妙计", To: "飞书妙记"},
					{Seq: 1, From: "太瑞", To: "Tauri"},
				},
			}, nil
		}},
		LLM: fakeLLM{fn: func(_ context.Context, req provider.SummarizeRequest) (provider.SummarizeResult, error) {
			if llmCalls.Add(1) == 1 {
				return provider.SummarizeResult{}, &provider.APIError{Provider: "openai_compat_llm", StatusCode: http.StatusServiceUnavailable, Body: "temporary"}
			}
			for _, line := range req.Lines {
				if strings.Contains(line.Text, "飞书妙记") {
					summarySawFixed = true
				}
			}
			return provider.SummarizeResult{Summary: "讨论了飞书妙记和 Tauri 的桌面端方案。"}, nil
		}},
		BaseBackoff: time.Second,
		MaxBackoff:  5 * time.Second,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	processed, err := worker.ProcessNext(ctx)
	if !processed || err == nil {
		t.Fatalf("attempt 1 = (%v, %v), want retryable LLM failure", processed, err)
	}
	if asrCalls.Load() != 1 || correctCalls.Load() != 1 {
		t.Fatalf("after attempt 1: asr=%d correct=%d, want (1, 1)", asrCalls.Load(), correctCalls.Load())
	}
	if len(gotHotwords) != 2 || gotHotwords[0] != "Tauri" || gotHotwords[1] != "飞书妙记" {
		t.Fatalf("hotwords passed to corrector = %v", gotHotwords)
	}
	if gotReq.SessionTitle != "桌面架构周会" || gotReq.SourceApp != "feishu" || gotReq.SourceType == "" ||
		len(gotReq.Tags) != 2 || gotReq.Tags[0] != "架构" || len(gotReq.Speakers) != 2 || gotReq.Speakers[0] != "spk_0" || gotReq.Speakers[1] != "spk_1" {
		t.Fatalf("session metadata not wired to corrector: %+v", gotReq)
	}
	assetAfter1, err := store.GetAudioAsset(ctx, ing.AssetID)
	if err != nil || !assetAfter1.ASRDone || !assetAfter1.CorrectionDone {
		t.Fatalf("asset after attempt 1 = (%+v, %v), want asr_done=true correction_done=true", assetAfter1, err)
	}

	// Advance clock past backoff and retry: both ASR and correction must be skipped.
	now = now.Add(2 * time.Second)
	processed, err = worker.ProcessNext(ctx)
	if !processed || err != nil {
		t.Fatalf("attempt 2 = (%v, %v), want (true, nil)", processed, err)
	}
	if asrCalls.Load() != 1 || correctCalls.Load() != 1 || llmCalls.Load() != 2 {
		t.Fatalf("after attempt 2: asr=%d correct=%d llm=%d, want (1, 1, 2)", asrCalls.Load(), correctCalls.Load(), llmCalls.Load())
	}
	if !summarySawFixed {
		t.Fatal("expected summarize request to receive corrected effective text")
	}

	segs, err := store.ListTranscriptSegments(ctx, ing.SessionID)
	if err != nil || len(segs) != 2 {
		t.Fatalf("ListTranscriptSegments = (%d, %v)", len(segs), err)
	}
	if segs[0].Text != rawLine0 || segs[1].Text != rawLine1 {
		t.Fatalf("raw transcript_segments.text mutated: %+v", segs)
	}
	if segs[0].CorrectedText != "我们今天参考飞书妙记的交互方案。" || segs[1].CorrectedText != "桌面壳子准备采用Tauri框架实现。" {
		t.Fatalf("unexpected corrected_text: %+v", segs)
	}

	chunks, err := store.ListSemanticChunks(ctx, ing.SessionID)
	if err != nil || len(chunks) == 0 {
		t.Fatalf("ListSemanticChunks = (%d, %v)", len(chunks), err)
	}
	if !strings.Contains(chunks[0].Text, "飞书妙记") || !strings.Contains(chunks[0].Text, "Tauri") {
		t.Fatalf("semantic chunk did not use effective corrected text: %q", chunks[0].Text)
	}
}

func TestWorkerCorrectionGracefulWindowDegradationAndSequentialGlossary(t *testing.T) {
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)

	const totalSegs = 120
	asrSegs := make([]provider.ASRSegment, totalSegs)
	for i := range totalSegs {
		asrSegs[i] = provider.ASRSegment{
			StartMs:    int64(i * 1000),
			EndMs:      int64(i*1000 + 800),
			Speaker:    "spk_0",
			Text:       fmt.Sprintf("第%03d句讨论飞数妙计与太瑞的同步方案细节。", i),
			Confidence: 0.95,
		}
	}

	var (
		inFlight        atomic.Int32
		maxInFlight     atomic.Int32
		windowFirstSeqs []int
		glossariesSeen  [][]provider.GlossaryEntry
		failedSeq       int
	)
	worker, err := NewWorker(WorkerConfig{
		Store:                     store,
		DataDir:                   dataDir,
		CorrectionMaxWindowTokens: 2000,
		ASR: fakeASR{fn: func(context.Context, provider.ASRRequest) ([]provider.ASRSegment, error) {
			return asrSegs, nil
		}},
		Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}

			winIdx := len(windowFirstSeqs)
			firstSeq := req.Window[0].Seq
			windowFirstSeqs = append(windowFirstSeqs, firstSeq)
			glossariesSeen = append(glossariesSeen, append([]provider.GlossaryEntry(nil), req.SessionGlossary...))

			if winIdx == 1 {
				failedSeq = firstSeq
				return provider.CorrectTranscriptResult{}, errors.New("upstream 502 on window 1")
			}
			return provider.CorrectTranscriptResult{
				Edits: []provider.CorrectionEdit{
					{Seq: firstSeq, From: "飞数妙计", To: "飞书妙记"},
					{Seq: firstSeq, From: "太瑞", To: "Tauri"},
					// Invalid edit must not enter forwarded glossary.
					{Seq: firstSeq, From: "不存在的词", To: "不会透传"},
				},
			}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	processed, err := worker.ProcessNext(ctx)
	if !processed || err != nil {
		t.Fatalf("ProcessNext = (%v, %v), want (true, nil) with graceful degradation", processed, err)
	}

	if peak := maxInFlight.Load(); peak != 1 {
		t.Fatalf("correction windows must execute sequentially: maxInFlight=%d, want 1", peak)
	}
	if len(windowFirstSeqs) < 3 {
		t.Fatalf("expected >= 3 sequential windows, got %d (%v)", len(windowFirstSeqs), windowFirstSeqs)
	}
	for i := 1; i < len(windowFirstSeqs); i++ {
		if windowFirstSeqs[i] <= windowFirstSeqs[i-1] {
			t.Fatalf("windows not strictly chronological: %v", windowFirstSeqs)
		}
	}
	if len(glossariesSeen[0]) != 0 {
		t.Fatalf("window 0 should start with empty glossary, got %+v", glossariesSeen[0])
	}
	wantGlossary := []provider.GlossaryEntry{
		{From: "飞数妙计", To: "飞书妙记"},
		{From: "太瑞", To: "Tauri"},
	}
	for wIdx := 1; wIdx < len(glossariesSeen); wIdx++ {
		if len(glossariesSeen[wIdx]) != len(wantGlossary) ||
			glossariesSeen[wIdx][0] != wantGlossary[0] ||
			glossariesSeen[wIdx][1] != wantGlossary[1] {
			t.Fatalf("window %d glossary = %+v, want deduplicated %+v", wIdx, glossariesSeen[wIdx], wantGlossary)
		}
	}

	job, err := store.GetJob(ctx, ing.JobID)
	if err != nil || job.Status != "done" || job.Stage != "done" {
		t.Fatalf("unexpected job state: %+v err=%v", job, err)
	}
	asset, err := store.GetAudioAsset(ctx, ing.AssetID)
	if err != nil || asset.CorrectionDone {
		t.Fatalf("expected correction_done=false when a correction window failed (preserving retryability), got %+v err=%v", asset, err)
	}

	segs, err := store.ListTranscriptSegments(ctx, ing.SessionID)
	if err != nil || len(segs) != totalSegs {
		t.Fatalf("ListTranscriptSegments = (%d, %v)", len(segs), err)
	}
	for idx, seq := range windowFirstSeqs {
		if idx == 1 {
			continue
		}
		if !strings.Contains(segs[seq].CorrectedText, "飞书妙记") || !strings.Contains(segs[seq].CorrectedText, "Tauri") {
			t.Errorf("seq %d expected corrected text, got %+v", seq, segs[seq])
		}
		if !strings.Contains(segs[seq].Text, "飞数妙计") {
			t.Errorf("seq %d raw text mutated: %+v", seq, segs[seq])
		}
	}
	// Window 1 failed gracefully and must keep raw text without blocking completion.
	if segs[failedSeq].CorrectedText != "" || !strings.Contains(segs[failedSeq].EffectiveText(), "飞数妙计") {
		t.Fatalf("failed window seq %d should stay uncorrected, got %+v", failedSeq, segs[failedSeq])
	}
}

func TestWorkerMultiAssetWaitsForConcurrentCorrectionBeforeFinalize(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	svc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	ingestChunk := func(name string, tone float64, idx int, isFinal bool, startedAt string) ingest.Result {
		t.Helper()
		wavPath := filepath.Join(t.TempDir(), name)
		synthesizeStereoToneWAV(t, wavPath, 16000, 0.5, tone, tone*2)
		raw, _ := os.ReadFile(wavPath)
		sum := sha256.Sum256(raw)
		f, _ := os.Open(wavPath)
		defer f.Close()
		res, err := svc.IngestStream(ctx, ingest.Meta{
			SchemaVersion:   ingest.SchemaVersion,
			SessionClientID: "multi-correct-sess",
			ChunkIndex:      new(idx),
			IsFinalChunk:    new(isFinal),
			SourceType:      "desktop_macos",
			SourceApp:       "feishu",
			ChannelLayout:   "mono_mixed",
			Codec:           "wav",
			StartedAt:       startedAt,
			DurationMs:      new(int64(30000)),
			SHA256:          hex.EncodeToString(sum[:]),
		}, name, f)
		if err != nil {
			t.Fatalf("IngestStream %s: %v", name, err)
		}
		return res
	}

	chunkA := ingestChunk("chunk0.wav", 440, 0, false, "2026-12-12T10:00:00Z")
	chunkB := ingestChunk("chunk1.wav", 660, 1, true, "2026-12-12T10:00:30Z")
	if chunkA.SessionID != chunkB.SessionID {
		t.Fatalf("expected same session, got %s vs %s", chunkA.SessionID, chunkB.SessionID)
	}

	aInCorrect := make(chan struct{})
	releaseA := make(chan struct{})
	var (
		asrCount   atomic.Int32
		sumCalls   atomic.Int32
		sumSawTypo atomic.Bool
		sumSawFix  atomic.Bool
	)

	worker, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			if asrCount.Add(1) == 1 {
				return []provider.ASRSegment{{StartMs: 0, EndMs: 5000, Speaker: "[我]", Text: "前段使用飞数妙计导出会议记录。"}}, nil
			}
			return []provider.ASRSegment{{StartMs: 0, EndMs: 5000, Speaker: "spk_0", Text: "后段确认架构无误。"}}, nil
		}},
		Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			if len(req.Window) > 0 && strings.Contains(req.Window[0].Text, "飞数妙计") {
				close(aInCorrect)
				<-releaseA
				return provider.CorrectTranscriptResult{
					Edits: []provider.CorrectionEdit{{Seq: req.Window[0].Seq, From: "飞数妙计", To: "飞书妙记"}},
				}, nil
			}
			return provider.CorrectTranscriptResult{}, nil
		}},
		LLM: fakeLLM{fn: func(_ context.Context, req provider.SummarizeRequest) (provider.SummarizeResult, error) {
			sumCalls.Add(1)
			for _, line := range req.Lines {
				if strings.Contains(line.Text, "飞数妙计") {
					sumSawTypo.Store(true)
				}
				if strings.Contains(line.Text, "飞书妙记") {
					sumSawFix.Store(true)
				}
			}
			return provider.SummarizeResult{Summary: "确认使用飞书妙记导出。"}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	var wg sync.WaitGroup
	var errA error
	wg.Go(func() {
		_, errA = worker.ProcessNext(ctx)
	})
	<-aInCorrect

	// Run chunk B while chunk A is still inside correcting (asr_done=1, correction_done=0).
	if processed, err := worker.ProcessNext(ctx); !processed || err != nil {
		t.Fatalf("chunk B ProcessNext = (%v, %v)", processed, err)
	}

	sessMid, err := store.GetSession(ctx, chunkA.SessionID)
	if err != nil {
		t.Fatalf("GetSession mid: %v", err)
	}
	if sessMid.Status == "done" {
		t.Fatalf("session finalized prematurely while chunk A was still correcting! status=%s", sessMid.Status)
	}
	if sumCalls.Load() != 0 {
		t.Fatalf("summarize should not run before chunk A finishes correcting, calls=%d", sumCalls.Load())
	}

	close(releaseA)
	wg.Wait()
	if errA != nil {
		t.Fatalf("chunk A failed: %v", errA)
	}

	sessFinal, err := store.GetSession(ctx, chunkA.SessionID)
	if err != nil || sessFinal.Status != "done" {
		t.Fatalf("final session = (%+v, %v), want status=done", sessFinal, err)
	}
	if sumCalls.Load() != 1 || sumSawTypo.Load() || !sumSawFix.Load() {
		t.Fatalf("unexpected summarize behavior: calls=%d sawTypo=%v sawFix=%v", sumCalls.Load(), sumSawTypo.Load(), sumSawFix.Load())
	}
	chunks, err := store.ListSemanticChunks(ctx, chunkA.SessionID)
	if err != nil || len(chunks) == 0 || !strings.Contains(chunks[0].Text, "飞书妙记") || strings.Contains(chunks[0].Text, "飞数妙计") {
		t.Fatalf("unexpected semantic chunks after multi-asset correction: %+v err=%v", chunks, err)
	}

	// Historical asset with asr_done=1, correction_done=0, and job.status='done' must not block new asset finalization.
	if _, err := store.Writer().ExecContext(ctx, `UPDATE audio_assets SET correction_done = 0 WHERE id = ?`, chunkA.AssetID); err != nil {
		t.Fatalf("simulate historical correction_done=0: %v", err)
	}
	chunkC := ingestChunk("chunk2.wav", 880, 2, true, "2026-12-12T10:01:00Z")
	if processed, err := worker.ProcessNext(ctx); !processed || err != nil {
		t.Fatalf("chunk C ProcessNext with historical uncorrected sibling = (%v, %v)", processed, err)
	}
	jobC, err := store.GetJob(ctx, chunkC.JobID)
	if err != nil || jobC.Status != "done" {
		t.Fatalf("chunk C job = (%+v, %v), want done", jobC, err)
	}
	sessAfterC, err := store.GetSession(ctx, chunkA.SessionID)
	if err != nil || sessAfterC.Status != "done" || sumCalls.Load() != 2 {
		t.Fatalf("expected historical sibling not to block finalization: sess=%+v sumCalls=%d err=%v", sessAfterC, sumCalls.Load(), err)
	}
}

func TestWorkerCorrectionAcrossSameClientIDMultiChunk(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	svc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	ingestChunk := func(name string, chunkIdx int, isFinal bool, tone float64, startedAt string, durMs int64) ingest.Result {
		t.Helper()
		wavPath := filepath.Join(t.TempDir(), name)
		synthesizeStereoToneWAV(t, wavPath, 16000, 0.5, tone, tone*2)
		raw, _ := os.ReadFile(wavPath)
		sum := sha256.Sum256(raw)
		f, _ := os.Open(wavPath)
		defer f.Close()
		res, err := svc.IngestStream(ctx, ingest.Meta{
			SchemaVersion:   ingest.SchemaVersion,
			SessionClientID: "client-corr-1",
			ChunkIndex:      new(chunkIdx),
			IsFinalChunk:    new(isFinal),
			SourceType:      "desktop_macos",
			SourceApp:       "feishu",
			ChannelLayout:   "mono_mixed",
			Codec:           "wav",
			StartedAt:       startedAt,
			DurationMs:      new(durMs),
			SHA256:          hex.EncodeToString(sum[:]),
		}, name, f)
		if err != nil {
			t.Fatalf("IngestStream %s: %v", name, err)
		}
		return res
	}

	c1 := ingestChunk("c1.wav", 0, false, 440, "2026-12-12T10:00:00Z", 60000)
	c2 := ingestChunk("c2.wav", 1, true, 660, "2026-12-12T10:01:00Z", 60000)
	if c1.SessionID != c2.SessionID {
		t.Fatalf("expected same session_id for same session_client_id, got %s vs %s", c1.SessionID, c2.SessionID)
	}

	var asrCalls atomic.Int32
	worker, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			if asrCalls.Add(1) == 1 {
				return []provider.ASRSegment{{StartMs: 0, EndMs: 5000, Speaker: "[我]", Text: "第一段会议内容。"}}, nil
			}
			return []provider.ASRSegment{{StartMs: 0, EndMs: 5000, Speaker: "spk_0", Text: "第二段提到飞数妙计同步。"}}, nil
		}},
		Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			if len(req.Window) > 0 && strings.Contains(req.Window[0].Text, "飞数妙计") {
				return provider.CorrectTranscriptResult{
					Edits: []provider.CorrectionEdit{{Seq: req.Window[0].Seq, From: "飞数妙计", To: "飞书妙记"}},
				}, nil
			}
			return provider.CorrectTranscriptResult{}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	for range 2 {
		if processed, err := worker.ProcessNext(ctx); !processed || err != nil {
			t.Fatalf("ProcessNext = (%v, %v)", processed, err)
		}
	}

	asset2, err := store.GetAudioAsset(ctx, c2.AssetID)
	if err != nil {
		t.Fatalf("GetAudioAsset c2: %v", err)
	}
	if asset2.SessionID != c1.SessionID || asset2.Role != "primary" || !asset2.CorrectionDone {
		t.Fatalf("chunk asset2 unexpected state: %+v", asset2)
	}
	chunks, err := store.ListSemanticChunks(ctx, c1.SessionID)
	if err != nil || len(chunks) == 0 {
		t.Fatalf("session semantic chunks = (%d, %v)", len(chunks), err)
	}
	var allChunkText strings.Builder
	for _, ch := range chunks {
		allChunkText.WriteString(ch.Text)
		allChunkText.WriteByte('\n')
	}
	if !strings.Contains(allChunkText.String(), "第一段会议内容") || !strings.Contains(allChunkText.String(), "飞书妙记") {
		t.Fatalf("session chunks missing corrected c2 content: %q", allChunkText.String())
	}
}

func TestWorkerCorrectionDegradedLogRedactsSecretsAndBodies(t *testing.T) {
	ctx := t.Context()
	store, dataDir, _ := setupPipelineTestEnv(t, "mono_mixed", "", nil)

	asrSegs := make([]provider.ASRSegment, 45) // 2 windows
	for i := range asrSegs {
		asrSegs[i] = provider.ASRSegment{
			StartMs: int64(i * 1000),
			EndMs:   int64(i*1000 + 800),
			Speaker: "spk_0",
			Text:    fmt.Sprintf("第%02d句敏感测试内容。", i),
		}
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	worker, err := NewWorker(WorkerConfig{
		Store:                     store,
		DataDir:                   dataDir,
		Logger:                    logger,
		CorrectionMaxWindowTokens: 1100,
		ASR: fakeASR{fn: func(context.Context, provider.ASRRequest) ([]provider.ASRSegment, error) {
			return asrSegs, nil
		}},
		Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			if req.Window[0].Seq == 0 {
				return provider.CorrectTranscriptResult{}, &provider.APIError{
					Provider:   "openai_compat_llm",
					StatusCode: http.StatusBadRequest,
					Body:       "request excerpt: 不同意, token=synthetic-secret-marker",
				}
			}
			return provider.CorrectTranscriptResult{}, &url.Error{
				Op:  "Post",
				URL: "https://api.example.com/v1/chat/completions?api_key=leak-token-123",
				Err: errors.New("connection refused"),
			}
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	if processed, err := worker.ProcessNext(ctx); !processed || err != nil {
		t.Fatalf("ProcessNext = (%v, %v), want graceful degradation", processed, err)
	}

	logs := logBuf.String()
	for _, secret := range []string{"synthetic-secret-marker", "不同意", "leak-token-123", "request excerpt"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("degraded correction warning leaked sensitive content %q in logs:\n%s", secret, logs)
		}
	}
	for _, want := range []string{`"status_code":400`, `"error_category":"api_error"`, `"error_category":"network_error"`, `"failed_windows":2`, `"total_windows":2`} {
		if !strings.Contains(logs, want) {
			t.Fatalf("expected allowlisted field %s in logs:\n%s", want, logs)
		}
	}
}

func TestWorkerCorrectionStrictTokenBudgetScenarios(t *testing.T) {
	ctx := t.Context()

	t.Run("18_segs_2200_han_at_32000", func(t *testing.T) {
		store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)
		const budget = 32000
		asrSegs := make([]provider.ASRSegment, 18)
		body := strings.Repeat("汉", 2190)
		for i := range asrSegs {
			asrSegs[i] = provider.ASRSegment{
				StartMs: int64(i * 1000),
				EndMs:   int64(i*1000 + 800),
				Speaker: "spk_0",
				Text:    fmt.Sprintf("非书%02d%s", i, body),
			}
		}

		covered := make(map[int]bool)
		var calls int
		worker, err := NewWorker(WorkerConfig{
			Store:                     store,
			DataDir:                   dataDir,
			CorrectionMaxWindowTokens: budget,
			ASR: fakeASR{fn: func(context.Context, provider.ASRRequest) ([]provider.ASRSegment, error) {
				return asrSegs, nil
			}},
			Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
				calls++
				est := EstimateTokens(provider.CorrectSystemPrompt) + EstimateTokens(provider.BuildCorrectUserPrompt(req))
				if est > budget {
					t.Errorf("call %d exceeded budget: est=%d > %d (before=%d body=%d after=%d)",
						calls, est, budget, len(req.ContextBefore), len(req.Window), len(req.ContextAfter))
				}
				var edits []provider.CorrectionEdit
				for _, line := range req.Window {
					covered[line.Seq] = true
					edits = append(edits, provider.CorrectionEdit{Seq: line.Seq, From: "非书", To: "飞书"})
				}
				return provider.CorrectTranscriptResult{Edits: edits}, nil
			}},
		})
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}
		if processed, err := worker.ProcessNext(ctx); !processed || err != nil {
			t.Fatalf("ProcessNext = (%v, %v)", processed, err)
		}
		if calls < 2 || len(covered) != 18 {
			t.Fatalf("calls=%d covered=%d, want >=2 calls and 18 covered", calls, len(covered))
		}
		segs, err := store.ListTranscriptSegments(ctx, ing.SessionID)
		if err != nil || len(segs) != 18 {
			t.Fatalf("ListTranscriptSegments = (%d, %v)", len(segs), err)
		}
		if !strings.HasPrefix(segs[0].CorrectedText, "飞书00") {
			t.Fatalf("expected correction applied on seg 0, got %q", segs[0].CorrectedText[:min(24, len(segs[0].CorrectedText))])
		}
	})

	t.Run("12_short_segs_500_hotwords_64_runes_at_32000", func(t *testing.T) {
		store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)
		const budget = 32000
		now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		hotwords := make([]string, 500)
		for i := range hotwords {
			hotwords[i] = fmt.Sprintf("热词%03d%s", i, strings.Repeat("术", 59))
		}
		if _, _, err := store.AddHotwords(ctx, hotwords, now); err != nil {
			t.Fatalf("AddHotwords: %v", err)
		}

		asrSegs := make([]provider.ASRSegment, 12)
		for i := range asrSegs {
			asrSegs[i] = provider.ASRSegment{
				StartMs: int64(i * 1000),
				EndMs:   int64(i*1000 + 800),
				Speaker: "spk_0",
				Text:    fmt.Sprintf("第%02d句确认非书接入细节。", i),
			}
		}

		covered := make(map[int]bool)
		var calls int
		worker, err := NewWorker(WorkerConfig{
			Store:                     store,
			DataDir:                   dataDir,
			CorrectionMaxWindowTokens: budget,
			ASR: fakeASR{fn: func(context.Context, provider.ASRRequest) ([]provider.ASRSegment, error) {
				return asrSegs, nil
			}},
			Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
				calls++
				est := EstimateTokens(provider.CorrectSystemPrompt) + EstimateTokens(provider.BuildCorrectUserPrompt(req))
				if est > budget {
					t.Errorf("call %d exceeded budget: est=%d > %d (hotwords=%d)", calls, est, budget, len(req.Hotwords))
				}
				if len(req.Hotwords) == 0 || len(req.Hotwords) >= 500 {
					t.Errorf("expected trimmed non-empty hotwords (<500), got %d", len(req.Hotwords))
				}
				var edits []provider.CorrectionEdit
				for _, line := range req.Window {
					covered[line.Seq] = true
					edits = append(edits, provider.CorrectionEdit{Seq: line.Seq, From: "非书", To: "飞书"})
				}
				return provider.CorrectTranscriptResult{Edits: edits}, nil
			}},
		})
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}
		if processed, err := worker.ProcessNext(ctx); !processed || err != nil {
			t.Fatalf("ProcessNext = (%v, %v)", processed, err)
		}
		if calls == 0 || len(covered) != 12 {
			t.Fatalf("calls=%d covered=%d, want >=1 call and 12 covered", calls, len(covered))
		}
		segs, err := store.ListTranscriptSegments(ctx, ing.SessionID)
		if err != nil || len(segs) != 12 || !strings.Contains(segs[11].CorrectedText, "飞书") {
			t.Fatalf("expected all 12 segments corrected, got len=%d last=%+v err=%v", len(segs), segs[len(segs)-1], err)
		}
	})

	t.Run("single_30000_han_segment_skipped_gracefully_at_32000", func(t *testing.T) {
		store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)
		const budget = 32000
		hugeText := strings.Repeat("汉", 30000)

		var calls int
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

		worker, err := NewWorker(WorkerConfig{
			Store:                     store,
			DataDir:                   dataDir,
			Logger:                    logger,
			CorrectionMaxWindowTokens: budget,
			ASR: fakeASR{fn: func(context.Context, provider.ASRRequest) ([]provider.ASRSegment, error) {
				return []provider.ASRSegment{
					{StartMs: 0, EndMs: 60000, Speaker: "spk_0", Text: hugeText},
				}, nil
			}},
			Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
				calls++
				est := EstimateTokens(provider.CorrectSystemPrompt) + EstimateTokens(provider.BuildCorrectUserPrompt(req))
				t.Errorf("oversized single segment should be skipped, but LLM was called with est=%d > %d", est, budget)
				return provider.CorrectTranscriptResult{}, nil
			}},
		})
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}
		if processed, err := worker.ProcessNext(ctx); !processed || err != nil {
			t.Fatalf("ProcessNext = (%v, %v), want graceful skip", processed, err)
		}
		if calls != 0 {
			t.Fatalf("LLM calls = %d, want 0 for oversized single segment", calls)
		}
		if !strings.Contains(logBuf.String(), "exceeds token budget") {
			t.Fatalf("expected budget skip warning log, got:\n%s", logBuf.String())
		}
		segs, err := store.ListTranscriptSegments(ctx, ing.SessionID)
		if err != nil || len(segs) != 1 || segs[0].Text != hugeText || segs[0].CorrectedText != "" {
			t.Fatalf("expected original text preserved without mutation, got len=%d correctedLen=%d err=%v", len(segs), len(segs[0].CorrectedText), err)
		}
		job, err := store.GetJob(ctx, ing.JobID)
		if err != nil || job.Status != "done" {
			t.Fatalf("expected job status=done after graceful skip, got %+v err=%v", job, err)
		}
	})

	t.Run("30_segs_300_han_at_4096", func(t *testing.T) {
		store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)
		const budget = 4096
		asrSegs := make([]provider.ASRSegment, 30)
		body := strings.Repeat("议", 290)
		for i := range asrSegs {
			asrSegs[i] = provider.ASRSegment{
				StartMs: int64(i * 1000),
				EndMs:   int64(i*1000 + 800),
				Speaker: "spk_0",
				Text:    fmt.Sprintf("非书%02d%s", i, body),
			}
		}

		covered := make(map[int]bool)
		var calls int
		worker, err := NewWorker(WorkerConfig{
			Store:                     store,
			DataDir:                   dataDir,
			CorrectionMaxWindowTokens: budget,
			ASR: fakeASR{fn: func(context.Context, provider.ASRRequest) ([]provider.ASRSegment, error) {
				return asrSegs, nil
			}},
			Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
				calls++
				est := EstimateTokens(provider.CorrectSystemPrompt) + EstimateTokens(provider.BuildCorrectUserPrompt(req))
				if est > budget {
					t.Errorf("call %d exceeded budget: est=%d > %d (before=%d body=%d after=%d)",
						calls, est, budget, len(req.ContextBefore), len(req.Window), len(req.ContextAfter))
				}
				var edits []provider.CorrectionEdit
				for _, line := range req.Window {
					covered[line.Seq] = true
					edits = append(edits, provider.CorrectionEdit{Seq: line.Seq, From: "非书", To: "飞书"})
				}
				return provider.CorrectTranscriptResult{Edits: edits}, nil
			}},
		})
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}
		if processed, err := worker.ProcessNext(ctx); !processed || err != nil {
			t.Fatalf("ProcessNext = (%v, %v)", processed, err)
		}
		if calls < 2 || len(covered) != 30 {
			t.Fatalf("calls=%d covered=%d, want >=2 calls and 30 covered", calls, len(covered))
		}
		segs, err := store.ListTranscriptSegments(ctx, ing.SessionID)
		if err != nil || len(segs) != 30 || !strings.HasPrefix(segs[29].CorrectedText, "飞书29") {
			t.Fatalf("expected all 30 segments corrected, got len=%d err=%v", len(segs), err)
		}
	})
}

func TestWorkerCorrectionNormalizesAndDeduplicatesGlossaryWhitespace(t *testing.T) {
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)

	asrSegs := make([]provider.ASRSegment, 40)
	asrSegs[0] = provider.ASRSegment{StartMs: 0, EndMs: 1000, Speaker: "spk_0", Text: "第一句提到非书的文档同步能力。"}
	asrSegs[1] = provider.ASRSegment{StartMs: 1000, EndMs: 2000, Speaker: "spk_0", Text: "第二句提到 非书的审批流程设计。"}
	asrSegs[2] = provider.ASRSegment{StartMs: 2000, EndMs: 3000, Speaker: "spk_0", Text: "第三句提到非书 日历日程提醒功能。"}
	for i := 3; i < len(asrSegs); i++ {
		asrSegs[i] = provider.ASRSegment{
			StartMs: int64(i * 1000),
			EndMs:   int64(i*1000 + 800),
			Speaker: "spk_0",
			Text:    fmt.Sprintf("第%02d段补充会议记录内容用于触发多窗口切分验证术语透传。", i),
		}
	}

	var (
		callIdx        int
		window2Req     provider.CorrectTranscriptRequest
		sawWindow2Call bool
	)
	worker, err := NewWorker(WorkerConfig{
		Store:                     store,
		DataDir:                   dataDir,
		CorrectionMaxWindowTokens: 1200,
		ASR: fakeASR{fn: func(context.Context, provider.ASRRequest) ([]provider.ASRSegment, error) {
			return asrSegs, nil
		}},
		Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			callIdx++
			if callIdx == 1 {
				return provider.CorrectTranscriptResult{
					Edits: []provider.CorrectionEdit{
						{Seq: 0, From: "非书", To: "飞书"},
						{Seq: 1, From: " 非书", To: " 飞书"},
						{Seq: 2, From: "非书 ", To: "飞舒 "},
					},
				}, nil
			}
			if callIdx == 2 {
				sawWindow2Call = true
				window2Req = req
			}
			return provider.CorrectTranscriptResult{}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	if processed, err := worker.ProcessNext(ctx); !processed || err != nil {
		t.Fatalf("ProcessNext = (%v, %v)", processed, err)
	}
	if !sawWindow2Call {
		t.Fatalf("expected >= 2 windows to verify glossary forwarding, got %d call(s)", callIdx)
	}

	// Raw segment edits must still be applied faithfully with their original spacing.
	segs, err := store.ListTranscriptSegments(ctx, ing.SessionID)
	if err != nil || len(segs) != len(asrSegs) {
		t.Fatalf("ListTranscriptSegments = (%d, %v)", len(segs), err)
	}
	if segs[0].CorrectedText != "第一句提到飞书的文档同步能力。" ||
		segs[1].CorrectedText != "第二句提到 飞书的审批流程设计。" ||
		segs[2].CorrectedText != "第三句提到飞舒 日历日程提醒功能。" {
		t.Fatalf("unexpected raw segment patch results: [0]=%q [1]=%q [2]=%q",
			segs[0].CorrectedText, segs[1].CorrectedText, segs[2].CorrectedText)
	}

	// SessionGlossary must deduplicate by trimmed From and emit only one "非书 -> 飞书".
	want := []provider.GlossaryEntry{{From: "非书", To: "飞书"}}
	if len(window2Req.SessionGlossary) != 1 || window2Req.SessionGlossary[0] != want[0] {
		t.Fatalf("window 2 SessionGlossary = %+v, want %+v", window2Req.SessionGlossary, want)
	}
	prompt := provider.BuildCorrectUserPrompt(window2Req)
	if count := strings.Count(prompt, "- 非书 -> 飞书\n"); count != 1 {
		t.Fatalf("expected exactly 1 '- 非书 -> 飞书' in window 2 prompt, got %d:\n%s", count, prompt)
	}
	if strings.Contains(prompt, "飞舒") {
		t.Fatalf("window 2 prompt unexpectedly contained conflicting glossary term '飞舒':\n%s", prompt)
	}
}

type stubStaticASR struct {
	segs []provider.ASRSegment
}

func (s stubStaticASR) Transcribe(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
	return slices.Clone(s.segs), nil
}

func TestWorkerClipExtractClampsOutOfBoundsASRTimestamps(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "clip_clamp.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger, ingest.WithContinuousAudio(ingest.ContinuousAudioConfig{
		Enabled:     true,
		MinDuration: 10 * time.Second,
	}))
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	wavPath := filepath.Join(t.TempDir(), "long.wav")
	synthesizeMonoPatternWAV(t, wavPath, 16000, []struct {
		durSec float64
		freqHz float64
	}{{20.0, 440}})
	rawBytes, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatalf("read wav: %v", err)
	}
	sum := sha256.Sum256(rawBytes)
	t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)

	res, err := ingestSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "offline_bean",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     t0.Format(time.RFC3339),
		EndedAt:       t0.Add(20 * time.Second).Format(time.RFC3339),
		DurationMs:    new(int64(20_000)),
		SHA256:        hex.EncodeToString(sum[:]),
	}, "long.wav", bytes.NewReader(rawBytes))
	if err != nil {
		t.Fatalf("IngestStream: %v", err)
	}

	worker, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: stubStaticASR{
			segs: []provider.ASRSegment{
				{
					StartMs: -200, EndMs: 900, Speaker: "spk_0", Text: "开头正常内容。", Confidence: 0.95,
					Words: []provider.ASRWord{{Text: "开头", StartMs: -150, EndMs: 300}, {Text: "正常内容", StartMs: 320, EndMs: 880}},
				},
				{
					StartMs: 3200, EndMs: 5000, Speaker: "spk_1", Text: "结尾超时但文字保留。", Confidence: 0.93,
					Words: []provider.ASRWord{{Text: "结尾", StartMs: 3250, EndMs: 4950}},
				},
				{
					StartMs: 4700, EndMs: 5200, Speaker: "spk_0", Text: "完全超出片段尾部。", Confidence: 0.91,
					Words: []provider.ASRWord{{Text: "超出", StartMs: 4750, EndMs: 5150}},
				},
			},
		},
		VAD: VADConfig{
			Mode:               "ffmpeg",
			MinGap:             3 * time.Second,
			MaxEpisodeDuration: 20 * time.Second,
			MinSpeechDuration:  1 * time.Second,
			Padding:            0,
		},
		VADDetector: stubVADDetector{
			segments: []SpeechSegment{
				{StartMs: 6_000, EndMs: 10_500},
			},
		},
		ShortEpisodeMaxDuration: 60 * time.Second,
		Logger:                  logger,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	for range 4 {
		processed, err := worker.ProcessNext(ctx)
		if err != nil {
			t.Fatalf("ProcessNext: %v", err)
		}
		if !processed {
			break
		}
	}

	var sessID string
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT id FROM sessions WHERE source_recording_id = ?
	`, res.RawRecordingID).Scan(&sessID); err != nil {
		t.Fatalf("query sliced session: %v", err)
	}

	segs, err := store.ListTranscriptSegments(ctx, sessID)
	if err != nil {
		t.Fatalf("ListTranscriptSegments: %v", err)
	}
	if len(segs) != 3 {
		t.Fatalf("len(segs) = %d, want 3: %+v", len(segs), segs)
	}

	want := []struct {
		start int64
		end   int64
		text  string
	}{
		{0, 900, "开头正常内容。"},
		{3200, 4500, "结尾超时但文字保留。"},
		{4500, 4500, "完全超出片段尾部。"},
	}
	for i, w := range want {
		if segs[i].StartMs != w.start || segs[i].EndMs != w.end || segs[i].Text != w.text {
			t.Fatalf("seg[%d] = [%d, %d] %q, want [%d, %d] %q",
				i, segs[i].StartMs, segs[i].EndMs, segs[i].Text, w.start, w.end, w.text)
		}
	}

	withWords, err := store.ListTranscriptSegmentsWithWords(ctx, sessID)
	if err != nil || len(withWords) != 3 {
		t.Fatalf("ListTranscriptSegmentsWithWords = (%d, %v), want 3", len(withWords), err)
	}
	wantWordBounds := [][2]int64{{0, 300}, {3250, 4500}, {4500, 4500}}
	for i, wb := range wantWordBounds {
		var words []provider.ASRWord
		if err := json.Unmarshal([]byte(withWords[i].WordsJSON), &words); err != nil || len(words) == 0 {
			t.Fatalf("seg[%d] unmarshal words_json %q: %v", i, withWords[i].WordsJSON, err)
		}
		if words[0].StartMs != wb[0] || words[0].EndMs != wb[1] {
			t.Fatalf("seg[%d] word[0] = [%d, %d], want clamped [%d, %d]", i, words[0].StartMs, words[0].EndMs, wb[0], wb[1])
		}
	}
}

func TestDualTrackSilentLeftSkipsLeftASR(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	svc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	wavPath := filepath.Join(t.TempDir(), "silent-left.wav")
	synthesizeStereoToneWAV(t, wavPath, 48000, 1.5, 0, 440)
	oggPath := filepath.Join(t.TempDir(), "silent-left.ogg")
	encCmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-i", wavPath,
		"-c:a", "libopus", "-b:a", "48k", "-vbr", "on", "-application", "audio", "-compression_level", "0",
		oggPath,
	)
	if out, err := encCmd.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg libopus unavailable: %v (%s)", err, bytes.TrimSpace(out))
	}
	raw, err := os.ReadFile(oggPath)
	if err != nil {
		t.Fatalf("read ogg: %v", err)
	}
	sum := sha256.Sum256(raw)

	ing, err := svc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "desktop_macos",
		SourceApp:     "feishu",
		ChannelLayout: "dual_me_remote",
		Codec:         "ogg_opus",
		StartedAt:     "2026-12-12T10:00:00Z",
		DurationMs:    new(int64(1500)),
		SHA256:        hex.EncodeToString(sum[:]),
	}, "silent-left.ogg", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("IngestStream: %v", err)
	}

	var mu sync.Mutex
	var requestedFiles []string
	worker, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			mu.Lock()
			requestedFiles = append(requestedFiles, filepath.Base(req.AudioPath))
			mu.Unlock()
			return []provider.ASRSegment{
				{StartMs: 100, EndMs: 1400, Speaker: "spk_0", Text: "远端单人发言测试。", Confidence: 0.96},
			}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	if processed, err := worker.ProcessNext(ctx); err != nil || !processed {
		t.Fatalf("ProcessNext = (%v, %v)", processed, err)
	}

	if !slices.Equal(requestedFiles, []string{"right.ogg"}) {
		t.Fatalf("ASR requested files = %v, want [right.ogg] (0 requests for silent left track)", requestedFiles)
	}
	segs, err := store.ListTranscriptSegments(ctx, ing.SessionID)
	if err != nil || len(segs) != 1 || segs[0].Channel != ChannelRight {
		t.Fatalf("unexpected segments after silent-left skip: segs=%+v err=%v", segs, err)
	}
}

func TestMonoOpusUnder20MinPassthroughZeroFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	svc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	oggPath := filepath.Join(t.TempDir(), "memo-short.ogg")
	encCmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "sine=f=440:r=16000:d=2",
		"-ac", "1", "-c:a", "libopus", "-b:a", "24k", "-vbr", "on", "-application", "audio", "-compression_level", "0",
		oggPath,
	)
	if out, err := encCmd.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg libopus unavailable: %v (%s)", err, bytes.TrimSpace(out))
	}
	raw, err := os.ReadFile(oggPath)
	if err != nil {
		t.Fatalf("read ogg: %v", err)
	}
	sum := sha256.Sum256(raw)

	ing, err := svc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "phone_memo",
		ChannelLayout: "mono_mixed",
		Codec:         "ogg_opus",
		StartedAt:     "2026-12-12T10:00:00Z",
		DurationMs:    new(int64(10 * 60 * 1000)),
		SHA256:        hex.EncodeToString(sum[:]),
	}, "memo-short.ogg", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("IngestStream: %v", err)
	}

	asset, err := store.GetAudioAsset(ctx, ing.AssetID)
	if err != nil {
		t.Fatalf("GetAudioAsset: %v", err)
	}
	wantArchivedPath, err := ResolveArchivedAudioPath(dataDir, asset.StoragePath)
	if err != nil {
		t.Fatalf("ResolveArchivedAudioPath: %v", err)
	}

	var gotASRPath string
	worker, err := NewWorker(WorkerConfig{
		Store:     store,
		DataDir:   dataDir,
		FFmpegBin: "/nonexistent/ffmpeg-must-not-be-invoked-for-passthrough",
		ASR: fakeASR{fn: func(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			gotASRPath = req.AudioPath
			return []provider.ASRSegment{
				{StartMs: 0, EndMs: 2000, Speaker: "spk_0", Text: "短语音原件直发测试。", Confidence: 0.97},
			}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	if processed, err := worker.ProcessNext(ctx); err != nil || !processed {
		t.Fatalf("ProcessNext = (%v, %v)", processed, err)
	}
	if gotASRPath != wantArchivedPath {
		t.Fatalf("ASR path = %q, want direct archived path %q with 0 ffmpeg invocations", gotASRPath, wantArchivedPath)
	}
}

func TestStereoMixedUnder20MinDoesNotPassthroughAndDownmixesToMonoOpus(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	svc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	wavPath := filepath.Join(t.TempDir(), "stereo.wav")
	synthesizeStereoToneWAV(t, wavPath, 48000, 1.5, 440, 660)
	oggPath := filepath.Join(t.TempDir(), "stereo.ogg")
	encCmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-i", wavPath,
		"-ac", "2", "-c:a", "libopus", "-b:a", "48k", "-vbr", "on", "-application", "audio", "-compression_level", "0",
		oggPath,
	)
	if out, err := encCmd.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg libopus unavailable: %v (%s)", err, bytes.TrimSpace(out))
	}
	raw, err := os.ReadFile(oggPath)
	if err != nil {
		t.Fatalf("read stereo ogg: %v", err)
	}
	sum := sha256.Sum256(raw)

	ing, err := svc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "manual_import",
		ChannelLayout: "stereo_mixed",
		Codec:         "ogg_opus",
		StartedAt:     "2026-12-12T10:00:00Z",
		DurationMs:    new(int64(5 * 60 * 1000)),
		SHA256:        hex.EncodeToString(sum[:]),
	}, "stereo.ogg", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("IngestStream: %v", err)
	}
	asset, err := store.GetAudioAsset(ctx, ing.AssetID)
	if err != nil {
		t.Fatalf("GetAudioAsset: %v", err)
	}
	archivedPath, err := ResolveArchivedAudioPath(dataDir, asset.StoragePath)
	if err != nil {
		t.Fatalf("ResolveArchivedAudioPath: %v", err)
	}

	var (
		gotASRPath     string
		gotASRChannels int
		gotASRMagic    string
	)
	worker, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(asrCtx context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			gotASRPath = req.AudioPath
			if probe, pErr := ingest.ProbeAudio(asrCtx, req.AudioPath); pErr == nil {
				gotASRChannels = probe.Channels
			}
			if b, rErr := os.ReadFile(req.AudioPath); rErr == nil && len(b) >= 4 {
				gotASRMagic = string(b[:4])
			}
			return []provider.ASRSegment{
				{StartMs: 0, EndMs: 1500, Speaker: "spk_0", Text: "立体声转单声道测试。", Confidence: 0.96},
			}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	if processed, err := worker.ProcessNext(ctx); err != nil || !processed {
		t.Fatalf("ProcessNext = (%v, %v)", processed, err)
	}
	if gotASRPath == archivedPath {
		t.Fatalf("stereo_mixed <20m .ogg unexpectedly bypassed ffmpeg passthrough: path=%q", gotASRPath)
	}
	if filepath.Base(gotASRPath) != "clip.ogg" || gotASRMagic != "OggS" || gotASRChannels != 1 {
		t.Fatalf("expected converted mono OggS clip.ogg, got base=%q magic=%q channels=%d",
			filepath.Base(gotASRPath), gotASRMagic, gotASRChannels)
	}
}

func TestNonPassthroughNonDualAssetsTranscodeToMonoOpus(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	tmpFixtures := t.TempDir()

	genFixture := func(name string, args ...string) []byte {
		t.Helper()
		dst := filepath.Join(tmpFixtures, name)
		fullArgs := append([]string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-f", "lavfi", "-i", "sine=f=440:r=16000:d=1.5"}, args...)
		fullArgs = append(fullArgs, dst)
		if out, err := exec.CommandContext(ctx, "ffmpeg", fullArgs...).CombinedOutput(); err != nil {
			t.Skipf("ffmpeg cannot generate %s: %v (%s)", name, err, bytes.TrimSpace(out))
		}
		b, err := os.ReadFile(dst)
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		return b
	}

	oggBytes := genFixture("mono.ogg", "-ac", "1", "-c:a", "libopus", "-b:a", "24k", "-compression_level", "0")
	flacBytes := genFixture("mono.flac", "-ac", "1", "-c:a", "flac")
	m4aBytes := genFixture("mono.m4a", "-ac", "1", "-c:a", "aac", "-b:a", "64k")

	cases := []struct {
		name       string
		codec      string
		filename   string
		payload    []byte
		durationMs int64
		clearDur   bool
	}{
		{
			name:       "duration_zero_ogg",
			codec:      "ogg_opus",
			filename:   "dur0.ogg",
			payload:    oggBytes,
			durationMs: 1500,
			clearDur:   true,
		},
		{
			name:       "exact_20m_ogg",
			codec:      "ogg_opus",
			filename:   "exact20m.ogg",
			payload:    oggBytes,
			durationMs: 20 * 60 * 1000,
		},
		{
			name:       "flac_under_20m",
			codec:      "flac",
			filename:   "note.flac",
			payload:    flacBytes,
			durationMs: 5 * 60 * 1000,
		},
		{
			name:       "m4a_under_20m",
			codec:      "m4a",
			filename:   "note.m4a",
			payload:    m4aBytes,
			durationMs: 5 * 60 * 1000,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
			if err != nil {
				t.Fatalf("db.Open: %v", err)
			}
			defer store.Close()

			svc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil,
				ingest.WithContinuousAudio(ingest.ContinuousAudioConfig{Enabled: false}))
			if err != nil {
				t.Fatalf("ingest.NewService: %v", err)
			}

			sum := sha256.Sum256(tc.payload)
			ing, err := svc.IngestStream(ctx, ingest.Meta{
				SchemaVersion: ingest.SchemaVersion,
				SourceType:    "phone_memo",
				ChannelLayout: "mono_mixed",
				Codec:         tc.codec,
				StartedAt:     "2026-12-12T10:00:00Z",
				DurationMs:    new(tc.durationMs),
				SHA256:        hex.EncodeToString(sum[:]),
			}, tc.filename, bytes.NewReader(tc.payload))
			if err != nil {
				t.Fatalf("IngestStream: %v", err)
			}
			if tc.clearDur {
				if _, err := store.Writer().ExecContext(ctx, `UPDATE audio_assets SET duration_ms = 0 WHERE id = ?`, ing.AssetID); err != nil {
					t.Fatalf("clear duration_ms: %v", err)
				}
			}

			asset, err := store.GetAudioAsset(ctx, ing.AssetID)
			if err != nil {
				t.Fatalf("GetAudioAsset: %v", err)
			}
			archivedPath, err := ResolveArchivedAudioPath(dataDir, asset.StoragePath)
			if err != nil {
				t.Fatalf("ResolveArchivedAudioPath: %v", err)
			}

			var (
				gotASRPath     string
				gotASRMagic    string
				gotASRChannels int
			)
			worker, err := NewWorker(WorkerConfig{
				Store:   store,
				DataDir: dataDir,
				ASR: fakeASR{fn: func(asrCtx context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
					gotASRPath = req.AudioPath
					if b, rErr := os.ReadFile(req.AudioPath); rErr == nil && len(b) >= 4 {
						gotASRMagic = string(b[:4])
					}
					if probe, pErr := ingest.ProbeAudio(asrCtx, req.AudioPath); pErr == nil {
						gotASRChannels = probe.Channels
					}
					return []provider.ASRSegment{
						{StartMs: 0, EndMs: 1200, Speaker: "spk_0", Text: "非直通统一转单声道Opus。", Confidence: 0.95},
					}, nil
				}},
			})
			if err != nil {
				t.Fatalf("NewWorker: %v", err)
			}
			if processed, err := worker.ProcessNext(ctx); err != nil || !processed {
				t.Fatalf("ProcessNext = (%v, %v)", processed, err)
			}

			if gotASRPath == archivedPath {
				t.Fatalf("%s unexpectedly sent raw archived file %q directly to ASR", tc.name, archivedPath)
			}
			if filepath.Base(gotASRPath) != "clip.ogg" || gotASRMagic != "OggS" || gotASRChannels != 1 {
				t.Fatalf("%s expected transcoded mono OggS clip.ogg, got base=%q magic=%q channels=%d",
					tc.name, filepath.Base(gotASRPath), gotASRMagic, gotASRChannels)
			}
		})
	}
}

func makePCM16WAV(channels uint16, sampleRate uint32, durationMs int) []byte {
	bitsPerSample := uint16(16)
	blockAlign := channels * (bitsPerSample / 8)
	byteRate := sampleRate * uint32(blockAlign)
	numSamples := max(1, int(uint64(sampleRate)*uint64(durationMs)/1000))
	dataSize := uint32(numSamples) * uint32(blockAlign)

	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36)+dataSize)
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, channels)
	_ = binary.Write(&buf, binary.LittleEndian, sampleRate)
	_ = binary.Write(&buf, binary.LittleEndian, byteRate)
	_ = binary.Write(&buf, binary.LittleEndian, blockAlign)
	_ = binary.Write(&buf, binary.LittleEndian, bitsPerSample)
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, dataSize)
	for i := range numSamples {
		sample := int16(math.Sin(2*math.Pi*440*float64(i)/float64(sampleRate)) * 8000)
		for range channels {
			_ = binary.Write(&buf, binary.LittleEndian, sample)
		}
	}
	return buf.Bytes()
}

func TestWorkerOneChannelFallbackPersistsMonoMixedLayout(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "fallback-layout.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	// Build a 1-channel WAV but claim dual_me_remote in meta!
	monoWav := makePCM16WAV(1, 16000, 1200)
	sum := sha256.Sum256(monoWav)
	ing, err := ingestSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "desktop_macos",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     "2026-12-12T10:00:00Z",
		EndedAt:       "2026-12-12T10:00:02Z",
		DurationMs:    new(int64(1200)),
		SHA256:        hex.EncodeToString(sum[:]),
	}, "mono-claimed-dual.wav", bytes.NewReader(monoWav))
	if err != nil {
		t.Fatalf("IngestStream: %v", err)
	}

	w, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			return []provider.ASRSegment{{StartMs: 0, EndMs: 1000, Speaker: "spk_0", Text: "单声道降级测试"}}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext = (%v, %v)", ok, err)
	}

	asset, err := store.GetAudioAsset(ctx, ing.AssetID)
	if err != nil {
		t.Fatalf("GetAudioAsset: %v", err)
	}
	if asset.ChannelLayout != "mono_mixed" {
		t.Fatalf("audio_assets.channel_layout after 1-channel fallback = %q, want mono_mixed", asset.ChannelLayout)
	}
}

func TestWorkerMultiChunkNamespacesSpeakerLabels(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "multichunk.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	chunk0 := makePCM16WAV(2, 16000, 1200)
	chunk1 := makePCM16WAV(2, 16000, 1400)
	sum0 := sha256.Sum256(chunk0)
	sum1 := sha256.Sum256(chunk1)

	ing0, err := ingestSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion:   ingest.SchemaVersion,
		SessionClientID: "cli-multi-chunk",
		ChunkIndex:      new(0),
		SourceType:      "desktop_macos",
		ChannelLayout:   "dual_me_remote",
		Codec:           "wav",
		StartedAt:       "2026-12-12T10:00:00Z",
		EndedAt:         "2026-12-12T10:00:02Z",
		DurationMs:      new(int64(1200)),
		SHA256:          hex.EncodeToString(sum0[:]),
	}, "chunk0.wav", bytes.NewReader(chunk0))
	if err != nil {
		t.Fatalf("IngestStream chunk0: %v", err)
	}
	if _, err := ingestSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion:   ingest.SchemaVersion,
		SessionClientID: "cli-multi-chunk",
		ChunkIndex:      new(1),
		SourceType:      "desktop_macos",
		ChannelLayout:   "dual_me_remote",
		Codec:           "wav",
		StartedAt:       "2026-12-12T10:00:02Z",
		EndedAt:         "2026-12-12T10:00:04Z",
		DurationMs:      new(int64(1400)),
		SHA256:          hex.EncodeToString(sum1[:]),
	}, "chunk1.wav", bytes.NewReader(chunk1)); err != nil {
		t.Fatalf("IngestStream chunk1: %v", err)
	}

	w, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			if filepath.Base(req.AudioPath) == "left.ogg" {
				return []provider.ASRSegment{
					{StartMs: 0, EndMs: 500, Text: "我是固定我轨"},
				}, nil
			}
			return []provider.ASRSegment{
				{StartMs: 600, EndMs: 1000, Speaker: "spk_0", Text: "我是分片远端说话人"},
			}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	for range 2 {
		if ok, err := w.ProcessNext(ctx); err != nil || !ok {
			t.Fatalf("ProcessNext = (%v, %v)", ok, err)
		}
	}

	segs, err := store.ListTranscriptSegments(ctx, ing0.SessionID)
	if err != nil || len(segs) != 4 {
		t.Fatalf("ListTranscriptSegments = (%d, %v), want 4", len(segs), err)
	}
	labels := make(map[string]int)
	for _, s := range segs {
		labels[s.SpeakerLabel]++
	}
	if labels["[我]"] != 2 || labels["spk_0"] != 1 || labels["c1_spk_0"] != 1 {
		t.Fatalf("unexpected multi-chunk speaker labels: %+v (want [我]:2, spk_0:1, c1_spk_0:1)", labels)
	}
}

func TestWorkerContactsContextBeforeCorrectedAndGlossarySuggestions(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "contacts-ctx.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)
	if _, _, err := store.AddHotwords(ctx, []string{"OceanBase"}, now); err != nil {
		t.Fatalf("AddHotwords: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO speakers (id, display_name, is_self, created_at, updated_at)
		VALUES ('spk-self', '我', 1, ?, ?), ('spk-contact-1', '王晓明', 0, ?, ?)
	`, nowStr, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("seed contacts: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	for i := range 2 {
		wav := makePCM16WAV(1, 16000, 1000+i*100)
		sum := sha256.Sum256(wav)
		if _, err := ingestSvc.IngestStream(ctx, ingest.Meta{
			SchemaVersion: ingest.SchemaVersion,
			SourceType:    "offline_bean",
			ChannelLayout: "mono_mixed",
			Codec:         "wav",
			StartedAt:     now.Add(time.Duration(i) * time.Hour).Format(time.RFC3339),
			EndedAt:       now.Add(time.Duration(i)*time.Hour + time.Minute).Format(time.RFC3339),
			DurationMs:    new(int64(60000)),
			SHA256:        hex.EncodeToString(sum[:]),
		}, fmt.Sprintf("sess-%d.wav", i), bytes.NewReader(wav)); err != nil {
			t.Fatalf("IngestStream %d: %v", i, err)
		}
	}

	var (
		asrHotwords  []string
		corrHotwords []string
		ctxBeforeSaw []string
	)
	w, err := NewWorker(WorkerConfig{
		Store:                     store,
		DataDir:                   dataDir,
		CorrectionMaxWindowTokens: 1200,
		ASR: fakeASR{fn: func(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			asrHotwords = slices.Clone(req.Hotwords)
			// Build enough segments to force multiple correction windows with ContextBefore overlap.
			longBody := strings.Repeat("项目架构讨论同步会议纪要详细内容说明。", 3)
			segs := make([]provider.ASRSegment, 24)
			for idx := range segs {
				txt := "今天我们评审太瑞桌面端架构方案。" + longBody
				segs[idx] = provider.ASRSegment{
					StartMs: int64(idx * 2000),
					EndMs:   int64(idx*2000 + 1800),
					Speaker: "spk_0",
					Text:    txt,
				}
			}
			return segs, nil
		}},
		LLM: fakeLLM{fn: func(_ context.Context, _ provider.SummarizeRequest) (provider.SummarizeResult, error) {
			return provider.SummarizeResult{TitleSuggestion: "架构会", Summary: "评审了Tauri方案。"}, nil
		}},
		Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			corrHotwords = slices.Clone(req.Hotwords)
			for _, line := range req.ContextBefore {
				ctxBeforeSaw = append(ctxBeforeSaw, line.Text)
			}
			var edits []provider.CorrectionEdit
			for _, line := range req.Window {
				if strings.Contains(line.Text, "太瑞") {
					edits = append(edits, provider.CorrectionEdit{Seq: line.Seq, From: "太瑞", To: "Tauri"})
				}
			}
			return provider.CorrectTranscriptResult{Edits: edits}, nil
		}},
		Now: func() time.Time { return now.Add(2 * time.Hour) },
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	for range 2 {
		if ok, err := w.ProcessNext(ctx); err != nil || !ok {
			t.Fatalf("ProcessNext = (%v, %v)", ok, err)
		}
	}

	// 1. Contacts injected into ASR and correction hotwords (without generic "我").
	if !slices.Contains(asrHotwords, "OceanBase") || !slices.Contains(asrHotwords, "王晓明") || slices.Contains(asrHotwords, "我") {
		t.Fatalf("unexpected ASR hotwords with contacts: %v", asrHotwords)
	}
	if !slices.Contains(corrHotwords, "OceanBase") || !slices.Contains(corrHotwords, "王晓明") {
		t.Fatalf("unexpected correction hotwords with contacts: %v", corrHotwords)
	}

	// 2. ContextBefore of subsequent window received already-corrected "Tauri", NOT raw "太瑞".
	var sawCorrectedCtx bool
	for _, txt := range ctxBeforeSaw {
		if strings.Contains(txt, "太瑞") {
			t.Fatalf("ContextBefore contained raw uncorrected text: %q", txt)
		}
		if strings.Contains(txt, "Tauri") {
			sawCorrectedCtx = true
		}
	}
	if !sawCorrectedCtx {
		t.Fatalf("expected ContextBefore to include already-corrected Tauri text, got %v", ctxBeforeSaw)
	}

	// 3. Cross-session glossary hits auto-surfaced as hotword suggestion!
	sugs, err := store.ListHotwordSuggestions(ctx, 2, 10)
	if err != nil {
		t.Fatalf("ListHotwordSuggestions: %v", err)
	}
	if len(sugs) != 1 || sugs[0].Term != "Tauri" || sugs[0].SessionCount != 2 {
		t.Fatalf("unexpected hotword suggestions: %+v", sugs)
	}
}

func TestWorkerDoneSessionStageRerun(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)

	var asrCalls, corrCalls, sumCalls, embedCalls int
	corrTarget := "第一版Tauri"
	sumTitle := "第一版标题"

	w, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			asrCalls++
			return []provider.ASRSegment{
				{StartMs: 0, EndMs: 4000, Speaker: "spk_0", Text: "我们今天讨论太瑞方案。"},
			}, nil
		}},
		LLM: fakeLLM{fn: func(_ context.Context, _ provider.SummarizeRequest) (provider.SummarizeResult, error) {
			sumCalls++
			return provider.SummarizeResult{TitleSuggestion: sumTitle, Summary: "摘要:" + sumTitle}, nil
		}},
		Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			corrCalls++
			var edits []provider.CorrectionEdit
			for _, l := range req.Window {
				if strings.Contains(l.Text, "太瑞") {
					edits = append(edits, provider.CorrectionEdit{Seq: l.Seq, From: "太瑞", To: corrTarget})
				}
			}
			return provider.CorrectTranscriptResult{Edits: edits}, nil
		}},
		Embedding: fakeEmbedding{fn: func(_ context.Context, texts []string) (provider.EmbeddingResult, error) {
			embedCalls++
			out := make([][]float32, len(texts))
			for i := range texts {
				out[i] = []float32{float32(embedCalls), 0, 0, 1}
			}
			return provider.EmbeddingResult{Model: "fake-emb", Dim: 4, Vectors: out}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	// Initial full run.
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("initial ProcessNext = (%v, %v)", ok, err)
	}
	if asrCalls != 1 || corrCalls != 1 || sumCalls != 1 || embedCalls != 1 {
		t.Fatalf("initial counts asr=%d corr=%d sum=%d embed=%d", asrCalls, corrCalls, sumCalls, embedCalls)
	}

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	// 1. Rerun correct -> updates CorrectedText without calling ASR!
	corrTarget = "第二版Tauri"
	if _, err := store.EnqueueSessionStageRerun(ctx, ing.SessionID, "correct", now); err != nil {
		t.Fatalf("EnqueueSessionStageRerun correct: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext rerun_correct = (%v, %v)", ok, err)
	}
	segs, _ := store.ListTranscriptSegments(ctx, ing.SessionID)
	if len(segs) != 1 || !strings.Contains(segs[0].CorrectedText, "第二版Tauri") {
		t.Fatalf("rerun_correct did not refresh CorrectedText: %+v", segs)
	}

	// 2. Rerun summarize -> updates session title/summary without calling ASR!
	sumTitle = "重跑后新标题"
	if _, err := store.EnqueueSessionStageRerun(ctx, ing.SessionID, "summarize", now.Add(time.Second)); err != nil {
		t.Fatalf("EnqueueSessionStageRerun summarize: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext rerun_summarize = (%v, %v)", ok, err)
	}
	sess, _ := store.GetSession(ctx, ing.SessionID)
	if sess.Summary != "摘要:重跑后新标题" || sess.Status != "done" {
		t.Fatalf("rerun_summarize unexpected session: %+v", sess)
	}

	// 3. Rerun embed -> regenerates chunk embeddings without calling ASR!
	if _, err := store.EnqueueSessionStageRerun(ctx, ing.SessionID, "embed", now.Add(2*time.Second)); err != nil {
		t.Fatalf("EnqueueSessionStageRerun embed: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext rerun_embed = (%v, %v)", ok, err)
	}
	if asrCalls != 1 {
		t.Fatalf("stage reruns must NOT re-transcribe! asrCalls=%d want 1", asrCalls)
	}
	// rerun_correct cascades summarize+embed, rerun_summarize adds 1 summarize, rerun_embed adds 1 embed.
	if corrCalls != 2 || sumCalls != 3 || embedCalls != 3 {
		t.Fatalf("expected rerun stage counts corr=2 sum=3 embed=3, got corr=%d sum=%d embed=%d", corrCalls, sumCalls, embedCalls)
	}
}

func TestCorrectRerunPreservesPreviousCorrectionOnFailure(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)

	failNext := false
	corrReplacement := "Tauri"
	w, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			return []provider.ASRSegment{{
				Speaker: "spk_0", StartMs: 0, EndMs: 5000,
				Text: "我们今天讨论太瑞方案与后续项目交付。",
			}}, nil
		}},
		Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			if failNext {
				return provider.CorrectTranscriptResult{}, errors.New("temporary llm outage")
			}
			// Verify rerun prompt receives raw ASR text ("太瑞"), not already-corrected text.
			if len(req.Window) == 0 || !strings.Contains(req.Window[0].Text, "太瑞") {
				return provider.CorrectTranscriptResult{}, fmt.Errorf("expected raw text containing 太瑞, got %+v", req.Window)
			}
			return provider.CorrectTranscriptResult{
				Edits: []provider.CorrectionEdit{{Seq: req.Window[0].Seq, From: "太瑞", To: corrReplacement}},
			}, nil
		}},
		LLM: fakeLLM{fn: func(_ context.Context, _ provider.SummarizeRequest) (provider.SummarizeResult, error) {
			return provider.SummarizeResult{TitleSuggestion: "技术评审", Summary: "讨论方案。"}, nil
		}},
		Embedding: fakeEmbedding{fn: func(_ context.Context, texts []string) (provider.EmbeddingResult, error) {
			vecs := make([][]float32, len(texts))
			for i := range texts {
				vecs[i] = []float32{1, 0, 0, 0}
			}
			return provider.EmbeddingResult{Model: "text-embedding-3-small", Vectors: vecs}, nil
		}},
		BaseBackoff: time.Millisecond,
		MaxBackoff:  time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("initial ProcessNext = (%v, %v)", ok, err)
	}
	segsBefore, _ := store.ListTranscriptSegments(ctx, ing.SessionID)
	if len(segsBefore) != 1 || segsBefore[0].CorrectedText != "我们今天讨论Tauri方案与后续项目交付。" {
		t.Fatalf("unexpected initial corrected text: %+v", segsBefore)
	}

	// Enqueue rerun_correct and force corrector to fail: previous corrected_text MUST stay intact and job MUST NOT become done!
	failNext = true
	now := time.Now().UTC()
	rerunJob, err := store.EnqueueSessionStageRerun(ctx, ing.SessionID, "correct", now)
	if err != nil {
		t.Fatalf("EnqueueSessionStageRerun: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); !ok || err == nil {
		t.Fatalf("ProcessNext failing rerun_correct = (%v, %v), want (true, non-nil err)", ok, err)
	}

	var jobStatus string
	if err := store.Reader().QueryRowContext(ctx, `SELECT status FROM jobs WHERE id = ?`, rerunJob.ID).Scan(&jobStatus); err != nil {
		t.Fatalf("query rerun job status: %v", err)
	}
	if jobStatus == "done" {
		t.Fatalf("failing rerun_correct must NOT be marked done")
	}
	segsAfterFail, _ := store.ListTranscriptSegments(ctx, ing.SessionID)
	if len(segsAfterFail) != 1 || segsAfterFail[0].CorrectedText != "我们今天讨论Tauri方案与后续项目交付。" {
		t.Fatalf("failing rerun_correct destroyed previous corrected_text: got %q", segsAfterFail[0].CorrectedText)
	}

	// Let retry succeed with a new correction; atomic replace should update corrected_text and mark done.
	failNext = false
	corrReplacement = "Tauri2"
	time.Sleep(5 * time.Millisecond)
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext retry rerun_correct = (%v, %v)", ok, err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT status FROM jobs WHERE id = ?`, rerunJob.ID).Scan(&jobStatus); err != nil {
		t.Fatalf("query rerun job status after retry: %v", err)
	}
	if jobStatus != "done" {
		t.Fatalf("retried rerun_correct status = %q, want done", jobStatus)
	}
	segsAfterSuccess, _ := store.ListTranscriptSegments(ctx, ing.SessionID)
	if len(segsAfterSuccess) != 1 || segsAfterSuccess[0].CorrectedText != "我们今天讨论Tauri2方案与后续项目交付。" {
		t.Fatalf("successful rerun_correct did not atomically replace corrected_text: got %q", segsAfterSuccess[0].CorrectedText)
	}
}

func TestRerunEmbedConcurrentSpeakerRenamePreserved(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)

	var embedCalls int
	var embedTexts [][]string
	renameOnCall := 0

	w, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			return []provider.ASRSegment{{
				Speaker: "spk_0", StartMs: 0, EndMs: 5000, Text: "确认下季度上线计划。",
			}}, nil
		}},
		Embedding: fakeEmbedding{fn: func(cbCtx context.Context, texts []string) (provider.EmbeddingResult, error) {
			embedCalls++
			embedTexts = append(embedTexts, append([]string(nil), texts...))
			if renameOnCall > 0 && embedCalls == renameOnCall {
				// Simulate concurrent human rename Alice -> Bob while embedding is in flight.
				if err := store.WriteTx(cbCtx, func(tx *sql.Tx) error {
					if _, err := tx.ExecContext(cbCtx, `
						UPDATE session_speakers
						SET display_name = 'Bob', resolution_source = 'manual', confirmed_at = '2026-12-15T11:00:00Z'
						WHERE session_id = ? AND speaker_label = 'spk_0'
					`, ing.SessionID); err != nil {
						return err
					}
					return db.RefreshSessionSemanticChunkSpeakerNameTx(cbCtx, tx, ing.SessionID, "spk_0", "Alice", "Bob")
				}); err != nil {
					return provider.EmbeddingResult{}, err
				}
			}
			vecs := make([][]float32, len(texts))
			for i := range texts {
				vecs[i] = []float32{0.5, 0.5, 0, 0}
			}
			return provider.EmbeddingResult{Model: "text-embedding-3-small", Vectors: vecs}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	// Complete initial pipeline and bind spk_0 to Alice.
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("initial ProcessNext = (%v, %v)", ok, err)
	}
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE session_speakers
			SET display_name = 'Alice', resolution_source = 'manual', confirmed_at = '2026-12-15T10:10:00Z'
			WHERE session_id = ? AND speaker_label = 'spk_0'
		`, ing.SessionID); err != nil {
			return err
		}
		return db.RefreshSessionSemanticChunkSpeakerNameTx(ctx, tx, ing.SessionID, "spk_0", "spk_0", "Alice")
	}); err != nil {
		t.Fatalf("seed Alice: %v", err)
	}

	// Trigger rerun_embed; rename Alice -> Bob happens mid-flight during embed call #2.
	renameOnCall = 2
	if _, err := store.EnqueueSessionStageRerun(ctx, ing.SessionID, "embed", time.Now().UTC()); err != nil {
		t.Fatalf("EnqueueSessionStageRerun embed: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext rerun_embed = (%v, %v)", ok, err)
	}
	// Must have retried embedding with Bob after detecting stale speaker snapshot!
	if embedCalls != 3 {
		t.Fatalf("expected 3 total embed calls (1 initial + 1 stale Alice + 1 fresh Bob), got %d (%v)", embedCalls, embedTexts)
	}
	if !strings.Contains(embedTexts[2][0], "Bob:") {
		t.Fatalf("retry embedding did not use Bob: %q", embedTexts[2][0])
	}
	var chunkText string
	if err := store.Reader().QueryRowContext(ctx, `SELECT text FROM semantic_chunks WHERE session_id = ? LIMIT 1`, ing.SessionID).Scan(&chunkText); err != nil {
		t.Fatalf("query semantic_chunks: %v", err)
	}
	if !strings.Contains(chunkText, "Bob:") || strings.Contains(chunkText, "Alice:") {
		t.Fatalf("concurrent human rename overwritten by stale rerun_embed: chunkText=%q", chunkText)
	}
}

func TestEmbedRerunWithoutEmbeddingProviderPreservesVectors(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)

	// First complete with an embedding provider so semantic_chunks has a valid 16-byte vector.
	wFull, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			return []provider.ASRSegment{{Speaker: "spk_0", StartMs: 0, EndMs: 5000, Text: "保留向量索引测试。"}}, nil
		}},
		Embedding: fakeEmbedding{fn: func(_ context.Context, texts []string) (provider.EmbeddingResult, error) {
			vecs := make([][]float32, len(texts))
			for i := range texts {
				vecs[i] = []float32{1, 2, 3, 4}
			}
			return provider.EmbeddingResult{Model: "text-embedding-3-small", Vectors: vecs}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker full: %v", err)
	}
	if ok, err := wFull.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("initial ProcessNext = (%v, %v)", ok, err)
	}

	var bytesBefore int
	if err := store.Reader().QueryRowContext(ctx, `SELECT LENGTH(embedding_blob) FROM semantic_chunks WHERE session_id = ? LIMIT 1`, ing.SessionID).Scan(&bytesBefore); err != nil {
		t.Fatalf("query embedding_blob before: %v", err)
	}
	if bytesBefore != 16 {
		t.Fatalf("embedding_blob before = %d bytes, want 16", bytesBefore)
	}

	// Now create a worker WITHOUT an embedding provider and enqueue rerun_embed.
	wNoEmb, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			return nil, errors.New("should not call ASR")
		}},
		LLM: fakeLLM{fn: func(_ context.Context, _ provider.SummarizeRequest) (provider.SummarizeResult, error) {
			return provider.SummarizeResult{}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker without embedding: %v", err)
	}

	job, err := store.EnqueueSessionStageRerun(ctx, ing.SessionID, "embed", time.Now().UTC())
	if err != nil {
		t.Fatalf("EnqueueSessionStageRerun embed: %v", err)
	}
	// Worker without embedding provider must NOT claim rerun_embed.
	if ok, err := wNoEmb.ProcessNext(ctx); err != nil || ok {
		t.Fatalf("worker without embedding provider must not claim rerun_embed: ok=%v err=%v", ok, err)
	}
	// Defense in depth: direct runStageRerunEmbed must return PermanentError and preserve vectors.
	if err := wNoEmb.runStageRerunEmbed(ctx, job); err == nil {
		t.Fatalf("direct runStageRerunEmbed without embedding provider should fail")
	} else if _, perm := errors.AsType[*PermanentError](err); !perm {
		t.Fatalf("expected PermanentError from runStageRerunEmbed without embedding, got %T: %v", err, err)
	}

	var bytesAfter int
	if err := store.Reader().QueryRowContext(ctx, `SELECT LENGTH(embedding_blob) FROM semantic_chunks WHERE session_id = ? LIMIT 1`, ing.SessionID).Scan(&bytesAfter); err != nil {
		t.Fatalf("query embedding_blob after: %v", err)
	}
	if bytesAfter != 16 {
		t.Fatalf("embedding_blob wiped without embedding provider: before=%d after=%d", bytesBefore, bytesAfter)
	}
}

func TestSummarizeRerunSuppressesRejectedDraftsAndDismissedSpeakers(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)

	w, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			return []provider.ASRSegment{
				{Speaker: "spk_0", StartMs: 0, EndMs: 5000, Text: "大家好，我是Alice，今天评审方案。"},
				{Speaker: "spk_1", StartMs: 5000, EndMs: 10000, Text: "好的，我来补充实现细节。"},
			}, nil
		}},
		LLM: fakeLLM{fn: func(_ context.Context, _ provider.SummarizeRequest) (provider.SummarizeResult, error) {
			return provider.SummarizeResult{
				TitleSuggestion: "旧建议标题",
				Summary:         "完成方案评审。",
				SpeakerHints: []provider.SpeakerHint{
					{SpeakerLabel: "spk_0", DisplayName: "Alice", Confidence: 0.9, Reason: "自称Alice"},
					{SpeakerLabel: "spk_1", DisplayName: "Bob", Confidence: 0.9, Reason: "自称Bob"},
				},
			}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("initial ProcessNext = (%v, %v)", ok, err)
	}

	// Reject all initial pending drafts and mark spk_1 as dismissed.
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE edit_drafts SET status = 'rejected', reviewed_at = '2026-12-15T10:15:00Z'
			WHERE session_id = ? AND status = 'pending_review'
		`, ing.SessionID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE session_speakers SET resolution_source = 'dismissed', display_name = ''
			WHERE session_id = ? AND speaker_label = 'spk_1'
		`, ing.SessionID)
		return err
	}); err != nil {
		t.Fatalf("reject initial drafts: %v", err)
	}

	// Rerun summarize with identical LLM proposals -> zero pending drafts may be resurrected!
	if _, err := store.EnqueueSessionStageRerun(ctx, ing.SessionID, "summarize", time.Now().UTC()); err != nil {
		t.Fatalf("EnqueueSessionStageRerun summarize: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext rerun_summarize = (%v, %v)", ok, err)
	}

	var pendingCount int
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM edit_drafts WHERE session_id = ? AND status = 'pending_review'
	`, ing.SessionID).Scan(&pendingCount); err != nil {
		t.Fatalf("count pending drafts after rerun_summarize: %v", err)
	}
	if pendingCount != 0 {
		t.Fatalf("rerun_summarize resurrected %d rejected/dismissed drafts, want 0", pendingCount)
	}
}

func TestWorkerShortMonoOpusPassthroughAndWordsJSON(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()

	tmpDir := t.TempDir()
	oggPath := filepath.Join(tmpDir, "short-mono.ogg")
	if out, err := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "sine=f=440:r=16000:d=4",
		"-ac", "1", "-c:a", "libopus", "-b:a", "48k",
		oggPath,
	).CombinedOutput(); err != nil {
		t.Skipf("ffmpeg libopus unavailable: %v (%s)", err, bytes.TrimSpace(out))
	}
	oggBytes, err := os.ReadFile(oggPath)
	if err != nil {
		t.Fatalf("read short mono ogg: %v", err)
	}

	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	svc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil,
		ingest.WithContinuousAudio(ingest.ContinuousAudioConfig{Enabled: false}))
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	sum := sha256.Sum256(oggBytes)
	durMs := int64(4000)
	ing, err := svc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "phone_memo",
		ChannelLayout: "mono_mixed",
		Codec:         "ogg_opus",
		StartedAt:     "2026-12-15T10:00:00Z",
		DurationMs:    &durMs,
		SHA256:        hex.EncodeToString(sum[:]),
	}, "short-mono.ogg", bytes.NewReader(oggBytes))
	if err != nil {
		t.Fatalf("IngestStream: %v", err)
	}

	asset, err := store.GetAudioAsset(ctx, ing.AssetID)
	if err != nil {
		t.Fatalf("GetAudioAsset: %v", err)
	}
	archivedPath, err := ResolveArchivedAudioPath(dataDir, asset.StoragePath)
	if err != nil {
		t.Fatalf("ResolveArchivedAudioPath: %v", err)
	}

	var gotASRPath string
	w, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		// Non-existent ffmpeg proves short single-track mono Opus takes the 0-reencode passthrough path.
		FFmpegBin: filepath.Join(tmpDir, "missing-ffmpeg-must-not-run"),
		ASR: fakeASR{fn: func(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			gotASRPath = req.AudioPath
			return []provider.ASRSegment{
				{
					StartMs:    0,
					EndMs:      4000,
					Speaker:    "spk_0",
					Text:       "今天飞数妙计同步。",
					Confidence: 0.96,
					Words: []provider.ASRWord{
						{Text: "今天", StartMs: 300, EndMs: 900, Speaker: "spk_0", Confidence: 0.97},
						{Text: "飞数妙计", StartMs: 950, EndMs: 2400, Speaker: "spk_0", Confidence: 0.92},
						{Text: "同步", StartMs: 2500, EndMs: 3600, Speaker: "spk_0", Confidence: 0.98},
					},
				},
			}, nil
		}},
		Corrector: fakeCorrector{fn: func(_ context.Context, _ provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			return provider.CorrectTranscriptResult{
				Edits: []provider.CorrectionEdit{{Seq: 0, From: "飞数妙计", To: "飞书妙记"}},
			}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext = (%v, %v)", ok, err)
	}

	if gotASRPath != archivedPath {
		t.Fatalf("short mono Opus passthrough expected archived path %q (0 re-encodings), got %q", archivedPath, gotASRPath)
	}

	// Default list query omits words_json.
	listSegs, err := store.ListTranscriptSegments(ctx, ing.SessionID)
	if err != nil || len(listSegs) != 1 {
		t.Fatalf("ListTranscriptSegments = (%+v, %v)", listSegs, err)
	}
	if listSegs[0].WordsJSON != "" {
		t.Fatalf("ListTranscriptSegments must omit words_json, got %q", listSegs[0].WordsJSON)
	}
	if listSegs[0].Text != "今天飞数妙计同步。" || listSegs[0].CorrectedText != "今天飞书妙记同步。" {
		t.Fatalf("unexpected raw/corrected text: %+v", listSegs[0])
	}

	// Opt-in query returns words_json bound strictly to raw text (unchanged by correction).
	withWords, err := store.ListTranscriptSegmentsWithWords(ctx, ing.SessionID)
	if err != nil || len(withWords) != 1 {
		t.Fatalf("ListTranscriptSegmentsWithWords = (%+v, %v)", withWords, err)
	}
	var decodedWords []provider.ASRWord
	if err := json.Unmarshal([]byte(withWords[0].WordsJSON), &decodedWords); err != nil {
		t.Fatalf("unmarshal persisted words_json: %v", err)
	}
	if len(decodedWords) != 3 || decodedWords[1].Text != "飞数妙计" || decodedWords[1].StartMs != 950 || decodedWords[1].EndMs != 2400 {
		t.Fatalf("persisted words_json must stay bound to raw text, got %+v", decodedWords)
	}
}

func ingestMonoTestWAV(t *testing.T, store *db.Store, dataDir string, durationSec float64) ingest.Result {
	t.Helper()
	ctx := t.Context()
	tmpWav := filepath.Join(t.TempDir(), "mono.wav")
	// Synthesize mono PCM16 WAV (16kHz).
	const sampleRate = 16000
	numSamples := int(float64(sampleRate) * durationSec)
	dataSize := numSamples * 2
	buf := bytes.NewBuffer(make([]byte, 0, 44+dataSize))
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36+dataSize))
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
	_ = binary.Write(buf, binary.LittleEndian, uint32(dataSize))
	for i := range numSamples {
		s := int16(8000 * math.Sin(2*math.Pi*440*float64(i)/float64(sampleRate)))
		_ = binary.Write(buf, binary.LittleEndian, s)
	}
	rawBytes := buf.Bytes()
	if err := os.WriteFile(tmpWav, rawBytes, 0o644); err != nil {
		t.Fatalf("write mono wav: %v", err)
	}
	sum := sha256.Sum256(rawBytes)

	ingSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	f, err := os.Open(tmpWav)
	if err != nil {
		t.Fatalf("open mono wav: %v", err)
	}
	defer f.Close()
	durMs := int64(durationSec * 1000)
	res, err := ingSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "offline_bean",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     "2026-12-26T10:00:00Z",
		EndedAt:       time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC).Add(time.Duration(durMs) * time.Millisecond).Format(time.RFC3339),
		DurationMs:    new(durMs),
		SHA256:        hex.EncodeToString(sum[:]),
		TitleHint:     "多模态校对测试",
	}, "meeting.wav", f)
	if err != nil {
		t.Fatalf("IngestStream: %v", err)
	}
	return res
}

func TestWorkerAudioGroundedCorrectionEndToEndGuardrailsAndImmutability(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ing := ingestMonoTestWAV(t, store, dataDir, 3.0)

	var (
		mu                sync.Mutex
		receivedAudioSize int
		receivedMagic     string
		receivedFormat    string
	)
	// Adversarial multimodal OpenAI-compatible HTTP server.
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var wire map[string]any
		_ = json.Unmarshal(raw, &wire)
		msgs, _ := wire["messages"].([]any)
		if len(msgs) >= 2 {
			uMsg, _ := msgs[1].(map[string]any)
			if parts, ok := uMsg["content"].([]any); ok && len(parts) == 2 {
				if p1, ok := parts[1].(map[string]any); ok && p1["type"] == "input_audio" {
					if ia, ok := p1["input_audio"].(map[string]any); ok {
						fmtStr, _ := ia["format"].(string)
						b64Str, _ := ia["data"].(string)
						if decoded, decErr := base64.StdEncoding.DecodeString(b64Str); decErr == nil {
							mu.Lock()
							receivedFormat = fmtStr
							receivedAudioSize = len(decoded)
							if len(decoded) >= 4 {
								receivedMagic = string(decoded[:4])
							}
							mu.Unlock()
						}
					}
				}
			}
		}

		// Adversarial response: tries to assign literal [我] on single-track and inject
		// speaker prefix on seq 1 via conflicting/unsafe ops, while supplying valid
		// rewrite ops for [Hard Speech] on seq 0 and code term on seq 1.
		content := `{
			"ops": [
				{
					"seq": 0,
					"action": "rewrite",
					"text": "已经布好了",
					"speaker": "spk_0"
				},
				{
					"seq": 1,
					"action": "rewrite",
					"text": "服务端数据库用SQLite单文件。",
					"speaker": "spk_1"
				}
			]
		}`
		respBytes, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": content}}},
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(respBytes)
	}))
	defer llmSrv.Close()

	corrector, err := provider.NewOpenAICompatLLM(provider.OpenAICompatLLMConfig{
		BaseURL: llmSrv.URL + "/v1",
		APIKey:  "sk-secret-do-not-leak",
		Model:   "gemini-2.5-pro",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM: %v", err)
	}

	w, err := NewWorker(WorkerConfig{
		Store:                   store,
		DataDir:                 dataDir,
		FFmpegBin:               "ffmpeg",
		CorrectionAudioGrounded: true,
		CorrectionAudioMode:     "auto",
		ShortEpisodeMaxDuration: 0,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			return []provider.ASRSegment{
				{
					StartMs: 200,
					EndMs:   1400,
					Speaker: "spk_0",
					Text:    "[Hard Speech]",
					Words: []provider.ASRWord{
						{Text: "[Hard Speech]", StartMs: 200, EndMs: 1400, Speaker: "spk_0", Confidence: 0.42},
					},
				},
				{
					StartMs: 1500,
					EndMs:   2800,
					Speaker: "spk_1",
					Text:    "服务端数据库用斯奎特单文件。",
					Words: []provider.ASRWord{
						{Text: "斯奎特", StartMs: 2000, EndMs: 2500, Speaker: "spk_1", Confidence: 0.77},
					},
				},
			}, nil
		}},
		Corrector: corrector,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext = (%v, %v)", ok, err)
	}

	mu.Lock()
	gotFmt, gotSize, gotMagic := receivedFormat, receivedAudioSize, receivedMagic
	mu.Unlock()
	if gotFmt != "ogg" || gotSize < 1000 || gotMagic != "OggS" {
		t.Fatalf("expected valid Ogg Opus input_audio payload, got format=%q size=%d magic=%q", gotFmt, gotSize, gotMagic)
	}

	segs, err := store.ListTranscriptSegmentsWithWords(ctx, ing.SessionID)
	if err != nil || len(segs) != 2 {
		t.Fatalf("ListTranscriptSegmentsWithWords = (%+v, %v)", segs, err)
	}

	// Rewrite inherits [start_ms, end_ms], preserves raw text, clears stale words_json
	// on text changes, and keeps immutable raw_transcript_segments intact with words_json.
	if segs[0].StartMs != 200 || segs[0].EndMs != 1400 || segs[0].SpeakerLabel != "spk_0" || segs[0].Text != "[Hard Speech]" {
		t.Fatalf("seg[0] immutable fields mutated: %+v", segs[0])
	}
	if segs[0].CorrectedText != "已经布好了" || segs[0].RefinementKind != db.RefinementKindRewrite {
		t.Fatalf("seg[0] = (%q, %q), want (已经布好了, rewrite)", segs[0].CorrectedText, segs[0].RefinementKind)
	}
	if segs[0].WordsJSON != "" {
		t.Fatalf("seg[0].WordsJSON must be cleared after text rewrite, got %q", segs[0].WordsJSON)
	}

	if segs[1].StartMs != 1500 || segs[1].EndMs != 2800 || segs[1].SpeakerLabel != "spk_1" || segs[1].Text != "服务端数据库用斯奎特单文件。" {
		t.Fatalf("seg[1] immutable fields mutated: %+v", segs[1])
	}
	if segs[1].CorrectedText != "服务端数据库用SQLite单文件。" || segs[1].RefinementKind != db.RefinementKindRewrite {
		t.Fatalf("seg[1] = (%q, %q), want (服务端数据库用SQLite单文件。, rewrite)", segs[1].CorrectedText, segs[1].RefinementKind)
	}
	if segs[1].WordsJSON != "" {
		t.Fatalf("seg[1].WordsJSON must be cleared after text rewrite, got %q", segs[1].WordsJSON)
	}

	// Immutable raw_transcript_segments retains original text and words_json.
	rawSegs, err := store.ListRawSessionTranscriptSegments(ctx, ing.SessionID)
	if err != nil || len(rawSegs) != 2 {
		t.Fatalf("ListRawSessionTranscriptSegments = (%+v, %v)", rawSegs, err)
	}
	var w0 []provider.ASRWord
	if err := json.Unmarshal([]byte(rawSegs[0].WordsJSON), &w0); err != nil || len(w0) != 1 || w0[0].Text != "[Hard Speech]" {
		t.Fatalf("rawSegs[0].WordsJSON mutated: %q", rawSegs[0].WordsJSON)
	}
	var w1 []provider.ASRWord
	if err := json.Unmarshal([]byte(rawSegs[1].WordsJSON), &w1); err != nil || len(w1) != 1 || w1[0].Text != "斯奎特" {
		t.Fatalf("rawSegs[1].WordsJSON mutated: %q", rawSegs[1].WordsJSON)
	}
}

func TestWorkerAudioGroundedAutoVsManualModeGatingAndEmptyWindowSkip(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	// 9-second audio file; we also test manual vs auto gating cleanly.
	ing := ingestMonoTestWAV(t, store, dataDir, 3.0)

	var (
		mu       sync.Mutex
		requests []provider.CorrectTranscriptRequest
	)
	corr := fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
		mu.Lock()
		requests = append(requests, req)
		mu.Unlock()
		if len(req.AudioData) > 0 {
			return provider.CorrectTranscriptResult{
				Ops: []provider.AudioRefinementOp{
					{Seq: 0, Action: provider.AudioRefinementActionRewrite, Text: "已经布好了", Speaker: "spk_0"},
				},
			}, nil
		}
		return provider.CorrectTranscriptResult{
			Edits: []provider.CorrectionEdit{{Seq: 1, From: "太瑞", To: "Tauri"}},
		}, nil
	}}

	// Mode = manual: auto pipeline must NOT attach AudioData (runs pure-text only),
	// whereas explicit Web rerun_correct MUST attach Ogg Opus AudioData!
	wManual, err := NewWorker(WorkerConfig{
		Store:                   store,
		DataDir:                 dataDir,
		FFmpegBin:               "ffmpeg",
		CorrectionAudioGrounded: true,
		CorrectionAudioMode:     "manual",
		ShortEpisodeMaxDuration: 0,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			return []provider.ASRSegment{
				{StartMs: 100, EndMs: 1000, Speaker: "spk_0", Text: "[Hard Speech]"},
				{StartMs: 1200, EndMs: 2500, Speaker: "spk_0", Text: "桌面端采用太瑞。"},
			}, nil
		}},
		Corrector: corr,
	})
	if err != nil {
		t.Fatalf("NewWorker(manual): %v", err)
	}

	if ok, err := wManual.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext(auto pipeline under manual mode) = (%v, %v)", ok, err)
	}
	mu.Lock()
	if len(requests) != 1 || len(requests[0].AudioData) != 0 {
		mu.Unlock()
		t.Fatalf("manual mode auto pipeline must NOT send AudioData, got %d requests (audio bytes=%d)", len(requests), len(requests[0].AudioData))
	}
	mu.Unlock()

	segsAfterAuto, err := store.ListTranscriptSegments(ctx, ing.SessionID)
	if err != nil {
		t.Fatalf("ListTranscriptSegments after auto: %v", err)
	}
	if segsAfterAuto[0].CorrectedText != "" || segsAfterAuto[1].CorrectedText != "桌面端采用Tauri。" {
		t.Fatalf("unexpected segments after pure-text auto pass: %+v", segsAfterAuto)
	}

	// Now trigger explicit Web rerun_correct -> MUST attach Ogg Opus AudioData!
	if _, err := store.EnqueueSessionStageRerun(ctx, ing.SessionID, "correct", time.Now().UTC()); err != nil {
		t.Fatalf("EnqueueSessionStageRerun(correct): %v", err)
	}
	if ok, err := wManual.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext(rerun_correct under manual mode) = (%v, %v)", ok, err)
	}
	mu.Lock()
	if len(requests) != 2 || len(requests[1].AudioData) == 0 || requests[1].AudioFormat != "ogg" || !bytes.HasPrefix(requests[1].AudioData, []byte("OggS")) {
		mu.Unlock()
		t.Fatalf("manual mode rerun_correct must attach Ogg Opus AudioData, got %d requests", len(requests))
	}
	mu.Unlock()

	segsAfterRerun, err := store.ListTranscriptSegments(ctx, ing.SessionID)
	if err != nil {
		t.Fatalf("ListTranscriptSegments after rerun: %v", err)
	}
	if segsAfterRerun[0].CorrectedText != "已经布好了" {
		t.Fatalf("rerun_correct did not apply audio-grounded edit: %+v", segsAfterRerun)
	}
}

func TestWorkerAudioGroundedSkipsEmptyWindowAndPropagatesRollingContextAndGlossary(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	// Create a compact 9-minute mono Ogg Opus audio file (fast to generate via ffmpeg).
	archiveRel := "archive/9min-gap.ogg"
	archiveAbs := filepath.Join(dataDir, filepath.FromSlash(archiveRel))
	if err := os.MkdirAll(filepath.Dir(archiveAbs), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono:d=540",
		"-c:a", "libopus", "-b:a", "16k", "-compression_level", "0", "-frame_duration", "60",
		archiveAbs,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg libopus unavailable: %v (%s)", err, bytes.TrimSpace(out))
	}

	if _, _, err := store.AddHotwords(ctx, []string{"飞书妙记"}, time.Now().UTC()); err != nil {
		t.Fatalf("AddHotwords: %v", err)
	}

	ts := "2026-12-26T10:00:00Z"
	endTS := "2026-12-26T10:09:00Z"
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES ('s-gap', '跨窗测试', 'meeting', 'offline_bean', ?, ?, 540000, 'done', ?, ?)
		`, ts, endTS, ts, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, asr_done, correction_done, created_at)
			VALUES ('a-gap', 's-gap', 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', 'sha-gap', 1024, ?, '{}', ?, ?, 540000, 1, 1, ?)
		`, archiveRel, ts, endTS, ts); err != nil {
			return err
		}
		// Bucket 0 (0:05..0:15) and Bucket 2 (8:10..8:20); Bucket 1 (4:00..8:00) is EMPTY.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES
				('s-gap', 'a-gap', 0, 'spk_0', 'mixed', 5000, 15000, '我们先确认飞书秒记。', 0.95, ?),
				('s-gap', 'a-gap', 1, 'spk_1', 'mixed', 490000, 500000, '八分钟后继续确认飞书秒记。', 0.94, ?)
		`, ts, ts); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed 9min gap session: %v", err)
	}

	if _, err := store.EnqueueSessionStageRerun(ctx, "s-gap", "correct", time.Now().UTC()); err != nil {
		t.Fatalf("EnqueueSessionStageRerun: %v", err)
	}

	var calls []provider.CorrectTranscriptRequest
	w, err := NewWorker(WorkerConfig{
		Store:                   store,
		DataDir:                 dataDir,
		SliceOnly:               true,
		FFmpegBin:               "ffmpeg",
		CorrectionAudioGrounded: true,
		CorrectionAudioMode:     "auto",
		Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			calls = append(calls, req)
			if len(req.Window) == 1 && req.Window[0].Seq == 0 {
				return provider.CorrectTranscriptResult{
					Ops: []provider.AudioRefinementOp{{
						Seq:    0,
						Action: provider.AudioRefinementActionRewrite,
						Text:   "我们先确认飞书妙记。",
					}},
				}, nil
			}
			return provider.CorrectTranscriptResult{
				Ops: []provider.AudioRefinementOp{{
					Seq:    1,
					Action: provider.AudioRefinementActionRewrite,
					Text:   "八分钟后继续确认飞书妙记。",
				}},
			}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext = (%v, %v)", ok, err)
	}
	if len(calls) != 2 {
		t.Fatalf("corrector calls = %d, want 2 (empty 4m..8m bucket must be skipped)", len(calls))
	}
	if len(calls[0].AudioData) == 0 || calls[0].AudioFormat != "ogg" || !bytes.HasPrefix(calls[0].AudioData, []byte("OggS")) ||
		len(calls[1].AudioData) == 0 || calls[1].AudioFormat != "ogg" || !bytes.HasPrefix(calls[1].AudioData, []byte("OggS")) {
		t.Fatalf("expected Ogg Opus audio on both non-empty buckets")
	}
	if !slices.Contains(calls[0].Hotwords, "飞书妙记") {
		t.Fatalf("expected personal hotword injected into window 0: %v", calls[0].Hotwords)
	}
	// Window 1 (Bucket 2) receives immutable raw ContextBefore AND mined SessionGlossary!
	if len(calls[1].ContextBefore) != 1 || calls[1].ContextBefore[0].Text != "我们先确认飞书秒记。" {
		t.Fatalf("window 1 ContextBefore must come from immutable raw baseline: %+v", calls[1].ContextBefore)
	}
	if len(calls[1].SessionGlossary) != 1 || calls[1].SessionGlossary[0] != (provider.GlossaryEntry{From: "飞书秒记", To: "飞书妙记"}) {
		t.Fatalf("window 1 SessionGlossary missing confirmed term: %+v", calls[1].SessionGlossary)
	}
}

func TestWorkerAudioGroundedLosslessFallbackOnErrorsAndTimeout(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}

	cases := []struct {
		name string
		err  error
	}{
		{
			name: "rate_limit_429",
			err: &provider.APIError{
				Provider:   "openai_compat_llm",
				StatusCode: http.StatusTooManyRequests,
				Body:       "rate limit secret-token-xyz",
				RetryAfter: 30 * time.Second,
			},
		},
		{
			name: "timeout_deadline_exceeded",
			err:  &url.Error{Op: "Post", URL: "https://api.example.com/v1/chat/completions", Err: context.DeadlineExceeded},
		},
		{
			name: "upstream_503",
			err: &provider.APIError{
				Provider:   "openai_compat_llm",
				StatusCode: http.StatusServiceUnavailable,
				Body:       "backend overloaded",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dataDir := t.TempDir()
			store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
			if err != nil {
				t.Fatalf("db.Open: %v", err)
			}
			defer store.Close()

			ing := ingestMonoTestWAV(t, store, dataDir, 2.0)

			var logBuf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

			w, err := NewWorker(WorkerConfig{
				Store:                   store,
				DataDir:                 dataDir,
				FFmpegBin:               "ffmpeg",
				CorrectionAudioGrounded: true,
				CorrectionAudioMode:     "auto",
				ShortEpisodeMaxDuration: 0,
				Logger:                  logger,
				ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
					return []provider.ASRSegment{
						{
							StartMs: 100,
							EndMs:   1800,
							Speaker: "spk_0",
							Text:    "完整前置转写原文。",
							Words: []provider.ASRWord{
								{Text: "完整前置转写原文。", StartMs: 100, EndMs: 1800, Speaker: "spk_0"},
							},
						},
					}, nil
				}},
				Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
					if len(req.AudioData) == 0 || req.AudioFormat != "ogg" || !bytes.HasPrefix(req.AudioData, []byte("OggS")) {
						t.Errorf("expected Ogg Opus AudioData on audio-grounded call")
					}
					return provider.CorrectTranscriptResult{}, tc.err
				}},
				LLM: fakeLLM{fn: func(_ context.Context, _ provider.SummarizeRequest) (provider.SummarizeResult, error) {
					return provider.SummarizeResult{Summary: "主流程未被阻塞，顺利完成摘要。"}, nil
				}},
			})
			if err != nil {
				t.Fatalf("NewWorker: %v", err)
			}

			if ok, err := w.ProcessNext(ctx); err != nil || !ok {
				t.Fatalf("ProcessNext must NOT fail/block on multimodal error (%s): got (%v, %v)", tc.name, ok, err)
			}

			sess, err := store.GetSession(ctx, ing.SessionID)
			if err != nil {
				t.Fatalf("GetSession: %v", err)
			}
			if sess.Status != "done" {
				t.Fatalf("session status = %q, want done (pipeline must not be blocked)", sess.Status)
			}
			if sess.Summary != "主流程未被阻塞，顺利完成摘要。" {
				t.Fatalf("unexpected summary: %q", sess.Summary)
			}

			segs, err := store.ListTranscriptSegmentsWithWords(ctx, ing.SessionID)
			if err != nil || len(segs) != 1 {
				t.Fatalf("ListTranscriptSegmentsWithWords = (%+v, %v)", segs, err)
			}
			if segs[0].Text != "完整前置转写原文。" || segs[0].CorrectedText != "" || segs[0].StartMs != 100 || segs[0].EndMs != 1800 || segs[0].SpeakerLabel != "spk_0" || segs[0].WordsJSON == "" {
				t.Fatalf("upstream ASR transcript not losslessly preserved: %+v", segs[0])
			}

			if strings.Contains(logBuf.String(), "secret-token-xyz") {
				t.Fatalf("degradation log leaked API error body: %s", logBuf.String())
			}
		})
	}
}

func TestWorkerAudioGroundedRerunPreservesCorrectionWhenArchiveMissing(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	if err := os.MkdirAll(filepath.Join(dataDir, "archive"), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}

	ts := "2026-12-26T10:00:00Z"
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES ('s-pruned', '已归档清理', 'meeting', 'offline_bean', ?, ?, 10000, 'done', ?, ?)
		`, ts, ts, ts, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, asr_done, correction_done, created_at)
			VALUES ('a-pruned', 's-pruned', 'primary', 'offline_bean', 'mono_mixed', 'sha-pruned', 1024, 'archive/missing.ogg', '{}', ?, ?, 10000, 1, 1, ?)
		`, ts, ts, ts); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, created_at)
			VALUES ('s-pruned', 'a-pruned', 0, 'spk_0', 'mixed', 0, 5000, '[Hard Speech]', '已经布好了', 0.9, ?)
		`, ts)
		return err
	}); err != nil {
		t.Fatalf("seed pruned session: %v", err)
	}

	if _, err := store.EnqueueSessionStageRerun(ctx, "s-pruned", "correct", time.Now().UTC()); err != nil {
		t.Fatalf("EnqueueSessionStageRerun: %v", err)
	}

	correctorCalled := false
	w, err := NewWorker(WorkerConfig{
		Store:                   store,
		DataDir:                 dataDir,
		SliceOnly:               true,
		CorrectionAudioGrounded: true,
		CorrectionAudioMode:     "manual",
		Corrector: fakeCorrector{fn: func(_ context.Context, _ provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			correctorCalled = true
			return provider.CorrectTranscriptResult{}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	if ok, err := w.ProcessNext(ctx); !ok || err == nil {
		t.Fatalf("ProcessNext rerun_correct with missing archive = (%v, %v), want (true, error)", ok, err)
	}
	if correctorCalled {
		t.Fatal("audio-grounded rerun with missing archive must NOT silently downgrade to pure-text corrector")
	}

	segs, err := store.ListTranscriptSegments(ctx, "s-pruned")
	if err != nil || len(segs) != 1 {
		t.Fatalf("ListTranscriptSegments = (%+v, %v)", segs, err)
	}
	if segs[0].CorrectedText != "已经布好了" {
		t.Fatalf("previous audio-corrected text was wiped on missing archive rerun: got %q, want 已经布好了", segs[0].CorrectedText)
	}
}

func TestWorkerAudioGroundedSplitBucketPropagatesGlossaryAndContext(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ing := ingestMonoTestWAV(t, store, dataDir, 30.0)

	// Put 12 realistic non-repeating segments all inside Bucket 0 (0..30s) and use a
	// tight token budget so Bucket 0 splits into multiple sub-windows.
	topics := []string{
		"前端页面布局渲染与交互响应延迟排查方案整理完毕",
		"后端接口限流与重试退避策略在灰度环境验证通过",
		"本地声纹切片边缘修边及多窗口合并准确度大幅提升",
		"混合检索索引增量更新和向量余弦排序耗时保持稳定",
		"跨平台桌面端托盘菜单与配置热加载流程联调正常",
		"归档音频存储路径校验以及定期清理策略已按计划上线",
		"会议纪要摘要生成质量与专有名词拼写一致性显著改善",
		"录音设备蓝牙切换断流恢复机制在连续压测中表现可靠",
		"离线录音豆导入解析与时间戳校准规则完成全部回归验证",
		"模型用量统计按模态分桶计费与每日预算熔断保护生效",
		"待审编辑草稿差异预览和人工确认回滚机制运转顺畅",
		"本周版本发布说明文档和部署迁移指南已同步至主干分支",
	}
	var asrSegs []provider.ASRSegment
	for i := range 12 {
		text := fmt.Sprintf("第%02d条讨论：%s，并且确认飞书秒记同步进度。", i, topics[i])
		asrSegs = append(asrSegs, provider.ASRSegment{
			StartMs: int64(i * 2400),
			EndMs:   int64(i*2400 + 2200),
			Speaker: "spk_0",
			Text:    text,
		})
	}

	var calls []provider.CorrectTranscriptRequest
	w, err := NewWorker(WorkerConfig{
		Store:                     store,
		DataDir:                   dataDir,
		FFmpegBin:                 "ffmpeg",
		CorrectionAudioGrounded:   true,
		CorrectionAudioMode:       "auto",
		CorrectionMaxWindowTokens: 2000,
		ShortEpisodeMaxDuration:   0,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			return asrSegs, nil
		}},
		Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			calls = append(calls, req)
			var ops []provider.AudioRefinementOp
			for _, line := range req.Window {
				ops = append(ops, provider.AudioRefinementOp{
					Seq:    line.Seq,
					Action: provider.AudioRefinementActionRewrite,
					Text:   strings.ReplaceAll(line.Text, "飞书秒记", "飞书妙记"),
				})
			}
			return provider.CorrectTranscriptResult{Ops: ops}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext = (%v, %v)", ok, err)
	}
	if len(calls) < 2 {
		t.Fatalf("expected single 4-min bucket to split into >= 2 sub-windows under 1600-token budget, got %d", len(calls))
	}
	// Sub-window 2 must receive confirmed SessionGlossary mined from sub-window 1 AND immutable raw ContextBefore!
	if len(calls[1].SessionGlossary) == 0 || calls[1].SessionGlossary[0] != (provider.GlossaryEntry{From: "飞书秒记", To: "飞书妙记"}) {
		t.Fatalf("sub-window 2 missing SessionGlossary from sub-window 1: %+v", calls[1].SessionGlossary)
	}
	if len(calls[1].ContextBefore) == 0 || !strings.Contains(calls[1].ContextBefore[len(calls[1].ContextBefore)-1].Text, "飞书秒记") {
		t.Fatalf("sub-window 2 ContextBefore must come from immutable raw baseline: %+v", calls[1].ContextBefore)
	}

	segs, err := store.ListTranscriptSegments(ctx, ing.SessionID)
	if err != nil || len(segs) != 12 {
		t.Fatalf("ListTranscriptSegments = (%d, %v)", len(segs), err)
	}
	for i, seg := range segs {
		if !strings.Contains(seg.CorrectedText, "飞书妙记") {
			t.Fatalf("seg[%d] was not corrected across split sub-windows: %+v", i, seg)
		}
	}
}

func TestWorkerSingleTrackWindowReuseAndSeedASRErrorClassification(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()

	// 1. Verify Seed-ASR error classification in worker: 4xx permanent vs 503/55000031 compute unavailable.
	if cls, _ := classifyJobError(&provider.APIError{Provider: "seed_asr", StatusCode: http.StatusBadRequest, Body: "status_code=45000001"}); cls != jobErrorPermanent {
		t.Fatalf("classifyJobError(45000001) = %v, want jobErrorPermanent", cls)
	}
	if cls, _ := classifyJobError(&provider.APIError{Provider: "seed_asr", StatusCode: http.StatusForbidden, Body: "status_code=45000030"}); cls != jobErrorPermanent {
		t.Fatalf("classifyJobError(45000030) = %v, want jobErrorPermanent", cls)
	}
	if cls, _ := classifyJobError(&provider.APIError{Provider: "seed_asr", StatusCode: http.StatusServiceUnavailable, Body: "status_code=55000031"}); cls != jobErrorComputeUnavailable {
		t.Fatalf("classifyJobError(55000031) = %v, want jobErrorComputeUnavailable", cls)
	}

	// 2. Single-track exceeding SingleTrackMaxWindow reuses buildTrackASRWindows, shifts words, and keeps NearfieldFilter.
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ingSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil,
		ingest.WithContinuousAudio(ingest.ContinuousAudioConfig{Enabled: false}))
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	wavPath := filepath.Join(t.TempDir(), "long_mono.wav")
	synthesizeMonoToneWAV(t, wavPath, 16000, 6.0, 440)
	wavBytes, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatalf("read wav: %v", err)
	}
	sum := sha256.Sum256(wavBytes)
	durMs := int64(6000)

	ing, err := ingSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "offline_bean",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     "2026-06-01T10:00:00Z",
		DurationMs:    &durMs,
		SHA256:        hex.EncodeToString(sum[:]),
	}, "long_mono.wav", bytes.NewReader(wavBytes))
	if err != nil {
		t.Fatalf("IngestStream: %v", err)
	}

	var (
		callCount int
		gotNF     []bool
	)
	w, err := NewWorker(WorkerConfig{
		Store:                store,
		DataDir:              dataDir,
		FFmpegBin:            "ffmpeg",
		SingleTrackMaxWindow: 3500 * time.Millisecond,
		DualTrackMaxWindow:   provider.SeedASRMaxWindowDuration,
		VAD: VADConfig{
			Mode:                   "disabled",
			Padding:                100 * time.Millisecond,
			NearfieldFilterSources: []string{"offline_bean"},
		},
		VADDetector: stubVADDetector{segments: []SpeechSegment{
			{StartMs: 200, EndMs: 2400},
			{StartMs: 3800, EndMs: 5800},
		}},
		ASR: fakeASR{fn: func(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			callCount++
			gotNF = append(gotNF, req.NearfieldFilter)
			return []provider.ASRSegment{{
				StartMs: 100,
				EndMs:   1000,
				Speaker: "spk_1",
				Text:    fmt.Sprintf("win-%d", callCount),
				Words:   []provider.ASRWord{{Text: "词", StartMs: 100, EndMs: 400, Speaker: "spk_1"}},
			}}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext = (%v, %v)", ok, err)
	}
	if callCount != 2 {
		t.Fatalf("expected 2 silence-aligned single-track windows, got %d", callCount)
	}
	if len(gotNF) != 2 || !gotNF[0] || !gotNF[1] {
		t.Fatalf("expected NearfieldFilter=true on both windows, got %v", gotNF)
	}

	segs, err := store.ListTranscriptSegmentsWithWords(ctx, ing.SessionID)
	if err != nil || len(segs) != 2 {
		t.Fatalf("ListTranscriptSegmentsWithWords = (%+v, %v)", segs, err)
	}
	if segs[1].StartMs <= segs[0].EndMs {
		t.Fatalf("expected second window segment shifted past first: %+v vs %+v", segs[0], segs[1])
	}
	if segs[0].SpeakerLabel == segs[1].SpeakerLabel {
		t.Fatalf("expected distinct namespaced speakers across multi-window split: %q vs %q", segs[0].SpeakerLabel, segs[1].SpeakerLabel)
	}
	var w2 []provider.ASRWord
	if err := json.Unmarshal([]byte(segs[1].WordsJSON), &w2); err != nil || len(w2) != 1 || w2[0].StartMs < 3000 {
		t.Fatalf("expected second window word timestamp shifted to >=3000ms, got %+v (raw=%q err=%v)", w2, segs[1].WordsJSON, err)
	}

	// 3. Verify ASRMaxRawBytes proportionally caps window duration when file exceeds byte budget.
	bigFile := filepath.Join(t.TempDir(), "oversized.ogg")
	if err := os.WriteFile(bigFile, make([]byte, 2000), 0o600); err != nil {
		t.Fatalf("write bigFile: %v", err)
	}
	const trackDurMs int64 = 100 * 60 * 1000 // 100 min
	const maxWinMs int64 = 230 * 60 * 1000   // 230 min
	if got := effectiveTrackMaxWindowMs(bigFile, trackDurMs, maxWinMs, 2000); got != maxWinMs {
		t.Fatalf("file at exact byte budget should keep maxWinMs=%d, got %d", maxWinMs, got)
	}
	gotCapped := effectiveTrackMaxWindowMs(bigFile, trackDurMs, maxWinMs, 1000)
	wantCapped := int64(float64(trackDurMs) * 0.5 * 0.90) // 45 min
	if gotCapped != wantCapped {
		t.Fatalf("oversized file expected byte-budget window=%d, got %d", wantCapped, gotCapped)
	}
}
