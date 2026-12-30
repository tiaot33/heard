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
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

func TestWorkerGatesTranscribeClaimingOnLocalInferOnline(t *testing.T) {
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "离线门控测试", nil)

	var liOnline atomic.Bool
	liOnline.Store(true)
	healthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !liOnline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"service":"heard-local-infer","status":"ok"}`))
	}))
	defer healthSrv.Close()

	mon := provider.NewLocalInferMonitor(provider.LocalInferMonitorConfig{
		URL:          healthSrv.URL,
		Configured:   false,
		ProbeTimeout: 200 * time.Millisecond,
	})
	if st := mon.ProbeOnce(ctx); !st.Active || !st.Online {
		t.Fatalf("expected initial probe active+online, got %+v", st)
	}

	var asrCalls atomic.Int32
	worker, err := NewWorker(WorkerConfig{
		Store:    store,
		DataDir:  dataDir,
		ASRReady: mon.IsOnline,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			asrCalls.Add(1)
			return []provider.ASRSegment{{StartMs: 0, EndMs: 1500, Speaker: "spk_0", Text: "本地推理恢复后成功转写"}}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	// 1. Online -> first job is claimed and finishes.
	processed, err := worker.ProcessNext(ctx)
	if err != nil || !processed {
		t.Fatalf("first ProcessNext = (%v, %v), want (true, nil)", processed, err)
	}
	j1, err := store.GetJob(ctx, ing.JobID)
	if err != nil || j1.Status != "done" {
		t.Fatalf("job1 = (%+v, %v), want done", j1, err)
	}

	// 2. Take local-infer offline -> monitor stays Active (discovered) but Online flips false.
	liOnline.Store(false)
	stOff := mon.ProbeOnce(ctx)
	if !stOff.Active || stOff.Online {
		t.Fatalf("expected active+offline after stop, got %+v", stOff)
	}

	// Enqueue second audio session while offline.
	ing2 := ingestDistinctMonoAudio(t, store, dataDir, "离线期间入库", "2026-12-12T12:00:00Z")
	callsBefore := asrCalls.Load()
	for range 3 {
		processed, err = worker.ProcessNext(ctx)
		if err != nil || processed {
			t.Fatalf("offline ProcessNext = (%v, %v), want (false, nil)", processed, err)
		}
	}
	if asrCalls.Load() != callsBefore {
		t.Fatalf("ASR was called while local_infer offline: before=%d after=%d", callsBefore, asrCalls.Load())
	}
	j2, err := store.GetJob(ctx, ing2.JobID)
	if err != nil || j2.Status != "queued" || j2.Attempts != 0 {
		t.Fatalf("expected queued job2 with 0 attempts while offline, got (%+v, %v)", j2, err)
	}

	// 3. Bring local-infer back online -> worker resumes claiming and completes job2.
	liOnline.Store(true)
	if stOn := mon.ProbeOnce(ctx); !stOn.Active || !stOn.Online {
		t.Fatalf("expected active+online after restart, got %+v", stOn)
	}
	processed, err = worker.ProcessNext(ctx)
	if err != nil || !processed {
		t.Fatalf("recovered ProcessNext = (%v, %v), want (true, nil)", processed, err)
	}
	j2Done, err := store.GetJob(ctx, ing2.JobID)
	if err != nil || j2Done.Status != "done" {
		t.Fatalf("expected job2 done after recovery, got (%+v, %v)", j2Done, err)
	}
}

func ingestDistinctMonoAudio(t *testing.T, store *db.Store, dataDir, titleHint, startedAt string) ingest.Result {
	t.Helper()
	ctx := t.Context()
	svc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	wavPath := filepath.Join(t.TempDir(), "second.wav")
	synthesizeMonoToneWAV(t, wavPath, 16000, 1.0, 520)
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
	res, err := svc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "manual_import",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     startedAt,
		DurationMs:    new(int64(1000)),
		SHA256:        hex.EncodeToString(sum[:]),
		TitleHint:     titleHint,
	}, "second.wav", f)
	if err != nil {
		t.Fatalf("IngestStream: %v", err)
	}
	return res
}

func TestWorkerPauseAbortsInFlightLocalInferWithoutBurningAttemptsAndSlicesContinue(t *testing.T) {
	ctx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()

	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	baseTime := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	j1 := ingestMonoJobAt(t, store, dataDir, "mlx-inflight-pause", "2026-12-30T08:00:00Z", db.FormatTimestamp(baseTime), 440)

	var (
		paused        atomic.Bool
		allowFinish   atomic.Bool
		inFlightCh    = make(chan struct{})
		startOnce     sync.Once
		abortedConnCh = make(chan struct{})
		abortOnce     sync.Once
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		if !allowFinish.Load() {
			startOnce.Do(func() { close(inFlightCh) })
			<-r.Context().Done()
			abortOnce.Do(func() { close(abortedConnCh) })
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"恢复后正常转写","segments":[{"start":0.0,"end":0.9,"speaker":"spk_0","text":"恢复后正常转写"}]}`))
	}))
	defer srv.Close()

	asr, err := provider.NewOpenAICompatASR(provider.OpenAICompatASRConfig{
		ProviderName:     "local_infer",
		BaseURL:          srv.URL + "/v1",
		AllowEmptyAPIKey: true,
		Model:            "heard-local-infer",
		Timeout:          30 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}

	vad := &staticSpeechVAD{}
	worker, err := NewWorker(WorkerConfig{
		Store:           store,
		DataDir:         dataDir,
		ASRProviderName: "local_infer",
		ASR:             asr,
		ASRReady:        func() bool { return !paused.Load() },
		VADDetector:     vad,
		Workers:         1,
		LeaseTTL:        5 * time.Minute,
		PollInterval:    5 * time.Second,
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
		t.Fatalf("timed out waiting for j1 to enter local_infer HTTP request")
	}

	// Pause + abort_in_flight: flip pause gate first, then abort in-flight local_infer jobs.
	paused.Store(true)
	aborted, err := worker.AbortLocalInferTranscribeJobs(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("AbortLocalInferTranscribeJobs: %v", err)
	}
	if aborted != 1 {
		t.Fatalf("aborted = %d, want 1", aborted)
	}

	select {
	case <-abortedConnCh:
	case <-time.After(time.Second):
		t.Fatalf("expected downstream HTTP connection to heard-local-infer to disconnect immediately")
	}

	// Idempotent second call while already paused returns 0.
	aborted2, err := worker.AbortLocalInferTranscribeJobs(ctx, time.Now().UTC())
	if err != nil || aborted2 != 0 {
		t.Fatalf("second AbortLocalInferTranscribeJobs = (%d, %v), want (0, nil)", aborted2, err)
	}

	// Verify job 1 returned cleanly to queued with attempts == 0 (never failed, never burned an attempt).
	jb1, err := store.GetJob(ctx, j1.JobID)
	if err != nil {
		t.Fatalf("GetJob j1: %v", err)
	}
	if jb1.Status != "queued" || jb1.Stage != "queued" || jb1.Attempts != 0 || jb1.LeaseToken != "" || jb1.LeaseUntil != "" {
		t.Fatalf("j1 after pause abort = %+v, want status=queued stage=queued attempts=0 empty lease", jb1)
	}
	sess1, err := store.GetSession(ctx, j1.SessionID)
	if err != nil || sess1.Status != "queued" {
		t.Fatalf("sess1 after pause abort = (%+v, %v), want status=queued", sess1, err)
	}

	// While paused, server-local VAD slice jobs MUST still execute unaffected while transcribe jobs stay queued.
	archiveFull := filepath.Join(dataDir, "archive", "2026", "12", "paused-slice.wav")
	if err := os.MkdirAll(filepath.Dir(archiveFull), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	synthesizeMonoToneWAV(t, archiveFull, 16000, 1.0, 440)
	rawBytes, err := os.ReadFile(archiveFull)
	if err != nil {
		t.Fatalf("read slice wav: %v", err)
	}
	sum := sha256.Sum256(rawBytes)
	ts := "2026-12-30T08:01:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO raw_recordings (
			id, sha256, storage_path, byte_size, original_filename, source_type, channel_layout, codec,
			started_at, ended_at, duration_ms, meta_json, status, created_at, updated_at
		) VALUES (
			'raw-paused-1', ?, 'archive/2026/12/paused-slice.wav', ?, 'paused-slice.wav', 'offline_bean', 'mono_mixed', 'wav',
			?, ?, 1000, '{}', 'queued', ?, ?
		)
	`, hex.EncodeToString(sum[:]), len(rawBytes), ts, ts, ts, ts); err != nil {
		t.Fatalf("seed raw_recording: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, raw_recording_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
		VALUES ('j-slice-while-paused', NULL, NULL, 'raw-paused-1', 'slice', 'queued', 'queued', 0, 3, ?, ?)
	`, ts, ts); err != nil {
		t.Fatalf("seed slice job: %v", err)
	}
	worker.Wake()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sj, err := store.GetJob(ctx, "j-slice-while-paused")
		if err == nil && sj.Status == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	sj, err := store.GetJob(ctx, "j-slice-while-paused")
	if err != nil || sj.Status != "done" {
		t.Fatalf("slice job while local_infer paused = (%+v, %v), want done", sj, err)
	}
	// j1 and the newly sliced episode's transcribe job MUST both remain queued with attempts == 0!
	jb1StillQueued, err := store.GetJob(ctx, j1.JobID)
	if err != nil || jb1StillQueued.Status != "queued" || jb1StillQueued.Attempts != 0 {
		t.Fatalf("j1 while paused = (%+v, %v), want queued with attempts=0", jb1StillQueued, err)
	}

	// Resume -> wake worker -> both transcribe jobs complete cleanly.
	allowFinish.Store(true)
	paused.Store(false)
	worker.Wake()

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		jb1After, err := store.GetJob(ctx, j1.JobID)
		if err == nil && jb1After.Status == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	jb1After, err := store.GetJob(ctx, j1.JobID)
	if err != nil || jb1After.Status != "done" || jb1After.Attempts != 1 {
		t.Fatalf("j1 after resume = (%+v, %v), want done with attempts=1", jb1After, err)
	}
}

type staticSpeechVAD struct{}

func (staticSpeechVAD) DetectSpeech(_ context.Context, _ string, _ int64) ([]SpeechSegment, error) {
	return []SpeechSegment{{StartMs: 0, EndMs: 900}}, nil
}
