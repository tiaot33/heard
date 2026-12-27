package voiceprint

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/dedup"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
)

func TestVectorEncodeDecodeAndCosine(t *testing.T) {
	raw := []float32{3, 4, 0, 0}
	blob := EncodeVectorBlob(raw)
	if len(blob) != 16 {
		t.Fatalf("blob len = %d, want 16", len(blob))
	}
	vec, err := DecodeVectorBlob(blob, 4)
	if err != nil {
		t.Fatalf("DecodeVectorBlob: %v", err)
	}
	if math.Abs(float64(vec[0])-0.6) > 1e-5 || math.Abs(float64(vec[1])-0.8) > 1e-5 {
		t.Fatalf("unexpected normalized vector: %v", vec)
	}

	if sim := CosineSimilarity(vec, []float32{0.6, 0.8, 0, 0}); math.Abs(sim-1.0) > 1e-5 {
		t.Fatalf("cosine self = %f, want 1.0", sim)
	}
	if sim := CosineSimilarity(vec, []float32{-0.8, 0.6, 0, 0}); math.Abs(sim) > 1e-5 {
		t.Fatalf("cosine orthogonal = %f, want 0.0", sim)
	}

	if _, err := DecodeVectorBlob(blob, 8); err == nil {
		t.Fatal("expected dim mismatch error")
	}

	nanBlob := make([]byte, 8)
	binary.LittleEndian.PutUint32(nanBlob[0:], math.Float32bits(float32(math.NaN())))
	binary.LittleEndian.PutUint32(nanBlob[4:], math.Float32bits(1.0))
	if _, err := DecodeVectorBlob(nanBlob, 2); err == nil {
		t.Fatal("expected NaN rejection")
	}

	zeroBlob := make([]byte, 8)
	if _, err := DecodeVectorBlob(zeroBlob, 2); err == nil {
		t.Fatal("expected zero-norm rejection")
	}
}

func TestCLIExtractor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script mock requires unix")
	}
	dir := t.TempDir()
	modelPath := filepath.Join(dir, "campplus.onnx")
	if err := os.WriteFile(modelPath, []byte("fake-onnx-model"), 0o600); err != nil {
		t.Fatalf("write model: %v", err)
	}
	vadPath := filepath.Join(dir, "silero.onnx")
	if err := os.WriteFile(vadPath, []byte("fake-vad-model"), 0o600); err != nil {
		t.Fatalf("write vad: %v", err)
	}

	envCapture := filepath.Join(dir, "captured.txt")
	vecB64 := base64.StdEncoding.EncodeToString(EncodeVectorBlob([]float32{3, 4, 0, 0}))
	mockScript := filepath.Join(dir, "mock-helper.sh")
	scriptBody := `#!/bin/sh
set -eu
printf "OMP=%s ORT_INTRA=%s ORT_INTER=%s ARGS=%s\n" "${OMP_NUM_THREADS:-}" "${ORT_INTRA_OP_NUM_THREADS:-}" "${ORT_INTER_OP_NUM_THREADS:-}" "$*" > "` + envCapture + `"
MANIFEST=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--manifest" ]; then
    MANIFEST="$2"
    shift 2
  else
    shift
  fi
done
test -f "$MANIFEST"
printf '{"model_id":"test-campplus-v1","dim":4,"results":[{"speaker_label":"spk_0","status":"ok","vector_f32_b64":"%s","speech_ms":18200,"window_count":3,"dropped_outliers":0,"quality_score":0.88},{"speaker_label":"spk_1","status":"insufficient_speech","speech_ms":600,"quality_score":0.1}]}\n' "` + vecB64 + `"
`
	if err := os.WriteFile(mockScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write mock helper: %v", err)
	}

	ext, err := NewCLIExtractor(CLIExtractorConfig{
		Bin:          mockScript,
		ModelID:      "test-campplus-v1",
		ModelPath:    modelPath,
		VADModelPath: vadPath,
		Timeout:      10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewCLIExtractor: %v", err)
	}

	health := ext.Health(t.Context())
	if !health.OK || health.Mode != "cli" || health.ModelID != "test-campplus-v1" {
		t.Fatalf("unexpected health: %+v", health)
	}

	res, err := ext.Extract(t.Context(), []SliceInput{
		{SpeakerLabel: "spk_0", AudioPath: "/tmp/a.wav", SourceType: "offline_bean"},
		{SpeakerLabel: "spk_1", AudioPath: "/tmp/b.wav", SourceType: "offline_bean"},
	})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if res.ModelID != "test-campplus-v1" || res.Dim != 4 || len(res.Results) != 2 {
		t.Fatalf("unexpected ExtractResponse: %+v", res)
	}
	if res.Results[0].Status != StatusOK || len(res.Results[0].Vector) != 4 || res.Results[0].SpeechMs != 18200 {
		t.Fatalf("unexpected result[0]: %+v", res.Results[0])
	}
	if res.Results[1].Status != StatusInsufficientSpeech || len(res.Results[1].Vector) != 0 {
		t.Fatalf("unexpected result[1]: %+v", res.Results[1])
	}

	captured, err := os.ReadFile(envCapture)
	if err != nil {
		t.Fatalf("read captured env: %v", err)
	}
	capStr := string(captured)
	for _, want := range []string{"OMP=1", "ORT_INTRA=1", "ORT_INTER=1", "--threads 1", "--model-id test-campplus-v1", "--vad-model " + vadPath} {
		if !strings.Contains(capStr, want) {
			t.Fatalf("captured invocation %q missing %q", capStr, want)
		}
	}

	if _, err := NewCLIExtractor(CLIExtractorConfig{Bin: mockScript, ModelID: "m", ModelPath: modelPath}); err == nil || !strings.Contains(err.Error(), "vad_model_path") {
		t.Fatalf("expected NewCLIExtractor without VADModelPath to fail, got %v", err)
	}
	missingVADExt, err := NewCLIExtractor(CLIExtractorConfig{
		Bin:          mockScript,
		ModelID:      "m",
		ModelPath:    modelPath,
		VADModelPath: filepath.Join(dir, "missing-silero.onnx"),
	})
	if err != nil {
		t.Fatalf("NewCLIExtractor(missing vad path): %v", err)
	}
	if h := missingVADExt.Health(t.Context()); h.OK || !strings.Contains(h.Message, "vad_model_path") {
		t.Fatalf("expected Health to fail when VAD model missing, got %+v", h)
	}
	emptyVADPath := filepath.Join(dir, "empty-silero.onnx")
	if err := os.WriteFile(emptyVADPath, nil, 0o600); err != nil {
		t.Fatalf("write empty vad: %v", err)
	}
	emptyVADExt, _ := NewCLIExtractor(CLIExtractorConfig{
		Bin:          mockScript,
		ModelID:      "m",
		ModelPath:    modelPath,
		VADModelPath: emptyVADPath,
	})
	if h := emptyVADExt.Health(t.Context()); h.OK || !strings.Contains(h.Message, "vad_model_path") {
		t.Fatalf("expected Health to fail when VAD model empty, got %+v", h)
	}
	if h := (&CLIExtractor{bin: mockScript, modelPath: modelPath}).Health(t.Context()); h.OK {
		t.Fatalf("expected Health to fail when vadModelPath unset, got %+v", h)
	}

	mismatchExt, err := NewCLIExtractor(CLIExtractorConfig{Bin: mockScript, ModelID: "other-model-v2", ModelPath: modelPath, VADModelPath: vadPath})
	if err != nil {
		t.Fatalf("NewCLIExtractor(mismatch): %v", err)
	}
	_, mismatchErr := mismatchExt.Extract(t.Context(), []SliceInput{{SpeakerLabel: "spk_0", AudioPath: "/tmp/a.wav"}, {SpeakerLabel: "spk_1", AudioPath: "/tmp/b.wav"}})
	if mismatchErr == nil || !strings.Contains(mismatchErr.Error(), "model_id") {
		t.Fatalf("expected model_id mismatch error, got %v", mismatchErr)
	}
	if _, ok := errors.AsType[*PermanentError](mismatchErr); !ok {
		t.Fatalf("expected CLI model_id mismatch to be *PermanentError, got %T", mismatchErr)
	}

	badScript := filepath.Join(dir, "bad-helper.sh")
	badB64 := base64.StdEncoding.EncodeToString([]byte{0, 0, 0, 0, 0, 0, 0, 0})
	if err := os.WriteFile(badScript, []byte("#!/bin/sh\necho '{\"model_id\":\"m\",\"dim\":4,\"results\":[{\"speaker_label\":\"spk_0\",\"status\":\"ok\",\"vector_f32_b64\":\""+badB64+"\",\"speech_ms\":5000}]}'\n"), 0o755); err != nil {
		t.Fatalf("write bad helper: %v", err)
	}
	badExt, err := NewCLIExtractor(CLIExtractorConfig{Bin: badScript, ModelID: "m", ModelPath: modelPath, VADModelPath: vadPath})
	if err != nil {
		t.Fatalf("NewCLIExtractor(bad): %v", err)
	}
	if _, err := badExt.Extract(t.Context(), []SliceInput{{SpeakerLabel: "spk_0", AudioPath: "/tmp/a.wav"}}); err == nil {
		t.Fatal("expected dim mismatch error from bad helper")
	}
}

