package pipeline

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/ingest"
)

const (
	maxFFmpegStderrBytes       = 8 << 10
	leftTrackSilentMaxVolumeDB = -65.0
	minValidOggOpusBytes       = 28
	asrOpusBitrate             = "40k"
	correctionAudioMP3Bitrate  = "32k"
	minValidMP3Bytes           = 16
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
	if strings.TrimSpace(dataDir) == "" {
		return "", permanentErrorf("data directory is empty")
	}
	if strings.TrimSpace(storagePath) == "" {
		return "", permanentErrorf("audio storage_path is empty")
	}
	if strings.ContainsRune(storagePath, '\x00') || strings.Contains(storagePath, "\\") {
		return "", permanentErrorf("invalid audio storage_path %q", storagePath)
	}
	if strings.HasPrefix(storagePath, "/") || filepath.IsAbs(storagePath) {
		return "", permanentErrorf("audio storage_path must be relative: %q", storagePath)
	}
	if slices.Contains(strings.Split(storagePath, "/"), "..") {
		return "", permanentErrorf("audio storage_path must not contain '..': %q", storagePath)
	}

	cleanRel := path.Clean(storagePath)
	subRel, ok := strings.CutPrefix(cleanRel, "archive/")
	if !ok || subRel == "" || subRel == "." || subRel == ".." || strings.HasPrefix(subRel, "../") {
		return "", permanentErrorf("audio storage_path must reside under archive/: %q", storagePath)
	}

	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return "", permanentErrorf("resolve data_dir: %w", err)
	}
	absArchiveDir := filepath.Join(absDataDir, "archive")

	root, err := os.OpenRoot(absArchiveDir)
	if err != nil {
		return "", permanentErrorf("open archive root: %w", err)
	}
	defer root.Close()

	info, err := root.Lstat(subRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", permanentErrorf("archived audio not found at %q", cleanRel)
		}
		return "", permanentErrorf("stat archived audio %q: %w", cleanRel, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", permanentErrorf("archived audio %q must not be a symlink", cleanRel)
	}
	if !info.Mode().IsRegular() {
		return "", permanentErrorf("archived audio %q is not a regular file", cleanRel)
	}
	if info.Size() <= 0 {
		return "", permanentErrorf("archived audio %q is empty", cleanRel)
	}

	return filepath.Join(absArchiveDir, filepath.FromSlash(subRel)), nil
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
		"-filter_complex", "aresample=16000,channelsplit=channel_layout=stereo[l][r];[l]volumedetect[lout]",
		"-map", "[lout]", "-ac", "1", "-c:a", "libopus", "-b:a", asrOpusBitrate, "-vbr", "on", "-application", "audio", leftPath,
		"-map", "[r]", "-ac", "1", "-c:a", "libopus", "-b:a", asrOpusBitrate, "-vbr", "on", "-application", "audio", rightPath,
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
	info, err := os.Stat(p)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() <= minValidOggOpusBytes {
		return fmt.Errorf("file size %d too small", info.Size())
	}
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return err
	}
	if string(magic[:]) != "OggS" {
		return fmt.Errorf("unexpected container magic %q", string(magic[:]))
	}
	return nil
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
	if ms < 0 {
		ms = 0
	}
	return strconv.FormatFloat(float64(ms)/1000.0, 'f', 3, 64)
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

const hybridAccurateSeekTailMs int64 = 5_000

func buildHybridSeekInputArgs(inputPath string, sourceOffsetMs, sourceEndMs int64) []string {
	if sourceOffsetMs < 0 {
		sourceOffsetMs = 0
	}

	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-nostdin",
		"-y",
	}
	if sourceOffsetMs > hybridAccurateSeekTailMs {
		args = append(args,
			"-ss", formatFFmpegSeconds(sourceOffsetMs-hybridAccurateSeekTailMs),
			"-i", inputPath,
			"-vn",
			"-ss", formatFFmpegSeconds(hybridAccurateSeekTailMs),
		)
	} else {
		args = append(args, "-i", inputPath, "-vn")
		if sourceOffsetMs > 0 {
			args = append(args, "-ss", formatFFmpegSeconds(sourceOffsetMs))
		}
	}
	if sourceEndMs > sourceOffsetMs {
		args = append(args, "-t", formatFFmpegSeconds(sourceEndMs-sourceOffsetMs))
	}
	return args
}

func buildExtractSpeechClipArgs(inputPath, outPath string, sourceOffsetMs, sourceEndMs int64) []string {
	return append(buildHybridSeekInputArgs(inputPath, sourceOffsetMs, sourceEndMs),
		"-ac", "1",
		"-ar", "16000",
		"-c:a", "libopus",
		"-b:a", asrOpusBitrate,
		"-vbr", "on",
		"-application", "audio",
		outPath,
	)
}

func ExtractSpeechClipOpus(ctx context.Context, ffmpegBin, inputPath, outPath string, sourceOffsetMs, sourceEndMs int64) error {
	ffmpegBin = cmp.Or(strings.TrimSpace(ffmpegBin), "ffmpeg")
	args := buildExtractSpeechClipArgs(inputPath, outPath, sourceOffsetMs, sourceEndMs)
	if err := runFFmpeg(ctx, ffmpegBin, args, "ffmpeg extract speech clip"); err != nil {
		return err
	}

	if err := verifyOggOpusFile(outPath); err != nil {
		return fmt.Errorf("ffmpeg produced invalid speech clip %s: %w", filepath.Base(outPath), err)
	}
	return nil
}

func buildExtractAudioClipMP3Args(inputPath, outPath string, sourceOffsetMs, sourceEndMs int64) []string {
	return append(buildHybridSeekInputArgs(inputPath, sourceOffsetMs, sourceEndMs),
		"-ac", "1",
		"-ar", "16000",
		"-c:a", "libmp3lame",
		"-b:a", correctionAudioMP3Bitrate,
		"-f", "mp3",
		outPath,
	)
}

func verifyMP3File(p string) error {
	info, err := os.Stat(p)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() < minValidMP3Bytes {
		return fmt.Errorf("file size %d too small", info.Size())
	}
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	var magic [3]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return err
	}
	isID3 := magic[0] == 'I' && magic[1] == 'D' && magic[2] == '3'
	isMPEGFrameSync := magic[0] == 0xFF && (magic[1]&0xE0) == 0xE0
	if !isID3 && !isMPEGFrameSync {
		return fmt.Errorf("unexpected MP3 header bytes %x", magic[:])
	}
	return nil
}

// ExtractAudioClipMP3 slices a contiguous interval [sourceOffsetMs, sourceEndMs) using
// hybrid exact -ss seeking (never atrim+concat silence splicing) and encodes it as
// 16kHz mono 32kbps MP3 for OpenAI-compatible multimodal input_audio requests.
func ExtractAudioClipMP3(ctx context.Context, ffmpegBin, inputPath, outPath string, sourceOffsetMs, sourceEndMs int64) error {
	ffmpegBin = cmp.Or(strings.TrimSpace(ffmpegBin), "ffmpeg")
	args := buildExtractAudioClipMP3Args(inputPath, outPath, sourceOffsetMs, sourceEndMs)
	if err := runFFmpeg(ctx, ffmpegBin, args, "ffmpeg extract mp3 clip"); err != nil {
		return err
	}
	if err := verifyMP3File(outPath); err != nil {
		return fmt.Errorf("ffmpeg produced invalid MP3 clip %s: %w", filepath.Base(outPath), err)
	}
	return nil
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
