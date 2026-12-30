package audioclip

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxFFmpegStderrBytes     = 8 << 10
	minValidOggOpusBytes     = 28
	asrOpusSampleRate        = "24000"
	asrOpusBitrate           = "40k"
	hybridAccurateSeekTailMs = int64(5_000)
)

// ResolveArchivedAudioPath safely resolves a relative "archive/..." path under
// dataDir/archive using os.OpenRoot, rejecting symlinks, traversal, and empty files.
func ResolveArchivedAudioPath(dataDir, storagePath string) (string, error) {
	if strings.TrimSpace(dataDir) == "" {
		return "", errors.New("data directory is empty")
	}
	if strings.TrimSpace(storagePath) == "" {
		return "", errors.New("audio storage_path is empty")
	}
	if strings.ContainsRune(storagePath, '\x00') || strings.Contains(storagePath, "\\") {
		return "", fmt.Errorf("invalid audio storage_path %q", storagePath)
	}
	if strings.HasPrefix(storagePath, "/") || filepath.IsAbs(storagePath) {
		return "", fmt.Errorf("audio storage_path must be relative: %q", storagePath)
	}
	if slices.Contains(strings.Split(storagePath, "/"), "..") {
		return "", fmt.Errorf("audio storage_path must not contain '..': %q", storagePath)
	}

	cleanRel := path.Clean(storagePath)
	subRel, ok := strings.CutPrefix(cleanRel, "archive/")
	if !ok || subRel == "" || subRel == "." || subRel == ".." || strings.HasPrefix(subRel, "../") {
		return "", fmt.Errorf("audio storage_path must reside under archive/: %q", storagePath)
	}

	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return "", fmt.Errorf("resolve data_dir: %w", err)
	}
	absArchiveDir := filepath.Join(absDataDir, "archive")

	root, err := os.OpenRoot(absArchiveDir)
	if err != nil {
		return "", fmt.Errorf("open archive root: %w", err)
	}
	defer root.Close()

	info, err := root.Lstat(subRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("archived audio not found at %q: %w", cleanRel, os.ErrNotExist)
		}
		return "", fmt.Errorf("stat archived audio %q: %w", cleanRel, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("archived audio %q must not be a symlink", cleanRel)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("archived audio %q is not a regular file", cleanRel)
	}
	if info.Size() <= 0 {
		return "", fmt.Errorf("archived audio %q is empty", cleanRel)
	}

	return filepath.Join(absArchiveDir, filepath.FromSlash(subRel)), nil
}

func FormatFFmpegSeconds(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	return strconv.FormatFloat(float64(ms)/1000.0, 'f', 3, 64)
}

func BuildHybridSeekInputArgs(inputPath string, sourceOffsetMs, sourceEndMs int64) []string {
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
			"-ss", FormatFFmpegSeconds(sourceOffsetMs-hybridAccurateSeekTailMs),
			"-i", inputPath,
			"-vn",
			"-ss", FormatFFmpegSeconds(hybridAccurateSeekTailMs),
		)
	} else {
		args = append(args, "-i", inputPath, "-vn")
		if sourceOffsetMs > 0 {
			args = append(args, "-ss", FormatFFmpegSeconds(sourceOffsetMs))
		}
	}
	if sourceEndMs > sourceOffsetMs {
		args = append(args, "-t", FormatFFmpegSeconds(sourceEndMs-sourceOffsetMs))
	}
	return args
}

func BuildExtractSpeechClipArgs(inputPath, outPath string, sourceOffsetMs, sourceEndMs int64) []string {
	return append(BuildHybridSeekInputArgs(inputPath, sourceOffsetMs, sourceEndMs),
		"-ac", "1",
		"-ar", asrOpusSampleRate,
		"-c:a", "libopus",
		"-b:a", asrOpusBitrate,
		"-vbr", "on",
		"-application", "audio",
		outPath,
	)
}

