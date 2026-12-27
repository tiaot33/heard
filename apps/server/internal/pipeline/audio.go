package pipeline

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/audioclip"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
)

const (
	maxFFmpegStderrBytes       = 8 << 10
	leftTrackSilentMaxVolumeDB = -65.0
	minValidOggOpusBytes       = 28
	asrOpusSampleRate          = "24000"
	asrOpusBitrate             = "40k"
)

type DualTrackSplitResult struct {
	LeftPath   string
	RightPath  string
	LeftSilent bool
}

type PermanentError struct {
	Err error
}

func (e *PermanentError) Error() string { return e.Err.Error() }
func (e *PermanentError) Unwrap() error { return e.Err }

func permanentErrorf(format string, args ...any) error {
	return &PermanentError{Err: fmt.Errorf(format, args...)}
}

func ResolveArchivedAudioPath(dataDir, storagePath string) (string, error) {
	resolved, err := audioclip.ResolveArchivedAudioPath(dataDir, storagePath)
	if err != nil {
		return "", &PermanentError{Err: err}
	}
	return resolved, nil
}

func SplitDualTrackOpus(ctx context.Context, ffmpegBin, inputPath, outDir string) (DualTrackSplitResult, error) {
	return splitDualTrackOpus(ctx, ffmpegBin, inputPath, outDir, false)
}

func buildSplitDualTrackArgs(inputPath, leftPath, rightPath string) []string {
	return []string{
		"-hide_banner",
		"-nostats",
		"-loglevel", "info",
		"-nostdin",
		"-y",
		"-i", inputPath,
		"-filter_complex", "aresample=" + asrOpusSampleRate + ",channelsplit=channel_layout=stereo[l][r];[l]volumedetect[lout]",
		"-map", "[lout]", "-ac", "1", "-ar", asrOpusSampleRate, "-c:a", "libopus", "-b:a", asrOpusBitrate, "-vbr", "on", "-application", "audio", leftPath,
		"-map", "[r]", "-ac", "1", "-ar", asrOpusSampleRate, "-c:a", "libopus", "-b:a", asrOpusBitrate, "-vbr", "on", "-application", "audio", rightPath,
	}
}

func splitDualTrackOpus(ctx context.Context, ffmpegBin, inputPath, outDir string, channelsVerified bool) (DualTrackSplitResult, error) {
	if !channelsVerified {
		if probe, probeErr := ingest.ProbeAudio(ctx, inputPath); probeErr == nil && probe.Channels > 0 && probe.Channels != 2 {
			return DualTrackSplitResult{}, permanentErrorf("cannot split dual-track audio: input has %d channel(s), expected 2", probe.Channels)
		}
	}

	ffmpegBin = cmp.Or(strings.TrimSpace(ffmpegBin), "ffmpeg")
	leftPath := filepath.Join(outDir, "left.ogg")
	rightPath := filepath.Join(outDir, "right.ogg")

	cmd := exec.CommandContext(ctx, ffmpegBin, buildSplitDualTrackArgs(inputPath, leftPath, rightPath)...)

	stderr := newVolumeDetectStderrWriter(maxFFmpegStderrBytes)
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		stderr.Flush()
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return DualTrackSplitResult{}, fmt.Errorf("ffmpeg dual-track split failed: %w: %s", err, msg)
		}
		return DualTrackSplitResult{}, fmt.Errorf("ffmpeg dual-track split failed: %w", err)
	}
	stderr.Flush()

	for _, p := range []string{leftPath, rightPath} {
		if err := verifyOggOpusFile(p); err != nil {
			return DualTrackSplitResult{}, fmt.Errorf("ffmpeg produced invalid split output %s: %w", filepath.Base(p), err)
		}
	}

	leftSilent := stderr.hasMaxVolume && stderr.maxVolumeDB <= leftTrackSilentMaxVolumeDB
	return DualTrackSplitResult{
		LeftPath:   leftPath,
		RightPath:  rightPath,
		LeftSilent: leftSilent,
	}, nil
}

