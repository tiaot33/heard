package pipeline

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

const (
	defaultVADMinGap             = 3 * time.Minute
	defaultVADMaxEpisodeDuration = 45 * time.Minute
	defaultVADSileroThreshold    = 0.5
	defaultVADFFmpegNoiseDB      = -35.0
	defaultFFmpegSilenceDuration = 1500 * time.Millisecond
	minFFmpegSilenceDuration     = 100 * time.Millisecond
	maxSileroStdoutBytes         = 16 << 20
	maxVADStderrTailLines        = 20
)

type SpeechSegment = db.SpeechSegment

type SpeechSpanMap = db.SpeechSpanMap

type EpisodeCandidate struct {
	StartMs        int64
	EndMs          int64
	ActiveSpeechMs int64
	ActiveSpans    []SpeechSegment
	SpeechMap      []SpeechSpanMap
}

type BackupOverlap struct {
	TargetSessionID string
	StartMs         int64
	EndMs           int64
}

type TimeWindow struct {
	SessionID string
	StartMs   int64
	EndMs     int64
}

type VADConfig struct {
	Mode               string
	SileroBin          string
	SileroModel        string
	SileroThreshold    float64
	MinGap             time.Duration
	MaxEpisodeDuration time.Duration
	TrimSilenceGap     time.Duration
	MinSpeechDuration  time.Duration
	Padding            time.Duration
	FFmpegNoiseDB      float64
}

func DefaultVADConfig() VADConfig {
	return VADConfig{
		Mode:               "auto",
		SileroThreshold:    defaultVADSileroThreshold,
		MinGap:             defaultVADMinGap,
		MaxEpisodeDuration: defaultVADMaxEpisodeDuration,
		TrimSilenceGap:     20 * time.Second,
		MinSpeechDuration:  2 * time.Second,
		Padding:            500 * time.Millisecond,
		FFmpegNoiseDB:      defaultVADFFmpegNoiseDB,
	}
}

func normalizeVADConfig(cfg VADConfig) VADConfig {
	cfg.Mode = strings.ToLower(strings.TrimSpace(cfg.Mode))
	if cfg.Mode == "" {
		cfg.Mode = "auto"
	}
	cfg.SileroBin = strings.TrimSpace(cfg.SileroBin)
	cfg.SileroModel = strings.TrimSpace(cfg.SileroModel)
	if cfg.SileroThreshold <= 0 || cfg.SileroThreshold >= 1 || math.IsNaN(cfg.SileroThreshold) || math.IsInf(cfg.SileroThreshold, 0) {
		cfg.SileroThreshold = defaultVADSileroThreshold
	}
	if cfg.MinGap <= 0 {
		cfg.MinGap = defaultVADMinGap
	}
	if cfg.MaxEpisodeDuration <= 0 {
		cfg.MaxEpisodeDuration = defaultVADMaxEpisodeDuration
	}
	if cfg.TrimSilenceGap < 0 {
		cfg.TrimSilenceGap = 0
	}
	if cfg.MinSpeechDuration < 0 {
		cfg.MinSpeechDuration = 0
	}
	if cfg.Padding < 0 {
		cfg.Padding = 0
	}
	if cfg.FFmpegNoiseDB == 0 || math.IsNaN(cfg.FFmpegNoiseDB) || math.IsInf(cfg.FFmpegNoiseDB, 0) {
		cfg.FFmpegNoiseDB = defaultVADFFmpegNoiseDB
	}
	return cfg
}

type VADDetector interface {
	DetectSpeech(ctx context.Context, audioPath string, totalDurationMs int64) ([]SpeechSegment, error)
}

func computeFFmpegSilenceDuration(cfg VADConfig) time.Duration {
	minPos := defaultFFmpegSilenceDuration
	if cfg.MinGap > 0 && cfg.MinGap < minPos {
		minPos = cfg.MinGap
	}
	if cfg.TrimSilenceGap > 0 && cfg.TrimSilenceGap < minPos {
		minPos = cfg.TrimSilenceGap
	}
	if minPos < defaultFFmpegSilenceDuration {
		minPos = minPos * 4 / 5
	}
	if minPos < minFFmpegSilenceDuration {
		return minFFmpegSilenceDuration
	}
	if minPos > defaultFFmpegSilenceDuration {
		return defaultFFmpegSilenceDuration
	}
	return minPos
}

type fallbackVADDetector struct {
	primary  VADDetector
	fallback VADDetector
	logger   *slog.Logger
}

func (d *fallbackVADDetector) DetectSpeech(ctx context.Context, audioPath string, totalDurationMs int64) ([]SpeechSegment, error) {
	segs, err := d.primary.DetectSpeech(ctx, audioPath, totalDurationMs)
	if err == nil || ctx.Err() != nil {
		return segs, err
	}
	if d.logger != nil {
		d.logger.Warn("silero VAD failed in auto mode; falling back to ffmpeg silencedetect", "err", err)
	}
	return d.fallback.DetectSpeech(ctx, audioPath, totalDurationMs)
}

