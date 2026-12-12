package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var ignoredTempSuffixes = []string{
	".tmp",
	".part",
	".crdownload",
	".partial",
	".swp",
	"~",
}

type fileSnapshot struct {
	size         int64
	modTime      time.Time
	sidecarPath  string
	sidecarSize  int64
	sidecarMtime time.Time
}

type Watcher struct {
	inboxDir     string
	processedDir string
	failedDir    string
	pollInterval time.Duration
	svc          *Service
	logger       *slog.Logger
	seen         map[string]fileSnapshot
}

func NewWatcher(inboxDir string, pollInterval time.Duration, svc *Service, logger *slog.Logger) (*Watcher, error) {
	if strings.TrimSpace(inboxDir) == "" {
		return nil, errors.New("inbox directory is required")
	}
	if pollInterval <= 0 {
		return nil, errors.New("poll interval must be positive")
	}
	if svc == nil {
		return nil, errors.New("ingest service is required")
	}
	absInbox, err := filepath.Abs(inboxDir)
	if err != nil {
		return nil, fmt.Errorf("resolve inbox dir: %w", err)
	}
	processedDir := filepath.Join(absInbox, ".processed")
	failedDir := filepath.Join(absInbox, ".failed")
	for _, dir := range []string{absInbox, processedDir, failedDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create inbox subdir %s: %w", dir, err)
		}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Watcher{
		inboxDir:     absInbox,
		processedDir: processedDir,
		failedDir:    failedDir,
		pollInterval: pollInterval,
		svc:          svc,
		logger:       logger,
		seen:         make(map[string]fileSnapshot),
	}, nil
}

// Run polls inboxDir until ctx is canceled.
func (w *Watcher) Run(ctx context.Context) {
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	w.PollOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.PollOnce(ctx)
		}
	}
}

// PollOnce scans inboxDir once, recording newly observed files and ingesting
// files whose size and mtime have stabilized across two consecutive checks.
func (w *Watcher) PollOnce(ctx context.Context) {
	entries, err := os.ReadDir(w.inboxDir)
	if err != nil {
		w.logger.Error("read inbox directory failed", "dir", w.inboxDir, "err", err)
		return
	}

	present := make(map[string]struct{}, len(entries))

	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if shouldIgnoreInboxFile(name) {
			continue
		}
		fullPath := filepath.Join(w.inboxDir, name)
		present[fullPath] = struct{}{}

		info, err := entry.Info()
		if err != nil {
			continue
		}

		snap := fileSnapshot{
			size:    info.Size(),
			modTime: info.ModTime(),
		}
		if sidecarPath := findSidecarMeta(fullPath); sidecarPath != "" {
			if scInfo, err := os.Stat(sidecarPath); err == nil {
				snap.sidecarPath = sidecarPath
				snap.sidecarSize = scInfo.Size()
				snap.sidecarMtime = scInfo.ModTime()
			}
		}

		prev, exists := w.seen[fullPath]
		if !exists || prev != snap {
			w.seen[fullPath] = snap
			continue
		}

		// File size and mtime matched across two consecutive polls; safe to ingest.
		w.processFile(ctx, fullPath, info, snap.sidecarPath)
		delete(w.seen, fullPath)
	}

	for path := range w.seen {
		if _, ok := present[path]; !ok {
			delete(w.seen, path)
		}
	}
}

