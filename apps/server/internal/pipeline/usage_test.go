package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

type usageMockASR struct {
	provName string
	model    string
	calls    atomic.Int32
	durMs    int64
}

func (m *usageMockASR) ProviderName() string { return m.provName }
func (m *usageMockASR) ModelName() string    { return m.model }
func (m *usageMockASR) Transcribe(ctx context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
	res, err := m.TranscribeWithUsage(ctx, req)
	return res.Segments, err
}
func (m *usageMockASR) TranscribeWithUsage(_ context.Context, _ provider.ASRRequest) (provider.ASRResult, error) {
	m.calls.Add(1)
	return provider.ASRResult{
		Segments: []provider.ASRSegment{
			{StartMs: 0, EndMs: 5000, Speaker: "spk_0", Text: "今天同步预算监控与费用熔断方案"},
		},
		Usage: provider.UsageMetadata{
			Provider:        m.provName,
			Model:           m.model,
			AudioDurationMs: m.durMs,
			LatencyMs:       320,
		},
	}, nil
}

type usageMockCorrector struct {
	model string
	calls atomic.Int32
}

func (m *usageMockCorrector) ProviderName() string { return "openai_compat" }
func (m *usageMockCorrector) ModelName() string    { return m.model }
func (m *usageMockCorrector) CorrectTranscript(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
	m.calls.Add(1)
	usage := provider.UsageMetadata{
		Provider:     "openai_compat",
		Model:        m.model,
		InputTokens:  600,
		OutputTokens: 40,
		LatencyMs:    210,
	}
	if len(req.AudioData) > 0 {
		usage.AudioInputTokens = 1200
	}
	return provider.CorrectTranscriptResult{Usage: usage}, nil
}

type usageMockEmbedder struct {
	model string
	calls atomic.Int32
}

func (m *usageMockEmbedder) ProviderName() string { return "openai_compat" }
func (m *usageMockEmbedder) ModelName() string    { return m.model }
func (m *usageMockEmbedder) Embed(_ context.Context, texts []string) (provider.EmbeddingResult, error) {
	m.calls.Add(1)
	vecs := make([][]float32, len(texts))
	for i := range texts {
		vecs[i] = []float32{0.1, 0.2, 0.3}
	}
	return provider.EmbeddingResult{
		Model:   m.model,
		Dim:     3,
		Vectors: vecs,
		Usage: provider.UsageMetadata{
			Provider:    "openai_compat",
			Model:       m.model,
			InputTokens: 350,
			LatencyMs:   95,
		},
	}, nil
}

type usageMockLLM struct {
	model string
	calls atomic.Int32
}

func (m *usageMockLLM) ProviderName() string { return "openai_compat" }
func (m *usageMockLLM) ModelName() string    { return m.model }
func (m *usageMockLLM) Summarize(_ context.Context, _ provider.SummarizeRequest) (provider.SummarizeResult, error) {
	m.calls.Add(1)
	return provider.SummarizeResult{
		TitleSuggestion: "预算监控方案讨论",
		Kind:            db.SessionKindMeeting,
		Summary:         "讨论了每日预算软上限与用量统计。",
		KeyConclusions:  []string{"支持预算熔断"},
		Tags:            []string{"ops"},
		Usage: provider.UsageMetadata{
			Provider:        "openai_compat",
			Model:           m.model,
			InputTokens:     900,
			OutputTokens:    150,
			ReasoningTokens: 60,
			CachedTokens:    100,
			LatencyMs:       480,
		},
	}, nil
}

type storeUsageRecorder struct {
	store *db.Store
}

func (r *storeUsageRecorder) RecordUsageEvent(ctx context.Context, ev db.UsageEvent) {
	_, _ = r.store.InsertUsageEvent(ctx, ev)
}

type failingUsageRecorder struct {
	calls atomic.Int32
}

func (r *failingUsageRecorder) RecordUsageEvent(_ context.Context, _ db.UsageEvent) {
	// Simulates a recorder whose underlying DB write failed and was logged without propagating errors.
	r.calls.Add(1)
}

type stubBudgetGuard struct {
	blocked  atomic.Bool
	resumeAt atomic.Pointer[time.Time]
}

func (g *stubBudgetGuard) CheckPaidCloudBudget(_ context.Context, stage, providerName string) db.BudgetDecision {
	if providerName == "local_infer" {
		return db.BudgetDecision{Blocked: false}
	}
	if !g.blocked.Load() {
		return db.BudgetDecision{Blocked: false}
	}
	var resume time.Time
	if p := g.resumeAt.Load(); p != nil {
		resume = *p
	}
	return db.BudgetDecision{
		Blocked:  true,
		Reason:   "daily_cost_limit",
		Message:  "daily budget reached for " + stage,
		ResumeAt: resume,
	}
}

