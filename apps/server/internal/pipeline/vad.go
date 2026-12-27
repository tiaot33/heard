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

	"github.com/tiaot33/heard/apps/server/internal/db"
)

const (
	defaultVADMinGap                     = 3 * time.Minute
	defaultVADMaxEpisodeDuration         = 45 * time.Minute
	defaultVADSileroThreshold            = 0.5
	defaultVADFFmpegNoiseDB              = -35.0
	defaultVADNearfieldAbsDB             = -26.0
	defaultVADNearfieldSNRDB             = 10.0
	defaultVADNearfieldMinLoudDuration   = 400 * time.Millisecond
	defaultVADNearfieldWindow            = 18 * time.Second
	defaultVADNearfieldNoiseWindow       = 45 * time.Second
	defaultOfflineBeanVADMinGap          = 75 * time.Second
	defaultOfflineBeanVADMaxEpisodeDur   = 20 * time.Minute
	defaultOfflineBeanVADMinSpeechDur    = 6 * time.Second
	// Fixed conservative low-density secondary-split defaults (kept as defaults on VADConfig
	// rather than extra CLI/env knobs; tune via VADConfig in code/tests if needed).
	defaultVADLowDensityMinSpan        = 4 * time.Minute
	defaultVADLowDensityMaxSpeechRatio = 0.15
	defaultVADLowDensitySplitGap       = 25 * time.Second
	defaultFFmpegSilenceDuration       = 1500 * time.Millisecond
	minFFmpegSilenceDuration           = 100 * time.Millisecond
	maxSileroStdoutBytes               = 16 << 20
	maxVADStderrTailLines              = 20
	defaultSileroVADTimeout            = 10 * time.Minute
	defaultSileroVADWaitDelay          = 2 * time.Second
)

type SpeechSegment = db.SpeechSegment

// VADSourceOverride overrides episode slicing thresholds for a specific source_type.
type VADSourceOverride struct {
	MinGap             *time.Duration
	MaxEpisodeDuration *time.Duration
	MinSpeechDuration  *time.Duration
}

// DefaultVADSourceOverrides returns built-in compact slicing overrides for all-day
// single-track wearable recorders (`offline_bean`).
func DefaultVADSourceOverrides() map[string]VADSourceOverride {
	return map[string]VADSourceOverride{
		"offline_bean": {
			MinGap:             new(defaultOfflineBeanVADMinGap),
			MaxEpisodeDuration: new(defaultOfflineBeanVADMaxEpisodeDur),
			MinSpeechDuration:  new(defaultOfflineBeanVADMinSpeechDur),
		},
	}
}

// NearfieldConfig holds dual-threshold local-noise-floor SNR near-field parameters
// forwarded to heard-onnx-helper when near-field filtering is active.
// Set Configured=true when fields are explicitly populated (e.g. from config.Config)
// so valid explicit zero values (AbsDB=0, SNRDB=0, MinLoudDuration=0, Window=0) are
// preserved instead of replaced with defaults.
type NearfieldConfig struct {
	Configured      bool
	AbsDB           float64
	SNRDB           float64
	MinLoudDuration time.Duration
	Window          time.Duration
	NoiseWindow     time.Duration
}

func normalizeNearfieldConfig(nc NearfieldConfig) NearfieldConfig {
	if !nc.Configured {
		if nc.AbsDB == 0 || math.IsNaN(nc.AbsDB) || math.IsInf(nc.AbsDB, 0) {
			nc.AbsDB = defaultVADNearfieldAbsDB
		}
		if nc.SNRDB <= 0 || math.IsNaN(nc.SNRDB) || math.IsInf(nc.SNRDB, 0) {
			nc.SNRDB = defaultVADNearfieldSNRDB
		}
		if nc.MinLoudDuration <= 0 {
			nc.MinLoudDuration = defaultVADNearfieldMinLoudDuration
		}
		if nc.Window <= 0 {
			nc.Window = defaultVADNearfieldWindow
		}
	} else {
		if math.IsNaN(nc.AbsDB) || math.IsInf(nc.AbsDB, 0) || nc.AbsDB < -90 || nc.AbsDB > 0 {
			nc.AbsDB = defaultVADNearfieldAbsDB
		}
		if math.IsNaN(nc.SNRDB) || math.IsInf(nc.SNRDB, 0) || nc.SNRDB < 0 || nc.SNRDB > 60 {
			nc.SNRDB = defaultVADNearfieldSNRDB
		}
		if nc.MinLoudDuration < 0 {
			nc.MinLoudDuration = defaultVADNearfieldMinLoudDuration
		}
		if nc.Window < 0 {
			nc.Window = defaultVADNearfieldWindow
		}
	}
	if nc.NoiseWindow <= 0 {
		nc.NoiseWindow = defaultVADNearfieldNoiseWindow
	}
	nc.Configured = true
	return nc
}

