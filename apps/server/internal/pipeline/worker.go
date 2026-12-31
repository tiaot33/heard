package pipeline

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/dedup"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/stats"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

const (
	defaultLeaseTTL           = 5 * time.Minute
	defaultPollInterval       = 2 * time.Second
	defaultBaseBackoff        = 5 * time.Second
	defaultMaxBackoff         = 5 * time.Minute
	defaultComputeMaxBackoff  = 20 * time.Minute
	defaultDualTrackMaxWindow = 35 * time.Minute
	maxLastErrorLen           = 1024
	cleanupTimeout            = 5 * time.Second
	maxFinalizeRetries        = 2
	monoOpusPassthroughMaxMs  = 20 * 60 * 1000
)

type WorkerConfig struct {
	Store                     *db.Store
	DataDir                   string
	SliceOnly                 bool
	AllowIdle                 bool
	ASRProviderName           string
	ASR                       provider.ASRProvider
	ASRReady                  func() bool
	SliceReady                func() bool
	SerializeDualTrack        bool
	DualTrackMaxWindow        time.Duration
	SingleTrackMaxWindow      time.Duration
	ASRMaxRawBytes            int64
	Embedding                 provider.EmbeddingProvider
	LLM                       provider.LLMProvider
	Corrector                 provider.TranscriptCorrector
	CorrectionMaxWindowTokens int
	CorrectionAudioGrounded   bool
	CorrectionAudioMode       string
	ASRLanguage               string
	FFmpegBin                 string
	VAD                       VADConfig
	VADDetector               VADDetector
	Voiceprint                VoiceprintConfig
	ShortEpisodeMaxDuration   time.Duration
	Workers                   int
	LeaseTTL                  time.Duration
	PollInterval              time.Duration
	BaseBackoff               time.Duration
	MaxBackoff                time.Duration
	ComputeBaseBackoff        time.Duration
	ComputeMaxBackoff         time.Duration
	UsageRecorder             UsageRecorder
	BudgetGuard               BudgetGuard
	Logger                    *slog.Logger
	Now                       func() time.Time
}

// RuntimeProviders holds the hot-swappable ASR, Embedding, LLM, Corrector, VAD,
// and Voiceprint settings for a running pipeline.Worker. Callers swap the entire
// bundle atomically via Worker.SwapRuntime so in-flight jobs finish on their
// captured immutable snapshot while newly claimed jobs immediately pick up the
// new providers.
type RuntimeProviders struct {
	SliceOnly               bool
	ASRProviderName         string
	ASR                     provider.ASRProvider
	ASRReady                func() bool
	SliceReady              func() bool
	SerializeDualTrack      bool
	DualTrackMaxWindow      time.Duration
	SingleTrackMaxWindow    time.Duration
	ASRMaxRawBytes          int64
	Embedding               provider.EmbeddingProvider
	ReplaceEmbedding        bool
	LLM                     provider.LLMProvider
	Corrector               provider.TranscriptCorrector
	CorrectionAudioGrounded bool
	CorrectionAudioMode     string
	VAD                     VADConfig
	Voiceprint              *VoiceprintConfig
}

type workerRuntime struct {
	sliceOnly               bool
	claimTypes              []string
	asrProviderName         string
	asr                     provider.ASRProvider
	asrReady                func() bool
	sliceReady              func() bool
	serializeDualTrack      bool
	asrSem                  chan struct{}
	dualTrackMaxWindow      time.Duration
	singleTrackMaxWindow    time.Duration
	asrMaxRawBytes          int64
	embedding               provider.EmbeddingProvider
	llm                     provider.LLMProvider
	corrector               provider.TranscriptCorrector
	correctionAudioGrounded bool
	correctionAudioMode     string
	vad                     VADConfig
	voiceprint              VoiceprintConfig
}

type activeJobHandle struct {
	jobID           string
	leaseToken      string
	jobType         string
	asrProviderName string
	done            chan struct{}
	cancel          context.CancelCauseFunc
}

type Worker struct {
	store                     *db.Store
	dataDir                   string
	runtime                   atomic.Pointer[workerRuntime]
	claimMu                   sync.Mutex
	activeMu                  sync.Mutex
	activeJobs                map[string]activeJobHandle
	correctionMaxWindowTokens int
	asrLanguage               string
	ffmpegBin                 string
	vadDetector               VADDetector
	shortEpisodeMaxDuration   time.Duration
	workers                   int
	leaseTTL                  time.Duration
	pollInterval              time.Duration
	baseBackoff               time.Duration
	maxBackoff                time.Duration
	computeBaseBackoff        time.Duration
	computeMaxBackoff         time.Duration
	usageRecorder             UsageRecorder
	budgetGuard               BudgetGuard
	wakeCh                    chan struct{}
	logger                    *slog.Logger
	now                       func() time.Time
}

func buildWorkerRuntime(
	rp RuntimeProviders,
	hasVADDetector bool,
	emb provider.EmbeddingProvider,
	vpCfg VoiceprintConfig,
) *workerRuntime {
	vpCfg = normalizeVoiceprintConfig(vpCfg)
	vpConfigured := vpCfg.Enabled && vpCfg.Extractor != nil && (vpCfg.ModelID != "" || vpCfg.ModelIDFunc != nil)
	hasEmbedding := emb != nil
	vadCfg := normalizeVADConfig(rp.VAD)
	vadEnabled := vadCfg.Mode != "disabled" || hasVADDetector

	var claimTypes []string
	appendCognitiveClaims := func() {
		if rp.Corrector != nil {
			claimTypes = append(claimTypes, "rerun_correct")
		}
		if rp.LLM != nil {
			claimTypes = append(claimTypes, "rerun_summarize")
		}
		if hasEmbedding {
			claimTypes = append(claimTypes, "rerun_embed")
		}
	}
	if rp.SliceOnly || rp.ASR == nil {
		if vadEnabled {
			claimTypes = append(claimTypes, "slice")
		}
		appendCognitiveClaims()
		if vpConfigured {
			claimTypes = append(claimTypes, "voiceprint")
		}
	} else {
		claimTypes = append(claimTypes, "slice", "transcribe")
		appendCognitiveClaims()
		if vpConfigured {
			claimTypes = append(claimTypes, "voiceprint")
		}
	}

	dualTrackMaxWindow := rp.DualTrackMaxWindow
	if dualTrackMaxWindow <= 0 {
		dualTrackMaxWindow = defaultDualTrackMaxWindow
	}
	var asrSem chan struct{}
	if rp.SerializeDualTrack {
		asrSem = make(chan struct{}, 1)
	}
	corrAudioMode := strings.ToLower(strings.TrimSpace(rp.CorrectionAudioMode))
	if corrAudioMode != "manual" {
		corrAudioMode = "auto"
	}

	return &workerRuntime{
		sliceOnly:               rp.SliceOnly,
		claimTypes:              claimTypes,
		asrProviderName:         strings.ToLower(strings.TrimSpace(rp.ASRProviderName)),
		asr:                     rp.ASR,
		asrReady:                rp.ASRReady,
		sliceReady:              rp.SliceReady,
		serializeDualTrack:      rp.SerializeDualTrack,
		asrSem:                  asrSem,
		dualTrackMaxWindow:      dualTrackMaxWindow,
		singleTrackMaxWindow:    rp.SingleTrackMaxWindow,
		asrMaxRawBytes:          rp.ASRMaxRawBytes,
		embedding:               emb,
		llm:                     rp.LLM,
		corrector:               rp.Corrector,
		correctionAudioGrounded: rp.CorrectionAudioGrounded,
		correctionAudioMode:     corrAudioMode,
		vad:                     vadCfg,
		voiceprint:              vpCfg,
	}
}

func NewWorker(cfg WorkerConfig) (*Worker, error) {
	if cfg.Store == nil {
		return nil, errors.New("pipeline store is required")
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return nil, errors.New("pipeline data directory is required")
	}
	vpCfg := normalizeVoiceprintConfig(cfg.Voiceprint)
	vpConfigured := vpCfg.Enabled && vpCfg.Extractor != nil && (vpCfg.ModelID != "" || vpCfg.ModelIDFunc != nil)
	hasCognitive := cfg.LLM != nil || cfg.Embedding != nil || cfg.Corrector != nil

	rt := buildWorkerRuntime(RuntimeProviders{
		SliceOnly:               cfg.SliceOnly,
		ASRProviderName:         cfg.ASRProviderName,
		ASR:                     cfg.ASR,
		ASRReady:                cfg.ASRReady,
		SliceReady:              cfg.SliceReady,
		SerializeDualTrack:      cfg.SerializeDualTrack,
		DualTrackMaxWindow:      cfg.DualTrackMaxWindow,
		SingleTrackMaxWindow:    cfg.SingleTrackMaxWindow,
		ASRMaxRawBytes:          cfg.ASRMaxRawBytes,
		LLM:                     cfg.LLM,
		Corrector:               cfg.Corrector,
		CorrectionAudioGrounded: cfg.CorrectionAudioGrounded,
		CorrectionAudioMode:     cfg.CorrectionAudioMode,
		VAD:                     cfg.VAD,
	}, cfg.VADDetector != nil, cfg.Embedding, vpCfg)

	if !cfg.AllowIdle {
		if cfg.SliceOnly {
			if len(rt.claimTypes) == 0 {
				return nil, errors.New("slice-only pipeline worker requires VAD, voiceprint, or cognitive providers to be enabled")
			}
		} else if cfg.ASR == nil && !vpConfigured && !hasCognitive {
			return nil, errors.New("pipeline ASR provider is required")
		}
	}

	workers := cfg.Workers
	if workers <= 0 {
		workers = 1
	}
	leaseTTL := cfg.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = defaultLeaseTTL
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	baseBackoff := cfg.BaseBackoff
	if baseBackoff <= 0 {
		baseBackoff = defaultBaseBackoff
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultMaxBackoff
	}
	computeBaseBackoff := cfg.ComputeBaseBackoff
	if computeBaseBackoff <= 0 {
		computeBaseBackoff = baseBackoff
	}
	computeMaxBackoff := cfg.ComputeMaxBackoff
	if computeMaxBackoff <= 0 {
		computeMaxBackoff = defaultComputeMaxBackoff
	}
	if computeMaxBackoff < computeBaseBackoff {
		computeMaxBackoff = computeBaseBackoff
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	corrMaxWindowTokens := cfg.CorrectionMaxWindowTokens
	if corrMaxWindowTokens <= 0 {
		corrMaxWindowTokens = DefaultCorrectionMaxWindowTokens
	}
	w := &Worker{
		store:                     cfg.Store,
		dataDir:                   cfg.DataDir,
		activeJobs:                make(map[string]activeJobHandle),
		correctionMaxWindowTokens: corrMaxWindowTokens,
		asrLanguage:               cmp.Or(strings.TrimSpace(cfg.ASRLanguage), "zh"),
		ffmpegBin:                 cmp.Or(strings.TrimSpace(cfg.FFmpegBin), "ffmpeg"),
		vadDetector:               cfg.VADDetector,
		shortEpisodeMaxDuration:   max(time.Duration(0), cfg.ShortEpisodeMaxDuration),
		workers:                   workers,
		leaseTTL:                  leaseTTL,
		pollInterval:              pollInterval,
		baseBackoff:               baseBackoff,
		maxBackoff:                maxBackoff,
		computeBaseBackoff:        computeBaseBackoff,
		computeMaxBackoff:         computeMaxBackoff,
		usageRecorder:             cfg.UsageRecorder,
		budgetGuard:               cfg.BudgetGuard,
		wakeCh:                    make(chan struct{}, workers),
		logger:                    logger,
		now:                       nowFn,
	}
	w.runtime.Store(rt)
	return w, nil
}

// SwapRuntime atomically replaces the worker's ASR / Embedding / LLM / Corrector /
// VAD / Voiceprint runtime snapshot and nudges idle poll loops. In-flight jobs
// continue safely on the snapshot they captured at job start; newly claimed jobs
// immediately use the swapped providers.
func (w *Worker) SwapRuntime(rp RuntimeProviders) {
	if w == nil {
		return
	}
	prev := w.runtime.Load()
	var (
		emb   provider.EmbeddingProvider
		vpCfg VoiceprintConfig
	)
	if prev != nil {
		emb = prev.embedding
		vpCfg = prev.voiceprint
	}
	if rp.ReplaceEmbedding {
		emb = rp.Embedding
	}
	if rp.Voiceprint != nil {
		vpCfg = *rp.Voiceprint
	}
	next := buildWorkerRuntime(rp, w.vadDetector != nil, emb, vpCfg)
	w.runtime.Store(next)
	w.Wake()
}

// Wake nudges idle worker poll loops to check the queue immediately (for example
// when local-infer transitions Offline -> Online or jobs are bulk-retried).
func (w *Worker) Wake() {
	if w == nil || w.wakeCh == nil {
		return
	}
	for range max(1, w.workers) {
		select {
		case w.wakeCh <- struct{}{}:
		default:
			return
		}
	}
}

func effectiveRuntimeASRProvider(rt *workerRuntime) string {
	if rt == nil {
		return ""
	}
	if name := strings.ToLower(strings.TrimSpace(rt.asrProviderName)); name != "" {
		return name
	}
	idProv, _ := providerIdentity(rt.asr)
	return strings.ToLower(strings.TrimSpace(idProv))
}

func isLocalInferTranscribeHandle(h activeJobHandle) bool {
	jt := strings.ToLower(strings.TrimSpace(h.jobType))
	return (jt == "" || jt == "transcribe") && h.asrProviderName == "local_infer"
}

func (w *Worker) registerActiveJob(jobID, leaseToken, jobType, asrProviderName string, cancel context.CancelCauseFunc) chan struct{} {
	done := make(chan struct{})
	if w == nil || jobID == "" || cancel == nil {
		close(done)
		return done
	}
	w.activeMu.Lock()
	if w.activeJobs == nil {
		w.activeJobs = make(map[string]activeJobHandle)
	}
	w.activeJobs[jobID] = activeJobHandle{
		jobID:           jobID,
		leaseToken:      leaseToken,
		jobType:         strings.ToLower(strings.TrimSpace(jobType)),
		asrProviderName: strings.ToLower(strings.TrimSpace(asrProviderName)),
		done:            done,
		cancel:          cancel,
	}
	w.activeMu.Unlock()
	return done
}

func (w *Worker) unregisterActiveJob(jobID, leaseToken string) {
	if w == nil || jobID == "" {
		return
	}
	var doneCh chan struct{}
	w.activeMu.Lock()
	if cur, ok := w.activeJobs[jobID]; ok && cur.leaseToken == leaseToken {
		doneCh = cur.done
		delete(w.activeJobs, jobID)
	}
	w.activeMu.Unlock()
	if doneCh != nil {
		close(doneCh)
	}
}

// AbortLocalInferTranscribeJobs atomically returns all currently in-flight
// local_infer transcribe job leases to status='queued' (with attempts unchanged)
// and immediately cancels their execution contexts so downstream HTTP streams to
// heard-local-infer disconnect (triggering 499 + MLX worker SIGKILL).
// Caller MUST set the pause gate (so ASRReady returns false) BEFORE calling this
// method; claimMu guarantees zero TOCTOU gap between new claims and lease scan.
func (w *Worker) AbortLocalInferTranscribeJobs(ctx context.Context, now time.Time) (int, error) {
	if w == nil || w.store == nil {
		return 0, nil
	}
	if now.IsZero() {
		now = w.now()
	}

	w.claimMu.Lock()
	w.activeMu.Lock()
	targets := make([]activeJobHandle, 0, len(w.activeJobs))
	for _, h := range w.activeJobs {
		if h.leaseToken != "" && h.cancel != nil && isLocalInferTranscribeHandle(h) {
			targets = append(targets, h)
		}
	}
	w.activeMu.Unlock()
	w.claimMu.Unlock()

	if len(targets) == 0 {
		return 0, nil
	}

	var (
		aborted  int
		waitChs  []chan struct{}
		firstErr error
	)
	for _, h := range targets {
		released, err := w.store.ReleaseJobOnPause(ctx, h.jobID, h.leaseToken, now)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if w.CancelJobLease(h.jobID, h.leaseToken) && h.done != nil {
			waitChs = append(waitChs, h.done)
		}
		if released {
			aborted++
		}
	}

	if len(waitChs) > 0 {
		waitCtx, cancelWait := context.WithTimeout(ctx, time.Second)
		defer cancelWait()
		for _, ch := range waitChs {
			select {
			case <-ch:
			case <-waitCtx.Done():
			}
		}
	}
	return aborted, firstErr
}

// CancelJobLease immediately cancels an in-flight job running in this worker
// with db.ErrLeaseLost ONLY when both jobID and leaseToken are non-empty and
// match the currently active lease handle. This prevents a delayed cancel
// notification (or an empty lease token from a queued job) from cancelling a
// subsequently retried execution of the same jobID.
func (w *Worker) CancelJobLease(jobID, leaseToken string) bool {
	if w == nil {
		return false
	}
	jobID = strings.TrimSpace(jobID)
	leaseToken = strings.TrimSpace(leaseToken)
	if jobID == "" || leaseToken == "" {
		return false
	}
	w.activeMu.Lock()
	h, ok := w.activeJobs[jobID]
	matched := ok && h.cancel != nil && h.leaseToken != "" && h.leaseToken == leaseToken
	w.activeMu.Unlock()
	if !matched {
		return false
	}
	h.cancel(db.ErrLeaseLost)
	return true
}

// CancelJobLeases cancels every matching in-flight job lease running in this worker.
func (w *Worker) CancelJobLeases(leases ...db.CancelledJobLease) int {
	if w == nil || len(leases) == 0 {
		return 0
	}
	var cancelled int
	for _, lease := range leases {
		if w.CancelJobLease(lease.JobID, lease.LeaseToken) {
			cancelled++
		}
	}
	return cancelled
}

func (w *Worker) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for range w.workers {
		wg.Go(func() {
			w.runLoop(ctx)
		})
	}
	wg.Wait()
}