func NewVADDetector(cfg VADConfig, ffmpegBin string, loggers ...*slog.Logger) (VADDetector, error) {
	cfg = normalizeVADConfig(cfg)
	ffmpegBin = cmp.Or(strings.TrimSpace(ffmpegBin), "ffmpeg")
	var logger *slog.Logger
	if len(loggers) > 0 && loggers[0] != nil {
		logger = loggers[0]
	} else {
		logger = slog.Default()
	}

	ffmpegDetector := &FFmpegSilenceVAD{
		FFmpegBin:          ffmpegBin,
		NoiseDB:            cfg.FFmpegNoiseDB,
		MinSilenceDuration: computeFFmpegSilenceDuration(cfg),
	}

	switch cfg.Mode {
	case "silero":
		if cfg.SileroBin == "" {
			return nil, permanentErrorf("silero VAD mode requires vad.silero_bin")
		}
		return &SileroCLIVAD{
			Bin:       cfg.SileroBin,
			Model:     cfg.SileroModel,
			Threshold: cfg.SileroThreshold,
		}, nil
	case "ffmpeg":
		return ffmpegDetector, nil
	case "auto":
		if cfg.SileroBin != "" {
			if _, err := exec.LookPath(cfg.SileroBin); err == nil {
				return &fallbackVADDetector{
					primary: &SileroCLIVAD{
						Bin:       cfg.SileroBin,
						Model:     cfg.SileroModel,
						Threshold: cfg.SileroThreshold,
					},
					fallback: ffmpegDetector,
					logger:   logger,
				}, nil
			}
		}
		return ffmpegDetector, nil
	case "disabled":
		return nil, permanentErrorf("VAD slicing is disabled")
	default:
		return nil, permanentErrorf("unsupported VAD mode %q", cfg.Mode)
	}
}

type SileroCLIVAD struct {
	Bin       string
	Model     string
	Threshold float64
}

func (v *SileroCLIVAD) DetectSpeech(ctx context.Context, audioPath string, totalDurationMs int64) ([]SpeechSegment, error) {
	bin := strings.TrimSpace(v.Bin)
	if bin == "" {
		return nil, permanentErrorf("silero VAD binary is not configured")
	}
	threshold := v.Threshold
	if threshold <= 0 || threshold >= 1 {
		threshold = defaultVADSileroThreshold
	}

	args := []string{"--input", audioPath}
	if model := strings.TrimSpace(v.Model); model != "" {
		args = append(args, "--model", model)
	}
	args = append(args,
		"--threshold", strconv.FormatFloat(threshold, 'f', -1, 64),
		"--threads", "1",
	)

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(os.Environ(),
		"OMP_NUM_THREADS=1",
		"ORT_INTRA_OP_NUM_THREADS=1",
		"ORT_INTER_OP_NUM_THREADS=1",
	)

	var (
		stdout bytes.Buffer
		stderr limitedBuffer
	)
	stderr.limit = maxFFmpegStderrBytes
	cmd.Stderr = &stderr

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("silero VAD stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start silero VAD %q: %w", bin, err)
	}

	raw, readErr := io.ReadAll(io.LimitReader(stdoutPipe, maxSileroStdoutBytes+1))
	if len(raw) > maxSileroStdoutBytes {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = stdoutPipe.Close()
		_ = cmd.Wait()
		return nil, fmt.Errorf("silero VAD output exceeds %d bytes limit", maxSileroStdoutBytes)
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return nil, fmt.Errorf("read silero VAD output: %w", readErr)
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("silero VAD failed: %w: %s", waitErr, msg)
		}
		return nil, fmt.Errorf("silero VAD failed: %w", waitErr)
	}
	_, _ = stdout.Write(raw)

	return parseSileroVADOutput(stdout.Bytes(), totalDurationMs)
}

type rawSileroSegment struct {
	StartMs *int64   `json:"start_ms"`
	EndMs   *int64   `json:"end_ms"`
	Start   *float64 `json:"start"`
	End     *float64 `json:"end"`
}

