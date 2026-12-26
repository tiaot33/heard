package pipeline

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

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
	defaultSileroVADTimeout      = 10 * time.Minute
	defaultSileroVADWaitDelay    = 2 * time.Second
	defaultLocalInferVADTimeout  = 10 * time.Minute
	maxLocalInferVADErrorBytes   = 4 << 10
)

type SpeechSegment = db.SpeechSegment

type EpisodeCandidate struct {
	StartMs        int64
	EndMs          int64
	ActiveSpeechMs int64
	ActiveSpans    []SpeechSegment
}

type VADConfig struct {
	Mode                   string
	SileroBin              string
	SileroModel            string
	SileroThreshold        float64
	MinGap                 time.Duration
	MaxEpisodeDuration     time.Duration
	MinSpeechDuration      time.Duration
	Padding                time.Duration
	FFmpegNoiseDB          float64
	NearfieldFilterSources []string
	LocalInferURL          string
	LocalInferAPIKey       string
	LocalInferActive       func() bool
	LocalInferTimeout      time.Duration
}

func DefaultVADConfig() VADConfig {
	return VADConfig{
		Mode:               "auto",
		SileroThreshold:    defaultVADSileroThreshold,
		MinGap:             defaultVADMinGap,
		MaxEpisodeDuration: defaultVADMaxEpisodeDuration,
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
	cfg.LocalInferURL = strings.TrimRight(strings.TrimSpace(cfg.LocalInferURL), "/")
	cfg.LocalInferAPIKey = strings.TrimSpace(cfg.LocalInferAPIKey)
	if cfg.SileroThreshold <= 0 || cfg.SileroThreshold >= 1 || math.IsNaN(cfg.SileroThreshold) || math.IsInf(cfg.SileroThreshold, 0) {
		cfg.SileroThreshold = defaultVADSileroThreshold
	}
	if cfg.MinGap <= 0 {
		cfg.MinGap = defaultVADMinGap
	}
	if cfg.MaxEpisodeDuration <= 0 {
		cfg.MaxEpisodeDuration = defaultVADMaxEpisodeDuration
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
	cfg.NearfieldFilterSources = normalizeNearfieldSources(cfg.NearfieldFilterSources)
	return cfg
}

func normalizeNearfieldSources(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	var out []string
	seen := make(map[string]struct{}, len(items))
	for _, raw := range items {
		for part := range strings.SplitSeq(raw, ",") {
			norm := strings.ToLower(strings.TrimSpace(part))
			if norm == "" {
				continue
			}
			if _, ok := seen[norm]; ok {
				continue
			}
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
	}
	return out
}

// ShouldNearfieldFilter reports whether sourceType matches NearfieldFilterSources
// (trimmed and case-insensitive).
func (cfg VADConfig) ShouldNearfieldFilter(sourceType string) bool {
	target := strings.ToLower(strings.TrimSpace(sourceType))
	if target == "" {
		return false
	}
	for _, raw := range cfg.NearfieldFilterSources {
		for part := range strings.SplitSeq(raw, ",") {
			if strings.EqualFold(strings.TrimSpace(part), target) {
				return true
			}
		}
	}
	return false
}

type vadNearfieldFilterCtxKey struct{}

// WithVADNearfieldFilter annotates ctx so LocalInferVAD sends nearfield_filter=true
// on POST /v1/audio/vad without changing the VADDetector interface.
func WithVADNearfieldFilter(ctx context.Context, enabled bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, vadNearfieldFilterCtxKey{}, enabled)
}

// VADNearfieldFilterFromContext reports whether near-field filtering was requested on ctx.
func VADNearfieldFilterFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	enabled, _ := ctx.Value(vadNearfieldFilterCtxKey{}).(bool)
	return enabled
}

type VADDetector interface {
	DetectSpeech(ctx context.Context, audioPath string, totalDurationMs int64) ([]SpeechSegment, error)
}

func computeFFmpegSilenceDuration(cfg VADConfig) time.Duration {
	minPos := defaultFFmpegSilenceDuration
	if cfg.MinGap > 0 && cfg.MinGap < minPos {
		minPos = cfg.MinGap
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

type dynamicLocalInferVAD struct {
	local    VADDetector
	fallback VADDetector
	active   func() bool
}

func (d *dynamicLocalInferVAD) DetectSpeech(ctx context.Context, audioPath string, totalDurationMs int64) ([]SpeechSegment, error) {
	if d.active != nil && d.active() {
		return d.local.DetectSpeech(ctx, audioPath, totalDurationMs)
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

	buildLocalFallback := func() VADDetector {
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
				}
			}
		}
		return ffmpegDetector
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
		localFallback := buildLocalFallback()
		if cfg.LocalInferURL != "" {
			liDetector := &LocalInferVAD{
				BaseURL:   cfg.LocalInferURL,
				APIKey:    cfg.LocalInferAPIKey,
				Threshold: cfg.SileroThreshold,
				Timeout:   cfg.LocalInferTimeout,
			}
			if cfg.LocalInferActive == nil {
				return liDetector, nil
			}
			return &dynamicLocalInferVAD{
				local:    liDetector,
				fallback: localFallback,
				active:   cfg.LocalInferActive,
			}, nil
		}
		return localFallback, nil
	case "disabled":
		return nil, permanentErrorf("VAD slicing is disabled")
	default:
		return nil, permanentErrorf("unsupported VAD mode %q", cfg.Mode)
	}
}

type LocalInferVAD struct {
	BaseURL    string
	APIKey     string
	Threshold  float64
	Timeout    time.Duration
	HTTPClient *http.Client
}

func (v *LocalInferVAD) DetectSpeech(ctx context.Context, audioPath string, totalDurationMs int64) ([]SpeechSegment, error) {
	base := strings.TrimRight(strings.TrimSpace(v.BaseURL), "/")
	if base == "" {
		return nil, permanentErrorf("local_infer VAD base URL is not configured")
	}
	if lower := strings.ToLower(base); strings.HasSuffix(lower, "/v1") {
		base = strings.TrimRight(base[:len(base)-3], "/")
	}
	endpoint := base + "/v1/audio/vad"

	audioFile, err := os.Open(audioPath)
	if err != nil {
		return nil, fmt.Errorf("open audio file for local_infer VAD: %w", err)
	}
	defer audioFile.Close()

	threshold := v.Threshold
	if threshold <= 0 || threshold >= 1 || math.IsNaN(threshold) || math.IsInf(threshold, 0) {
		threshold = defaultVADSileroThreshold
	}

	timeout := v.Timeout
	if timeout <= 0 {
		timeout = defaultLocalInferVADTimeout
	}
	client := v.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("local_infer VAD redirects are not allowed")
			},
		}
	}

	pr, pw := io.Pipe()
	bw := bufio.NewWriterSize(pw, 256*1024)
	mw := multipart.NewWriter(bw)
	contentType := mw.FormDataContentType()
	nearfieldFilter := VADNearfieldFilterFromContext(ctx)

	var (
		pipeErr   error
		pipeWG    sync.WaitGroup
		closeOnce sync.Once
	)
	pipeWG.Go(func() {
		writeErr := func() error {
			part, err := mw.CreateFormFile("file", filepath.Base(audioPath))
			if err != nil {
				return err
			}
			if _, err := io.Copy(part, audioFile); err != nil {
				return err
			}
			if err := mw.WriteField("threshold", strconv.FormatFloat(threshold, 'f', -1, 64)); err != nil {
				return err
			}
			if nearfieldFilter {
				if err := mw.WriteField("nearfield_filter", "true"); err != nil {
					return err
				}
			}
			if err := mw.Close(); err != nil {
				return err
			}
			return bw.Flush()
		}()
		pipeErr = writeErr
		_ = pw.CloseWithError(writeErr)
	})
	closePipe := func() {
		closeOnce.Do(func() {
			_ = pr.Close()
			pipeWG.Wait()
		})
	}
	defer closePipe()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, pr)
	if err != nil {
		closePipe()
		return nil, fmt.Errorf("build local_infer VAD request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)
	if key := strings.TrimSpace(v.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := client.Do(req)
	closePipe()
	if err != nil {
		if pipeErr != nil && !errors.Is(pipeErr, io.ErrClosedPipe) && ctx.Err() == nil {
			return nil, fmt.Errorf("local_infer VAD stream failed: %w", pipeErr)
		}
		return nil, fmt.Errorf("local_infer VAD request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, maxLocalInferVADErrorBytes))
		return nil, &provider.APIError{
			Provider:   "local_infer_vad",
			StatusCode: resp.StatusCode,
			Body:       strings.TrimSpace(string(rawErr)),
			RetryAfter: provider.ParseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}

	rawOut, err := io.ReadAll(io.LimitReader(resp.Body, maxSileroStdoutBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read local_infer VAD response: %w", err)
	}
	if len(rawOut) > maxSileroStdoutBytes {
		return nil, fmt.Errorf("local_infer VAD output exceeds %d bytes limit", maxSileroStdoutBytes)
	}
	return parseSileroVADOutput(rawOut, totalDurationMs)
}

type SileroCLIVAD struct {
	Bin       string
	Model     string
	Threshold float64
	Timeout   time.Duration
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

	timeout := v.Timeout
	if timeout <= 0 {
		timeout = defaultSileroVADTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{"--input", audioPath}
	if model := strings.TrimSpace(v.Model); model != "" {
		args = append(args, "--model", model)
	}
	args = append(args,
		"--threshold", strconv.FormatFloat(threshold, 'f', -1, 64),
		"--threads", "1",
	)

	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.WaitDelay = defaultSileroVADWaitDelay
	cmd.Env = append(os.Environ(),
		"OMP_NUM_THREADS=1",
		"OPENBLAS_NUM_THREADS=1",
		"MKL_NUM_THREADS=1",
		"NUMEXPR_NUM_THREADS=1",
		"VECLIB_MAXIMUM_THREADS=1",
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
	stopPipeClose := context.AfterFunc(runCtx, func() {
		_ = stdoutPipe.Close()
	})
	defer stopPipeClose()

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
	if runCtx.Err() != nil {
		return nil, fmt.Errorf("silero VAD canceled: %w", runCtx.Err())
	}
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
		})
	}
	if len(kept) == 0 {
		return nil
	}

	episodes := make([]EpisodeCandidate, 0, len(kept))
	for epIdx, kg := range kept {
		rawStart := kg.activeSpans[0].StartMs
		rawEnd := kg.activeSpans[len(kg.activeSpans)-1].EndMs

		loBound := int64(0)
		if epIdx > 0 {
			prevEp := kept[epIdx-1].activeSpans
			prevE := prevEp[len(prevEp)-1].EndMs
			if gap := rawStart - prevE; gap > 0 {
				loBound = prevE + (gap+1)/2
			} else {
				loBound = rawStart
			}
		}

		hiBound := int64(math.MaxInt64)
		if totalDurationMs > 0 {
			hiBound = totalDurationMs
		}
		if epIdx+1 < len(kept) {
			nextS := kept[epIdx+1].activeSpans[0].StartMs
			if gap := nextS - rawEnd; gap > 0 {
				hiBound = min(hiBound, rawEnd+(gap-1)/2)
			} else {
				hiBound = min(hiBound, rawEnd)
			}
		}

		epStart := min(rawStart, max(loBound, rawStart-paddingMs))
		epEnd := max(rawEnd, min(hiBound, rawEnd+paddingMs))
		if epEnd <= epStart {
			continue
		}
		episodes = append(episodes, EpisodeCandidate{
			StartMs:        epStart,
			EndMs:          epEnd,
			ActiveSpeechMs: kg.activeMs,
			ActiveSpans:    kg.activeSpans,
		})
	}
	return episodes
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

// buildTrackASRWindows partitions a long single-track audio stream into
// silence-aligned windows each <= maxWindowMs so long meetings do not hit
// single-ASR request timeouts.
func buildTrackASRWindows(speech []SpeechSegment, totalDurationMs, maxWindowMs, paddingMs int64) []SpeechSegment {
	if maxWindowMs <= 0 {
		if totalDurationMs <= 0 {
			return nil
		}
		return []SpeechSegment{{StartMs: 0, EndMs: totalDurationMs}}
	}

	raw := make([]SpeechSegment, 0, len(speech))
	for _, seg := range speech {
		s := max(int64(0), seg.StartMs)
		e := seg.EndMs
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

	groups := splitGroupByMaxDuration(merged, maxWindowMs)
	if len(groups) == 0 {
		return nil
	}

	paddingMs = max(int64(0), paddingMs)
	windows := make([]SpeechSegment, 0, len(groups))
	for i, g := range groups {
		if len(g) == 0 {
			continue
		}
		rawStart := g[0].StartMs
		rawEnd := g[len(g)-1].EndMs

		loBound := int64(0)
		if i > 0 {
			prevEnd := groups[i-1][len(groups[i-1])-1].EndMs
			if gap := rawStart - prevEnd; gap > 0 {
				loBound = prevEnd + (gap+1)/2
			} else {
				loBound = rawStart
			}
		}
		hiBound := rawEnd
		if totalDurationMs > 0 {
			hiBound = totalDurationMs
		} else {
			hiBound = rawEnd + paddingMs
		}
		if i+1 < len(groups) {
			nextStart := groups[i+1][0].StartMs
			if gap := nextStart - rawEnd; gap > 0 {
				hiBound = min(hiBound, rawEnd+(gap-1)/2)
			} else {
				hiBound = min(hiBound, rawEnd)
			}
		}

		winStart := min(rawStart, max(loBound, rawStart-paddingMs))
		winEnd := max(rawEnd, min(hiBound, rawEnd+paddingMs))
		if winEnd-winStart > maxWindowMs {
			winStart = rawStart
			winEnd = min(rawEnd, winStart+maxWindowMs)
		}
		if winEnd <= winStart {
			continue
		}
		windows = append(windows, SpeechSegment{StartMs: winStart, EndMs: winEnd})
	}
	return windows
}

func buildUniformASRWindows(totalDurationMs, maxWindowMs int64) []SpeechSegment {
	if totalDurationMs <= 0 || maxWindowMs <= 0 {
		return nil
	}
	var out []SpeechSegment
	for start := int64(0); start < totalDurationMs; start += maxWindowMs {
		end := min(totalDurationMs, start+maxWindowMs)
		if end > start {
			out = append(out, SpeechSegment{StartMs: start, EndMs: end})
		}
	}
	return out
}