func TestHTTPExtractor(t *testing.T) {
	vecB64 := base64.StdEncoding.EncodeToString(EncodeVectorBlob([]float32{0, 1, 0, 0}))
	audioPayload := []byte("OggS-fake-opus-bytes-for-multipart-test")
	audioFile := filepath.Join(t.TempDir(), "s0.ogg")
	if err := os.WriteFile(audioFile, audioPayload, 0o600); err != nil {
		t.Fatalf("write temp audio: %v", err)
	}

	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/healthz":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","service":"heard-onnx-helper","model_id":"wespeaker-cnceleb-resnet34-lm","dim":4}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/audio/speaker-embeddings":
			gotAuth = r.Header.Get("Authorization")
			mr, err := r.MultipartReader()
			if err != nil {
				http.Error(w, err.Error(), http.StatusUnsupportedMediaType)
				return
			}
			parts := map[string][]byte{}
			for {
				p, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				b, _ := io.ReadAll(p)
				parts[p.FormName()] = b
				_ = p.Close()
			}
			var meta multipartExtractMeta
			if err := json.Unmarshal(parts["meta"], &meta); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if len(meta.Slices) != 1 || meta.Slices[0].SpeakerLabel != "spk_0" || meta.Slices[0].Field != "file_0" {
				http.Error(w, "unexpected meta slices", http.StatusBadRequest)
				return
			}
			if !bytes.Equal(parts["file_0"], audioPayload) {
				http.Error(w, "audio bytes mismatch", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model_id":"wespeaker-cnceleb-resnet34-lm","dim":4,"results":[{"speaker_label":"spk_0","status":"ok","vector_f32_b64":"` + vecB64 + `","speech_ms":12000,"window_count":2,"quality_score":0.91}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Both bare base URL and full /v1/audio/speaker-embeddings URL must normalize identically.
	for _, endpoint := range []string{srv.URL, srv.URL + "/v1/audio/speaker-embeddings"} {
		gotAuth = ""
		ext, err := NewHTTPExtractor(HTTPExtractorConfig{
			Endpoint: endpoint,
			APIKey:   "test-secret-key",
			Timeout:  5 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewHTTPExtractor(%s): %v", endpoint, err)
		}

		h := ext.Health(t.Context())
		if !h.OK || h.Mode != "http" || h.ModelID != "wespeaker-cnceleb-resnet34-lm" {
			t.Fatalf("unexpected HTTP health for %s: %+v", endpoint, h)
		}
		if ext.ModelID() != "wespeaker-cnceleb-resnet34-lm" {
			t.Fatalf("expected adopted ModelID after Health, got %q", ext.ModelID())
		}

		res, err := ext.Extract(t.Context(), []SliceInput{
			{SpeakerLabel: "spk_0", AudioPath: audioFile, SourceType: "desktop_macos"},
		})
		if err != nil {
			t.Fatalf("HTTP Extract(%s): %v", endpoint, err)
		}
		if gotAuth != "Bearer test-secret-key" {
			t.Fatalf("Authorization = %q, want Bearer test-secret-key", gotAuth)
		}
		if res.ModelID != "wespeaker-cnceleb-resnet34-lm" || res.Dim != 4 || len(res.Results) != 1 || res.Results[0].Vector[1] < 0.99 {
			t.Fatalf("unexpected HTTP extract response: %+v", res)
		}
	}
}

func TestHTTPExtractorAutoBatchingOver64Slices(t *testing.T) {
	vecB64 := base64.StdEncoding.EncodeToString(EncodeVectorBlob([]float32{1, 0, 0, 0}))
	audioFile := filepath.Join(t.TempDir(), "slice.ogg")
	if err := os.WriteFile(audioFile, []byte("OggSmock-opus-audio"), 0o600); err != nil {
		t.Fatalf("write slice: %v", err)
	}

	var batchSizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/audio/speaker-embeddings" {
			http.NotFound(w, r)
			return
		}
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		parts := map[string][]byte{}
		for {
			p, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			b, _ := io.ReadAll(p)
			parts[p.FormName()] = b
			_ = p.Close()
		}
		var meta multipartExtractMeta
		if err := json.Unmarshal(parts["meta"], &meta); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(meta.Slices) > maxHTTPBatchSlices {
			http.Error(w, "batch exceeded 64", http.StatusBadRequest)
			return
		}
		batchSizes = append(batchSizes, len(meta.Slices))
		results := make([]rawEmbedResult, 0, len(meta.Slices))
		for _, sl := range meta.Slices {
			if len(parts[sl.Field]) == 0 {
				http.Error(w, "missing audio field "+sl.Field, http.StatusBadRequest)
				return
			}
			results = append(results, rawEmbedResult{
				SpeakerLabel: sl.SpeakerLabel,
				Status:       StatusOK,
				VectorF32B64: vecB64,
				SpeechMs:     5000,
				WindowCount:  1,
				QualityScore: 0.85,
			})
		}
		raw, _ := json.Marshal(rawExtractResponse{
			ModelID: "wespeaker-cnceleb-resnet34-lm",
			Dim:     4,
			Results: results,
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	defer srv.Close()

	ext, err := NewHTTPExtractor(HTTPExtractorConfig{Endpoint: srv.URL, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("NewHTTPExtractor: %v", err)
	}

	const totalSlices = 130
	inputs := make([]SliceInput, totalSlices)
	for i := range totalSlices {
		inputs[i] = SliceInput{
			SpeakerLabel: fmt.Sprintf("spk_%d", i),
			AudioPath:    audioFile,
			SourceType:   "offline_bean",
		}
	}

	res, err := ext.Extract(t.Context(), inputs)
	if err != nil {
		t.Fatalf("Extract 130 slices: %v", err)
	}
	if len(batchSizes) != 3 || batchSizes[0] != 64 || batchSizes[1] != 64 || batchSizes[2] != 2 {
		t.Fatalf("batchSizes = %v, want [64 64 2]", batchSizes)
	}
	if res.ModelID != "wespeaker-cnceleb-resnet34-lm" || res.Dim != 4 || len(res.Results) != totalSlices {
		t.Fatalf("merged response = (model=%q dim=%d len=%d)", res.ModelID, res.Dim, len(res.Results))
	}
	if res.Results[0].SpeakerLabel != "spk_0" || res.Results[129].SpeakerLabel != "spk_129" {
		t.Fatalf("unexpected result order: first=%q last=%q", res.Results[0].SpeakerLabel, res.Results[129].SpeakerLabel)
	}
}

func TestHTTPExtractorErrorClassificationAndRetryAfter(t *testing.T) {
	audioFile := filepath.Join(t.TempDir(), "s.ogg")
	if err := os.WriteFile(audioFile, []byte("OggSbytes"), 0o600); err != nil {
		t.Fatalf("write slice: %v", err)
	}
	vecB64 := base64.StdEncoding.EncodeToString(EncodeVectorBlob([]float32{1, 0, 0, 0}))

	var statusToReturn atomic.Int32
	var retryAfterHeader atomic.Value
	retryAfterHeader.Store("")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		code := int(statusToReturn.Load())
		if ra, _ := retryAfterHeader.Load().(string); ra != "" {
			w.Header().Set("Retry-After", ra)
		}
		if code == http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model_id":"unexpected-other-model","dim":4,"results":[{"speaker_label":"spk_0","status":"ok","vector_f32_b64":"` + vecB64 + `","speech_ms":5000}]}`))
			return
		}
		http.Error(w, "status-error", code)
	}))
	defer srv.Close()

	ext, err := NewHTTPExtractor(HTTPExtractorConfig{
		Endpoint: srv.URL,
		ModelID:  "expected-wespeaker",
		Timeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewHTTPExtractor: %v", err)
	}
	input := []SliceInput{{SpeakerLabel: "spk_0", AudioPath: audioFile}}

	for _, code := range []int{
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusRequestEntityTooLarge,
		http.StatusUnsupportedMediaType,
		http.StatusUnprocessableEntity,
	} {
		statusToReturn.Store(int32(code))
		retryAfterHeader.Store("")
		_, err := ext.Extract(t.Context(), input)
		permErr, ok := errors.AsType[*PermanentError](err)
		if !ok {
			t.Fatalf("HTTP %d: expected *PermanentError, got %T (%v)", code, err, err)
		}
		if permErr.StatusCode != code || permErr.IsRetryable() {
			t.Fatalf("HTTP %d: unexpected PermanentError %+v", code, permErr)
		}
	}

	// model_id mismatch must also be classified as *PermanentError.
	statusToReturn.Store(http.StatusOK)
	retryAfterHeader.Store("")
	_, err = ext.Extract(t.Context(), input)
	if permErr, ok := errors.AsType[*PermanentError](err); !ok || permErr.IsRetryable() {
		t.Fatalf("model_id mismatch: expected *PermanentError, got %T (%v)", err, err)
	}

	// 408, 429, 503 stay retryable and preserve Retry-After.
	for _, tc := range []struct {
		code       int
		retryAfter string
		wantDelay  time.Duration
	}{
		{http.StatusRequestTimeout, "", 0},
		{http.StatusTooManyRequests, "17", 17 * time.Second},
		{http.StatusServiceUnavailable, "30", 30 * time.Second},
	} {
		statusToReturn.Store(int32(tc.code))
		retryAfterHeader.Store(tc.retryAfter)
		_, err := ext.Extract(t.Context(), input)
		if _, isPerm := errors.AsType[*PermanentError](err); isPerm {
			t.Fatalf("HTTP %d: must NOT be *PermanentError", tc.code)
		}
		retryErr, ok := errors.AsType[*RetryableHTTPError](err)
		if !ok || !retryErr.IsRetryable() || retryErr.StatusCode != tc.code || retryErr.RetryAfter != tc.wantDelay {
			t.Fatalf("HTTP %d: got (%T, %+v), want RetryableHTTPError with RetryAfter=%v", tc.code, err, retryErr, tc.wantDelay)
		}
	}

	// HTTP-date Retry-After format.
	future := time.Now().UTC().Add(25 * time.Second).Format(http.TimeFormat)
	if d := parseRetryAfter(future); d < 20*time.Second || d > 30*time.Second {
		t.Fatalf("parseRetryAfter(HTTP-date) = %v, want ~25s", d)
	}
}

func TestMultiPrototypeMatcherAndThreeZoneDecision(t *testing.T) {
	norm := func(v ...float32) []float32 {
		out, err := NormalizeL2(v)
		if err != nil {
			t.Fatalf("NormalizeL2: %v", err)
		}
		return out
	}

	gallery := []GallerySample{
		{ID: "e1", SpeakerID: "spk-self", DisplayName: "我", IsSelf: true, SourceType: "desktop_macos", Vector: norm(1, 0, 0, 0)},
		{ID: "e2", SpeakerID: "spk-self", DisplayName: "我", IsSelf: true, SourceType: "offline_bean", Vector: norm(0.92, 0.39, 0, 0)},
		{ID: "e3", SpeakerID: "spk-self", DisplayName: "我", IsSelf: true, SourceType: "offline_bean", Vector: norm(0.90, 0.43, 0, 0)},
		{ID: "e4", SpeakerID: "spk-alice", DisplayName: "张三", IsSelf: false, SourceType: "offline_bean", Vector: norm(0, 1, 0, 0)},
		{ID: "e5", SpeakerID: "spk-bob", DisplayName: "李四", IsSelf: false, SourceType: "desktop_macos", Vector: norm(0, 0, 1, 0)},
	}
	th := DefaultMatchThresholds()

	dSelf := EvaluateMatch(norm(0.91, 0.41, 0, 0), "offline_bean", 12000, gallery, nil, th)
	if dSelf.Action != ActionAutoBindSelf || dSelf.Best == nil || !dSelf.Best.IsSelf || !dSelf.Best.SameDevice {
		t.Fatalf("expected auto_bind_self same device, got %+v", dSelf)
	}

	dAlice := EvaluateMatch(norm(0.05, 0.99, 0, 0), "offline_bean", 10000, gallery, &LLMHint{DisplayName: "张三"}, th)
	if dAlice.Action != ActionDraftRename || !dAlice.HighConfidence || dAlice.Conflict || dAlice.Attribution != "hybrid" {
		t.Fatalf("expected high-confidence hybrid draft_rename, got %+v", dAlice)
	}

	dConflict := EvaluateMatch(norm(0.05, 0.99, 0, 0), "offline_bean", 10000, gallery, &LLMHint{DisplayName: "王五"}, th)
	if dConflict.Action != ActionDraftRename || !dConflict.Conflict || dConflict.ConflictReason == "" {
		t.Fatalf("expected conflict draft_rename, got %+v", dConflict)
	}

	dMed := EvaluateMatch(norm(0.65, 0.0, 0.0, 0.76), "desktop_macos", 8000, gallery, nil, th)
	if dMed.Action != ActionDraftRename || dMed.HighConfidence {
		t.Fatalf("expected medium-confidence draft_rename, got %+v", dMed)
	}

	dLow := EvaluateMatch(norm(0, 0, 0, 1), "offline_bean", 5000, gallery, nil, th)
	if dLow.Action != ActionLeaveUnmatched || !dLow.StoreUnmatched {
		t.Fatalf("expected leave_unmatched with StoreUnmatched=true, got %+v", dLow)
	}

	dShort := EvaluateMatch(norm(1, 0, 0, 0), "desktop_macos", 1200, gallery, nil, th)
	if dShort.Action != ActionLeaveUnmatched || dShort.StoreUnmatched {
		t.Fatalf("expected leave_unmatched with StoreUnmatched=false for <1500ms, got %+v", dShort)
	}

	dBob := EvaluateMatch(norm(0, 0, 0.98, 0.2), "offline_bean", 6000, gallery, nil, th)
	if dBob.Action != ActionDraftRename || dBob.Best == nil || dBob.Best.SpeakerID != "spk-bob" || dBob.Best.SameDevice {
		t.Fatalf("expected cross-device fallback to spk-bob, got %+v", dBob)
	}
}

func TestSelectCleanSpansOverlapRemovalAndFiltering(t *testing.T) {
	segs := []db.TranscriptSegment{
		{SpeakerLabel: "spk_0", StartMs: 0, EndMs: 10000},
		{SpeakerLabel: "spk_1", StartMs: 4000, EndMs: 6000},
		{SpeakerLabel: "spk_0", StartMs: 12000, EndMs: 13000},
		{SpeakerLabel: "spk_1", StartMs: 15000, EndMs: 25000},
	}

	sel := SelectCleanSpans(segs, nil)
	s0, ok := sel["spk_0"]
	if !ok {
		t.Fatal("missing spk_0 selection")
	}
	if len(s0.Spans) != 2 || s0.TotalMs != 7400 {
		t.Fatalf("spk_0 spans = %+v, total = %d, want 2 spans totaling 7400ms", s0.Spans, s0.TotalMs)
	}
	if s0.Spans[0].SessionStartMs != 150 || s0.Spans[0].SessionEndMs != 3850 || s0.Spans[1].SessionStartMs != 6150 || s0.Spans[1].SessionEndMs != 9850 {
		t.Fatalf("unexpected spk_0 clean spans: %+v", s0.Spans)
	}

	s1, ok := sel["spk_1"]
	if !ok {
		t.Fatal("missing spk_1 selection")
	}
	if len(s1.Spans) != 1 || s1.TotalMs != 9700 || s1.SampleStartMs != 15150 || s1.SampleEndMs != 24850 {
		t.Fatalf("unexpected spk_1 selection: %+v", s1)
	}
}

func TestExtractSpeakerSlicesRawRecordingOffsetAndDualTrack(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}

	dataDir := t.TempDir()
	archiveDir := filepath.Join(dataDir, "archive", "2026", "12")
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}

	wavPath := filepath.Join(archiveDir, "raw.wav")
	genCmd := exec.CommandContext(t.Context(), ffmpegBin,
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=12",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=12",
		"-filter_complex", "[0:a][1:a]amerge=inputs=2[a]",
		"-map", "[a]", "-ar", "16000", "-c:a", "pcm_s16le", wavPath,
	)
	if out, err := genCmd.CombinedOutput(); err != nil {
		t.Fatalf("generate test stereo wav: %v: %s", err, string(out))
	}

	sess := db.Session{
		ID:         "s-raw",
		SourceType: "offline_bean",
		StartedAt:  "2026-12-14T10:00:05Z",
	}
	assets := []db.AudioAsset{
		{
			ID:             "a-raw",
			SessionID:      "s-raw",
			Role:           "primary",
			ChannelLayout:  "mono_mixed",
			StartedAt:      "2026-12-14T10:00:05Z",
			DurationMs:     6000,
			StoragePath:    "archive/2026/12/raw.wav",
			SourceOffsetMs: 5000,
			SourceEndMs:    11000,
		},
	}
	segs := []db.TranscriptSegment{
		{SessionID: "s-raw", AssetID: "a-raw", SpeakerLabel: "spk_0", StartMs: 0, EndMs: 2500},
		{SessionID: "s-raw", AssetID: "a-raw", SpeakerLabel: "spk_0", StartMs: 3500, EndMs: 6000},
	}

	resolved, err := ResolveFileSpans(t.Context(), dataDir, sess, assets, "spk_0", []CleanSpan{
		{AssetID: "a-raw", SessionStartMs: 0, SessionEndMs: 2500},
		{AssetID: "a-raw", SessionStartMs: 3500, SessionEndMs: 6000},
	})
	if err != nil {
		t.Fatalf("ResolveFileSpans: %v", err)
	}
	if len(resolved) != 2 ||
		resolved[0].FileStartMs != 5000 || resolved[0].FileEndMs != 7500 ||
		resolved[1].FileStartMs != 8500 || resolved[1].FileEndMs != 11000 {
		t.Fatalf("unexpected resolved file spans: %+v", resolved)
	}

	outDir := filepath.Join(t.TempDir(), "slices")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir outDir: %v", err)
	}
	slices, err := ExtractSpeakerSlices(t.Context(), ffmpegBin, dataDir, sess, assets, segs, nil, outDir)
	if err != nil {
		t.Fatalf("ExtractSpeakerSlices raw offset: %v", err)
	}
	if len(slices) != 1 || slices[0].SpeakerLabel != "spk_0" || slices[0].SelectedMs != 4400 {
		t.Fatalf("unexpected raw offset slices: %+v", slices)
	}
	probe, err := ingest.ProbeAudio(t.Context(), slices[0].AudioPath)
	if err != nil {
		t.Fatalf("probe rendered slice: %v", err)
	}
	if probe.Channels != 1 || probe.SampleRateHz != 16000 || probe.DurationMs < 4000 || probe.DurationMs > 4900 {
		t.Fatalf("unexpected rendered slice probe: %+v", probe)
	}

	t.Run("compressed_ogg_offset_accuracy", func(t *testing.T) {
		oggPath := filepath.Join(archiveDir, "long.ogg")
		genOgg := exec.CommandContext(t.Context(), ffmpegBin,
			"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
			"-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono:d=120",
			"-f", "lavfi", "-i", "sine=f=1000:r=16000:d=2",
			"-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono:d=10",
			"-filter_complex", "[0:a][1:a][2:a]concat=n=3:v=0:a=1[a]",
			"-map", "[a]", "-c:a", "libopus", "-b:a", "24k", oggPath,
		)
		if out, err := genOgg.CombinedOutput(); err != nil {
			t.Skipf("ffmpeg libopus encoder unavailable: %v (%s)", err, bytes.TrimSpace(out))
		}
		oggSess := db.Session{
			ID:         "s-ogg",
			SourceType: "offline_bean",
			StartedAt:  "2026-12-14T10:01:58Z",
		}
		oggAssets := []db.AudioAsset{
			{
				ID:             "a-ogg",
				SessionID:      "s-ogg",
				Role:           "primary",
				ChannelLayout:  "mono_mixed",
				StartedAt:      "2026-12-14T10:01:58Z",
				DurationMs:     8000,
				StoragePath:    "archive/2026/12/long.ogg",
				SourceOffsetMs: 118000,
				SourceEndMs:    126000,
			},
		}
		oggSegs := []db.TranscriptSegment{
			{SessionID: "s-ogg", AssetID: "a-ogg", SpeakerLabel: "spk_0", StartMs: 1000, EndMs: 5000},
		}
		oggSpans, err := ResolveFileSpans(t.Context(), dataDir, oggSess, oggAssets, "spk_0", []CleanSpan{
			{AssetID: "a-ogg", SessionStartMs: 1000, SessionEndMs: 5000},
		})
		if err != nil {
			t.Fatalf("ResolveFileSpans ogg: %v", err)
		}
		if len(oggSpans) != 1 || oggSpans[0].FileStartMs != 119000 || oggSpans[0].FileEndMs != 123000 {
			t.Fatalf("unexpected ogg file spans: %+v", oggSpans)
		}
		oggOutDir := filepath.Join(t.TempDir(), "ogg-slices")
		if err := os.MkdirAll(oggOutDir, 0o755); err != nil {
			t.Fatalf("mkdir oggOutDir: %v", err)
		}
		oggSlices, err := ExtractSpeakerSlices(t.Context(), ffmpegBin, dataDir, oggSess, oggAssets, oggSegs, nil, oggOutDir)
		if err != nil {
			t.Fatalf("ExtractSpeakerSlices ogg: %v", err)
		}
		if len(oggSlices) != 1 || oggSlices[0].SelectedMs != 3700 {
			t.Fatalf("unexpected ogg slices: %+v", oggSlices)
		}
		rawWav, err := os.ReadFile(oggSlices[0].AudioPath)
		if err != nil {
			t.Fatalf("read ogg slice wav: %v", err)
		}
		dataIdx := bytes.Index(rawWav, []byte("data"))
		if dataIdx < 0 || dataIdx+8 > len(rawWav) {
			t.Fatalf("ogg slice wav missing data chunk")
		}
		pcm := rawWav[dataIdx+8:]
		onsetMs := -1.0
		for i := 0; i+1 < len(pcm); i += 2 {
			v := int16(binary.LittleEndian.Uint16(pcm[i : i+2]))
			if v >= 2000 || v <= -2000 {
				onsetMs = float64(i/2) * 1000.0 / 16000.0
				break
			}
		}
		if onsetMs < 0 || math.Abs(onsetMs-850.0) >= 50.0 {
			t.Fatalf("ogg voiceprint slice tone onset = %.2f ms, want 850 ms (<50ms drift)", onsetMs)
		}
	})

	dualSess := db.Session{
		ID:         "s-dual",
		SourceType: "desktop_macos",
		StartedAt:  "2026-12-14T11:00:00Z",
	}
	dualAssets := []db.AudioAsset{
		{
			ID:            "a-dual",
			SessionID:     "s-dual",
			Role:          "primary",
			ChannelLayout: "dual_me_remote",
			StartedAt:     "2026-12-14T11:00:00Z",
			DurationMs:    12000,
			StoragePath:   "archive/2026/12/raw.wav",
		},
	}
	dualSegs := []db.TranscriptSegment{
		{SessionID: "s-dual", AssetID: "a-dual", SpeakerLabel: "[我]", Channel: "left", StartMs: 0, EndMs: 4000},
		{SessionID: "s-dual", AssetID: "a-dual", SpeakerLabel: "spk_0", Channel: "right", StartMs: 5000, EndMs: 9000},
	}
	dualOut := filepath.Join(t.TempDir(), "dual-slices")
	if err := os.MkdirAll(dualOut, 0o755); err != nil {
		t.Fatalf("mkdir dualOut: %v", err)
	}
	dualSlices, err := ExtractSpeakerSlices(t.Context(), ffmpegBin, dataDir, dualSess, dualAssets, dualSegs, nil, dualOut)
	if err != nil {
		t.Fatalf("ExtractSpeakerSlices dual: %v", err)
	}
	if len(dualSlices) != 2 {
		t.Fatalf("expected 2 dual slices, got %d", len(dualSlices))
	}
	for _, sl := range dualSlices {
		p, err := ingest.ProbeAudio(context.Background(), sl.AudioPath)
		if err != nil {
			t.Fatalf("probe dual slice %s: %v", sl.SpeakerLabel, err)
		}
		if p.Channels != 1 || p.SampleRateHz != 16000 {
			t.Fatalf("dual slice %s probe = %+v, want 16kHz mono", sl.SpeakerLabel, p)
		}
		if sl.SpeakerLabel == "[我]" && !sl.IsLeftTrack {
			t.Fatalf("expected [我] dual slice to have IsLeftTrack=true")
		}
		if sl.SpeakerLabel == "spk_0" && sl.IsLeftTrack {
			t.Fatalf("expected right-channel spk_0 slice to have IsLeftTrack=false")
		}
	}
}