func parseSileroVADOutput(raw []byte, totalDurationMs int64) ([]SpeechSegment, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}

	var items []rawSileroSegment
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, fmt.Errorf("decode silero VAD segment array: %w", err)
		}
	case '{':
		var env struct {
			Segments jsontext.Value `json:"segments"`
		}
		if err := json.Unmarshal(trimmed, &env); err != nil {
			return nil, fmt.Errorf("decode silero VAD object: %w", err)
		}
		segRaw := bytes.TrimSpace(env.Segments)
		if len(segRaw) == 0 || segRaw[0] != '[' {
			return nil, fmt.Errorf("silero VAD object output missing required \"segments\" array")
		}
		if err := json.Unmarshal(segRaw, &items); err != nil {
			return nil, fmt.Errorf("decode silero VAD segments array: %w", err)
		}
	default:
		return nil, fmt.Errorf("unexpected silero VAD JSON output")
	}

	out := make([]SpeechSegment, 0, len(items))
	for i, it := range items {
		var startMs, endMs int64
		switch {
		case it.StartMs != nil && it.EndMs != nil:
			startMs = *it.StartMs
			endMs = *it.EndMs
		case it.Start != nil && it.End != nil:
			if math.IsNaN(*it.Start) || math.IsInf(*it.Start, 0) || math.IsNaN(*it.End) || math.IsInf(*it.End, 0) {
				return nil, fmt.Errorf("silero VAD segment %d contains non-finite bounds", i)
			}
			startMs = int64(math.Round(*it.Start * 1000))
			endMs = int64(math.Round(*it.End * 1000))
		default:
			return nil, fmt.Errorf("silero VAD segment %d missing required start/end bounds", i)
		}
		if startMs < 0 {
			startMs = 0
		}
		if totalDurationMs > 0 && endMs > totalDurationMs {
			endMs = totalDurationMs
		}
		if endMs <= startMs {
			continue
		}
		out = append(out, SpeechSegment{StartMs: startMs, EndMs: endMs})
	}
	return out, nil
}

type FFmpegSilenceVAD struct {
	FFmpegBin          string
	NoiseDB            float64
	MinSilenceDuration time.Duration
}

func (v *FFmpegSilenceVAD) DetectSpeech(ctx context.Context, audioPath string, totalDurationMs int64) ([]SpeechSegment, error) {
	ffmpegBin := cmp.Or(strings.TrimSpace(v.FFmpegBin), "ffmpeg")
	noiseDB := v.NoiseDB
	if noiseDB == 0 || math.IsNaN(noiseDB) || math.IsInf(noiseDB, 0) {
		noiseDB = defaultVADFFmpegNoiseDB
	}
	silenceDur := v.MinSilenceDuration
	if silenceDur <= 0 {
		silenceDur = defaultFFmpegSilenceDuration
	}
	if silenceDur < minFFmpegSilenceDuration {
		silenceDur = minFFmpegSilenceDuration
	}
	if silenceDur > defaultFFmpegSilenceDuration {
		silenceDur = defaultFFmpegSilenceDuration
	}

	filter := fmt.Sprintf("highpass=f=200,lowpass=f=3400,silencedetect=noise=%sdB:d=%s",
		strconv.FormatFloat(noiseDB, 'f', -1, 64),
		strconv.FormatFloat(silenceDur.Seconds(), 'f', -1, 64),
	)

	cmd := exec.CommandContext(ctx, ffmpegBin,
		"-hide_banner",
		"-nostdin",
		"-nostats",
		"-i", audioPath,
		"-vn",
		"-af", filter,
		"-f", "null", "-",
	)

	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("ffmpeg silencedetect stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start ffmpeg silencedetect: %w", err)
	}

	segments, tailLines, scanErr := parseFFmpegSilenceStream(stderrPipe, totalDurationMs)
	waitErr := cmd.Wait()
	if scanErr != nil {
		return nil, fmt.Errorf("read ffmpeg silencedetect output: %w", scanErr)
	}
	if waitErr != nil {
		msg := strings.TrimSpace(strings.Join(tailLines, "\n"))
		if msg != "" {
			return nil, fmt.Errorf("ffmpeg silencedetect failed: %w: %s", waitErr, msg)
		}
		return nil, fmt.Errorf("ffmpeg silencedetect failed: %w", waitErr)
	}
	return segments, nil
}

