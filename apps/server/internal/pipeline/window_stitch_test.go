package pipeline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

func TestParseWindowSpeakerLabel(t *testing.T) {
	valid := []struct {
		in    string
		win   int
		local string
	}{
		{"w0_spk_0", 0, "spk_0"},
		{"w1_spk_1", 1, "spk_1"},
		{"w12_Speaker A", 12, "Speaker A"},
		{" w2_spk_3 ", 2, "spk_3"},
	}
	for _, tc := range valid {
		win, local, ok := parseWindowSpeakerLabel(tc.in)
		if !ok || win != tc.win || local != tc.local {
			t.Errorf("parseWindowSpeakerLabel(%q) = (%d, %q, %v), want (%d, %q, true)", tc.in, win, local, ok, tc.win, tc.local)
		}
	}

	invalid := []string{
		"",
		"spk_0",
		"[我]",
		"w_spk_0",
		"w0_",
		"w01_spk_0",
		"w-1_spk_0",
		"c1_spk_0",
		"window0_spk_0",
	}
	for _, in := range invalid {
		if win, local, ok := parseWindowSpeakerLabel(in); ok {
			t.Errorf("parseWindowSpeakerLabel(%q) = (%d, %q, true), want false", in, win, local)
		}
	}
}

func TestMatchWindowSpeakersCoreRules(t *testing.T) {
	vecA := []float32{1, 0, 0, 0}
	vecB := []float32{0, 1, 0, 0}
	vecC := []float32{0, 0, 1, 0}

	// 1. Same un-enrolled strangers across 3 windows with swapped local IDs + new guest entering in w1.
	samples := []WindowSpeakerEmbedding{
		{Label: "w0_spk_0", WindowIndex: 0, Vector: vecA, SpeechMs: 5000, QualityScore: 0.9},
		{Label: "w0_spk_1", WindowIndex: 0, Vector: vecB, SpeechMs: 5000, QualityScore: 0.9},
		// Window 1: speaker B is w1_spk_0, speaker A is w1_spk_1, new guest C is w1_spk_2
		{Label: "w1_spk_0", WindowIndex: 1, Vector: []float32{0.05, 0.99, 0, 0}, SpeechMs: 4000, QualityScore: 0.9},
		{Label: "w1_spk_1", WindowIndex: 1, Vector: []float32{0.99, 0.05, 0, 0}, SpeechMs: 4000, QualityScore: 0.9},
		{Label: "w1_spk_2", WindowIndex: 1, Vector: vecC, SpeechMs: 4000, QualityScore: 0.9},
		// Window 2: guest C is w2_spk_0, speaker A is w2_spk_1
		{Label: "w2_spk_0", WindowIndex: 2, Vector: []float32{0, 0.05, 0.99, 0}, SpeechMs: 3500, QualityScore: 0.9},
		{Label: "w2_spk_1", WindowIndex: 2, Vector: []float32{0.98, 0, 0.05, 0}, SpeechMs: 3500, QualityScore: 0.9},
	}

	remap := MatchWindowSpeakers(samples, DefaultWindowStitchThreshold)
	want := map[string]string{
		"w1_spk_0": "w0_spk_1",
		"w1_spk_1": "w0_spk_0",
		"w2_spk_0": "w1_spk_2",
		"w2_spk_1": "w0_spk_0",
	}
	if len(remap) != len(want) {
		t.Fatalf("remap = %v, want %v", remap, want)
	}
	for k, v := range want {
		if remap[k] != v {
			t.Errorf("remap[%q] = %q, want %q", k, remap[k], v)
		}
	}

	// 2. Same-window speakers NEVER merge even with identical vectors (cos=1.0),
	// and never transitively merge through a window-1 bridge speaker.
	sameWin := []WindowSpeakerEmbedding{
		{Label: "w0_spk_0", WindowIndex: 0, Vector: vecA, SpeechMs: 5000},
		{Label: "w0_spk_1", WindowIndex: 0, Vector: vecA, SpeechMs: 5000},
		{Label: "w1_spk_0", WindowIndex: 1, Vector: vecA, SpeechMs: 5000},
	}
	sameRemap := MatchWindowSpeakers(sameWin, 0.72)
	if _, ok := sameRemap["w0_spk_0"]; ok {
		t.Fatalf("w0_spk_0 must not be remapped: %v", sameRemap)
	}
	if _, ok := sameRemap["w0_spk_1"]; ok {
		t.Fatalf("w0_spk_1 must not merge with w0_spk_0: %v", sameRemap)
	}
	if sameRemap["w1_spk_0"] != "w0_spk_0" {
		t.Fatalf("expected deterministic w1_spk_0 -> w0_spk_0, got %v", sameRemap)
	}

	// 3. One-to-one exclusivity: two window-1 speakers both close to w0_spk_0 -> only the closest merges.
	exclusive := []WindowSpeakerEmbedding{
		{Label: "w0_spk_0", WindowIndex: 0, Vector: []float32{1, 0, 0, 0}, SpeechMs: 5000},
		{Label: "w1_spk_0", WindowIndex: 1, Vector: []float32{0.80, 0.60, 0, 0}, SpeechMs: 5000}, // cos = 0.80
		{Label: "w1_spk_1", WindowIndex: 1, Vector: []float32{0.95, 0.31225, 0, 0}, SpeechMs: 5000}, // cos = 0.95
	}
	exRemap := MatchWindowSpeakers(exclusive, 0.72)
	if len(exRemap) != 1 || exRemap["w1_spk_1"] != "w0_spk_0" {
		t.Fatalf("expected exclusive match only for higher-similarity w1_spk_1 -> w0_spk_0, got %v", exRemap)
	}

	// 4. Threshold boundary: cosine below 0.72 does not merge; multi-window drift blocked by seed check.
	// vec0 = (1, 0), vec1 = (0.8, 0.6) [cos(0,1)=0.8], vec2 = (0.5, 0.866) [cos(1,2)=0.92, cos(0,2)=0.50 < 0.72].
	drift := []WindowSpeakerEmbedding{
		{Label: "w0_spk_0", WindowIndex: 0, Vector: []float32{1, 0}, SpeechMs: 5000},
		{Label: "w1_spk_0", WindowIndex: 1, Vector: []float32{0.8, 0.6}, SpeechMs: 5000},
		{Label: "w2_spk_0", WindowIndex: 2, Vector: []float32{0.5, 0.8660254}, SpeechMs: 5000},
	}
	driftRemap := MatchWindowSpeakers(drift, 0.72)
	if driftRemap["w1_spk_0"] != "w0_spk_0" {
		t.Fatalf("expected w1_spk_0 -> w0_spk_0, got %v", driftRemap)
	}
	if _, merged := driftRemap["w2_spk_0"]; merged {
		t.Fatalf("chaining drift should be rejected when cos(w2, w0_seed) < 0.72: %v", driftRemap)
	}

	// 5. Insufficient speech (< MinUsableSpeechMs) is ignored cleanly.
	short := []WindowSpeakerEmbedding{
		{Label: "w0_spk_0", WindowIndex: 0, Vector: vecA, SpeechMs: 5000},
		{Label: "w1_spk_0", WindowIndex: 1, Vector: vecA, SpeechMs: voiceprint.MinUsableSpeechMs - 1},
	}
	if got := MatchWindowSpeakers(short, 0.72); len(got) != 0 {
		t.Fatalf("expected short-speech speaker skipped, got %v", got)
	}
}