func TestSelectCleanSpansForAlignedExcludesUnalignedSegments(t *testing.T) {
	segs := []db.TranscriptSegment{
		{ID: 1, SpeakerLabel: "spk_9", StartMs: 0, EndMs: 1000},
		{ID: 2, SpeakerLabel: "spk_9", StartMs: 2000, EndMs: 12000},
		{ID: 3, SpeakerLabel: "spk_8", StartMs: 2000, EndMs: 4000},
	}
	if _, ok := SelectCleanSpansForAligned(segs, "spk_9", []dedup.AlignedSegmentPair{
		{ExternalSegmentID: 1, ExternalStartMs: 0, ExternalEndMs: 1000},
	}); ok {
		t.Fatal("expected <1500ms aligned span to return ok=false rather than borrowing unaligned segment 2")
	}

	sel, ok := SelectCleanSpansForAligned(segs, "spk_9", []dedup.AlignedSegmentPair{
		{ExternalSegmentID: 2, ExternalStartMs: 2000, ExternalEndMs: 8000},
	})
	if !ok {
		t.Fatal("expected aligned span after overlap subtraction + 150ms inward shrink (4150..7850 = 3700ms) to succeed")
	}
	if sel.TotalMs != 3700 || len(sel.Spans) != 1 || sel.Spans[0].SessionStartMs != 4150 || sel.Spans[0].SessionEndMs != 7850 {
		t.Fatalf("unexpected aligned selection: %+v", sel)
	}
}

