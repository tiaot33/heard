package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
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

	cleanRel := path.Clean(storagePath)
	if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") || strings.HasPrefix(cleanRel, "/") {
		return "", permanentErrorf("audio storage_path escapes data_dir: %q", storagePath)
	}

	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return "", permanentErrorf("resolve data_dir: %w", err)
	}

	root, err := os.OpenRoot(absDataDir)
	if err != nil {
		return "", permanentErrorf("open data_dir root: %w", err)
	}
	defer root.Close()

	info, err := root.Stat(cleanRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", permanentErrorf("archived audio not found at %q", cleanRel)
		}
		return "", permanentErrorf("stat archived audio %q: %w", cleanRel, err)
	}
	if !info.Mode().IsRegular() {
		return "", permanentErrorf("archived audio %q is not a regular file", cleanRel)
	}
	if info.Size() <= 0 {
		return "", permanentErrorf("archived audio %q is empty", cleanRel)
	}

	return filepath.Join(absDataDir, filepath.FromSlash(cleanRel)), nil
}

func SplitDualTrackWAV(ctx context.Context, ffmpegBin, inputPath, outDir string) (leftPath, rightPath string, err error) {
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
	return b.buf.String()
}
