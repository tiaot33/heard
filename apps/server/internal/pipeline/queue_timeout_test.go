package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

func TestClassifyJobErrorDeadlineExceededOnlineVsOfflineAndDial(t *testing.T) {
	// Produce a real http.Client.Timeout error from Go's net/http stack.
	hangSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer hangSrv.Close()

	shortClient := &http.Client{Timeout: 40 * time.Millisecond}
	_, realClientTimeoutErr := shortClient.Post(hangSrv.URL+"/v1/audio/transcriptions", "application/octet-stream", nil)
	if realClientTimeoutErr == nil || !errors.Is(realClientTimeoutErr, context.DeadlineExceeded) {
		t.Fatalf("expected real http.Client timeout wrapping context.DeadlineExceeded, got %T: %v", realClientTimeoutErr, realClientTimeoutErr)
	}
	wrappedClientTimeout := fmt.Errorf("openai_compat ASR request failed: %w", realClientTimeoutErr)

	dialTimeoutErr := &url.Error{
		Op:  "Post",
		URL: "http://10.0.0.5:8090/v1/audio/transcriptions",
		Err: &net.OpError{
			Op:  "dial",
			Net: "tcp",
			Err: context.DeadlineExceeded,
		},
	}
	dnsTimeoutErr := &url.Error{
		Op:  "Post",
		URL: "http://mac.local:8090/v1/audio/transcriptions",
		Err: &net.OpError{
			Op:  "dial",
			Net: "tcp",
			Err: &net.DNSError{Err: "i/o timeout", Name: "mac.local", IsTimeout: true},
		},
	}
	connRefusedErr := &url.Error{
		Op:  "Post",
		URL: "http://127.0.0.1:1/v1/audio/transcriptions",
		Err: &net.OpError{
			Op:  "dial",
			Net: "tcp",
			Err: syscall.ECONNREFUSED,
		},
	}

	cases := []struct {
		name          string
		err           error
		backendOnline bool
		want          jobErrorClass
	}{
		{
			name:          "real_http_client_timeout_backend_online",
			err:           wrappedClientTimeout,
			backendOnline: true,
			want:          jobErrorRetryable,
		},
		{
			name:          "real_http_client_timeout_backend_offline",
			err:           wrappedClientTimeout,
			backendOnline: false,
			want:          jobErrorComputeUnavailable,
		},
		{
			name:          "bare_deadline_exceeded_backend_online",
			err:           context.DeadlineExceeded,
			backendOnline: true,
			want:          jobErrorRetryable,
		},
		{
			name:          "bare_deadline_exceeded_backend_offline",
			err:           context.DeadlineExceeded,
			backendOnline: false,
			want:          jobErrorComputeUnavailable,
		},
		{
			name:          "dial_timeout_still_unavailable_even_if_probe_online",
			err:           dialTimeoutErr,
			backendOnline: true,
			want:          jobErrorComputeUnavailable,
		},
		{
			name:          "dns_timeout_still_unavailable_even_if_probe_online",
			err:           dnsTimeoutErr,
			backendOnline: true,
			want:          jobErrorComputeUnavailable,
		},
		{
			name:          "conn_refused_always_unavailable",
			err:           connRefusedErr,
			backendOnline: true,
			want:          jobErrorComputeUnavailable,
		},
		{
			name:          "eof_always_unavailable",
			err:           fmt.Errorf("read response: %w", io.ErrUnexpectedEOF),
			backendOnline: true,
			want:          jobErrorComputeUnavailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := classifyJobErrorForBackend(tc.err, tc.backendOnline)
			if got != tc.want {
				t.Fatalf("classifyJobErrorForBackend(%v, online=%v) = %v, want %v", tc.err, tc.backendOnline, got, tc.want)
			}
		})
	}
}

