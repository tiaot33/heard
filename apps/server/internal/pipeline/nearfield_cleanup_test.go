package pipeline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

type stubNearfieldVADDetector struct {
	fn func(ctx context.Context, audioPath string, totalDurationMs int64) (VADResult, error)
}

func (s stubNearfieldVADDetector) DetectSpeech(ctx context.Context, audioPath string, totalDurationMs int64) ([]SpeechSegment, error) {
	res, err := s.fn(ctx, audioPath, totalDurationMs)
	return res.Segments, err
}

func (s stubNearfieldVADDetector) DetectSpeechWithNearfield(ctx context.Context, audioPath string, totalDurationMs int64) (VADResult, error) {
	return s.fn(ctx, audioPath, totalDurationMs)
}

func TestSileroCLIVADNearfieldArgsAndWindowParsing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fixture")
	}
	ctx := t.Context()
	tmpDir := t.TempDir()
	captureFile := filepath.Join(tmpDir, "args.txt")
	script := filepath.Join(tmpDir, "fake-helper.sh")
	body := `#!/bin/sh
echo "$@" > "` + captureFile + `"
case " $* " in
  *" --nearfield-filter "*)
    echo '{"segments":[{"start_ms":1000,"end_ms":3000}],"nearfield_windows":[{"start_ms":0,"end_ms":21000}]}'
    ;;
  *)
    echo '{"segments":[{"start_ms":1000,"end_ms":3000},{"start_ms":50000,"end_ms":52000}]}'
    ;;
esac
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}

	vad := &SileroCLIVAD{
		Bin:       script,
		Model:     "/models/silero_vad.onnx",
		Threshold: 0.5,
		Threads:   1,
		Nearfield: NearfieldConfig{
			AbsDB:           -26.0,
			SNRDB:           11.0,
			MinLoudDuration: 400 * time.Millisecond,
			Window:          18 * time.Second,
			NoiseWindow:     45 * time.Second,
		},
	}

	// 1. Default context (nearfield disabled): no --nearfield-filter flag, plain segments only.
	resPlain, err := vad.DetectSpeechWithNearfield(ctx, "/tmp/test.wav", 60_000)
	if err != nil {
		t.Fatalf("DetectSpeechWithNearfield plain: %v", err)
	}
	if resPlain.HasNearfieldWindows || len(resPlain.Segments) != 2 {
		t.Fatalf("unexpected plain VADResult: %+v", resPlain)
	}
	argsPlain, _ := os.ReadFile(captureFile)
	if strings.Contains(string(argsPlain), "--nearfield-filter") {
		t.Fatalf("unexpected --nearfield-filter when disabled: %s", string(argsPlain))
	}

	// 2. Nearfield-enabled context: forwards all SNR args and parses nearfield_windows.
	resNF, err := vad.DetectSpeechWithNearfield(WithVADNearfieldFilter(ctx, true), "/tmp/test.wav", 60_000)
	if err != nil {
		t.Fatalf("DetectSpeechWithNearfield nearfield: %v", err)
	}
	if !resNF.HasNearfieldWindows || len(resNF.Segments) != 1 || len(resNF.NearfieldWindows) != 1 {
		t.Fatalf("unexpected nearfield VADResult: %+v", resNF)
	}
	if resNF.NearfieldWindows[0].StartMs != 0 || resNF.NearfieldWindows[0].EndMs != 21_000 {
		t.Fatalf("unexpected nearfield_windows: %+v", resNF.NearfieldWindows)
	}
	argsNF, _ := os.ReadFile(captureFile)
	gotArgs := string(argsNF)
	for _, want := range []string{
		"--nearfield-filter",
		"--nearfield-abs-db -26",
		"--nearfield-snr-db 11",
		"--nearfield-min-loud-ms 400",
		"--nearfield-window-sec 18",
		"--nearfield-noise-window-sec 45",
	} {
		if !strings.Contains(gotArgs, want) {
			t.Fatalf("expected helper args to contain %q, got: %s", want, gotArgs)
		}
	}
}

func TestBuildEpisodesSourceOverridesAndFiveHourBeanSimulation(t *testing.T) {
	const (
		s = int64(1_000)
		m = int64(60_000)
		h = int64(3_600_000)
	)

	defCfg := DefaultVADConfig()
	beanCfg := defCfg.ForSourceType("offline_bean")
	manualCfg := defCfg.ForSourceType("manual_import")

	if beanCfg.MinGap != defaultOfflineBeanVADMinGap ||
		beanCfg.MaxEpisodeDuration != defaultOfflineBeanVADMaxEpisodeDur ||
		beanCfg.MinSpeechDuration != defaultOfflineBeanVADMinSpeechDur {
		t.Fatalf("unexpected offline_bean override: gap=%v max=%v minSpeech=%v",
			beanCfg.MinGap, beanCfg.MaxEpisodeDuration, beanCfg.MinSpeechDuration)
	}
	if manualCfg.MinGap != defaultVADMinGap ||
		manualCfg.MaxEpisodeDuration != defaultVADMaxEpisodeDuration ||
		manualCfg.MinSpeechDuration != 2*time.Second {
		t.Fatalf("manual_import should retain relaxed defaults: gap=%v max=%v minSpeech=%v",
			manualCfg.MinGap, manualCfg.MaxEpisodeDuration, manualCfg.MinSpeechDuration)
	}

	// Simulate a 5-hour offline_bean recording:
	// 1) 00:10..00:22: normal office conversation (~50% density, 6m speech in 12m span) -> MUST stay intact.
	// 2) 01:30..03:20 (110m lunch cafeteria): 2.5s ambient bursts every 50s (density ~5% < 15%) ->
	//    previously glued into 18-36m mega-episodes; now split at 25s and dropped by min_speech=6s!
	// 3) 04:00..04:10: afternoon standup (~45% density) -> MUST stay intact.
	var speech []SpeechSegment
	for tMs := 10 * m; tMs < 22*m; tMs += 20 * s {
		speech = append(speech, SpeechSegment{StartMs: tMs, EndMs: tMs + 10*s})
	}
	for tMs := 90 * m; tMs < 200*m; tMs += 50 * s {
		speech = append(speech, SpeechSegment{StartMs: tMs, EndMs: tMs + 2500})
	}
	for tMs := 240 * m; tMs < 250*m; tMs += 20 * s {
		speech = append(speech, SpeechSegment{StartMs: tMs, EndMs: tMs + 9*s})
	}

	eps := BuildEpisodes(speech, 5*h, beanCfg)
	if len(eps) != 2 {
		t.Fatalf("expected exactly 2 real office episodes (cafeteria mega-episodes eliminated), got %d: %+v", len(eps), eps)
	}
	if eps[0].StartMs < 9*m || eps[0].EndMs > 23*m {
		t.Fatalf("ep[0] morning office mismatch: [%d, %d]", eps[0].StartMs, eps[0].EndMs)
	}
	if eps[1].StartMs < 239*m || eps[1].EndMs > 251*m {
		t.Fatalf("ep[1] afternoon standup mismatch: [%d, %d]", eps[1].StartMs, eps[1].EndMs)
	}

	// Also test a long candidate group containing a real conversation + sparse cafeteria tail (>20m total):
	// max_episode_duration splits off the sparse tail, and post-split low-density check eliminates it.
	var mixed []SpeechSegment
	for tMs := int64(0); tMs < 8*m; tMs += 15 * s {
		mixed = append(mixed, SpeechSegment{StartMs: tMs, EndMs: tMs + 9*s})
	}
	for tMs := 8*m + 45*s; tMs < 26*m; tMs += 50 * s {
		mixed = append(mixed, SpeechSegment{StartMs: tMs, EndMs: tMs + 2*s})
	}
	mixedEps := BuildEpisodes(mixed, 30*m, beanCfg)
	if len(mixedEps) != 1 {
		t.Fatalf("expected sparse cafeteria tail eliminated after max-duration split, got %d: %+v", len(mixedEps), mixedEps)
	}
	if mixedEps[0].EndMs > 12*m {
		t.Fatalf("expected surviving episode bounded around real conversation, got end=%dms", mixedEps[0].EndMs)
	}
}

func TestClassifyEmptyTranscriptBoundaries(t *testing.T) {
	makeSegs := func(texts ...string) []db.TranscriptSegment {
		out := make([]db.TranscriptSegment, len(texts))
		for i, txt := range texts {
			out[i] = db.TranscriptSegment{Seq: i, Text: txt}
		}
		return out
	}

	emptyCases := []struct {
		name       string
		segs       []db.TranscriptSegment
		wantReason string
	}{
		{"zero_segments", nil, "no_segments"},
		{"blank_text", makeSegs("   ", "，。！..."), "placeholder_only"},
		{"env_sounds", makeSegs("[Environmental Sounds]"), "placeholder_only"},
		{"multi_placeholders", makeSegs("[Human Sounds]", "[Unintelligible Speech].", "[Hard Speech]"), "placeholder_only"},
		{"cn_placeholder", makeSegs("（环境音）", "[静音]"), "placeholder_only"},
		{"single_en", makeSegs("嗯。"), "trivial_filler"},
		{"en_dui_dui", makeSegs("嗯，对，对"), "trivial_filler"},
		{"wo_wo_wo", makeSegs("我我我"), "trivial_filler"},
		{"ah_oh", makeSegs("啊？", "哦。"), "trivial_filler"},
		{"er_ei", makeSegs("呃...", "诶"), "trivial_filler"},
		{"placeholder_plus_filler", makeSegs("[Environmental Sounds]", "嗯。"), "trivial_filler"},
		{"english_hmm_uh", makeSegs("hmm...", "uh"), "trivial_filler"},
		{"dui_dui_dui", makeSegs("对，对，对。"), "trivial_filler"},
	}
	for _, tc := range emptyCases {
		t.Run("empty/"+tc.name, func(t *testing.T) {
			gotEmpty, gotReason := ClassifyEmptyTranscript(tc.segs)
			if !gotEmpty || gotReason != tc.wantReason {
				t.Fatalf("ClassifyEmptyTranscript(%s) = (%v, %q), want (true, %q)", tc.name, gotEmpty, gotReason, tc.wantReason)
			}
		})
	}

	keepCases := []struct {
		name string
		segs []db.TranscriptSegment
	}{
		{"greeting", makeSegs("你好")},
		{"thanks_2x_repeat", makeSegs("谢谢")},
		{"papa_2x_repeat", makeSegs("爸爸")},
		{"short_discussion", makeSegs("正常讨论")},
		{"meeting_start", makeSegs("开会了")},
		{"see_tomorrow", makeSegs("明天见")},
		{"received", makeSegs("收到")},
		{"good_de", makeSegs("好的")},
		{"hao_ba", makeSegs("好吧")},
		{"xing_a", makeSegs("行啊")},
		{"shi_ba", makeSegs("是吧")},
		{"hao_a", makeSegs("好啊")},
		{"xing_ba", makeSegs("行吧")},
		{"dui_a", makeSegs("对啊")},
		{"shi_de", makeSegs("是的")},
		{"agree_with_filler", makeSegs("嗯，同意")},
		{"english_ok", makeSegs("OK")},
		{"english_hello", makeSegs("Hello")},
		{"hard_speech_plus_real", makeSegs("[Hard Speech] 这个方案不错")},
		{"normal_sentence", makeSegs("嗯，我们明天下午三点开会吧。")},
	}
	for _, tc := range keepCases {
		t.Run("keep/"+tc.name, func(t *testing.T) {
			gotEmpty, gotReason := ClassifyEmptyTranscript(tc.segs)
			if gotEmpty {
				t.Fatalf("ClassifyEmptyTranscript(%s) wrongly flagged meaningful content as empty (%q)", tc.name, gotReason)
			}
		})
	}
}

func TestWorkerPostASRNearfieldFilterAndAutoCleanupEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "e2e_104.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger, ingest.WithContinuousAudio(ingest.ContinuousAudioConfig{
		Enabled:     true,
		MinDuration: 15 * time.Second,
	}))
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	// 1. Ingest a 40s continuous offline_bean recording that slices into 4 episodes:
	//    Ep 1 [1s..3s]   -> ASR returns distant segment outside ActiveSpan -> dropped to 0 -> auto-cleaned!
	//    Ep 2 [10s..12s] -> ASR returns [Environmental Sounds] + [Human Sounds] -> auto-cleaned!
	//    Ep 3 [20s..22s] -> ASR returns "嗯，对，对" -> auto-cleaned!
	//    Ep 4 [30s..34s] -> ASR returns nearfield real speech + off-window chatter -> chatter dropped, real speech kept!
	longWav := filepath.Join(t.TempDir(), "bean_40s.wav")
	synthesizeMonoPatternWAV(t, longWav, 16000, []struct {
		durSec float64
		freqHz float64
	}{{40.0, 440}})
	longBytes, _ := os.ReadFile(longWav)
	longSum := sha256.Sum256(longBytes)
	t0 := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	ingLong, err := ingSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "offline_bean",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     t0.Format(time.RFC3339),
		EndedAt:       t0.Add(40 * time.Second).Format(time.RFC3339),
		DurationMs:    new(int64(40_000)),
		SHA256:        hex.EncodeToString(longSum[:]),
	}, "bean_40s.wav", bytes.NewReader(longBytes))
	if err != nil {
		t.Fatalf("ingest long bean: %v", err)
	}

	var (
		vadCalls       atomic.Int32
		asrCalls       atomic.Int32
		correctCalls   atomic.Int32
		embedCalls     atomic.Int32
		summarizeCalls atomic.Int32
		asrDurations   []int64
	)

	// Slice VAD returns 4 episodes separated by > 5s min_gap (with Ep4 having two spans separated by 3.5s
	// and a gap where ASR emits a distant chatter segment we expect post-ASR nearfield filter to drop).
	sliceVAD := stubNearfieldVADDetector{
		fn: func(ctx context.Context, audioPath string, totalDurationMs int64) (VADResult, error) {
			vadCalls.Add(1)
			if !VADNearfieldFilterFromContext(ctx) {
				t.Errorf("expected nearfield context flag for offline_bean")
			}
			// Long recording slice call (40s) vs independent short mono post-ASR call (8s).
			if totalDurationMs >= 30_000 {
				return VADResult{
					Segments: []SpeechSegment{
						{StartMs: 1_000, EndMs: 3_000},
						{StartMs: 10_000, EndMs: 12_000},
						{StartMs: 20_000, EndMs: 22_000},
						{StartMs: 30_000, EndMs: 31_000},
						{StartMs: 35_000, EndMs: 37_000},
					},
					HasNearfieldWindows: true,
					NearfieldWindows: []SpeechSegment{
						{StartMs: 0, EndMs: 38_000},
					},
				}, nil
			}
			// Independent 8s short mono recording: near-field window covers only [0..3000ms].
			return VADResult{
				Segments:            []SpeechSegment{{StartMs: 500, EndMs: 2_500}},
				NearfieldWindows:    []SpeechSegment{{StartMs: 0, EndMs: 3_000}},
				HasNearfieldWindows: true,
			}, nil
		},
	}

	worker, err := NewWorker(WorkerConfig{
		Store:     store,
		DataDir:   dataDir,
		FFmpegBin: "ffmpeg",
		VAD: VADConfig{
			Mode:                   "auto",
			MinGap:                 5 * time.Second,
			MinSpeechDuration:      1 * time.Second,
			Padding:                0,
			NearfieldFilterSources: []string{"offline_bean"},
		},
		VADDetector: sliceVAD,
		// Plain cloud-style ASR (no SupportsNearfieldFilter) proves server-side post-ASR filtering
		// works identically across all backends while feeding continuous unclipped audio (#64).
		ASR: fakeASR{fn: func(ctx context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			n := asrCalls.Add(1)
			if probe, pErr := ingest.ProbeAudio(ctx, req.AudioPath); pErr == nil {
				asrDurations = append(asrDurations, probe.DurationMs)
			}
			switch n {
			case 1:
				// Ep 1 (2s clip, ActiveSpan [0..2000]): emit nothing -> empty cleanup.
				return nil, nil
			case 2:
				// Ep 2: placeholder-only -> empty cleanup.
				return []provider.ASRSegment{
					{StartMs: 200, EndMs: 1000, Speaker: "spk_0", Text: "[Environmental Sounds]"},
					{StartMs: 1100, EndMs: 1800, Speaker: "spk_0", Text: "[Human Sounds]"},
				}, nil
			case 3:
				// Ep 3: trivial filler -> empty cleanup.
				return []provider.ASRSegment{
					{StartMs: 200, EndMs: 1200, Speaker: "spk_0", Text: "嗯，对，对"},
				}, nil
			case 4:
				// Ep 4 (7s continuous clip [30s..37s], ActiveSpans clip-local [0..1000] and [5000..7000]):
				// [2500..3500] sits in the rejected gap (>1s from both ActiveSpans) and MUST be dropped!
				return []provider.ASRSegment{
					{StartMs: 100, EndMs: 900, Speaker: "spk_0", Text: "今天确认下需求排期"},
					{StartMs: 2500, EndMs: 3500, Speaker: "spk_1", Text: "远处食堂杂音闲聊"},
					{StartMs: 5200, EndMs: 6800, Speaker: "spk_0", Text: "下周二上线发布"},
				}, nil
			case 5:
				// Independent short 8s mono recording (bypassed slice):
				// NearfieldWindow is [0..3000]; segment at [6000..7500] MUST be dropped, [500..2200] kept!
				return []provider.ASRSegment{
					{StartMs: 500, EndMs: 2200, Speaker: "spk_0", Text: "近场备忘录确认"},
					{StartMs: 6000, EndMs: 7500, Speaker: "spk_1", Text: "远处背景电视声"},
				}, nil
			default:
				// Independent short mono recording with only placeholder -> auto-cleaned, archive kept!
				return []provider.ASRSegment{
					{StartMs: 500, EndMs: 2000, Speaker: "spk_0", Text: "[Unintelligible Speech]"},
				}, nil
			}
		}},
		Corrector: fakeCorrector{fn: func(_ context.Context, _ provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			correctCalls.Add(1)
			return provider.CorrectTranscriptResult{}, nil
		}},
		Embedding: fakeEmbedding{fn: func(_ context.Context, texts []string) (provider.EmbeddingResult, error) {
			embedCalls.Add(1)
			vecs := make([][]float32, len(texts))
			for i := range texts {
				vecs[i] = []float32{1, 0, 0, 0}
			}
			return provider.EmbeddingResult{Model: "test-emb", Dim: 4, Vectors: vecs}, nil
		}},
		LLM: fakeLLM{fn: func(_ context.Context, _ provider.SummarizeRequest) (provider.SummarizeResult, error) {
			summarizeCalls.Add(1)
			return provider.SummarizeResult{
				TitleSuggestion: "需求排期",
				Summary:         "确认了下周二上线。",
				KeyConclusions:  []string{"下周二上线"},
			}, nil
		}},
		ShortEpisodeMaxDuration: 0,
		Logger:                  logger,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	drain := func() {
		t.Helper()
		for range 20 {
			ok, err := worker.ProcessNext(ctx)
			if err != nil {
				t.Fatalf("ProcessNext: %v", err)
			}
			if !ok {
				return
			}
		}
	}

	// Drain slice + 4 episode jobs.
	drain()

	// Slice VAD should have been called ONCE (transcribe reused ActiveSpansJSON without extra VAD spawn!).
	if got := vadCalls.Load(); got != 1 {
		t.Fatalf("expected 1 VAD call (reused ActiveSpansJSON for sliced episodes), got %d", got)
	}
	// Corrector, Embedding, and LLM must have been called ONLY ONCE (for Ep 4; zero spend on Ep 1-3!).
	if correctCalls.Load() != 1 || embedCalls.Load() != 1 || summarizeCalls.Load() != 1 {
		t.Fatalf("expected 1 cognitive pass (Ep 4 only), got correct=%d embed=%d llm=%d",
			correctCalls.Load(), embedCalls.Load(), summarizeCalls.Load())
	}
	// Ep 4 audio fed to ASR must preserve continuous ~7s timeline (#64 no atrim+concat!).
	if len(asrDurations) < 4 || asrDurations[3] < 6500 || asrDurations[3] > 7600 {
		t.Fatalf("expected continuous ~7000ms audio clip for Ep 4 (#64 invariant), got durations=%v", asrDurations)
	}

	// Verify raw_recordings survived with episode_count=1 and raw archive file still exists on disk!
	rr, err := store.GetRawRecording(ctx, ingLong.RawRecordingID)
	if err != nil {
		t.Fatalf("raw_recordings must survive auto-cleanup: %v", err)
	}
	if rr.EpisodeCount != 1 {
		t.Fatalf("raw_recordings.episode_count = %d, want 1", rr.EpisodeCount)
	}
	if _, err := os.Stat(filepath.Join(dataDir, filepath.FromSlash(rr.StoragePath))); err != nil {
		t.Fatalf("raw recording archive file must remain on disk: %v", err)
	}

	// Verify only Ep 4 exists in sessions and its off-window distant chatter segment was dropped!
	var survivingID string
	var sessCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessCount); err != nil || sessCount != 1 {
		t.Fatalf("expected 1 surviving session, got count=%d err=%v", sessCount, err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT id FROM sessions LIMIT 1`).Scan(&survivingID); err != nil {
		t.Fatalf("query surviving session: %v", err)
	}
	ep4Segs, err := store.ListTranscriptSegments(ctx, survivingID)
	if err != nil {
		t.Fatalf("ListTranscriptSegments ep4: %v", err)
	}
	if len(ep4Segs) != 2 || ep4Segs[0].Text != "今天确认下需求排期" || ep4Segs[1].Text != "下周二上线发布" {
		t.Fatalf("expected off-window chatter dropped from Ep 4, got %+v", ep4Segs)
	}

	// 2. Now ingest an independent short 8s offline_bean mono recording (< 15s min_duration, bypasses slice)
	//    to verify post-ASR local Silero nearfield VAD runs on demand and filters distant segments!
	shortWav := filepath.Join(t.TempDir(), "short_8s.wav")
	synthesizeMonoPatternWAV(t, shortWav, 16000, []struct {
		durSec float64
		freqHz float64
	}{{8.0, 520}})
	shortBytes, _ := os.ReadFile(shortWav)
	shortSum := sha256.Sum256(shortBytes)
	ingShort, err := ingSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "offline_bean",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     t0.Add(time.Hour).Format(time.RFC3339),
		EndedAt:       t0.Add(time.Hour + 8*time.Second).Format(time.RFC3339),
		DurationMs:    new(int64(8_000)),
		SHA256:        hex.EncodeToString(shortSum[:]),
	}, "short_8s.wav", bytes.NewReader(shortBytes))
	if err != nil {
		t.Fatalf("ingest short mono: %v", err)
	}
	drain()

	if got := vadCalls.Load(); got != 2 {
		t.Fatalf("expected post-ASR local nearfield VAD invoked for independent short mono, vadCalls=%d", got)
	}
	shortSegs, err := store.ListTranscriptSegments(ctx, ingShort.SessionID)
	if err != nil {
		t.Fatalf("ListTranscriptSegments short: %v", err)
	}
	if len(shortSegs) != 1 || shortSegs[0].Text != "近场备忘录确认" {
		t.Fatalf("expected distant segment dropped on independent short mono, got %+v", shortSegs)
	}

	// 3. Independent short upload returning only [Unintelligible Speech] -> auto-cleaned from timeline,
	//    zero extra LLM calls, original archive file preserved on disk!
	emptyWav := filepath.Join(t.TempDir(), "empty_upload.wav")
	synthesizeMonoPatternWAV(t, emptyWav, 16000, []struct {
		durSec float64
		freqHz float64
	}{{5.0, 300}})
	emptyBytes, _ := os.ReadFile(emptyWav)
	emptySum := sha256.Sum256(emptyBytes)
	ingEmpty, err := ingSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "manual_import",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     t0.Add(2 * time.Hour).Format(time.RFC3339),
		EndedAt:       t0.Add(2*time.Hour + 5*time.Second).Format(time.RFC3339),
		DurationMs:    new(int64(5_000)),
		SHA256:        hex.EncodeToString(emptySum[:]),
	}, "empty_upload.wav", bytes.NewReader(emptyBytes))
	if err != nil {
		t.Fatalf("ingest empty manual upload: %v", err)
	}
	emptyAsset, err := store.GetAudioAsset(ctx, ingEmpty.AssetID)
	if err != nil {
		t.Fatalf("GetAudioAsset empty upload: %v", err)
	}
	llmBefore := summarizeCalls.Load()
	drain()

	if summarizeCalls.Load() != llmBefore {
		t.Fatalf("expected zero LLM calls for empty manual upload, got delta=%d", summarizeCalls.Load()-llmBefore)
	}
	if _, err := store.GetSession(ctx, ingEmpty.SessionID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected empty manual upload session auto-cleaned, got err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, filepath.FromSlash(emptyAsset.StoragePath))); err != nil {
		t.Fatalf("expected independent upload archive preserved on disk: %v", err)
	}
}

