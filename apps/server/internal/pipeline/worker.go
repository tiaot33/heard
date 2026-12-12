package pipeline

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/stats"
)

const (
	defaultLeaseTTL     = 5 * time.Minute
	defaultPollInterval = 2 * time.Second
	defaultBaseBackoff  = 5 * time.Second
	defaultMaxBackoff   = 5 * time.Minute
	maxLastErrorLen     = 1024
)

type WorkerConfig struct {
	Store        *db.Store
	DataDir      string
	ASR          provider.ASRProvider
	Embedding    provider.EmbeddingProvider
	LLM          provider.LLMProvider
	ASRLanguage  string
	FFmpegBin    string
	Workers      int
	LeaseTTL     time.Duration
	PollInterval time.Duration
	BaseBackoff  time.Duration
	MaxBackoff   time.Duration
	Logger       *slog.Logger
	Now          func() time.Time
}

type Worker struct {
	store        *db.Store
	dataDir      string
	asr          provider.ASRProvider
	embedding    provider.EmbeddingProvider
	llm          provider.LLMProvider
	asrLanguage  string
	ffmpegBin    string
	workers      int
	leaseTTL     time.Duration
	pollInterval time.Duration
	baseBackoff  time.Duration
	maxBackoff   time.Duration
	logger       *slog.Logger
	now          func() time.Time
}

