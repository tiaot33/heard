package pipeline

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

// UsageRecorder persists model invocation usage events on a best-effort basis
// without blocking or failing the caller.
type UsageRecorder interface {
	RecordUsageEvent(ctx context.Context, ev db.UsageEvent)
}

// BudgetGuard checks whether a paid cloud call should be paused by the daily
// soft-limit circuit breaker.
type BudgetGuard interface {
	CheckPaidCloudBudget(ctx context.Context, stage, providerName string) db.BudgetDecision
}

// BudgetExceededError signals that a paid cloud job must be deferred without
// burning its permanent-failure attempts counter.
type BudgetExceededError struct {
	Stage    string
	Provider string
	Reason   string
	Message  string
	ResumeAt time.Time
}

func (e *BudgetExceededError) Error() string {
	if strings.TrimSpace(e.Message) != "" {
		return e.Message
	}
	return fmt.Sprintf("daily budget limit reached (%s) for %s/%s", cmp.Or(e.Reason, "budget"), e.Stage, e.Provider)
}

type usageJobContextKey struct{}

type usageJobMeta struct {
	sessionID string
	jobID     string
}

func withUsageJobContext(ctx context.Context, sessionID, jobID string) context.Context {
	return context.WithValue(ctx, usageJobContextKey{}, usageJobMeta{
		sessionID: strings.TrimSpace(sessionID),
		jobID:     strings.TrimSpace(jobID),
	})
}

func usageJobFromContext(ctx context.Context) (sessionID, jobID string) {
	if ctx == nil {
		return "", ""
	}
	if meta, ok := ctx.Value(usageJobContextKey{}).(usageJobMeta); ok {
		return meta.sessionID, meta.jobID
	}
	return "", ""
}

func providerIdentity(p any) (provName, modelName string) {
	if id, ok := p.(provider.ProviderIdentity); ok {
		return strings.TrimSpace(id.ProviderName()), strings.TrimSpace(id.ModelName())
	}
	return "", ""
}

func (w *Worker) checkBudget(ctx context.Context, stage, providerName string) error {
	if w == nil || w.budgetGuard == nil {
		return nil
	}
	dec := w.budgetGuard.CheckPaidCloudBudget(ctx, stage, providerName)
	if !dec.Blocked {
		return nil
	}
	return &BudgetExceededError{
		Stage:    stage,
		Provider: providerName,
		Reason:   dec.Reason,
		Message:  dec.Message,
		ResumeAt: dec.ResumeAt,
	}
}

func (w *Worker) recordUsage(ctx context.Context, ev db.UsageEvent) {
	if w == nil || w.usageRecorder == nil {
		return
	}
	if ev.SessionID == "" || ev.JobID == "" {
		sessID, jobID := usageJobFromContext(ctx)
		if ev.SessionID == "" {
			ev.SessionID = sessID
		}
		if ev.JobID == "" {
			ev.JobID = jobID
		}
	}
	if strings.TrimSpace(ev.CreatedAt) == "" {
		ev.CreatedAt = db.FormatTimestamp(w.now())
	}
	w.usageRecorder.RecordUsageEvent(ctx, ev)
}

// callASR executes one ASR provider request and records its usage event.
// Soft daily budget admission is enforced once at the ASR phase entry in
// runPipeline so an already-admitted multi-window or dual-track recording
// completes without discarding paid completed windows mid-flight.
func (w *Worker) callASR(ctx context.Context, rt *workerRuntime, req provider.ASRRequest, fallbackDurMs int64) ([]provider.ASRSegment, error) {
	idProv, idModel := providerIdentity(rt.asr)
	provName := cmp.Or(idProv, rt.asrProviderName, "unknown")

	start := time.Now()
	res, err := provider.TranscribeWithUsage(ctx, rt.asr, req)
	elapsedMs := time.Since(start).Milliseconds()

	status, errCode := provider.ClassifyUsageError(err)
	latencyMs := res.Usage.LatencyMs
	if latencyMs <= 0 {
		latencyMs = elapsedMs
	}
	audioDurMs := res.Usage.AudioDurationMs
	if audioDurMs <= 0 && fallbackDurMs > 0 {
		audioDurMs = fallbackDurMs
	}
	if audioDurMs <= 0 && len(res.Segments) > 0 {
		for _, seg := range res.Segments {
			if seg.EndMs > audioDurMs {
				audioDurMs = seg.EndMs
			}
		}
	}

	w.recordUsage(ctx, db.UsageEvent{
		Stage:            db.UsageStageASR,
		Provider:         cmp.Or(res.Usage.Provider, provName),
		Model:            cmp.Or(res.Usage.Model, idModel, provName),
		AudioDurationMs:  audioDurMs,
		InputTokens:      res.Usage.InputTokens,
		AudioInputTokens: res.Usage.AudioInputTokens,
		OutputTokens:     res.Usage.OutputTokens,
		ReasoningTokens:  res.Usage.ReasoningTokens,
		CachedTokens:     res.Usage.CachedTokens,
		LatencyMs:        latencyMs,
		Status:           status,
		ErrorCode:        errCode,
	})
	return res.Segments, err
}