func (w *Worker) runLoop(ctx context.Context) {
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	for {
		for ctx.Err() == nil {
			processed, err := w.ProcessNext(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if !errors.Is(err, db.ErrLeaseLost) {
					w.logger.Error("pipeline job processing error", "err", err)
				}
			}
			if !processed {
				break
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-w.wakeCh:
		case <-ticker.C:
		}
	}
}

func (w *Worker) effectiveClaimTypes(rt *workerRuntime) []string {
	if rt == nil || len(rt.claimTypes) == 0 {
		return nil
	}
	asrOK := rt.asrReady == nil || rt.asrReady()
	sliceOK := rt.sliceReady == nil || rt.sliceReady()
	vpOK := rt.voiceprintReady()
	filtered := make([]string, 0, len(rt.claimTypes))
	for _, jt := range rt.claimTypes {
		switch jt {
		case "transcribe":
			if !asrOK {
				continue
			}
		case "slice":
			if !sliceOK {
				continue
			}
		case "voiceprint":
			if !vpOK {
				continue
			}
		}
		filtered = append(filtered, jt)
	}
	return filtered
}

func (w *Worker) ProcessNext(ctx context.Context) (bool, error) {
	w.claimMu.Lock()
	rt := w.runtime.Load()
	claimTypes := w.effectiveClaimTypes(rt)
	if len(claimTypes) == 0 {
		w.claimMu.Unlock()
		return false, nil
	}
	job, ok, err := w.store.ClaimNextJobOfTypes(ctx, w.now(), w.leaseTTL, claimTypes)
	if err != nil || !ok {
		w.claimMu.Unlock()
		if err != nil {
			return false, fmt.Errorf("claim next job: %w", err)
		}
		return false, nil
	}
	jobCtx, cancelJob := context.WithCancelCause(ctx)
	jobCtx = withUsageJobContext(jobCtx, job.SessionID, job.ID)
	w.registerActiveJob(job.ID, job.LeaseToken, job.JobType, effectiveRuntimeASRProvider(rt), cancelJob)
	w.claimMu.Unlock()

	if err := w.executeClaimedJob(ctx, jobCtx, cancelJob, rt, job); err != nil {
		return true, err
	}
	return true, nil
}

func (w *Worker) executeClaimedJob(ctx, jobCtx context.Context, cancelJob context.CancelCauseFunc, rt *workerRuntime, job db.Job) error {
	if rt == nil {
		rt = w.runtime.Load()
	}
	defer cancelJob(nil)
	defer w.unregisterActiveJob(job.ID, job.LeaseToken)

	hbCtx, stopHB := context.WithCancel(context.Background())
	var hbWg sync.WaitGroup
	hbInterval := max(10*time.Millisecond, w.leaseTTL/3)
	hbWg.Go(func() {
		ticker := time.NewTicker(hbInterval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				if err := w.store.RenewJobLease(hbCtx, job.ID, job.LeaseToken, w.now(), w.leaseTTL); err != nil {
					if errors.Is(err, db.ErrLeaseLost) {
						cancelJob(db.ErrLeaseLost)
						return
					}
					w.logger.Warn("renew job lease failed", "job_id", job.ID, "err", err)
				}
			}
		}
	})
	defer func() {
		stopHB()
		hbWg.Wait()
	}()

	var err error
	switch job.JobType {
	case "slice":
		err = w.runSliceJob(jobCtx, rt, job)
	case "voiceprint":
		err = w.runVoiceprintJob(jobCtx, rt, job)
	case "rerun_summarize":
		err = w.runStageRerunSummarize(jobCtx, rt, job)
	case "rerun_embed":
		err = w.runStageRerunEmbedWithRuntime(jobCtx, rt, job)
	case "rerun_correct":
		err = w.runStageRerunCorrect(jobCtx, rt, job)
	default:
		if rt.asr == nil {
			err = permanentErrorf("pipeline ASR provider is disabled")
		} else {
			err = w.runPipeline(jobCtx, rt, job)
		}
	}
	if err == nil {
		return nil
	}

	if errors.Is(err, db.ErrLeaseLost) || errors.Is(context.Cause(jobCtx), db.ErrLeaseLost) {
		w.logger.Warn("pipeline job lease lost; aborting commit", "job_id", job.ID, "attempts", job.Attempts)
		return db.ErrLeaseLost
	}

	if errors.Is(err, db.ErrAssetSuperseded) {
		dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer dbCancel()
		if settleErr := w.store.SettleSupersededJob(dbCtx, job.ID, job.LeaseToken, w.now()); settleErr != nil && !errors.Is(settleErr, db.ErrLeaseLost) {
			w.logger.Warn("settle superseded job failed", "job_id", job.ID, "err", settleErr)
		}
		w.logger.Info("pipeline job superseded by primary asset; skipped commit", "job_id", job.ID, "asset_id", job.AssetID)
		return nil
	}

	if ctx.Err() != nil {
		relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer relCancel()
		if relErr := w.store.ReleaseJobOnShutdown(relCtx, job.ID, job.LeaseToken, w.now()); relErr != nil && !errors.Is(relErr, db.ErrLeaseLost) {
			w.logger.Warn("release job on shutdown failed", "job_id", job.ID, "err", relErr)
		}
		return ctx.Err()
	}

	errMsg := truncateError(err.Error())
	if budgetErr, ok := errors.AsType[*BudgetExceededError](err); ok {
		now := w.now()
		retryAt := budgetErr.ResumeAt.UTC()
		if retryAt.IsZero() || !retryAt.After(now) {
			retryAt = now.Add(time.Minute)
		}
		dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer dbCancel()
		deferCount, scheduledAt, dqErr := w.store.DeferJob(dbCtx, job.ID, job.LeaseToken, errMsg, now, func(_ int) time.Time {
			return retryAt
		})
		if dqErr != nil && !errors.Is(dqErr, db.ErrLeaseLost) {
			return fmt.Errorf("defer job %s after budget limit (%w): %v", job.ID, err, dqErr)
		}
		w.logger.Warn("pipeline paid cloud job deferred by daily budget guard; attempts preserved",
			"job_id", job.ID,
			"job_type", job.JobType,
			"stage", budgetErr.Stage,
			"provider", budgetErr.Provider,
			"reason", budgetErr.Reason,
			"defer_count", deferCount,
			"resume_at", scheduledAt.Format(time.RFC3339),
		)
		return err
	}
	errClass, retryAfter := classifyJobErrorForBackend(err, rt.isBackendOnlineForJob(job.JobType))
	if errClass == jobErrorComputeUnavailable {
		now := w.now()
		dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer dbCancel()
		deferCount, retryAt, dqErr := w.store.DeferJob(dbCtx, job.ID, job.LeaseToken, errMsg, now, func(nextDefer int) time.Time {
			return now.Add(w.computeDeferBackoff(nextDefer, retryAfter))
		})
		if dqErr != nil && !errors.Is(dqErr, db.ErrLeaseLost) {
			return fmt.Errorf("defer job %s after backend error (%w): %v", job.ID, err, dqErr)
		}
		w.logger.Warn("pipeline compute backend unavailable; deferred job without burning attempts",
			"job_id", job.ID,
			"job_type", job.JobType,
			"defer_count", deferCount,
			"backoff", retryAt.Sub(now).String(),
			"retry_after", retryAfter.String(),
			"err", errMsg,
		)
		return err
	}
	if errClass == jobErrorRetryable && job.Attempts < job.MaxAttempts {
		backoff := w.computeBackoff(job.Attempts)
		now := w.now()
		dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer dbCancel()
		if rqErr := w.store.RequeueJob(dbCtx, job.ID, job.LeaseToken, now.Add(backoff), errMsg, now); rqErr != nil && !errors.Is(rqErr, db.ErrLeaseLost) {
			return fmt.Errorf("requeue job %s after error (%w): %v", job.ID, err, rqErr)
		}
		w.logger.Warn("pipeline job failed; requeued with backoff",
			"job_id", job.ID,
			"attempts", job.Attempts,
			"max_attempts", job.MaxAttempts,
			"backoff", backoff.String(),
			"err", errMsg,
		)
		return err
	}

	dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer dbCancel()
	if failErr := w.store.FailJob(dbCtx, job.ID, job.LeaseToken, errMsg, w.now()); failErr != nil && !errors.Is(failErr, db.ErrLeaseLost) {
		return fmt.Errorf("mark job %s failed after error (%w): %v", job.ID, err, failErr)
	}
	w.logger.Error("pipeline job permanently failed",
		"job_id", job.ID,
		"session_id", job.SessionID,
		"attempts", job.Attempts,
		"err", errMsg,
	)
	return err
}

func (w *Worker) runSliceJob(ctx context.Context, rt *workerRuntime, job db.Job) error {
	raw, err := w.store.GetRawRecording(ctx, job.RawRecordingID)
	if err != nil {
		return permanentErrorf("load raw recording %s: %w", job.RawRecordingID, err)
	}

	audioPath, err := ResolveArchivedAudioPath(w.dataDir, raw.StoragePath)
	if err != nil {
		return err
	}

	rawStart, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw.StartedAt))
	if err != nil {
		return permanentErrorf("parse raw recording %s started_at: %w", raw.ID, err)
	}
	rawStart = rawStart.UTC()

	totalDurMs := raw.DurationMs
	if totalDurMs <= 0 {
		if probe, probeErr := ingest.ProbeAudio(ctx, audioPath); probeErr == nil && probe.DurationMs > 0 {
			totalDurMs = probe.DurationMs
		}
	}
	if totalDurMs <= 0 {
		if rawEndParsed, endErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw.EndedAt)); endErr == nil && rawEndParsed.After(rawStart) {
			totalDurMs = rawEndParsed.Sub(rawStart).Milliseconds()
		}
	}
	if totalDurMs <= 0 {
		return permanentErrorf("raw recording %s has non-positive duration", raw.ID)
	}
	rawEnd := rawStart.Add(time.Duration(totalDurMs) * time.Millisecond)

	sliceVADCfg := rt.vad.ForSourceType(raw.SourceType)
	detector := w.vadDetector
	if detector == nil {
		detector, err = NewVADDetector(sliceVADCfg, w.ffmpegBin, w.logger)
		if err != nil {
			return err
		}
	}

	if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "vad", w.now()); err != nil {
		return err
	}
	vadCtx := ctx
	nearfieldRequested := sliceVADCfg.ShouldNearfieldFilter(raw.SourceType)
	if nearfieldRequested {
		vadCtx = WithVADNearfieldFilter(ctx, true)
	}
	var (
		speechSegs        []SpeechSegment
		nearfieldVerified bool
	)
	if nfDet, ok := detector.(NearfieldVADDetector); ok {
		vadRes, detErr := nfDet.DetectSpeechWithNearfield(vadCtx, audioPath, totalDurMs)
		if detErr != nil {
			return fmt.Errorf("detect speech for raw recording %s: %w", raw.ID, detErr)
		}
		speechSegs = vadRes.Segments
		nearfieldVerified = nearfieldRequested && vadRes.HasNearfieldWindows
	} else {
		speechSegs, err = detector.DetectSpeech(vadCtx, audioPath, totalDurMs)
		if err != nil {
			return fmt.Errorf("detect speech for raw recording %s: %w", raw.ID, err)
		}
		if _, isFFmpeg := detector.(*FFmpegSilenceVAD); !isFFmpeg {
			nearfieldVerified = nearfieldRequested
		}
	}

	if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "slicing", w.now()); err != nil {
		return err
	}
	episodes := BuildEpisodes(speechSegs, totalDurMs, sliceVADCfg)

	defaultKind := db.SessionKindConversation
	if raw.SourceType == "phone_memo" {
		defaultKind = db.SessionKindVoiceNote
	} else if db.IsMeetingSourceApp(raw.SourceApp) {
		defaultKind = db.SessionKindMeeting
	}

	epInserts := make([]db.SlicedEpisodeInsert, 0, len(episodes))
	for _, ep := range episodes {
		epStart := rawStart.Add(time.Duration(ep.StartMs) * time.Millisecond)
		epEnd := rawStart.Add(time.Duration(ep.EndMs) * time.Millisecond)
		activeSpansJSON, err := encodeSliceActiveSpansJSON(ep.ActiveSpans, nearfieldVerified)
		if err != nil {
			return fmt.Errorf("marshal active spans: %w", err)
		}
		title := ""
		if len(episodes) == 1 && strings.TrimSpace(raw.TitleHint) != "" {
			title = strings.TrimSpace(raw.TitleHint)
		}
		epInserts = append(epInserts, db.SlicedEpisodeInsert{
			Title:           title,
			Kind:            defaultKind,
			StartedAt:       epStart.UTC().Format(time.RFC3339Nano),
			EndedAt:         epEnd.UTC().Format(time.RFC3339Nano),
			DurationMs:      ep.EndMs - ep.StartMs,
			SourceOffsetMs:  ep.StartMs,
			SourceEndMs:     ep.EndMs,
			ActiveSpansJSON: activeSpansJSON,
		})
	}

	return w.store.CompleteSliceJob(ctx, db.SliceCompletion{
		JobID:          job.ID,
		LeaseToken:     job.LeaseToken,
		RawRecordingID: raw.ID,
		RawDurationMs:  totalDurMs,
		RawEndedAt:     rawEnd.UTC().Format(time.RFC3339Nano),
		Episodes:       epInserts,
		Now:            w.now(),
	})
}

