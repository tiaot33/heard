package pipeline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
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
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/httpapi"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/stats"
)

func synthesizeMonoToneWAV(t *testing.T, dstPath string, sampleRate int, durationSec float64, hz float64) {
	t.Helper()
	numSamples := int(float64(sampleRate) * durationSec)
	const (
		channels      = 1
		bitsPerSample = 16
	)
	dataSize := numSamples * channels * (bitsPerSample / 8)
	buf := bytes.NewBuffer(make([]byte, 0, 44+dataSize))
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(buf, binary.LittleEndian, uint16(channels))
	_ = binary.Write(buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(buf, binary.LittleEndian, uint32(sampleRate*channels*(bitsPerSample/8)))
	_ = binary.Write(buf, binary.LittleEndian, uint16(channels*(bitsPerSample/8)))
	_ = binary.Write(buf, binary.LittleEndian, uint16(bitsPerSample))
	buf.WriteString("data")
	_ = binary.Write(buf, binary.LittleEndian, uint32(dataSize))
	for i := range numSamples {
		ts := float64(i) / float64(sampleRate)
		s := int16(12000 * math.Sin(2*math.Pi*hz*ts))
		_ = binary.Write(buf, binary.LittleEndian, s)
	}
	if err := os.WriteFile(dstPath, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write mono wav: %v", err)
	}
}

func ingestWAVChunk(t *testing.T, svc *ingest.Service, wavPath string, meta ingest.Meta) ingest.Result {
	t.Helper()
	raw, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatalf("read wav: %v", err)
	}
	sum := sha256.Sum256(raw)
	meta.SchemaVersion = ingest.SchemaVersion
	meta.SHA256 = hex.EncodeToString(sum[:])
	f, err := os.Open(wavPath)
	if err != nil {
		t.Fatalf("open wav: %v", err)
	}
	defer f.Close()
	res, err := svc.IngestStream(t.Context(), meta, filepath.Base(wavPath), f)
	if err != nil {
		t.Fatalf("IngestStream: %v", err)
	}
	return res
}

type fakeLLM struct {
	fn func(ctx context.Context, req provider.SummarizeRequest) (provider.SummarizeResult, error)
}

func (f fakeLLM) Summarize(ctx context.Context, req provider.SummarizeRequest) (provider.SummarizeResult, error) {
	return f.fn(ctx, req)
}

type fakeEmbedding struct {
	fn func(ctx context.Context, texts []string) (provider.EmbeddingResult, error)
}

func (f fakeEmbedding) Embed(ctx context.Context, texts []string) (provider.EmbeddingResult, error) {
	return f.fn(ctx, texts)
}

