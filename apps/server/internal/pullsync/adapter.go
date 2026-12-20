package pullsync

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
)

const (
	defaultMaxPages       = 20
	defaultPollInterval   = time.Minute
	defaultInitialBackoff = 5 * time.Second
	defaultMaxBackoff     = 15 * time.Minute
	maxSanitizedErrorLen  = 512
)

type PulledRecording struct {
	ExternalID       string
	DeviceName       string
	SourceApp        string
	ChannelLayout    string
	Codec            string
	OriginalFilename string
	StartedAt        time.Time
	EndedAt          *time.Time
	DurationMs       *int64
	ExpectedBytes    *int64
	ExpectedSHA256   string
	TitleHint        string
	Tags             []string
	OpenAudio        func(ctx context.Context) (io.ReadCloser, error)
}

type PollResult struct {
	Items      []PulledRecording
	NextCursor string
	HasMore    bool
}

type SourceAdapter interface {
	Name() string
	Poll(ctx context.Context, cursor string) (PollResult, error)
}

type SyncStats struct {
	SourceName string `json:"source_name"`
	Pages      int    `json:"pages"`
	Ingested   int    `json:"ingested"`
	Skipped    int    `json:"skipped"`
	Failed     int    `json:"failed,omitzero"`
	Cursor     string `json:"cursor"`
}

type permanentItemError struct {
	err    error
	sha256 string
}

func (e *permanentItemError) Error() string { return e.err.Error() }
func (e *permanentItemError) Unwrap() error { return e.err }

type RunnerConfig struct {
	Store          *db.Store
	Ingest         *ingest.Service
	Logger         *slog.Logger
	MaxPages       int
	Location       *time.Location
	ItemTimeout    time.Duration
	Now            func() time.Time
	SecretProvider func() []string
}

type Runner struct {
	store          *db.Store
	ingest         *ingest.Service
	logger         *slog.Logger
	maxPages       int
	location       *time.Location
	itemTimeout    time.Duration
	now            func() time.Time
	secretProvider func() []string

	locksMu     sync.Mutex
	sourceLocks map[string]chan struct{}
	running     map[string]bool
}