func TestWindowStitchProperties(t *testing.T) {
	rng := rand.New(rand.NewPCG(106, 20261228))
	const trials = 500
	const dim = 16

	randomUnitVec := func() []float32 {
		v := make([]float32, dim)
		for i := range v {
			v[i] = float32(rng.NormFloat64())
		}
		norm, err := voiceprint.NormalizeL2(v)
		if err != nil {
			v[0] = 1
			return v
		}
		return norm
	}

	perturbVec := func(base []float32, noiseScale float64) []float32 {
		v := make([]float32, len(base))
		for i, x := range base {
			v[i] = x + float32(rng.NormFloat64()*noiseScale)
		}
		norm, err := voiceprint.NormalizeL2(v)
		if err != nil {
			return slices.Clone(base)
		}
		return norm
	}

	for trial := range trials {
		numWindows := 2 + rng.IntN(4) // 2..5 windows
		numProtos := 2 + rng.IntN(4)  // 2..5 underlying speakers
		protos := make([][]float32, numProtos)
		for i := range protos {
			protos[i] = randomUnitVec()
		}

		var (
			samples []WindowSpeakerEmbedding
			segs    []provider.ASRSegment
		)
		byWinLabels := make(map[int][]string)
		cursorMs := int64(0)

		for w := range numWindows {
			numSpk := 1 + rng.IntN(5) // 1..5 speakers per window
			for s := range numSpk {
				lbl := fmt.Sprintf("w%d_spk_%d", w, s)
				byWinLabels[w] = append(byWinLabels[w], lbl)
				var vec []float32
				switch rng.IntN(4) {
				case 0, 1:
					// Shared prototype with mild noise (may collide even within same window to test adversarial invariance).
					vec = perturbVec(protos[rng.IntN(numProtos)], 0.12)
				case 2:
					// Shared prototype with heavier noise (near threshold).
					vec = perturbVec(protos[rng.IntN(numProtos)], 0.45)
				default:
					vec = randomUnitVec()
				}
				speechMs := voiceprint.MinUsableSpeechMs + int64(rng.IntN(10000))
				samples = append(samples, WindowSpeakerEmbedding{
					Label:        lbl,
					WindowIndex:  w,
					Vector:       vec,
					SpeechMs:     speechMs,
					QualityScore: 0.7 + rng.Float64()*0.3,
				})

				startMs := cursorMs + int64(rng.IntN(300))
				endMs := startMs + 2000 + int64(rng.IntN(4000))
				cursorMs = endMs + 100
				midMs := (startMs + endMs) / 2
				segs = append(segs, provider.ASRSegment{
					StartMs:    startMs,
					EndMs:      endMs,
					Speaker:    lbl,
					Text:       fmt.Sprintf("utterance %d-%d", w, s),
					Confidence: 0.9,
					Words: []provider.ASRWord{
						{Text: "hello", StartMs: startMs, EndMs: midMs, Speaker: lbl, Confidence: 0.91},
						{Text: "world", StartMs: midMs, EndMs: endMs, Speaker: lbl, Confidence: 0.89},
					},
				})
			}
		}

		threshold := 0.72
		remap := MatchWindowSpeakers(samples, threshold)

		// Property 1: Same-window speakers NEVER map to the same final label.
		for w, lbls := range byWinLabels {
			finalSeen := make(map[string]string, len(lbls))
			for _, lbl := range lbls {
				finalLbl := lbl
				if mapped, ok := remap[lbl]; ok {
					finalLbl = mapped
				}
				if prev, dup := finalSeen[finalLbl]; dup {
					t.Fatalf("trial %d: same-window collision in window %d: %q and %q both mapped to %q (remap=%v)",
						trial, w, prev, lbl, finalLbl, remap)
				}
				finalSeen[finalLbl] = lbl
			}
		}

		// Property 2: Every remapped target belongs to a strictly earlier window and is itself canonical (not remapped).
		for src, dst := range remap {
			srcWin, _, ok1 := parseWindowSpeakerLabel(src)
			dstWin, _, ok2 := parseWindowSpeakerLabel(dst)
			if !ok1 || !ok2 || dstWin >= srcWin {
				t.Fatalf("trial %d: invalid remap direction %q (w%d) -> %q (w%d)", trial, src, srcWin, dst, dstWin)
			}
			if _, chained := remap[dst]; chained {
				t.Fatalf("trial %d: remap target %q is itself remapped (non-canonical chain): %v", trial, dst, remap)
			}
		}

		// Property 3: Order-independence (shuffling input samples yields identical remap).
		shuffled := slices.Clone(samples)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		remapShuffled := MatchWindowSpeakers(shuffled, threshold)
		if len(remapShuffled) != len(remap) {
			t.Fatalf("trial %d: non-deterministic remap length after shuffle: %v vs %v", trial, remapShuffled, remap)
		}
		for k, v := range remap {
			if remapShuffled[k] != v {
				t.Fatalf("trial %d: non-deterministic remap[%q]=%q vs %q", trial, k, remapShuffled[k], v)
			}
		}

		// Property 4: ApplyWindowSpeakerStitch preserves timestamps/text/confidence, updates words consistently, and is idempotent.
		stitched := ApplyWindowSpeakerStitch(segs, remap)
		stitchedTwice := ApplyWindowSpeakerStitch(stitched, remap)
		if len(stitched) != len(segs) {
			t.Fatalf("trial %d: len mismatch %d vs %d", trial, len(stitched), len(segs))
		}
		for i := range segs {
			orig := segs[i]
			got := stitched[i]
			got2 := stitchedTwice[i]
			if got.StartMs != orig.StartMs || got.EndMs != orig.EndMs || got.Text != orig.Text || got.Confidence != orig.Confidence {
				t.Fatalf("trial %d seg[%d]: metadata/timestamps mutated: orig=%+v got=%+v", trial, i, orig, got)
			}
			if got.Speaker != got2.Speaker {
				t.Fatalf("trial %d seg[%d]: stitch not idempotent: %q vs %q", trial, i, got.Speaker, got2.Speaker)
			}
			if len(got.Words) != len(orig.Words) {
				t.Fatalf("trial %d seg[%d]: word count mutated", trial, i)
			}
			for wi := range orig.Words {
				ow, gw, gw2 := orig.Words[wi], got.Words[wi], got2.Words[wi]
				if gw.StartMs != ow.StartMs || gw.EndMs != ow.EndMs || gw.Text != ow.Text || gw.Confidence != ow.Confidence {
					t.Fatalf("trial %d seg[%d] word[%d]: word timestamps mutated: orig=%+v got=%+v", trial, i, wi, ow, gw)
				}
				if gw.Speaker != got.Speaker || gw.Speaker != gw2.Speaker {
					t.Fatalf("trial %d seg[%d] word[%d]: word speaker %q out of sync with seg %q", trial, i, wi, gw.Speaker, got.Speaker)
				}
			}
		}
	}
}