func (w *Worker) runPipeline(ctx context.Context, rt *workerRuntime, job db.Job) error {
	asset, err := w.store.GetAudioAsset(ctx, job.AssetID)
	if err != nil {
		return permanentErrorf("load audio asset %s: %w", job.AssetID, err)
	}
	if asset.Role != "primary" || asset.SessionID != job.SessionID {
		return db.ErrAssetSuperseded
	}

	var snap db.SessionTranscriptSnapshot
	requireCorrection := rt.corrector != nil
	if asset.ASRDone {
		snap, err = w.store.LoadSessionTranscriptForFinalize(ctx, job.ID, job.LeaseToken, job.SessionID, asset.ID, requireCorrection, w.now())
		if err != nil {
			return err
		}
		job.SessionID = snap.Session.ID
	} else {
		idProv, _ := providerIdentity(rt.asr)
		if err := w.checkBudget(ctx, db.UsageStageASR, cmp.Or(idProv, rt.asrProviderName)); err != nil {
			return err
		}
		sess, err := w.store.GetSession(ctx, job.SessionID)
		if err != nil {
			return permanentErrorf("load session %s: %w", job.SessionID, err)
		}

		audioPath, err := ResolveArchivedAudioPath(w.dataDir, asset.StoragePath)
		if err != nil {
			return err
		}

		if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "splitting", w.now()); err != nil {
			return err
		}

		originallyDualTrack := asset.ChannelLayout == "dual_me_remote"
		useDualSplit := originallyDualTrack
		dualChannelsVerified := false
		probedChannels := 0
		probedDurationMs := int64(0)
		if useDualSplit {
			if probe, probeErr := ingest.ProbeAudio(ctx, audioPath); probeErr == nil {
				if probe.DurationMs > 0 {
					probedDurationMs = probe.DurationMs
				}
				if probe.Channels > 0 {
					probedChannels = probe.Channels
					switch {
					case probe.Channels == 1:
						w.logger.Warn("dual_me_remote asset has 1 channel; falling back to single-track mixed transcription",
							"asset_id", asset.ID,
							"session_id", job.SessionID,
						)
						if err := w.store.UpdateAudioAssetChannelLayout(ctx, job.ID, job.LeaseToken, asset.ID, "mono_mixed", w.now()); err != nil {
							return err
						}
						asset.ChannelLayout = "mono_mixed"
						useDualSplit = false
					case probe.Channels == 2:
						dualChannelsVerified = true
					case probe.Channels > 2:
						return permanentErrorf("dual_me_remote asset %s has %d channels, expected 2", asset.ID, probe.Channels)
					}
				}
			}
		}

		leftDone := useDualSplit && db.HasASRTrackDone(asset.ASRTracksDone, ChannelLeft)
		rightDone := useDualSplit && db.HasASRTrackDone(asset.ASRTracksDone, ChannelRight)

		if useDualSplit && leftDone && rightDone {
			snap, err = w.finalizeCheckpointedDualTrack(ctx, job, asset)
			if err != nil {
				return err
			}
			job.SessionID = snap.Session.ID
			asset.CorrectionDone = false
		} else {
			var (
				leftPath   string
				rightPath  string
				leftSilent bool
				clipPath   string
				tmpDir     string
			)
			useClipExtract := !useDualSplit && asset.SourceEndMs > asset.SourceOffsetMs
			useMonoOpusPassthrough := canPassthroughMonoOpus(ctx, asset, audioPath, useDualSplit, probedChannels)
			needsOpusPrep := !useDualSplit && !useMonoOpusPassthrough

			if useDualSplit {
				tmpDir, err = os.MkdirTemp("", "heard-split-*")
				if err != nil {
					return fmt.Errorf("create split temp dir: %w", err)
				}
				defer os.RemoveAll(tmpDir)

				splitRes, splitErr := splitDualTrackOpus(ctx, w.ffmpegBin, audioPath, tmpDir, dualChannelsVerified)
				if splitErr != nil {
					return splitErr
				}
				leftPath = splitRes.LeftPath
				rightPath = splitRes.RightPath
				leftSilent = splitRes.LeftSilent
			} else if needsOpusPrep {
				tmpDir, err = os.MkdirTemp("", "heard-clip-*")
				if err != nil {
					return fmt.Errorf("create clip temp dir: %w", err)
				}
				defer os.RemoveAll(tmpDir)

				clipPath = filepath.Join(tmpDir, "clip.ogg")
				offsetMs, endMs := int64(0), int64(0)
				if useClipExtract {
					offsetMs, endMs = asset.SourceOffsetMs, asset.SourceEndMs
				}
				if err := ExtractSpeechClipOpus(ctx, w.ffmpegBin, audioPath, clipPath, offsetMs, endMs); err != nil {
					return err
				}
			}

			if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "transcribing", w.now()); err != nil {
				return err
			}

			hotwords, err := w.loadHotwordTerms(ctx)
			if err != nil {
				return fmt.Errorf("load hotwords: %w", err)
			}

			nowStr := db.FormatTimestamp(w.now())
			offsetMs := computeAssetOffsetMs(sess.StartedAt, asset.StartedAt)

			if useDualSplit {
				trackDurMs := max(asset.DurationMs, probedDurationMs)
				snap, err = w.runDualTrackASR(ctx, rt, sess, job, asset, leftPath, rightPath, leftSilent, leftDone, rightDone, trackDurMs, offsetMs, hotwords, nowStr, tmpDir)
				if err != nil {
					return err
				}
				job.SessionID = snap.Session.ID
				asset.CorrectionDone = false
			} else {
				asrPath := audioPath
				if needsOpusPrep {
					asrPath = clipPath
				}
				clipDurMs := asset.DurationMs
				if useClipExtract {
					clipDurMs = asset.SourceEndMs - max(int64(0), asset.SourceOffsetMs)
				}
				nearfieldFilter := !originallyDualTrack && asset.ChannelLayout != "dual_me_remote" && rt.vad.ShouldNearfieldFilter(sess.SourceType)
				rawSegs, err := w.transcribeTrackWithWindows(ctx, rt, asrPath, clipDurMs, rt.singleTrackMaxWindow, true, nearfieldFilter, hotwords, tmpDir)
				if err != nil {
					return fmt.Errorf("transcribe mixed audio: %w", err)
				}
				if useClipExtract {
					clipMaxMs := asset.SourceEndMs - max(int64(0), asset.SourceOffsetMs)
					for i := range rawSegs {
						s := min(max(int64(0), rawSegs[i].StartMs), clipMaxMs)
						e := min(max(s, rawSegs[i].EndMs), clipMaxMs)
						rawSegs[i].StartMs = s
						rawSegs[i].EndMs = e
						if len(rawSegs[i].Words) > 0 {
							clamped := make([]provider.ASRWord, len(rawSegs[i].Words))
							for wi, w := range rawSegs[i].Words {
								ws := min(max(int64(0), w.StartMs), clipMaxMs)
								we := min(max(ws, w.EndMs), clipMaxMs)
								w.StartMs = ws
								w.EndMs = we
								clamped[wi] = w
							}
							rawSegs[i].Words = clamped
						}
					}
				}
				if nearfieldFilter && len(rawSegs) > 0 {
					rawSegs = w.filterSingleTrackNearfield(ctx, rt, sess, asset, asrPath, clipDurMs, rawSegs)
				}
				previewSegments := NormalizeMixedSegments(job.SessionID, rawSegs, nowStr)
				isEmptyTranscript, emptyReason := ClassifyEmptyTranscript(previewSegments)
				if isEmptyTranscript {
					cleanupRes, cleanupErr := w.tryCleanupEmptySession(ctx, job, sess, asset, emptyReason, true, "")
					if cleanupErr != nil {
						return cleanupErr
					}
					if cleanupRes.Deleted {
						return nil
					}
				} else {
					rawSegs = w.stitchMultiWindowSpeakers(ctx, rt, sess, asset, ChannelMixed, offsetMs, rawSegs)
				}
				assetSegments := previewSegments
				if !isEmptyTranscript {
					assetSegments = NormalizeMixedSegments(job.SessionID, rawSegs, nowStr)
				}
				for i := range assetSegments {
					assetSegments[i].AssetID = asset.ID
					assetSegments[i].StartMs += offsetMs
					assetSegments[i].EndMs += offsetMs
					if offsetMs != 0 && assetSegments[i].WordsJSON != "" {
						assetSegments[i].WordsJSON = shiftWordsJSON(assetSegments[i].WordsJSON, offsetMs)
					}
					assetSegments[i].SpeakerLabel = namespaceChunkSpeakerLabel(asset.ChunkIndex, assetSegments[i].SpeakerLabel)
				}

				snap, err = w.store.SaveAssetTranscript(ctx, job.ID, job.LeaseToken, job.SessionID, asset.ID, assetSegments, w.now())
				if err != nil {
					return err
				}
				job.SessionID = snap.Session.ID
				asset.CorrectionDone = false
			}
			if rt.asrProviderName != "" {
				if metaErr := w.store.UpdateSessionProcessingMetadata(ctx, job.SessionID, rt.asrProviderName, "", w.now()); metaErr != nil {
					w.logger.Warn("record session asr_provider failed", "session_id", job.SessionID, "err", metaErr)
				}
			}
		}
	}

	if snap.AllPrimaryDone {
		if isEmpty, reason := ClassifyEmptyTranscript(snap.Segments); isEmpty {
			cleanupRes, cleanupErr := w.tryCleanupEmptySession(ctx, job, snap.Session, asset, reason, false, snap.SnapshotHash)
			if cleanupErr != nil {
				return cleanupErr
			}
			if cleanupRes.Deleted {
				return nil
			}
			if cleanupRes.SkippedReason == "snapshot_stale" {
				snap, err = w.store.LoadSessionTranscriptForFinalize(ctx, job.ID, job.LeaseToken, job.SessionID, asset.ID, requireCorrection, w.now())
				if err != nil {
					return err
				}
				job.SessionID = snap.Session.ID
			}
		}
	}

	if rt.corrector != nil && !asset.CorrectionDone {
		var corrDone bool
		snap, corrDone, err = w.correctAssetTranscript(ctx, rt, job, asset, snap)
		if err != nil {
			return err
		}
		job.SessionID = snap.Session.ID
		asset.CorrectionDone = corrDone
	}

	if !snap.AllPrimaryDone {
		return w.store.CompleteAssetASROnly(ctx, job.ID, job.LeaseToken, job.SessionID, w.now())
	}

	for attempt := range maxFinalizeRetries {
		sess := snap.Session
		segments := snap.Segments

		speakerHash, err := w.store.SessionSpeakerDisplayHash(ctx, sess.ID)
		if err != nil {
			return err
		}

		// Lightweight read-only voiceprint pre-match BEFORE chunking & summarizing
		// (short non-blocking timeout; failure/timeout never blocks or fails the pipeline).
		sessionAssets, _ := w.store.ListSessionAudioAssets(ctx, sess.ID)
		preMatch := w.runPreSummarizeVoiceprintMatchWithRuntime(ctx, rt, sess, sessionAssets, segments)
		knownContacts, _ := w.store.ListSpeakerDirectoryNames(ctx)

		if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "chunking", w.now()); err != nil {
			return err
		}

		chunkNow := db.FormatTimestamp(w.now())
		chunks := BuildSemanticChunksWithDisplayNames(job.SessionID, segments, preMatch.displayNames, DefaultMinChunkRunes, DefaultMaxChunkRunes, chunkNow)
		audioDurMs := max(sess.DurationMs, asset.DurationMs)
		sessStats, speakerStats := stats.Aggregate(audioDurMs, segments)
		statsBytes, err := json.Marshal(sessStats)
		if err != nil {
			return fmt.Errorf("marshal session stats: %w", err)
		}

		if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "embedding", w.now()); err != nil {
			return err
		}

		if rt.embedding != nil && len(chunks) > 0 {
			texts := make([]string, len(chunks))
			for i, ch := range chunks {
				texts[i] = ch.Text
			}
			embRes, err := w.callEmbed(ctx, rt, texts)
			if err != nil {
				return fmt.Errorf("embed semantic chunks: %w", err)
			}
			dim, err := validateEmbeddingResult(embRes, len(chunks))
			if err != nil {
				return err
			}
			for i := range chunks {
				chunks[i].EmbeddingModel = embRes.Model
				chunks[i].EmbeddingDim = dim
				chunks[i].EmbeddingBlob = EncodeFloat32Blob(embRes.Vectors[i])
			}
		}

		if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "summarizing", w.now()); err != nil {
			return err
		}

		var summaryOut SummaryOutput
		updateSummary := false
		updateKind := false
		replaceDrafts := false
		if len(segments) > 0 && isShortEpisode(w.shortEpisodeMaxDuration, audioDurMs, sessStats.TotalSpokenMs, segments) {
			summaryOut = BuildLightweightShortSummary(sess, asset, segments, speakerStats)
			updateSummary = true
			updateKind = db.IsValidSessionKind(summaryOut.Kind)
		} else if rt.llm != nil && len(segments) > 0 {
			sumReq := BuildSummarizeRequestWithContext(sess, segments, speakerStats, preMatch.displayNames, knownContacts)
			sumRes, err := w.callSummarize(ctx, rt, sumReq)
			if err != nil {
				return fmt.Errorf("summarize transcript: %w", err)
			}
			summaryOut, err = BuildSummaryOutputWithContext(sess, speakerStats, sumRes, preMatch.hasSelf, db.FormatTimestamp(w.now()))
			if err != nil {
				return err
			}
			updateSummary = true
			updateKind = db.IsValidSessionKind(summaryOut.Kind)
			replaceDrafts = true
		}

		doneNow := w.now()
		doneNowStr := db.FormatTimestamp(doneNow)
		err = w.store.CompletePipelineJob(ctx, db.PipelineCompletion{
			JobID:                       job.ID,
			LeaseToken:                  job.LeaseToken,
			SessionID:                   job.SessionID,
			ExpectedSnapshotHash:        snap.SnapshotHash,
			ExpectedSpeakerSnapshotHash: speakerHash,
			Chunks:                      chunks,
			Speakers:                    stats.ToDBSessionSpeakers(job.SessionID, speakerStats, doneNowStr),
			Drafts:                      summaryOut.Drafts,
			ReplacePipelineDrafts:       replaceDrafts,
			RequireCorrection:           requireCorrection,
			UpdateSummary:               updateSummary,
			UpdateKind:                  updateKind,
			Kind:                        summaryOut.Kind,
			DurationMs:                  sessStats.TotalAudioDurationMs,
			Summary:                     summaryOut.Summary,
			KeyConclusionsJSON:          summaryOut.KeyConclusionsJSON,
			NewTags:                     summaryOut.NewTags,
			StatsJSON:                   string(statsBytes),
			Now:                         doneNow,
		})
		if errors.Is(err, db.ErrSpeakerSnapshotStale) {
			if attempt+1 == maxFinalizeRetries {
				return err
			}
			continue
		}
		if !errors.Is(err, db.ErrSessionSnapshotStale) {
			if err == nil {
				w.enqueuePostCompleteVoiceprintJobs(ctx, job.SessionID)
			}
			return err
		}

		settled, settleErr := w.store.TrySettleStaleFinalizer(ctx, job.ID, job.LeaseToken, job.SessionID, requireCorrection, w.now())
		if settleErr != nil {
			return settleErr
		}
		if settled {
			return nil
		}
		if attempt+1 == maxFinalizeRetries {
			return err
		}

		snap, err = w.store.LoadSessionTranscriptForFinalize(ctx, job.ID, job.LeaseToken, job.SessionID, asset.ID, requireCorrection, w.now())
		if err != nil {
			return err
		}
		job.SessionID = snap.Session.ID
		if !snap.AllPrimaryDone {
			return w.store.CompleteAssetASROnly(ctx, job.ID, job.LeaseToken, job.SessionID, w.now())
		}
	}
	return nil
}

