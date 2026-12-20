package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
