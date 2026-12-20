package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestProbeLocalInferHealthValidatesServiceIdentity(t *testing.T) {
	// 1. Unrelated service returning 200 {"status":"ok"} must be rejected.
	unrelated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","service":"some-other-app"}`))
	}))
	defer unrelated.Close()

	if _, ok := ProbeLocalInferHealth(t.Context(), unrelated.URL, nil); ok {
		t.Fatal("expected ProbeLocalInferHealth to reject unrelated service")
	}

	// 2. Genuine heard-local-infer service is accepted with voiceprint_model_id.
	genuine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"service":"heard-local-infer","status":"ok","device":"metal","models_loaded":true,"voiceprint_model_id":"wespeaker-cnceleb-resnet34-lm-v1"}`))
	}))
	defer genuine.Close()

	h, ok := ProbeLocalInferHealth(t.Context(), genuine.URL+"/v1/", nil)
	if !ok {
		t.Fatal("expected ProbeLocalInferHealth to accept heard-local-infer")
	}
	if h.Service != LocalInferServiceIdentity || !h.ModelsLoaded || h.VoiceprintModelID != "wespeaker-cnceleb-resnet34-lm-v1" {
		t.Fatalf("unexpected health payload: %+v", h)
	}
}

func TestLocalInferMonitorLateStartDiscoveryAndReconnect(t *testing.T) {
	var online atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !online.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"service":"heard-local-infer","status":"ok","voiceprint_model_id":"wespeaker-v1"}`))
	}))
	defer srv.Close()

	mon := NewLocalInferMonitor(LocalInferMonitorConfig{
		URL:          srv.URL,
		Configured:   false,
		ProbeTimeout: 100 * time.Millisecond,
		PollInterval: 20 * time.Millisecond,
	})

	// Initially offline -> neither active nor online.
	st := mon.ProbeOnce(t.Context())
	if st.Active || st.Online {
		t.Fatalf("expected inactive/offline before startup, got %+v", st)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go mon.Run(ctx)

	// Bring local-infer online -> background discovery marks it active & online.
	online.Store(true)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if st := mon.Status(); st.Active && st.Online && st.VoiceprintModelID == "wespeaker-v1" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if st := mon.Status(); !st.Active || !st.Online {
		t.Fatalf("expected late-start discovery active+online, got %+v", st)
	}

	// Stop local-infer -> stays active (discovered) but online flips false.
	online.Store(false)
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if st := mon.Status(); st.Active && !st.Online {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if st := mon.Status(); !st.Active || st.Online {
		t.Fatalf("expected active+offline after stop, got %+v", st)
	}
}

func TestOpenAICompatASRAllowEmptyKeyAndAlwaysDiarizeAndTimeout(t *testing.T) {
	var gotAuth, gotFormat, gotModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotFormat = r.FormValue("response_format")
		gotModel = r.FormValue("model")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"hello","segments":[{"start":0,"end":1,"speaker":"spk_0","text":"hello"}]}`))
	}))
	defer srv.Close()

	audioPath := filepath.Join(t.TempDir(), "sample.ogg")
	if err := os.WriteFile(audioPath, []byte("OggS-test"), 0o600); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	asr, err := NewOpenAICompatASR(OpenAICompatASRConfig{
		BaseURL:          srv.URL + "/v1",
		APIKey:           "",
		AllowEmptyAPIKey: true,
		Model:            "heard-local-infer",
		AlwaysDiarize:    true,
		Timeout:          45 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}
	if asr.client.Timeout != 45*time.Second {
		t.Fatalf("client.Timeout = %v, want 45s", asr.client.Timeout)
	}

	segs, err := asr.Transcribe(t.Context(), ASRRequest{
		AudioPath: audioPath,
		Diarize:   true,
	})
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if gotAuth != "" {
		t.Fatalf("expected empty Authorization header for loopback no-key, got %q", gotAuth)
	}
	if gotFormat != "diarized_json" || gotModel != "heard-local-infer" {
		t.Fatalf("got format=%q model=%q, want diarized_json / heard-local-infer", gotFormat, gotModel)
	}
	if len(segs) != 1 || segs[0].Speaker != "spk_0" {
		t.Fatalf("unexpected segments: %+v", segs)
	}
}
