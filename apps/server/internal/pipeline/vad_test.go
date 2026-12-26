package pipeline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"math"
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
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

func synthesizeMonoPatternWAV(t *testing.T, outPath string, sampleRate int, segments []struct {
	durSec float64
	freqHz float64
}) {
	t.Helper()
	var totalSamples int
	for _, seg := range segments {
		totalSamples += int(math.Round(seg.durSec * float64(sampleRate)))
	}
	dataSize := uint32(totalSamples * 2)

	buf := new(bytes.Buffer)
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36)+dataSize)
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(buf, binary.LittleEndian, uint32(sampleRate*2))
	_ = binary.Write(buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(buf, binary.LittleEndian, dataSize)

	for _, seg := range segments {
		n := int(math.Round(seg.durSec * float64(sampleRate)))
		for i := range n {
			var sample int16
			if seg.freqHz > 0 {
				val := math.Sin(2 * math.Pi * seg.freqHz * float64(i) / float64(sampleRate))
				sample = int16(val * 18000)
			}
			_ = binary.Write(buf, binary.LittleEndian, sample)
		}
	}
	if err := os.WriteFile(outPath, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write mono wav: %v", err)
	}
}

func TestBuildEpisodesSplittingCapsAndNoiseDrop(t *testing.T) {
	cfg := VADConfig{
		MinGap:             3 * time.Minute,
		MaxEpisodeDuration: 10 * time.Minute,
		MinSpeechDuration:  2 * time.Second,
		Padding:            0,
	}

	const m = int64(60_000)
	const s = int64(1_000)

	speech := []SpeechSegment{
		{StartMs: 10 * s, EndMs: 11 * s},
		{StartMs: 5 * m, EndMs: 5*m + 10*s},
		{StartMs: 5*m + 40*s, EndMs: 6 * m},
		{StartMs: 15 * m, EndMs: 22 * m},
		{StartMs: 22*m + 15*s, EndMs: 29 * m},
		{StartMs: 40 * m, EndMs: 52 * m},
	}

	eps := BuildEpisodes(speech, 60*m, cfg)
	if len(eps) != 5 {
		t.Fatalf("len(eps) = %d, want 5: %+v", len(eps), eps)
	}

	ep1 := eps[0]
	if ep1.StartMs != 5*m || ep1.EndMs != 6*m || ep1.ActiveSpeechMs != 30*s {
		t.Fatalf("ep1 = %+v", ep1)
	}
	if len(ep1.ActiveSpans) != 2 {
		t.Fatalf("ep1 ActiveSpans len = %d, want 2: %+v", len(ep1.ActiveSpans), ep1.ActiveSpans)
	}

	if eps[1].StartMs != 15*m || eps[1].EndMs != 22*m {
		t.Fatalf("eps[1] = %+v, want [15m, 22m]", eps[1])
	}
	if eps[2].StartMs != 22*m+15*s || eps[2].EndMs != 29*m {
		t.Fatalf("eps[2] = %+v, want [22m15s, 29m]", eps[2])
	}
	if eps[3].StartMs != 40*m || eps[3].EndMs != 50*m {
		t.Fatalf("eps[3] = %+v, want [40m, 50m]", eps[3])
	}
	if eps[4].StartMs != 50*m || eps[4].EndMs != 52*m {
		t.Fatalf("eps[4] = %+v, want [50m, 52m]", eps[4])
	}
}

func TestBuildEpisodesPaddingOrderAndMinSpeechFilter(t *testing.T) {
	const s = int64(1_000)
	const m = int64(60_000)

	cfg := VADConfig{
		MinGap:             3 * time.Minute,
		MaxEpisodeDuration: 45 * time.Minute,
		MinSpeechDuration:  2 * time.Second,
		Padding:            500 * time.Millisecond,
	}

	eps := BuildEpisodes([]SpeechSegment{
		{StartMs: 10 * s, EndMs: 11200},
		{StartMs: 5 * m, EndMs: 5*m + 10*s},
		{StartMs: 5*m + 30*s, EndMs: 5*m + 40*s},
		{StartMs: 8*m + 40*s, EndMs: 8*m + 50*s},
	}, 20*m, cfg)

	if len(eps) != 2 {
		t.Fatalf("len(eps) = %d, want 2 (1.2s noise dropped, exact 3m gap splits): %+v", len(eps), eps)
	}
	if eps[0].ActiveSpeechMs != 20*s || len(eps[0].ActiveSpans) != 2 {
		t.Fatalf("eps[0] = %+v, want ActiveSpeechMs=20000 and 2 active spans", eps[0])
	}
	if eps[0].StartMs != 5*m-500 || eps[0].EndMs != 5*m+40*s+500 {
		t.Fatalf("eps[0] padded bounds = [%d, %d]", eps[0].StartMs, eps[0].EndMs)
	}
	if eps[1].StartMs <= eps[0].EndMs {
		t.Fatalf("adjacent episodes overlapped after padding: ep0=%+v ep1=%+v", eps[0], eps[1])
	}

	epWithInternalPause := BuildEpisodes([]SpeechSegment{
		{StartMs: 10 * s, EndMs: 10500},
		{StartMs: 25 * s, EndMs: 35 * s},
	}, 60*s, cfg)
	if len(epWithInternalPause) != 1 || epWithInternalPause[0].ActiveSpeechMs != 10500 {
		t.Fatalf("epWithInternalPause = %+v", epWithInternalPause)
	}
}