func (rt *workerRuntime) shouldUseAudioGroundedCorrection(rerunMode bool) bool {
	if rt == nil || !rt.correctionAudioGrounded {
		return false
	}
	if rt.correctionAudioMode == "manual" {
		return rerunMode
	}
	return true
}

func (w *Worker) correctAssetTranscript(ctx context.Context, rt *workerRuntime, job db.Job, asset db.AudioAsset, snap db.SessionTranscriptSnapshot) (db.SessionTranscriptSnapshot, bool, error) {
	return w.correctAssetTranscriptWithMode(ctx, rt, job, asset, snap, false)
}

type correctionGlossaryPair struct {
	from string
	to   string
}

type assetAudioRefinementOutcome struct {
	assetID            string
	refinedSegments    []db.TranscriptSegment
	allocatedNewLabels []string
	markDone           bool
	failedWindows      int
	totalWindows       int
	structuralChanged  bool
	rewritten          int
	splitSources       int
	splitSegments      int
	speakerFixed       int
	dropped            int
	rejected           int
}

func computeTranscriptStructuralSignature(segments []db.TranscriptSegment) string {
	h := sha256.New()
	for _, seg := range segments {
		fmt.Fprintf(h, "%s\x00%d\x00%s\x00%s\x00%d\x00%d\n",
			seg.AssetID, seg.Seq, seg.SpeakerLabel, seg.Channel, seg.StartMs, seg.EndMs)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (w *Worker) persistCorrectionGlossaryHits(ctx context.Context, sessionID string, counts map[correctionGlossaryPair]int) {
	if len(counts) == 0 {
		return
	}
	rawHits := make([]db.CorrectionGlossaryHit, 0, len(counts))
	for pair, cnt := range counts {
		rawHits = append(rawHits, db.CorrectionGlossaryHit{
			From:        pair.from,
			To:          pair.to,
			Occurrences: cnt,
		})
	}
	if hits := ExtractHotwordCandidatesFromPairs(rawHits); len(hits) > 0 {
		if recErr := w.store.RecordCorrectionGlossaryHits(ctx, sessionID, hits, w.now()); recErr != nil {
			w.logger.Warn("record correction glossary hits failed", "session_id", sessionID, "err", recErr)
		}
	}
}

func (w *Worker) loadConfirmedSpeakerLabels(ctx context.Context, sessionID string) []string {
	speakers, err := w.store.ListSessionSpeakers(ctx, sessionID)
	if err != nil || len(speakers) == 0 {
		return nil
	}
	var out []string
	for _, sp := range speakers {
		if strings.TrimSpace(sp.ConfirmedAt) != "" {
			if lbl := strings.TrimSpace(sp.SpeakerLabel); lbl != "" {
				out = append(out, lbl)
			}
		}
	}
	return out
}

func (w *Worker) refineAssetAudioInMemory(
	ctx context.Context,
	rt *workerRuntime,
	job db.Job,
	sess db.Session,
	asset db.AudioAsset,
	audioPath string,
	rawSegments []db.TranscriptSegment,
	knownSpeakers []string,
	reservedSpeakers []string,
	hotwords []string,
	tags []string,
	glossary *[]provider.GlossaryEntry,
	glossarySeen map[string]struct{},
	glossaryCounts map[correctionGlossaryPair]int,
	nextSpeakerNum *int,
	rerunMode bool,
) (assetAudioRefinementOutcome, error) {
	out := assetAudioRefinementOutcome{
		assetID:  asset.ID,
		markDone: true,
	}
	if len(rawSegments) == 0 {
		return out, nil
	}

	tmpDir, tmpErr := os.MkdirTemp("", "heard-corr-audio-*")
	if tmpErr != nil {
		return assetAudioRefinementOutcome{}, fmt.Errorf("create temp dir for audio-grounded correction: %w", tmpErr)
	}
	defer os.RemoveAll(tmpDir)

	dualTrack := asset.ChannelLayout == "dual_me_remote" || hasDualTrackChannel(rawSegments)
	assetOffsetMs := computeAssetOffsetMs(sess.StartedAt, asset.StartedAt)
	assetDurMs := asset.DurationMs
	if asset.SourceEndMs > asset.SourceOffsetMs {
		assetDurMs = asset.SourceEndMs - max(int64(0), asset.SourceOffsetMs)
	}
	segTenths := computeAudioSegmentTokenTenths(rawSegments, assetOffsetMs, dualTrack)
	buckets := BuildAudioCorrectionBuckets(rawSegments, assetOffsetMs, assetDurMs)
	baseFileOffsetMs := max(int64(0), asset.SourceOffsetMs)

	out.refinedSegments = make([]db.TranscriptSegment, 0, len(rawSegments))
	allocatedSeen := make(map[string]struct{})

	appendUntouchedWindow := func(segs []db.TranscriptSegment) {
		for _, seg := range segs {
			out.refinedSegments = append(out.refinedSegments, buildUntouchedAudioSegment(seg))
		}
	}

	for _, bucket := range buckets {
		for start := bucket.StartIdx; start < bucket.EndIdx; {
			if ctx.Err() != nil {
				return assetAudioRefinementOutcome{}, context.Cause(ctx)
			}
			metaReq := provider.CorrectTranscriptRequest{
				SessionTitle:       sess.Title,
				SourceType:         sess.SourceType,
				SourceApp:          sess.SourceApp,
				Tags:               tags,
				Speakers:           knownSpeakers,
				Hotwords:           hotwords,
				SessionGlossary:    *glossary,
				AudioFormat:        provider.DefaultAudioGroundedFormat,
				AudioWindowStartMs: bucket.AudioStartMs,
				AudioWindowEndMs:   bucket.AudioEndMs,
				DualTrack:          dualTrack,
			}
			win, nextStart := nextAudioCorrectionWindowInBucket(rawSegments, segTenths, start, bucket, assetOffsetMs, CorrectionWindowOptions{
				MaxWindowTokens: w.correctionMaxWindowTokens,
				ContextTokens:   DefaultCorrectionContextTokens,
				PromptOverhead:  metaReq,
			})
			winIdx := out.totalWindows
			out.totalWindows++

			req := metaReq
			req.Hotwords = win.Hotwords
			req.SessionGlossary = win.SessionGlossary
			req.AudioWindowStartMs = win.AudioStartMs
			req.AudioWindowEndMs = win.AudioEndMs
			req.ContextBefore = toCorrectionLines(win.ContextBefore)
			req.Window = toAudioCorrectionLines(win.Segments, assetOffsetMs)
			req.ContextAfter = toCorrectionLines(win.ContextAfter)

			if estTokens := EstimateCorrectionPromptTokens(req); estTokens > w.correctionMaxWindowTokens {
				out.failedWindows++
				w.logger.Warn("audio refinement window exceeds token budget; skipping window",
					"job_id", job.ID,
					"session_id", job.SessionID,
					"asset_id", asset.ID,
					"window_index", winIdx,
					"estimated_tokens", estTokens,
					"max_window_tokens", w.correctionMaxWindowTokens,
				)
				if rerunMode {
					return assetAudioRefinementOutcome{}, fmt.Errorf("audio refinement window %d exceeded token budget (%d > %d)", winIdx, estTokens, w.correctionMaxWindowTokens)
				}
				appendUntouchedWindow(win.Segments)
				start = nextStart
				continue
			}

			fileStartMs := baseFileOffsetMs + win.AudioStartMs
			fileEndMs := baseFileOffsetMs + win.AudioEndMs
			if asset.SourceEndMs > asset.SourceOffsetMs {
				if fileStartMs >= asset.SourceEndMs {
					out.failedWindows++
					if rerunMode {
						return assetAudioRefinementOutcome{}, fmt.Errorf("audio refinement window %d outside episode bounds", winIdx)
					}
					appendUntouchedWindow(win.Segments)
					start = nextStart
					continue
				}
				fileEndMs = min(fileEndMs, asset.SourceEndMs)
			}
			if fileEndMs <= fileStartMs {
				out.failedWindows++
				if rerunMode {
					return assetAudioRefinementOutcome{}, fmt.Errorf("audio refinement window %d has non-positive duration", winIdx)
				}
				appendUntouchedWindow(win.Segments)
				start = nextStart
				continue
			}

			oggPath := filepath.Join(tmpDir, fmt.Sprintf("win-%04d.ogg", winIdx))
			extErr := ExtractSpeechClipOpus(ctx, w.ffmpegBin, audioPath, oggPath, fileStartMs, fileEndMs)
			var oggBytes []byte
			if extErr == nil {
				oggBytes, extErr = os.ReadFile(oggPath)
			}
			_ = os.Remove(oggPath)
			if extErr != nil {
				if ctx.Err() != nil {
					return assetAudioRefinementOutcome{}, context.Cause(ctx)
				}
				out.failedWindows++
				w.logger.Warn("audio refinement Ogg Opus extraction failed",
					"job_id", job.ID,
					"session_id", job.SessionID,
					"asset_id", asset.ID,
					"window_index", winIdx,
					"err", extErr,
				)
				if rerunMode {
					return assetAudioRefinementOutcome{}, fmt.Errorf("extract audio refinement window %d: %w", winIdx, extErr)
				}
				appendUntouchedWindow(win.Segments)
				start = nextStart
				continue
			}
			req.AudioData = oggBytes

			winAudioDurMs := max(int64(0), win.AudioEndMs-win.AudioStartMs)
			res, corrErr := w.callCorrect(ctx, rt, req, winAudioDurMs)
			if corrErr != nil {
				if _, isBudget := errors.AsType[*BudgetExceededError](corrErr); isBudget {
					return assetAudioRefinementOutcome{}, corrErr
				}
				if ctx.Err() != nil {
					return assetAudioRefinementOutcome{}, context.Cause(ctx)
				}
				out.failedWindows++
				corrProv, _ := providerIdentity(rt.corrector)
				provName, statusCode, errCategory := classifyCorrectionWindowError(corrErr, corrProv)
				w.logger.Warn("audio refinement window failed",
					"job_id", job.ID,
					"session_id", job.SessionID,
					"asset_id", asset.ID,
					"window_index", winIdx,
					"provider", provName,
					"status_code", statusCode,
					"error_category", errCategory,
				)
				if rerunMode {
					return assetAudioRefinementOutcome{}, fmt.Errorf("audio refinement window %d failed (%s): %w", winIdx, errCategory, corrErr)
				}
				appendUntouchedWindow(win.Segments)
				start = nextStart
				continue
			}

			remainingAfterWindow := len(rawSegments) - nextStart
			allowDropAll := len(out.refinedSegments) > 0 || remainingAfterWindow > 0
			opRes := ApplyAudioRefinementOps(win.Segments, res.Ops, AudioRefinementOptions{
				DualTrack:        dualTrack,
				KnownSpeakers:    knownSpeakers,
				ReservedSpeakers: reservedSpeakers,
				ChunkIndex:       asset.ChunkIndex,
				NextSpeakerNum:   *nextSpeakerNum,
				AllowDropAll:     allowDropAll,
			})
			*nextSpeakerNum = opRes.NextSpeakerNum
			if opRes.Rejected > 0 {
				w.logger.Warn("rejected unsafe audio refinement ops",
					"job_id", job.ID,
					"session_id", job.SessionID,
					"asset_id", asset.ID,
					"window_index", winIdx,
					"rewritten", opRes.Rewritten,
					"split_sources", opRes.SplitSources,
					"speaker_fixed", opRes.SpeakerFixed,
					"dropped", opRes.Dropped,
					"rejected", opRes.Rejected,
				)
			}

			out.refinedSegments = append(out.refinedSegments, opRes.Segments...)
			for _, allocated := range opRes.AllocatedNewLabels {
				if _, seen := allocatedSeen[allocated]; !seen && allocated != "" {
					allocatedSeen[allocated] = struct{}{}
					out.allocatedNewLabels = append(out.allocatedNewLabels, allocated)
				}
			}
			out.rewritten += opRes.Rewritten
			out.splitSources += opRes.SplitSources
			out.splitSegments += opRes.SplitSegments
			out.speakerFixed += opRes.SpeakerFixed
			out.dropped += opRes.Dropped
			out.rejected += opRes.Rejected
			if opRes.StructuralChanged {
				out.structuralChanged = true
			}

			for _, hit := range opRes.HotwordDiffPairs {
				normFrom := strings.TrimSpace(hit.From)
				normTo := strings.TrimSpace(hit.To)
				if normFrom == "" || normTo == "" || normFrom == normTo {
					continue
				}
				glossaryCounts[correctionGlossaryPair{from: normFrom, to: normTo}] += max(1, hit.Occurrences)
				if _, exists := glossarySeen[normFrom]; !exists && len(*glossary) < maxSessionGlossaryEntries {
					glossarySeen[normFrom] = struct{}{}
					*glossary = append(*glossary, provider.GlossaryEntry{
						From: normFrom,
						To:   normTo,
					})
				}
			}

			start = nextStart
		}
	}

	// Defensive double guard: an asset with raw segments must never drop to 0 active segments.
	if len(out.refinedSegments) == 0 && len(rawSegments) > 0 {
		out.refinedSegments = make([]db.TranscriptSegment, len(rawSegments))
		for i, seg := range rawSegments {
			out.refinedSegments[i] = buildUntouchedAudioSegment(seg)
		}
		out.dropped = 0
	}
	out.markDone = out.failedWindows == 0
	return out, nil
}

func (w *Worker) correctAssetTranscriptWithMode(ctx context.Context, rt *workerRuntime, job db.Job, asset db.AudioAsset, snap db.SessionTranscriptSnapshot, rerunMode bool) (db.SessionTranscriptSnapshot, bool, error) {
	assetID := asset.ID
	if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "correcting", w.now()); err != nil {
		return db.SessionTranscriptSnapshot{}, false, err
	}

	useAudio := rt.shouldUseAudioGroundedCorrection(rerunMode)
	corrStage := db.UsageStageTextCorrect
	if useAudio {
		corrStage = db.UsageStageAudioRefine
	}
	idProv, _ := providerIdentity(rt.corrector)
	// Enforce soft daily budget once at asset correction entry so admitted
	// multi-window correction finishes and persists without discarding paid windows.
	if err := w.checkBudget(ctx, corrStage, cmp.Or(idProv, "openai_compat")); err != nil {
		return db.SessionTranscriptSnapshot{}, false, err
	}

	var audioPath string
	if useAudio {
		resolvedPath, resolveErr := ResolveArchivedAudioPath(w.dataDir, asset.StoragePath)
		if resolveErr != nil {
			if rerunMode {
				// Never silently downgrade an explicit audio-grounded rerun to pure text:
				// returning empty edits would wipe previously accepted audio corrections.
				return db.SessionTranscriptSnapshot{}, false, fmt.Errorf("audio-grounded correction rerun requires archived audio: %w", resolveErr)
			}
			w.logger.Warn("audio-grounded correction unavailable; archived audio inaccessible; falling back to pure-text correction",
				"job_id", job.ID,
				"session_id", job.SessionID,
				"asset_id", assetID,
				"err", resolveErr,
			)
			useAudio = false
		} else {
			audioPath = resolvedPath
		}
	}

	hotwords, err := w.loadHotwordTerms(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return db.SessionTranscriptSnapshot{}, false, context.Cause(ctx)
		}
		w.logger.Warn("load personal hotwords failed; continuing correction without hotwords",
			"job_id", job.ID,
			"session_id", job.SessionID,
		)
	}

	var tags []string
	if snap.Session.TagsJSON != "" {
		_ = json.Unmarshal([]byte(snap.Session.TagsJSON), &tags)
	}

	if useAudio {
		if err := w.store.EnsureAssetRawSnapshot(ctx, job.SessionID, assetID); err != nil {
			return db.SessionTranscriptSnapshot{}, false, err
		}
		rawAssetSegs, err := w.store.ListRawAssetTranscriptSegments(ctx, job.SessionID, assetID)
		if err != nil {
			return db.SessionTranscriptSnapshot{}, false, err
		}
		if len(rawAssetSegs) == 0 {
			saved, err := w.store.ReplaceAssetRefinedSegments(ctx, job.ID, job.LeaseToken, job.SessionID, assetID, nil, true, w.now())
			if err == nil {
				_ = w.store.UpdateSessionProcessingMetadata(ctx, job.SessionID, "", "audio_grounded", w.now())
			}
			return saved, err == nil, err
		}

		allRawSegs, _ := w.store.ListRawSessionTranscriptSegments(ctx, job.SessionID)
		knownSpeakers := collectDistinctSpeakers(allRawSegs)
		if len(knownSpeakers) == 0 {
			knownSpeakers = collectDistinctSpeakers(snap.Segments)
		}
		reservedSpeakers := w.loadConfirmedSpeakerLabels(ctx, job.SessionID)
		nextSpeakerNum := max(ComputeNextSpeakerNumber(knownSpeakers), ComputeNextSpeakerNumber(reservedSpeakers))

		var (
			glossary       []provider.GlossaryEntry
			glossarySeen   = make(map[string]struct{})
			glossaryCounts = make(map[correctionGlossaryPair]int)
		)
		outcome, refErr := w.refineAssetAudioInMemory(
			ctx, rt, job, snap.Session, asset, audioPath, rawAssetSegs,
			knownSpeakers, reservedSpeakers, hotwords, tags, &glossary, glossarySeen, glossaryCounts, &nextSpeakerNum, rerunMode,
		)
		if refErr != nil {
			return db.SessionTranscriptSnapshot{}, false, refErr
		}
		if ctx.Err() != nil {
			return db.SessionTranscriptSnapshot{}, false, context.Cause(ctx)
		}

		w.persistCorrectionGlossaryHits(ctx, job.SessionID, glossaryCounts)
		if !outcome.markDone {
			w.logger.Warn("audio refinement completed with degraded windows; leaving correction_done=0 for retryability",
				"job_id", job.ID,
				"session_id", job.SessionID,
				"asset_id", assetID,
				"failed_windows", outcome.failedWindows,
				"total_windows", outcome.totalWindows,
			)
		}
		saved, err := w.store.ReplaceSessionAssetsRefinedSegments(ctx, job.ID, job.LeaseToken, job.SessionID, []db.AssetRefinedSegments{
			{
				AssetID:            assetID,
				Segments:           outcome.refinedSegments,
				MarkDone:           outcome.markDone,
				AllocatedNewLabels: outcome.allocatedNewLabels,
			},
		}, w.now())
		if err == nil && outcome.markDone {
			_ = w.store.UpdateSessionProcessingMetadata(ctx, job.SessionID, "", "audio_grounded", w.now())
		}
		return saved, outcome.markDone && err == nil, err
	}

	// Pure-text sparse correction path (unchanged behavior and guardrails).
	assetSegments := make([]db.TranscriptSegment, 0, len(snap.Segments))
	idBySeq := make(map[int]int64, len(snap.Segments))
	idxBySeq := make(map[int]int, len(snap.Segments))
	for _, seg := range snap.Segments {
		if seg.AssetID == assetID {
			if rerunMode {
				// Build rerun correction prompts from raw ASR text in memory without
				// pre-clearing persisted corrected_text in SQLite.
				seg.CorrectedText = ""
			}
			idxBySeq[seg.Seq] = len(assetSegments)
			assetSegments = append(assetSegments, seg)
			idBySeq[seg.Seq] = seg.ID
		}
	}

	if len(assetSegments) == 0 {
		if rerunMode {
			saved, err := w.store.ReplaceAssetCorrections(ctx, job.ID, job.LeaseToken, job.SessionID, assetID, nil, w.now())
			return saved, err == nil, err
		}
		saved, err := w.store.SaveAssetCorrectionsWithStatus(ctx, job.ID, job.LeaseToken, job.SessionID, assetID, nil, true, w.now())
		return saved, err == nil, err
	}

	speakers := collectDistinctSpeakers(snap.Segments)
	segTenths := computeSegmentTokenTenths(assetSegments)

	var (
		glossary       []provider.GlossaryEntry
		glossarySeen   = make(map[string]struct{})
		glossaryCounts = make(map[correctionGlossaryPair]int)
		updatesByID    = make(map[int64]string)
		failedWindows  int
		totalWindows   int
	)

	applyWindowResult := func(winSegments []db.TranscriptSegment, res provider.CorrectTranscriptResult, winIdx int) {
		applied, confirmed, rejected := applySparseCorrectionsWithGlossary(winSegments, res.Edits, false)
		if rejected > 0 {
			w.logger.Warn("rejected unsafe transcript correction edits",
				"job_id", job.ID,
				"session_id", job.SessionID,
				"asset_id", assetID,
				"window_index", winIdx,
				"applied", len(applied),
				"rejected", rejected,
			)
		}
		for seq, corrected := range applied {
			if segID, ok := idBySeq[seq]; ok {
				updatesByID[segID] = corrected
			}
			// Update in-memory CorrectedText so subsequent windows receive
			// already-corrected text in ContextBefore.
			if idx, ok := idxBySeq[seq]; ok {
				assetSegments[idx].CorrectedText = corrected
				segTenths[idx] = estimateTokenTenths(provider.FormatCorrectionLine(provider.CorrectionLine{
					Seq:     assetSegments[idx].Seq,
					Speaker: assetSegments[idx].SpeakerLabel,
					Text:    corrected,
				}))
			}
		}
		for _, entry := range confirmed {
			normFrom := strings.TrimSpace(entry.From)
			normTo := strings.TrimSpace(entry.To)
			if normFrom == "" || normTo == "" || normFrom == normTo {
				continue
			}
			glossaryCounts[correctionGlossaryPair{from: normFrom, to: normTo}]++
			if _, exists := glossarySeen[normFrom]; !exists && len(glossary) < maxSessionGlossaryEntries {
				glossarySeen[normFrom] = struct{}{}
				glossary = append(glossary, provider.GlossaryEntry{
					From: normFrom,
					To:   normTo,
				})
			}
		}
	}

	buildMetaReq := func() provider.CorrectTranscriptRequest {
		return provider.CorrectTranscriptRequest{
			SessionTitle:    snap.Session.Title,
			SourceType:      snap.Session.SourceType,
			SourceApp:       snap.Session.SourceApp,
			Tags:            tags,
			Speakers:        speakers,
			Hotwords:        hotwords,
			SessionGlossary: glossary,
		}
	}

	for start := 0; start < len(assetSegments); {
		if ctx.Err() != nil {
			return db.SessionTranscriptSnapshot{}, false, context.Cause(ctx)
		}
		metaReq := buildMetaReq()
		win, nextStart := nextCorrectionWindow(assetSegments, segTenths, start, CorrectionWindowOptions{
			MaxWindowTokens: w.correctionMaxWindowTokens,
			ContextTokens:   DefaultCorrectionContextTokens,
			PromptOverhead:  metaReq,
		})
		winIdx := totalWindows
		totalWindows++

		req := metaReq
		req.Hotwords = win.Hotwords
		req.SessionGlossary = win.SessionGlossary
		req.ContextBefore = toCorrectionLines(win.ContextBefore)
		req.Window = toCorrectionLines(win.Segments)
		req.ContextAfter = toCorrectionLines(win.ContextAfter)

		if estTokens := EstimateCorrectionPromptTokens(req); estTokens > w.correctionMaxWindowTokens {
			failedWindows++
			w.logger.Warn("transcript correction window exceeds token budget; skipping window",
				"job_id", job.ID,
				"session_id", job.SessionID,
				"asset_id", assetID,
				"window_index", winIdx,
				"audio_grounded", false,
				"estimated_tokens", estTokens,
				"max_window_tokens", w.correctionMaxWindowTokens,
			)
			start = nextStart
			continue
		}

		res, corrErr := w.callCorrect(ctx, rt, req, 0)
		if corrErr != nil {
			if _, isBudget := errors.AsType[*BudgetExceededError](corrErr); isBudget {
				return db.SessionTranscriptSnapshot{}, false, corrErr
			}
			if ctx.Err() != nil {
				return db.SessionTranscriptSnapshot{}, false, context.Cause(ctx)
			}
			failedWindows++
			corrProv, _ := providerIdentity(rt.corrector)
			provName, statusCode, errCategory := classifyCorrectionWindowError(corrErr, corrProv)
			w.logger.Warn("transcript correction window failed; degrading gracefully",
				"job_id", job.ID,
				"session_id", job.SessionID,
				"asset_id", assetID,
				"window_index", winIdx,
				"audio_grounded", false,
				"provider", provName,
				"status_code", statusCode,
				"error_category", errCategory,
			)
			start = nextStart
			continue
		}
		applyWindowResult(win.Segments, res, winIdx)
		start = nextStart
	}

	if ctx.Err() != nil {
		return db.SessionTranscriptSnapshot{}, false, context.Cause(ctx)
	}
	if rerunMode && failedWindows > 0 {
		w.logger.Warn("transcript correction rerun had failed windows; preserving prior corrected_text",
			"job_id", job.ID,
			"session_id", job.SessionID,
			"asset_id", assetID,
			"failed_windows", failedWindows,
			"total_windows", totalWindows,
		)
		return db.SessionTranscriptSnapshot{}, false, fmt.Errorf("transcript correction rerun failed on %d/%d windows", failedWindows, totalWindows)
	}
	w.persistCorrectionGlossaryHits(ctx, job.SessionID, glossaryCounts)

	markDone := failedWindows == 0
	if failedWindows > 0 {
		w.logger.Warn("transcript correction completed with degraded windows; leaving correction_done=0 for retryability",
			"job_id", job.ID,
			"session_id", job.SessionID,
			"asset_id", assetID,
			"failed_windows", failedWindows,
			"total_windows", totalWindows,
		)
	}

	if rerunMode {
		saved, err := w.store.ReplaceAssetCorrections(ctx, job.ID, job.LeaseToken, job.SessionID, assetID, updatesByID, w.now())
		if err == nil {
			_ = w.store.UpdateSessionProcessingMetadata(ctx, job.SessionID, "", "text", w.now())
		}
		return saved, err == nil, err
	}
	saved, err := w.store.SaveAssetCorrectionsWithStatus(ctx, job.ID, job.LeaseToken, job.SessionID, assetID, updatesByID, markDone, w.now())
	if err == nil && markDone {
		_ = w.store.UpdateSessionProcessingMetadata(ctx, job.SessionID, "", "text", w.now())
	}
	return saved, markDone && err == nil, err
}