func TestExtractorHardeningLabelsModelRedirectsAndTimeout(t *testing.T) {
	vecB64 := base64.StdEncoding.EncodeToString(EncodeVectorBlob([]float32{1, 0, 0, 0}))

	if _, err := decodeExtractResponse([]byte(`{"model_id":"m1","dim":4,"results":[{"speaker_label":"[我]","status":"ok","vector_f32_b64":"`+vecB64+`","speech_ms":5000}]}`), "m1", map[string]bool{"spk_0": true}); err == nil {
		t.Fatal("expected unrequested phantom [我] label to be rejected")
	}
	if _, err := decodeExtractResponse([]byte(`{"model_id":"m1","dim":4,"results":[{"speaker_label":"spk_0","status":"ok","vector_f32_b64":"`+vecB64+`","speech_ms":5000},{"speaker_label":"spk_0","status":"ok","vector_f32_b64":"`+vecB64+`","speech_ms":5000}]}`), "m1", map[string]bool{"spk_0": true}); err == nil {
		t.Fatal("expected duplicate speaker_label to be rejected")
	}

	for _, badURL := range []string{
		"ftp://127.0.0.1:8091",
		"http://user:pass@127.0.0.1:8091",
		"http://127.0.0.1:8091?foo=bar",
		"http://127.0.0.1:8091#frag",
	} {
		if _, err := NewHTTPExtractor(HTTPExtractorConfig{Endpoint: badURL, ModelID: "m1"}); err == nil {
			t.Fatalf("expected NewHTTPExtractor to reject %q", badURL)
		}
	}

	redirAudio := filepath.Join(t.TempDir(), "redir.ogg")
	if err := os.WriteFile(redirAudio, []byte("OggSredir"), 0o600); err != nil {
		t.Fatalf("write redir audio: %v", err)
	}
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/audio/speaker-embeddings":
			http.Redirect(w, r, "/other", http.StatusFound)
		case "/healthz":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","model_id":"wrong-model"}`))
		}
	}))
	defer redirSrv.Close()

	httpExt, err := NewHTTPExtractor(HTTPExtractorConfig{Endpoint: redirSrv.URL, ModelID: "expected-model"})
	if err != nil {
		t.Fatalf("NewHTTPExtractor: %v", err)
	}
	if _, err := httpExt.Extract(t.Context(), []SliceInput{{SpeakerLabel: "spk_0", AudioPath: redirAudio}}); err == nil {
		t.Fatal("expected HTTPExtractor to reject 3xx redirect")
	}
	if h := httpExt.Health(t.Context()); h.OK {
		t.Fatalf("expected Health to fail on model_id mismatch, got %+v", h)
	}

	if runtime.GOOS != "windows" {
		dir := t.TempDir()
		modelPath := filepath.Join(dir, "m.onnx")
		_ = os.WriteFile(modelPath, []byte("m"), 0o600)
		vadPath := filepath.Join(dir, "silero.onnx")
		_ = os.WriteFile(vadPath, []byte("v"), 0o600)
		hangScript := filepath.Join(dir, "hang.sh")
		_ = os.WriteFile(hangScript, []byte("#!/bin/sh\nsleep 30 &\nsleep 30\n"), 0o755)
		cliExt, err := NewCLIExtractor(CLIExtractorConfig{Bin: hangScript, ModelID: "m1", ModelPath: modelPath, VADModelPath: vadPath, Timeout: 200 * time.Millisecond})
		if err != nil {
			t.Fatalf("NewCLIExtractor: %v", err)
		}
		start := time.Now()
		if _, err := cliExt.Extract(t.Context(), []SliceInput{{SpeakerLabel: "spk_0", AudioPath: "/tmp/a.wav"}}); err == nil {
			t.Fatal("expected timeout error from hanging helper")
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("hanging grandchild stalled CLIExtractor timeout for %v", elapsed)
		}
	}
}

func writeTestPCM16WAV(t *testing.T, path string, sampleRate int, durSec float64) {
	t.Helper()
	numSamples := int(math.Round(float64(sampleRate) * durSec))
	dataSize := uint32(numSamples * 2)
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36)+dataSize)
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate*2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, dataSize)
	for i := range numSamples {
		v := int16(math.Sin(2*math.Pi*440*float64(i)/float64(sampleRate)) * 12000)
		_ = binary.Write(&buf, binary.LittleEndian, v)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write test wav %s: %v", path, err)
	}
}