func TestMultiChunkSessionSerialAndConcurrentConsistency(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()

	// Part 1: Serial execution of two 60-second chunks sharing session_client_id.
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

	wav0 := filepath.Join(t.TempDir(), "chunk0.wav")
	wav1 := filepath.Join(t.TempDir(), "chunk1.wav")
	synthesizeStereoToneWAV(t, wav0, 16000, 1.0, 440, 880)
	synthesizeStereoToneWAV(t, wav1, 16000, 1.0, 520, 960)

	c0 := ingestWAVChunk(t, svc, wav0, ingest.Meta{
		SourceType:      "desktop_macos",
		ChannelLayout:   "dual_me_remote",
		Codec:           "wav",
		SessionClientID: "meeting-chunks-1",
		ChunkIndex:      new(0),
		IsFinalChunk:    new(false),
		StartedAt:       "2026-12-12T10:00:00Z",
		EndedAt:         "2026-12-12T10:01:00Z",
		DurationMs:      new(int64(60000)),
	})
	c1 := ingestWAVChunk(t, svc, wav1, ingest.Meta{
		SourceType:      "desktop_macos",
		ChannelLayout:   "dual_me_remote",
		Codec:           "wav",
		SessionClientID: "meeting-chunks-1",
		ChunkIndex:      new(1),
		IsFinalChunk:    new(true),
		StartedAt:       "2026-12-12T10:01:00Z",
		EndedAt:         "2026-12-12T10:02:00Z",
		DurationMs:      new(int64(60000)),
	})
	if c0.SessionID != c1.SessionID {
		t.Fatalf("expected chunks to merge into one session: %s vs %s", c0.SessionID, c1.SessionID)
	}

	var leftCount atomic.Int32
	worker, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			if filepath.Base(req.AudioPath) == "left.wav" {
				if leftCount.Add(1) == 1 {
					return []provider.ASRSegment{{StartMs: 100, EndMs: 900, Text: "第一分钟"}}, nil
				}
				return []provider.ASRSegment{{StartMs: 100, EndMs: 900, Text: "第二分钟"}}, nil
			}
			return nil, nil
		}},
		LLM: fakeLLM{fn: func(_ context.Context, req provider.SummarizeRequest) (provider.SummarizeResult, error) {
			var texts []string
			for _, l := range req.Lines {
				texts = append(texts, l.Text)
			}
			return provider.SummarizeResult{Summary: strings.Join(texts, "+")}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	// Process chunk 0: session must NOT be marked done while chunk 1 is still queued.
	if ok, err := worker.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext(chunk0) = (%v, %v)", ok, err)
	}
	sessMid, _ := store.GetSession(ctx, c0.SessionID)
	job1Mid, _ := store.GetJob(ctx, c1.JobID)
	if sessMid.Status == "done" {
		t.Fatalf("session marked done while chunk 1 still queued: sess=%+v job1=%+v", sessMid, job1Mid)
	}

	// Process chunk 1: both chunks preserved with session-relative offsets & full stats/summary.
	if ok, err := worker.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext(chunk1) = (%v, %v)", ok, err)
	}
	sessFinal, _ := store.GetSession(ctx, c0.SessionID)
	segs, _ := store.ListTranscriptSegments(ctx, c0.SessionID)
	chunks, _ := store.ListSemanticChunks(ctx, c0.SessionID)
	if sessFinal.Status != "done" || sessFinal.Summary != "第一分钟+第二分钟" {
		t.Fatalf("unexpected final session: status=%q summary=%q", sessFinal.Status, sessFinal.Summary)
	}
	if len(segs) != 2 || segs[0].StartMs != 100 || segs[0].Text != "第一分钟" || segs[1].StartMs != 60100 || segs[1].Text != "第二分钟" {
		t.Fatalf("unexpected multi-chunk segments: %+v", segs)
	}
	if len(chunks) == 0 || !strings.Contains(chunks[0].Text, "第一分钟") || !strings.Contains(chunks[0].Text, "第二分钟") {
		t.Fatalf("expected semantic chunks to include both minutes, got %+v", chunks)
	}
	var st stats.SessionStats
	_ = json.Unmarshal([]byte(sessFinal.StatsJSON), &st)
	if st.SelfTalkMs != 1600 || st.TotalAudioDurationMs != 120000 {
		t.Fatalf("unexpected multi-chunk stats: %+v", st)
	}

	// Part 2: Concurrent chunk 1 arrives and finishes while chunk 0 is paused inside LLM.
	dataDir2 := t.TempDir()
	store2, err := db.Open(ctx, filepath.Join(dataDir2, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open 2: %v", err)
	}
	defer store2.Close()
	svc2, _ := ingest.NewService(store2, filepath.Join(dataDir2, "archive"), nil)

	cc0 := ingestWAVChunk(t, svc2, wav0, ingest.Meta{
		SourceType:      "desktop_macos",
		ChannelLayout:   "dual_me_remote",
		Codec:           "wav",
		SessionClientID: "meeting-concurrent",
		ChunkIndex:      new(0),
		IsFinalChunk:    new(false),
		StartedAt:       "2026-12-12T11:00:00Z",
		EndedAt:         "2026-12-12T11:01:00Z",
		DurationMs:      new(int64(60000)),
	})

	llm0Entered := make(chan struct{})
	llm0Release := make(chan struct{})
	var llmCalls atomic.Int32
	var asrLeft2 atomic.Int32

	worker2, _ := NewWorker(WorkerConfig{
		Store:   store2,
		DataDir: dataDir2,
		ASR: fakeASR{fn: func(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			if filepath.Base(req.AudioPath) == "left.wav" {
				if asrLeft2.Add(1) == 1 {
					return []provider.ASRSegment{{StartMs: 100, EndMs: 900, Text: "第一分钟"}}, nil
				}
				return []provider.ASRSegment{{StartMs: 100, EndMs: 900, Text: "第二分钟"}}, nil
			}
			return nil, nil
		}},
		LLM: fakeLLM{fn: func(_ context.Context, req provider.SummarizeRequest) (provider.SummarizeResult, error) {
			call := llmCalls.Add(1)
			if call == 1 {
				close(llm0Entered)
				<-llm0Release
			}
			var texts []string
			for _, l := range req.Lines {
				texts = append(texts, l.Text)
			}
			return provider.SummarizeResult{Summary: strings.Join(texts, "+")}, nil
		}},
	})

	var wg sync.WaitGroup
	var err0 error
	wg.Go(func() {
		_, err0 = worker2.ProcessNext(ctx)
	})

	<-llm0Entered
	// While chunk 0 is paused in LLM, chunk 1 arrives and completes cleanly!
	cc1 := ingestWAVChunk(t, svc2, wav1, ingest.Meta{
		SourceType:      "desktop_macos",
		ChannelLayout:   "dual_me_remote",
		Codec:           "wav",
		SessionClientID: "meeting-concurrent",
		ChunkIndex:      new(1),
		IsFinalChunk:    new(true),
		StartedAt:       "2026-12-12T11:01:00Z",
		EndedAt:         "2026-12-12T11:02:00Z",
		DurationMs:      new(int64(60000)),
	})
	if ok, err := worker2.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("worker2 chunk1 ProcessNext = (%v, %v)", ok, err)
	}
	close(llm0Release)
	wg.Wait()
	if err0 != nil {
		t.Fatalf("chunk0 ProcessNext failed: %v", err0)
	}

	s2, _ := store2.GetSession(ctx, cc0.SessionID)
	j0, _ := store2.GetJob(ctx, cc0.JobID)
	j1, _ := store2.GetJob(ctx, cc1.JobID)
	segs2, _ := store2.ListTranscriptSegments(ctx, cc0.SessionID)
	if j0.Status != "done" || j1.Status != "done" || s2.Status != "done" {
		t.Fatalf("unexpected concurrent statuses: j0=%s j1=%s sess=%s", j0.Status, j1.Status, s2.Status)
	}
	if len(segs2) != 2 || s2.Summary != "第一分钟+第二分钟" {
		t.Fatalf("stale chunk0 overwrote concurrent session! segs=%d summary=%q", len(segs2), s2.Summary)
	}
}