func NewWorker(cfg WorkerConfig) (*Worker, error) {
	if cfg.Store == nil {
		return nil, errors.New("pipeline store is required")
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return nil, errors.New("pipeline data directory is required")
	}
	if cfg.ASR == nil {
		return nil, errors.New("pipeline ASR provider is required")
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
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Worker{
		store:        cfg.Store,
		dataDir:      cfg.DataDir,
		asr:          cfg.ASR,
		embedding:    cfg.Embedding,
		llm:          cfg.LLM,
		asrLanguage:  cmp.Or(strings.TrimSpace(cfg.ASRLanguage), "zh"),
		ffmpegBin:    cmp.Or(strings.TrimSpace(cfg.FFmpegBin), "ffmpeg"),
		workers:      workers,
		leaseTTL:     leaseTTL,
		pollInterval: pollInterval,
		baseBackoff:  baseBackoff,
		maxBackoff:   maxBackoff,
		logger:       logger,
		now:          nowFn,
	}, nil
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
				w.logger.Error("pipeline job processing error", "err", err)
			}
			if !processed {
				break
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *Worker) ProcessNext(ctx context.Context) (bool, error) {
	job, ok, err := w.store.ClaimNextJob(ctx, w.now(), w.leaseTTL)
	if err != nil {
		return false, fmt.Errorf("claim next job: %w", err)
	}
	if !ok {
		return false, nil
	}

	if err := w.executeJob(ctx, job); err != nil {
		return true, err
	}
	return true, nil
}

func (w *Worker) executeJob(ctx context.Context, job db.Job) error {
	jobCtx, cancelJob := context.WithCancelCause(ctx)
	defer cancelJob(nil)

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
				if err := w.store.RenewJobLease(hbCtx, job.ID, job.Attempts, w.now(), w.leaseTTL); err != nil {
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

	err := w.runPipeline(jobCtx, job)
	if err == nil {
		return nil
	}

	if errors.Is(err, db.ErrLeaseLost) || errors.Is(context.Cause(jobCtx), db.ErrLeaseLost) {
		w.logger.Warn("pipeline job lease lost; aborting commit", "job_id", job.ID, "attempts", job.Attempts)
		return db.ErrLeaseLost
	}

	if ctx.Err() != nil {
		relCtx, relCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer relCancel()
		if relErr := w.store.ReleaseJobOnShutdown(relCtx, job.ID, job.Attempts, w.now()); relErr != nil && !errors.Is(relErr, db.ErrLeaseLost) {
			w.logger.Warn("release job on shutdown failed", "job_id", job.ID, "err", relErr)
		}
		return ctx.Err()
	}

	errMsg := truncateError(err.Error())
	retryable := isRetryableError(err)
	if retryable && job.Attempts < job.MaxAttempts {
		backoff := w.computeBackoff(job.Attempts)
		now := w.now()
		if rqErr := w.store.RequeueJob(ctx, job.ID, job.Attempts, now.Add(backoff), errMsg, now); rqErr != nil && !errors.Is(rqErr, db.ErrLeaseLost) {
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

	if failErr := w.store.FailJob(ctx, job.ID, job.Attempts, errMsg, w.now()); failErr != nil && !errors.Is(failErr, db.ErrLeaseLost) {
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

func (w *Worker) runPipeline(ctx context.Context, job db.Job) error {
	asset, err := w.store.GetAudioAsset(ctx, job.AssetID)
	if err != nil {
		return permanentErrorf("load audio asset %s: %w", job.AssetID, err)
	}
	sess, err := w.store.GetSession(ctx, job.SessionID)
	if err != nil {
		return permanentErrorf("load session %s: %w", job.SessionID, err)
	}

	audioPath, err := ResolveArchivedAudioPath(w.dataDir, asset.StoragePath)
	if err != nil {
		return err
	}

	if err := w.store.UpdateJobStage(ctx, job.ID, job.Attempts, "splitting", w.now()); err != nil {
		return err
	}

	var (
		leftPath  string
		rightPath string
		tmpDir    string
	)
	if asset.ChannelLayout == "dual_me_remote" {
		tmpDir, err = os.MkdirTemp("", "heard-split-*")
		if err != nil {
			return fmt.Errorf("create split temp dir: %w", err)
		}
		defer os.RemoveAll(tmpDir)

		leftPath, rightPath, err = SplitDualTrackWAV(ctx, w.ffmpegBin, audioPath, tmpDir)
		if err != nil {
			return err
		}
	}

	if err := w.store.UpdateJobStage(ctx, job.ID, job.Attempts, "transcribing", w.now()); err != nil {
		return err
	}

	nowStr := db.FormatTimestamp(w.now())
	var segments []db.TranscriptSegment
	if asset.ChannelLayout == "dual_me_remote" {
		leftSegs, rightSegs, err := w.transcribeDualTracks(ctx, leftPath, rightPath)
		if err != nil {
			return err
		}
		segments = MergeDualTrackSegments(job.SessionID, leftSegs, rightSegs, nowStr)
	} else {
		rawSegs, err := w.asr.Transcribe(ctx, provider.ASRRequest{
			AudioPath: audioPath,
			Language:  w.asrLanguage,
			Diarize:   true,
		})
		if err != nil {
			return fmt.Errorf("transcribe mixed audio: %w", err)
		}
		segments = NormalizeMixedSegments(job.SessionID, rawSegs, nowStr)
	}

	// Phase 1: commit immutable ASR transcript_segments before chunking, embedding, and LLM summarization.
	if err := w.store.ReplaceTranscriptSegments(ctx, job.ID, job.Attempts, job.SessionID, segments); err != nil {
		return err
	}

	if err := w.store.UpdateJobStage(ctx, job.ID, job.Attempts, "chunking", w.now()); err != nil {
		return err
	}

	chunkNow := db.FormatTimestamp(w.now())
	chunks := BuildSemanticChunks(job.SessionID, segments, DefaultMinChunkRunes, DefaultMaxChunkRunes, chunkNow)
	audioDurMs := max(sess.DurationMs, asset.DurationMs)
	sessStats, speakerStats := stats.Aggregate(audioDurMs, segments)
	statsBytes, err := json.Marshal(sessStats)
	if err != nil {
		return fmt.Errorf("marshal session stats: %w", err)
	}

	if err := w.store.UpdateJobStage(ctx, job.ID, job.Attempts, "embedding", w.now()); err != nil {
		return err
	}

	if w.embedding != nil && len(chunks) > 0 {
		texts := make([]string, len(chunks))
		for i, ch := range chunks {
			texts[i] = ch.Text
		}
		embRes, err := w.embedding.Embed(ctx, texts)
		if err != nil {
			return fmt.Errorf("embed semantic chunks: %w", err)
		}
		if len(embRes.Vectors) != len(chunks) {
			return fmt.Errorf("embedding vector count %d does not match chunk count %d", len(embRes.Vectors), len(chunks))
		}
		for i := range chunks {
			chunks[i].EmbeddingModel = embRes.Model
			chunks[i].EmbeddingDim = embRes.Dim
			chunks[i].EmbeddingBlob = EncodeFloat32Blob(embRes.Vectors[i])
		}
	}

	if err := w.store.UpdateJobStage(ctx, job.ID, job.Attempts, "summarizing", w.now()); err != nil {
		return err
	}

	summaryOut := SummaryOutput{
		Summary:            sess.Summary,
		KeyConclusionsJSON: cmp.Or(sess.KeyConclusionsJSON, "[]"),
		ActionItemsJSON:    cmp.Or(sess.ActionItemsJSON, "[]"),
		TagsJSON:           cmp.Or(sess.TagsJSON, "[]"),
	}
	if w.llm != nil && len(segments) > 0 {
		sumReq := BuildSummarizeRequest(sess, segments, speakerStats)
		sumRes, err := w.llm.Summarize(ctx, sumReq)
		if err != nil {
			return fmt.Errorf("summarize transcript: %w", err)
		}
		summaryOut, err = BuildSummaryOutput(sess, speakerStats, sumRes, db.FormatTimestamp(w.now()))
		if err != nil {
			return err
		}
	}

	doneNow := w.now()
	doneNowStr := db.FormatTimestamp(doneNow)
	return w.store.CompletePipelineJob(ctx, db.PipelineCompletion{
		JobID:              job.ID,
		Attempts:           job.Attempts,
		SessionID:          job.SessionID,
		Chunks:             chunks,
		Speakers:           stats.ToDBSessionSpeakers(job.SessionID, speakerStats, doneNowStr),
		Drafts:             summaryOut.Drafts,
		Summary:            summaryOut.Summary,
		KeyConclusionsJSON: summaryOut.KeyConclusionsJSON,
		ActionItemsJSON:    summaryOut.ActionItemsJSON,
		TagsJSON:           summaryOut.TagsJSON,
		StatsJSON:          string(statsBytes),
		Now:                doneNow,
	})
}

func (w *Worker) transcribeDualTracks(ctx context.Context, leftPath, rightPath string) ([]provider.ASRSegment, []provider.ASRSegment, error) {
	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		leftSegs  []provider.ASRSegment
		rightSegs []provider.ASRSegment
		leftErr   error
		rightErr  error
		wg        sync.WaitGroup
	)

	wg.Go(func() {
		leftSegs, leftErr = w.asr.Transcribe(subCtx, provider.ASRRequest{
			AudioPath: leftPath,
			Language:  w.asrLanguage,
			Diarize:   false,
		})
		if leftErr != nil {
			cancel()
		}
	})

	wg.Go(func() {
		rightSegs, rightErr = w.asr.Transcribe(subCtx, provider.ASRRequest{
			AudioPath: rightPath,
			Language:  w.asrLanguage,
			Diarize:   true,
		})
		if rightErr != nil {
			cancel()
		}
	})

	wg.Wait()
	if leftErr != nil {
		return nil, nil, fmt.Errorf("transcribe left track: %w", leftErr)
	}
	if rightErr != nil {
		return nil, nil, fmt.Errorf("transcribe right track: %w", rightErr)
	}
	return leftSegs, rightSegs, nil
}

func (w *Worker) computeBackoff(attempt int) time.Duration {
	shift := max(0, attempt-1)
	if shift > 10 {
		shift = 10
	}
	d := w.baseBackoff << shift
	return min(d, w.maxBackoff)
}

func isRetryableError(err error) bool {
	if _, perm := errors.AsType[*PermanentError](err); perm {
		return false
	}
	if apiErr, ok := errors.AsType[*provider.APIError](err); ok {
		return apiErr.IsRetryable()
	}
	return true
}

func truncateError(msg string) string {
	if len(msg) <= maxLastErrorLen {
		return msg
	}
	return msg[:maxLastErrorLen]
}