func (w *Watcher) processFile(ctx context.Context, audioPath string, info os.FileInfo, sidecarPath string) {
	var (
		meta Meta
		err  error
	)

	if sidecarPath != "" {
		raw, readErr := os.ReadFile(sidecarPath)
		if readErr != nil {
			w.logger.Warn("failed reading sidecar meta", "file", audioPath, "sidecar", sidecarPath, "err", readErr)
			return
		}
		meta, err = ParseAndValidateMeta(raw)
	} else {
		meta, err = buildAutoMeta(ctx, audioPath, info)
	}

	if err != nil {
		if _, isVal := errors.AsType[*ValidationError](err); isVal {
			w.logger.Warn("inbox file failed validation; moving to .failed", "file", audioPath, "err", err)
			w.moveToDir(audioPath, sidecarPath, w.failedDir)
			return
		}
		w.logger.Error("inbox file meta preparation failed", "file", audioPath, "err", err)
		return
	}

	f, err := os.Open(audioPath)
	if err != nil {
		w.logger.Error("open inbox audio file failed", "file", audioPath, "err", err)
		return
	}
	res, ingestErr := w.svc.IngestStream(ctx, meta, filepath.Base(audioPath), f)
	_ = f.Close()

	if ingestErr != nil {
		if _, isVal := errors.AsType[*ValidationError](ingestErr); isVal {
			w.logger.Warn("inbox file rejected during ingest; moving to .failed", "file", audioPath, "err", ingestErr)
			w.moveToDir(audioPath, sidecarPath, w.failedDir)
			return
		}
		w.logger.Error("inbox file ingest failed (will retry)", "file", audioPath, "err", ingestErr)
		return
	}

	w.logger.Info("ingested inbox audio",
		"file", filepath.Base(audioPath),
		"session_id", res.SessionID,
		"asset_id", res.AssetID,
		"role", res.Role,
		"deduplicated", res.Deduplicated,
	)
	w.moveToDir(audioPath, sidecarPath, w.processedDir)
}

func (w *Watcher) moveToDir(audioPath, sidecarPath, targetDir string) {
	if err := moveUnique(audioPath, targetDir); err != nil {
		w.logger.Error("failed moving inbox audio", "src", audioPath, "dst_dir", targetDir, "err", err)
	}
	if sidecarPath != "" {
		if err := moveUnique(sidecarPath, targetDir); err != nil {
			w.logger.Error("failed moving inbox sidecar", "src", sidecarPath, "dst_dir", targetDir, "err", err)
		}
	}
}

func moveUnique(srcPath, dstDir string) error {
	base := filepath.Base(srcPath)
	dst := filepath.Join(dstDir, base)
	if _, err := os.Stat(dst); err == nil {
		ext := filepath.Ext(base)
		stem := strings.TrimSuffix(base, ext)
		dst = filepath.Join(dstDir, fmt.Sprintf("%s-%d%s", stem, time.Now().UTC().UnixNano(), ext))
	}
	return os.Rename(srcPath, dst)
}

func shouldIgnoreInboxFile(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".meta.json") {
		return true
	}
	for _, suffix := range ignoredTempSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	ext := strings.ToLower(filepath.Ext(name))
	_, supported := allowedExtensions[ext]
	return !supported
}

func findSidecarMeta(audioPath string) string {
	// Prefer <audiofile>.meta.json, then fall back to <stem>.meta.json.
	direct := audioPath + ".meta.json"
	if info, err := os.Stat(direct); err == nil && !info.IsDir() {
		return direct
	}
	ext := filepath.Ext(audioPath)
	if ext != "" {
		stemSidecar := strings.TrimSuffix(audioPath, ext) + ".meta.json"
		if info, err := os.Stat(stemSidecar); err == nil && !info.IsDir() {
			return stemSidecar
		}
	}
	return ""
}

func buildAutoMeta(ctx context.Context, audioPath string, info os.FileInfo) (Meta, error) {
	if info.Size() <= 0 {
		return Meta{}, validationErrorf("inbox audio file is empty")
	}

	hash, err := hashFileSHA256(audioPath)
	if err != nil {
		return Meta{}, err
	}

	ext := strings.ToLower(filepath.Ext(audioPath))
	codec, ok := allowedExtensions[ext]
	if !ok {
		return Meta{}, validationErrorf("unsupported audio extension %q", ext)
	}

	channelLayout := "mono_mixed"
	var sampleRatePtr *int
	var durationPtr *int64

	if probe, err := ProbeAudio(ctx, audioPath); err == nil {
		if probe.Channels >= 2 {
			channelLayout = "stereo_mixed"
		}
		if probe.SampleRateHz >= 8000 {
			sampleRatePtr = new(probe.SampleRateHz)
		}
		if probe.DurationMs > 0 {
			durationPtr = new(probe.DurationMs)
		}
	}

	return Meta{
		SchemaVersion: SchemaVersion,
		IsFinalChunk:  new(true),
		SourceType:    "manual_import",
		ChannelLayout: channelLayout,
		SampleRateHz:  sampleRatePtr,
		Codec:         codec,
		StartedAt:     info.ModTime().UTC().Format(time.RFC3339),
		DurationMs:    durationPtr,
		SHA256:        hash,
	}, nil
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
