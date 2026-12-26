package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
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
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

func TestWorkerComputeOfflineBackoffRetryAfterAndVoiceprintErrors(t *testing.T) {
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "mono_mixed", "离线长退避测试", nil)

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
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

	var calls atomic.Int32
	worker, err := NewWorker(WorkerConfig{
		Store:              store,
		DataDir:            dataDir,
		ComputeBaseBackoff: 30 * time.Second,
		ComputeMaxBackoff:  15 * time.Minute,
		Now:                getNow,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			n := calls.Add(1)
			switch n {
			case 1:
				return nil, &provider.APIError{Provider: "local_infer", StatusCode: http.StatusServiceUnavailable, Body: "busy", RetryAfter: 5 * time.Second}
			case 2, 3, 4, 5:
				return nil, &provider.APIError{Provider: "local_infer", StatusCode: http.StatusServiceUnavailable, Body: "sleeping"}
			default:
				return []provider.ASRSegment{{StartMs: 0, EndMs: 1200, Speaker: "spk_0", Text: "节点上线后成功转写"}}, nil
			}
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	// Attempt 1: 503 with Retry-After: 5s -> deferred ~5s without burning attempts.
	processed, err := worker.ProcessNext(ctx)
	if !processed || err == nil {
		t.Fatalf("attempt 1 = (%v, %v), want (true, non-nil)", processed, err)
	}
	j, _ := store.GetJob(ctx, ing.JobID)
	if j.Status != "queued" || j.Attempts != 0 {
		t.Fatalf("after 503 Retry-After: status=%q attempts=%d, want queued/0", j.Status, j.Attempts)
	}
	retryAt1, err := time.Parse(time.RFC3339Nano, j.LeaseUntil)
	if err != nil {
		t.Fatalf("parse lease_until: %v", err)
	}
	if diff := retryAt1.Sub(getNow()); diff != 5*time.Second {
		t.Fatalf("Retry-After backoff = %v, want 5s", diff)
	}

	// Attempts 2..5 (exceeding old max_attempts=3): exponential backoff without permanent failure.
	expectedDelays := []time.Duration{
		60 * time.Second,  // deferCount=2 -> 30s << 1
		120 * time.Second, // deferCount=3 -> 30s << 2
		240 * time.Second, // deferCount=4 -> 30s << 3
		480 * time.Second, // deferCount=5 -> 30s << 4
	}
	advance(6 * time.Second)
	for i, wantDelay := range expectedDelays {
		processed, err = worker.ProcessNext(ctx)
		if !processed || err == nil {
			t.Fatalf("defer round %d = (%v, %v), want (true, err)", i+2, processed, err)
		}
		j, _ = store.GetJob(ctx, ing.JobID)
		if j.Status != "queued" || j.Attempts != 0 {
			t.Fatalf("defer round %d: status=%q attempts=%d, want queued/0", i+2, j.Status, j.Attempts)
		}
		retryAt, parseErr := time.Parse(time.RFC3339Nano, j.LeaseUntil)
		if parseErr != nil {
			t.Fatalf("parse lease_until round %d: %v", i+2, parseErr)
		}
		if gotDelay := retryAt.Sub(getNow()); gotDelay != wantDelay {
			t.Fatalf("defer round %d delay = %v, want %v", i+2, gotDelay, wantDelay)
		}
		advance(wantDelay + time.Second)
	}

	// Attempt 6: succeeds -> done!
	processed, err = worker.ProcessNext(ctx)
	if !processed || err != nil {
		t.Fatalf("recovery attempt = (%v, %v), want (true, nil)", processed, err)
	}
	jDone, _ := store.GetJob(ctx, ing.JobID)
	if jDone.Status != "done" {
		t.Fatalf("expected done after recovery, got %+v", jDone)
	}

	// Verify voiceprint HTTP status classification:
	// - PermanentError (401/403/404/413/422) -> permanent (no retry)
	// - RetryableHTTPError 408/429/502/503/504 -> computeUnavailable (defers without burning attempts)
	// - RetryableHTTPError 500 -> retryable (burns attempts instead of infinite deferral)
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity} {
		clsPerm, _ := classifyJobError(fmt.Errorf("extract: %w", &voiceprint.PermanentError{StatusCode: code, Err: errors.New("perm")}))
		if clsPerm != jobErrorPermanent {
			t.Fatalf("voiceprint.PermanentError(%d) class = %v, want permanent", code, clsPerm)
		}
	}
	for _, code := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		clsRetry, ra := classifyJobError(fmt.Errorf("extract: %w", &voiceprint.RetryableHTTPError{StatusCode: code, Body: "busy", RetryAfter: 11 * time.Second}))
		if clsRetry != jobErrorComputeUnavailable || ra != 11*time.Second {
			t.Fatalf("voiceprint.RetryableHTTPError(%d) = (%v, %v), want (computeUnavailable, 11s)", code, clsRetry, ra)
		}
	}
	clsVP500, _ := classifyJobError(fmt.Errorf("extract: %w", &voiceprint.RetryableHTTPError{StatusCode: http.StatusInternalServerError, Body: "onnx bug"}))
	if clsVP500 != jobErrorRetryable {
		t.Fatalf("voiceprint.RetryableHTTPError(500) class = %v, want jobErrorRetryable", clsVP500)
	}
	// Verify computeDeferBackoff enforces >= 1s lower floor even for tiny sub-second Retry-After.
	if d := worker.computeDeferBackoff(1, 5*time.Millisecond); d < time.Second {
		t.Fatalf("computeDeferBackoff(5ms) = %v, want >= 1s floor", d)
	}
	cls401, _ := classifyJobError(&provider.APIError{Provider: "openai_compat_asr", StatusCode: 401, Body: "unauthorized"})
	if cls401 != jobErrorPermanent {
		t.Fatalf("401 class = %v, want permanent", cls401)
	}
}

