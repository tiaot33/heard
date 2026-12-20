package pipeline

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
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

const maxFFmpegStderrBytes = 8 << 10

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

func SplitDualTrackWAV(ctx context.Context, ffmpegBin, inputPath, outDir string) (leftPath, rightPath string, err error) {
	if probe, probeErr := ingest.ProbeAudio(ctx, inputPath); probeErr == nil && probe.Channels > 0 && probe.Channels != 2 {
		return "", "", permanentErrorf("cannot split dual-track audio: input has %d channel(s), expected 2", probe.Channels)
	}

	if strings.TrimSpace(ffmpegBin) == "" {
		ffmpegBin = "ffmpeg"
	}
	leftPath = filepath.Join(outDir, "left.wav")
	rightPath = filepath.Join(outDir, "right.wav")

	cmd := exec.CommandContext(ctx, ffmpegBin,
		"-hide_banner",
		"-loglevel", "error",
		"-nostdin",
		"-y",
		"-i", inputPath,
		"-filter_complex", "channelsplit=channel_layout=stereo[left][right]",
		"-map", "[left]", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", leftPath,
		"-map", "[right]", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", rightPath,
	)

	var stderr limitedBuffer
	stderr.limit = maxFFmpegStderrBytes
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", "", fmt.Errorf("ffmpeg dual-track split failed: %w: %s", err, msg)
		}
		return "", "", fmt.Errorf("ffmpeg dual-track split failed: %w", err)
	}

	for _, p := range []string{leftPath, rightPath} {
		info, statErr := os.Stat(p)
		if statErr != nil || info.Size() <= 44 {
			return "", "", fmt.Errorf("ffmpeg produced invalid split output %s", filepath.Base(p))
		}
	}
	return leftPath, rightPath, nil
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

func buildExtractSpeechClipArgs(inputPath, outPath string, sourceOffsetMs, sourceEndMs int64) []string {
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
	return append(args, "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", outPath)
}

func ExtractSpeechClipWAV(ctx context.Context, ffmpegBin, inputPath, outPath string, sourceOffsetMs, sourceEndMs int64) error {
	ffmpegBin = cmp.Or(strings.TrimSpace(ffmpegBin), "ffmpeg")
	args := buildExtractSpeechClipArgs(inputPath, outPath, sourceOffsetMs, sourceEndMs)
	if err := runFFmpeg(ctx, ffmpegBin, args, "ffmpeg extract speech clip"); err != nil {
		return err
	}

	info, statErr := os.Stat(outPath)
	if statErr != nil || info.Size() <= 44 {
		return fmt.Errorf("ffmpeg produced invalid speech clip %s", filepath.Base(outPath))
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