func ingestMonoJobAt(t *testing.T, store *db.Store, dataDir, title, startedAt, jobCreatedAt string, freqHz float64) ingest.Result {
	t.Helper()
	ctx := t.Context()
	svc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	wavPath := filepath.Join(t.TempDir(), fmt.Sprintf("audio-%.0f.wav", freqHz))
	synthesizeMonoToneWAV(t, wavPath, 16000, 1.0, freqHz)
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
		SourceType:    "offline_bean",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     startedAt,
		DurationMs:    new(int64(1000)),
		SHA256:        hex.EncodeToString(sum[:]),
		TitleHint:     title,
	}, filepath.Base(wavPath), f)
	if err != nil {
		t.Fatalf("IngestStream(%s): %v", title, err)
	}
	if jobCreatedAt != "" {
		if _, err := store.Writer().ExecContext(ctx, `
			UPDATE jobs SET created_at = ?, updated_at = ? WHERE id = ?
		`, jobCreatedAt, jobCreatedAt, res.JobID); err != nil {
			t.Fatalf("normalize job created_at: %v", err)
		}
	}
	return res
}

func TestWorkerPoisonTimeoutsDoNotStarveShortJobsAndConvergeToFailed(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	// Seed 2 poison jobs followed by 3 normal short jobs sharing the exact same created_at
	// (simulating a single slice batch with ascending UUIDv7 IDs).
	batchCreated := db.FormatTimestamp(time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))
	p1 := ingestMonoJobAt(t, store, dataDir, "poison-1", "2026-12-18T12:00:00Z", batchCreated, 300)
	p2 := ingestMonoJobAt(t, store, dataDir, "poison-2", "2026-12-18T12:10:00Z", batchCreated, 360)
	s1 := ingestMonoJobAt(t, store, dataDir, "short-1", "2026-12-18T13:00:00Z", batchCreated, 440)
	s2 := ingestMonoJobAt(t, store, dataDir, "short-2", "2026-12-18T13:10:00Z", batchCreated, 520)
	s3 := ingestMonoJobAt(t, store, dataDir, "short-3", "2026-12-18T13:20:00Z", batchCreated, 600)

	poisonJobs := map[string]bool{p1.JobID: true, p2.JobID: true}
	var (
		mu              sync.Mutex
		processingOrder []string
		poisonTimeouts  int
	)

	// Mock local-infer server: /healthz stays 200 OK while poison jobs hang past asr.timeout.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"service":"heard-local-infer","status":"ok","models_loaded":true}`))
		case "/v1/audio/transcriptions":
			_, _ = io.Copy(io.Discard, r.Body)
			var curJobID string
			if err := store.Reader().QueryRowContext(context.Background(), `SELECT id FROM jobs WHERE status = 'processing' LIMIT 1`).Scan(&curJobID); err != nil {
				http.Error(w, "no processing job", http.StatusInternalServerError)
				return
			}
			mu.Lock()
			processingOrder = append(processingOrder, curJobID)
			mu.Unlock()

			if poisonJobs[curJobID] {
				mu.Lock()
				poisonTimeouts++
				mu.Unlock()
				// Block until the real http.Client.Timeout cancels this request.
				<-r.Context().Done()
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"短录音正常转写完成","segments":[{"start":0.0,"end":0.9,"speaker":"spk_0","text":"短录音正常转写完成"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mon := provider.NewLocalInferMonitor(provider.LocalInferMonitorConfig{
		URL:          srv.URL,
		Configured:   true,
		ProbeTimeout: 500 * time.Millisecond,
	})
	if st := mon.ProbeOnce(ctx); !st.Active || !st.Online {
		t.Fatalf("expected monitor active+online, got %+v", st)
	}

	asr, err := provider.NewOpenAICompatASR(provider.OpenAICompatASRConfig{
		BaseURL:          srv.URL + "/v1",
		AllowEmptyAPIKey: true,
		Model:            "heard-local-infer",
		AlwaysDiarize:    true,
		Timeout:          120 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC)
	)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	worker, err := NewWorker(WorkerConfig{
		Store:              store,
		DataDir:            dataDir,
		ASR:                asr,
		ASRReady:           mon.IsOnline,
		SerializeDualTrack: true,
		BaseBackoff:        5 * time.Second,
		MaxBackoff:         20 * time.Second,
		ComputeBaseBackoff: 5 * time.Second,
		ComputeMaxBackoff:  20 * time.Second,
		Now:                getNow,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	// Simulate the production timing regime where timeout > backoff (each step advances 25m
	// so previously failed poison jobs are always past backoff before the next claim).
	const maxSteps = 20
	processedCount := 0
	for step := range maxSteps {
		processed, procErr := worker.ProcessNext(ctx)
		if !processed {
			if procErr != nil {
				t.Fatalf("step %d returned (false, %v)", step, procErr)
			}
			break
		}
		processedCount++
		if procErr != nil && !errors.Is(procErr, context.DeadlineExceeded) {
			t.Fatalf("step %d unexpected error (want context.DeadlineExceeded): %v", step, procErr)
		}
		advance(25 * time.Minute)
	}

	// Exact bounded count: 3 short jobs (1 each) + 2 poison jobs (3 attempts each) = 9.
	mu.Lock()
	gotOrder := slices.Clone(processingOrder)
	gotPoisonTimeouts := poisonTimeouts
	mu.Unlock()

	if processedCount != 9 {
		t.Fatalf("processedCount = %d, want 9 (possible infinite loop or wrong retry count); order=%v", processedCount, gotOrder)
	}
	if gotPoisonTimeouts != 6 {
		t.Fatalf("poisonTimeouts = %d, want 6 (2 poison jobs x 3 attempts)", gotPoisonTimeouts)
	}

	// Verify anti-starvation: after p1 and p2 each fail attempt 1, all 3 fresh short jobs
	// MUST run and complete BEFORE either poison job gets attempt 2.
	wantOrder := []string{
		p1.JobID, p2.JobID,
		s1.JobID, s2.JobID, s3.JobID,
		p1.JobID, p2.JobID,
		p1.JobID, p2.JobID,
	}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("processingOrder = %v, want %v", gotOrder, wantOrder)
	}

	for _, res := range []ingest.Result{s1, s2, s3} {
		jb, err := store.GetJob(ctx, res.JobID)
		if err != nil || jb.Status != "done" {
			t.Fatalf("short job %s = (%+v, %v), want done", res.JobID, jb, err)
		}
		sess, err := store.GetSession(ctx, res.SessionID)
		if err != nil || sess.Status != "done" {
			t.Fatalf("short session %s = (%+v, %v), want done", res.SessionID, sess, err)
		}
	}
	for _, res := range []ingest.Result{p1, p2} {
		jb, err := store.GetJob(ctx, res.JobID)
		if err != nil || jb.Status != "failed" || jb.Attempts != 3 {
			t.Fatalf("poison job %s = (%+v, %v), want status=failed attempts=3", res.JobID, jb, err)
		}
		sess, err := store.GetSession(ctx, res.SessionID)
		if err != nil || sess.Status != "failed" {
			t.Fatalf("poison session %s = (%+v, %v), want failed", res.SessionID, sess, err)
		}
	}
}

func TestWorkerDeadlineExceededWhileNodeOfflineDefersWithoutBurningAttempts(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ing := ingestMonoJobAt(t, store, dataDir, "node-sleep-mid-request", "2026-12-18T15:00:00Z", "", 440)

	var (
		nodeOnline atomic.Bool
		asrAttempt atomic.Int32
	)
	nodeOnline.Store(true)

	inFlightCh := make(chan struct{}, 1)
	offlineProbedCh := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			if !nodeOnline.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"service":"heard-local-infer","status":"ok","models_loaded":true}`))
		case "/v1/audio/transcriptions":
			_, _ = io.Copy(io.Discard, r.Body)
			if asrAttempt.Add(1) == 1 {
				// Simulate node going to sleep mid-inference: notify test so monitor marks
				// it offline, then let the in-flight HTTP request hit Client.Timeout.
				select {
				case inFlightCh <- struct{}{}:
				default:
				}
				<-offlineProbedCh
				<-r.Context().Done()
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"节点唤醒后恢复成功","segments":[{"start":0.0,"end":0.9,"speaker":"spk_0","text":"节点唤醒后恢复成功"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mon := provider.NewLocalInferMonitor(provider.LocalInferMonitorConfig{
		URL:          srv.URL,
		Configured:   true,
		ProbeTimeout: 500 * time.Millisecond,
	})
	if st := mon.ProbeOnce(ctx); !st.Active || !st.Online {
		t.Fatalf("expected initial monitor online, got %+v", st)
	}

	asr, err := provider.NewOpenAICompatASR(provider.OpenAICompatASRConfig{
		BaseURL:          srv.URL + "/v1",
		AllowEmptyAPIKey: true,
		Model:            "heard-local-infer",
		AlwaysDiarize:    true,
		Timeout:          350 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}

	now := time.Date(2026, 12, 18, 16, 0, 0, 0, time.UTC)
	worker, err := NewWorker(WorkerConfig{
		Store:              store,
		DataDir:            dataDir,
		ASR:                asr,
		ASRReady:           mon.IsOnline,
		ComputeBaseBackoff: 30 * time.Second,
		ComputeMaxBackoff:  5 * time.Minute,
		Now:                func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	mon.SetOnOnline(func(_ provider.LocalInferStatus) {
		_, _ = store.WakeDeferredJobs(ctx, now.Add(time.Second))
		worker.Wake()
	})

	// While request 1 is in flight, flip the node offline and probe /healthz so monitor marks it offline
	// before Client.Timeout fires.
	var probeWG sync.WaitGroup
	probeWG.Go(func() {
		defer close(offlineProbedCh)
		select {
		case <-inFlightCh:
			nodeOnline.Store(false)
			mon.ProbeOnce(ctx)
		case <-ctx.Done():
		}
	})

	processed, err := worker.ProcessNext(ctx)
	probeWG.Wait()
	if !processed || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first ProcessNext = (%v, %v), want (true, context.DeadlineExceeded)", processed, err)
	}

	// Job MUST be deferred without burning attempts.
	jb, err := store.GetJob(ctx, ing.JobID)
	if err != nil {
		t.Fatalf("GetJob after offline timeout: %v", err)
	}
	if jb.Status != "queued" || jb.Attempts != 0 {
		t.Fatalf("expected queued with 0 burned attempts when node went offline, got %+v", jb)
	}
	var deferCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT defer_count FROM jobs WHERE id = ?`, ing.JobID).Scan(&deferCount); err != nil {
		t.Fatalf("query defer_count: %v", err)
	}
	if deferCount != 1 {
		t.Fatalf("defer_count = %d, want 1", deferCount)
	}

	// While node stays offline, worker must not claim the job.
	if processed, err := worker.ProcessNext(ctx); err != nil || processed {
		t.Fatalf("offline ProcessNext = (%v, %v), want (false, nil)", processed, err)
	}

	// Bring node back online: OnOnline wakes deferred jobs immediately (even before backoff expires).
	nodeOnline.Store(true)
	if st := mon.ProbeOnce(ctx); !st.Online {
		t.Fatalf("expected monitor online after recovery, got %+v", st)
	}
	now = now.Add(2 * time.Second)

	processed, err = worker.ProcessNext(ctx)
	if err != nil || !processed {
		t.Fatalf("recovered ProcessNext = (%v, %v), want (true, nil)", processed, err)
	}
	jbDone, err := store.GetJob(ctx, ing.JobID)
	if err != nil || jbDone.Status != "done" || jbDone.Attempts != 1 {
		t.Fatalf("expected done with attempts=1 after recovery, got (%+v, %v)", jbDone, err)
	}
}

func TestWorkerProxyConnectDialTimeoutDefersWithoutBurningAttempts(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ing := ingestMonoJobAt(t, store, dataDir, "proxy-dial-timeout", "2026-12-18T17:00:00Z", "", 440)

	// Real http.Transport configured with an HTTP proxy whose TCP dial times out with
	// context.DeadlineExceeded; Go's net/http wraps the dial OpError inside an outer
	// *net.OpError{Op: "proxyconnect"}.
	proxyURL, err := url.Parse("http://127.0.0.1:7890")
	if err != nil {
		t.Fatalf("parse proxy url: %v", err)
	}
	var dialFail atomic.Bool
	dialFail.Store(true)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"代理恢复后成功转写","segments":[{"start":0.0,"end":0.9,"speaker":"spk_0","text":"代理恢复后成功转写"}]}`))
	}))
	defer upstream.Close()
	upstreamAddr := strings.TrimPrefix(upstream.URL, "http://")

	tr := &http.Transport{
		Proxy: func(req *http.Request) (*url.URL, error) {
			if dialFail.Load() {
				return proxyURL, nil
			}
			return nil, nil
		},
		DialContext: func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			if dialFail.Load() {
				return nil, &net.OpError{
					Op:  "dial",
					Net: network,
					Err: context.DeadlineExceeded,
				}
			}
			var d net.Dialer
			return d.DialContext(dialCtx, network, upstreamAddr)
		},
	}
	defer tr.CloseIdleConnections()

	asr, err := provider.NewOpenAICompatASR(provider.OpenAICompatASRConfig{
		BaseURL:    upstream.URL + "/v1",
		APIKey:     "test-cloud-key",
		Model:      "whisper-1",
		HTTPClient: &http.Client{Transport: tr, Timeout: 5 * time.Second},
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}

	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	worker, err := NewWorker(WorkerConfig{
		Store:              store,
		DataDir:            dataDir,
		ASR:                asr,
		ASRReady:           nil, // cloud ASR has no readiness monitor -> backendOnline is true
		ComputeBaseBackoff: 10 * time.Second,
		ComputeMaxBackoff:  5 * time.Minute,
		Now:                func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	// Run 4 consecutive proxy dial timeouts (exceeding max_attempts=3): must defer without burning attempts.
	for round := 1; round <= 4; round++ {
		processed, procErr := worker.ProcessNext(ctx)
		if !processed || procErr == nil {
			t.Fatalf("round %d ProcessNext = (%v, %v), want (true, error)", round, processed, procErr)
		}
		if round == 1 {
			opErr, ok := errors.AsType[*net.OpError](procErr)
			if !ok || opErr.Op != "proxyconnect" {
				t.Fatalf("expected outer *net.OpError{Op: proxyconnect}, got %T: %v", procErr, procErr)
			}
			if !errors.Is(procErr, context.DeadlineExceeded) {
				t.Fatalf("expected wrapped context.DeadlineExceeded, got %v", procErr)
			}
		}

		jb, err := store.GetJob(ctx, ing.JobID)
		if err != nil {
			t.Fatalf("round %d GetJob: %v", round, err)
		}
		if jb.Status != "queued" || jb.Attempts != 0 {
			t.Fatalf("round %d: expected queued with 0 burned attempts, got %+v", round, jb)
		}
		var deferCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT defer_count FROM jobs WHERE id = ?`, ing.JobID).Scan(&deferCount); err != nil {
			t.Fatalf("round %d query defer_count: %v", round, err)
		}
		if deferCount != round {
			t.Fatalf("round %d defer_count = %d, want %d", round, deferCount, round)
		}
		now = now.Add(6 * time.Minute)
	}

	// Once proxy recovers, the deferred job finishes automatically.
	dialFail.Store(false)
	processed, err := worker.ProcessNext(ctx)
	if err != nil || !processed {
		t.Fatalf("recovery ProcessNext = (%v, %v), want (true, nil)", processed, err)
	}
	jbDone, err := store.GetJob(ctx, ing.JobID)
	if err != nil || jbDone.Status != "done" || jbDone.Attempts != 1 {
		t.Fatalf("expected done with attempts=1 after proxy recovery, got (%+v, %v)", jbDone, err)
	}
}