func TestHTTPExtractorTranscodesWAVToOpusNeverSendsRIFF(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}

	dir := t.TempDir()
	wavPath := filepath.Join(dir, "spk_0.wav")
	writeTestPCM16WAV(t, wavPath, 16000, 2.0)
	// Also test a WAV file without .wav extension to verify RIFF magic detection.
	magicPath := filepath.Join(dir, "spk_1.bin")
	wavBytes, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatalf("read wav: %v", err)
	}
	if err := os.WriteFile(magicPath, wavBytes, 0o600); err != nil {
		t.Fatalf("write magic wav: %v", err)
	}

	vecB64 := base64.StdEncoding.EncodeToString(EncodeVectorBlob([]float32{1, 0, 0, 0}))
	var received map[string][]byte
	var filenames map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		received = make(map[string][]byte)
		filenames = make(map[string]string)
		for {
			p, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			b, _ := io.ReadAll(p)
			received[p.FormName()] = b
			filenames[p.FormName()] = p.FileName()
			_ = p.Close()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model_id":"wespeaker","dim":4,"results":[{"speaker_label":"spk_0","status":"ok","vector_f32_b64":"` + vecB64 + `","speech_ms":2000},{"speaker_label":"spk_1","status":"ok","vector_f32_b64":"` + vecB64 + `","speech_ms":2000}]}`))
	}))
	defer srv.Close()

	ext, err := NewHTTPExtractor(HTTPExtractorConfig{
		Endpoint:  srv.URL,
		FFmpegBin: ffmpegBin,
		Timeout:   15 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewHTTPExtractor: %v", err)
	}
	res, err := ext.Extract(t.Context(), []SliceInput{
		{SpeakerLabel: "spk_0", AudioPath: wavPath},
		{SpeakerLabel: "spk_1", AudioPath: magicPath},
	})
	if err != nil {
		t.Fatalf("Extract WAV slices over HTTP: %v", err)
	}
	if len(res.Results) != 2 {
		t.Fatalf("expected 2 results, got %+v", res.Results)
	}
	for _, field := range []string{"file_0", "file_1"} {
		payload := received[field]
		if len(payload) < 4 {
			t.Fatalf("%s empty payload", field)
		}
		if bytes.HasPrefix(payload, []byte("RIFF")) || bytes.HasPrefix(payload, []byte("RF64")) {
			t.Fatalf("%s uploaded raw WAV bytes over HTTP!", field)
		}
		if !bytes.HasPrefix(payload, []byte("OggS")) || !bytes.Contains(payload, []byte("OpusHead")) {
			t.Fatalf("%s expected OggS/OpusHead payload, got prefix %q", field, payload[:min(16, len(payload))])
		}
		if !strings.HasSuffix(filenames[field], ".ogg") {
			t.Fatalf("%s filename = %q, want .ogg suffix", field, filenames[field])
		}
		if len(payload) >= len(wavBytes) {
			t.Fatalf("%s opus payload (%d bytes) should be smaller than raw WAV (%d bytes)", field, len(payload), len(wavBytes))
		}
	}
}

func TestHTTPExtractorPreservesDialErrorAndTruncatedErrorStatus(t *testing.T) {
	audioFile := filepath.Join(t.TempDir(), "s.ogg")
	if err := os.WriteFile(audioFile, []byte("OggS-test-payload"), 0o600); err != nil {
		t.Fatalf("write slice: %v", err)
	}
	input := []SliceInput{{SpeakerLabel: "spk_0", AudioPath: audioFile}}

	// 1. Dial refused must preserve original network error, NOT io.ErrClosedPipe.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	dialExt, err := NewHTTPExtractor(HTTPExtractorConfig{
		Endpoint: "http://" + closedAddr,
		Timeout:  3 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewHTTPExtractor dial: %v", err)
	}
	_, dialErr := dialExt.Extract(t.Context(), input)
	if dialErr == nil {
		t.Fatal("expected dial error on closed port")
	}
	if errors.Is(dialErr, io.ErrClosedPipe) || strings.Contains(dialErr.Error(), "closed pipe") {
		t.Fatalf("dial failure was masked by pipe error: %v", dialErr)
	}
	if _, ok := errors.AsType[*net.OpError](dialErr); !ok {
		t.Fatalf("expected *net.OpError preserved in dial failure, got %T (%v)", dialErr, dialErr)
	}

	// 2. Truncated 400 and truncated 503 with Retry-After must still classify from headers.
	var statusCode atomic.Int32
	truncSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		code := int(statusCode.Load())
		if code == http.StatusBadRequest {
			_, _ = rw.WriteString("HTTP/1.1 400 Bad Request\r\nContent-Type: text/plain\r\nContent-Length: 500\r\n\r\npartial-bad-req")
		} else {
			_, _ = rw.WriteString("HTTP/1.1 503 Service Unavailable\r\nRetry-After: 42\r\nContent-Type: text/plain\r\nContent-Length: 500\r\n\r\noverloaded-trunc")
		}
		_ = rw.Flush()
		_ = conn.Close()
	}))
	defer truncSrv.Close()

	truncExt, err := NewHTTPExtractor(HTTPExtractorConfig{
		Endpoint: truncSrv.URL,
		Timeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewHTTPExtractor trunc: %v", err)
	}

	statusCode.Store(http.StatusBadRequest)
	_, err400 := truncExt.Extract(t.Context(), input)
	permErr, ok := errors.AsType[*PermanentError](err400)
	if !ok || permErr.StatusCode != http.StatusBadRequest || !strings.Contains(permErr.Error(), "partial-bad-req") {
		t.Fatalf("truncated 400: got (%T, %v), want *PermanentError(400) with partial body", err400, err400)
	}

	statusCode.Store(http.StatusServiceUnavailable)
	_, err503 := truncExt.Extract(t.Context(), input)
	retryErr, ok := errors.AsType[*RetryableHTTPError](err503)
	if !ok || retryErr.StatusCode != http.StatusServiceUnavailable || retryErr.RetryAfter != 42*time.Second || !strings.Contains(retryErr.Body, "overloaded-trunc") {
		t.Fatalf("truncated 503: got (%T, %+v), want *RetryableHTTPError(503, RetryAfter=42s) with partial body", err503, retryErr)
	}
}

func TestHTTPExtractorStalled503BodyRespectsShortErrorReadDeadline(t *testing.T) {
	origTimeout := errorBodyReadTimeout
	errorBodyReadTimeout = 150 * time.Millisecond
	t.Cleanup(func() { errorBodyReadTimeout = origTimeout })

	audioFile := filepath.Join(t.TempDir(), "s.ogg")
	if err := os.WriteFile(audioFile, []byte("OggS-test-payload"), 0o600); err != nil {
		t.Fatalf("write slice: %v", err)
	}

	releaseConn := make(chan struct{})
	t.Cleanup(func() { close(releaseConn) })

	stallSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 503 Service Unavailable\r\nRetry-After: 19\r\nContent-Type: text/plain\r\nContent-Length: 500\r\n\r\nstalled-503-body")
		_ = rw.Flush()
		<-releaseConn
	}))
	defer stallSrv.Close()

	ext, err := NewHTTPExtractor(HTTPExtractorConfig{
		Endpoint: stallSrv.URL,
		Timeout:  10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewHTTPExtractor: %v", err)
	}

	start := time.Now()
	_, err = ext.Extract(t.Context(), []SliceInput{{SpeakerLabel: "spk_0", AudioPath: audioFile}})
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("stalled 503 body consumed too much time: %v", elapsed)
	}
	retryErr, ok := errors.AsType[*RetryableHTTPError](err)
	if !ok || retryErr.StatusCode != http.StatusServiceUnavailable || retryErr.RetryAfter != 19*time.Second || !strings.Contains(retryErr.Body, "stalled-503-body") {
		t.Fatalf("stalled 503: got (%T, %+v), want *RetryableHTTPError(503, RetryAfter=19s) with partial body", err, retryErr)
	}
}

func TestHTTPExtractorWAVTranscodeWaitDelayOnHangingFFmpeg(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture requires unix")
	}
	dir := t.TempDir()
	wavPath := filepath.Join(dir, "spk_0.wav")
	writeTestPCM16WAV(t, wavPath, 16000, 1.0)

	hangFFmpeg := filepath.Join(dir, "hang-ffmpeg.sh")
	if err := os.WriteFile(hangFFmpeg, []byte("#!/bin/sh\nsleep 30 &\nsleep 30\n"), 0o755); err != nil {
		t.Fatalf("write hang-ffmpeg: %v", err)
	}

	ext, err := NewHTTPExtractor(HTTPExtractorConfig{
		Endpoint:  "http://127.0.0.1:1",
		FFmpegBin: hangFFmpeg,
		Timeout:   150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewHTTPExtractor: %v", err)
	}

	start := time.Now()
	if _, err := ext.Extract(t.Context(), []SliceInput{{SpeakerLabel: "spk_0", AudioPath: wavPath}}); err == nil {
		t.Fatal("expected timeout error from hanging ffmpeg transcode")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("hanging ffmpeg grandchild stalled transcode cancellation for %v", elapsed)
	}
}