func namespaceChunkSpeakerLabel(chunkIndex int, label string) string {
	lbl := strings.TrimSpace(label)
	if chunkIndex <= 0 || lbl == "" || lbl == stats.SelfSpeakerLabel {
		return lbl
	}
	return fmt.Sprintf("c%d_%s", chunkIndex, lbl)
}

func (w *Worker) runStageRerunSummarize(ctx context.Context, rt *workerRuntime, job db.Job) error {
	if rt.llm == nil {
		return permanentErrorf("LLM provider is not configured for summarize rerun")
	}
	sess, err := w.store.GetSession(ctx, job.SessionID)
	if err != nil {
		return permanentErrorf("load session %s for summarize rerun: %w", job.SessionID, err)
	}
	segments, err := w.store.ListTranscriptSegments(ctx, sess.ID)
	if err != nil {
		return fmt.Errorf("list transcript segments for summarize rerun %s: %w", sess.ID, err)
	}
	assets, err := w.store.ListSessionAudioAssets(ctx, sess.ID)
	if err != nil {
		return fmt.Errorf("list session assets for summarize rerun %s: %w", sess.ID, err)
	}

	preMatch := w.runPreSummarizeVoiceprintMatchWithRuntime(ctx, rt, sess, assets, segments)
	knownContacts, _ := w.store.ListSpeakerDirectoryNames(ctx)
	_, speakerStats := stats.Aggregate(sess.DurationMs, segments)

	if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "summarizing", w.now()); err != nil {
		return err
	}

	var summaryOut SummaryOutput
	updateSummary := false
	updateKind := false
	replaceDrafts := false
	if len(segments) > 0 {
		sumReq := BuildSummarizeRequestWithContext(sess, segments, speakerStats, preMatch.displayNames, knownContacts)
		sumRes, err := w.callSummarize(ctx, rt, sumReq)
		if err != nil {
			return fmt.Errorf("summarize transcript rerun: %w", err)
		}
		summaryOut, err = BuildSummaryOutputWithContext(sess, speakerStats, sumRes, preMatch.hasSelf, db.FormatTimestamp(w.now()))
		if err != nil {
			return err
		}
		updateSummary = true
		updateKind = db.IsValidSessionKind(summaryOut.Kind)
		replaceDrafts = true
	}

	doneNow := w.now()
	return w.store.CompleteStageRerunSummarizeJob(ctx, db.PipelineCompletion{
		JobID:                 job.ID,
		LeaseToken:            job.LeaseToken,
		SessionID:             sess.ID,
		Drafts:                summaryOut.Drafts,
		ReplacePipelineDrafts: replaceDrafts,
		UpdateSummary:         updateSummary,
		UpdateKind:            updateKind,
		Kind:                  summaryOut.Kind,
		Summary:               summaryOut.Summary,
		KeyConclusionsJSON:    summaryOut.KeyConclusionsJSON,
		NewTags:               summaryOut.NewTags,
		Now:                   doneNow,
	})
}