func ingestMonoTestAsset(t *testing.T, store *db.Store, dataDir, name string, freqHz float64) ingest.Result {
	t.Helper()
	svc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	wavPath := filepath.Join(t.TempDir(), name)
	synthesizeStereoToneWAV(t, wavPath, 16000, 1.0, freqHz, freqHz)
	raw, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatalf("read wav: %v", err)
	}
	sum := sha256.Sum256(raw)
	f, err := os.Open(wavPath)
	if err != nil {
		t.Fatalf("open wav: %v", err)
	}
	defer f.Close()

	res, err := svc.IngestStream(t.Context(), ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "manual_import",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     "2026-12-28T08:00:00Z",
		DurationMs:    new(int64(60000)),
		SHA256:        hex.EncodeToString(sum[:]),
		TitleHint:     name,
	}, name, f)
	if err != nil {
		t.Fatalf("IngestStream(%s): %v", name, err)
	}
	return res
}

func TestPipelineRecordsAllStagesUsageEvents(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	res := ingestMonoTestAsset(t, store, dataDir, "budget-meeting.wav", 440)

	asr := &usageMockASR{provName: "seed_asr", model: "volc.seedasr.auc", durMs: 60000}
	corr := &usageMockCorrector{model: "gemini-2.5-flash"}
	emb := &usageMockEmbedder{model: "text-embedding-3-small"}
	llm := &usageMockLLM{model: "gemini-2.5-flash"}

	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	w, err := NewWorker(WorkerConfig{
		Store:           store,
		DataDir:         dataDir,
		ASRProviderName: "seed_asr",
		ASR:             asr,
		Corrector:       corr,
		Embedding:       emb,
		LLM:             llm,
		UsageRecorder:   &storeUsageRecorder{store: store},
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	processed, err := w.ProcessNext(ctx)
	if err != nil || !processed {
		t.Fatalf("ProcessNext: processed=%v err=%v", processed, err)
	}

	stages, err := store.AggregateUsageByStage(ctx, "", "")
	if err != nil {
		t.Fatalf("AggregateUsageByStage: %v", err)
	}
	seen := make(map[string]db.UsageBreakdownRow)
	for _, row := range stages {
		seen[row.Stage] = row
	}
	for _, wantStage := range []string{
		db.UsageStageASR,
		db.UsageStageTextCorrect,
		db.UsageStageEmbedding,
		db.UsageStageSummarize,
	} {
		if _, ok := seen[wantStage]; !ok {
			t.Fatalf("missing usage event for stage %q; got %+v", wantStage, seen)
		}
	}
	if seen[db.UsageStageASR].AudioDurationMs != 60000 {
		t.Fatalf("expected ASR audio_duration_ms=60000, got %d", seen[db.UsageStageASR].AudioDurationMs)
	}
	if seen[db.UsageStageSummarize].InputTokens != 900 || seen[db.UsageStageSummarize].ReasoningTokens != 60 {
		t.Fatalf("unexpected summarize tokens: %+v", seen[db.UsageStageSummarize])
	}

	sess, err := store.GetSession(ctx, res.SessionID)
	if err != nil || sess.Status != "done" {
		t.Fatalf("expected session done, got status=%q err=%v", sess.Status, err)
	}
}

func TestPipelineBudgetCircuitBreakerDefersPaidCloudPreservesAttemptsAndAllowsLocalInfer(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	// 1. Paid cloud worker with budget tripped: ingest succeeds, job defers without burning attempts.
	res := ingestMonoTestAsset(t, store, dataDir, "cloud-call.wav", 440)

	now := time.Date(2026, 12, 28, 22, 30, 0, 0, time.UTC)
	nextDay := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	guard := &stubBudgetGuard{}
	guard.blocked.Store(true)
	guard.resumeAt.Store(&nextDay)

	cloudASR := &usageMockASR{provName: "seed_asr", model: "volc.seedasr.auc", durMs: 60000}
	cloudWorker, err := NewWorker(WorkerConfig{
		Store:           store,
		DataDir:         dataDir,
		ASRProviderName: "seed_asr",
		ASR:             cloudASR,
		BudgetGuard:     guard,
		UsageRecorder:   &failingUsageRecorder{},
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewWorker(cloud): %v", err)
	}

	processed, err := cloudWorker.ProcessNext(ctx)
	if !processed {
		t.Fatal("expected cloud job to be claimed and deferred")
	}
	var budgetErr *BudgetExceededError
	if !errors.As(err, &budgetErr) {
		t.Fatalf("expected BudgetExceededError, got %v", err)
	}
	if cloudASR.calls.Load() != 0 {
		t.Fatalf("expected 0 paid cloud ASR calls while tripped, got %d", cloudASR.calls.Load())
	}

	// Verify job was safely returned to queued with attempts == 0 and lease_until == nextDay.
	job, err := store.GetJob(ctx, res.JobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.Status != "queued" || job.Attempts != 0 {
		t.Fatalf("expected queued job with attempts=0, got status=%q attempts=%d", job.Status, job.Attempts)
	}
	if job.LeaseUntil != db.FormatTimestamp(nextDay) {
		t.Fatalf("expected lease_until=%s, got %q", db.FormatTimestamp(nextDay), job.LeaseUntil)
	}

	// Polling again on the same day should NOT re-claim (no busy spin).
	if again, err := cloudWorker.ProcessNext(ctx); err != nil || again {
		t.Fatalf("expected deferred job not re-claimed before resume time, again=%v err=%v", again, err)
	}

	// 2. Local inference (local_infer) must NOT be blocked while budget is tripped!
	localASR := &usageMockASR{provName: "local_infer", model: "vibevoice-asr", durMs: 60000}
	localWorker, err := NewWorker(WorkerConfig{
		Store:           store,
		DataDir:         dataDir,
		ASRProviderName: "local_infer",
		ASR:             localASR,
		BudgetGuard:     guard, // still tripped!
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewWorker(local): %v", err)
	}
	// Wake the queued job and let localWorker process it to prove local_infer runs even while tripped.
	if _, err := store.WakeDeferredJobs(ctx, now); err != nil {
		t.Fatalf("WakeDeferredJobs: %v", err)
	}
	processed, err = localWorker.ProcessNext(ctx)
	if err != nil || !processed {
		t.Fatalf("expected local_infer to succeed while cloud budget tripped, processed=%v err=%v", processed, err)
	}
	if localASR.calls.Load() != 1 {
		t.Fatalf("expected local_infer ASR to run once, got %d", localASR.calls.Load())
	}

	// 3. Verify next-day automatic recovery on a fresh cloud job when clock crosses midnight.
	res2 := ingestMonoTestAsset(t, store, dataDir, "cloud-call-2.wav", 660)
	_, err = cloudWorker.ProcessNext(ctx)
	if !errors.As(err, &budgetErr) {
		t.Fatalf("expected second cloud job deferred while tripped, got %v", err)
	}

	// Advance time past local midnight and clear tripped flag (simulating next-day reset).
	now = nextDay.Add(time.Minute)
	guard.blocked.Store(false)
	processed, err = cloudWorker.ProcessNext(ctx)
	if err != nil || !processed {
		t.Fatalf("expected deferred cloud job to recover next day, processed=%v err=%v", processed, err)
	}
	if cloudASR.calls.Load() != 1 {
		t.Fatalf("expected cloud ASR to run once after recovery, got %d", cloudASR.calls.Load())
	}
	sess2, err := store.GetSession(ctx, res2.SessionID)
	if err != nil || sess2.Status != "done" {
		t.Fatalf("expected recovered session done, got status=%q err=%v", sess2.Status, err)
	}
}

type tripAfterFirstCallGuard struct {
	limitCalls int32
	calls      *atomic.Int32
	resumeAt   time.Time
}

func (g *tripAfterFirstCallGuard) CheckPaidCloudBudget(_ context.Context, stage, providerName string) db.BudgetDecision {
	if providerName == "local_infer" {
		return db.BudgetDecision{Blocked: false}
	}
	if g.calls.Load() < g.limitCalls {
		return db.BudgetDecision{Blocked: false}
	}
	return db.BudgetDecision{
		Blocked:  true,
		Reason:   "daily_cost_limit",
		Message:  "daily budget reached after first window for " + stage,
		ResumeAt: g.resumeAt,
	}
}

type multiWinASR struct {
	calls atomic.Int32
}

func (m *multiWinASR) ProviderName() string { return "seed_asr" }
func (m *multiWinASR) ModelName() string    { return "volc.seedasr.auc" }
func (m *multiWinASR) Transcribe(ctx context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
	res, err := m.TranscribeWithUsage(ctx, req)
	return res.Segments, err
}
func (m *multiWinASR) TranscribeWithUsage(_ context.Context, _ provider.ASRRequest) (provider.ASRResult, error) {
	n := m.calls.Add(1)
	return provider.ASRResult{
		Segments: []provider.ASRSegment{
			{StartMs: 0, EndMs: 400, Speaker: "spk_0", Text: strings.Repeat("预算熔断多窗口测试语音内容", 12)},
		},
		Usage: provider.UsageMetadata{
			Provider:        "seed_asr",
			Model:           "volc.seedasr.auc",
			AudioDurationMs: 500,
			LatencyMs:       50 + int64(n),
		},
	}, nil
}

type fixedTwoWindowVAD struct{}

func (fixedTwoWindowVAD) DetectSpeech(_ context.Context, _ string, _ int64) ([]SpeechSegment, error) {
	return []SpeechSegment{
		{StartMs: 0, EndMs: 500},
		{StartMs: 500, EndMs: 1000},
	}, nil
}

func TestPipelineMultiWindowASRAndCorrectionDoNotDiscardPaidWindowsMidFlight(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	// Create 2 distinct recordings: recording 1 splits into 2 ASR windows (500ms each);
	// window 0 trips the daily cap, yet window 1 must finish so window 0 is never discarded.
	// Recording 2 must then be deferred cleanly at ASR entry without burning attempts.
	res1 := ingestMonoTestAsset(t, store, dataDir, "long-rec-1.wav", 440)
	res2 := ingestMonoTestAsset(t, store, dataDir, "long-rec-2.wav", 660)

	now := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)
	nextDay := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

	asr := &multiWinASR{}
	guard := &tripAfterFirstCallGuard{
		limitCalls: 1, // trips immediately after window 0 completes!
		calls:      &asr.calls,
		resumeAt:   nextDay,
	}

	w, err := NewWorker(WorkerConfig{
		Store:                store,
		DataDir:              dataDir,
		ASRProviderName:      "seed_asr",
		ASR:                  asr,
		SingleTrackMaxWindow: 500 * time.Millisecond,
		VADDetector:          fixedTwoWindowVAD{},
		UsageRecorder:        &storeUsageRecorder{store: store},
		BudgetGuard:          guard,
		Now:                  func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	// Job 1 is admitted (0 calls < 1) -> must complete BOTH windows and mark session done!
	processed, err := w.ProcessNext(ctx)
	if err != nil || !processed {
		t.Fatalf("Job 1 ProcessNext: processed=%v err=%v", processed, err)
	}
	if asr.calls.Load() != 2 {
		t.Fatalf("expected both ASR windows of admitted job 1 to finish, got %d calls", asr.calls.Load())
	}
	sess1, err := store.GetSession(ctx, res1.SessionID)
	if err != nil || sess1.Status != "done" {
		t.Fatalf("expected session 1 done after multi-window ASR, got status=%q err=%v", sess1.Status, err)
	}

	// Job 2 must now be blocked at ASR entry and deferred without burning attempts or calling ASR!
	var budgetErr *BudgetExceededError
	processed, err = w.ProcessNext(ctx)
	if !processed || !errors.As(err, &budgetErr) {
		t.Fatalf("expected job 2 deferred by budget guard, processed=%v err=%v", processed, err)
	}
	if asr.calls.Load() != 2 {
		t.Fatalf("expected no ASR call for deferred job 2, got %d total calls", asr.calls.Load())
	}
	job2, err := store.GetJob(ctx, res2.JobID)
	if err != nil || job2.Status != "queued" || job2.Attempts != 0 {
		t.Fatalf("expected job 2 queued with attempts=0, got status=%q attempts=%d err=%v", job2.Status, job2.Attempts, err)
	}

	// Verify multi-window text correction also completes all windows of an admitted asset
	// when window 0 pushes spend over cap, rather than discarding window 0 mid-flight.
	corr := &usageMockCorrector{model: "gemini-2.5-flash"}
	corrGuard := &tripAfterFirstCallGuard{
		limitCalls: 1, // trips immediately after correction window 0!
		calls:      &corr.calls,
		resumeAt:   nextDay,
	}
	// Tighten CorrectionMaxWindowTokens so the 2 long segments split into 2 distinct
	// windows (~700 tokens each <= 800, combined > 800), then assert BOTH windows run
	// even though window 0 trips the guard.
	wCorr, err := NewWorker(WorkerConfig{
		Store:                     store,
		DataDir:                   dataDir,
		SliceOnly:                 true,
		Corrector:                 corr,
		CorrectionMaxWindowTokens: 820,
		UsageRecorder:             &storeUsageRecorder{store: store},
		BudgetGuard:               corrGuard,
		Now:                       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewWorker(corr): %v", err)
	}
	if _, err := store.EnqueueSessionStageRerun(ctx, res1.SessionID, "correct", now); err != nil {
		t.Fatalf("EnqueueSessionStageRerun: %v", err)
	}
	processed, err = wCorr.ProcessNext(ctx)
	if err != nil || !processed {
		t.Fatalf("correction rerun ProcessNext: processed=%v err=%v", processed, err)
	}
	if corr.calls.Load() != 2 {
		t.Fatalf("expected both correction windows of admitted asset to complete, got %d calls", corr.calls.Load())
	}
}
