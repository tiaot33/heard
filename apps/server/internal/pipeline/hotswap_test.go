package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

type blockingASRProvider struct {
	name      string
	startedCh chan struct{}
	releaseCh chan struct{}
	once      sync.Once
}

func (a *blockingASRProvider) Transcribe(ctx context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
	if a.startedCh != nil {
		a.once.Do(func() { close(a.startedCh) })
	}
	if a.releaseCh != nil {
		select {
		case <-a.releaseCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return []provider.ASRSegment{
		{StartMs: 0, EndMs: 2000, Speaker: "spk_0", Text: "今天我们在架构评审会上确认了来自 " + a.name + " 的最新转写流水线与热切换方案。"},
	}, nil
}

type stubCorrector struct {
	mu           sync.Mutex
	sawAudio     bool
	replaceTo    string
	replaceFrom  string
}

func (c *stubCorrector) CorrectTranscript(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
	c.mu.Lock()
	if len(req.AudioData) > 0 {
		c.sawAudio = true
	}
	from, to := c.replaceFrom, c.replaceTo
	c.mu.Unlock()
	if from == "" || to == "" || len(req.Window) == 0 {
		return provider.CorrectTranscriptResult{}, nil
	}
	return provider.CorrectTranscriptResult{
		Edits: []provider.CorrectionEdit{{Seq: req.Window[0].Seq, From: from, To: to}},
	}, nil
}

func TestWorkerConcurrentHotSwapSafetyAndMetadata(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Create two small silent/minimal Ogg-free WAV fixtures via existing helper.
	archiveDir := filepath.Join(dataDir, "archive", "2026", "12")
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	wav1 := filepath.Join(archiveDir, "job1.ogg")
	wav2 := filepath.Join(archiveDir, "job2.ogg")
	// Write tiny OggS header so mono_mixed ogg_opus passthrough triggers without ffmpeg.
	oggStub := append([]byte("OggS"), make([]byte, 128)...)
	for _, p := range []string{wav1, wav2} {
		if err := os.WriteFile(p, oggStub, 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	seedJob := func(sessID, assetID, jobID, relPath, sha string) {
		t.Helper()
		ts := "2026-12-27T01:00:00Z"
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES (?, ?, 'manual_import', ?, ?, 2000, ?, 'queued', ?, ?)
		`, sessID, sessID, ts, ts, assetID, ts, ts); err != nil {
			t.Fatalf("seed session %s: %v", sessID, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES (?, ?, 0, 1, 'primary', 'manual_import', 'mono_mixed', 'ogg_opus', ?, ?, 2000, ?, 132, ?, '{}', ?)
		`, assetID, sessID, ts, ts, sha, relPath, ts); err != nil {
			t.Fatalf("seed asset %s: %v", assetID, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
			VALUES (?, ?, ?, 'transcribe', 'queued', 'queued', 0, 3, ?, ?)
		`, jobID, sessID, assetID, ts, ts); err != nil {
			t.Fatalf("seed job %s: %v", jobID, err)
		}
	}

	seedJob("sess-swap-1", "asset-swap-1", "job-swap-1", "archive/2026/12/job1.ogg", "sha-swap-1")

	asr1 := &blockingASRProvider{
		name:      "ASR-OLD",
		startedCh: make(chan struct{}),
		releaseCh: make(chan struct{}),
	}
	asr2 := &blockingASRProvider{name: "ASR-NEW"}
	corr2 := &stubCorrector{replaceFrom: "ASR-NEW", replaceTo: "SeedASR2"}

	worker, err := NewWorker(WorkerConfig{
		Store:           store,
		DataDir:         dataDir,
		AllowIdle:       true,
		ASRProviderName: "local_infer",
		ASR:             asr1,
		Workers:         1,
		PollInterval:    20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	// Start job 1 in background so it blocks mid-flight inside asr1.Transcribe.
	var job1Err error
	var wg sync.WaitGroup
	wg.Go(func() {
		_, job1Err = worker.ProcessNext(ctx)
	})

	<-asr1.startedCh

	// While job 1 is in flight, concurrently hammer SwapRuntime and switch to asr2 + corr2.
	var swapWg sync.WaitGroup
	for range 8 {
		swapWg.Go(func() {
			worker.SwapRuntime(RuntimeProviders{
				ASRProviderName:         "seed_asr",
				ASR:                     asr2,
				Corrector:               corr2,
				CorrectionAudioGrounded: false,
				CorrectionAudioMode:     "auto",
			})
		})
	}
	swapWg.Wait()

	// Release job 1 and verify it completes cleanly with asr1's captured snapshot.
	close(asr1.releaseCh)
	wg.Wait()
	if job1Err != nil {
		t.Fatalf("job 1 failed: %v", job1Err)
	}

	sess1, err := store.GetSession(ctx, "sess-swap-1")
	if err != nil {
		t.Fatalf("GetSession 1: %v", err)
	}
	if sess1.Status != "done" || sess1.ASRProvider != "local_infer" {
		t.Fatalf("sess1 = status:%q asr_provider:%q, want (done, local_infer)", sess1.Status, sess1.ASRProvider)
	}
	segs1, err := store.ListTranscriptSegments(ctx, "sess-swap-1")
	if err != nil || len(segs1) != 1 || segs1[0].Text != "今天我们在架构评审会上确认了来自 ASR-OLD 的最新转写流水线与热切换方案。" {
		t.Fatalf("segs1 mismatch: err=%v segs=%+v", err, segs1)
	}

	// Enqueue job 2 after swap: it must immediately use asr2 + corr2 without restart.
	seedJob("sess-swap-2", "asset-swap-2", "job-swap-2", "archive/2026/12/job2.ogg", "sha-swap-2")
	processed, err := worker.ProcessNext(ctx)
	if err != nil || !processed {
		t.Fatalf("job 2 ProcessNext = (%v, %v), want (true, nil)", processed, err)
	}

	sess2, err := store.GetSession(ctx, "sess-swap-2")
	if err != nil {
		t.Fatalf("GetSession 2: %v", err)
	}
	if sess2.Status != "done" || sess2.ASRProvider != "seed_asr" || sess2.CorrectionMode != "text" {
		t.Fatalf("sess2 = status:%q asr_provider:%q corr_mode:%q, want (done, seed_asr, text)",
			sess2.Status, sess2.ASRProvider, sess2.CorrectionMode)
	}
	segs2, err := store.ListTranscriptSegments(ctx, "sess-swap-2")
	if err != nil || len(segs2) != 1 || segs2[0].CorrectedText != "今天我们在架构评审会上确认了来自 SeedASR2 的最新转写流水线与热切换方案。" {
		t.Fatalf("segs2 mismatch: err=%v segs=%+v", err, segs2)
	}

	// Verify swapping to disabled/idle prevents claiming transcribe jobs.
	worker.SwapRuntime(RuntimeProviders{SliceOnly: true})
	seedJob("sess-swap-3", "asset-swap-3", "job-swap-3", "archive/2026/12/job2.ogg", "sha-swap-3")
	processed, err = worker.ProcessNext(ctx)
	if err != nil || processed {
		t.Fatalf("idle worker should not claim transcribe job: processed=%v err=%v", processed, err)
	}
}