// VADResult carries detected speech segments plus optional near-field keep windows
// returned by heard-onnx-helper when invoked with --nearfield-filter.
type VADResult struct {
	Segments            []SpeechSegment
	NearfieldWindows    []SpeechSegment
	HasNearfieldWindows bool
}

type EpisodeCandidate struct {
	StartMs        int64
	EndMs          int64
	ActiveSpeechMs int64
	ActiveSpans    []SpeechSegment
}

type VADConfig struct {
	Mode                     string
	SileroBin                string
	SileroModel              string
	SileroThreshold          float64
	ONNXThreads              int
	MinGap                   time.Duration
	MaxEpisodeDuration       time.Duration
	MinSpeechDuration        time.Duration
	Padding                  time.Duration
	FFmpegNoiseDB            float64
	NearfieldFilterSources   []string
	NearfieldConfigured      bool
	NearfieldAbsDB           float64
	NearfieldSNRDB           float64
	NearfieldMinLoudDuration time.Duration
	NearfieldWindow          time.Duration
	NearfieldNoiseWindow     time.Duration
	SourceOverrides          map[string]VADSourceOverride
	LowDensityMinSpan        time.Duration
	LowDensityMaxSpeechRatio float64
	LowDensitySplitGap       time.Duration
}

func DefaultVADConfig() VADConfig {
	return VADConfig{
		Mode:                     "auto",
		SileroThreshold:          defaultVADSileroThreshold,
		ONNXThreads:              1,
		MinGap:                   defaultVADMinGap,
		MaxEpisodeDuration:       defaultVADMaxEpisodeDuration,
		MinSpeechDuration:        2 * time.Second,
		Padding:                  500 * time.Millisecond,
		FFmpegNoiseDB:            defaultVADFFmpegNoiseDB,
		NearfieldConfigured:      true,
		NearfieldAbsDB:           defaultVADNearfieldAbsDB,
		NearfieldSNRDB:           defaultVADNearfieldSNRDB,
		NearfieldMinLoudDuration: defaultVADNearfieldMinLoudDuration,
		NearfieldWindow:          defaultVADNearfieldWindow,
		NearfieldNoiseWindow:     defaultVADNearfieldNoiseWindow,
		SourceOverrides:          DefaultVADSourceOverrides(),
		LowDensityMinSpan:        defaultVADLowDensityMinSpan,
		LowDensityMaxSpeechRatio: defaultVADLowDensityMaxSpeechRatio,
		LowDensitySplitGap:       defaultVADLowDensitySplitGap,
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
	if cfg.ONNXThreads <= 0 {
		cfg.ONNXThreads = 1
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
	nf := normalizeNearfieldConfig(NearfieldConfig{
		Configured:      cfg.NearfieldConfigured,
		AbsDB:           cfg.NearfieldAbsDB,
		SNRDB:           cfg.NearfieldSNRDB,
		MinLoudDuration: cfg.NearfieldMinLoudDuration,
		Window:          cfg.NearfieldWindow,
		NoiseWindow:     cfg.NearfieldNoiseWindow,
	})
	cfg.NearfieldConfigured = nf.Configured
	cfg.NearfieldAbsDB = nf.AbsDB
	cfg.NearfieldSNRDB = nf.SNRDB
	cfg.NearfieldMinLoudDuration = nf.MinLoudDuration
	cfg.NearfieldWindow = nf.Window
	cfg.NearfieldNoiseWindow = nf.NoiseWindow
	if cfg.LowDensityMinSpan <= 0 {
		cfg.LowDensityMinSpan = defaultVADLowDensityMinSpan
	}
	if cfg.LowDensityMaxSpeechRatio <= 0 || cfg.LowDensityMaxSpeechRatio >= 1 || math.IsNaN(cfg.LowDensityMaxSpeechRatio) || math.IsInf(cfg.LowDensityMaxSpeechRatio, 0) {
		cfg.LowDensityMaxSpeechRatio = defaultVADLowDensityMaxSpeechRatio
	}
	if cfg.LowDensitySplitGap <= 0 {
		cfg.LowDensitySplitGap = defaultVADLowDensitySplitGap
	}
	if len(cfg.SourceOverrides) > 0 {
		norm := make(map[string]VADSourceOverride, len(cfg.SourceOverrides))
		for k, ov := range cfg.SourceOverrides {
			nk := strings.ToLower(strings.TrimSpace(k))
			if nk == "" {
				continue
			}
			norm[nk] = ov
		}
		cfg.SourceOverrides = norm
	}
	return cfg
}

// NearfieldConfig extracts normalized dual-threshold near-field parameters.
func (cfg VADConfig) NearfieldConfig() NearfieldConfig {
	return normalizeNearfieldConfig(NearfieldConfig{
		Configured:      cfg.NearfieldConfigured,
		AbsDB:           cfg.NearfieldAbsDB,
		SNRDB:           cfg.NearfieldSNRDB,
		MinLoudDuration: cfg.NearfieldMinLoudDuration,
		Window:          cfg.NearfieldWindow,
		NoiseWindow:     cfg.NearfieldNoiseWindow,
	})
}

// ForSourceType returns a normalized VADConfig with any matching per-source
// slicing overrides applied (trimmed, case-insensitive).
func (cfg VADConfig) ForSourceType(sourceType string) VADConfig {
	eff := normalizeVADConfig(cfg)
	key := strings.ToLower(strings.TrimSpace(sourceType))
	if key == "" || len(eff.SourceOverrides) == 0 {
		return eff
	}
	ov, ok := eff.SourceOverrides[key]
	if !ok {
		return eff
	}
	if ov.MinGap != nil && *ov.MinGap > 0 {
		eff.MinGap = *ov.MinGap
	}
	if ov.MaxEpisodeDuration != nil && *ov.MaxEpisodeDuration > 0 {
		eff.MaxEpisodeDuration = *ov.MaxEpisodeDuration
	}
	if ov.MinSpeechDuration != nil && *ov.MinSpeechDuration >= 0 {
		eff.MinSpeechDuration = *ov.MinSpeechDuration
	}
	return eff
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

// WithVADNearfieldFilter annotates ctx to indicate whether near-field filtering
// was requested for the current source without changing the VADDetector interface.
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

// NearfieldVADDetector is an optional extension implemented by detectors that can
// return explicit near-field keep windows alongside detected speech segments.
type NearfieldVADDetector interface {
	VADDetector
	DetectSpeechWithNearfield(ctx context.Context, audioPath string, totalDurationMs int64) (VADResult, error)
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
	res, err := d.DetectSpeechWithNearfield(ctx, audioPath, totalDurationMs)
	return res.Segments, err
}

func (d *fallbackVADDetector) DetectSpeechWithNearfield(ctx context.Context, audioPath string, totalDurationMs int64) (VADResult, error) {
	if nfDet, ok := d.primary.(NearfieldVADDetector); ok {
		res, err := nfDet.DetectSpeechWithNearfield(ctx, audioPath, totalDurationMs)
		if err == nil || ctx.Err() != nil {
			return res, err
		}
		if d.logger != nil {
			d.logger.Warn("silero VAD failed in auto mode; falling back to ffmpeg silencedetect", "err", err)
		}
	} else {
		segs, err := d.primary.DetectSpeech(ctx, audioPath, totalDurationMs)
		if err == nil || ctx.Err() != nil {
			return VADResult{Segments: segs}, err
		}
		if d.logger != nil {
			d.logger.Warn("silero VAD failed in auto mode; falling back to ffmpeg silencedetect", "err", err)
		}
	}
	segs, err := d.fallback.DetectSpeech(ctx, audioPath, totalDurationMs)
	return VADResult{Segments: segs}, err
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
						Threads:   cfg.ONNXThreads,
						Nearfield: cfg.NearfieldConfig(),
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
			Threads:   cfg.ONNXThreads,
			Nearfield: cfg.NearfieldConfig(),
		}, nil
	case "ffmpeg":
		return ffmpegDetector, nil
	case "auto":
		return buildLocalFallback(), nil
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
	Threads   int
	Timeout   time.Duration
	Nearfield NearfieldConfig
}

func withONNXThreadEnv(base []string, threads int) []string {
	t := strconv.Itoa(max(1, threads))
	overrides := map[string]string{
		"OMP_NUM_THREADS":          t,
		"OPENBLAS_NUM_THREADS":     t,
		"MKL_NUM_THREADS":          t,
		"NUMEXPR_NUM_THREADS":      t,
		"VECLIB_MAXIMUM_THREADS":   t,
		"ORT_INTRA_OP_NUM_THREADS": t,
		"ORT_INTER_OP_NUM_THREADS": "1",
		"HEARD_ONNX_THREADS":       t,
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, drop := overrides[k]; drop {
				continue
			}
		}
		out = append(out, entry)
	}
	for _, k := range []string{
		"OMP_NUM_THREADS",
		"OPENBLAS_NUM_THREADS",
		"MKL_NUM_THREADS",
		"NUMEXPR_NUM_THREADS",
		"VECLIB_MAXIMUM_THREADS",
		"ORT_INTRA_OP_NUM_THREADS",
		"ORT_INTER_OP_NUM_THREADS",
		"HEARD_ONNX_THREADS",
	} {
		out = append(out, k+"="+overrides[k])
	}
	return out
}

func (v *SileroCLIVAD) DetectSpeech(ctx context.Context, audioPath string, totalDurationMs int64) ([]SpeechSegment, error) {
	res, err := v.DetectSpeechWithNearfield(ctx, audioPath, totalDurationMs)
	if err != nil {
		return nil, err
	}
	return res.Segments, nil
}

func (v *SileroCLIVAD) DetectSpeechWithNearfield(ctx context.Context, audioPath string, totalDurationMs int64) (VADResult, error) {
	bin := strings.TrimSpace(v.Bin)
	if bin == "" {
		return VADResult{}, permanentErrorf("silero VAD binary is not configured")
	}
	threshold := v.Threshold
	if threshold <= 0 || threshold >= 1 {
		threshold = defaultVADSileroThreshold
	}
	threads := max(1, v.Threads)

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
		"--threads", strconv.Itoa(threads),
	)
	if VADNearfieldFilterFromContext(ctx) {
		nf := normalizeNearfieldConfig(v.Nearfield)
		args = append(args,
			"--nearfield-filter",
			"--nearfield-abs-db", strconv.FormatFloat(nf.AbsDB, 'f', -1, 64),
			"--nearfield-snr-db", strconv.FormatFloat(nf.SNRDB, 'f', -1, 64),
			"--nearfield-min-loud-ms", strconv.FormatInt(nf.MinLoudDuration.Milliseconds(), 10),
			"--nearfield-window-sec", strconv.FormatFloat(nf.Window.Seconds(), 'f', -1, 64),
			"--nearfield-noise-window-sec", strconv.FormatFloat(nf.NoiseWindow.Seconds(), 'f', -1, 64),
		)
	}

	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.WaitDelay = defaultSileroVADWaitDelay
	cmd.Env = withONNXThreadEnv(os.Environ(), threads)

	var (
		stdout bytes.Buffer
		stderr limitedBuffer
	)
	stderr.limit = maxFFmpegStderrBytes
	cmd.Stderr = &stderr

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return VADResult{}, fmt.Errorf("silero VAD stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return VADResult{}, fmt.Errorf("start silero VAD %q: %w", bin, err)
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
		return VADResult{}, fmt.Errorf("silero VAD output exceeds %d bytes limit", maxSileroStdoutBytes)
	}
	waitErr := cmd.Wait()
	if runCtx.Err() != nil {
		return VADResult{}, fmt.Errorf("silero VAD canceled: %w", runCtx.Err())
	}
	if readErr != nil {
		return VADResult{}, fmt.Errorf("read silero VAD output: %w", readErr)
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return VADResult{}, fmt.Errorf("silero VAD failed: %w: %s", waitErr, msg)
		}
		return VADResult{}, fmt.Errorf("silero VAD failed: %w", waitErr)
	}
	_, _ = stdout.Write(raw)

	return parseSileroVADResult(stdout.Bytes(), totalDurationMs)
}