func TestDemotedBackupJobCannotOverwritePromotedDualPrimary(t *testing.T) {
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
	svc, _ := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)

	monoWAV := filepath.Join(t.TempDir(), "mono.wav")
	dualWAV := filepath.Join(t.TempDir(), "dual.wav")
	synthesizeMonoToneWAV(t, monoWAV, 16000, 1.0, 440)
	synthesizeStereoToneWAV(t, dualWAV, 16000, 1.0, 440, 880)

	monoRes := ingestWAVChunk(t, svc, monoWAV, ingest.Meta{
		SourceType:    "offline_bean",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     "2026-12-12T14:00:00Z",
		EndedAt:       "2026-12-12T14:05:00Z",
		DurationMs:    new(int64(300000)),
	})

	monoStarted := make(chan struct{})
	monoRelease := make(chan struct{})

	worker, _ := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			if filepath.Base(req.AudioPath) == "left.wav" {
				return []provider.ASRSegment{{StartMs: 0, EndMs: 2000, Text: "双轨本人主录音"}}, nil
			}
			if filepath.Base(req.AudioPath) == "right.wav" {
				return []provider.ASRSegment{{StartMs: 2500, EndMs: 4000, Speaker: "A", Text: "双轨远端主录音"}}, nil
			}
			close(monoStarted)
			<-monoRelease
			return []provider.ASRSegment{{StartMs: 0, EndMs: 3000, Speaker: "X", Text: "旧备份录音不应写入"}}, nil
		}},
		LLM: fakeLLM{fn: func(_ context.Context, req provider.SummarizeRequest) (provider.SummarizeResult, error) {
			if strings.Contains(req.Lines[0].Text, "旧备份") {
				return provider.SummarizeResult{Summary: "旧备份摘要", Tags: []string{"old"}}, nil
			}
			return provider.SummarizeResult{Summary: "双轨主摘要", Tags: []string{"dual"}}, nil
		}},
	})

	var wg sync.WaitGroup
	var monoErr error
	wg.Go(func() {
		_, monoErr = worker.ProcessNext(ctx)
	})

	<-monoStarted
	dualRes := ingestWAVChunk(t, svc, dualWAV, ingest.Meta{
		SourceType:    "desktop_macos",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     "2026-12-12T14:00:00Z",
		EndedAt:       "2026-12-12T14:05:00Z",
		DurationMs:    new(int64(300000)),
	})
	if dualRes.SessionID != monoRes.SessionID || dualRes.Role != "primary" {
		t.Fatalf("expected dual to merge & promote: dual=%+v mono=%+v", dualRes, monoRes)
	}
	if ok, err := worker.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("dual ProcessNext = (%v, %v)", ok, err)
	}

	close(monoRelease)
	wg.Wait()
	if monoErr != nil {
		t.Fatalf("demoted backup job returned unexpected error: %v", monoErr)
	}

	segs, _ := store.ListTranscriptSegments(ctx, dualRes.SessionID)
	sess, _ := store.GetSession(ctx, dualRes.SessionID)
	monoJob, _ := store.GetJob(ctx, monoRes.JobID)
	if len(segs) != 2 || segs[0].SpeakerLabel != "[我]" || segs[0].Text != "双轨本人主录音" {
		t.Fatalf("demoted backup overwrote primary transcript: %+v", segs)
	}
	if sess.Summary != "双轨主摘要" || strings.Contains(sess.TagsJSON, "old") {
		t.Fatalf("demoted backup overwrote session metadata: summary=%q tags=%s", sess.Summary, sess.TagsJSON)
	}
	if monoJob.Status != "done" || monoJob.Stage != "superseded" {
		t.Fatalf("expected superseded mono job, got %+v", monoJob)
	}
}