func verifyOggOpusFile(p string) error {
	return audioclip.VerifyOggOpusFile(p)
}

type volumeDetectStderrWriter struct {
	limited      limitedBuffer
	lineBuf      bytes.Buffer
	hasMaxVolume bool
	maxVolumeDB  float64
}

func newVolumeDetectStderrWriter(limit int) *volumeDetectStderrWriter {
	return &volumeDetectStderrWriter{
		limited: limitedBuffer{limit: limit},
	}
}

func (w *volumeDetectStderrWriter) Write(p []byte) (int, error) {
	_, _ = w.limited.Write(p)
	for _, b := range p {
		if b == '\n' || b == '\r' {
			w.parseLine(w.lineBuf.String())
			w.lineBuf.Reset()
			continue
		}
		if w.lineBuf.Len() < 1024 {
			w.lineBuf.WriteByte(b)
		}
	}
	return len(p), nil
}

func (w *volumeDetectStderrWriter) Flush() {
	if w.lineBuf.Len() > 0 {
		w.parseLine(w.lineBuf.String())
		w.lineBuf.Reset()
	}
}

func (w *volumeDetectStderrWriter) String() string {
	return w.limited.String()
}

func (w *volumeDetectStderrWriter) parseLine(line string) {
	_, after, ok := strings.Cut(line, "max_volume:")
	if !ok {
		return
	}
	fields := strings.Fields(after)
	if len(fields) == 0 {
		return
	}
	valStr := fields[0]
	if strings.EqualFold(valStr, "-inf") {
		w.hasMaxVolume = true
		w.maxVolumeDB = math.Inf(-1)
		return
	}
	if v, err := strconv.ParseFloat(valStr, 64); err == nil && !math.IsNaN(v) {
		w.hasMaxVolume = true
		w.maxVolumeDB = v
	}
}

func formatFFmpegSeconds(ms int64) string {
	return audioclip.FormatFFmpegSeconds(ms)
}

func runFFmpeg(ctx context.Context, ffmpegBin string, args []string, op string) error {
	cmd := exec.CommandContext(ctx, ffmpegBin, args...)
	var stderr limitedBuffer
	stderr.limit = maxFFmpegStderrBytes
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("%s failed: %w: %s", op, err, msg)
		}
		return fmt.Errorf("%s failed: %w", op, err)
	}
	return nil
}

func buildHybridSeekInputArgs(inputPath string, sourceOffsetMs, sourceEndMs int64) []string {
	return audioclip.BuildHybridSeekInputArgs(inputPath, sourceOffsetMs, sourceEndMs)
}

func buildExtractSpeechClipArgs(inputPath, outPath string, sourceOffsetMs, sourceEndMs int64) []string {
	return audioclip.BuildExtractSpeechClipArgs(inputPath, outPath, sourceOffsetMs, sourceEndMs)
}

// ExtractSpeechClipOpus slices a contiguous interval [sourceOffsetMs, sourceEndMs)
// using hybrid exact -ss seeking (never atrim+concat silence splicing) and encodes it
// as 24kHz mono Ogg Opus (BSD-3-Clause libopus) with OggS header verification.
func ExtractSpeechClipOpus(ctx context.Context, ffmpegBin, inputPath, outPath string, sourceOffsetMs, sourceEndMs int64) error {
	return audioclip.ExtractSpeechClipOpus(ctx, ffmpegBin, inputPath, outPath, sourceOffsetMs, sourceEndMs)
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() < b.limit {
		remain := b.limit - b.buf.Len()
		_, _ = b.buf.Write(p[:min(len(p), remain)])
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	raw := b.buf.Bytes()
	for i := len(raw) - 1; i >= 0 && len(raw)-i <= utf8.UTFMax; i-- {
		if utf8.RuneStart(raw[i]) {
			if !utf8.FullRune(raw[i:]) {
				raw = raw[:i]
			}
			break
		}
	}
	return strings.ToValidUTF8(string(raw), "\uFFFD")
}