func (w *Worker) runStageRerunEmbed(ctx context.Context, job db.Job) error {
	return w.runStageRerunEmbedWithRuntime(ctx, w.runtime.Load(), job)
}

func (w *Worker) runStageRerunEmbedWithRuntime(ctx context.Context, rt *workerRuntime, job db.Job) error {
	if rt == nil || rt.embedding == nil {
		return permanentErrorf("embedding provider is not configured for embed rerun")
	}
	sess, err := w.store.GetSession(ctx, job.SessionID)
	if err != nil {
		return permanentErrorf("load session %s for embed rerun: %w", job.SessionID, err)
	}
	segments, err := w.store.ListTranscriptSegments(ctx, sess.ID)
	if err != nil {
		return fmt.Errorf("list transcript segments for embed rerun %s: %w", sess.ID, err)
	}
	assets, err := w.store.ListSessionAudioAssets(ctx, sess.ID)
	if err != nil {
		return fmt.Errorf("list session assets for embed rerun %s: %w", sess.ID, err)
	}

	for attempt := range maxFinalizeRetries {
		speakerHash, err := w.store.SessionSpeakerDisplayHash(ctx, sess.ID)
		if err != nil {
			return err
		}
		preMatch := w.runPreSummarizeVoiceprintMatchWithRuntime(ctx, rt, sess, assets, segments)

		if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "chunking", w.now()); err != nil {
			return err
		}
		chunks := BuildSemanticChunksWithDisplayNames(sess.ID, segments, preMatch.displayNames, DefaultMinChunkRunes, DefaultMaxChunkRunes, db.FormatTimestamp(w.now()))

		if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "embedding", w.now()); err != nil {
			return err
		}
		if len(chunks) > 0 {
			texts := make([]string, len(chunks))
			for i, ch := range chunks {
				texts[i] = ch.Text
			}
			embRes, err := w.callEmbed(ctx, rt, texts)
			if err != nil {
				return fmt.Errorf("embed semantic chunks rerun: %w", err)
			}
			dim, err := validateEmbeddingResult(embRes, len(chunks))
			if err != nil {
				return err
			}
			for i := range chunks {
				chunks[i].EmbeddingModel = embRes.Model
				chunks[i].EmbeddingDim = dim
				chunks[i].EmbeddingBlob = EncodeFloat32Blob(embRes.Vectors[i])
			}
		}

		err = w.store.CompleteStageRerunEmbedJob(ctx, job.ID, job.LeaseToken, sess.ID, speakerHash, chunks, w.now())
		if errors.Is(err, db.ErrSpeakerSnapshotStale) {
			if attempt+1 == maxFinalizeRetries {
				return err
			}
			continue
		}
		return err
	}
	return nil
}

func (w *Worker) runStageRerunCorrect(ctx context.Context, rt *workerRuntime, job db.Job) error {
	if rt.corrector == nil {
		return permanentErrorf("transcript corrector is not configured for correct rerun")
	}
	sess, err := w.store.GetSession(ctx, job.SessionID)
	if err != nil {
		return permanentErrorf("load session %s for correct rerun: %w", job.SessionID, err)
	}
	assets, err := w.store.ListSessionAudioAssets(ctx, sess.ID)
	if err != nil {
		return fmt.Errorf("list session assets for correct rerun %s: %w", sess.ID, err)
	}

	var pendingAssets []db.AudioAsset
	for _, a := range assets {
		if a.Role == "primary" && !a.CorrectionDone {
			pendingAssets = append(pendingAssets, a)
		}
	}

	useAudio := rt.shouldUseAudioGroundedCorrection(true)
	var (
		structuralChanged bool
		vpHashChanged     bool
	)

	if useAudio && len(pendingAssets) > 0 {
		if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "correcting", w.now()); err != nil {
			return err
		}
		idProv, _ := providerIdentity(rt.corrector)
		if err := w.checkBudget(ctx, db.UsageStageAudioRefine, cmp.Or(idProv, "openai_compat")); err != nil {
			return err
		}

		// Validate archived audio existence for ALL pending primary assets BEFORE
		// running any model calls or mutating SQLite, never downgrading to pure text.
		audioPaths := make(map[string]string, len(pendingAssets))
		for _, a := range pendingAssets {
			resolvedPath, resolveErr := ResolveArchivedAudioPath(w.dataDir, a.StoragePath)
			if resolveErr != nil {
				return fmt.Errorf("audio-grounded correction rerun requires archived audio for asset %s: %w", a.ID, resolveErr)
			}
			audioPaths[a.ID] = resolvedPath
		}

		beforeSegs, err := w.store.ListTranscriptSegmentsWithWords(ctx, sess.ID)
		if err != nil {
			return fmt.Errorf("load active segments before audio rerun %s: %w", sess.ID, err)
		}
		beforeStructSig := computeTranscriptStructuralSignature(beforeSegs)
		beforeVPHash := db.ComputeVoiceprintTranscriptHashFromSegments(beforeSegs)

		for _, a := range pendingAssets {
			if err := w.store.EnsureAssetRawSnapshot(ctx, sess.ID, a.ID); err != nil {
				return fmt.Errorf("ensure raw snapshot for asset %s: %w", a.ID, err)
			}
		}

		allRawSegs, err := w.store.ListRawSessionTranscriptSegments(ctx, sess.ID)
		if err != nil {
			return fmt.Errorf("list raw session segments for audio rerun %s: %w", sess.ID, err)
		}
		knownSpeakers := collectDistinctSpeakers(allRawSegs)
		if len(knownSpeakers) == 0 {
			knownSpeakers = collectDistinctSpeakers(beforeSegs)
		}
		reservedSpeakers := w.loadConfirmedSpeakerLabels(ctx, sess.ID)
		nextSpeakerNum := max(ComputeNextSpeakerNumber(knownSpeakers), ComputeNextSpeakerNumber(reservedSpeakers))

		hotwords, hwErr := w.loadHotwordTerms(ctx)
		if hwErr != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			w.logger.Warn("load personal hotwords failed; continuing audio rerun without hotwords",
				"job_id", job.ID,
				"session_id", sess.ID,
			)
		}
		var tags []string
		if sess.TagsJSON != "" {
			_ = json.Unmarshal([]byte(sess.TagsJSON), &tags)
		}

		var (
			glossary       []provider.GlossaryEntry
			glossarySeen   = make(map[string]struct{})
			glossaryCounts = make(map[correctionGlossaryPair]int)
			batch          = make([]db.AssetRefinedSegments, 0, len(pendingAssets))
		)

		for _, a := range pendingAssets {
			rawAssetSegs, err := w.store.ListRawAssetTranscriptSegments(ctx, sess.ID, a.ID)
			if err != nil {
				return fmt.Errorf("list raw asset segments for audio rerun (%s/%s): %w", sess.ID, a.ID, err)
			}
			if len(rawAssetSegs) == 0 {
				batch = append(batch, db.AssetRefinedSegments{
					AssetID:  a.ID,
					Segments: nil,
					MarkDone: true,
				})
				continue
			}

			outcome, refErr := w.refineAssetAudioInMemory(
				ctx, rt, job, sess, a, audioPaths[a.ID], rawAssetSegs,
				knownSpeakers, reservedSpeakers, hotwords, tags, &glossary, glossarySeen, glossaryCounts, &nextSpeakerNum, true,
			)
			if refErr != nil {
				// Fail the entire rerun without writing any asset so prior transcript remains intact.
				return refErr
			}
			batch = append(batch, db.AssetRefinedSegments{
				AssetID:            a.ID,
				Segments:           outcome.refinedSegments,
				MarkDone:           true,
				AllocatedNewLabels: outcome.allocatedNewLabels,
			})
		}

		if ctx.Err() != nil {
			return context.Cause(ctx)
		}

		if _, err := w.store.ReplaceSessionAssetsRefinedSegments(ctx, job.ID, job.LeaseToken, sess.ID, batch, w.now()); err != nil {
			return err
		}
		_ = w.store.UpdateSessionProcessingMetadata(ctx, sess.ID, "", "audio_grounded", w.now())
		w.persistCorrectionGlossaryHits(ctx, sess.ID, glossaryCounts)

		afterSegs, err := w.store.ListTranscriptSegmentsWithWords(ctx, sess.ID)
		if err != nil {
			return fmt.Errorf("reload active segments with words after audio rerun %s: %w", sess.ID, err)
		}
		afterStructSig := computeTranscriptStructuralSignature(afterSegs)
		afterVPHash := db.ComputeVoiceprintTranscriptHashFromSegments(afterSegs)
		structuralChanged = beforeStructSig != afterStructSig
		vpHashChanged = beforeVPHash != afterVPHash

		// Clear stale unconfirmed voiceprint bindings and supersede any in-flight
		// voiceprint job BEFORE pre-summarize matching, semantic chunking, and AI
		// summarization so old wrong speaker names never pollute new chunks/summary
		// and a retry after a transient summarize failure never strands stale state.
		if structuralChanged {
			preReset, resetErr := w.store.ResetSessionVoiceprintAfterStructuralChange(ctx, sess.ID, w.now(), db.ResetSessionVoiceprintOptions{
				EnqueueNew: false,
			})
			if resetErr != nil {
				return resetErr
			}
			if len(preReset.CancelledLeases) > 0 {
				w.CancelJobLeases(preReset.CancelledLeases...)
			}
		}
	} else if useAudio && len(pendingAssets) == 0 && strings.TrimSpace(sess.RefinementSummaryJSON) != "" {
		// Recovery retry after ReplaceSessionAssetsRefinedSegments already committed on an earlier attempt
		// and failed later in chunking/embedding/summarizing: still ensure voiceprint re-enqueues cleanly.
		structuralChanged = true
	} else {
		var snap db.SessionTranscriptSnapshot
		for _, a := range pendingAssets {
			snap, err = w.store.LoadSessionTranscriptForRerun(ctx, job.ID, job.LeaseToken, sess.ID, a.ID, w.now())
			if err != nil {
				return err
			}
			var corrDone bool
			snap, corrDone, err = w.correctAssetTranscriptWithMode(ctx, rt, job, a, snap, true)
			if err != nil {
				return err
			}
			if !corrDone {
				return fmt.Errorf("correct rerun for asset %s did not complete cleanly", a.ID)
			}
		}
	}

	segments, err := w.store.ListTranscriptSegments(ctx, sess.ID)
	if err != nil {
		return fmt.Errorf("reload transcript segments after correct rerun %s: %w", sess.ID, err)
	}

	for attempt := range maxFinalizeRetries {
		speakerHash, err := w.store.SessionSpeakerDisplayHash(ctx, sess.ID)
		if err != nil {
			return err
		}
		preMatch := w.runPreSummarizeVoiceprintMatchWithRuntime(ctx, rt, sess, assets, segments)
		knownContacts, _ := w.store.ListSpeakerDirectoryNames(ctx)

		if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "chunking", w.now()); err != nil {
			return err
		}
		chunks := BuildSemanticChunksWithDisplayNames(sess.ID, segments, preMatch.displayNames, DefaultMinChunkRunes, DefaultMaxChunkRunes, db.FormatTimestamp(w.now()))
		sessStats, speakerStats := stats.Aggregate(sess.DurationMs, segments)
		statsBytes, err := json.Marshal(sessStats)
		if err != nil {
			return fmt.Errorf("marshal session stats for correct rerun: %w", err)
		}

		if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "embedding", w.now()); err != nil {
			return err
		}
		if rt.embedding != nil && len(chunks) > 0 {
			texts := make([]string, len(chunks))
			for i, ch := range chunks {
				texts[i] = ch.Text
			}
			embRes, err := w.callEmbed(ctx, rt, texts)
			if err != nil {
				return fmt.Errorf("embed semantic chunks after correct rerun: %w", err)
			}
			dim, err := validateEmbeddingResult(embRes, len(chunks))
			if err != nil {
				return err
			}
			for i := range chunks {
				chunks[i].EmbeddingModel = embRes.Model
				chunks[i].EmbeddingDim = dim
				chunks[i].EmbeddingBlob = EncodeFloat32Blob(embRes.Vectors[i])
			}
		}

		var summaryOut SummaryOutput
		updateSummary := false
		updateKind := false
		replaceDrafts := false
		if rt.llm != nil && len(segments) > 0 {
			if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "summarizing", w.now()); err != nil {
				return err
			}
			sumReq := BuildSummarizeRequestWithContext(sess, segments, speakerStats, preMatch.displayNames, knownContacts)
			sumRes, err := w.callSummarize(ctx, rt, sumReq)
			if err != nil {
				return fmt.Errorf("summarize transcript after correct rerun: %w", err)
			}
			summaryOut, err = BuildSummaryOutputWithContext(sess, speakerStats, sumRes, preMatch.hasSelf, db.FormatTimestamp(w.now()))
			if err != nil {
				return err
			}
			updateSummary = true
			updateKind = db.IsValidSessionKind(summaryOut.Kind)
			replaceDrafts = true
		}

		doneNow := w.now()
		doneNowStr := db.FormatTimestamp(doneNow)
		compRes, err := w.store.CompletePipelineJobWithResult(ctx, db.PipelineCompletion{
			JobID:                       job.ID,
			LeaseToken:                  job.LeaseToken,
			SessionID:                   sess.ID,
			ExpectedSpeakerSnapshotHash: speakerHash,
			Chunks:                      chunks,
			Speakers:                    stats.ToDBSessionSpeakers(sess.ID, speakerStats, doneNowStr),
			Drafts:                      summaryOut.Drafts,
			ReplacePipelineDrafts:       replaceDrafts,
			UpdateSummary:               updateSummary,
			UpdateKind:                  updateKind,
			Kind:                        summaryOut.Kind,
			DurationMs:                  sessStats.TotalAudioDurationMs,
			Summary:                     summaryOut.Summary,
			KeyConclusionsJSON:          summaryOut.KeyConclusionsJSON,
			NewTags:                     summaryOut.NewTags,
			StatsJSON:                   string(statsBytes),
			ResetVoiceprint:             structuralChanged,
			SupersedeStaleVoiceprint:    vpHashChanged,
			EnqueueVoiceprint:           rt.voiceprintEnabled(),
			Now:                         doneNow,
		})
		if errors.Is(err, db.ErrSpeakerSnapshotStale) {
			if attempt+1 == maxFinalizeRetries {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if len(compRes.VoiceprintReset.CancelledLeases) > 0 {
			w.CancelJobLeases(compRes.VoiceprintReset.CancelledLeases...)
		}
		if compRes.VoiceprintReset.Enqueued {
			w.Wake()
		}
		return nil
	}
	return nil
}