func NewRunner(cfg RunnerConfig) (*Runner, error) {
	if cfg.Ingest == nil {
		return nil, errors.New("pullsync ingest service is required")
	}
	store := cfg.Store
	if store == nil {
		store = cfg.Ingest.Store()
	}
	if store == nil {
		return nil, errors.New("pullsync store is required")
	}
	if cfg.Ingest.Store() != nil && store != cfg.Ingest.Store() {
		return nil, errors.New("pullsync store must match ingest service store")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	maxPages := cfg.MaxPages
	if maxPages <= 0 {
		maxPages = defaultMaxPages
	}
	loc := cfg.Location
	if loc == nil {
		loc = time.Local
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Runner{
		store:          store,
		ingest:         cfg.Ingest,
		logger:         logger,
		maxPages:       maxPages,
		location:       loc,
		itemTimeout:    cfg.ItemTimeout,
		now:            nowFn,
		secretProvider: cfg.SecretProvider,
		sourceLocks:    make(map[string]chan struct{}),
		running:        make(map[string]bool),
	}, nil
}

func (r *Runner) LockSource(ctx context.Context, sourceName string) (func(), error) {
	name := strings.TrimSpace(sourceName)
	if name == "" {
		return nil, errors.New("pullsync source name must not be empty")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.locksMu.Lock()
	sem, ok := r.sourceLocks[name]
	if !ok {
		sem = make(chan struct{}, 1)
		r.sourceLocks[name] = sem
	}
	r.locksMu.Unlock()

	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-sem
		return nil, err
	}
	return func() {
		<-sem
	}, nil
}

func (r *Runner) setRunning(sourceName string, active bool) {
	r.locksMu.Lock()
	defer r.locksMu.Unlock()
	if active {
		r.running[sourceName] = true
		return
	}
	delete(r.running, sourceName)
}

func (r *Runner) IsRunning(sourceName string) bool {
	r.locksMu.Lock()
	defer r.locksMu.Unlock()
	return r.running[strings.TrimSpace(sourceName)]
}

func (r *Runner) sanitizeErr(err error, identifiers ...string) string {
	var secrets []string
	if r.secretProvider != nil {
		secrets = r.secretProvider()
	}
	return sanitizeErrorWithSecretsAndValues(err, secrets, identifiers...)
}

func (r *Runner) SyncOnce(ctx context.Context, adapter SourceAdapter) (SyncStats, error) {
	if adapter == nil {
		return SyncStats{}, errors.New("pullsync adapter is required")
	}
	sourceName := strings.TrimSpace(adapter.Name())
	if sourceName == "" {
		return SyncStats{}, errors.New("pullsync adapter name must not be empty")
	}
	safeSource := safeLogIdentifier(sourceName)

	unlock, err := r.LockSource(ctx, sourceName)
	if err != nil {
		return SyncStats{SourceName: sourceName}, err
	}
	r.setRunning(sourceName, true)
	defer func() {
		r.setRunning(sourceName, false)
		unlock()
	}()

	saved, _, err := r.store.GetPullSyncCursor(ctx, sourceName)
	if err != nil {
		if ctx.Err() != nil {
			return SyncStats{SourceName: sourceName}, ctx.Err()
		}
		sanitized := r.sanitizeErr(err, sourceName)
		r.recordError(ctx, sourceName, 0, sanitized)
		return SyncStats{SourceName: sourceName}, fmt.Errorf("load cursor for %s: %s", safeSource, sanitized)
	}

	cursor := saved.Cursor
	version := saved.Version
	seenCursors := map[string]struct{}{cursor: {}}
	stats := SyncStats{
		SourceName: sourceName,
		Cursor:     cursor,
	}

	for range r.maxPages {
		if err := ctx.Err(); err != nil {
			return stats, err
		}

		page, err := adapter.Poll(ctx, cursor)
		if err != nil {
			if ctx.Err() != nil {
				return stats, ctx.Err()
			}
			sanitized := r.sanitizeErr(err, sourceName)
			r.recordError(ctx, sourceName, version, sanitized)
			return stats, fmt.Errorf("poll %s: %s", safeSource, sanitized)
		}

		for _, item := range page.Items {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
			if strings.TrimSpace(item.ExternalID) == "" {
				sanitized := "adapter returned item with empty external_id"
				r.recordError(ctx, sourceName, version, sanitized)
				return stats, fmt.Errorf("sync %s: %s", safeSource, sanitized)
			}
			extID := item.ExternalID
			safeID := safeLogIdentifier(extID)

			existingItem, seen, err := r.store.GetPullSyncItem(ctx, sourceName, extID)
			if err != nil {
				if ctx.Err() != nil {
					return stats, ctx.Err()
				}
				sanitized := r.sanitizeErr(err, sourceName, extID)
				r.recordError(ctx, sourceName, version, sanitized)
				return stats, fmt.Errorf("check dedup %s/%s: %s", safeSource, safeID, sanitized)
			}
			if seen {
				if existingItem.Status == db.PullSyncItemStatusDeleted || existingItem.Status == db.PullSyncItemStatusFailed {
					stats.Skipped++
					continue
				}
				intact, checkErr := r.ingest.IsPullSyncItemArchiveIntact(ctx, existingItem)
				if checkErr == nil && intact {
					stats.Skipped++
					continue
				}
			}

			res, err := r.ingestItem(ctx, sourceName, extID, item)
			if err != nil {
				if ctx.Err() != nil {
					return stats, ctx.Err()
				}
				if permErr, isPerm := errors.AsType[*permanentItemError](err); isPerm {
					sanitized := r.sanitizeErr(permErr, sourceName, extID)
					if recErr := r.store.RecordPullSyncFailedItem(ctx, sourceName, extID, permErr.sha256, sanitized, r.now().UTC()); recErr != nil {
						recSanitized := r.sanitizeErr(recErr, sourceName, extID)
						r.recordError(ctx, sourceName, version, recSanitized)
						return stats, fmt.Errorf("quarantine failed item %s/%s: %s", safeSource, safeID, recSanitized)
					}
					r.logger.Warn("pullsync quarantined permanently invalid item; continuing page",
						"source", safeSource,
						"external_id", safeID,
						"err", sanitized,
					)
					stats.Failed++
					continue
				}
				sanitized := r.sanitizeErr(err, sourceName, extID)
				r.recordError(ctx, sourceName, version, sanitized)
				return stats, fmt.Errorf("ingest %s/%s: %s", safeSource, safeID, sanitized)
			}
			if res.Status == db.PullSyncItemStatusDeleted || (res.Deduplicated && seen) {
				stats.Skipped++
			} else {
				stats.Ingested++
			}
		}

		nextCursor := cmp.Or(page.NextCursor, cursor)
		if page.HasMore {
			if _, cycled := seenCursors[nextCursor]; cycled {
				sanitized := "adapter returned cyclic or unchanged cursor with has_more=true"
				r.recordError(ctx, sourceName, version, sanitized)
				return stats, fmt.Errorf("sync %s: %s", safeSource, sanitized)
			}
		}

		newVersion, err := r.store.CompareAndSwapPullSyncCursor(ctx, sourceName, version, nextCursor, r.now().UTC())
		if err != nil {
			if errors.Is(err, db.ErrPullSyncCursorConflict) {
				return stats, fmt.Errorf("save cursor for %s: %w", safeSource, err)
			}
			if ctx.Err() != nil {
				return stats, ctx.Err()
			}
			sanitized := r.sanitizeErr(err, sourceName)
			r.recordError(ctx, sourceName, version, sanitized)
			return stats, fmt.Errorf("save cursor for %s: %s", safeSource, sanitized)
		}
		cursor = nextCursor
		version = newVersion
		seenCursors[cursor] = struct{}{}
		stats.Cursor = cursor
		stats.Pages++

		if !page.HasMore {
			break
		}
	}

	return stats, nil
}

func (r *Runner) recordError(ctx context.Context, sourceName string, expectedVersion int64, sanitized string) {
	r.logger.Warn("pullsync failed; preserving previous cursor", "source", safeLogIdentifier(sourceName), "err", sanitized)
	if err := r.store.RecordPullSyncErrorIfVersion(ctx, sourceName, expectedVersion, sanitized, r.now().UTC()); err != nil {
		r.logger.Error("failed recording pullsync error", "source", safeLogIdentifier(sourceName), "err", r.sanitizeErr(err, sourceName))
	}
}

func isPermanentAudioSizeError(err error) bool {
	return errors.Is(err, ErrPlaudFileTooLarge)
}

func (r *Runner) ingestItem(ctx context.Context, sourceName, extID string, item PulledRecording) (ingest.Result, error) {
	if item.OpenAudio == nil {
		return ingest.Result{}, errors.New("item OpenAudio callback is nil")
	}

	itemCtx := ctx
	var cancelItem context.CancelFunc
	if r.itemTimeout > 0 {
		itemCtx, cancelItem = context.WithTimeout(ctx, r.itemTimeout)
		defer cancelItem()
	}

	rc, err := item.OpenAudio(itemCtx)
	if err != nil {
		if isPermanentAudioSizeError(err) {
			return ingest.Result{}, &permanentItemError{err: fmt.Errorf("open audio stream: %w", err)}
		}
		return ingest.Result{}, fmt.Errorf("open audio stream: %w", err)
	}

	var (
		closeOnce sync.Once
		closeErr  error
	)
	closeStream := func() error {
		closeOnce.Do(func() {
			closeErr = rc.Close()
		})
		return closeErr
	}
	stopCancel := context.AfterFunc(itemCtx, func() {
		_ = closeStream()
	})
	defer func() {
		stopCancel()
		_ = closeStream()
	}()

	origFilename := resolveOriginalFilename(extID, item)
	staged, err := r.ingest.StageStream(rc, origFilename)
	stopCancel()
	streamCloseErr := closeStream()
	if err != nil {
		if itemCtx.Err() != nil {
			return ingest.Result{}, itemCtx.Err()
		}
		if isPermanentAudioSizeError(err) {
			return ingest.Result{}, &permanentItemError{err: fmt.Errorf("stage audio stream: %w", err)}
		}
		return ingest.Result{}, fmt.Errorf("stage audio stream: %w", err)
	}
	defer staged.Cleanup()

	if streamCloseErr != nil {
		if isPermanentAudioSizeError(streamCloseErr) {
			return ingest.Result{}, &permanentItemError{err: fmt.Errorf("close audio stream: %w", streamCloseErr)}
		}
		return ingest.Result{}, fmt.Errorf("close audio stream: %w", streamCloseErr)
	}

	completeDownloadVerified := false
	if item.ExpectedBytes != nil {
		if *item.ExpectedBytes <= 0 || staged.ByteSize != *item.ExpectedBytes {
			return ingest.Result{}, fmt.Errorf("audio size mismatch: expected %d bytes, got %d", *item.ExpectedBytes, staged.ByteSize)
		}
		completeDownloadVerified = true
	}
	if expectedHash := strings.ToLower(strings.TrimSpace(item.ExpectedSHA256)); expectedHash != "" {
		if staged.SHA256 != expectedHash {
			return ingest.Result{}, errors.New("audio sha256 mismatch with source metadata")
		}
		completeDownloadVerified = true
	}
	if staged.ByteSize == 0 {
		return ingest.Result{}, &permanentItemError{err: errors.New("empty audio payload"), sha256: staged.SHA256}
	}

	declaredCodec := strings.TrimSpace(item.Codec)
	declaredLayout := strings.TrimSpace(item.ChannelLayout)
	containerInfo, valErr := ingest.ValidateAudioContainer(itemCtx, staged.TempPath, declaredCodec, declaredLayout, r.location, true)
	if valErr != nil {
		if itemCtx.Err() != nil {
			return ingest.Result{}, itemCtx.Err()
		}
		if audioVal, ok := errors.AsType[*ingest.AudioValidationError](valErr); ok {
			if audioVal.Incomplete && !completeDownloadVerified {
				return ingest.Result{}, errors.New("incomplete audio stream: " + audioVal.Error())
			}
			return ingest.Result{}, &permanentItemError{err: audioVal, sha256: staged.SHA256}
		}
		return ingest.Result{}, fmt.Errorf("validate audio container: %w", valErr)
	}

	// ProbeAudioInLocation extracts creation_time and duration if ValidateAudioContainer didn't need ffprobe.
	probe := ingest.AudioProbe{
		Channels:     containerInfo.Channels,
		SampleRateHz: containerInfo.SampleRateHz,
		DurationMs:   containerInfo.DurationMs,
		CreationTime: containerInfo.CreationTime,
	}
	var probeErr error
	if containerInfo.Codec != "wav" && probe.DurationMs == 0 && probe.CreationTime == nil {
		if p, pErr := ingest.ProbeAudioInLocation(itemCtx, staged.TempPath, r.location); pErr == nil {
			if p.Channels > 0 {
				probe.Channels = p.Channels
			}
			if p.SampleRateHz >= 8000 {
				probe.SampleRateHz = p.SampleRateHz
			}
			if p.DurationMs > 0 {
				probe.DurationMs = p.DurationMs
			}
			if p.CreationTime != nil {
				probe.CreationTime = p.CreationTime
			}
		} else if !errors.Is(pErr, exec.ErrNotFound) {
			probeErr = pErr
		}
	}

	channelLayout := declaredLayout
	if channelLayout == "" {
		if probe.Channels >= 2 {
			channelLayout = "stereo_mixed"
		} else {
			channelLayout = "mono_mixed"
		}
	}

	var sampleRatePtr *int
	if probe.SampleRateHz >= 8000 {
		sampleRatePtr = new(probe.SampleRateHz)
	}

	var durationPtr *int64
	if item.DurationMs != nil && *item.DurationMs > 0 {
		durationPtr = new(*item.DurationMs)
	} else if probe.DurationMs > 0 {
		durationPtr = new(probe.DurationMs)
	}

	var (
		startTime        time.Time
		timestampTrusted bool
	)
	switch {
	case !item.StartedAt.IsZero():
		startTime = item.StartedAt.UTC()
		timestampTrusted = true
	case item.EndedAt != nil && !item.EndedAt.IsZero():
		endUTC := item.EndedAt.UTC()
		if durationPtr != nil && *durationPtr > 0 && *durationPtr <= (1<<62)/int64(time.Millisecond) {
			startTime = endUTC.Add(-time.Duration(*durationPtr) * time.Millisecond)
		} else {
			startTime = endUTC
		}
		timestampTrusted = true
	case probeErr == nil && probe.CreationTime != nil:
		startTime = probe.CreationTime.UTC()
		timestampTrusted = true
	default:
		if fnTS, ok := ingest.ParseRecordingTimestampFromFilename(origFilename, r.location); ok {
			startTime = fnTS.UTC()
			timestampTrusted = true
		} else {
			startTime = r.now().UTC()
			timestampTrusted = false
		}
	}

	var endedAt string
	if item.EndedAt != nil && !item.EndedAt.IsZero() {
		endedAt = item.EndedAt.UTC().Format(time.RFC3339Nano)
	} else if durationPtr != nil && *durationPtr > 0 {
		endTime := startTime.Add(time.Duration(*durationPtr) * time.Millisecond)
		if endTime.After(startTime) && endTime.Year() <= 9999 {
			endedAt = endTime.Format(time.RFC3339Nano)
		}
	}

	meta := ingest.Meta{
		SchemaVersion:  ingest.SchemaVersion,
		IsFinalChunk:   new(true),
		SourceType:     "offline_bean",
		SourceApp:      strings.TrimSpace(item.SourceApp),
		DeviceName:     cmp.Or(strings.TrimSpace(item.DeviceName), sourceName),
		ChannelLayout:  channelLayout,
		SampleRateHz:   sampleRatePtr,
		Codec:          cmp.Or(declaredCodec, containerInfo.Codec),
		StartedAt:      startTime.Format(time.RFC3339Nano),
		EndedAt:        endedAt,
		DurationMs:     durationPtr,
		SHA256:         staged.SHA256,
		TitleHint:      item.TitleHint,
		Tags:           item.Tags,
		ExternalSource: sourceName,
		ExternalID:     extID,
	}

	res, err := r.ingest.IngestStagedWithOptions(itemCtx, meta, staged, ingest.IngestOptions{
		TimestampUntrusted: !timestampTrusted,
		PullSyncSource:     sourceName,
		PullSyncExternalID: extID,
	})
	if err != nil {
		if audioVal, ok := errors.AsType[*ingest.AudioValidationError](err); ok && (!audioVal.Incomplete || completeDownloadVerified) {
			return ingest.Result{}, &permanentItemError{err: audioVal, sha256: staged.SHA256}
		}
		if valErr, ok := errors.AsType[*ingest.ValidationError](err); ok {
			return ingest.Result{}, &permanentItemError{err: valErr, sha256: staged.SHA256}
		}
		return ingest.Result{}, fmt.Errorf("ingest staged audio: %w", err)
	}

	return res, nil
}

var codecExtensions = map[string]string{
	"wav":      ".wav",
	"opus":     ".opus",
	"ogg_opus": ".ogg",
	"m4a":      ".m4a",
	"mp3":      ".mp3",
	"flac":     ".flac",
}

func resolveOriginalFilename(extID string, item PulledRecording) string {
	if name := strings.TrimSpace(item.OriginalFilename); name != "" {
		return name
	}
	safeBase := safeLogIdentifier(extID)
	if ext, ok := codecExtensions[strings.TrimSpace(item.Codec)]; ok {
		return safeBase + ext
	}
	return safeBase
}

type AdapterSchedule struct {
	Adapter      SourceAdapter
	PollInterval time.Duration
}

type SchedulerConfig struct {
	Runner         *Runner
	Schedules      []AdapterSchedule
	Adapters       []SourceAdapter
	PollInterval   time.Duration
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	Logger         *slog.Logger
	Now            func() time.Time
}

type adapterBackoffState struct {
	consecutiveFailures int
	nextAttemptAt       time.Time
	inFlight            bool
}

type scheduledAdapter struct {
	name         string
	adapter      SourceAdapter
	pollInterval time.Duration
}

type Scheduler struct {
	runner         *Runner
	schedules      []scheduledAdapter
	initialBackoff time.Duration
	maxBackoff     time.Duration
	logger         *slog.Logger
	now            func() time.Time

	mu     sync.Mutex
	states map[string]*adapterBackoffState
}

func NewScheduler(cfg SchedulerConfig) (*Scheduler, error) {
	if cfg.Runner == nil {
		return nil, errors.New("pullsync runner is required")
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	initialBackoff := cfg.InitialBackoff
	if initialBackoff <= 0 {
		initialBackoff = defaultInitialBackoff
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultMaxBackoff
	}
	if maxBackoff < initialBackoff {
		maxBackoff = initialBackoff
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	total := len(cfg.Schedules) + len(cfg.Adapters)
	schedules := make([]scheduledAdapter, 0, total)
	states := make(map[string]*adapterBackoffState, total)
	register := func(a SourceAdapter, interval time.Duration) error {
		if a == nil {
			return errors.New("pullsync adapter must not be nil")
		}
		name := strings.TrimSpace(a.Name())
		if name == "" {
			return errors.New("pullsync adapter name must not be empty")
		}
		if _, dup := states[name]; dup {
			return fmt.Errorf("duplicate pullsync adapter name %q", name)
		}
		if interval <= 0 {
			interval = pollInterval
		}
		schedules = append(schedules, scheduledAdapter{
			name:         name,
			adapter:      a,
			pollInterval: interval,
		})
		states[name] = &adapterBackoffState{}
		return nil
	}
	for _, item := range cfg.Schedules {
		if err := register(item.Adapter, item.PollInterval); err != nil {
			return nil, err
		}
	}
	for _, a := range cfg.Adapters {
		if err := register(a, pollInterval); err != nil {
			return nil, err
		}
	}

	return &Scheduler{
		runner:         cfg.Runner,
		schedules:      schedules,
		initialBackoff: initialBackoff,
		maxBackoff:     maxBackoff,
		logger:         logger,
		now:            nowFn,
		states:         states,
	}, nil
}

func (s *Scheduler) Run(ctx context.Context) {
	if len(s.schedules) == 0 {
		<-ctx.Done()
		return
	}
	var wg sync.WaitGroup
	for _, sched := range s.schedules {
		wg.Go(func() {
			s.runAdapter(ctx, sched)
		})
	}
	wg.Wait()
}

func (s *Scheduler) runAdapter(ctx context.Context, sched scheduledAdapter) {
	ticker := time.NewTicker(sched.pollInterval)
	defer ticker.Stop()

	s.tickAdapter(ctx, sched)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tickAdapter(ctx, sched)
		}
	}
}

func (s *Scheduler) Tick(ctx context.Context) {
	for _, sched := range s.schedules {
		if ctx.Err() != nil {
			return
		}
		s.tickAdapter(ctx, sched)
	}
}

func (s *Scheduler) tickAdapter(ctx context.Context, sched scheduledAdapter) {
	if ctx.Err() != nil {
		return
	}
	now := s.now().UTC()
	if !s.tryStartAttempt(sched.name, now) {
		return
	}

	stats, err := s.runner.SyncOnce(ctx, sched.adapter)
	if err != nil {
		if ctx.Err() != nil {
			s.finishAttemptCanceled(sched.name)
			return
		}
		backoff, failures := s.recordFailure(sched.name, s.now().UTC())
		s.logger.Warn("pullsync adapter backed off",
			"source", safeLogIdentifier(sched.name),
			"consecutive_failures", failures,
			"backoff", backoff.String(),
			"err", s.runner.sanitizeErr(err, sched.name),
		)
		return
	}
	s.recordSuccess(sched.name)
	if stats.Ingested > 0 {
		s.logger.Info("pullsync completed",
			"source", safeLogIdentifier(sched.name),
			"pages", stats.Pages,
			"ingested", stats.Ingested,
			"skipped", stats.Skipped,
		)
	}
}

func (s *Scheduler) PollInterval(sourceName string) time.Duration {
	sourceName = strings.TrimSpace(sourceName)
	for _, sched := range s.schedules {
		if sched.name == sourceName {
			return sched.pollInterval
		}
	}
	return 0
}

func (s *Scheduler) ResetBackoff(sourceName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.states[strings.TrimSpace(sourceName)]; ok {
		st.consecutiveFailures = 0
		st.nextAttemptAt = time.Time{}
	}
}

func (s *Scheduler) NextAttemptAt(sourceName string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.states[sourceName]; ok {
		return st.nextAttemptAt
	}
	return time.Time{}
}

func (s *Scheduler) ConsecutiveFailures(sourceName string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.states[sourceName]; ok {
		return st.consecutiveFailures
	}
	return 0
}

func (s *Scheduler) tryStartAttempt(name string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.states[name]
	if !ok {
		st = &adapterBackoffState{}
		s.states[name] = st
	}
	if st.inFlight {
		return false
	}
	if !st.nextAttemptAt.IsZero() && now.Before(st.nextAttemptAt) {
		return false
	}
	st.inFlight = true
	return true
}

func (s *Scheduler) finishAttemptCanceled(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.states[name]; ok {
		st.inFlight = false
	}
}

func (s *Scheduler) recordSuccess(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.states[name]; ok {
		st.inFlight = false
		st.consecutiveFailures = 0
		st.nextAttemptAt = time.Time{}
	}
}

func (s *Scheduler) recordFailure(name string, now time.Time) (time.Duration, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.states[name]
	if !ok {
		st = &adapterBackoffState{}
		s.states[name] = st
	}
	st.inFlight = false
	st.consecutiveFailures++
	backoff := computeBackoff(s.initialBackoff, s.maxBackoff, st.consecutiveFailures)
	st.nextAttemptAt = now.Add(backoff)
	return backoff, st.consecutiveFailures
}

func computeBackoff(initial, maxDur time.Duration, failures int) time.Duration {
	if failures <= 1 {
		return min(initial, maxDur)
	}
	d := initial
	for range failures - 1 {
		if d >= maxDur/2 {
			return maxDur
		}
		d *= 2
	}
	return min(d, maxDur)
}

const secretKeyPattern = `access_token|refresh_token|id_token|api[_-]?key|client_secret|password|passwd|secret|token|auth|signature|sig|credential|cookie|session|sid|code|key|download_ticket|ticket`

var (
	reFullURL      = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)(?:[^/\s@"'<>\\]+@)?([^/\s"'<>?#\\]+)(?:/[^\s"'<>\\]*)?(?:\?[^\s"'<>\\]*)?(?:#[^\s"'<>\\]*)?`)
	reHeaderSecret = regexp.MustCompile(`(?i)\b(authorization|proxy-authorization|cookie|set-cookie|x-api-key|x-auth-token)\s*:\s*[^\r\n]+`)
	reAuthScheme   = regexp.MustCompile(`(?i)\b(bearer|basic|token)\s+(?:\[REDACTED[^\]]*\]|[A-Za-z0-9._~+/=-]+)`)
	reEscapedQuote = regexp.MustCompile(`(?i)(\\?"?(?:` + secretKeyPattern + `)\\?"?\s*[:=]\s*\\")(?:[^"\\]|\\[^"])*(\\")`)
	reDoubleQuoted = regexp.MustCompile(`(?i)("?(?:` + secretKeyPattern + `)"?\s*[:=]\s*")[^"]*(")`)
	reSingleQuoted = regexp.MustCompile(`(?i)('?(?:` + secretKeyPattern + `)'?\s*[:=]\s*')[^']*(')`)
	reSecretKV     = regexp.MustCompile(`(?i)((?:` + secretKeyPattern + `)\s*[:=]\s*)([^\s&"',;}\]]+)`)
	reJWT          = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)
	reKeyPrefix    = regexp.MustCompile(`\b(?:sk|pk|ghp|gho|glpat|xoxb|xoxp)-[A-Za-z0-9_-]{8,}\b`)
)

func safeLogIdentifier(raw string) string {
	if len(raw) > 0 && len(raw) <= 48 && isSafeIdentifierToken(raw) {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	return "id#" + hex.EncodeToString(sum[:6])
}

func isSafeIdentifierToken(s string) bool {
	for i := range len(s) {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
		if !ok {
			return false
		}
	}
	return true
}

func sanitizeErrorWithSecretsAndValues(err error, secrets []string, identifiers ...string) string {
	if err == nil {
		return ""
	}
	msg := redactKnownSecrets(err.Error(), secrets)
	for _, raw := range identifiers {
		if raw == "" || isSafeIdentifierToken(raw) {
			continue
		}
		repl := safeLogIdentifier(raw)
		msg = strings.ReplaceAll(msg, raw, repl)
		if q := strconv.Quote(raw); len(q) >= 2 {
			escaped := q[1 : len(q)-1]
			if escaped != raw {
				msg = strings.ReplaceAll(msg, escaped, repl)
			}
		}
	}
	return SanitizeErrorMessage(msg)
}

func redactKnownSecrets(msg string, secrets []string) string {
	for _, secret := range secrets {
		s := strings.TrimSpace(secret)
		if s == "" {
			continue
		}
		msg = strings.ReplaceAll(msg, s, "[REDACTED]")
		if q := strconv.Quote(s); len(q) >= 2 {
			escaped := q[1 : len(q)-1]
			if escaped != s {
				msg = strings.ReplaceAll(msg, escaped, "[REDACTED]")
			}
		}
	}
	return msg
}

func SanitizeErrorWithSecrets(err error, secrets ...string) string {
	if err == nil {
		return ""
	}
	return SanitizeMessageWithSecrets(err.Error(), secrets...)
}

func SanitizeMessageWithSecrets(msg string, secrets ...string) string {
	if msg == "" {
		return ""
	}
	return SanitizeErrorMessage(redactKnownSecrets(msg, secrets))
}

func SanitizeError(err error) string {
	if err == nil {
		return ""
	}
	return SanitizeErrorMessage(err.Error())
}

func SanitizeErrorMessage(msg string) string {
	s := reHeaderSecret.ReplaceAllString(msg, `${1}: [REDACTED]`)
	s = reFullURL.ReplaceAllString(s, `${1}${2}/[REDACTED_URL]`)
	s = reAuthScheme.ReplaceAllString(s, `${1} [REDACTED]`)
	s = reEscapedQuote.ReplaceAllString(s, `${1}[REDACTED]${2}`)
	s = reDoubleQuoted.ReplaceAllString(s, `${1}[REDACTED]${2}`)
	s = reSingleQuoted.ReplaceAllString(s, `${1}[REDACTED]${2}`)
	s = reSecretKV.ReplaceAllStringFunc(s, func(match string) string {
		sub := reSecretKV.FindStringSubmatch(match)
		if len(sub) != 3 {
			return match
		}
		if strings.HasPrefix(sub[2], "[REDACTED") {
			return match
		}
		return sub[1] + "[REDACTED]"
	})
	s = reJWT.ReplaceAllString(s, `[REDACTED_JWT]`)
	s = reKeyPrefix.ReplaceAllString(s, `[REDACTED_KEY]`)

	var b strings.Builder
	b.Grow(min(len(s), maxSanitizedErrorLen))
	for _, r := range s {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	clean := strings.TrimSpace(b.String())
	if len(clean) <= maxSanitizedErrorLen {
		return clean
	}
	n := maxSanitizedErrorLen
	for n > 0 && !utf8.RuneStart(clean[n]) {
		n--
	}
	return clean[:n]
}