func scanCROrLF(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	for i, b := range data {
		if b == '\n' || b == '\r' {
			return i + 1, data[:i], nil
		}
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func parseFFmpegSilenceStream(r io.Reader, totalDurationMs int64) ([]SpeechSegment, []string, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 16<<10), 1<<20)
	scanner.Split(scanCROrLF)

	var (
		speech    []SpeechSegment
		tailLines []string
		cursorMs  int64
		inSilence bool
	)

	clampMs := func(ms int64) int64 {
		if ms < 0 {
			ms = 0
		}
		if totalDurationMs > 0 && ms > totalDurationMs {
			ms = totalDurationMs
		}
		return ms
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if len(tailLines) >= maxVADStderrTailLines {
			copy(tailLines, tailLines[1:])
			tailLines[len(tailLines)-1] = line
		} else {
			tailLines = append(tailLines, line)
		}

		if idx := strings.Index(line, "silence_start:"); idx >= 0 {
			if sec, ok := parseLeadingFloat(line[idx+len("silence_start:"):]); ok {
				sMs := clampMs(int64(math.Round(sec * 1000)))
				if !inSilence {
					if sMs > cursorMs {
						speech = append(speech, SpeechSegment{StartMs: cursorMs, EndMs: sMs})
					}
					inSilence = true
				}
			}
			continue
		}
		if idx := strings.Index(line, "silence_end:"); idx >= 0 {
			if sec, ok := parseLeadingFloat(line[idx+len("silence_end:"):]); ok {
				eMs := clampMs(int64(math.Round(sec * 1000)))
				if eMs > cursorMs {
					cursorMs = eMs
				}
				inSilence = false
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, tailLines, err
	}

	if !inSilence && totalDurationMs > cursorMs {
		speech = append(speech, SpeechSegment{StartMs: cursorMs, EndMs: totalDurationMs})
	}
	return speech, tailLines, nil
}

func parseLeadingFloat(raw string) (float64, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false
	}
	end := 0
	for end < len(trimmed) {
		c := trimmed[end]
		if (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '+' || c == 'e' || c == 'E' {
			end++
		} else {
			break
		}
	}
	if end == 0 {
		return 0, false
	}
	v, err := strconv.ParseFloat(trimmed[:end], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func BuildEpisodes(speech []SpeechSegment, totalDurationMs int64, cfg VADConfig) []EpisodeCandidate {
	cfg = normalizeVADConfig(cfg)
	paddingMs := cfg.Padding.Milliseconds()
	minGapMs := cfg.MinGap.Milliseconds()
	maxEpMs := cfg.MaxEpisodeDuration.Milliseconds()
	trimGapMs := cfg.TrimSilenceGap.Milliseconds()
	minSpeechMs := cfg.MinSpeechDuration.Milliseconds()

	raw := make([]SpeechSegment, 0, len(speech))
	for _, seg := range speech {
		s := seg.StartMs
		e := seg.EndMs
		if s < 0 {
			s = 0
		}
		if totalDurationMs > 0 && e > totalDurationMs {
			e = totalDurationMs
		}
		if e <= s {
			continue
		}
		raw = append(raw, SpeechSegment{StartMs: s, EndMs: e})
	}
	if len(raw) == 0 {
		return nil
	}

	slices.SortFunc(raw, func(a, b SpeechSegment) int {
		if c := cmp.Compare(a.StartMs, b.StartMs); c != 0 {
			return c
		}
		return cmp.Compare(a.EndMs, b.EndMs)
	})

	merged := make([]SpeechSegment, 0, len(raw))
	for _, seg := range raw {
		if len(merged) == 0 || seg.StartMs > merged[len(merged)-1].EndMs {
			merged = append(merged, seg)
		} else if seg.EndMs > merged[len(merged)-1].EndMs {
			merged[len(merged)-1].EndMs = seg.EndMs
		}
	}

	var groups [][]SpeechSegment
	cur := []SpeechSegment{merged[0]}
	for _, seg := range merged[1:] {
		if seg.StartMs-cur[len(cur)-1].EndMs >= minGapMs {
			groups = append(groups, cur)
			cur = []SpeechSegment{seg}
		} else {
			cur = append(cur, seg)
		}
	}
	groups = append(groups, cur)

	var bounded [][]SpeechSegment
	for _, g := range groups {
		bounded = append(bounded, splitGroupByMaxDuration(g, maxEpMs)...)
	}

	type keptGroup struct {
		activeSpans []SpeechSegment
		activeMs    int64
		rawSpans    []SpeechSegment
	}
	var kept []keptGroup
	for _, g := range bounded {
		if len(g) == 0 {
			continue
		}
		var activeMs int64
		for _, seg := range g {
			activeMs += seg.EndMs - seg.StartMs
		}
		if activeMs < minSpeechMs {
			continue
		}
		kept = append(kept, keptGroup{
			activeSpans: slices.Clone(g),
			activeMs:    activeMs,
			rawSpans:    groupRawClipSpans(g, trimGapMs),
		})
	}
	if len(kept) == 0 {
		return nil
	}

	episodes := make([]EpisodeCandidate, 0, len(kept))
	for epIdx, kg := range kept {
		paddedSpans := make([]SpeechSegment, 0, len(kg.rawSpans))
		for spIdx, sp := range kg.rawSpans {
			loBound := int64(0)
			if spIdx > 0 {
				prevE := kg.rawSpans[spIdx-1].EndMs
				gap := sp.StartMs - prevE
				if gap > 0 {
					loBound = prevE + (gap+1)/2
				} else {
					loBound = sp.StartMs
				}
			} else if epIdx > 0 {
				prevEp := kept[epIdx-1].activeSpans
				prevE := prevEp[len(prevEp)-1].EndMs
				gap := sp.StartMs - prevE
				if gap > 0 {
					loBound = prevE + (gap+1)/2
				} else {
					loBound = sp.StartMs
				}
			}

			hiBound := int64(math.MaxInt64)
			if totalDurationMs > 0 {
				hiBound = totalDurationMs
			}
			if spIdx+1 < len(kg.rawSpans) {
				nextS := kg.rawSpans[spIdx+1].StartMs
				gap := nextS - sp.EndMs
				if gap > 0 {
					hiBound = min(hiBound, sp.EndMs+(gap-1)/2)
				} else {
					hiBound = min(hiBound, sp.EndMs)
				}
			} else if epIdx+1 < len(kept) {
				nextS := kept[epIdx+1].activeSpans[0].StartMs
				gap := nextS - sp.EndMs
				if gap > 0 {
					hiBound = min(hiBound, sp.EndMs+(gap-1)/2)
				} else {
					hiBound = min(hiBound, sp.EndMs)
				}
			}

			ps := max(loBound, sp.StartMs-paddingMs)
			if ps > sp.StartMs {
				ps = sp.StartMs
			}
			pe := min(hiBound, sp.EndMs+paddingMs)
			if pe < sp.EndMs {
				pe = sp.EndMs
			}
			if pe > ps {
				paddedSpans = append(paddedSpans, SpeechSegment{StartMs: ps, EndMs: pe})
			}
		}
		if len(paddedSpans) == 0 {
			continue
		}
		epStart := paddedSpans[0].StartMs
		epEnd := paddedSpans[len(paddedSpans)-1].EndMs
		speechMap := buildSpeechMapFromSpans(paddedSpans, epStart)
		episodes = append(episodes, EpisodeCandidate{
			StartMs:        epStart,
			EndMs:          epEnd,
			ActiveSpeechMs: kg.activeMs,
			ActiveSpans:    kg.activeSpans,
			SpeechMap:      speechMap,
		})
	}
	return episodes
}

func groupRawClipSpans(segs []SpeechSegment, trimGapMs int64) []SpeechSegment {
	if len(segs) == 0 {
		return nil
	}
	if trimGapMs <= 0 {
		return []SpeechSegment{{StartMs: segs[0].StartMs, EndMs: segs[len(segs)-1].EndMs}}
	}
	var spans []SpeechSegment
	cur := segs[0]
	for _, seg := range segs[1:] {
		if seg.StartMs-cur.EndMs < trimGapMs {
			if seg.EndMs > cur.EndMs {
				cur.EndMs = seg.EndMs
			}
		} else {
			spans = append(spans, cur)
			cur = seg
		}
	}
	spans = append(spans, cur)
	return spans
}

func buildSpeechMapFromSpans(spans []SpeechSegment, epStart int64) []SpeechSpanMap {
	out := make([]SpeechSpanMap, 0, len(spans))
	var clipCursor int64
	for _, sp := range spans {
		origS := sp.StartMs - epStart
		origE := sp.EndMs - epStart
		dur := origE - origS
		if dur <= 0 {
			continue
		}
		out = append(out, SpeechSpanMap{
			OrigStartMs: origS,
			OrigEndMs:   origE,
			ClipStartMs: clipCursor,
			ClipEndMs:   clipCursor + dur,
		})
		clipCursor += dur
	}
	return out
}

func splitGroupByMaxDuration(segs []SpeechSegment, maxEpMs int64) [][]SpeechSegment {
	if len(segs) == 0 || maxEpMs <= 0 {
		return [][]SpeechSegment{segs}
	}
	var out [][]SpeechSegment
	rem := slices.Clone(segs)

	for len(rem) > 0 {
		epStart := rem[0].StartMs
		epEnd := rem[len(rem)-1].EndMs
		if epEnd-epStart <= maxEpMs {
			out = append(out, rem)
			break
		}

		halfPoint := epStart + maxEpMs/2
		hardCap := epStart + maxEpMs

		bestIdx := -1
		var bestGap int64 = -1
		for i := 0; i < len(rem)-1; i++ {
			if rem[i].EndMs < halfPoint {
				continue
			}
			if rem[i].EndMs > hardCap {
				break
			}
			gap := rem[i+1].StartMs - rem[i].EndMs
			if gap > bestGap {
				bestGap = gap
				bestIdx = i
			}
		}

		if bestIdx >= 0 {
			out = append(out, slices.Clone(rem[:bestIdx+1]))
			rem = rem[bestIdx+1:]
			continue
		}

		var left, right []SpeechSegment
		for _, seg := range rem {
			switch {
			case seg.EndMs <= hardCap:
				left = append(left, seg)
			case seg.StartMs >= hardCap:
				right = append(right, seg)
			default:
				left = append(left, SpeechSegment{StartMs: seg.StartMs, EndMs: hardCap})
				right = append(right, SpeechSegment{StartMs: hardCap, EndMs: seg.EndMs})
			}
		}
		if len(left) == 0 {
			out = append(out, rem)
			break
		}
		out = append(out, left)
		rem = right
	}
	return out
}

func coalesceDualWindows(dualWindows []TimeWindow) []TimeWindow {
	valid := make([]TimeWindow, 0, len(dualWindows))
	for _, dw := range dualWindows {
		if dw.EndMs > dw.StartMs && dw.SessionID != "" {
			valid = append(valid, dw)
		}
	}
	slices.SortFunc(valid, func(a, b TimeWindow) int {
		if c := cmp.Compare(a.SessionID, b.SessionID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.StartMs, b.StartMs); c != 0 {
			return c
		}
		return cmp.Compare(a.EndMs, b.EndMs)
	})
	coalesced := make([]TimeWindow, 0, len(valid))
	for _, dw := range valid {
		if len(coalesced) > 0 && coalesced[len(coalesced)-1].SessionID == dw.SessionID && dw.StartMs <= coalesced[len(coalesced)-1].EndMs {
			if dw.EndMs > coalesced[len(coalesced)-1].EndMs {
				coalesced[len(coalesced)-1].EndMs = dw.EndMs
			}
			continue
		}
		coalesced = append(coalesced, dw)
	}
	slices.SortFunc(coalesced, func(a, b TimeWindow) int {
		if c := cmp.Compare(a.StartMs, b.StartMs); c != 0 {
			return c
		}
		if c := cmp.Compare(a.EndMs, b.EndMs); c != 0 {
			return c
		}
		return cmp.Compare(a.SessionID, b.SessionID)
	})
	return coalesced
}

func hasOverlapWithSpans(s, e int64, spans []SpeechSegment) bool {
	for _, a := range spans {
		if a.EndMs > s && a.StartMs < e {
			return true
		}
	}
	return false
}

func SubtractDualTrackWindows(episodes []EpisodeCandidate, dualWindows []TimeWindow, minSpeechMs int64) (kept []EpisodeCandidate, backups []BackupOverlap) {
	if len(episodes) == 0 {
		return nil, nil
	}

	validDual := coalesceDualWindows(dualWindows)
	if len(validDual) == 0 {
		return slices.Clone(episodes), nil
	}

	for _, ep := range episodes {
		var covered []SpeechSegment
		for _, dw := range validDual {
			if dw.EndMs <= ep.StartMs {
				continue
			}
			if dw.StartMs >= ep.EndMs {
				break
			}
			ovS := max(ep.StartMs, dw.StartMs)
			ovE := min(ep.EndMs, dw.EndMs)
			if ovE <= ovS {
				continue
			}
			backups = append(backups, BackupOverlap{
				TargetSessionID: dw.SessionID,
				StartMs:         ovS,
				EndMs:           ovE,
			})
			if len(covered) == 0 || ovS > covered[len(covered)-1].EndMs {
				covered = append(covered, SpeechSegment{StartMs: ovS, EndMs: ovE})
			} else if ovE > covered[len(covered)-1].EndMs {
				covered[len(covered)-1].EndMs = ovE
			}
		}

		if len(covered) == 0 {
			kept = append(kept, ep)
			continue
		}

		var uncovered []SpeechSegment
		cur := ep.StartMs
		for _, cov := range covered {
			if cov.StartMs > cur {
				uncovered = append(uncovered, SpeechSegment{StartMs: cur, EndMs: cov.StartMs})
			}
			if cov.EndMs > cur {
				cur = cov.EndMs
			}
		}
		if ep.EndMs > cur {
			uncovered = append(uncovered, SpeechSegment{StartMs: cur, EndMs: ep.EndMs})
		}

		origSpans := ep.SpeechMap
		if len(origSpans) == 0 && ep.EndMs > ep.StartMs {
			dur := ep.EndMs - ep.StartMs
			origSpans = []SpeechSpanMap{{OrigStartMs: 0, OrigEndMs: dur, ClipStartMs: 0, ClipEndMs: dur}}
		}

		hasExplicitActive := len(ep.ActiveSpans) > 0
		activeSpans := ep.ActiveSpans
		var padMs int64
		if hasExplicitActive {
			padLeft := max(int64(0), activeSpans[0].StartMs-ep.StartMs)
			padRight := max(int64(0), ep.EndMs-activeSpans[len(activeSpans)-1].EndMs)
			padMs = max(padLeft, padRight)
		} else {
			activeSpans = make([]SpeechSegment, 0, len(origSpans))
			for _, sp := range origSpans {
				if sp.OrigEndMs > sp.OrigStartMs {
					activeSpans = append(activeSpans, SpeechSegment{
						StartMs: ep.StartMs + sp.OrigStartMs,
						EndMs:   ep.StartMs + sp.OrigEndMs,
					})
				}
			}
		}

		for _, unc := range uncovered {
			var remActive []SpeechSegment
			var speechMs int64
			for _, a := range activeSpans {
				s := max(a.StartMs, unc.StartMs)
				e := min(a.EndMs, unc.EndMs)
				if e > s {
					remActive = append(remActive, SpeechSegment{StartMs: s, EndMs: e})
					speechMs += e - s
				}
			}
			if len(remActive) == 0 || speechMs < minSpeechMs {
				continue
			}

			loBound := unc.StartMs
			hiBound := unc.EndMs
			if hasExplicitActive {
				loBound = max(unc.StartMs, remActive[0].StartMs-padMs)
				hiBound = min(unc.EndMs, remActive[len(remActive)-1].EndMs+padMs)
			}

			var clipped []SpeechSegment
			for _, sp := range origSpans {
				s := max(ep.StartMs+sp.OrigStartMs, loBound)
				e := min(ep.StartMs+sp.OrigEndMs, hiBound)
				if e <= s {
					continue
				}
				if !hasOverlapWithSpans(s, e, remActive) {
					continue
				}
				clipped = append(clipped, SpeechSegment{StartMs: s, EndMs: e})
			}
			if len(clipped) == 0 {
				clipped = remActive
			}

			newStart := clipped[0].StartMs
			newEnd := clipped[len(clipped)-1].EndMs
			newMap := buildSpeechMapFromSpans(clipped, newStart)
			kept = append(kept, EpisodeCandidate{
				StartMs:        newStart,
				EndMs:          newEnd,
				ActiveSpeechMs: speechMs,
				ActiveSpans:    remActive,
				SpeechMap:      newMap,
			})
		}
	}
	return kept, backups
}

func MapClipMsToEpisodeMs(spans []SpeechSpanMap, clipMs int64) int64 {
	if clipMs < 0 {
		clipMs = 0
	}
	if len(spans) == 0 {
		return clipMs
	}
	if clipMs <= spans[0].ClipStartMs {
		return spans[0].OrigStartMs
	}
	for i, sp := range spans {
		isLast := i == len(spans)-1
		if clipMs >= sp.ClipStartMs && (clipMs < sp.ClipEndMs || (isLast && clipMs <= sp.ClipEndMs)) {
			mapped := sp.OrigStartMs + (clipMs - sp.ClipStartMs)
			return min(mapped, sp.OrigEndMs)
		}
		if clipMs < sp.ClipStartMs {
			return sp.OrigStartMs
		}
	}
	return spans[len(spans)-1].OrigEndMs
}

func MapClipRangeToEpisodeMs(spans []SpeechSpanMap, clipStartMs, clipEndMs int64) (int64, int64) {
	if clipStartMs < 0 {
		clipStartMs = 0
	}
	if clipEndMs < clipStartMs {
		clipEndMs = clipStartMs
	}
	if len(spans) == 0 {
		return clipStartMs, clipEndMs
	}
	mappedStart := MapClipMsToEpisodeMs(spans, clipStartMs)
	mappedEnd := mapClipEndMsToEpisodeMs(spans, clipEndMs)
	if mappedEnd < mappedStart {
		mappedEnd = mappedStart
	}
	return mappedStart, mappedEnd
}

func mapClipEndMsToEpisodeMs(spans []SpeechSpanMap, clipEndMs int64) int64 {
	if len(spans) == 0 {
		return max(int64(0), clipEndMs)
	}
	if clipEndMs <= spans[0].ClipStartMs {
		return spans[0].OrigStartMs
	}
	for _, sp := range spans {
		if clipEndMs > sp.ClipStartMs && clipEndMs <= sp.ClipEndMs {
			mapped := sp.OrigStartMs + (clipEndMs - sp.ClipStartMs)
			return min(mapped, sp.OrigEndMs)
		}
		if clipEndMs <= sp.ClipStartMs {
			return sp.OrigStartMs
		}
	}
	return spans[len(spans)-1].OrigEndMs
}

type spanOverlap struct {
	span    SpeechSpanMap
	ovStart int64
	ovEnd   int64
}

func RemapClipSegmentsToEpisode(spans []SpeechSpanMap, segs []provider.ASRSegment) []provider.ASRSegment {
	if len(spans) == 0 || len(segs) == 0 {
		return segs
	}

	out := make([]provider.ASRSegment, 0, len(segs))
	for _, seg := range segs {
		cStart := max(int64(0), seg.StartMs)
		cEnd := max(cStart, seg.EndMs)

		if cStart == cEnd {
			msS, msE := MapClipRangeToEpisodeMs(spans, cStart, cEnd)
			mapped := seg
			mapped.StartMs = msS
			mapped.EndMs = msE
			out = append(out, mapped)
			continue
		}

		var overlaps []spanOverlap
		for _, sp := range spans {
			s := max(cStart, sp.ClipStartMs)
			e := min(cEnd, sp.ClipEndMs)
			if e > s {
				overlaps = append(overlaps, spanOverlap{span: sp, ovStart: s, ovEnd: e})
			}
		}

		if len(overlaps) == 0 {
			msS, msE := MapClipRangeToEpisodeMs(spans, cStart, cEnd)
			mapped := seg
			mapped.StartMs = msS
			mapped.EndMs = msE
			out = append(out, mapped)
			continue
		}

		if len(overlaps) == 1 {
			ov := overlaps[0]
			mapped := seg
			mapped.StartMs = ov.span.OrigStartMs + (ov.ovStart - ov.span.ClipStartMs)
			mapped.EndMs = min(ov.span.OrigEndMs, ov.span.OrigStartMs+(ov.ovEnd-ov.span.ClipStartMs))
			out = append(out, mapped)
			continue
		}

		hasGap := false
		for i := 1; i < len(overlaps); i++ {
			if overlaps[i].span.OrigStartMs > overlaps[i-1].span.OrigEndMs {
				hasGap = true
				break
			}
		}
		if !hasGap {
			first := overlaps[0]
			last := overlaps[len(overlaps)-1]
			mapped := seg
			mapped.StartMs = first.span.OrigStartMs + (first.ovStart - first.span.ClipStartMs)
			mapped.EndMs = min(last.span.OrigEndMs, last.span.OrigStartMs+(last.ovEnd-last.span.ClipStartMs))
			out = append(out, mapped)
			continue
		}

		text := strings.TrimSpace(seg.Text)
		runes := []rune(text)
		if len(runes) < 2 {
			best := overlaps[0]
			for _, ov := range overlaps[1:] {
				if ov.ovEnd-ov.ovStart > best.ovEnd-best.ovStart {
					best = ov
				}
			}
			mapped := seg
			mapped.StartMs = best.span.OrigStartMs + (best.ovStart - best.span.ClipStartMs)
			mapped.EndMs = min(best.span.OrigEndMs, best.span.OrigStartMs+(best.ovEnd-best.span.ClipStartMs))
			out = append(out, mapped)
			continue
		}

		var totalDur int64
		for _, ov := range overlaps {
			totalDur += ov.ovEnd - ov.ovStart
		}
		cuts := make([]int, len(overlaps)+1)
		cuts[len(overlaps)] = len(runes)
		var accDur int64
		for i := 0; i < len(overlaps)-1; i++ {
			accDur += overlaps[i].ovEnd - overlaps[i].ovStart
			target := int(math.Round(float64(len(runes)) * float64(accDur) / float64(totalDur)))
			target = max(cuts[i], min(len(runes), target))
			cuts[i+1] = snapSplitBoundary(runes, cuts[i], len(runes), target)
		}

		emitted := false
		for i, ov := range overlaps {
			part := strings.TrimSpace(string(runes[cuts[i]:cuts[i+1]]))
			if part == "" {
				continue
			}
			mapped := seg
			mapped.StartMs = ov.span.OrigStartMs + (ov.ovStart - ov.span.ClipStartMs)
			mapped.EndMs = min(ov.span.OrigEndMs, ov.span.OrigStartMs+(ov.ovEnd-ov.span.ClipStartMs))
			mapped.Text = part
			out = append(out, mapped)
			emitted = true
		}
		if !emitted {
			best := overlaps[0]
			for _, ov := range overlaps[1:] {
				if ov.ovEnd-ov.ovStart > best.ovEnd-best.ovStart {
					best = ov
				}
			}
			mapped := seg
			mapped.StartMs = best.span.OrigStartMs + (best.ovStart - best.span.ClipStartMs)
			mapped.EndMs = min(best.span.OrigEndMs, best.span.OrigStartMs+(best.ovEnd-best.span.ClipStartMs))
			out = append(out, mapped)
		}
	}
	return out
}

func snapSplitBoundary(runes []rune, minPos, maxPos, target int) int {
	if target <= minPos || target >= maxPos {
		return target
	}
	radius := min(12, max(2, (maxPos-minPos)/4))
	bestPos := target
	bestRank := 0
	bestDist := radius + 1
	for d := 0; d <= radius; d++ {
		for _, sign := range []int{-1, 1} {
			if d == 0 && sign == 1 {
				continue
			}
			pos := target + sign*d
			if pos <= minPos || pos >= maxPos {
				continue
			}
			rank := boundaryRank(runes[pos-1], runes[pos])
			if rank > bestRank || (rank == bestRank && rank > 0 && d < bestDist) {
				bestRank = rank
				bestPos = pos
				bestDist = d
			}
		}
	}
	return bestPos
}

func boundaryRank(prev, next rune) int {
	switch prev {
	case '。', '！', '？', '；', '.', '!', '?', ';':
		return 3
	case '，', '、', ',', ':':
		return 2
	}
	if unicode.IsSpace(prev) || unicode.IsSpace(next) {
		return 1
	}
	return 0
}
