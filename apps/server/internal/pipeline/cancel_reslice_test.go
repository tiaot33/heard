package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

func TestWorkerCancelProcessingJobImmediateAbortAndNextJobClaimed(t *testing.T) {
	ctx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()

	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	baseTime := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	j1 := ingestMonoJobAt(t, store, dataDir, "slow-noisy-session", "2026-12-20T10:00:00Z", db.FormatTimestamp(baseTime), 320)
	j2 := ingestMonoJobAt(t, store, dataDir, "fast-followup-session", "2026-12-20T10:05:00Z", db.FormatTimestamp(baseTime.Add(time.Second)), 480)

	var (
		j1Started     = make(chan struct{})
		j1StartOnce   sync.Once
		j1Aborted     = make(chan struct{})
		j1AbortOnce   sync.Once
		allowJ1Finish atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		var curJobID string
		if err := store.Reader().QueryRowContext(context.Background(), `SELECT id FROM jobs WHERE status = 'processing' LIMIT 1`).Scan(&curJobID); err != nil {
			http.Error(w, "no processing job", http.StatusInternalServerError)
			return
		}
		if curJobID == j1.JobID && !allowJ1Finish.Load() {
			j1StartOnce.Do(func() { close(j1Started) })
			<-r.Context().Done()
			j1AbortOnce.Do(func() { close(j1Aborted) })
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"正常转写完成","segments":[{"start":0.0,"end":0.9,"speaker":"spk_0","text":"正常转写完成"}]}`))
	}))
	defer srv.Close()

	asr, err := provider.NewOpenAICompatASR(provider.OpenAICompatASRConfig{
		BaseURL:          srv.URL + "/v1",
		AllowEmptyAPIKey: true,
		Model:            "mock-asr",
		Timeout:          30 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}

	// Use a long 5-minute lease TTL so this test proves immediate cancellation does NOT
	// wait for the lease heartbeat interval.
	worker, err := NewWorker(WorkerConfig{
		Store:        store,
		DataDir:      dataDir,
		ASR:          asr,
		Workers:      1,
		LeaseTTL:     5 * time.Minute,
		PollInterval: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	var runWg sync.WaitGroup
	runWg.Go(func() {
		worker.Run(ctx)
	})
	defer func() {
		cancelRun()
		runWg.Wait()
	}()

	// Wait for Job 1 to be actively processing inside the downstream ASR HTTP request.
	select {
	case <-j1Started:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for job 1 to start processing")
	}

	// Cancel Job 1 in DB and trigger immediate lease-scoped in-process cancellation.
	cancelStart := time.Now()
	cancelledJob, prevLease, err := store.CancelJob(ctx, j1.JobID, "用户跳过吵闹场次", time.Now().UTC())
	if err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	if cancelledJob.Status != "failed" || cancelledJob.Stage != "skipped" || prevLease == "" {
		t.Fatalf("unexpected cancelled job / prevLease=%q: %+v", prevLease, cancelledJob)
	}
	if !worker.CancelJobLease(j1.JobID, prevLease) {
		t.Fatalf("expected worker.CancelJobLease(%s, %s) to find active in-flight lease", j1.JobID, prevLease)
	}

	// Downstream ASR HTTP request must abort within 1 second.
	select {
	case <-j1Aborted:
		if elapsed := time.Since(cancelStart); elapsed > time.Second {
			t.Fatalf("downstream ASR cancel took %s, want < 1s", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for downstream ASR request to abort")
	}

	// Job 2 must immediately be claimed and completed while Job 1 stays stably failed/skipped.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		jb2, err := store.GetJob(ctx, j2.JobID)
		if err == nil && jb2.Status == "done" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	jb2, err := store.GetJob(ctx, j2.JobID)
	if err != nil || jb2.Status != "done" {
		t.Fatalf("job 2 = (%+v, %v), want done immediately after cancelling job 1", jb2, err)
	}

	// Verify cancelled Job 1 was NOT overwritten back to queued by the aborted worker.
	jb1, err := store.GetJob(ctx, j1.JobID)
	if err != nil || jb1.Status != "failed" || jb1.Stage != "skipped" || jb1.LeaseToken != "" || jb1.LeaseUntil != "" {
		t.Fatalf("job 1 after cancel = (%+v, %v), want stable failed/skipped with empty lease", jb1, err)
	}
	sess1, err := store.GetSession(ctx, j1.SessionID)
	if err != nil || sess1.Status != "failed" {
		t.Fatalf("session 1 after cancel = (%+v, %v), want failed", sess1, err)
	}

	// Verify Job 1 can still be manually retried and completes cleanly.
	allowJ1Finish.Store(true)
	if _, err := store.RetryFailedJob(ctx, j1.JobID, time.Now().UTC()); err != nil {
		t.Fatalf("RetryFailedJob j1: %v", err)
	}
	worker.Wake()

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		jb1After, err := store.GetJob(ctx, j1.JobID)
		if err == nil && jb1After.Status == "done" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	jb1After, err := store.GetJob(ctx, j1.JobID)
	if err != nil || jb1After.Status != "done" {
		t.Fatalf("job 1 after manual retry = (%+v, %v), want done", jb1After, err)
	}
	sess1After, err := store.GetSession(ctx, j1.SessionID)
	if err != nil || sess1After.Status != "done" {
		t.Fatalf("session 1 after manual retry = (%+v, %v), want done", sess1After, err)
	}
}

type blockingThenReadyVAD struct {
	calls     atomic.Int32
	startedCh chan struct{}
	abortedCh chan struct{}
	startOnce sync.Once
	abortOnce sync.Once
}

func (v *blockingThenReadyVAD) DetectSpeech(ctx context.Context, _ string, _ int64) ([]SpeechSegment, error) {
	if v.calls.Add(1) == 1 {
		v.startOnce.Do(func() { close(v.startedCh) })
		<-ctx.Done()
		v.abortOnce.Do(func() { close(v.abortedCh) })
		return nil, ctx.Err()
	}
	return []SpeechSegment{{StartMs: 0, EndMs: 900}}, nil
}

func TestWorkerResliceCancelsProcessingSliceAndCompletesFreshSlice(t *testing.T) {
	ctx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()

	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	archiveRel := filepath.Join("archive", "2026", "12", "long.wav")
	archiveFull := filepath.Join(dataDir, archiveRel)
	if err := os.MkdirAll(filepath.Dir(archiveFull), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	synthesizeMonoToneWAV(t, archiveFull, 16000, 1.0, 440)
	rawBytes, err := os.ReadFile(archiveFull)
	if err != nil {
		t.Fatalf("read wav: %v", err)
	}
	sum := sha256.Sum256(rawBytes)

	tsStart := "2026-12-20T10:00:00Z"
	tsEnd := "2026-12-20T10:00:01Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO raw_recordings (
			id, sha256, storage_path, byte_size, original_filename, source_type, channel_layout, codec,
			started_at, ended_at, duration_ms, meta_json, status, created_at, updated_at
		) VALUES (
			'raw-reslice-1', ?, 'archive/2026/12/long.wav', ?, 'long.wav', 'offline_bean', 'mono_mixed', 'wav',
			?, ?, 1000, '{}', 'queued', ?, ?
		)
	`, hex.EncodeToString(sum[:]), len(rawBytes), tsStart, tsEnd, tsStart, tsStart); err != nil {
		t.Fatalf("seed raw_recording: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, raw_recording_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
		VALUES ('j-slice-orig', NULL, NULL, 'raw-reslice-1', 'slice', 'queued', 'queued', 0, 3, ?, ?)
	`, tsStart, tsStart); err != nil {
		t.Fatalf("seed slice job: %v", err)
	}

	vad := &blockingThenReadyVAD{
		startedCh: make(chan struct{}),
		abortedCh: make(chan struct{}),
	}
	worker, err := NewWorker(WorkerConfig{
		Store:        store,
		DataDir:      dataDir,
		SliceOnly:    true,
		VADDetector:  vad,
		Workers:      1,
		LeaseTTL:     5 * time.Minute,
		PollInterval: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	var runWg sync.WaitGroup
	runWg.Go(func() {
		worker.Run(ctx)
	})
	defer func() {
		cancelRun()
		runWg.Wait()
	}()

	select {
	case <-vad.startedCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for initial slice job to enter VAD")
	}

	res, err := store.ResliceRawRecording(ctx, "raw-reslice-1", db.ResliceRawRecordingOptions{
		CheckArchive: func(db.RawRecording) error { return nil },
		Now:          time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("ResliceRawRecording: %v", err)
	}
	if worker.CancelJobLeases(res.CancelledLeases...) != 1 {
		t.Fatalf("expected 1 active slice job lease cancelled, cancelledLeases=%+v", res.CancelledLeases)
	}
	worker.Wake()

	select {
	case <-vad.abortedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for active slice VAD to abort")
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rr, err := store.GetRawRecording(ctx, "raw-reslice-1")
		if err == nil && rr.Status == "done" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	rr, err := store.GetRawRecording(ctx, "raw-reslice-1")
	if err != nil || rr.Status != "done" || rr.EpisodeCount != 1 {
		t.Fatalf("raw-reslice-1 after reslice = (%+v, %v), want done with 1 episode", rr, err)
	}
	newJob, err := store.GetJob(ctx, res.SliceJob.ID)
	if err != nil || newJob.Status != "done" {
		t.Fatalf("new slice job = (%+v, %v), want done", newJob, err)
	}
}

func TestWorkerStaleOrEmptyLeaseCancelDoesNotAbortRetriedRun(t *testing.T) {
	ctx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()

	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	baseTime := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	ing := ingestMonoJobAt(t, store, dataDir, "retry-race-session", "2026-12-20T12:00:00Z", db.FormatTimestamp(baseTime), 440)

	// Cancel while queued (returns empty lease token), then immediately retry.
	_, queuedLease, err := store.CancelJob(ctx, ing.JobID, "initial cancel", baseTime.Add(time.Second))
	if err != nil {
		t.Fatalf("CancelJob queued: %v", err)
	}
	if queuedLease != "" {
		t.Fatalf("expected empty lease token for queued cancel, got %q", queuedLease)
	}
	if _, err := store.RetryFailedJob(ctx, ing.JobID, baseTime.Add(2*time.Second)); err != nil {
		t.Fatalf("RetryFailedJob: %v", err)
	}

	inFlightCh := make(chan struct{})
	releaseCh := make(chan struct{})
	var startOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		startOnce.Do(func() { close(inFlightCh) })
		select {
		case <-releaseCh:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"重试后的新租约不应被旧通知误杀","segments":[{"start":0.0,"end":0.9,"speaker":"spk_0","text":"重试后的新租约不应被旧通知误杀"}]}`))
	}))
	defer srv.Close()

	asr, err := provider.NewOpenAICompatASR(provider.OpenAICompatASRConfig{
		BaseURL:          srv.URL + "/v1",
		AllowEmptyAPIKey: true,
		Model:            "mock-asr",
		Timeout:          15 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}

	worker, err := NewWorker(WorkerConfig{
		Store:        store,
		DataDir:      dataDir,
		ASR:          asr,
		Workers:      1,
		LeaseTTL:     5 * time.Minute,
		PollInterval: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	var runWg sync.WaitGroup
	runWg.Go(func() { worker.Run(ctx) })
	defer func() {
		cancelRun()
		runWg.Wait()
	}()

	select {
	case <-inFlightCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for retried job to enter ASR")
	}

	// Delayed empty lease token (from queued cancel) and stale lease token MUST NOT cancel the new run.
	if worker.CancelJobLease(ing.JobID, "") {
		t.Fatalf("empty lease token must never cancel an active job")
	}
	if worker.CancelJobLease(ing.JobID, "stale-old-lease-token") {
		t.Fatalf("mismatched lease token must never cancel an active job")
	}
	if n := worker.CancelJobLeases(
		db.CancelledJobLease{JobID: ing.JobID, LeaseToken: ""},
		db.CancelledJobLease{JobID: ing.JobID, LeaseToken: "stale-old-lease-token"},
	); n != 0 {
		t.Fatalf("CancelJobLeases with stale/empty tokens cancelled %d jobs, want 0", n)
	}

	close(releaseCh)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		jb, err := store.GetJob(ctx, ing.JobID)
		if err == nil && jb.Status == "done" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	jb, err := store.GetJob(ctx, ing.JobID)
	if err != nil || jb.Status != "done" {
		t.Fatalf("retried job = (%+v, %v), want done after ignoring stale cancel notifications", jb, err)
	}
}