func TestSileroCLIVADSubprocessAndHardening(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fixture")
	}
	ctx := t.Context()
	tmpDir := t.TempDir()

	script1 := filepath.Join(tmpDir, "fake-silero-array.sh")
	body1 := `#!/bin/sh
if [ "$OMP_NUM_THREADS" != "1" ] || [ "$ORT_INTRA_OP_NUM_THREADS" != "1" ] || [ "$ORT_INTER_OP_NUM_THREADS" != "1" ]; then
  echo "missing thread env" >&2
  exit 2
fi
echo '[{"start_ms":1000,"end_ms":4500},{"start_ms":12000,"end_ms":18000}]'
`
	if err := os.WriteFile(script1, []byte(body1), 0o755); err != nil {
		t.Fatalf("write script1: %v", err)
	}

	vad1 := &SileroCLIVAD{Bin: script1, Model: "/tmp/silero.onnx", Threshold: 0.6}
	segs1, err := vad1.DetectSpeech(ctx, "/tmp/audio.wav", 15000)
	if err != nil {
		t.Fatalf("SileroCLIVAD array: %v", err)
	}
	if len(segs1) != 2 || segs1[0] != (SpeechSegment{StartMs: 1000, EndMs: 4500}) || segs1[1] != (SpeechSegment{StartMs: 12000, EndMs: 15000}) {
		t.Fatalf("unexpected segs1: %+v", segs1)
	}

	script2 := filepath.Join(tmpDir, "fake-silero-obj.sh")
	body2 := `#!/bin/sh
echo '{"segments":[{"start":0.5,"end":2.25},{"start":5.0,"end":7.5}]}'
`
	if err := os.WriteFile(script2, []byte(body2), 0o755); err != nil {
		t.Fatalf("write script2: %v", err)
	}
	vad2 := &SileroCLIVAD{Bin: script2, Threshold: 0.5}
	segs2, err := vad2.DetectSpeech(ctx, "/tmp/audio.wav", 10000)
	if err != nil {
		t.Fatalf("SileroCLIVAD object: %v", err)
	}
	if len(segs2) != 2 || segs2[0] != (SpeechSegment{StartMs: 500, EndMs: 2250}) || segs2[1] != (SpeechSegment{StartMs: 5000, EndMs: 7500}) {
		t.Fatalf("unexpected segs2: %+v", segs2)
	}

	for _, bad := range []string{`{}`, `{"segments":null}`, `[{"start_ms":500}]`, `[{"start":0.5}]`} {
		if _, err := parseSileroVADOutput([]byte(bad), 10000); err == nil {
			t.Fatalf("expected parseSileroVADOutput(%s) to fail", bad)
		}
	}

	scriptFlood := filepath.Join(tmpDir, "fake-silero-flood.sh")
	bodyFlood := "#!/bin/sh\ndd if=/dev/zero bs=1048576 count=32 2>/dev/null | tr '\\0' 'a'\n"
	if err := os.WriteFile(scriptFlood, []byte(bodyFlood), 0o755); err != nil {
		t.Fatalf("write scriptFlood: %v", err)
	}
	floodCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	start := time.Now()
	_, floodErr := (&SileroCLIVAD{Bin: scriptFlood}).DetectSpeech(floodCtx, "/tmp/audio.wav", 10000)
	if floodErr == nil || !strings.Contains(floodErr.Error(), "exceeds") {
		t.Fatalf("floodErr = %v, want exceeds limit error", floodErr)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("oversized stdout took too long to abort: %s", time.Since(start))
	}

	if _, err := exec.LookPath("ffmpeg"); err == nil {
		wavPath := filepath.Join(tmpDir, "auto-fallback.wav")
		synthesizeMonoPatternWAV(t, wavPath, 16000, []struct {
			durSec float64
			freqHz float64
		}{{2.0, 440}, {2.0, 0}, {2.0, 880}})

		failScript := filepath.Join(tmpDir, "fake-silero-fail.sh")
		if err := os.WriteFile(failScript, []byte("#!/bin/sh\necho 'onnx crash' >&2\nexit 1\n"), 0o755); err != nil {
			t.Fatalf("write failScript: %v", err)
		}

		autoDet, err := NewVADDetector(VADConfig{
			Mode:      "auto",
			SileroBin: failScript,
			MinGap:    1 * time.Second,
		}, "ffmpeg", slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("NewVADDetector auto: %v", err)
		}
		fbSegs, err := autoDet.DetectSpeech(ctx, wavPath, 6000)
		if err != nil || len(fbSegs) != 2 {
			t.Fatalf("auto fallback DetectSpeech = (%+v, %v), want 2 segments", fbSegs, err)
		}

		strictDet, err := NewVADDetector(VADConfig{
			Mode:      "silero",
			SileroBin: failScript,
		}, "ffmpeg")
		if err != nil {
			t.Fatalf("NewVADDetector silero: %v", err)
		}
		if _, err := strictDet.DetectSpeech(ctx, wavPath, 6000); err == nil {
			t.Fatal("expected strict silero mode to return error without fallback")
		}
	}
}