func TestLLMRetrySkipsASRAndPreservesImmutableTranscriptSegments(t *testing.T) {
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "原始标题", nil)

	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	var asrCalls, llmCalls atomic.Int32
	worker, _ := NewWorker(WorkerConfig{
		Store:       store,
		DataDir:     dataDir,
		BaseBackoff: 5 * time.Second,
		Now:         clock,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			n := asrCalls.Add(1)
			if n == 1 {
				return []provider.ASRSegment{{StartMs: 0, EndMs: 2000, Text: "版本1"}}, nil
			}
			return []provider.ASRSegment{{StartMs: 0, EndMs: 2000, Text: "版本2"}}, nil
		}},
		LLM: fakeLLM{fn: func(_ context.Context, _ provider.SummarizeRequest) (provider.SummarizeResult, error) {
			if llmCalls.Add(1) == 1 {
				return provider.SummarizeResult{}, &provider.APIError{Provider: "llm", StatusCode: http.StatusServiceUnavailable, Body: "busy"}
			}
			return provider.SummarizeResult{TitleSuggestion: "建议标题", Summary: "完整摘要"}, nil
		}},
	})

	// Attempt 1: ASR succeeds, LLM fails with 503.
	if processed, err := worker.ProcessNext(ctx); !processed || err == nil {
		t.Fatalf("attempt 1 = (%v, %v), want retryable error", processed, err)
	}
	segs1, _ := store.ListTranscriptSegments(ctx, ing.SessionID)
	if len(segs1) != 1 || segs1[0].Text != "版本1" {
		t.Fatalf("unexpected segs after attempt 1: %+v", segs1)
	}

	mu.Lock()
	now = now.Add(6 * time.Second)
	mu.Unlock()

	// Attempt 2: must NOT re-call ASR; original segment ID and text remain immutable.
	if processed, err := worker.ProcessNext(ctx); !processed || err != nil {
		t.Fatalf("attempt 2 = (%v, %v), want success", processed, err)
	}
	if asrCalls.Load() != 1 {
		t.Fatalf("ASR called %d times, want 1", asrCalls.Load())
	}
	segs2, _ := store.ListTranscriptSegments(ctx, ing.SessionID)
	if len(segs2) != 1 || segs2[0].ID != segs1[0].ID || segs2[0].Text != "版本1" {
		t.Fatalf("transcript_segments mutated on retry: before=%+v after=%+v", segs1, segs2)
	}
	sess, _ := store.GetSession(ctx, ing.SessionID)
	drafts, _ := store.ListEditDrafts(ctx, ing.SessionID)
	if sess.Title != "原始标题" || sess.Status != "done" || len(drafts) != 1 {
		t.Fatalf("unexpected final state: title=%q status=%q drafts=%d", sess.Title, sess.Status, len(drafts))
	}
}