type rawSileroSegment struct {
	StartMs *int64   `json:"start_ms"`
	EndMs   *int64   `json:"end_ms"`
	Start   *float64 `json:"start"`
	End     *float64 `json:"end"`
}

func decodeRawSileroSegments(items []rawSileroSegment, totalDurationMs int64, label string) ([]SpeechSegment, error) {
	out := make([]SpeechSegment, 0, len(items))
	for i, it := range items {
		var startMs, endMs int64
		switch {
		case it.StartMs != nil && it.EndMs != nil:
			startMs = *it.StartMs
			endMs = *it.EndMs
		case it.Start != nil && it.End != nil:
			if math.IsNaN(*it.Start) || math.IsInf(*it.Start, 0) || math.IsNaN(*it.End) || math.IsInf(*it.End, 0) {
				return nil, fmt.Errorf("silero VAD %s %d contains non-finite bounds", label, i)
			}
			startMs = int64(math.Round(*it.Start * 1000))
			endMs = int64(math.Round(*it.End * 1000))
		default:
			return nil, fmt.Errorf("silero VAD %s %d missing required start/end bounds", label, i)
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

func parseSileroVADOutput(raw []byte, totalDurationMs int64) ([]SpeechSegment, error) {
	res, err := parseSileroVADResult(raw, totalDurationMs)
	if err != nil {
		return nil, err
	}
	return res.Segments, nil
}

func parseSileroVADResult(raw []byte, totalDurationMs int64) (VADResult, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return VADResult{}, nil
	}

	var (
		items        []rawSileroSegment
		nfItems      []rawSileroSegment
		hasNFWindows bool
	)
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return VADResult{}, fmt.Errorf("decode silero VAD segment array: %w", err)
		}
	case '{':
		var env struct {
			Segments         jsontext.Value `json:"segments"`
			NearfieldWindows jsontext.Value `json:"nearfield_windows"`
		}
		if err := json.Unmarshal(trimmed, &env); err != nil {
			return VADResult{}, fmt.Errorf("decode silero VAD object: %w", err)
		}
		segRaw := bytes.TrimSpace(env.Segments)
		if len(segRaw) == 0 || segRaw[0] != '[' {
			return VADResult{}, fmt.Errorf("silero VAD object output missing required \"segments\" array")
		}
		if err := json.Unmarshal(segRaw, &items); err != nil {
			return VADResult{}, fmt.Errorf("decode silero VAD segments array: %w", err)
		}
		nfRaw := bytes.TrimSpace(env.NearfieldWindows)
		if len(nfRaw) > 0 && !bytes.Equal(nfRaw, []byte("null")) {
			if nfRaw[0] != '[' {
				return VADResult{}, fmt.Errorf("silero VAD \"nearfield_windows\" must be an array")
			}
			if err := json.Unmarshal(nfRaw, &nfItems); err != nil {
				return VADResult{}, fmt.Errorf("decode silero VAD nearfield_windows array: %w", err)
			}
			hasNFWindows = true
		}
	default:
		return VADResult{}, fmt.Errorf("unexpected silero VAD JSON output")
	}

	segs, err := decodeRawSileroSegments(items, totalDurationMs, "segment")
	if err != nil {
		return VADResult{}, err
	}
	var nfWins []SpeechSegment
	if hasNFWindows {
		nfWins, err = decodeRawSileroSegments(nfItems, totalDurationMs, "nearfield_window")
		if err != nil {
			return VADResult{}, err
		}
	}
	return VADResult{
		Segments:            segs,
		NearfieldWindows:    nfWins,
		HasNearfieldWindows: hasNFWindows,
	}, nil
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

	lowDensityMinSpanMs := cfg.LowDensityMinSpan.Milliseconds()
	lowDensityMaxRatio := cfg.LowDensityMaxSpeechRatio
	lowDensitySplitGapMs := cfg.LowDensitySplitGap.Milliseconds()

	var preSplit [][]SpeechSegment
	for _, g := range groups {
		preSplit = append(preSplit, splitLowDensityGroup(g, lowDensityMinSpanMs, lowDensityMaxRatio, lowDensitySplitGapMs)...)
	}

	var bounded [][]SpeechSegment
	for _, g := range preSplit {
		for _, sub := range splitGroupByMaxDuration(g, maxEpMs) {
			bounded = append(bounded, splitLowDensityGroup(sub, lowDensityMinSpanMs, lowDensityMaxRatio, lowDensitySplitGapMs)...)
		}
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

// splitLowDensityGroup breaks up sparse, long-spanning candidate groups (for example,
// cafeteria ambient bursts bridged by a wide min_gap) by re-splitting with tightGapMs
// whenever spanMs > minSpanMs and activeMs / spanMs < maxRatio.
func splitLowDensityGroup(segs []SpeechSegment, minSpanMs int64, maxRatio float64, tightGapMs int64) [][]SpeechSegment {
	if len(segs) <= 1 || minSpanMs <= 0 || maxRatio <= 0 || tightGapMs <= 0 {
		return [][]SpeechSegment{segs}
	}
	spanMs := segs[len(segs)-1].EndMs - segs[0].StartMs
	if spanMs <= minSpanMs {
		return [][]SpeechSegment{segs}
	}
	var activeMs int64
	for _, seg := range segs {
		activeMs += seg.EndMs - seg.StartMs
	}
	if float64(activeMs)/float64(spanMs) >= maxRatio {
		return [][]SpeechSegment{segs}
	}

	var out [][]SpeechSegment
	cur := []SpeechSegment{segs[0]}
	for _, seg := range segs[1:] {
		if seg.StartMs-cur[len(cur)-1].EndMs >= tightGapMs {
			out = append(out, cur)
			cur = []SpeechSegment{seg}
		} else {
			cur = append(cur, seg)
		}
	}
	out = append(out, cur)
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