func TestSileroCLIVADTimeoutAndCancelNoGoroutineLeak(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fixture")
	}
	tmpDir := t.TempDir()
	// Grandchild inherits stdout pipe FD to verify context.AfterFunc pipe close + WaitDelay prevents deadlock.
	hangScript := filepath.Join(tmpDir, "hang-silero.sh")
	if err := os.WriteFile(hangScript, []byte("#!/bin/sh\nsleep 30 &\nsleep 30\n"), 0o755); err != nil {
		t.Fatalf("write hangScript: %v", err)
	}

	// Let any background runtime goroutines settle before taking baseline.
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	beforeGoroutines := runtime.NumGoroutine()

	t.Run("parent_context_cancel", func(t *testing.T) {
		cancelCtx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := (&SileroCLIVAD{Bin: hangScript}).DetectSpeech(cancelCtx, "/tmp/audio.wav", 10000)
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed > 4*time.Second {
			t.Fatalf("hanging SileroCLIVAD stalled context cancellation for %v", elapsed)
		}
	})

	t.Run("per_command_timeout", func(t *testing.T) {
		start := time.Now()
		_, err := (&SileroCLIVAD{
			Bin:     hangScript,
			Timeout: 150 * time.Millisecond,
		}).DetectSpeech(t.Context(), "/tmp/audio.wav", 10000)
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed > 4*time.Second {
			t.Fatalf("hanging SileroCLIVAD stalled per-command timeout for %v", elapsed)
		}
	})

	deadline := time.Now().Add(1 * time.Second)
	for runtime.NumGoroutine() > beforeGoroutines && time.Now().Before(deadline) {
		runtime.GC()
		time.Sleep(25 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > beforeGoroutines {
		t.Fatalf("goroutine leak detected after hanging SileroCLIVAD cancellations: before=%d after=%d", beforeGoroutines, after)
	}
}

func TestFFmpegSilenceVADAndExtractSpeechClipOpus(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	tmpDir := t.TempDir()
	wavPath := filepath.Join(tmpDir, "tone-silence-tone.wav")

	synthesizeMonoPatternWAV(t, wavPath, 16000, []struct {
		durSec float64
		freqHz float64
	}{
		{3.0, 440},
		{4.0, 0},
		{3.0, 880},
	})

	vad := &FFmpegSilenceVAD{FFmpegBin: "ffmpeg", NoiseDB: -35}
	segs, err := vad.DetectSpeech(ctx, wavPath, 10000)
	if err != nil {
		t.Fatalf("FFmpegSilenceVAD.DetectSpeech: %v", err)
	}
	if len(segs) != 2 {
		t.Fatalf("expected 2 speech segments around [0..3s] and [7..10s], got %+v", segs)
	}
	if segs[0].StartMs > 200 || segs[0].EndMs < 2700 || segs[0].EndMs > 3300 {
		t.Fatalf("unexpected first speech segment: %+v", segs[0])
	}
	if segs[1].StartMs < 6700 || segs[1].StartMs > 7300 || segs[1].EndMs < 9700 {
		t.Fatalf("unexpected second speech segment: %+v", segs[1])
	}

	eps := BuildEpisodes(segs, 10000, VADConfig{
		MinGap:             3 * time.Second,
		MaxEpisodeDuration: 5 * time.Minute,
		MinSpeechDuration:  1 * time.Second,
		Padding:            100 * time.Millisecond,
	})
	if len(eps) != 2 {
		t.Fatalf("expected 2 episodes split across 4s silence, got %+v", eps)
	}

	clipPath := filepath.Join(tmpDir, "clip.ogg")
	if err := ExtractSpeechClipOpus(ctx, "ffmpeg", wavPath, clipPath, eps[1].StartMs, eps[1].EndMs); err != nil {
		t.Fatalf("ExtractSpeechClipOpus: %v", err)
	}
	probe, err := ingest.ProbeAudio(ctx, clipPath)
	if err != nil {
		t.Fatalf("ProbeAudio clip: %v", err)
	}
	expectedDur := eps[1].EndMs - eps[1].StartMs
	if math.Abs(float64(probe.DurationMs-expectedDur)) > 150 {
		t.Fatalf("extracted clip duration = %d ms, want ~%d ms", probe.DurationMs, expectedDur)
	}

	shortGapPath := filepath.Join(tmpDir, "short-silence.wav")
	synthesizeMonoPatternWAV(t, shortGapPath, 16000, []struct {
		durSec float64
		freqHz float64
	}{
		{2.0, 440},
		{1.25, 0},
		{2.0, 880},
	})
	dynDet, err := NewVADDetector(VADConfig{
		Mode:   "ffmpeg",
		MinGap: 1 * time.Second,
	}, "ffmpeg")
	if err != nil {
		t.Fatalf("NewVADDetector dynamic: %v", err)
	}
	dynSegs, err := dynDet.DetectSpeech(ctx, shortGapPath, 5250)
	if err != nil || len(dynSegs) != 2 {
		t.Fatalf("dynamic ffmpeg silencedetect = (%+v, %v), want 2 segments across 1.25s silence", dynSegs, err)
	}
}

type stubVADDetector struct {
	segments []SpeechSegment
}

func (s stubVADDetector) DetectSpeech(_ context.Context, _ string, _ int64) ([]SpeechSegment, error) {
	return s.segments, nil
}

type stubLifelogASR struct {
	calls atomic.Int32
}

func (s *stubLifelogASR) Transcribe(ctx context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
	n := s.calls.Add(1)
	probe, err := ingest.ProbeAudio(ctx, req.AudioPath)
	if err != nil {
		return nil, err
	}
	if probe.DurationMs > 12000 {
		return nil, permanentErrorf("ASR received oversized audio %d ms", probe.DurationMs)
	}
	switch n {
	case 1:
		return []provider.ASRSegment{
			{StartMs: 0, EndMs: 2000, Speaker: "spk_0", Text: "提醒自己下午四点前发报价单。", Confidence: 0.96},
		}, nil
	case 2:
		if probe.DurationMs < 4000 || probe.DurationMs > 5000 {
			return nil, permanentErrorf("episode 2 continuous clip duration = %d ms, want ~4500ms", probe.DurationMs)
		}
		return []provider.ASRSegment{
			{StartMs: 100, EndMs: 900, Speaker: "spk_0", Text: "刚才会议结束后我们顺路继续聊了接口设计。", Confidence: 0.95},
			{StartMs: 3200, EndMs: 4400, Speaker: "spk_1", Text: "好的，我明天把接口文档同步给你。", Confidence: 0.94},
		}, nil
	default:
		return []provider.ASRSegment{
			{StartMs: 0, EndMs: 2000, Speaker: "spk_0", Text: "欢迎收看今日新闻联播节目。", Confidence: 0.90},
		}, nil
	}
}

type stubLifelogLLM struct {
	calls atomic.Int32
}

func (s *stubLifelogLLM) Summarize(_ context.Context, req provider.SummarizeRequest) (provider.SummarizeResult, error) {
	s.calls.Add(1)
	var joined strings.Builder
	for _, line := range req.Lines {
		joined.WriteString(line.Text)
	}
	txt := joined.String()
	if strings.Contains(txt, "新闻联播") {
		return provider.SummarizeResult{
			TitleSuggestion: "背景电视新闻",
			Kind:            db.SessionKindMediaOrNoise,
			Summary:         "背景播放的新闻节目声。",
			SpeakerHints: []provider.SpeakerHint{
				{SpeakerLabel: "spk_0", DisplayName: "主播", Confidence: 0.95, Reason: "noise should suppress drafts"},
			},
		}, nil
	}
	return provider.SummarizeResult{
		TitleSuggestion: "会后走廊接口讨论",
		Kind:            db.SessionKindConversation,
		Summary:         "会后简短沟通了接口设计与文档同步安排。",
		KeyConclusions:  []string{"明天同步接口文档"},
		Tags:            []string{"接口设计"},
	}, nil
}

func TestLifelogEndToEndPipelineIntegration(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger, ingest.WithContinuousAudio(ingest.ContinuousAudioConfig{
		Enabled:     true,
		MinDuration: 20 * time.Second,
	}))
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	dayStart := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)

	beanPath := filepath.Join(t.TempDir(), "bean-full.wav")
	synthesizeMonoPatternWAV(t, beanPath, 16000, []struct {
		durSec float64
		freqHz float64
	}{
		{40.0, 440},
	})
	beanBytes, err := os.ReadFile(beanPath)
	if err != nil {
		t.Fatalf("read bean wav: %v", err)
	}
	beanSum := sha256.Sum256(beanBytes)
	beanRes, err := ingestSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "offline_bean",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     dayStart.Format(time.RFC3339),
		EndedAt:       dayStart.Add(40 * time.Second).Format(time.RFC3339),
		DurationMs:    new(int64(40000)),
		SHA256:        hex.EncodeToString(beanSum[:]),
	}, "bean-full.wav", bytes.NewReader(beanBytes))
	if err != nil {
		t.Fatalf("ingest bean: %v", err)
	}
	if beanRes.Role != "raw" || beanRes.RawRecordingID == "" {
		t.Fatalf("expected continuous bean to route to raw_recordings, got %+v", beanRes)
	}

	asr := &stubLifelogASR{}
	llm := &stubLifelogLLM{}
	worker, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR:     asr,
		LLM:     llm,
		VAD: VADConfig{
			Mode:               "ffmpeg",
			MinGap:             3 * time.Second,
			MaxEpisodeDuration: 20 * time.Second,
			MinSpeechDuration:  1 * time.Second,
			Padding:            0,
		},
		VADDetector: stubVADDetector{
			segments: []SpeechSegment{
				{StartMs: 1000, EndMs: 3000},
				{StartMs: 16000, EndMs: 17000},
				{StartMs: 19000, EndMs: 20500},
				{StartMs: 35000, EndMs: 39000},
			},
		},
		ShortEpisodeMaxDuration: 2500 * time.Millisecond,
		Logger:                  logger,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	for range 10 {
		processed, err := worker.ProcessNext(ctx)
		if err != nil {
			t.Fatalf("ProcessNext: %v", err)
		}
		if !processed {
			break
		}
	}

	rr, err := store.GetRawRecording(ctx, beanRes.RawRecordingID)
	if err != nil {
		t.Fatalf("GetRawRecording: %v", err)
	}
	if rr.Status != "done" || rr.EpisodeCount != 3 {
		t.Fatalf("raw_recording = %+v, want done with 3 episodes", rr)
	}

	if got := asr.calls.Load(); got != 3 {
		t.Fatalf("ASR calls = %d, want 3", got)
	}
	if got := llm.calls.Load(); got != 2 {
		t.Fatalf("LLM calls = %d, want 2 (short episode must skip LLM)", got)
	}

	rows, err := store.Reader().QueryContext(ctx, `
		SELECT id, kind, summary, status FROM sessions WHERE source_recording_id = ? ORDER BY started_at ASC
	`, beanRes.RawRecordingID)
	if err != nil {
		t.Fatalf("query sliced sessions: %v", err)
	}
	type epInfo struct {
		id, kind, summary, status string
	}
	var eps []epInfo
	for rows.Next() {
		var e epInfo
		_ = rows.Scan(&e.id, &e.kind, &e.summary, &e.status)
		eps = append(eps, e)
	}
	_ = rows.Close()
	if len(eps) != 3 {
		t.Fatalf("sliced episodes = %+v, want 3", eps)
	}

	if eps[0].kind != db.SessionKindVoiceNote || !strings.Contains(eps[0].summary, "报价单") || eps[0].status != "done" {
		t.Fatalf("short episode = %+v", eps[0])
	}
	if eps[1].kind != db.SessionKindConversation || eps[1].status != "done" {
		t.Fatalf("overflow episode = %+v", eps[1])
	}
	overflowSegs, err := store.ListTranscriptSegments(ctx, eps[1].id)
	if err != nil || len(overflowSegs) != 2 {
		t.Fatalf("overflow segments = (%+v, %v)", overflowSegs, err)
	}
	if overflowSegs[1].StartMs != 3200 || overflowSegs[1].EndMs != 4400 {
		t.Fatalf("expected continuous episode second segment [3200, 4400], got %+v", overflowSegs[1])
	}

	if eps[2].kind != db.SessionKindMediaOrNoise || eps[2].status != "done" {
		t.Fatalf("noise episode = %+v", eps[2])
	}
	var noiseDrafts int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM edit_drafts WHERE session_id = ?`, eps[2].id).Scan(&noiseDrafts); err != nil {
		t.Fatalf("count noise drafts: %v", err)
	}
	if noiseDrafts != 0 {
		t.Fatalf("expected 0 review drafts for media_or_noise session, got %d", noiseDrafts)
	}
}

type stubFixedTextASR struct {
	text  string
	endMs int64
}

func (s stubFixedTextASR) Transcribe(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
	return []provider.ASRSegment{
		{StartMs: 0, EndMs: s.endMs, Speaker: "spk_0", Text: s.text, Confidence: 0.96},
	}, nil
}

func TestShortEpisodeOver240RunesSkipsLLMAndPlaudChannelBecomesVoiceNote(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "short_runes.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger, ingest.WithContinuousAudio(ingest.ContinuousAudioConfig{
		Enabled:     false,
		MinDuration: 20 * time.Minute,
	}))
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	longText := strings.Repeat("今天快速记录一个想法并安排后续跟进事项", 16)
	if utf8.RuneCountInString(longText) <= 240 {
		t.Fatalf("fixture text too short: %d runes", utf8.RuneCountInString(longText))
	}

	for idx, srcApp := range []string{"plaud", "feishu_minutes"} {
		wavPath := filepath.Join(t.TempDir(), srcApp+".wav")
		synthesizeMonoPatternWAV(t, wavPath, 16000, []struct {
			durSec float64
			freqHz float64
		}{{1.0, 440 + float64(idx*40)}})
		rawBytes, _ := os.ReadFile(wavPath)
		sum := sha256.Sum256(rawBytes)
		st := time.Date(2026, 12, 13, 10+idx, 0, 0, 0, time.UTC)
		res, err := ingestSvc.IngestStream(ctx, ingest.Meta{
			SchemaVersion: ingest.SchemaVersion,
			SourceType:    "offline_bean",
			SourceApp:     srcApp,
			ChannelLayout: "mono_mixed",
			Codec:         "wav",
			StartedAt:     st.Format(time.RFC3339),
			EndedAt:       st.Add(55 * time.Second).Format(time.RFC3339),
			DurationMs:    new(int64(55_000)),
			SHA256:        hex.EncodeToString(sum[:]),
		}, srcApp+".wav", bytes.NewReader(rawBytes))
		if err != nil {
			t.Fatalf("ingest %s: %v", srcApp, err)
		}

		llm := &stubLifelogLLM{}
		worker, err := NewWorker(WorkerConfig{
			Store:                   store,
			DataDir:                 dataDir,
			ASR:                     stubFixedTextASR{text: longText, endMs: 50_000},
			LLM:                     llm,
			ShortEpisodeMaxDuration: 60 * time.Second,
			Logger:                  logger,
		})
		if err != nil {
			t.Fatalf("NewWorker %s: %v", srcApp, err)
		}
		if processed, err := worker.ProcessNext(ctx); err != nil || !processed {
			t.Fatalf("ProcessNext %s = (%v, %v)", srcApp, processed, err)
		}
		if llm.calls.Load() != 0 {
			t.Fatalf("%s: expected 0 LLM calls for 55s episode with >240 runes, got %d", srcApp, llm.calls.Load())
		}
		sess, err := store.GetSession(ctx, res.SessionID)
		if err != nil {
			t.Fatalf("GetSession %s: %v", srcApp, err)
		}
		if sess.Kind != db.SessionKindVoiceNote {
			t.Fatalf("%s: kind = %q, want voice_note", srcApp, sess.Kind)
		}
		if !strings.HasSuffix(sess.Summary, "...") || utf8.RuneCountInString(sess.Summary) != shortEpisodePreviewMaxRunes+3 {
			t.Fatalf("%s: summary preview runes = %d, want %d with ellipsis", srcApp, utf8.RuneCountInString(sess.Summary), shortEpisodePreviewMaxRunes+3)
		}
	}
}

func TestSliceOnlyWorkerRunsWithoutASR(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "slice_only.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger, ingest.WithContinuousAudio(ingest.ContinuousAudioConfig{
		Enabled:     true,
		MinDuration: 10 * time.Second,
	}))
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	wavPath := filepath.Join(t.TempDir(), "raw.wav")
	synthesizeMonoPatternWAV(t, wavPath, 16000, []struct {
		durSec float64
		freqHz float64
	}{{15.0, 440}})
	rawBytes, _ := os.ReadFile(wavPath)
	sum := sha256.Sum256(rawBytes)
	st := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)

	res, err := ingestSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "offline_bean",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     st.Format(time.RFC3339),
		EndedAt:       st.Add(15 * time.Second).Format(time.RFC3339),
		DurationMs:    new(int64(15_000)),
		SHA256:        hex.EncodeToString(sum[:]),
	}, "raw.wav", bytes.NewReader(rawBytes))
	if err != nil {
		t.Fatalf("ingest raw: %v", err)
	}

	worker, err := NewWorker(WorkerConfig{
		Store:     store,
		DataDir:   dataDir,
		SliceOnly: true,
		VAD: VADConfig{
			Mode:              "ffmpeg",
			MinGap:            3 * time.Second,
			MinSpeechDuration: 1 * time.Second,
		},
		VADDetector: stubVADDetector{
			segments: []SpeechSegment{{StartMs: 1000, EndMs: 5000}},
		},
		Logger: logger,
	})
	if err != nil {
		t.Fatalf("NewWorker slice-only: %v", err)
	}

	if processed, err := worker.ProcessNext(ctx); err != nil || !processed {
		t.Fatalf("ProcessNext slice = (%v, %v), want (true, nil)", processed, err)
	}
	if processed, err := worker.ProcessNext(ctx); err != nil || processed {
		t.Fatalf("ProcessNext second call = (%v, %v), want (false, nil) leaving transcribe job queued", processed, err)
	}

	rr, err := store.GetRawRecording(ctx, res.RawRecordingID)
	if err != nil || rr.Status != "done" || rr.EpisodeCount != 1 {
		t.Fatalf("raw_recording = (%+v, %v), want done/1", rr, err)
	}
	var queuedTranscribe int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE job_type = 'transcribe' AND status = 'queued'`).Scan(&queuedTranscribe); err != nil {
		t.Fatalf("count transcribe jobs: %v", err)
	}
	if queuedTranscribe != 1 {
		t.Fatalf("queued transcribe jobs = %d, want 1", queuedTranscribe)
	}
}