func TestScoreGalleryCrossDeviceFusionNoSingleSampleVeto(t *testing.T) {
	query := []float32{1, 0, 0, 0}
	// 1 low-quality same-device (offline_bean) sample with cosine ~0.25
	// + 19 high-quality cross-device (desktop_macos) samples with cosine ~0.95.
	// Old same-device veto discarded all 19 desktop samples and returned 0.25 (unmatched).
	// New fusion scoring must preserve high confidence (~0.95).
	samples := make([]GallerySample, 0, 20)
	samples = append(samples, GallerySample{
		SpeakerID:   "spk-alice",
		DisplayName: "张三",
		SourceType:  "offline_bean",
		SessionID:   "s-bad",
		Vector:      []float32{0.25, 0.9682458, 0, 0},
	})
	for i := range 19 {
		samples = append(samples, GallerySample{
			SpeakerID:   "spk-alice",
			DisplayName: "张三",
			SourceType:  "desktop_macos",
			SessionID:   fmt.Sprintf("s-desk-%d", i),
			Vector:      []float32{0.95, 0.3122499, 0, 0},
		})
	}

	candidates := ScoreGallery(query, "offline_bean", samples, 3)
	if len(candidates) != 1 {
		t.Fatalf("expected 1 candidate, got %+v", candidates)
	}
	c := candidates[0]
	if c.SampleCount != 20 {
		t.Fatalf("SampleCount = %d, want 20", c.SampleCount)
	}
	if c.Score < 0.90 {
		t.Fatalf("single bad same-device sample vetoed 19 cross-device samples: score=%.4f", c.Score)
	}
	if c.SameDevice {
		t.Fatalf("expected SameDevice=false when cross-device samples carried the score")
	}

	decision := EvaluateMatch(query, "offline_bean", 8000, samples, nil, DefaultMatchThresholds())
	if decision.Action != ActionDraftRename || !decision.HighConfidence {
		t.Fatalf("expected high-confidence ActionDraftRename with 19 cross-device samples, got %+v", decision)
	}

	// Verify helper filters exclude self and current session cleanly.
	withSelf := append(samples,
		GallerySample{SpeakerID: "spk-self", DisplayName: "我", IsSelf: true, SourceType: "desktop_macos", SessionID: "s-self", Vector: []float32{1, 0, 0, 0}},
		GallerySample{SpeakerID: "spk-bob", DisplayName: "李四", SourceType: "offline_bean", SessionID: "s-cur", Vector: []float32{1, 0, 0, 0}},
	)
	noSelf := FilterGalleryExcludeSelf(withSelf)
	for _, s := range noSelf {
		if s.IsSelf {
			t.Fatalf("FilterGalleryExcludeSelf leaked self sample: %+v", s)
		}
	}
	noCur := FilterGalleryExcludeSession(withSelf, "s-cur")
	for _, s := range noCur {
		if s.SessionID == "s-cur" {
			t.Fatalf("FilterGalleryExcludeSession leaked current session sample: %+v", s)
		}
	}
}

func TestSelectCleanSpansChannelIsolation(t *testing.T) {
	// Dual-track: [我] on left (0..10s) overlaps completely with spk_0 on right (0..10s).
	// Because they are physically separated channels, left MUST NOT subtract right spans!
	// Meanwhile spk_1 on right (4..6s) DOES overlap spk_0 on right and MUST be subtracted.
	segs := []db.TranscriptSegment{
		{ID: 1, AssetID: "a1", SpeakerLabel: "[我]", Channel: "left", StartMs: 0, EndMs: 10000},
		{ID: 2, AssetID: "a1", SpeakerLabel: "spk_0", Channel: "right", StartMs: 0, EndMs: 10000},
		{ID: 3, AssetID: "a1", SpeakerLabel: "spk_1", Channel: "right", StartMs: 4000, EndMs: 6000},
	}

	selected := SelectCleanSpans(segs, []string{"[我]", "spk_0"})
	selMe, ok := selected["[我]"]
	if !ok || selMe.TotalMs != 9700 {
		t.Fatalf("left [我] must not be subtracted by right channel: ok=%v sel=%+v", ok, selMe)
	}

	selRemote, ok := selected["spk_0"]
	if !ok || selRemote.TotalMs != 7400 {
		t.Fatalf("right spk_0 should only subtract same-channel spk_1 (150..3850 + 6150..9850 = 7400ms), got ok=%v sel=%+v", ok, selRemote)
	}
	if len(selRemote.Spans) != 2 ||
		selRemote.Spans[0].SessionStartMs != 150 || selRemote.Spans[0].SessionEndMs != 3850 ||
		selRemote.Spans[1].SessionStartMs != 6150 || selRemote.Spans[1].SessionEndMs != 9850 {
		t.Fatalf("unexpected right spk_0 clean spans: %+v", selRemote.Spans)
	}
}

func TestRunRetroactiveMatchTxDismissedUpgradeSelfExcludeAndSpeakerIDRejection(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "retro.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	nowStr := "2026-12-14T12:00:00Z"
	aliceVec := EncodeVectorBlob([]float32{1, 0, 0, 0})
	aliceNear := EncodeVectorBlob([]float32{0.96, 0.28, 0, 0})
	selfVec := EncodeVectorBlob([]float32{0, 1, 0, 0})

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO speakers (id, display_name, is_self, created_at, updated_at)
			VALUES
				('spk-self', '我', 1, ?, ?),
				('spk-alice', '张三新名字', 0, ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		for _, s := range []struct {
			id, src, layout string
		}{
			{"s-gallery", "offline_bean", "mono_mixed"},
			{"s-dismissed", "offline_bean", "mono_mixed"},
			{"s-upgrade", "offline_bean", "mono_mixed"},
			{"s-dual-right", "desktop_macos", "dual_me_remote"},
			{"s-rejected-id", "offline_bean", "mono_mixed"},
			{"s-self-unfold", "offline_bean", "mono_mixed"},
		} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, 60000, 'done', ?, ?)
			`, s.id, s.id, s.src, nowStr, nowStr, nowStr, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
				VALUES (?, ?, 'primary', ?, ?, 'wav', ?, ?, 60000, ?, 100, 'archive/a.wav', '{}', ?)
			`, "a-"+s.id, s.id, s.src, s.layout, nowStr, nowStr, "sha-"+s.id, nowStr); err != nil {
				return err
			}
		}

		// Session speakers:
		// - s-dismissed: resolution_source = 'dismissed' -> must NEVER be resurrected
		// - s-upgrade: pending low-confidence draft -> must be upgraded to high-confidence
		// - s-dual-right: dual-track right channel matching selfVec -> must exclude is_self=1
		// - s-rejected-id: previously rejected spk-alice under old display_name '张三旧名' -> must stay rejected by speaker_id!
		// - s-self-unfold: only has its OWN verified sample in gallery (hypothetically) -> excluded by session_id
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, speaker_id, display_name, talk_duration_ms, turn_count, talk_ratio, resolution_source, confidence, confirmed_at, updated_at)
			VALUES
				('s-dismissed', 'spk_0', NULL, '', 10000, 1, 1.0, 'dismissed', 0, '', ?),
				('s-upgrade', 'spk_0', NULL, '', 10000, 1, 1.0, '', 0, '', ?),
				('s-dual-right', 'spk_0', NULL, '', 10000, 1, 1.0, '', 0, '', ?),
				('s-rejected-id', 'spk_0', NULL, '', 10000, 1, 1.0, '', 0, '', ?),
				('s-self-unfold', 'spk_0', NULL, '', 10000, 1, 1.0, '', 0, '', ?)
		`, nowStr, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}

		for _, e := range []db.SpeakerEmbedding{
			{ID: "e-gal-alice", SessionID: "s-gallery", SpeakerID: "spk-alice", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "m1", Dim: 4, VectorBlob: aliceVec, SpeechMs: 8000, QualityScore: 0.9, Verified: true, CreatedAt: nowStr},
			{ID: "e-gal-self", SessionID: "s-gallery", SpeakerID: "spk-self", SpeakerLabel: "[我]", SourceType: "desktop_macos", ModelID: "m1", Dim: 4, VectorBlob: selfVec, SpeechMs: 8000, QualityScore: 0.9, Verified: true, CreatedAt: nowStr},
			{ID: "e-dismissed", SessionID: "s-dismissed", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "m1", Dim: 4, VectorBlob: aliceNear, SpeechMs: 8000, QualityScore: 0.9, Verified: false, CreatedAt: nowStr},
			{ID: "e-upgrade", SessionID: "s-upgrade", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "m1", Dim: 4, VectorBlob: aliceNear, SpeechMs: 8000, QualityScore: 0.9, Verified: false, CreatedAt: nowStr},
			{ID: "e-dual-right", SessionID: "s-dual-right", SpeakerLabel: "spk_0", SourceType: "desktop_macos", ModelID: "m1", Dim: 4, VectorBlob: selfVec, SpeechMs: 8000, QualityScore: 0.9, Verified: false, CreatedAt: nowStr},
			{ID: "e-rej-id", SessionID: "s-rejected-id", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "m1", Dim: 4, VectorBlob: aliceNear, SpeechMs: 8000, QualityScore: 0.9, Verified: false, CreatedAt: nowStr},
			// Unfolded session has its own verified embedding from another label (e.g. cold-start), plus an unverified embedding with a unique vector.
			{ID: "e-self-own-ver", SessionID: "s-self-unfold", SpeakerID: "spk-self", SpeakerLabel: "spk_9", SourceType: "offline_bean", ModelID: "m1", Dim: 4, VectorBlob: EncodeVectorBlob([]float32{0, 0, 1, 0}), SpeechMs: 8000, QualityScore: 0.9, Verified: true, CreatedAt: nowStr},
			{ID: "e-self-unfold-u", SessionID: "s-self-unfold", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "m1", Dim: 4, VectorBlob: EncodeVectorBlob([]float32{0, 0, 1, 0}), SpeechMs: 8000, QualityScore: 0.9, Verified: false, CreatedAt: nowStr},
		} {
			if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, e, 0); err != nil {
				return err
			}
		}

		// Seed low-confidence pending draft on s-upgrade and rejected draft (by old name + speaker_id) on s-rejected-id.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
			VALUES
				('d-low', 's-upgrade', 'rename_speaker', '{"speaker_label":"spk_0","display_name":"张三新名字","speaker_id":"spk-alice","confidence":0.56,"band":"low","same_device":false}', 'spk_0 -> 张三新名字', 'low', 'pending_review', 'voiceprint', '{"display_name":""}', ?),
				('d-rej-old-name', 's-rejected-id', 'rename_speaker', '{"speaker_label":"spk_0","display_name":"张三旧名","speaker_id":"spk-alice"}', 'spk_0 -> 张三旧名', 'vp', 'rejected', 'voiceprint', '{"display_name":""}', ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed retro test: %v", err)
	}

	var created int
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		created, err = RunRetroactiveMatchTx(ctx, tx, "m1", DefaultMatchThresholds(), nowStr)
		return err
	}); err != nil {
		t.Fatalf("RunRetroactiveMatchTx: %v", err)
	}
	if created != 1 {
		t.Fatalf("expected exactly 1 upgraded draft (s-upgrade), got created=%d", created)
	}

	for _, zeroSess := range []string{"s-dismissed", "s-dual-right", "s-rejected-id", "s-self-unfold"} {
		var cnt int
		_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM edit_drafts WHERE session_id = ? AND status = 'pending_review'`, zeroSess).Scan(&cnt)
		if cnt != 0 {
			t.Fatalf("session %s expected 0 pending drafts, got %d", zeroSess, cnt)
		}
	}

	var upPayload string
	if err := store.Reader().QueryRowContext(ctx, `SELECT payload_json FROM edit_drafts WHERE session_id = 's-upgrade' AND status = 'pending_review'`).Scan(&upPayload); err != nil {
		t.Fatalf("query upgraded draft: %v", err)
	}
	var p RenameSpeakerDraftPayload
	if err := json.Unmarshal([]byte(upPayload), &p); err != nil {
		t.Fatalf("unmarshal upgraded draft: %v", err)
	}
	if p.Confidence < DefaultMatchThresholds().HighThreshold {
		t.Fatalf("expected low-confidence draft to be upgraded to high confidence (>=%.2f), got %+v", DefaultMatchThresholds().HighThreshold, p)
	}
}

