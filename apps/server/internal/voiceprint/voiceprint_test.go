package voiceprint

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	json "encoding/json/v2"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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

	mismatchExt, _ := NewCLIExtractor(CLIExtractorConfig{Bin: mockScript, ModelID: "other-model-v2", ModelPath: modelPath})
	if _, err := mismatchExt.Extract(t.Context(), []SliceInput{{SpeakerLabel: "spk_0", AudioPath: "/tmp/a.wav"}, {SpeakerLabel: "spk_1", AudioPath: "/tmp/b.wav"}}); err == nil || !strings.Contains(err.Error(), "model_id") {
		t.Fatalf("expected model_id mismatch error, got %v", err)
	}

	badScript := filepath.Join(dir, "bad-helper.sh")
	badB64 := base64.StdEncoding.EncodeToString([]byte{0, 0, 0, 0, 0, 0, 0, 0})
	if err := os.WriteFile(badScript, []byte("#!/bin/sh\necho '{\"model_id\":\"m\",\"dim\":4,\"results\":[{\"speaker_label\":\"spk_0\",\"status\":\"ok\",\"vector_f32_b64\":\""+badB64+"\",\"speech_ms\":5000}]}'\n"), 0o755); err != nil {
		t.Fatalf("write bad helper: %v", err)
	}
	badExt, _ := NewCLIExtractor(CLIExtractorConfig{Bin: badScript, ModelID: "m", ModelPath: modelPath})
	if _, err := badExt.Extract(t.Context(), []SliceInput{{SpeakerLabel: "spk_0", AudioPath: "/tmp/a.wav"}}); err == nil {
		t.Fatal("expected dim mismatch error from bad helper")
	}
}

func TestHTTPExtractor(t *testing.T) {
	vecB64 := base64.StdEncoding.EncodeToString(EncodeVectorBlob([]float32{0, 1, 0, 0}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/healthz":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","model_id":"sidecar-v1"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/embed":
			var req rawExtractManifest
			if err := json.UnmarshalRead(r.Body, &req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if len(req.Slices) != 1 || req.Slices[0].SpeakerLabel != "spk_0" {
				http.Error(w, "unexpected slices", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model_id":"sidecar-v1","dim":4,"results":[{"speaker_label":"spk_0","status":"ok","vector_f32_b64":"` + vecB64 + `","speech_ms":12000,"window_count":2,"quality_score":0.91}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ext, err := NewHTTPExtractor(HTTPExtractorConfig{
		Endpoint: srv.URL,
		ModelID:  "sidecar-v1",
		Timeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewHTTPExtractor: %v", err)
	}

	h := ext.Health(t.Context())
	if !h.OK || h.Mode != "http" || h.ModelID != "sidecar-v1" {
		t.Fatalf("unexpected HTTP health: %+v", h)
	}

	res, err := ext.Extract(t.Context(), []SliceInput{
		{SpeakerLabel: "spk_0", AudioPath: "/tmp/s0.wav", SourceType: "desktop_macos"},
	})
	if err != nil {
		t.Fatalf("HTTP Extract: %v", err)
	}
	if res.ModelID != "sidecar-v1" || res.Dim != 4 || len(res.Results) != 1 || res.Results[0].Vector[1] < 0.99 {
		t.Fatalf("unexpected HTTP extract response: %+v", res)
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
	if len(s0.Spans) != 2 || s0.TotalMs != 8000 {
		t.Fatalf("spk_0 spans = %+v, total = %d, want 2 spans totaling 8000ms", s0.Spans, s0.TotalMs)
	}
	if s0.Spans[0].SessionStartMs != 0 || s0.Spans[0].SessionEndMs != 4000 || s0.Spans[1].SessionStartMs != 6000 || s0.Spans[1].SessionEndMs != 10000 {
		t.Fatalf("unexpected spk_0 clean spans: %+v", s0.Spans)
	}

	s1, ok := sel["spk_1"]
	if !ok {
		t.Fatal("missing spk_1 selection")
	}
	if len(s1.Spans) != 1 || s1.TotalMs != 10000 || s1.SampleStartMs != 15000 || s1.SampleEndMs != 25000 {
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
	if len(slices) != 1 || slices[0].SpeakerLabel != "spk_0" || slices[0].SelectedMs != 5000 {
		t.Fatalf("unexpected raw offset slices: %+v", slices)
	}
	probe, err := ingest.ProbeAudio(t.Context(), slices[0].AudioPath)
	if err != nil {
		t.Fatalf("probe rendered slice: %v", err)
	}
	if probe.Channels != 1 || probe.SampleRateHz != 16000 || probe.DurationMs < 4500 || probe.DurationMs > 5500 {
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
		if len(oggSlices) != 1 || oggSlices[0].SelectedMs != 4000 {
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
		if onsetMs < 0 || math.Abs(onsetMs-1000.0) >= 50.0 {
			t.Fatalf("ogg voiceprint slice tone onset = %.2f ms, want 1000 ms (<50ms drift)", onsetMs)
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
		t.Fatal("expected aligned span after overlap subtraction (4000..8000 = 4000ms) to succeed")
	}
	if sel.TotalMs != 4000 || len(sel.Spans) != 1 || sel.Spans[0].SessionStartMs != 4000 || sel.Spans[0].SessionEndMs != 8000 {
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

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/embed":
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
	if _, err := httpExt.Extract(t.Context(), []SliceInput{{SpeakerLabel: "spk_0", AudioPath: "/tmp/a.wav"}}); err == nil {
		t.Fatal("expected HTTPExtractor to reject 3xx redirect")
	}
	if h := httpExt.Health(t.Context()); h.OK {
		t.Fatalf("expected Health to fail on model_id mismatch, got %+v", h)
	}

	if runtime.GOOS != "windows" {
		dir := t.TempDir()
		modelPath := filepath.Join(dir, "m.onnx")
		_ = os.WriteFile(modelPath, []byte("m"), 0o600)
		hangScript := filepath.Join(dir, "hang.sh")
		_ = os.WriteFile(hangScript, []byte("#!/bin/sh\nsleep 30 &\nsleep 30\n"), 0o755)
		cliExt, err := NewCLIExtractor(CLIExtractorConfig{Bin: hangScript, ModelID: "m1", ModelPath: modelPath, Timeout: 200 * time.Millisecond})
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