func TestLocalInferVADNearfieldFilterMultipartPassthrough(t *testing.T) {
	var (
		hasNearfield atomic.Bool
		nearfieldVal atomic.Value
		thresholdVal atomic.Value
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/vad" {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseMultipartForm(2 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		thresholdVal.Store(r.FormValue("threshold"))
		vals, ok := r.MultipartForm.Value["nearfield_filter"]
		hasNearfield.Store(ok)
		if ok && len(vals) > 0 {
			nearfieldVal.Store(vals[0])
		} else {
			nearfieldVal.Store("")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"segments":[{"start_ms":1000,"end_ms":4000}]}`))
	}))
	defer srv.Close()

	wavPath := filepath.Join(t.TempDir(), "bean.wav")
	synthesizeMonoPatternWAV(t, wavPath, 16000, []struct {
		durSec float64
		freqHz float64
	}{{2.0, 440}})

	det := &LocalInferVAD{
		BaseURL:   srv.URL,
		Threshold: 0.55,
	}

	// 1. Default context -> nearfield_filter omitted.
	segs, err := det.DetectSpeech(t.Context(), wavPath, 5000)
	if err != nil || len(segs) != 1 {
		t.Fatalf("DetectSpeech default = (%+v, %v)", segs, err)
	}
	if hasNearfield.Load() {
		t.Fatalf("expected nearfield_filter omitted on default ctx, got %v", nearfieldVal.Load())
	}
	if thresholdVal.Load() != "0.55" {
		t.Fatalf("threshold = %v, want 0.55", thresholdVal.Load())
	}

	// 2. WithVADNearfieldFilter(ctx, false) -> nearfield_filter omitted.
	if _, err := det.DetectSpeech(WithVADNearfieldFilter(t.Context(), false), wavPath, 5000); err != nil {
		t.Fatalf("DetectSpeech false: %v", err)
	}
	if hasNearfield.Load() {
		t.Fatalf("expected nearfield_filter omitted when disabled, got %v", nearfieldVal.Load())
	}

	// 3. WithVADNearfieldFilter(ctx, true) -> sends nearfield_filter=true.
	if _, err := det.DetectSpeech(WithVADNearfieldFilter(t.Context(), true), wavPath, 5000); err != nil {
		t.Fatalf("DetectSpeech true: %v", err)
	}
	if !hasNearfield.Load() || nearfieldVal.Load() != "true" {
		t.Fatalf("expected nearfield_filter=true, got present=%v val=%v", hasNearfield.Load(), nearfieldVal.Load())
	}
}

func TestWorkerNearfieldFilterRoutingForOfflineBeanVsDesktopDualTrack(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "nf_worker.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger, ingest.WithContinuousAudio(ingest.ContinuousAudioConfig{
		Enabled:     true,
		MinDuration: 10 * time.Second,
	}))
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	var (
		vadNearfieldFlags []bool
		asrNearfieldFlags []bool
	)
	liSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/audio/vad":
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_, present := r.MultipartForm.Value["nearfield_filter"]
			vadNearfieldFlags = append(vadNearfieldFlags, present && r.FormValue("nearfield_filter") == "true")
			_, _ = w.Write([]byte(`{"segments":[{"start_ms":1000,"end_ms":5000}]}`))
		case "/v1/audio/transcriptions":
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_, present := r.MultipartForm.Value["nearfield_filter"]
			asrNearfieldFlags = append(asrNearfieldFlags, present && r.FormValue("nearfield_filter") == "true")
			if r.FormValue("response_format") == "verbose_json" {
				_, _ = w.Write([]byte(`{"text":"我方发言","segments":[{"start":0.2,"end":1.2,"text":"我方发言"}]}`))
			} else {
				_, _ = w.Write([]byte(`{"text":"正常讨论","segments":[{"start":0.2,"end":1.5,"speaker":"spk_0","text":"正常讨论"}]}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer liSrv.Close()

	asr, err := provider.NewOpenAICompatASR(provider.OpenAICompatASRConfig{
		BaseURL:                 liSrv.URL + "/v1",
		AllowEmptyAPIKey:        true,
		Model:                   "heard-local-infer",
		AlwaysDiarize:           true,
		SupportsNearfieldFilter: true,
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}

	worker, err := NewWorker(WorkerConfig{
		Store:              store,
		DataDir:            dataDir,
		ASR:                asr,
		SerializeDualTrack: true,
		VAD: VADConfig{
			Mode:                   "auto",
			LocalInferURL:          liSrv.URL,
			MinGap:                 3 * time.Second,
			MinSpeechDuration:      1 * time.Second,
			NearfieldFilterSources: []string{" Offline_Bean "},
		},
		Logger: logger,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	drainAll := func() {
		t.Helper()
		for range 10 {
			processed, err := worker.ProcessNext(ctx)
			if err != nil {
				t.Fatalf("ProcessNext: %v", err)
			}
			if !processed {
				return
			}
		}
	}

	// 1. Long offline_bean mono recording -> slice VAD gets nearfield_filter=true AND sliced episode ASR gets nearfield_filter=true!
	beanWav := filepath.Join(t.TempDir(), "bean.wav")
	synthesizeMonoPatternWAV(t, beanWav, 16000, []struct {
		durSec float64
		freqHz float64
	}{{12.0, 440}})
	beanBytes, _ := os.ReadFile(beanWav)
	beanSum := sha256.Sum256(beanBytes)
	st0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	if _, err := ingestSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "offline_bean",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     st0.Format(time.RFC3339),
		EndedAt:       st0.Add(12 * time.Second).Format(time.RFC3339),
		DurationMs:    new(int64(12_000)),
		SHA256:        hex.EncodeToString(beanSum[:]),
	}, "bean.wav", bytes.NewReader(beanBytes)); err != nil {
		t.Fatalf("ingest offline_bean: %v", err)
	}
	drainAll()
	if len(vadNearfieldFlags) != 1 || !vadNearfieldFlags[0] {
		t.Fatalf("offline_bean VAD nearfield flags = %v, want [true]", vadNearfieldFlags)
	}
	if len(asrNearfieldFlags) != 1 || !asrNearfieldFlags[0] {
		t.Fatalf("offline_bean ASR nearfield flags = %v, want [true]", asrNearfieldFlags)
	}

	// 2. Non-whitelisted phone_memo mono recording -> neither slice VAD nor ASR sends nearfield_filter!
	vadNearfieldFlags = nil
	asrNearfieldFlags = nil
	memoWav := filepath.Join(t.TempDir(), "memo.wav")
	synthesizeMonoPatternWAV(t, memoWav, 16000, []struct {
		durSec float64
		freqHz float64
	}{{12.0, 520}})
	memoBytes, _ := os.ReadFile(memoWav)
	memoSum := sha256.Sum256(memoBytes)
	st1 := st0.Add(time.Hour)
	if _, err := ingestSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "phone_memo",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     st1.Format(time.RFC3339),
		EndedAt:       st1.Add(12 * time.Second).Format(time.RFC3339),
		DurationMs:    new(int64(12_000)),
		SHA256:        hex.EncodeToString(memoSum[:]),
	}, "memo.wav", bytes.NewReader(memoBytes)); err != nil {
		t.Fatalf("ingest phone_memo: %v", err)
	}
	drainAll()
	if len(vadNearfieldFlags) != 1 || vadNearfieldFlags[0] {
		t.Fatalf("phone_memo VAD nearfield flags = %v, want [false]", vadNearfieldFlags)
	}
	if len(asrNearfieldFlags) != 1 || asrNearfieldFlags[0] {
		t.Fatalf("phone_memo ASR nearfield flags = %v, want [false]", asrNearfieldFlags)
	}

	// 3. Desktop dual-track (desktop_macos + dual_me_remote) -> NEVER sends nearfield_filter on either track,
	//    even if desktop_macos were mistakenly added to NearfieldFilterSources!
	workerDualGuard, err := NewWorker(WorkerConfig{
		Store:              store,
		DataDir:            dataDir,
		ASR:                asr,
		SerializeDualTrack: true,
		VAD: VADConfig{
			Mode:                   "auto",
			LocalInferURL:          liSrv.URL,
			NearfieldFilterSources: []string{"offline_bean", "desktop_macos"},
		},
		Logger: logger,
	})
	if err != nil {
		t.Fatalf("NewWorker dual guard: %v", err)
	}
	vadNearfieldFlags = nil
	asrNearfieldFlags = nil
	dualWav := filepath.Join(t.TempDir(), "desktop.wav")
	synthesizeStereoToneWAV(t, dualWav, 16000, 1.5, 440, 660)
	dualBytes, _ := os.ReadFile(dualWav)
	dualSum := sha256.Sum256(dualBytes)
	st2 := st0.Add(2 * time.Hour)
	if _, err := ingestSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "desktop_macos",
		SourceApp:     "zoom",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     st2.Format(time.RFC3339),
		EndedAt:       st2.Add(2 * time.Second).Format(time.RFC3339),
		DurationMs:    new(int64(1500)),
		SHA256:        hex.EncodeToString(dualSum[:]),
	}, "desktop.wav", bytes.NewReader(dualBytes)); err != nil {
		t.Fatalf("ingest desktop_macos: %v", err)
	}
	for range 5 {
		processed, err := workerDualGuard.ProcessNext(ctx)
		if err != nil {
			t.Fatalf("workerDualGuard.ProcessNext: %v", err)
		}
		if !processed {
			break
		}
	}
	if len(vadNearfieldFlags) != 0 {
		t.Fatalf("dual_me_remote should not run slice VAD, got %v", vadNearfieldFlags)
	}
	if len(asrNearfieldFlags) != 2 || asrNearfieldFlags[0] || asrNearfieldFlags[1] {
		t.Fatalf("dual_me_remote ASR nearfield flags = %v, want [false false]", asrNearfieldFlags)
	}

	// 4. Desktop recording declared as dual_me_remote whose actual file has only 1 channel (degrades to mono_mixed)
	//    -> MUST STILL NEVER send nearfield_filter=true even when desktop_macos is in NearfieldFilterSources!
	vadNearfieldFlags = nil
	asrNearfieldFlags = nil
	degradedMonoWav := filepath.Join(t.TempDir(), "desktop_degraded_mono.wav")
	synthesizeMonoPatternWAV(t, degradedMonoWav, 16000, []struct {
		durSec float64
		freqHz float64
	}{{2.0, 440}})
	degradedBytes, _ := os.ReadFile(degradedMonoWav)
	degradedSum := sha256.Sum256(degradedBytes)
	st3 := st0.Add(3 * time.Hour)
	degradedRes, err := ingestSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "desktop_macos",
		SourceApp:     "teams",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     st3.Format(time.RFC3339),
		EndedAt:       st3.Add(2 * time.Second).Format(time.RFC3339),
		DurationMs:    new(int64(2000)),
		SHA256:        hex.EncodeToString(degradedSum[:]),
	}, "desktop_degraded_mono.wav", bytes.NewReader(degradedBytes))
	if err != nil {
		t.Fatalf("ingest degraded mono desktop_macos: %v", err)
	}
	for range 5 {
		processed, err := workerDualGuard.ProcessNext(ctx)
		if err != nil {
			t.Fatalf("workerDualGuard.ProcessNext degraded mono: %v", err)
		}
		if !processed {
			break
		}
	}
	degradedAsset, err := store.GetAudioAsset(ctx, degradedRes.AssetID)
	if err != nil {
		t.Fatalf("GetAudioAsset degraded: %v", err)
	}
	if degradedAsset.ChannelLayout != "mono_mixed" {
		t.Fatalf("expected degraded asset ChannelLayout=mono_mixed, got %q", degradedAsset.ChannelLayout)
	}
	if len(asrNearfieldFlags) != 1 || asrNearfieldFlags[0] {
		t.Fatalf("degraded dual_me_remote -> mono_mixed ASR nearfield flags = %v, want [false]", asrNearfieldFlags)
	}
}