func TestMonoFileMislabeledAsDualFallsBackToSingleMixedASR(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()
	svc, _ := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)

	monoWAV := filepath.Join(t.TempDir(), "mono-as-dual.wav")
	synthesizeMonoToneWAV(t, monoWAV, 16000, 1.5, 440)
	ing := ingestWAVChunk(t, svc, monoWAV, ingest.Meta{
		SourceType:    "desktop_macos",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     "2026-12-12T10:00:00Z",
		DurationMs:    new(int64(1500)),
	})

	// Direct SplitDualTrackWAV must reject 1-channel input with PermanentError.
	if _, _, err := SplitDualTrackWAV(ctx, "ffmpeg", monoWAV, t.TempDir()); err == nil {
		t.Fatal("expected SplitDualTrackWAV to reject mono WAV")
	}

	var asrCalls atomic.Int32
	worker, _ := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			asrCalls.Add(1)
			return []provider.ASRSegment{{StartMs: 0, EndMs: 1500, Text: "单声道唯一发言"}}, nil
		}},
	})
	if ok, err := worker.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext = (%v, %v)", ok, err)
	}
	if asrCalls.Load() != 1 {
		t.Fatalf("expected 1 ASR call on mono fallback, got %d", asrCalls.Load())
	}
	segs, _ := store.ListTranscriptSegments(ctx, ing.SessionID)
	if len(segs) != 1 || segs[0].Channel != ChannelMixed || segs[0].SpeakerLabel != "spk_0" {
		t.Fatalf("expected single mixed spk_0 segment without [我] duplication, got %+v", segs)
	}
}

func TestRightTrackPermanentErrorNotMaskedByLeftCancel(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "dual_me_remote", "", nil)

	worker, _ := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(c context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			if filepath.Base(req.AudioPath) == "left.wav" {
				<-c.Done()
				return nil, c.Err()
			}
			return nil, &provider.APIError{Provider: "test_asr", StatusCode: http.StatusBadRequest, Body: "bad audio"}
		}},
	})

	processed, err := worker.ProcessNext(ctx)
	if !processed || err == nil {
		t.Fatalf("ProcessNext = (%v, %v), want error", processed, err)
	}
	job, _ := store.GetJob(ctx, ing.JobID)
	if job.Status != "failed" || job.Attempts != 1 || !strings.Contains(job.LastError, "400") {
		t.Fatalf("expected immediate permanent failure with 400 error, got %+v", job)
	}
}