func TestWorkerDualTrackSerialGatingAndTrackCheckpoint(t *testing.T) {
	ctx := t.Context()
	store, dataDir, ing := setupPipelineTestEnv(t, "dual_me_remote", "双轨串行与断点续传", nil)

	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		leftCalls   atomic.Int32
		rightCalls  atomic.Int32
		clock       = time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
	)
	worker, err := NewWorker(WorkerConfig{
		Store:              store,
		DataDir:            dataDir,
		SerializeDualTrack: true,
		ComputeBaseBackoff: 5 * time.Second,
		Now:                func() time.Time { return clock },
		ASR: fakeASR{fn: func(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(25 * time.Millisecond)

			if !req.Diarize {
				leftCalls.Add(1)
				return []provider.ASRSegment{{
					StartMs: 200, EndMs: 900, Text: "这是左轨我的发言",
					Words: []provider.ASRWord{{Text: "左轨", StartMs: 250, EndMs: 850}},
				}}, nil
			}
			rc := rightCalls.Add(1)
			if rc == 1 {
				return nil, &provider.APIError{Provider: "local_infer", StatusCode: http.StatusServiceUnavailable, Body: "node went offline", RetryAfter: 5 * time.Second}
			}
			return []provider.ASRSegment{{
				StartMs: 500, EndMs: 1100, Speaker: "spk_0", Text: "这是右轨远端发言",
				Words: []provider.ASRWord{{Text: "右轨", StartMs: 550, EndMs: 1050, Speaker: "spk_0"}},
			}}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	// First run: left track succeeds and checkpoints; right track returns 503 -> job defers.
	processed, err := worker.ProcessNext(ctx)
	if !processed || err == nil {
		t.Fatalf("first dual run = (%v, %v), want (true, err)", processed, err)
	}
	if maxInFlight.Load() != 1 {
		t.Fatalf("max concurrent ASR calls = %d, want 1 under SerializeDualTrack", maxInFlight.Load())
	}
	if leftCalls.Load() != 1 || rightCalls.Load() != 1 {
		t.Fatalf("after first run: leftCalls=%d rightCalls=%d, want 1/1", leftCalls.Load(), rightCalls.Load())
	}
	assetMid, err := store.GetAudioAsset(ctx, ing.AssetID)
	if err != nil {
		t.Fatalf("GetAudioAsset mid: %v", err)
	}
	if assetMid.ASRDone || assetMid.ASRTracksDone != "left" {
		t.Fatalf("expected left track checkpointed, got asr_done=%v tracks=%q", assetMid.ASRDone, assetMid.ASRTracksDone)
	}

	// Wake deferred job and re-run: left track MUST NOT be re-transcribed!
	if _, err := store.WakeDeferredJobs(ctx, clock.Add(time.Second)); err != nil {
		t.Fatalf("WakeDeferredJobs: %v", err)
	}
	clock = clock.Add(time.Second)

	processed, err = worker.ProcessNext(ctx)
	if !processed || err != nil {
		t.Fatalf("second dual run = (%v, %v), want (true, nil)", processed, err)
	}
	if leftCalls.Load() != 1 {
		t.Fatalf("left track was re-transcribed on retry! leftCalls=%d, want 1", leftCalls.Load())
	}
	if rightCalls.Load() != 2 {
		t.Fatalf("rightCalls=%d, want 2", rightCalls.Load())
	}

	segs, err := store.ListTranscriptSegments(ctx, ing.SessionID)
	if err != nil {
		t.Fatalf("ListTranscriptSegments: %v", err)
	}
	if len(segs) != 2 {
		t.Fatalf("segment count = %d, want 2: %+v", len(segs), segs)
	}
	if segs[0].Channel != "left" || segs[0].Text != "这是左轨我的发言" || segs[1].Channel != "right" || segs[1].Text != "这是右轨远端发言" {
		t.Fatalf("unexpected merged segments: %+v", segs)
	}

	withWords, err := store.ListTranscriptSegmentsWithWords(ctx, ing.SessionID)
	if err != nil || len(withWords) != 2 {
		t.Fatalf("ListTranscriptSegmentsWithWords = (%d, %v), want 2", len(withWords), err)
	}
	var leftWords, rightWords []provider.ASRWord
	if err := json.Unmarshal([]byte(withWords[0].WordsJSON), &leftWords); err != nil || len(leftWords) != 1 || leftWords[0].Text != "左轨" || leftWords[0].StartMs != 250 {
		t.Fatalf("checkpointed left track words_json lost/corrupted: %q (err=%v)", withWords[0].WordsJSON, err)
	}
	if err := json.Unmarshal([]byte(withWords[1].WordsJSON), &rightWords); err != nil || len(rightWords) != 1 || rightWords[0].Text != "右轨" || rightWords[0].StartMs != 550 {
		t.Fatalf("right track words_json unexpected: %q (err=%v)", withWords[1].WordsJSON, err)
	}
}

func TestWorkerDualTrackLongSilenceWindowingShiftsTimestamps(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ingSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	// Synthesize an 8-second stereo WAV where both tracks are audible.
	wavPath := filepath.Join(t.TempDir(), "long_dual.wav")
	synthesizeStereoToneWAV(t, wavPath, 16000, 8.0, 440, 660)
	raw, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	sum := sha256.Sum256(raw)
	f, err := os.Open(wavPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()

	ing, err := ingSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "desktop_macos",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     "2026-12-20T16:00:00Z",
		DurationMs:    new(int64(8000)),
		SHA256:        hex.EncodeToString(sum[:]),
		TitleHint:     "超长双轨静音分段测试",
	}, "long_dual.wav", f)
	if err != nil {
		t.Fatalf("IngestStream: %v", err)
	}

	// Fake VAD returning two speech blocks separated by silence at [3500..4500].
	fakeVAD := fakeVADDetector{segs: []SpeechSegment{
		{StartMs: 200, EndMs: 3200},
		{StartMs: 4600, EndMs: 7600},
	}}

	var (
		mu       sync.Mutex
		reqCount int
	)
	worker, err := NewWorker(WorkerConfig{
		Store:              store,
		DataDir:            dataDir,
		SerializeDualTrack: true,
		DualTrackMaxWindow: 4 * time.Second,
		VADDetector:        fakeVAD,
		ASR: fakeASR{fn: func(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			mu.Lock()
			reqCount++
			idx := reqCount
			mu.Unlock()
			return []provider.ASRSegment{{
				StartMs: 100,
				EndMs:   600,
				Speaker: "spk_0",
				Text:    fmt.Sprintf("window-%d", idx),
				Words: []provider.ASRWord{{
					Text:    fmt.Sprintf("w%d", idx),
					StartMs: 120,
					EndMs:   580,
					Speaker: "spk_0",
				}},
			}}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	processed, err := worker.ProcessNext(ctx)
	if !processed || err != nil {
		t.Fatalf("ProcessNext = (%v, %v), want (true, nil)", processed, err)
	}
	if reqCount != 4 {
		t.Fatalf("ASR calls = %d, want 4 (2 windows x 2 tracks)", reqCount)
	}

	segs, err := store.ListTranscriptSegments(ctx, ing.SessionID)
	if err != nil {
		t.Fatalf("ListTranscriptSegments: %v", err)
	}
	if len(segs) != 4 {
		t.Fatalf("segments = %d, want 4", len(segs))
	}
	// Verify second window segments were shifted past 4000ms AND right-track windows
	// received distinct speaker labels so independent per-window spk_0 outputs never collide.
	var hasEarly, hasLate bool
	rightSpeakers := make(map[string]bool)
	for _, s := range segs {
		if s.StartMs < 1000 {
			hasEarly = true
		}
		if s.StartMs >= 4100 {
			hasLate = true
		}
		if s.Channel == ChannelRight {
			rightSpeakers[s.SpeakerLabel] = true
		}
	}
	if !hasEarly || !hasLate {
		t.Fatalf("expected shifted timestamps across both windows, got %+v", segs)
	}
	if len(rightSpeakers) != 2 {
		t.Fatalf("expected 2 distinct right-track speaker labels across 2 windows (no spk_0 collision), got %v (%+v)", rightSpeakers, segs)
	}

	withWords, err := store.ListTranscriptSegmentsWithWords(ctx, ing.SessionID)
	if err != nil || len(withWords) != 4 {
		t.Fatalf("ListTranscriptSegmentsWithWords = (%d, %v), want 4", len(withWords), err)
	}
	var hasEarlyWord, hasLateWord, hasWindowNamespacedWordSpeaker bool
	for _, s := range withWords {
		var words []provider.ASRWord
		if err := json.Unmarshal([]byte(s.WordsJSON), &words); err != nil || len(words) != 1 {
			t.Fatalf("windowed segment %+v missing words_json (err=%v)", s, err)
		}
		if words[0].StartMs != s.StartMs+20 || words[0].EndMs != s.EndMs-20 {
			t.Fatalf("windowed word bounds [%d, %d] out of sync with segment [%d, %d]", words[0].StartMs, words[0].EndMs, s.StartMs, s.EndMs)
		}
		if words[0].StartMs < 1000 {
			hasEarlyWord = true
		}
		if words[0].StartMs >= 4120 {
			hasLateWord = true
		}
		if s.Channel == ChannelRight && words[0].Speaker == "w1_spk_0" {
			hasWindowNamespacedWordSpeaker = true
		}
	}
	if !hasEarlyWord || !hasLateWord || !hasWindowNamespacedWordSpeaker {
		t.Fatalf("expected shifted early/late words and namespaced window speaker, got early=%v late=%v namespaced=%v",
			hasEarlyWord, hasLateWord, hasWindowNamespacedWordSpeaker)
	}
}

type fakeVADDetector struct {
	segs []SpeechSegment
	err  error
}

func (f fakeVADDetector) DetectSpeech(_ context.Context, _ string, _ int64) ([]SpeechSegment, error) {
	return f.segs, f.err
}

func TestLocalInferVADHTTPAuthRetryAfterAndDynamicActivation(t *testing.T) {
	var (
		authHeader  atomic.Value
		threshold   atomic.Value
		failOnce503 atomic.Bool
	)
	failOnce503.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/vad" {
			http.NotFound(w, r)
			return
		}
		authHeader.Store(r.Header.Get("Authorization"))
		if failOnce503.Swap(false) {
			w.Header().Set("Retry-After", "9")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"busy"}}`))
			return
		}
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, "bad multipart", http.StatusBadRequest)
			return
		}
		var sawFile bool
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			switch part.FormName() {
			case "file":
				n, _ := io.Copy(io.Discard, part)
				sawFile = n > 0
			case "threshold":
				raw, _ := io.ReadAll(part)
				threshold.Store(string(raw))
			}
			_ = part.Close()
		}
		if !sawFile {
			http.Error(w, "missing file", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"segments":[{"start_ms":100,"end_ms":2400},{"start_ms":5000,"end_ms":9100}]}`))
	}))
	defer srv.Close()

	audioPath := filepath.Join(t.TempDir(), "vad_input.ogg")
	if err := os.WriteFile(audioPath, []byte("OggS-dummy-opus-payload"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var active atomic.Bool
	active.Store(true)
	det, err := NewVADDetector(VADConfig{
		Mode:             "auto",
		SileroThreshold:  0.6,
		LocalInferURL:    srv.URL,
		LocalInferAPIKey: "vad-secret-key",
		LocalInferActive: active.Load,
	}, "ffmpeg")
	if err != nil {
		t.Fatalf("NewVADDetector: %v", err)
	}

	// First call returns 503 with Retry-After: 9.
	_, err = det.DetectSpeech(t.Context(), audioPath, 10000)
	apiErr, ok := errors.AsType[*provider.APIError](err)
	if !ok || apiErr.StatusCode != http.StatusServiceUnavailable || apiErr.RetryAfter != 9*time.Second || !apiErr.IsBackendUnavailable() {
		t.Fatalf("expected 503 APIError with RetryAfter=9s, got %T: %v", err, err)
	}

	// Second call succeeds and parses segments + sends Bearer token and threshold.
	segs, err := det.DetectSpeech(t.Context(), audioPath, 10000)
	if err != nil {
		t.Fatalf("DetectSpeech success: %v", err)
	}
	if len(segs) != 2 || segs[0].StartMs != 100 || segs[0].EndMs != 2400 || segs[1].StartMs != 5000 || segs[1].EndMs != 9100 {
		t.Fatalf("unexpected VAD segments: %+v", segs)
	}
	if gotAuth, _ := authHeader.Load().(string); gotAuth != "Bearer vad-secret-key" {
		t.Fatalf("Authorization = %q, want %q", gotAuth, "Bearer vad-secret-key")
	}
	if gotThr, _ := threshold.Load().(string); gotThr != "0.6" {
		t.Fatalf("threshold = %q, want 0.6", gotThr)
	}
}

func encodeUnitVecB64(dim int, idx int) string {
	buf := make([]byte, dim*4)
	v := float32(1.0)
	binary.LittleEndian.PutUint32(buf[idx*4:], math.Float32bits(v))
	return base64.StdEncoding.EncodeToString(buf)
}

func TestLiveStopStartLocalInferWakeupDualTrackAndVoiceprint(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ingSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	const apiKey = "mac-home-secret"
	var (
		nodeOnline      atomic.Bool
		asrCalls        atomic.Int32
		voiceprintCalls atomic.Int32
		maxConcurrent   atomic.Int32
		curConcurrent   atomic.Int32
	)
	// Start node OFFLINE (simulating home Mac asleep).
	nodeOnline.Store(false)

	mockLocalInfer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !nodeOnline.Load() {
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"node offline"}}`))
			return
		}
		switch r.URL.Path {
		case "/healthz":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"service":"heard-local-infer",
				"status":"ok",
				"device":"metal",
				"models_loaded":true,
				"active_jobs":0,
				"queued_jobs":0,
				"max_queue_size":1,
				"voiceprint_model_id":"wespeaker_cnceleb_resnet34_lm",
				"voiceprint_dim":8
			}`))
		case "/v1/audio/transcriptions":
			if r.Header.Get("Authorization") != "Bearer "+apiKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			c := curConcurrent.Add(1)
			defer curConcurrent.Add(-1)
			for {
				p := maxConcurrent.Load()
				if c <= p || maxConcurrent.CompareAndSwap(p, c) {
					break
				}
			}
			_, _ = io.Copy(io.Discard, r.Body)
			n := asrCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_, _ = w.Write([]byte(`{"text":"我来同步一下进展，今天主要讨论跨机稳定性与声纹提取方案。","segments":[{"start":0.2,"end":4.5,"text":"我来同步一下进展，今天主要讨论跨机稳定性与声纹提取方案。"}]}`))
			} else {
				_, _ = w.Write([]byte(`{"text":"收到，我们下周评审并上线新的本地推理链路。","segments":[{"start":5.0,"end":9.5,"speaker":"spk_0","text":"收到，我们下周评审并上线新的本地推理链路。"}]}`))
			}
		case "/v1/audio/speaker-embeddings":
			if r.Header.Get("Authorization") != "Bearer "+apiKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			mr, err := r.MultipartReader()
			if err != nil {
				http.Error(w, "bad multipart", http.StatusBadRequest)
				return
			}
			type sliceMeta struct {
				SpeakerLabel string `json:"speaker_label"`
				Field        string `json:"field"`
			}
			var meta struct {
				Slices []sliceMeta `json:"slices"`
			}
			for {
				part, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if part.FormName() == "meta" {
					raw, _ := io.ReadAll(part)
					_ = json.Unmarshal(raw, &meta)
				} else {
					_, _ = io.Copy(io.Discard, part)
				}
				_ = part.Close()
			}
			voiceprintCalls.Add(1)
			results := make([]map[string]any, 0, len(meta.Slices))
			for i, sl := range meta.Slices {
				results = append(results, map[string]any{
					"speaker_label":    sl.SpeakerLabel,
					"status":           "ok",
					"vector_f32_b64":   encodeUnitVecB64(8, i%8),
					"speech_ms":        12000,
					"window_count":     2,
					"dropped_outliers": 0,
					"quality_score":    0.91,
				})
			}
			respBytes, _ := json.Marshal(map[string]any{
				"model_id": "wespeaker_cnceleb_resnet34_lm",
				"dim":      8,
				"results":  results,
			})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(respBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockLocalInfer.Close()

	mon := provider.NewLocalInferMonitor(provider.LocalInferMonitorConfig{
		URL:          mockLocalInfer.URL,
		Configured:   true,
		ProbeTimeout: 500 * time.Millisecond,
		PollInterval: 50 * time.Millisecond,
	})
	mon.ProbeOnce(ctx)

	asr, err := provider.NewOpenAICompatASR(provider.OpenAICompatASRConfig{
		BaseURL:          mockLocalInfer.URL + "/v1",
		APIKey:           apiKey,
		AllowEmptyAPIKey: true,
		Model:            "heard-local-infer",
		AlwaysDiarize:    true,
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}
	vpExt, err := voiceprint.NewHTTPExtractor(voiceprint.HTTPExtractorConfig{
		Endpoint:  mockLocalInfer.URL,
		APIKey:    apiKey,
		FFmpegBin: "ffmpeg",
	})
	if err != nil {
		t.Fatalf("NewHTTPExtractor: %v", err)
	}

	worker, err := NewWorker(WorkerConfig{
		Store:              store,
		DataDir:            dataDir,
		ASR:                asr,
		ASRReady:           mon.IsOnline,
		SerializeDualTrack: true,
		PollInterval:       5 * time.Second, // long poll interval to prove Wake() wakes immediately
		Voiceprint: VoiceprintConfig{
			Enabled:     true,
			Extractor:   vpExt,
			ModelIDFunc: func() string { return mon.Status().VoiceprintModelID },
			Ready:       func() bool { st := mon.Status(); return st.Online && st.VoiceprintModelID != "" },
			Thresholds:  voiceprint.DefaultMatchThresholds(),
		},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	mon.SetOnOnline(func(_ provider.LocalInferStatus) {
		_, _ = store.WakeDeferredJobs(ctx, time.Now().UTC())
		worker.Wake()
	})

	runCtx, cancelRun := context.WithCancel(ctx)
	var bgWG sync.WaitGroup
	bgWG.Go(func() { mon.Run(runCtx) })
	bgWG.Go(func() { worker.Run(runCtx) })
	defer func() {
		cancelRun()
		bgWG.Wait()
	}()

	// Upload 10s dual-track audio with non-overlapping turns so voiceprint slicer extracts both speakers.
	wavPath := filepath.Join(t.TempDir(), "dual_wakeup.wav")
	synthesizeStereoToneWAV(t, wavPath, 16000, 10.0, 440, 660)
	raw, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	sum := sha256.Sum256(raw)
	f, err := os.Open(wavPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()

	ing, err := ingSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "desktop_macos",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     "2026-12-20T17:00:00Z",
		DurationMs:    new(int64(10000)),
		SHA256:        hex.EncodeToString(sum[:]),
		TitleHint:     "停启唤醒联调测试",
	}, "dual_wakeup.wav", f)
	if err != nil {
		t.Fatalf("IngestStream: %v", err)
	}

	// Wait a bit while offline: job must stay queued with 0 failures.
	time.Sleep(250 * time.Millisecond)
	jOff, err := store.GetJob(ctx, ing.JobID)
	if err != nil {
		t.Fatalf("GetJob offline: %v", err)
	}
	if jOff.Status != "queued" || jOff.Attempts != 0 {
		t.Fatalf("expected queued/0 while node offline, got %+v", jOff)
	}

	// Restart node -> monitor detects recovery and wakes worker immediately (well before 5s poll).
	restartAt := time.Now()
	nodeOnline.Store(true)

	deadline := time.Now().Add(4 * time.Second)
	var vpDone bool
	for time.Now().Before(deadline) {
		jNow, _ := store.GetJob(ctx, ing.JobID)
		jobs, _ := store.ListJobs(ctx, "", 20)
		if jNow.Status == "done" {
			for _, jb := range jobs {
				if jb.JobType == "voiceprint" && jb.SessionID == ing.SessionID && jb.Status == "done" {
					vpDone = true
					break
				}
			}
			if vpDone {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	elapsed := time.Since(restartAt)
	if !vpDone {
		jobs, _ := store.ListJobs(ctx, "", 20)
		t.Fatalf("timed out waiting for ASR + voiceprint wakeup completion; asrCalls=%d vpCalls=%d jobs=%+v", asrCalls.Load(), voiceprintCalls.Load(), jobs)
	}
	if elapsed >= 4*time.Second {
		t.Fatalf("wakeup took %v, expected fast wakeup via OnOnline", elapsed)
	}
	if maxConcurrent.Load() != 1 {
		t.Fatalf("expected serial dual-track ASR (maxConcurrent=1), got %d", maxConcurrent.Load())
	}
	if asrCalls.Load() != 2 || voiceprintCalls.Load() != 1 {
		t.Fatalf("expected 2 ASR calls + 1 voiceprint call, got asr=%d vp=%d", asrCalls.Load(), voiceprintCalls.Load())
	}
	var embCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speaker_embeddings WHERE session_id = ?`, ing.SessionID).Scan(&embCount); err != nil {
		t.Fatalf("count speaker_embeddings: %v", err)
	}
	if embCount < 1 {
		t.Fatalf("expected speaker_embeddings persisted for session %s, got %d", ing.SessionID, embCount)
	}
	t.Logf("live stop-start wakeup completed ASR + voiceprint in %v (asrCalls=%d, vpCalls=%d, embeddings=%d, maxConcurrent=%d)", elapsed, asrCalls.Load(), voiceprintCalls.Load(), embCount, maxConcurrent.Load())
}