func collectDistinctSpeakers(segments []db.TranscriptSegment) []string {
	var speakers []string
	seen := make(map[string]struct{})
	for _, seg := range segments {
		label := strings.TrimSpace(seg.SpeakerLabel)
		if label == "" {
			continue
		}
		if _, ok := seen[label]; !ok {
			seen[label] = struct{}{}
			speakers = append(speakers, label)
		}
	}
	return speakers
}

func classifyCorrectionWindowError(err error, fallbackProvider string) (string, int, string) {
	defaultProv := cmp.Or(strings.TrimSpace(fallbackProvider), "openai_compat_llm")
	if apiErr, ok := errors.AsType[*provider.APIError](err); ok {
		return cmp.Or(apiErr.Provider, defaultProv), apiErr.StatusCode, "api_error"
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		if urlErr.Timeout() {
			return defaultProv, 0, "network_timeout"
		}
		return defaultProv, 0, "network_error"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return defaultProv, 0, "timeout"
	}
	return defaultProv, 0, "invalid_response"
}

func computeAssetOffsetMs(sessionStartedAt, assetStartedAt string) int64 {
	sessStart, err1 := time.Parse(time.RFC3339Nano, strings.TrimSpace(sessionStartedAt))
	assetStart, err2 := time.Parse(time.RFC3339Nano, strings.TrimSpace(assetStartedAt))
	if err1 != nil || err2 != nil {
		return 0
	}
	return max(int64(0), assetStart.Sub(sessStart).Milliseconds())
}

func validateEmbeddingResult(res provider.EmbeddingResult, wantCount int) (int, error) {
	if len(res.Vectors) != wantCount {
		return 0, fmt.Errorf("embedding vector count %d does not match chunk count %d", len(res.Vectors), wantCount)
	}
	if wantCount == 0 {
		return 0, nil
	}
	if res.Dim < 0 {
		return 0, fmt.Errorf("invalid negative embedding dimension %d", res.Dim)
	}
	dim := res.Dim
	if dim == 0 {
		dim = len(res.Vectors[0])
	}
	if dim <= 0 {
		return 0, errors.New("embedding vector dimension must be positive")
	}
	for i, vec := range res.Vectors {
		if len(vec) != dim {
			return 0, fmt.Errorf("embedding vector %d has length %d, want %d", i, len(vec), dim)
		}
		for j, v := range vec {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				return 0, fmt.Errorf("embedding vector %d[%d] contains non-finite value", i, j)
			}
		}
	}
	return dim, nil
}

func (w *Worker) loadHotwordTerms(ctx context.Context) ([]string, error) {
	items, err := w.store.ListHotwords(ctx)
	if err != nil {
		return nil, err
	}
	contacts, contactErr := w.store.ListSpeakerDirectoryNames(ctx)
	if contactErr != nil {
		contacts = nil
	}
	if len(items) == 0 && len(contacts) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(items)+len(contacts))
	terms := make([]string, 0, len(items)+len(contacts))
	for _, hw := range items {
		if _, ok := seen[hw.Term]; !ok {
			seen[hw.Term] = struct{}{}
			terms = append(terms, hw.Term)
		}
	}
	for _, name := range contacts {
		if _, ok := seen[name]; !ok {
			seen[name] = struct{}{}
			terms = append(terms, name)
		}
	}
	return terms, nil
}

