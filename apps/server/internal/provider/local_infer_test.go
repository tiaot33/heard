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
	if h.Runtime != nil || h.Pipeline != nil || h.VADBackend != "" || h.ASRBackend != "" || h.DiarizerBackend != "" || h.AlignerBackend != "" {
		t.Fatalf("expected legacy health payload without optional fields to stay zero/nil, got %+v", h)
	}

	// 3. Full CrispASR /healthz payload with aligner_backend, runtime governance, and 4-item VAD pipeline snapshot.
	fullNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"service":"heard-local-infer",
			"status":"ok",
			"device":"metal",
			"vad_backend":"onnx/silero_vad.onnx",
			"asr_backend":"crispasr/vibevoice/vibevoice-asr-q4_k.gguf",
			"diarizer_backend":"crispasr/native",
			"aligner_backend":"crispasr/qwen3-forced-aligner-0.6b-q4_k.gguf",
			"models_loaded":false,
			"active_jobs":0,
			"queued_jobs":0,
			"max_queue_size":1,
			"voiceprint_model_id":"wespeaker-cnceleb-resnet34-lm-v1",
			"voiceprint_dim":256,
			"runtime":{
				"backend":"vibevoice",
				"threads":0,
				"preload":false,
				"idle_unload_sec":180,
				"max_upload_bytes":536870912,
				"upload_timeout_sec":120,
				"auto_download":true
			},
			"pipeline":{
				"vad_threshold":0.5,
				"vad_min_speech_ms":150,
				"vad_min_silence_ms":800,
				"vad_speech_pad_ms":200
			}
		}`))
	}))
	defer fullNode.Close()

	mon := NewLocalInferMonitor(LocalInferMonitorConfig{
		URL:          fullNode.URL,
		Configured:   true,
		ProbeTimeout: time.Second,
	})
	st := mon.ProbeOnce(t.Context())
	if !st.Online || st.VADBackend != "onnx/silero_vad.onnx" || st.ASRBackend != "crispasr/vibevoice/vibevoice-asr-q4_k.gguf" || st.DiarizerBackend != "crispasr/native" || st.AlignerBackend != "crispasr/qwen3-forced-aligner-0.6b-q4_k.gguf" {
		t.Fatalf("unexpected model backends in status: %+v", st)
	}
	if st.Runtime == nil || st.Runtime.Backend != "vibevoice" || st.Runtime.Threads != 0 || st.Runtime.Preload || st.Runtime.IdleUnloadSec != 180 || st.Runtime.MaxUploadBytes != 536870912 || st.Runtime.UploadTimeoutSec != 120 || !st.Runtime.AutoDownload {
		t.Fatalf("unexpected runtime snapshot: %+v", st.Runtime)
	}
	if st.Pipeline == nil || st.Pipeline.VADThreshold != 0.5 || st.Pipeline.VADMinSpeechMs != 150 || st.Pipeline.VADMinSilenceMs != 800 || st.Pipeline.VADSpeechPadMs != 200 {
		t.Fatalf("unexpected pipeline snapshot: %+v", st.Pipeline)
	}
	// Mutating returned pointer must not mutate monitor's internal state.
	st.Runtime.Threads = 99
	st.Pipeline.VADMinSpeechMs = 999
	if fresh := mon.Status(); fresh.Runtime.Threads != 0 || fresh.Pipeline.VADMinSpeechMs != 150 {
		t.Fatalf("monitor status pointers leaked mutable internal state: %+v / %+v", fresh.Runtime, fresh.Pipeline)
	}

	// Reconfiguring to a node without aligner_backend clears stale aligner state.
	noAlignerNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"service":"heard-local-infer",
			"status":"ok",
			"device":"metal",
			"asr_backend":"crispasr/vibevoice/vibevoice-asr-q4_k.gguf",
			"pipeline":{"vad_threshold":0.5,"vad_min_speech_ms":150,"vad_min_silence_ms":800,"vad_speech_pad_ms":200,"max_chunk_sec":28.0}
		}`))
	}))
	defer noAlignerNode.Close()

	mon.Reconfigure(noAlignerNode.URL, true)
	st2 := mon.ProbeOnce(t.Context())
	if !st2.Online || st2.AlignerBackend != "" || st2.Pipeline == nil || st2.Pipeline.VADThreshold != 0.5 {
		t.Fatalf("expected aligner_backend cleared and extra legacy fields ignored, got %+v", st2)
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

func TestLocalInferMonitorCoalescesProbesAndIgnoresCallerCancelAndSanitizesErrors(t *testing.T) {
	var hits atomic.Int32
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			started <- struct{}{}
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"service":"heard-local-infer","status":"ok","device":"metal","models_loaded":true}`))
	}))
	defer srv.Close()

	mon := NewLocalInferMonitor(LocalInferMonitorConfig{
		URL:          srv.URL,
		Configured:   true,
		ProbeTimeout: 2 * time.Second,
	})

	// Seed healthy state via an initial probe? No, let caller A cancel while probe 1 is in flight.
	callerCtx, callerCancel := context.WithCancel(t.Context())
	doneA := make(chan LocalInferStatus, 1)
	go func() {
		doneA <- mon.ProbeOnce(callerCtx)
	}()

	<-started
	// Start a second concurrent probe; it must coalesce onto the same singleflight HTTP call.
	doneB := make(chan LocalInferStatus, 1)
	go func() {
		doneB <- mon.ProbeOnce(t.Context())
	}()

	// Cancel caller A immediately: must not abort the shared probe or mark node offline.
	callerCancel()
	<-doneA

	// Let the singleflight probe finish cleanly.
	close(release)
	stB := <-doneB
	if !stB.Online || stB.LastError != "" {
		t.Fatalf("expected coalesced probe to succeed despite caller A cancel, got %+v", stB)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced HTTP probe, got %d", got)
	}

	// Non-200 error body (e.g., reverse proxy HTML with secrets) must never leak into LastError.
	badProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`<html><body>secret_token=abc123 /Users/alice/private</body></html>`))
	}))
	defer badProxy.Close()

	monBad := NewLocalInferMonitor(LocalInferMonitorConfig{
		URL:          badProxy.URL,
		Configured:   true,
		ProbeTimeout: time.Second,
	})
	stBad := monBad.ProbeOnce(t.Context())
	if stBad.Online {
		t.Fatalf("expected offline on 502, got %+v", stBad)
	}
	if stBad.LastError != "healthz returned HTTP 502" {
		t.Fatalf("expected sanitized HTTP status error without body leakage, got %q", stBad.LastError)
	}
}

func TestOpenAICompatASRNearfieldFilterGuardrail(t *testing.T) {
	var (
		hasNearfieldField atomic.Bool
		gotNearfieldVal   atomic.Value
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		vals, ok := r.MultipartForm.Value["nearfield_filter"]
		hasNearfieldField.Store(ok)
		if ok && len(vals) > 0 {
			gotNearfieldVal.Store(vals[0])
		} else {
			gotNearfieldVal.Store("")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"ok","segments":[{"start":0,"end":1,"speaker":"spk_0","text":"ok"}]}`))
	}))
	defer srv.Close()

	audioPath := filepath.Join(t.TempDir(), "bean.ogg")
	if err := os.WriteFile(audioPath, []byte("OggS-test"), 0o600); err != nil {
		t.Fatalf("write audio: %v", err)
	}

	// 1. Cloud OpenAI-compatible mode (SupportsNearfieldFilter=false by default):
	//    MUST NEVER send nearfield_filter even when ASRRequest.NearfieldFilter=true!
	cloudASR, err := NewOpenAICompatASR(OpenAICompatASRConfig{
		BaseURL: srv.URL + "/v1",
		APIKey:  "sk-cloud",
		Model:   "gpt-4o-transcribe-diarize",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR cloud: %v", err)
	}
	if _, err := cloudASR.Transcribe(t.Context(), ASRRequest{
		AudioPath:       audioPath,
		Diarize:         true,
		NearfieldFilter: true,
	}); err != nil {
		t.Fatalf("cloud Transcribe: %v", err)
	}
	if hasNearfieldField.Load() {
		t.Fatalf("cloud OpenAICompatASR leaked non-standard nearfield_filter field: %v", gotNearfieldVal.Load())
	}

	// 2. local_infer mode (SupportsNearfieldFilter=true) with req.NearfieldFilter=false -> omitted!
	localASR, err := NewOpenAICompatASR(OpenAICompatASRConfig{
		BaseURL:                 srv.URL + "/v1",
		AllowEmptyAPIKey:        true,
		Model:                   "heard-local-infer",
		AlwaysDiarize:           true,
		SupportsNearfieldFilter: true,
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR local_infer: %v", err)
	}
	if _, err := localASR.Transcribe(t.Context(), ASRRequest{
		AudioPath:       audioPath,
		Diarize:         true,
		NearfieldFilter: false,
	}); err != nil {
		t.Fatalf("local Transcribe(NearfieldFilter=false): %v", err)
	}
	if hasNearfieldField.Load() {
		t.Fatalf("expected nearfield_filter omitted when req.NearfieldFilter=false, got %v", gotNearfieldVal.Load())
	}

	// 3. local_infer mode (SupportsNearfieldFilter=true) with req.NearfieldFilter=true -> sends nearfield_filter=true!
	if _, err := localASR.Transcribe(t.Context(), ASRRequest{
		AudioPath:       audioPath,
		Diarize:         true,
		NearfieldFilter: true,
	}); err != nil {
		t.Fatalf("local Transcribe(NearfieldFilter=true): %v", err)
	}
	if !hasNearfieldField.Load() || gotNearfieldVal.Load() != "true" {
		t.Fatalf("expected nearfield_filter=true for local_infer, got present=%v val=%v",
			hasNearfieldField.Load(), gotNearfieldVal.Load())
	}
}
