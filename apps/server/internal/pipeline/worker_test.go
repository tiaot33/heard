package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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
			if fh.Filename == "left.wav" {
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
				"action_items": [{"task": "补完双轨拆声道压测报告", "owner": "spk_1", "deadline": "本周五"}],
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
			// transcript_segments is already persisted before summarization starts.
			hashBeforeSummary = hashTranscriptSegments(t, store, ing.SessionID)
		},
	}

	worker, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR:     asr,
		Embedding: emb,
		LLM:     llm,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	processed, err := worker.ProcessNext(ctx)
	if err != nil || !processed {
		t.Fatalf("ProcessNext = (%v, %v), want (true, nil)", processed, err)
	}

	// Verify job completed.
	job, err := store.GetJob(ctx, ing.JobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.Status != "done" || job.Stage != "done" || job.LastError != "" {
		t.Fatalf("unexpected completed job: %+v", job)
	}

	// HARD INVARIANT: transcript_segments SHA-256 identical before & after summarization + drafts.
	if hashBeforeSummary == "" {
		t.Fatal("beforeSum hook was not invoked")
	}
	hashAfterSummary := hashTranscriptSegments(t, store, ing.SessionID)
	if hashAfterSummary != hashBeforeSummary {
		t.Fatalf("transcript_segments mutated during summarization! before=%s after=%s", hashBeforeSummary, hashAfterSummary)
	}

	// Verify merged transcript segments + FTS5 index.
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

	// Verify semantic chunks and float32 BLOB roundtrip.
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

	// Verify session summary, preserved title_hint, merged tags, and stats_json.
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
	// Self: 4s + 4s = 8000ms; Remote: 5s + 5s = 10000ms; Total spoken: 18000ms.
	if gotStats.SelfTalkMs != 8000 || gotStats.RemoteTalkMs != 10000 || gotStats.TotalSpokenMs != 18000 || gotStats.TurnCount != 4 || gotStats.SpeakerCount != 3 {
		t.Fatalf("unexpected session stats: %+v", gotStats)
	}
	if math.Abs(gotStats.SelfTalkRatio-(8000.0/18000.0)) > 1e-6 {
		t.Errorf("SelfTalkRatio = %v, want %v", gotStats.SelfTalkRatio, 8000.0/18000.0)
	}

	// Verify session_speakers ([我] has display_name="我", spk_0 stays "" pending review).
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

	// Verify edit_drafts (1 rename_speaker for spk_0 + 1 update_title; low-confidence spk_1 and [我] skipped).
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

	// Idempotent re-run check: requeue same job and run again; verify ZERO duplicates!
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

	// Simulate a crashed previous worker with expired lease + stale partial rows.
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
				// Attempt 2 fails with retryable 503.
				return nil, &provider.APIError{Provider: "test_asr", StatusCode: http.StatusServiceUnavailable, Body: "upstream busy"}
			}
			// Attempt 3 succeeds!
			return []provider.ASRSegment{
				{StartMs: 0, EndMs: 3000, Speaker: "A", Text: "崩溃恢复后的完整逐字稿。", Confidence: 0.96},
			}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	// Attempt 2: reclaims expired lease, hits 503, requeues with exponential backoff (attempt 2 -> 20s).
	processed, err := worker.ProcessNext(ctx)
	if !processed || err == nil {
		t.Fatalf("expected attempt 2 retryable failure, got processed=%v err=%v", processed, err)
	}
	job, _ := store.GetJob(ctx, ing.JobID)
	if job.Status != "queued" || job.Attempts != 2 || !strings.Contains(job.LastError, "503") {
		t.Fatalf("unexpected job after retryable failure: %+v", job)
	}

	// 5 seconds later: still inside backoff window -> not claimed.
	advance(5 * time.Second)
	if processed, err := worker.ProcessNext(ctx); err != nil || processed {
		t.Fatalf("expected backoff delay to hold job, got processed=%v err=%v", processed, err)
	}

	// Advance past 20s backoff -> attempt 3 runs and succeeds cleanly without stale duplicate segments!
	advance(20 * time.Second)
	if processed, err := worker.ProcessNext(ctx); err != nil || !processed {
		t.Fatalf("expected attempt 3 to succeed, got processed=%v err=%v", processed, err)
	}
	segs, _ := store.ListTranscriptSegments(ctx, ing.SessionID)
	if len(segs) != 1 || segs[0].Text != "崩溃恢复后的完整逐字稿。" {
		t.Fatalf("stale segments not cleanly replaced: %+v", segs)
	}

	// Now test max_attempts exhaustion -> permanent failed status on job + session.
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

	// Attempt 1 -> requeued.
	_, _ = worker2.ProcessNext(ctx)
	j1, _ := store2.GetJob(ctx, ing2.JobID)
	if j1.Status != "queued" || j1.Attempts != 1 {
		t.Fatalf("after attempt 1: %+v", j1)
	}
	// Advance past 5s backoff -> attempt 2 exhausts max_attempts=2 -> failed!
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
	// Wait longer than LeaseTTL (180ms) so heartbeat MUST renew lease.
	time.Sleep(320 * time.Millisecond)

	// A competing claim must NOT steal the job while heartbeat is renewing it.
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