func (w *Worker) transcribeWithGate(ctx context.Context, rt *workerRuntime, req provider.ASRRequest, fallbackDurMs int64) ([]provider.ASRSegment, error) {
	if rt.asrSem != nil {
		select {
		case rt.asrSem <- struct{}{}:
			defer func() { <-rt.asrSem }()
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
	return w.callASR(ctx, rt, req, fallbackDurMs)
}

func (w *Worker) planDualTrackWindows(ctx context.Context, trackPath string, trackDurMs int64) ([]SpeechSegment, error) {
	rt := w.runtime.Load()
	return w.planTrackWindows(ctx, rt, trackPath, trackDurMs, rt.dualTrackMaxWindow.Milliseconds())
}

func (w *Worker) planTrackWindows(ctx context.Context, rt *workerRuntime, trackPath string, trackDurMs, maxWinMs int64) ([]SpeechSegment, error) {
	if maxWinMs <= 0 || trackDurMs <= maxWinMs {
		return []SpeechSegment{{StartMs: 0, EndMs: trackDurMs}}, nil
	}

	detector := w.vadDetector
	if detector == nil && rt.vad.Mode != "disabled" {
		if det, err := NewVADDetector(rt.vad, w.ffmpegBin, w.logger); err == nil {
			detector = det
		}
	}
	if detector == nil {
		detector = &FFmpegSilenceVAD{
			FFmpegBin:          w.ffmpegBin,
			NoiseDB:            rt.vad.FFmpegNoiseDB,
			MinSilenceDuration: computeFFmpegSilenceDuration(rt.vad),
		}
	}

	speech, err := detector.DetectSpeech(ctx, trackPath, trackDurMs)
	if err != nil {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		errClass, _ := classifyJobErrorForBackend(err, rt.isBackendOnlineForJob("slice"))
		if errClass == jobErrorComputeUnavailable {
			return nil, err
		}
		w.logger.Warn("track silence windowing VAD failed; falling back to uniform windows",
			"track", filepath.Base(trackPath),
			"duration_ms", trackDurMs,
			"err", err,
		)
		return buildUniformASRWindows(trackDurMs, maxWinMs), nil
	}
	if len(speech) == 0 {
		return nil, nil
	}
	return buildTrackASRWindows(speech, trackDurMs, maxWinMs, rt.vad.Padding.Milliseconds()), nil
}

const minByteBudgetWindowMs int64 = 60_000

func effectiveTrackMaxWindowMs(trackPath string, trackDurMs, maxWinMs, maxBytes int64) int64 {
	effMaxWinMs := maxWinMs
	if maxBytes > 0 && trackDurMs > 0 {
		if info, err := os.Stat(trackPath); err == nil && info.Size() > maxBytes {
			// Scale window duration proportionally to fit within the payload byte budget
			// with a 10% safety margin so buildTrackASRWindows cuts the fewest windows.
			ratio := float64(maxBytes) / float64(info.Size()) * 0.90
			sizeCappedMs := max(minByteBudgetWindowMs, int64(float64(trackDurMs)*ratio))
			if effMaxWinMs <= 0 || sizeCappedMs < effMaxWinMs {
				effMaxWinMs = sizeCappedMs
			}
		}
	}
	return effMaxWinMs
}

func (w *Worker) transcribeSingleTrack(ctx context.Context, rt *workerRuntime, trackPath string, trackDurMs int64, diarize bool, hotwords []string, tmpDir string) ([]provider.ASRSegment, error) {
	return w.transcribeTrackWithWindows(ctx, rt, trackPath, trackDurMs, rt.dualTrackMaxWindow, diarize, false, hotwords, tmpDir)
}

func (w *Worker) transcribeTrackWithWindows(ctx context.Context, rt *workerRuntime, trackPath string, trackDurMs int64, maxWindow time.Duration, diarize, nearfieldFilter bool, hotwords []string, tmpDir string) ([]provider.ASRSegment, error) {
	if trackDurMs <= 0 && (maxWindow > 0 || rt.asrMaxRawBytes > 0) {
		if probe, err := ingest.ProbeAudio(ctx, trackPath); err == nil && probe.DurationMs > 0 {
			trackDurMs = probe.DurationMs
		}
	}
	maxWinMs := effectiveTrackMaxWindowMs(trackPath, trackDurMs, maxWindow.Milliseconds(), rt.asrMaxRawBytes)
	if maxWinMs <= 0 || trackDurMs <= maxWinMs {
		return w.transcribeWithGate(ctx, rt, provider.ASRRequest{
			AudioPath:       trackPath,
			Language:        w.asrLanguage,
			Diarize:         diarize,
			NearfieldFilter: nearfieldFilter,
			Hotwords:        hotwords,
		}, trackDurMs)
	}

	windows, err := w.planTrackWindows(ctx, rt, trackPath, trackDurMs, maxWinMs)
	if err != nil {
		return nil, err
	}
	if len(windows) == 0 {
		return nil, nil
	}
	if len(windows) == 1 && windows[0].StartMs == 0 && windows[0].EndMs >= trackDurMs {
		return w.transcribeWithGate(ctx, rt, provider.ASRRequest{
			AudioPath:       trackPath,
			Language:        w.asrLanguage,
			Diarize:         diarize,
			NearfieldFilter: nearfieldFilter,
			Hotwords:        hotwords,
		}, trackDurMs)
	}

	if tmpDir == "" {
		var err error
		tmpDir, err = os.MkdirTemp("", "heard-asr-win-*")
		if err != nil {
			return nil, fmt.Errorf("create track window temp dir: %w", err)
		}
		defer os.RemoveAll(tmpDir)
	}

	var combined []provider.ASRSegment
	baseName := strings.TrimSuffix(filepath.Base(trackPath), filepath.Ext(trackPath))
	for i, win := range windows {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		winPath := filepath.Join(tmpDir, fmt.Sprintf("%s-win-%03d.ogg", baseName, i))
		if err := ExtractSpeechClipOpus(ctx, w.ffmpegBin, trackPath, winPath, win.StartMs, win.EndMs); err != nil {
			return nil, fmt.Errorf("extract track window %d [%d..%d]: %w", i, win.StartMs, win.EndMs, err)
		}
		segs, asrErr := w.transcribeWithGate(ctx, rt, provider.ASRRequest{
			AudioPath:       winPath,
			Language:        w.asrLanguage,
			Diarize:         diarize,
			NearfieldFilter: nearfieldFilter,
			Hotwords:        hotwords,
		}, win.EndMs-win.StartMs)
		_ = os.Remove(winPath)
		if asrErr != nil {
			return nil, fmt.Errorf("window %d [%d..%d]: %w", i, win.StartMs, win.EndMs, asrErr)
		}
		winDurMs := win.EndMs - win.StartMs
		for _, seg := range segs {
			s := min(max(int64(0), seg.StartMs), winDurMs)
			e := min(max(s, seg.EndMs), winDurMs)
			seg.StartMs = win.StartMs + s
			seg.EndMs = win.StartMs + e
			if len(seg.Words) > 0 {
				shifted := make([]provider.ASRWord, len(seg.Words))
				for wi, w := range seg.Words {
					ws := min(max(int64(0), w.StartMs), winDurMs)
					we := min(max(ws, w.EndMs), winDurMs)
					w.StartMs = win.StartMs + ws
					w.EndMs = win.StartMs + we
					if diarize && len(windows) > 1 {
						if spk := strings.TrimSpace(w.Speaker); spk != "" {
							w.Speaker = fmt.Sprintf("w%d_%s", i, spk)
						}
					}
					shifted[wi] = w
				}
				seg.Words = shifted
			}
			if diarize && len(windows) > 1 {
				if spk := strings.TrimSpace(seg.Speaker); spk != "" {
					seg.Speaker = fmt.Sprintf("w%d_%s", i, spk)
				}
			}
			combined = append(combined, seg)
		}
	}
	return combined, nil
}

func formatTrackDBSegments(sessionID, assetID string, chunkIndex int, left, right []provider.ASRSegment, offsetMs int64, nowStr string) []db.TranscriptSegment {
	segs, _ := formatTrackDBSegmentsWithEchoDedup(sessionID, assetID, chunkIndex, left, right, offsetMs, nowStr)
	return segs
}

func formatTrackDBSegmentsWithEchoDedup(sessionID, assetID string, chunkIndex int, left, right []provider.ASRSegment, offsetMs int64, nowStr string) ([]db.TranscriptSegment, dedup.EchoAnalysis) {
	segs, echoRes := MergeDualTrackSegmentsWithEchoDedup(sessionID, left, right, nowStr)
	for i := range segs {
		segs[i].AssetID = assetID
		segs[i].StartMs += offsetMs
		segs[i].EndMs += offsetMs
		if offsetMs != 0 && segs[i].WordsJSON != "" {
			segs[i].WordsJSON = shiftWordsJSON(segs[i].WordsJSON, offsetMs)
		}
		segs[i].SpeakerLabel = namespaceChunkSpeakerLabel(chunkIndex, segs[i].SpeakerLabel)
	}
	return segs, echoRes
}

func (w *Worker) commitDualTrackTranscriptWithEcho(
	ctx context.Context,
	job db.Job,
	asset db.AudioAsset,
	segments []db.TranscriptSegment,
	echoAnalysis dedup.EchoAnalysis,
) (db.SessionTranscriptSnapshot, error) {
	if echoAnalysis.EchoSegmentsRemoved > 0 {
		w.logger.Info("removed dual-track speakerphone echo segments",
			"job_id", job.ID,
			"session_id", job.SessionID,
			"asset_id", asset.ID,
			"echo_segments_removed", echoAnalysis.EchoSegmentsRemoved,
			"echo_bleed_ratio", echoAnalysis.EchoBleedRatio,
			"echo_detected", echoAnalysis.EchoDetected,
		)
	}
	metrics := &db.AssetEchoMetrics{
		EchoDetected:        echoAnalysis.EchoDetected,
		EchoSegmentsRemoved: echoAnalysis.EchoSegmentsRemoved,
		EchoBleedRatio:      echoAnalysis.EchoBleedRatio,
	}
	return w.store.SaveAssetTranscriptWithEcho(ctx, job.ID, job.LeaseToken, job.SessionID, asset.ID, segments, metrics, w.now())
}

func filterCheckpointedDualTrackSegments(assetSegs []db.TranscriptSegment) ([]db.TranscriptSegment, dedup.EchoAnalysis) {
	var (
		leftDedup  []dedup.Segment
		rightDedup []dedup.Segment
		leftOrig   []int
	)
	for i, seg := range assetSegs {
		text := strings.TrimSpace(seg.Text)
		if text == "" {
			continue
		}
		dSeg := dedup.Segment{
			ID:           int64(i + 1),
			SpeakerLabel: seg.SpeakerLabel,
			Channel:      seg.Channel,
			StartMs:      seg.StartMs,
			EndMs:        seg.EndMs,
			Text:         text,
		}
		switch seg.Channel {
		case ChannelLeft:
			leftDedup = append(leftDedup, dSeg)
			leftOrig = append(leftOrig, i)
		case ChannelRight:
			rightDedup = append(rightDedup, dSeg)
		}
	}

	echoRes := dedup.AnalyzeDualTrackEcho(leftDedup, rightDedup, dedup.DefaultEchoOptions())
	if len(echoRes.RemovedLeftIndices) == 0 {
		return assetSegs, echoRes
	}
	removed := make(map[int]bool, len(echoRes.RemovedLeftIndices))
	for _, li := range echoRes.RemovedLeftIndices {
		if li >= 0 && li < len(leftOrig) {
			removed[leftOrig[li]] = true
		}
	}
	filtered := make([]db.TranscriptSegment, 0, len(assetSegs)-len(removed))
	for i, seg := range assetSegs {
		if removed[i] {
			continue
		}
		filtered = append(filtered, seg)
	}
	return filtered, echoRes
}

func (w *Worker) finalizeCheckpointedDualTrack(ctx context.Context, job db.Job, asset db.AudioAsset) (db.SessionTranscriptSnapshot, error) {
	assetSegs, err := w.store.ListAssetTranscriptSegments(ctx, job.SessionID, asset.ID)
	if err != nil {
		return db.SessionTranscriptSnapshot{}, err
	}
	filtered, echoRes := filterCheckpointedDualTrackSegments(assetSegs)
	return w.commitDualTrackTranscriptWithEcho(ctx, job, asset, filtered, echoRes)
}

func (w *Worker) runDualTrackASR(
	ctx context.Context,
	rt *workerRuntime,
	sess db.Session,
	job db.Job,
	asset db.AudioAsset,
	leftPath, rightPath string,
	leftSilent, leftDone, rightDone bool,
	trackDurMs, offsetMs int64,
	hotwords []string,
	nowStr, tmpDir string,
) (db.SessionTranscriptSnapshot, error) {
	transcribeRight := func(callCtx context.Context) ([]provider.ASRSegment, error) {
		rightSegs, err := w.transcribeSingleTrack(callCtx, rt, rightPath, trackDurMs, true, hotwords, tmpDir)
		if err != nil {
			return nil, err
		}
		return w.stitchMultiWindowSpeakers(callCtx, rt, sess, asset, ChannelRight, offsetMs, rightSegs), nil
	}

	if leftSilent {
		w.logger.Info("skipping ASR for silent left track",
			"job_id", job.ID,
			"session_id", job.SessionID,
			"asset_id", asset.ID,
		)
		var assetSegments []db.TranscriptSegment
		if rightDone {
			segs, err := w.store.ListAssetTranscriptSegments(ctx, job.SessionID, asset.ID)
			if err != nil {
				return db.SessionTranscriptSnapshot{}, err
			}
			assetSegments = segs
		} else {
			rightSegs, trErr := transcribeRight(ctx)
			if trErr != nil {
				return db.SessionTranscriptSnapshot{}, fmt.Errorf("transcribe right track: %w", trErr)
			}
			assetSegments = formatTrackDBSegments(job.SessionID, asset.ID, asset.ChunkIndex, nil, rightSegs, offsetMs, nowStr)
		}
		return w.commitDualTrackTranscriptWithEcho(ctx, job, asset, assetSegments, dedup.EchoAnalysis{})
	}

	if leftDone && !rightDone {
		w.logger.Info("resuming dual-track ASR from checkpointed left track",
			"job_id", job.ID,
			"session_id", job.SessionID,
			"asset_id", asset.ID,
		)
		rightSegs, err := transcribeRight(ctx)
		if err != nil {
			return db.SessionTranscriptSnapshot{}, fmt.Errorf("transcribe right track: %w", err)
		}
		rightDBSegs := formatTrackDBSegments(job.SessionID, asset.ID, asset.ChunkIndex, nil, rightSegs, offsetMs, nowStr)
		if _, err := w.store.SaveAssetTrackTranscript(ctx, job.ID, job.LeaseToken, job.SessionID, asset.ID, ChannelRight, rightDBSegs, false, w.now()); err != nil {
			return db.SessionTranscriptSnapshot{}, err
		}
		return w.finalizeCheckpointedDualTrack(ctx, job, asset)
	}

	if !leftDone && rightDone {
		w.logger.Info("resuming dual-track ASR from checkpointed right track",
			"job_id", job.ID,
			"session_id", job.SessionID,
			"asset_id", asset.ID,
		)
		leftSegs, err := w.transcribeSingleTrack(ctx, rt, leftPath, trackDurMs, false, hotwords, tmpDir)
		if err != nil {
			return db.SessionTranscriptSnapshot{}, fmt.Errorf("transcribe left track: %w", err)
		}
		leftDBSegs := formatTrackDBSegments(job.SessionID, asset.ID, asset.ChunkIndex, leftSegs, nil, offsetMs, nowStr)
		if _, err := w.store.SaveAssetTrackTranscript(ctx, job.ID, job.LeaseToken, job.SessionID, asset.ID, ChannelLeft, leftDBSegs, false, w.now()); err != nil {
			return db.SessionTranscriptSnapshot{}, err
		}
		return w.finalizeCheckpointedDualTrack(ctx, job, asset)
	}

	if rt.serializeDualTrack {
		leftSegs, err := w.transcribeSingleTrack(ctx, rt, leftPath, trackDurMs, false, hotwords, tmpDir)
		if err != nil {
			return db.SessionTranscriptSnapshot{}, fmt.Errorf("transcribe left track: %w", err)
		}
		leftDBSegs := formatTrackDBSegments(job.SessionID, asset.ID, asset.ChunkIndex, leftSegs, nil, offsetMs, nowStr)
		if _, err := w.store.SaveAssetTrackTranscript(ctx, job.ID, job.LeaseToken, job.SessionID, asset.ID, ChannelLeft, leftDBSegs, false, w.now()); err != nil {
			return db.SessionTranscriptSnapshot{}, err
		}

		rightSegs, err := transcribeRight(ctx)
		if err != nil {
			return db.SessionTranscriptSnapshot{}, fmt.Errorf("transcribe right track: %w", err)
		}
		rightDBSegs := formatTrackDBSegments(job.SessionID, asset.ID, asset.ChunkIndex, nil, rightSegs, offsetMs, nowStr)
		if _, err := w.store.SaveAssetTrackTranscript(ctx, job.ID, job.LeaseToken, job.SessionID, asset.ID, ChannelRight, rightDBSegs, false, w.now()); err != nil {
			return db.SessionTranscriptSnapshot{}, err
		}
		assetSegments, echoAnalysis := formatTrackDBSegmentsWithEchoDedup(job.SessionID, asset.ID, asset.ChunkIndex, leftSegs, rightSegs, offsetMs, nowStr)
		return w.commitDualTrackTranscriptWithEcho(ctx, job, asset, assetSegments, echoAnalysis)
	}

	subCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var (
		leftSegs  []provider.ASRSegment
		rightSegs []provider.ASRSegment
		leftErr   error
		rightErr  error
		firstErr  error
		errOnce   sync.Once
		wg        sync.WaitGroup
	)
	recordErr := func(track string, err error) {
		wrapped := fmt.Errorf("transcribe %s track: %w", track, err)
		errOnce.Do(func() {
			firstErr = wrapped
			cancel(wrapped)
		})
	}
	wg.Go(func() {
		leftSegs, leftErr = w.transcribeSingleTrack(subCtx, rt, leftPath, trackDurMs, false, hotwords, tmpDir)
		if leftErr != nil {
			recordErr("left", leftErr)
		}
	})
	wg.Go(func() {
		rightSegs, rightErr = transcribeRight(subCtx)
		if rightErr != nil {
			recordErr("right", rightErr)
		}
	})
	wg.Wait()

	if leftErr == nil && rightErr == nil {
		assetSegments, echoAnalysis := formatTrackDBSegmentsWithEchoDedup(job.SessionID, asset.ID, asset.ChunkIndex, leftSegs, rightSegs, offsetMs, nowStr)
		return w.commitDualTrackTranscriptWithEcho(ctx, job, asset, assetSegments, echoAnalysis)
	}
	if leftErr == nil && rightErr != nil && ctx.Err() == nil {
		leftDBSegs := formatTrackDBSegments(job.SessionID, asset.ID, asset.ChunkIndex, leftSegs, nil, offsetMs, nowStr)
		if _, saveErr := w.store.SaveAssetTrackTranscript(ctx, job.ID, job.LeaseToken, job.SessionID, asset.ID, ChannelLeft, leftDBSegs, false, w.now()); saveErr != nil {
			w.logger.Warn("checkpoint left track after right track error failed", "job_id", job.ID, "err", saveErr)
		}
		return db.SessionTranscriptSnapshot{}, fmt.Errorf("transcribe right track: %w", rightErr)
	}
	if rightErr == nil && leftErr != nil && ctx.Err() == nil {
		rightDBSegs := formatTrackDBSegments(job.SessionID, asset.ID, asset.ChunkIndex, nil, rightSegs, offsetMs, nowStr)
		if _, saveErr := w.store.SaveAssetTrackTranscript(ctx, job.ID, job.LeaseToken, job.SessionID, asset.ID, ChannelRight, rightDBSegs, false, w.now()); saveErr != nil {
			w.logger.Warn("checkpoint right track after left track error failed", "job_id", job.ID, "err", saveErr)
		}
		return db.SessionTranscriptSnapshot{}, fmt.Errorf("transcribe left track: %w", leftErr)
	}
	if ctx.Err() == nil && errors.Is(firstErr, context.Canceled) {
		if leftErr != nil && !errors.Is(leftErr, context.Canceled) {
			return db.SessionTranscriptSnapshot{}, fmt.Errorf("transcribe left track: %w", leftErr)
		}
		if rightErr != nil && !errors.Is(rightErr, context.Canceled) {
			return db.SessionTranscriptSnapshot{}, fmt.Errorf("transcribe right track: %w", rightErr)
		}
	}
	return db.SessionTranscriptSnapshot{}, firstErr
}

func (w *Worker) computeBackoff(attempt int) time.Duration {
	shift := max(0, attempt-1)
	if shift > 10 {
		shift = 10
	}
	d := w.baseBackoff << shift
	return min(d, w.maxBackoff)
}

func (w *Worker) computeDeferBackoff(deferCount int, retryAfter time.Duration) time.Duration {
	floor := min(time.Second, w.computeMaxBackoff)
	if retryAfter > 0 {
		return min(max(floor, retryAfter), w.computeMaxBackoff)
	}
	shift := max(0, deferCount-1)
	if shift > 10 {
		shift = 10
	}
	d := w.computeBaseBackoff << shift
	if d <= 0 || d > w.computeMaxBackoff {
		return w.computeMaxBackoff
	}
	return max(floor, d)
}

type jobErrorClass int

const (
	jobErrorRetryable jobErrorClass = iota
	jobErrorComputeUnavailable
	jobErrorPermanent
)

func (rt *workerRuntime) isBackendOnlineForJob(jobType string) bool {
	if rt == nil {
		return true
	}
	switch jobType {
	case "slice":
		return rt.sliceReady == nil || rt.sliceReady()
	case "voiceprint":
		return rt.voiceprint.Ready == nil || rt.voiceprint.Ready()
	case "rerun_summarize", "rerun_embed", "rerun_correct":
		return true
	default:
		return rt.asrReady == nil || rt.asrReady()
	}
}

func isDialOrDNSError(err error) bool {
	for cur := err; cur != nil; {
		if opErr, ok := cur.(*net.OpError); ok {
			if opErr.Op == "dial" || opErr.Op == "proxyconnect" {
				return true
			}
		}
		if _, ok := cur.(*net.DNSError); ok {
			return true
		}
		if multi, ok := cur.(interface{ Unwrap() []error }); ok {
			for _, sub := range multi.Unwrap() {
				if isDialOrDNSError(sub) {
					return true
				}
			}
			return false
		}
		cur = errors.Unwrap(cur)
	}
	return false
}

func classifyJobError(err error) (jobErrorClass, time.Duration) {
	return classifyJobErrorForBackend(err, true)
}

func classifyJobErrorForBackend(err error, backendOnline bool) (jobErrorClass, time.Duration) {
	if err == nil {
		return jobErrorRetryable, 0
	}
	if _, perm := errors.AsType[*PermanentError](err); perm {
		return jobErrorPermanent, 0
	}
	if _, vpPerm := errors.AsType[*voiceprint.PermanentError](err); vpPerm {
		return jobErrorPermanent, 0
	}
	if vpRetry, ok := errors.AsType[*voiceprint.RetryableHTTPError](err); ok {
		switch vpRetry.StatusCode {
		case http.StatusRequestTimeout,
			http.StatusTooManyRequests,
			http.StatusBadGateway,
			http.StatusServiceUnavailable,
			http.StatusGatewayTimeout:
			return jobErrorComputeUnavailable, vpRetry.RetryAfter
		default:
			return jobErrorRetryable, vpRetry.RetryAfter
		}
	}
	if apiErr, ok := errors.AsType[*provider.APIError](err); ok {
		if !apiErr.IsRetryable() {
			return jobErrorPermanent, 0
		}
		if apiErr.IsBackendUnavailable() {
			return jobErrorComputeUnavailable, apiErr.RetryAfter
		}
		return jobErrorRetryable, apiErr.RetryAfter
	}
	// When the compute backend is online and the error is not a dial/DNS failure,
	// treat context.DeadlineExceeded as a retryable per-job timeout that burns
	// attempts up to max_attempts instead of looping forever via DeferJob.
	// Deliberate assumption: relies on the readiness probe (e.g. LocalInferMonitor
	// /healthz) reflecting node availability; if the node goes offline in the brief
	// window before the next probe while a job also hits its client timeout, at most
	// one attempt is consumed before readiness flips offline.
	if errors.Is(err, context.DeadlineExceeded) {
		if backendOnline && !isDialOrDNSError(err) {
			return jobErrorRetryable, 0
		}
		return jobErrorComputeUnavailable, 0
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return jobErrorComputeUnavailable, 0
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return jobErrorComputeUnavailable, 0
	}
	if _, ok := errors.AsType[*url.Error](err); ok {
		return jobErrorComputeUnavailable, 0
	}
	return jobErrorRetryable, 0
}

func isRetryableError(err error) bool {
	cls, _ := classifyJobError(err)
	return cls != jobErrorPermanent
}

func isOggOpusAsset(asset db.AudioAsset, audioPath string) bool {
	switch strings.ToLower(strings.TrimSpace(asset.Codec)) {
	case "ogg_opus", "opus":
		return true
	}
	switch strings.ToLower(filepath.Ext(audioPath)) {
	case ".ogg", ".opus":
		return true
	}
	return false
}

func canPassthroughMonoOpus(ctx context.Context, asset db.AudioAsset, audioPath string, useDualSplit bool, probedChannels int) bool {
	if useDualSplit {
		return false
	}
	if asset.SourceOffsetMs != 0 || asset.SourceEndMs != 0 {
		return false
	}
	if !isOggOpusAsset(asset, audioPath) {
		return false
	}
	if asset.DurationMs <= 0 || asset.DurationMs >= monoOpusPassthroughMaxMs {
		return false
	}

	layout := strings.ToLower(strings.TrimSpace(asset.ChannelLayout))
	switch layout {
	case "mono_mixed", "mono":
	case "stereo_mixed":
		return false
	default:
		if probedChannels != 1 {
			return false
		}
	}

	if probedChannels == 0 {
		if probe, err := ingest.ProbeAudio(ctx, audioPath); err == nil && probe.Channels > 0 {
			probedChannels = probe.Channels
		}
	}
	if probedChannels > 1 {
		return false
	}
	return true
}

func isShortEpisode(maxDur time.Duration, audioDurMs, spokenMs int64, segments []db.TranscriptSegment) bool {
	if maxDur <= 0 || len(segments) == 0 {
		return false
	}
	maxMs := maxDur.Milliseconds()
	return audioDurMs <= maxMs && spokenMs <= maxMs
}

func truncateError(msg string) string {
	valid := strings.ToValidUTF8(msg, "\uFFFD")
	if len(valid) <= maxLastErrorLen {
		return valid
	}
	cut := maxLastErrorLen
	for cut > 0 && !utf8.RuneStart(valid[cut]) {
		cut--
	}
	return valid[:cut]
}