func TestSileroCLIVADPreservesExplicitZeroNearfieldConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fixture")
	}
	ctx := t.Context()
	tmpDir := t.TempDir()
	captureFile := filepath.Join(tmpDir, "zero_args.txt")
	script := filepath.Join(tmpDir, "fake-helper-zero.sh")
	body := `#!/bin/sh
echo "$@" > "` + captureFile + `"
echo '{"segments":[{"start_ms":500,"end_ms":1500}],"nearfield_windows":[{"start_ms":500,"end_ms":1500}]}'
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}

	det, err := NewVADDetector(VADConfig{
		Mode:                     "silero",
		SileroBin:                script,
		NearfieldConfigured:      true,
		NearfieldAbsDB:           0,
		NearfieldSNRDB:           0,
		NearfieldMinLoudDuration: 0,
		NearfieldWindow:          0,
		NearfieldNoiseWindow:     30 * time.Second,
	}, "ffmpeg")
	if err != nil {
		t.Fatalf("NewVADDetector: %v", err)
	}
	if _, err := det.DetectSpeech(WithVADNearfieldFilter(ctx, true), "/tmp/test.wav", 5_000); err != nil {
		t.Fatalf("DetectSpeech: %v", err)
	}
	rawArgs, _ := os.ReadFile(captureFile)
	gotArgs := string(rawArgs)
	for _, want := range []string{
		"--nearfield-filter",
		"--nearfield-abs-db 0",
		"--nearfield-snr-db 0",
		"--nearfield-min-loud-ms 0",
		"--nearfield-window-sec 0",
		"--nearfield-noise-window-sec 30",
	} {
		if !strings.Contains(gotArgs, want) {
			t.Fatalf("explicit zero nearfield config lost: missing %q in %q", want, gotArgs)
		}
	}
}

func TestWorkerFFmpegFallbackSliceFailsOpenPostASR(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "ffmpeg_fallback.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger, ingest.WithContinuousAudio(ingest.ContinuousAudioConfig{
		Enabled:     true,
		MinDuration: 10 * time.Second,
	}))
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	// Build a 12s WAV with tone at 1..3s and silence at 3..12s.
	wavPath := filepath.Join(t.TempDir(), "ffmpeg_mode.wav")
	synthesizeMonoPatternWAV(t, wavPath, 16000, []struct {
		durSec float64
		freqHz float64
	}{
		{1.0, 0},
		{2.0, 440},
		{9.0, 0},
	})
	wavBytes, _ := os.ReadFile(wavPath)
	wavSum := sha256.Sum256(wavBytes)
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	if _, err := ingSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "offline_bean",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     t0.Format(time.RFC3339),
		EndedAt:       t0.Add(12 * time.Second).Format(time.RFC3339),
		DurationMs:    new(int64(12_000)),
		SHA256:        hex.EncodeToString(wavSum[:]),
	}, "ffmpeg_mode.wav", bytes.NewReader(wavBytes)); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	// Mode="ffmpeg" has no Silero near-field VAD; ActiveSpansJSON must NOT be trusted as a
	// near-field mask, so post-ASR must fail open and keep soft ASR speech even outside FFmpeg spans.
	worker, err := NewWorker(WorkerConfig{
		Store:     store,
		DataDir:   dataDir,
		FFmpegBin: "ffmpeg",
		VAD: VADConfig{
			Mode:                   "ffmpeg",
			MinGap:                 3 * time.Second,
			MinSpeechDuration:      1 * time.Second,
			Padding:                500 * time.Millisecond,
			NearfieldFilterSources: []string{"offline_bean"},
		},
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			return []provider.ASRSegment{
				{StartMs: 200, EndMs: 1200, Speaker: "spk_0", Text: "主发言"},
				{StartMs: 9000, EndMs: 10500, Speaker: "spk_1", Text: "轻声补充说明"},
			}, nil
		}},
		Logger: logger,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	for range 10 {
		ok, err := worker.ProcessNext(ctx)
		if err != nil {
			t.Fatalf("ProcessNext: %v", err)
		}
		if !ok {
			break
		}
	}

	var sessID, activeJSON string
	if err := store.Reader().QueryRowContext(ctx, `SELECT session_id, active_spans_json FROM audio_assets LIMIT 1`).Scan(&sessID, &activeJSON); err != nil {
		t.Fatalf("query sliced asset: %v", err)
	}
	if strings.Contains(activeJSON, `"nearfield":true`) {
		t.Fatalf("ffmpeg-mode slice must NOT tag active_spans_json with nearfield=true: %s", activeJSON)
	}
	segs, err := store.ListTranscriptSegments(ctx, sessID)
	if err != nil {
		t.Fatalf("ListTranscriptSegments: %v", err)
	}
	if len(segs) != 2 || segs[1].Text != "轻声补充说明" {
		t.Fatalf("expected fail-open in ffmpeg mode to keep all ASR segments, got %+v", segs)
	}
}

func TestWorkerConcurrentMultiChunkCleanupPreservesFreshTranscript(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "concurrent_cleanup.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	mkMono := func(name string, freq float64) ([]byte, string) {
		t.Helper()
		p := filepath.Join(t.TempDir(), name)
		synthesizeMonoPatternWAV(t, p, 16000, []struct {
			durSec float64
			freqHz float64
		}{{2.0, freq}})
		b, _ := os.ReadFile(p)
		s := sha256.Sum256(b)
		return b, hex.EncodeToString(s[:])
	}
	b0, sha0 := mkMono("c0.wav", 440)
	b1, sha1 := mkMono("c1.wav", 520)

	t0 := time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC)
	ing0, err := ingSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion:   ingest.SchemaVersion,
		SessionClientID: "cli-race-1",
		ChunkIndex:      new(0),
		IsFinalChunk:    new(false),
		SourceType:      "manual_import",
		ChannelLayout:   "mono_mixed",
		Codec:           "wav",
		StartedAt:       t0.Format(time.RFC3339),
		EndedAt:         t0.Add(2 * time.Second).Format(time.RFC3339),
		DurationMs:      new(int64(2000)),
		SHA256:          sha0,
	}, "c0.wav", bytes.NewReader(b0))
	if err != nil {
		t.Fatalf("ingest c0: %v", err)
	}
	_, err = ingSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion:   ingest.SchemaVersion,
		SessionClientID: "cli-race-1",
		ChunkIndex:      new(1),
		IsFinalChunk:    new(true),
		SourceType:      "manual_import",
		ChannelLayout:   "mono_mixed",
		Codec:           "wav",
		StartedAt:       t0.Add(2 * time.Second).Format(time.RFC3339),
		EndedAt:         t0.Add(4 * time.Second).Format(time.RFC3339),
		DurationMs:      new(int64(2000)),
		SHA256:          sha1,
	}, "c1.wav", bytes.NewReader(b1))
	if err != nil {
		t.Fatalf("ingest c1: %v", err)
	}

	var calls atomic.Int32
	worker, err := NewWorker(WorkerConfig{
		Store:        store,
		DataDir:      dataDir,
		FFmpegBin:    "ffmpeg",
		Workers:      2,
		PollInterval: 20 * time.Millisecond,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			if calls.Add(1) == 1 {
				// Chunk 0 returns empty transcript.
				return nil, nil
			}
			// Chunk 1 returns real transcript.
			return []provider.ASRSegment{
				{StartMs: 100, EndMs: 1500, Speaker: "spk_0", Text: "下周二上线发布"},
			}, nil
		}},
		Logger: logger,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	go worker.Run(runCtx)

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		sess, err := store.GetSession(ctx, ing0.SessionID)
		if err == nil && sess.Status == "done" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	cancel()

	sess, err := store.GetSession(ctx, ing0.SessionID)
	if err != nil || sess.Status != "done" {
		t.Fatalf("expected multi-chunk session done and preserved, got sess=%+v err=%v", sess, err)
	}
	segs, err := store.ListTranscriptSegments(ctx, ing0.SessionID)
	if err != nil || len(segs) != 1 || segs[0].Text != "下周二上线发布" {
		t.Fatalf("expected real chunk 1 transcript preserved, got segs=%+v err=%v", segs, err)
	}
}