// SliceAudioStreamCopy extracts [sourceOffsetMs, sourceEndMs) into outPath using fast
// stream copy (-c:a copy) with timestamps reset to 00:00 so browsers see only the episode
// duration and support instant HTTP Range seeking without transcoding.
func SliceAudioStreamCopy(ctx context.Context, ffmpegBin, inputPath, outPath string, sourceOffsetMs, sourceEndMs int64, fastStart bool) error {
	if sourceEndMs <= sourceOffsetMs {
		return errors.New("slice requires sourceEndMs > sourceOffsetMs")
	}
	if sourceOffsetMs < 0 {
		sourceOffsetMs = 0
	}
	ffmpegBin = cmp.Or(strings.TrimSpace(ffmpegBin), "ffmpeg")
	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-nostdin",
		"-y",
		"-ss", FormatFFmpegSeconds(sourceOffsetMs),
		"-t", FormatFFmpegSeconds(sourceEndMs - sourceOffsetMs),
		"-i", inputPath,
		"-vn",
		"-c:a", "copy",
	}
	if fastStart {
		args = append(args, "-movflags", "+faststart")
	}
	args = append(args, outPath)
	if err := runFFmpeg(ctx, ffmpegBin, args, "ffmpeg stream-copy audio slice"); err != nil {
		return err
	}
	info, err := os.Stat(outPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= minValidOggOpusBytes {
		return fmt.Errorf("ffmpeg produced invalid sliced audio %s", filepath.Base(outPath))
	}
	if strings.EqualFold(filepath.Ext(outPath), ".ogg") || strings.EqualFold(filepath.Ext(outPath), ".opus") {
		if err := VerifyOggOpusFile(outPath); err != nil {
			return fmt.Errorf("ffmpeg produced invalid sliced ogg %s: %w", filepath.Base(outPath), err)
		}
	}
	return nil
}

// ExtractSpeechClipOpus slices a contiguous interval [sourceOffsetMs, sourceEndMs)
// using hybrid exact -ss seeking (never atrim+concat silence splicing) and encodes it
// as 24kHz mono Ogg Opus (BSD-3-Clause libopus) with OggS header verification.
func ExtractSpeechClipOpus(ctx context.Context, ffmpegBin, inputPath, outPath string, sourceOffsetMs, sourceEndMs int64) error {
	ffmpegBin = cmp.Or(strings.TrimSpace(ffmpegBin), "ffmpeg")
	args := BuildExtractSpeechClipArgs(inputPath, outPath, sourceOffsetMs, sourceEndMs)
	if err := runFFmpeg(ctx, ffmpegBin, args, "ffmpeg extract speech clip"); err != nil {
		return err
	}
	if err := VerifyOggOpusFile(outPath); err != nil {
		return fmt.Errorf("ffmpeg produced invalid speech clip %s: %w", filepath.Base(outPath), err)
	}
	return nil
}

// ConcatOggOpusClips concatenates multiple extracted clips into a single
// 24kHz mono Ogg Opus file (BSD-3-Clause libopus) with OggS header verification.
func ConcatOggOpusClips(ctx context.Context, ffmpegBin string, partPaths []string, outPath string) error {
	if len(partPaths) == 0 {
		return errors.New("no audio parts to concatenate")
	}
	ffmpegBin = cmp.Or(strings.TrimSpace(ffmpegBin), "ffmpeg")
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	var filterInputs strings.Builder
	for i, part := range partPaths {
		args = append(args, "-i", part)
		fmt.Fprintf(&filterInputs, "[%d:a]", i)
	}
	fmt.Fprintf(&filterInputs, "concat=n=%d:v=0:a=1[aout]", len(partPaths))
	args = append(args,
		"-filter_complex", filterInputs.String(),
		"-map", "[aout]",
		"-ac", "1",
		"-ar", asrOpusSampleRate,
		"-c:a", "libopus",
		"-b:a", asrOpusBitrate,
		"-vbr", "on",
		"-application", "audio",
		outPath,
	)
	if err := runFFmpeg(ctx, ffmpegBin, args, "ffmpeg concat speech clips"); err != nil {
		return err
	}
	if err := VerifyOggOpusFile(outPath); err != nil {
		return fmt.Errorf("ffmpeg produced invalid merged clip %s: %w", filepath.Base(outPath), err)
	}
	return nil
}

func VerifyOggOpusFile(p string) error {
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