func TestRetroactiveMatchUpgradesLowMarginPendingDraft(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "retro-margin.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	nowStr := "2026-12-15T10:00:00Z"
	aliceVec := EncodeVectorBlob([]float32{1, 0, 0, 0})

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO speakers (id, display_name, is_self, created_at, updated_at)
			VALUES ('spk-alice', 'Alice', 0, ?, ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES
				('s-gal', 'gallery', 'offline_bean', ?, ?, 10000, 'done', ?, ?),
				('s-low-margin', 'ambiguous', 'offline_bean', ?, ?, 10000, 'done', ?, ?),
				('s-high-margin', 'decisive', 'offline_bean', ?, ?, 10000, 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, speaker_id, display_name, talk_duration_ms, turn_count, talk_ratio, resolution_source, confidence, confirmed_at, updated_at)
			VALUES
				('s-low-margin', 'spk_0', NULL, '', 8000, 1, 1.0, '', 0, '', ?),
				('s-high-margin', 'spk_0', NULL, '', 8000, 1, 1.0, '', 0, '', ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		for _, e := range []db.SpeakerEmbedding{
			{ID: "e-gal", SessionID: "s-gal", SpeakerID: "spk-alice", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "m1", Dim: 4, VectorBlob: aliceVec, SpeechMs: 8000, QualityScore: 0.95, Verified: true, CreatedAt: nowStr},
			{ID: "e-low-m", SessionID: "s-low-margin", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "m1", Dim: 4, VectorBlob: aliceVec, SpeechMs: 8000, QualityScore: 0.95, Verified: false, CreatedAt: nowStr},
			{ID: "e-high-m", SessionID: "s-high-margin", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "m1", Dim: 4, VectorBlob: aliceVec, SpeechMs: 8000, QualityScore: 0.95, Verified: false, CreatedAt: nowStr},
		} {
			if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, e, 0); err != nil {
				return err
			}
		}

		// s-low-margin has score 0.85 >= HighThreshold(0.72), but margin 0.85-0.84=0.01 < MinMargin(0.08).
		// s-high-margin has score 0.90 and margin 0.90-0.60=0.30 >= MinMargin(0.08) -> must NOT be churned.
		lowMarginPayload := `{"speaker_label":"spk_0","display_name":"Alice","speaker_id":"spk-alice","confidence":0.85,"speech_ms":8000,"candidates":[{"speaker_id":"spk-alice","display_name":"Alice","score":0.85},{"speaker_id":"spk-bob","display_name":"Bob","score":0.84}]}`
		highMarginPayload := `{"speaker_label":"spk_0","display_name":"Alice","speaker_id":"spk-alice","confidence":0.90,"speech_ms":8000,"candidates":[{"speaker_id":"spk-alice","display_name":"Alice","score":0.90},{"speaker_id":"spk-bob","display_name":"Bob","score":0.60}]}`
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
			VALUES
				('d-low-margin', 's-low-margin', 'rename_speaker', ?, 'spk_0 -> Alice', 'low margin', 'pending_review', 'voiceprint', '{"display_name":""}', ?),
				('d-high-margin', 's-high-margin', 'rename_speaker', ?, 'spk_0 -> Alice', 'high margin', 'pending_review', 'voiceprint', '{"display_name":""}', ?)
		`, lowMarginPayload, nowStr, highMarginPayload, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed low-margin retro test: %v", err)
	}

	var created int
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		created, err = RunRetroactiveMatchTx(ctx, tx, "m1", DefaultMatchThresholds(), nowStr)
		return err
	}); err != nil {
		t.Fatalf("RunRetroactiveMatchTx: %v", err)
	}
	if created != 1 {
		t.Fatalf("expected exactly 1 upgraded draft (s-low-margin), got created=%d", created)
	}

	var lowID, lowPayload string
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT id, payload_json FROM edit_drafts WHERE session_id = 's-low-margin' AND status = 'pending_review'
	`).Scan(&lowID, &lowPayload); err != nil {
		t.Fatalf("query upgraded low-margin draft: %v", err)
	}
	if lowID == "d-low-margin" {
		t.Fatalf("low-margin draft was not replaced")
	}
	var p RenameSpeakerDraftPayload
	if err := json.Unmarshal([]byte(lowPayload), &p); err != nil {
		t.Fatalf("unmarshal upgraded payload: %v", err)
	}
	if p.Confidence < 0.99 || p.Margin < DefaultMatchThresholds().MinMargin {
		t.Fatalf("expected upgraded decisive payload, got %+v", p)
	}

	var highID string
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT id FROM edit_drafts WHERE session_id = 's-high-margin' AND status = 'pending_review'
	`).Scan(&highID); err != nil {
		t.Fatalf("query high-margin draft: %v", err)
	}
	if highID != "d-high-margin" {
		t.Fatalf("already high-confidence high-margin draft should not be churned, got id=%q", highID)
	}
}

func TestSelectCleanSpansInwardShrinkWordSnapAndMinDuration(t *testing.T) {
	t.Run("filters_sub_2s_after_150ms_shrink", func(t *testing.T) {
		segs := []db.TranscriptSegment{
			// 2299ms raw -> 1999ms after 150ms inward shrink on both ends (< 2000ms) -> filtered out.
			{SpeakerLabel: "spk_short", StartMs: 0, EndMs: 2299},
			// 2300ms raw -> 2000ms after 150ms inward shrink on both ends (>= 2000ms) -> kept.
			{SpeakerLabel: "spk_exact", StartMs: 5000, EndMs: 7300},
		}
		sel := SelectCleanSpans(segs, nil)
		if _, ok := sel["spk_short"]; ok {
			t.Fatalf("expected <2.0s post-shrink fragment to be filtered out, got %+v", sel["spk_short"])
		}
		got, ok := sel["spk_exact"]
		if !ok || len(got.Spans) != 1 || got.Spans[0].SessionStartMs != 5150 || got.Spans[0].SessionEndMs != 7150 || got.TotalMs != 2000 {
			t.Fatalf("unexpected spk_exact selection: ok=%v sel=%+v", ok, got)
		}
	})

	t.Run("snaps_to_word_boundaries_trimming_leading_trailing_noise", func(t *testing.T) {
		segs := []db.TranscriptSegment{
			// Leading silence 1000..1400 and trailing silence 5500..6000 -> trims cleanly to [1400, 5500].
			{
				SpeakerLabel: "spk_silence",
				StartMs:      1000,
				EndMs:        6000,
				WordsJSON:    `[{"text":"今天","start_ms":1400,"end_ms":2100},{"text":"我们","start_ms":2200,"end_ms":3500},{"text":"开会","start_ms":3600,"end_ms":5500}]`,
			},
			// Edge words straddling 150ms margin (1000..1300 and 5650..6000) -> snaps inward to [1320, 5600].
			{
				SpeakerLabel: "spk_edge_words",
				StartMs:      10000,
				EndMs:        15000,
				WordsJSON:    `[{"text":"嗯","start_ms":10000,"end_ms":10300},{"text":"方案","start_ms":10320,"end_ms":11500},{"text":"确认","start_ms":11600,"end_ms":14600},{"text":"啊","start_ms":14650,"end_ms":15000}]`,
			},
			// Long phrase words straddling margins -> preserves speech with 150ms margin [20150, 24850] instead of discarding.
			{
				SpeakerLabel: "spk_long_words",
				StartMs:      20000,
				EndMs:        25000,
				WordsJSON:    `[{"text":"第一段长句","start_ms":20000,"end_ms":22500},{"text":"第二段长句","start_ms":22550,"end_ms":25000}]`,
			},
			// Words only at noisy edges, no words inside safe window -> dropped.
			{
				SpeakerLabel: "spk_only_noise",
				StartMs:      30000,
				EndMs:        34000,
				WordsJSON:    `[{"text":"咳","start_ms":30000,"end_ms":30100},{"text":"嗯","start_ms":33900,"end_ms":34000}]`,
			},
			// Malformed words_json -> graceful fallback to 150ms inward shrink.
			{
				SpeakerLabel: "spk_bad_json",
				StartMs:      40000,
				EndMs:        44000,
				WordsJSON:    `not-valid-json`,
			},
		}

		sel := SelectCleanSpans(segs, nil)

		if got, ok := sel["spk_silence"]; !ok || len(got.Spans) != 1 || got.Spans[0].SessionStartMs != 1400 || got.Spans[0].SessionEndMs != 5500 {
			t.Fatalf("spk_silence = (%v, %+v), want [1400, 5500]", ok, got)
		}
		if got, ok := sel["spk_edge_words"]; !ok || len(got.Spans) != 1 || got.Spans[0].SessionStartMs != 10320 || got.Spans[0].SessionEndMs != 14600 {
			t.Fatalf("spk_edge_words = (%v, %+v), want [10320, 14600]", ok, got)
		}
		if got, ok := sel["spk_long_words"]; !ok || len(got.Spans) != 1 || got.Spans[0].SessionStartMs != 20150 || got.Spans[0].SessionEndMs != 24850 {
			t.Fatalf("spk_long_words = (%v, %+v), want [20150, 24850]", ok, got)
		}
		if _, ok := sel["spk_only_noise"]; ok {
			t.Fatalf("expected spk_only_noise to be filtered out, got %+v", sel["spk_only_noise"])
		}
		if got, ok := sel["spk_bad_json"]; !ok || len(got.Spans) != 1 || got.Spans[0].SessionStartMs != 40150 || got.Spans[0].SessionEndMs != 43850 {
			t.Fatalf("spk_bad_json = (%v, %+v), want fallback [40150, 43850]", ok, got)
		}
	})
}

func TestSelectCleanSpansOverlappingSameSpeakerAndNegativeStart(t *testing.T) {
	t.Run("merges_overlapping_same_speaker_segments_without_audio_duplication", func(t *testing.T) {
		segs := []db.TranscriptSegment{
			{AssetID: "a1", SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 0, EndMs: 10000},
			{AssetID: "a1", SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 2000, EndMs: 14000},
			{AssetID: "a1", SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 3000, EndMs: 7000},
		}
		sel := SelectCleanSpans(segs, nil)
		got, ok := sel["spk_0"]
		if !ok {
			t.Fatalf("expected spk_0 selection, got %+v", sel)
		}
		if len(got.Spans) != 1 {
			t.Fatalf("expected 1 merged span, got %+v", got.Spans)
		}
		if got.Spans[0].SessionStartMs != 150 || got.Spans[0].SessionEndMs != 13850 || got.TotalMs != 13700 {
			t.Fatalf("unexpected merged span: %+v", got)
		}
	})

	t.Run("overlapping_same_speaker_with_other_speaker_cut_stays_disjoint", func(t *testing.T) {
		segs := []db.TranscriptSegment{
			{AssetID: "a1", SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 0, EndMs: 10000},
			{AssetID: "a1", SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 2000, EndMs: 14000},
			{AssetID: "a1", SpeakerLabel: "spk_1", Channel: "mixed", StartMs: 5000, EndMs: 7000},
		}
		sel := SelectCleanSpans(segs, nil)
		got, ok := sel["spk_0"]
		if !ok || len(got.Spans) != 2 {
			t.Fatalf("expected 2 non-overlapping spans for spk_0, got ok=%v sel=%+v", ok, got)
		}
		if got.Spans[0].SessionStartMs != 150 || got.Spans[0].SessionEndMs != 4850 ||
			got.Spans[1].SessionStartMs != 7150 || got.Spans[1].SessionEndMs != 13850 {
			t.Fatalf("unexpected spans around interruption: %+v", got.Spans)
		}
		if got.TotalMs != (4850-150)+(13850-7150) {
			t.Fatalf("TotalMs = %d, want %d", got.TotalMs, (4850-150)+(13850-7150))
		}
	})

	t.Run("overlapping_same_speaker_across_different_assets_trims_instead_of_extending_asset", func(t *testing.T) {
		segs := []db.TranscriptSegment{
			{AssetID: "a1", SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 0, EndMs: 10000},
			{AssetID: "a2", SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 2000, EndMs: 14000},
		}
		sel := SelectCleanSpans(segs, nil)
		got, ok := sel["spk_0"]
		if !ok || len(got.Spans) != 2 {
			t.Fatalf("expected 2 disjoint per-asset spans, got ok=%v sel=%+v", ok, got)
		}
		if got.Spans[0].AssetID != "a1" || got.Spans[0].SessionStartMs != 150 || got.Spans[0].SessionEndMs != 9850 {
			t.Fatalf("unexpected first asset span: %+v", got.Spans[0])
		}
		if got.Spans[1].AssetID != "a2" || got.Spans[1].SessionStartMs != 9850 || got.Spans[1].SessionEndMs != 13850 {
			t.Fatalf("unexpected trimmed second asset span: %+v", got.Spans[1])
		}
	})

	t.Run("clamps_negative_start_ms_and_drops_fully_negative_segments", func(t *testing.T) {
		segs := []db.TranscriptSegment{
			{AssetID: "a1", SpeakerLabel: "spk_neg", Channel: "mixed", StartMs: -983, EndMs: 9908},
			{AssetID: "a1", SpeakerLabel: "spk_dead", Channel: "mixed", StartMs: -5000, EndMs: -1000},
		}
		sel := SelectCleanSpans(segs, nil)
		if _, ok := sel["spk_dead"]; ok {
			t.Fatalf("fully negative segment must be ignored, got %+v", sel["spk_dead"])
		}
		got, ok := sel["spk_neg"]
		if !ok || len(got.Spans) != 1 {
			t.Fatalf("expected 1 clamped span for spk_neg, got ok=%v sel=%+v", ok, got)
		}
		if got.Spans[0].SessionStartMs != 150 || got.Spans[0].SessionEndMs != 9758 {
			t.Fatalf("unexpected clamped span: %+v", got.Spans[0])
		}
	})

	t.Run("aligned_sibling_dedupes_overlapping_same_speaker_and_clamps_negative_start", func(t *testing.T) {
		segs := []db.TranscriptSegment{
			{ID: 1, AssetID: "a1", SpeakerLabel: "spk_9", Channel: "mixed", StartMs: -500, EndMs: 8000},
			{ID: 2, AssetID: "a1", SpeakerLabel: "spk_9", Channel: "mixed", StartMs: 2000, EndMs: 12000},
		}
		aligned := []dedup.AlignedSegmentPair{
			{ExternalSegmentID: 1, ExternalStartMs: -500, ExternalEndMs: 8000},
			{ExternalSegmentID: 2, ExternalStartMs: 2000, ExternalEndMs: 12000},
		}
		got, ok := SelectCleanSpansForAligned(segs, "spk_9", aligned)
		if !ok || len(got.Spans) != 1 {
			t.Fatalf("expected 1 merged clamped aligned span, got ok=%v sel=%+v", ok, got)
		}
		if got.Spans[0].SessionStartMs != 150 || got.Spans[0].SessionEndMs != 11850 || got.TotalMs != 11700 {
			t.Fatalf("unexpected aligned selection: %+v", got)
		}
	})
}

func TestCLIExtractorPassesONNXThreadsAndEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub test")
	}
	dir := t.TempDir()
	capturePath := filepath.Join(dir, "captured.txt")
	stubBin := filepath.Join(dir, "fake-onnx-helper")
	vecB64 := base64.StdEncoding.EncodeToString(EncodeVectorBlob([]float32{1, 0, 0, 0}))
	script := "#!/bin/sh\n" +
		"printf 'ARGS=%s\\nOMP=%s\\nORT_INTRA=%s\\nORT_INTER=%s\\nHEARD_ONNX_THREADS=%s\\n' \"$*\" \"$OMP_NUM_THREADS\" \"$ORT_INTRA_OP_NUM_THREADS\" \"$ORT_INTER_OP_NUM_THREADS\" \"$HEARD_ONNX_THREADS\" > " + capturePath + "\n" +
		"echo '{\"model_id\":\"wespeaker-cnceleb-resnet34-lm-v1\",\"dim\":4,\"results\":[{\"speaker_label\":\"spk_0\",\"status\":\"ok\",\"vector_f32_b64\":\"" + vecB64 + "\",\"speech_ms\":5000,\"window_count\":1,\"quality_score\":0.9}]}'\n"
	if err := os.WriteFile(stubBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub: %v", err)
	}
	modelPath := filepath.Join(dir, "cnceleb_resnet34_LM.onnx")
	vadPath := filepath.Join(dir, "silero_vad.onnx")
	wavPath := filepath.Join(dir, "spk0.wav")
	for _, p := range []string{modelPath, vadPath, wavPath} {
		if err := os.WriteFile(p, []byte("stub"), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	t.Setenv("OMP_NUM_THREADS", "1")
	t.Setenv("ORT_INTRA_OP_NUM_THREADS", "1")
	t.Setenv("ORT_INTER_OP_NUM_THREADS", "4")

	ext, err := NewCLIExtractor(CLIExtractorConfig{
		Bin:          stubBin,
		ModelID:      "wespeaker-cnceleb-resnet34-lm-v1",
		ModelPath:    modelPath,
		VADModelPath: vadPath,
		Threads:      2,
	})
	if err != nil {
		t.Fatalf("NewCLIExtractor: %v", err)
	}
	res, err := ext.Extract(t.Context(), []SliceInput{{SpeakerLabel: "spk_0", AudioPath: wavPath}})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if res.ModelID != "wespeaker-cnceleb-resnet34-lm-v1" || len(res.Results) != 1 || res.Results[0].Status != StatusOK {
		t.Fatalf("unexpected Extract result: %+v", res)
	}
	raw, err := os.ReadFile(capturePath)
	if err != nil {
		t.Fatalf("read capture: %v", err)
	}
	captured := string(raw)
	for _, want := range []string{"--threads 2", "OMP=2", "ORT_INTRA=2", "ORT_INTER=1", "HEARD_ONNX_THREADS=2"} {
		if !strings.Contains(captured, want) {
			t.Fatalf("captured helper invocation missing %q:\n%s", want, captured)
		}
	}
}