func TestChineseErrorTruncationPreservesValidUTF8AndGetJobHTTP200(t *testing.T) {
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)
	svc, _ := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)

	chineseErr := strings.Repeat("错", 400)
	worker, _ := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			return nil, &provider.APIError{Provider: "openai_compat_asr", StatusCode: http.StatusBadRequest, Body: chineseErr}
		}},
	})
	_, _ = worker.ProcessNext(ctx)

	job, err := store.GetJob(ctx, ing.JobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.Status != "failed" || !utf8.ValidString(job.LastError) || len(job.LastError) > maxLastErrorLen {
		t.Fatalf("invalid truncated error: status=%q validUTF8=%v len=%d", job.Status, utf8.ValidString(job.LastError), len(job.LastError))
	}

	handler := httpapi.NewHandler(svc, "secret-token", 10<<20, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/jobs/"+ing.JobID, nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/jobs/%s = HTTP %d, body=%s", ing.JobID, rr.Code, rr.Body.String())
	}
}

func TestShutdownDuringRequeueStillRequeuesCleanly(t *testing.T) {
	baseCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)

	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	var afterASR atomic.Bool
	worker, _ := NewWorker(WorkerConfig{
		Store:       store,
		DataDir:     dataDir,
		BaseBackoff: 5 * time.Second,
		Now: func() time.Time {
			if afterASR.CompareAndSwap(true, false) {
				// Cancel parent context right between ctx.Err() check and RequeueJob.
				cancel()
			}
			return t0
		},
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			afterASR.Store(true)
			return nil, &provider.APIError{Provider: "test_asr", StatusCode: http.StatusServiceUnavailable, Body: "503"}
		}},
	})

	_, _ = worker.ProcessNext(baseCtx)
	job, _ := store.GetJob(t.Context(), ing.JobID)
	if job.Status != "queued" {
		t.Fatalf("expected job cleanly requeued despite mid-requeue cancel, got %+v", job)
	}
	// Must be claimable after backoff elapses.
	reclaimed, ok, err := store.ClaimNextJob(t.Context(), t0.Add(10*time.Second), 5*time.Minute)
	if err != nil || !ok || reclaimed.ID != ing.JobID {
		t.Fatalf("expected job claimable after 10s, got (%+v, %v, %v)", reclaimed, ok, err)
	}
}

func TestWorkerLeaseExpiryWithoutContenderAbortsCommit(t *testing.T) {
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)

	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	worker, _ := NewWorker(WorkerConfig{
		Store:    store,
		DataDir:  dataDir,
		LeaseTTL: 5 * time.Minute,
		Now:      clock,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			// Advance clock past lease expiry with NO competing worker claiming the job.
			mu.Lock()
			now = now.Add(6 * time.Minute)
			mu.Unlock()
			return []provider.ASRSegment{{StartMs: 0, EndMs: 1000, Text: "过期后结果"}}, nil
		}},
	})

	_, err := worker.ProcessNext(ctx)
	if !errors.Is(err, db.ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost on expired lease without contender, got %v", err)
	}
	segs, _ := store.ListTranscriptSegments(ctx, ing.SessionID)
	if len(segs) != 0 {
		t.Fatalf("expired worker committed %d segments", len(segs))
	}
}