type stubStitchExtractor struct {
	mu       sync.Mutex
	calls    int
	slices   [][]voiceprint.SliceInput
	extractF func(ctx context.Context, slices []voiceprint.SliceInput) (voiceprint.ExtractResponse, error)
}

func (s *stubStitchExtractor) Extract(ctx context.Context, slices []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
	s.mu.Lock()
	s.calls++
	cp := make([]voiceprint.SliceInput, len(slices))
	copy(cp, slices)
	s.slices = append(s.slices, cp)
	fn := s.extractF
	s.mu.Unlock()
	return fn(ctx, slices)
}

func (s *stubStitchExtractor) Health(context.Context) voiceprint.HealthStatus {
	return voiceprint.HealthStatus{OK: true, Mode: "cli", ModelID: "wespeaker-test-v1"}
}

func TestWorkerMultiWindowCrossWindowVoiceprintStitchSingleAndDualTrack(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}

	ctx := t.Context()

	t.Run("single_track_three_windows_stitches_strangers_and_preserves_word_timestamps", func(t *testing.T) {
		dataDir := t.TempDir()
		store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		defer store.Close()

		ingSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil,
			ingest.WithContinuousAudio(ingest.ContinuousAudioConfig{Enabled: false}))
		if err != nil {
			t.Fatalf("ingest.NewService: %v", err)
		}

		// 18-second mono WAV split into 3 windows (~6s each) via SingleTrackMaxWindow=6.5s.
		wavPath := filepath.Join(t.TempDir(), "long_18s.wav")
		synthesizeMonoToneWAV(t, wavPath, 16000, 18.0, 440)
		wavBytes, err := os.ReadFile(wavPath)
		if err != nil {
			t.Fatalf("read wav: %v", err)
		}
		sum := sha256.Sum256(wavBytes)
		durMs := int64(18000)

		ing, err := ingSvc.IngestStream(ctx, ingest.Meta{
			SchemaVersion: ingest.SchemaVersion,
			SourceType:    "manual_import",
			ChannelLayout: "mono_mixed",
			Codec:         "wav",
			StartedAt:     "2026-12-28T10:00:00Z",
			DurationMs:    &durMs,
			SHA256:        hex.EncodeToString(sum[:]),
		}, "long_18s.wav", bytes.NewReader(wavBytes))
		if err != nil {
			t.Fatalf("IngestStream: %v", err)
		}

		vecAlice := []float32{1, 0, 0, 0}
		vecBob := []float32{0, 1, 0, 0}
		vecCarol := []float32{0, 0, 1, 0}

		ext := &stubStitchExtractor{
			extractF: func(_ context.Context, inputs []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
				results := make([]voiceprint.EmbedResult, 0, len(inputs))
				for _, in := range inputs {
					// Verify real rendered WAV slice exists on disk!
					fi, statErr := os.Stat(in.AudioPath)
					if statErr != nil || fi.Size() <= 44 {
						return voiceprint.ExtractResponse{}, fmt.Errorf("missing/empty slice WAV for %s", in.SpeakerLabel)
					}
					var vec []float32
					switch in.SpeakerLabel {
					case "w0_spk_0", "w1_spk_1", "w2_spk_1":
						vec = vecAlice
					case "w0_spk_1", "w1_spk_0":
						vec = vecBob
					case "w2_spk_0":
						vec = vecCarol
					default:
						vec = []float32{0, 0, 0, 1}
					}
					results = append(results, voiceprint.EmbedResult{
						SpeakerLabel: in.SpeakerLabel,
						Status:       voiceprint.StatusOK,
						Vector:       vec,
						SpeechMs:     2500,
						QualityScore: 0.92,
					})
				}
				return voiceprint.ExtractResponse{
					ModelID: "wespeaker-test-v1",
					Dim:     4,
					Results: results,
				}, nil
			},
		}

		winCall := 0
		worker, err := NewWorker(WorkerConfig{
			Store:                store,
			DataDir:              dataDir,
			FFmpegBin:            "ffmpeg",
			SingleTrackMaxWindow: 6500 * time.Millisecond,
			DualTrackMaxWindow:   6500 * time.Millisecond,
			VAD:                  VADConfig{Mode: "disabled", Padding: 50 * time.Millisecond},
			VADDetector: stubVADDetector{segments: []SpeechSegment{
				{StartMs: 100, EndMs: 5600},
				{StartMs: 6100, EndMs: 11600},
				{StartMs: 12100, EndMs: 17600},
			}},
			Voiceprint: VoiceprintConfig{
				Enabled:   true,
				ModelID:   "wespeaker-test-v1",
				Extractor: ext,
				Thresholds: voiceprint.MatchThresholds{
					HighThreshold: 0.72,
					LowThreshold:  0.55,
					MinMargin:     0.08,
				},
				Timeout: 30 * time.Second,
			},
			ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
				winCall++
				// Each window has 2 distinct speakers (each >= 2.6s so SelectCleanSpans retains >= 2.0s clean speech).
				return []provider.ASRSegment{
					{
						StartMs: 100,
						EndMs:   2700,
						Speaker: "spk_0",
						Text:    fmt.Sprintf("w%d-first", winCall-1),
						Words:   []provider.ASRWord{{Text: "first", StartMs: 200, EndMs: 2600, Speaker: "spk_0"}},
					},
					{
						StartMs: 2800,
						EndMs:   5400,
						Speaker: "spk_1",
						Text:    fmt.Sprintf("w%d-second", winCall-1),
						Words:   []provider.ASRWord{{Text: "second", StartMs: 2900, EndMs: 5300, Speaker: "spk_1"}},
					},
				}, nil
			}},
		})
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}

		if processed, err := worker.ProcessNext(ctx); !processed || err != nil {
			t.Fatalf("ProcessNext = (%v, %v), want (true, nil)", processed, err)
		}
		if winCall != 3 {
			t.Fatalf("expected 3 ASR window calls, got %d", winCall)
		}
		if ext.calls == 0 {
			t.Fatal("expected voiceprint extractor to be called for cross-window stitching")
		}

		segs, err := store.ListTranscriptSegmentsWithWords(ctx, ing.SessionID)
		if err != nil {
			t.Fatalf("ListTranscriptSegmentsWithWords: %v", err)
		}
		if len(segs) != 6 {
			t.Fatalf("expected 6 segments, got %d", len(segs))
		}

		labelByText := make(map[string]string, len(segs))
		for _, s := range segs {
			labelByText[s.Text] = s.SpeakerLabel
			var words []provider.ASRWord
			if err := json.Unmarshal([]byte(s.WordsJSON), &words); err != nil || len(words) != 1 {
				t.Fatalf("segment %q missing words_json: %q (%v)", s.Text, s.WordsJSON, err)
			}
			// Verify word timestamps shifted identically with segment timestamps (+100ms / -100ms).
			if words[0].StartMs != s.StartMs+100 || words[0].EndMs != s.EndMs-100 {
				t.Fatalf("segment %q word bounds [%d,%d] drifted from seg [%d,%d]", s.Text, words[0].StartMs, words[0].EndMs, s.StartMs, s.EndMs)
			}
		}

		// Alice: w0-first (w0_spk_0), w1-second (w1_spk_1), w2-second (w2_spk_1) -> SAME label!
		aliceLbl := labelByText["w0-first"]
		if labelByText["w1-second"] != aliceLbl || labelByText["w2-second"] != aliceLbl {
			t.Fatalf("Alice labels did not stitch across 3 windows: %v", labelByText)
		}
		// Bob: w0-second (w0_spk_1), w1-first (w1_spk_0) -> SAME label, distinct from Alice!
		bobLbl := labelByText["w0-second"]
		if labelByText["w1-first"] != bobLbl || bobLbl == aliceLbl {
			t.Fatalf("Bob labels mismatch or collided with Alice: %v", labelByText)
		}
		// Carol: w2-first (w2_spk_0) -> distinct from both Alice and Bob!
		carolLbl := labelByText["w2-first"]
		if carolLbl == aliceLbl || carolLbl == bobLbl {
			t.Fatalf("Carol should stay distinct from Alice/Bob: %v", labelByText)
		}
	})

	t.Run("dual_track_right_channel_stitches_while_left_stays_self", func(t *testing.T) {
		dataDir := t.TempDir()
		store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		defer store.Close()

		ingSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil,
			ingest.WithContinuousAudio(ingest.ContinuousAudioConfig{Enabled: false}))
		if err != nil {
			t.Fatalf("ingest.NewService: %v", err)
		}

		wavPath := filepath.Join(t.TempDir(), "dual_12s.wav")
		synthesizeStereoToneWAV(t, wavPath, 16000, 12.0, 440, 660)
		wavBytes, err := os.ReadFile(wavPath)
		if err != nil {
			t.Fatalf("read wav: %v", err)
		}
		sum := sha256.Sum256(wavBytes)
		durMs := int64(12000)

		ing, err := ingSvc.IngestStream(ctx, ingest.Meta{
			SchemaVersion: ingest.SchemaVersion,
			SourceType:    "desktop_macos",
			ChannelLayout: "dual_me_remote",
			Codec:         "wav",
			StartedAt:     "2026-12-28T11:00:00Z",
			DurationMs:    &durMs,
			SHA256:        hex.EncodeToString(sum[:]),
		}, "dual_12s.wav", bytes.NewReader(wavBytes))
		if err != nil {
			t.Fatalf("IngestStream: %v", err)
		}

		ext := &stubStitchExtractor{
			extractF: func(_ context.Context, inputs []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
				results := make([]voiceprint.EmbedResult, 0, len(inputs))
				for _, in := range inputs {
					results = append(results, voiceprint.EmbedResult{
						SpeakerLabel: in.SpeakerLabel,
						Status:       voiceprint.StatusOK,
						Vector:       []float32{0.8, 0.6, 0, 0},
						SpeechMs:     3000,
						QualityScore: 0.95,
					})
				}
				return voiceprint.ExtractResponse{ModelID: "wespeaker-test-v1", Dim: 4, Results: results}, nil
			},
		}

		rightCall := 0
		worker, err := NewWorker(WorkerConfig{
			Store:              store,
			DataDir:            dataDir,
			FFmpegBin:          "ffmpeg",
			SerializeDualTrack: true,
			DualTrackMaxWindow: 6500 * time.Millisecond,
			VAD:                VADConfig{Mode: "disabled", Padding: 50 * time.Millisecond},
			VADDetector: stubVADDetector{segments: []SpeechSegment{
				{StartMs: 100, EndMs: 5600},
				{StartMs: 6100, EndMs: 11600},
			}},
			Voiceprint: VoiceprintConfig{
				Enabled:   true,
				ModelID:   "wespeaker-test-v1",
				Extractor: ext,
				Timeout:   30 * time.Second,
			},
			ASR: fakeASR{fn: func(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
				if !req.Diarize {
					return []provider.ASRSegment{{StartMs: 200, EndMs: 2800, Text: "我这边讲一句"}}, nil
				}
				rightCall++
				return []provider.ASRSegment{{
					StartMs: 500,
					EndMs:   4000,
					Speaker: "spk_0",
					Text:    fmt.Sprintf("远端窗-%d", rightCall),
					Words:   []provider.ASRWord{{Text: "远端", StartMs: 600, EndMs: 3900, Speaker: "spk_0"}},
				}}, nil
			}},
		})
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}

		if processed, err := worker.ProcessNext(ctx); !processed || err != nil {
			t.Fatalf("ProcessNext = (%v, %v), want (true, nil)", processed, err)
		}

		segs, err := store.ListTranscriptSegments(ctx, ing.SessionID)
		if err != nil {
			t.Fatalf("ListTranscriptSegments: %v", err)
		}
		rightLabels := make(map[string]bool)
		leftCount := 0
		for _, s := range segs {
			if s.Channel == ChannelLeft {
				leftCount++
				if s.SpeakerLabel != "[我]" {
					t.Fatalf("left channel speaker = %q, want [我]", s.SpeakerLabel)
				}
			} else if s.Channel == ChannelRight {
				rightLabels[s.SpeakerLabel] = true
			}
		}
		if leftCount != 2 {
			t.Fatalf("expected 2 left segments, got %d", leftCount)
		}
		if len(rightLabels) != 1 {
			t.Fatalf("expected 2 right windows stitched into 1 speaker label, got %v", rightLabels)
		}
	})

	t.Run("extractor_error_degrades_gracefully_preserving_window_labels", func(t *testing.T) {
		dataDir := t.TempDir()
		store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		defer store.Close()

		ingSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil,
			ingest.WithContinuousAudio(ingest.ContinuousAudioConfig{Enabled: false}))
		if err != nil {
			t.Fatalf("ingest.NewService: %v", err)
		}

		wavPath := filepath.Join(t.TempDir(), "degrade_12s.wav")
		synthesizeMonoToneWAV(t, wavPath, 16000, 12.0, 440)
		wavBytes, err := os.ReadFile(wavPath)
		if err != nil {
			t.Fatalf("read wav: %v", err)
		}
		sum := sha256.Sum256(wavBytes)
		durMs := int64(12000)

		ing, err := ingSvc.IngestStream(ctx, ingest.Meta{
			SchemaVersion: ingest.SchemaVersion,
			SourceType:    "manual_import",
			ChannelLayout: "mono_mixed",
			Codec:         "wav",
			StartedAt:     "2026-12-28T12:00:00Z",
			DurationMs:    &durMs,
			SHA256:        hex.EncodeToString(sum[:]),
		}, "degrade_12s.wav", bytes.NewReader(wavBytes))
		if err != nil {
			t.Fatalf("IngestStream: %v", err)
		}

		ext := &stubStitchExtractor{
			extractF: func(context.Context, []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
				return voiceprint.ExtractResponse{}, errors.New("onnx helper crashed")
			},
		}

		call := 0
		worker, err := NewWorker(WorkerConfig{
			Store:                store,
			DataDir:              dataDir,
			FFmpegBin:            "ffmpeg",
			SingleTrackMaxWindow: 6500 * time.Millisecond,
			VAD:                  VADConfig{Mode: "disabled", Padding: 50 * time.Millisecond},
			VADDetector: stubVADDetector{segments: []SpeechSegment{
				{StartMs: 100, EndMs: 5600},
				{StartMs: 6100, EndMs: 11600},
			}},
			Voiceprint: VoiceprintConfig{
				Enabled:   true,
				ModelID:   "wespeaker-test-v1",
				Extractor: ext,
				Timeout:   10 * time.Second,
			},
			ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
				call++
				return []provider.ASRSegment{{
					StartMs: 100,
					EndMs:   3500,
					Speaker: "spk_0",
					Text:    fmt.Sprintf("win-%d", call),
					Words:   []provider.ASRWord{{Text: "ok", StartMs: 200, EndMs: 3400, Speaker: "spk_0"}},
				}}, nil
			}},
		})
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}

		if processed, err := worker.ProcessNext(ctx); !processed || err != nil {
			t.Fatalf("ProcessNext should succeed despite extractor error, got (%v, %v)", processed, err)
		}

		segs, err := store.ListTranscriptSegmentsWithWords(ctx, ing.SessionID)
		if err != nil || len(segs) != 2 {
			t.Fatalf("ListTranscriptSegmentsWithWords = (%d, %v), want 2", len(segs), err)
		}
		if segs[0].SpeakerLabel == segs[1].SpeakerLabel {
			t.Fatalf("degraded stitch must preserve distinct per-window labels, got %q vs %q", segs[0].SpeakerLabel, segs[1].SpeakerLabel)
		}
		if !strings.Contains(segs[1].WordsJSON, `"w1_spk_0"`) {
			t.Fatalf("degraded stitch must preserve original w1_spk_0 word speaker, got %s", segs[1].WordsJSON)
		}
	})
}