// callCorrect executes one correction window call and records its usage event.
// Soft daily budget admission is enforced once at asset correction entry in
// correctAssetTranscriptWithMode so multi-window correction never discards
// earlier paid windows mid-flight.
func (w *Worker) callCorrect(ctx context.Context, rt *workerRuntime, req provider.CorrectTranscriptRequest, audioDurMs int64) (provider.CorrectTranscriptResult, error) {
	stage := db.UsageStageTextCorrect
	if len(req.AudioData) > 0 {
		stage = db.UsageStageAudioRefine
	} else {
		audioDurMs = 0
	}
	idProv, idModel := providerIdentity(rt.corrector)
	provName := cmp.Or(idProv, "openai_compat")

	start := time.Now()
	res, err := rt.corrector.CorrectTranscript(ctx, req)
	elapsedMs := time.Since(start).Milliseconds()

	status, errCode := provider.ClassifyUsageError(err)
	latencyMs := res.Usage.LatencyMs
	if latencyMs <= 0 {
		latencyMs = elapsedMs
	}
	w.recordUsage(ctx, db.UsageEvent{
		Stage:            stage,
		Provider:         cmp.Or(res.Usage.Provider, provName),
		Model:            cmp.Or(res.Usage.Model, idModel),
		AudioDurationMs:  max(int64(0), audioDurMs),
		InputTokens:      res.Usage.InputTokens,
		AudioInputTokens: res.Usage.AudioInputTokens,
		OutputTokens:     res.Usage.OutputTokens,
		ReasoningTokens:  res.Usage.ReasoningTokens,
		CachedTokens:     res.Usage.CachedTokens,
		LatencyMs:        latencyMs,
		Status:           status,
		ErrorCode:        errCode,
	})
	return res, err
}

func (w *Worker) callEmbed(ctx context.Context, rt *workerRuntime, texts []string) (provider.EmbeddingResult, error) {
	idProv, idModel := providerIdentity(rt.embedding)
	provName := cmp.Or(idProv, "openai_compat")
	if err := w.checkBudget(ctx, db.UsageStageEmbedding, provName); err != nil {
		return provider.EmbeddingResult{}, err
	}

	start := time.Now()
	res, err := rt.embedding.Embed(ctx, texts)
	elapsedMs := time.Since(start).Milliseconds()

	status, errCode := provider.ClassifyUsageError(err)
	latencyMs := res.Usage.LatencyMs
	if latencyMs <= 0 {
		latencyMs = elapsedMs
	}
	w.recordUsage(ctx, db.UsageEvent{
		Stage:           db.UsageStageEmbedding,
		Provider:        cmp.Or(res.Usage.Provider, provName),
		Model:           cmp.Or(res.Usage.Model, res.Model, idModel),
		InputTokens:     res.Usage.InputTokens,
		OutputTokens:    res.Usage.OutputTokens,
		ReasoningTokens: res.Usage.ReasoningTokens,
		CachedTokens:    res.Usage.CachedTokens,
		LatencyMs:       latencyMs,
		Status:          status,
		ErrorCode:       errCode,
	})
	return res, err
}

func (w *Worker) callSummarize(ctx context.Context, rt *workerRuntime, req provider.SummarizeRequest) (provider.SummarizeResult, error) {
	idProv, idModel := providerIdentity(rt.llm)
	provName := cmp.Or(idProv, "openai_compat")
	if err := w.checkBudget(ctx, db.UsageStageSummarize, provName); err != nil {
		return provider.SummarizeResult{}, err
	}

	start := time.Now()
	res, err := rt.llm.Summarize(ctx, req)
	elapsedMs := time.Since(start).Milliseconds()

	status, errCode := provider.ClassifyUsageError(err)
	latencyMs := res.Usage.LatencyMs
	if latencyMs <= 0 {
		latencyMs = elapsedMs
	}
	w.recordUsage(ctx, db.UsageEvent{
		Stage:            db.UsageStageSummarize,
		Provider:         cmp.Or(res.Usage.Provider, provName),
		Model:            cmp.Or(res.Usage.Model, idModel),
		InputTokens:      res.Usage.InputTokens,
		AudioInputTokens: res.Usage.AudioInputTokens,
		OutputTokens:     res.Usage.OutputTokens,
		ReasoningTokens:  res.Usage.ReasoningTokens,
		CachedTokens:     res.Usage.CachedTokens,
		LatencyMs:        latencyMs,
		Status:           status,
		ErrorCode:        errCode,
	})
	return res, err
}