func TestConcurrentTagMergeAndExternalEditDraftPreservation(t *testing.T) {
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "原题", []string{"one"})

	// Pre-seed an external pending_review edit_draft (default source='external').
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, created_at)
		VALUES ('ext-draft-1', ?, 'update_title', '{"title":"人工建议标题"}', '原题 -> 人工建议标题', 'external agent', 'pending_review', '2026-12-12T10:00:00Z')
	`, ing.SessionID); err != nil {
		t.Fatalf("seed external draft: %v", err)
	}

	// Run 1: LLM disabled; another upload merges tag "two" into sessions.tags_json during ASR.
	workerNoLLM, _ := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(c context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			_, _ = store.Writer().ExecContext(c, `UPDATE sessions SET tags_json = '["one","two"]' WHERE id = ?`, ing.SessionID)
			return []provider.ASRSegment{{StartMs: 0, EndMs: 2000, Text: "讨论需求"}}, nil
		}},
	})
	if ok, err := workerNoLLM.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("workerNoLLM ProcessNext = (%v, %v)", ok, err)
	}

	sess, _ := store.GetSession(ctx, ing.SessionID)
	drafts, _ := store.ListEditDrafts(ctx, ing.SessionID)
	if sess.TagsJSON != `["one","two"]` {
		t.Fatalf("concurrent tag lost with LLM off: got %s, want [\"one\",\"two\"]", sess.TagsJSON)
	}
	if len(drafts) != 1 || drafts[0].ID != "ext-draft-1" || drafts[0].Source != "external" {
		t.Fatalf("external draft deleted with LLM off: %+v", drafts)
	}

	// Run 2: Requeue job with LLM enabled; external draft must STILL survive alongside new pipeline draft, and LLM tag "three" merges cleanly.
	_, _ = store.Writer().ExecContext(ctx, `UPDATE jobs SET status = 'queued', stage = 'ingested', attempts = 0 WHERE id = ?`, ing.JobID)
	workerWithLLM, _ := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			t.Fatal("ASR should be skipped on already-transcribed asset")
			return nil, nil
		}},
		LLM: fakeLLM{fn: func(_ context.Context, _ provider.SummarizeRequest) (provider.SummarizeResult, error) {
			return provider.SummarizeResult{
				TitleSuggestion: "AI建议标题",
				Summary:         "总结",
				Tags:            []string{"three"},
			}, nil
		}},
	})
	if ok, err := workerWithLLM.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("workerWithLLM ProcessNext = (%v, %v)", ok, err)
	}

	sess2, _ := store.GetSession(ctx, ing.SessionID)
	drafts2, _ := store.ListEditDrafts(ctx, ing.SessionID)
	if sess2.TagsJSON != `["one","two","three"]` {
		t.Fatalf("merged tags = %s, want [\"one\",\"two\",\"three\"]", sess2.TagsJSON)
	}
	if len(drafts2) != 2 {
		t.Fatalf("expected external + pipeline drafts preserved, got %+v", drafts2)
	}
}

func TestCustomEmbeddingProviderRejectsBadDimAndNonFiniteVectors(t *testing.T) {
	ctx := t.Context()

	cases := []struct {
		name string
		res  provider.EmbeddingResult
	}{
		{
			name: "dimension mismatch",
			res:  provider.EmbeddingResult{Model: "custom", Dim: 2, Vectors: [][]float32{{1.0}}},
		},
		{
			name: "NaN and Inf",
			res:  provider.EmbeddingResult{Model: "custom", Dim: 2, Vectors: [][]float32{{float32(math.NaN()), float32(math.Inf(1))}}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "", nil)
			worker, _ := NewWorker(WorkerConfig{
				Store:   store,
				DataDir: dataDir,
				ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
					return []provider.ASRSegment{{StartMs: 0, EndMs: 1000, Text: "有效内容"}}, nil
				}},
				Embedding: fakeEmbedding{fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
					return tc.res, nil
				}},
			})
			_, err := worker.ProcessNext(ctx)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			job, _ := store.GetJob(ctx, ing.JobID)
			if job.Status == "done" {
				t.Fatalf("job must not be done on invalid embedding vectors: %+v", job)
			}
		})
	}
}
