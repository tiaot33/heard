package provider

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func TestOpenAICompatASRPipeEarlyError50ConsecutiveNoRaceOrLeak(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		// Immediately respond WITHOUT reading the multipart body, forcing the client's
		// io.Pipe writer goroutine to still be copying from audioFile when client.Do returns.
		if n%2 == 0 {
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"busy"}}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"bad key"}}`))
	}))
	defer srv.Close()

	asr, err := NewOpenAICompatASR(OpenAICompatASRConfig{
		BaseURL: srv.URL + "/v1",
		APIKey:  "test-key",
		Model:   "heard-local-infer",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}

	// Build a payload large enough (> 512 KiB) so bufio + io.Pipe blocks until server reads/rejects.
	payload := bytes.Repeat([]byte("OggS0123456789abcdef"), 40000)

	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	for i := range 50 {
		dir, mkErr := os.MkdirTemp("", "heard-pipe-race-*")
		if mkErr != nil {
			t.Fatalf("MkdirTemp[%d]: %v", i, mkErr)
		}
		audioPath := filepath.Join(dir, "sample.ogg")
		if wErr := os.WriteFile(audioPath, payload, 0o600); wErr != nil {
			_ = os.RemoveAll(dir)
			t.Fatalf("WriteFile[%d]: %v", i, wErr)
		}

		_, callErr := asr.Transcribe(t.Context(), ASRRequest{AudioPath: audioPath})
		// Immediately delete temp dir right after Transcribe returns — any unjoined pipe writer
		// still reading audioFile would race with Close/RemoveAll under -race.
		if rmErr := os.RemoveAll(dir); rmErr != nil {
			t.Fatalf("RemoveAll[%d]: %v", i, rmErr)
		}
		if callErr == nil {
			t.Fatalf("call[%d] expected error, got nil", i)
		}
		apiErr, ok := errors.AsType[*APIError](callErr)
		if !ok {
			t.Fatalf("call[%d] expected *APIError, got %T: %v", i, callErr, callErr)
		}
		if (i+1)%2 == 0 {
			if apiErr.StatusCode != http.StatusServiceUnavailable || apiErr.RetryAfter != 5*time.Second || !apiErr.IsBackendUnavailable() {
				t.Fatalf("call[%d] 503 mismatch: %+v", i, apiErr)
			}
		} else {
			if apiErr.StatusCode != http.StatusUnauthorized || apiErr.IsRetryable() || apiErr.IsBackendUnavailable() {
				t.Fatalf("call[%d] 401 mismatch: %+v", i, apiErr)
			}
		}
	}

	// Close idle keep-alive connections and verify no leaked pipe writer goroutines.
	srv.CloseClientConnections()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseGoroutines+4 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > baseGoroutines+4 {
		t.Fatalf("possible goroutine leak after 50 early errors: before=%d after=%d", baseGoroutines, after)
	}
}

func TestParseRetryAfterAndErrorClassification(t *testing.T) {
	if got := ParseRetryAfter(""); got != 0 {
		t.Fatalf("empty Retry-After = %v, want 0", got)
	}
	if got := ParseRetryAfter("12"); got != 12*time.Second {
		t.Fatalf("delta-seconds Retry-After = %v, want 12s", got)
	}
	if got := ParseRetryAfter("-5"); got != 0 {
		t.Fatalf("negative Retry-After = %v, want 0", got)
	}
	futureDate := time.Now().UTC().Add(30 * time.Second).Format(http.TimeFormat)
	if got := ParseRetryAfter(futureDate); got < 20*time.Second || got > 35*time.Second {
		t.Fatalf("HTTP-date Retry-After = %v, want ~30s", got)
	}
	pastDate := time.Now().UTC().Add(-10 * time.Second).Format(http.TimeFormat)
	if got := ParseRetryAfter(pastDate); got != 0 {
		t.Fatalf("past HTTP-date Retry-After = %v, want 0", got)
	}
	// Overflow protection (13-digit Unix ms & > int64) and [1s, 24h] clamping.
	if got := ParseRetryAfter("1766240000000"); got != 24*time.Hour {
		t.Fatalf("13-digit ms Retry-After = %v, want 24h clamp", got)
	}
	if got := ParseRetryAfter("999999999999999999999999999"); got != 24*time.Hour {
		t.Fatalf("huge positive Retry-After = %v, want 24h clamp", got)
	}
	if got := ParseRetryAfter("-999999999999999999999999999"); got != 0 {
		t.Fatalf("huge negative Retry-After = %v, want 0", got)
	}
	farFutureDate := time.Now().UTC().Add(72 * time.Hour).Format(http.TimeFormat)
	if got := ParseRetryAfter(farFutureDate); got != 24*time.Hour {
		t.Fatalf("far-future HTTP-date Retry-After = %v, want 24h clamp", got)
	}

	// Deepgram Retry-After propagation
	dgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "17")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"err_msg":"rate limited"}`))
	}))
	defer dgSrv.Close()

	dg, err := NewDeepgramASR(DeepgramASRConfig{
		BaseURL: dgSrv.URL,
		APIKey:  "dg-key",
		Model:   "nova-3",
	})
	if err != nil {
		t.Fatalf("NewDeepgramASR: %v", err)
	}
	audioPath := filepath.Join(t.TempDir(), "dg.ogg")
	if err := os.WriteFile(audioPath, []byte("OggS-test"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	_, err = dg.Transcribe(t.Context(), ASRRequest{AudioPath: audioPath})
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok {
		t.Fatalf("expected *APIError from deepgram, got %T: %v", err, err)
	}
	if apiErr.StatusCode != http.StatusTooManyRequests || apiErr.RetryAfter != 17*time.Second || !apiErr.IsBackendUnavailable() {
		t.Fatalf("deepgram APIError mismatch: %+v", apiErr)
	}

	for _, code := range []int{408, 429, 502, 503, 504} {
		e := &APIError{StatusCode: code}
		if !e.IsRetryable() || !e.IsBackendUnavailable() {
			t.Fatalf("status %d expected retryable + backend-unavailable", code)
		}
	}
	for _, code := range []int{400, 401, 403, 404, 413, 415, 422} {
		e := &APIError{StatusCode: code}
		if e.IsRetryable() || e.IsBackendUnavailable() {
			t.Fatalf("status %d expected permanent", code)
		}
	}
	e500 := &APIError{StatusCode: 500}
	if !e500.IsRetryable() || e500.IsBackendUnavailable() {
		t.Fatalf("status 500 expected retryable but not backend-unavailable")
	}
}

func TestOpenAIHotwordQuotingPreservesCommasAndSemicolons(t *testing.T) {
	got := FormatOpenAIHotwordPrompt("", []string{
		"CoreAudio",
		"Acme, Inc.",
		"Smith; Jones",
		"'90s",
		"`backtick`",
		"“curly”",
		"O'Reilly",
		"华为，深圳",
		`Say "Hi", Inc.`,
	})
	want := `CoreAudio, "Acme, Inc.", "Smith; Jones", "'90s", "` + "`backtick`" + `", "“curly”", "O'Reilly", "华为，深圳", "Say \"Hi\", Inc."`
	if got != want {
		t.Fatalf("FormatOpenAIHotwordPrompt:\n got: %s\nwant: %s", got, want)
	}
}

func TestLocalInferMonitorProbeTimeoutDefaults(t *testing.T) {
	monRemoteCfg := NewLocalInferMonitor(LocalInferMonitorConfig{
		URL:        "http://100.64.0.10:8090",
		Configured: true,
	})
	if monRemoteCfg.ProbeTimeout() != DefaultLocalInferRemoteProbeTimeout {
		t.Fatalf("configured remote ProbeTimeout = %v, want %v", monRemoteCfg.ProbeTimeout(), DefaultLocalInferRemoteProbeTimeout)
	}

	monLoopbackCfg := NewLocalInferMonitor(LocalInferMonitorConfig{
		URL:        "http://127.0.0.1:8090",
		Configured: true,
	})
	if monLoopbackCfg.ProbeTimeout() != DefaultLocalInferRemoteProbeTimeout {
		t.Fatalf("configured loopback ProbeTimeout = %v, want %v", monLoopbackCfg.ProbeTimeout(), DefaultLocalInferRemoteProbeTimeout)
	}

	monRemoteUnconfigured := NewLocalInferMonitor(LocalInferMonitorConfig{
		URL:        "http://100.64.0.10:8090",
		Configured: false,
	})
	if monRemoteUnconfigured.ProbeTimeout() != DefaultLocalInferRemoteProbeTimeout {
		t.Fatalf("unconfigured remote ProbeTimeout = %v, want %v", monRemoteUnconfigured.ProbeTimeout(), DefaultLocalInferRemoteProbeTimeout)
	}

	monAutoDiscover := NewLocalInferMonitor(LocalInferMonitorConfig{
		URL:        "http://127.0.0.1:8090",
		Configured: false,
	})
	if monAutoDiscover.ProbeTimeout() != DefaultLocalInferProbeTimeout {
		t.Fatalf("unconfigured loopback ProbeTimeout = %v, want %v", monAutoDiscover.ProbeTimeout(), DefaultLocalInferProbeTimeout)
	}
}

func TestLocalInferMonitorDetailsAndOnlineRecoveryEdge(t *testing.T) {
	var online atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !online.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`shutting down`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"service":"heard-local-infer",
			"status":"ok",
			"device":"metal",
			"models_loaded":true,
			"active_jobs":1,
			"queued_jobs":1,
			"max_queue_size":2,
			"voiceprint_model_id":"wespeaker_cnceleb_resnet34_lm",
			"voiceprint_dim":256
		}`))
	}))
	defer srv.Close()

	var onlineCallbacks atomic.Int32
	var mon *LocalInferMonitor
	mon = NewLocalInferMonitor(LocalInferMonitorConfig{
		URL:          srv.URL,
		Configured:   true,
		ProbeTimeout: 500 * time.Millisecond,
		OnOnline: func(_ LocalInferStatus) {
			// Verify callback runs with monitor mutex unlocked (no deadlock on Status).
			if !mon.Status().Online {
				t.Errorf("expected monitor Status().Online == true inside OnOnline callback")
			}
			onlineCallbacks.Add(1)
		},
	})

	stOff := mon.ProbeOnce(t.Context())
	if stOff.Online || stOff.LastError == "" || stOff.LastCheckedAt.IsZero() {
		t.Fatalf("expected offline status with last_error and last_checked_at, got %+v", stOff)
	}
	if onlineCallbacks.Load() != 0 {
		t.Fatalf("OnOnline should not fire while offline")
	}

	online.Store(true)
	stOn1 := mon.ProbeOnce(t.Context())
	if !stOn1.Online || !stOn1.ModelsLoaded || stOn1.Device != "metal" || stOn1.ActiveJobs != 1 || stOn1.QueuedJobs != 1 || stOn1.QueueDepth != 1 || stOn1.MaxQueueSize != 2 || stOn1.VoiceprintModelID != "wespeaker_cnceleb_resnet34_lm" || stOn1.VoiceprintDim != 256 || stOn1.LastError != "" {
		t.Fatalf("unexpected online status: %+v", stOn1)
	}
	if onlineCallbacks.Load() != 1 {
		t.Fatalf("OnOnline callbacks = %d, want 1 on Offline->Online edge", onlineCallbacks.Load())
	}

	// Repeated online probe must not refire OnOnline.
	_ = mon.ProbeOnce(t.Context())
	if onlineCallbacks.Load() != 1 {
		t.Fatalf("OnOnline callbacks = %d, want still 1 while steady online", onlineCallbacks.Load())
	}

	// Flap offline -> online -> fires second recovery callback.
	online.Store(false)
	_ = mon.ProbeOnce(t.Context())
	online.Store(true)
	_ = mon.ProbeOnce(t.Context())
	if onlineCallbacks.Load() != 2 {
		t.Fatalf("OnOnline callbacks = %d, want 2 after second recovery", onlineCallbacks.Load())
	}
}
