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
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"
)

const (
	// maxInboxFilenameBytes leaves headroom below POSIX NAME_MAX (255) for paired sidecars.
	maxInboxFilenameBytes = 240
	sidecarExtSuffix      = ".meta.json"
	maxSidecarReadBytes   = 1 << 20 // 1 MiB
)

var ignoredTempSuffixes = []string{
	".tmp",
	".part",
	".crdownload",
	".partial",
	".swp",
	"~",
}

type sidecarStyle uint8

const (
	sidecarNone sidecarStyle = iota
	sidecarDirect
	sidecarStem
)

type fileSnapshot struct {
	size         int64
	modTime      time.Time
	sidecarName  string
	sidecarSize  int64
	sidecarMtime time.Time
}

type Watcher struct {
	inboxDir      string
	processedDir  string
	failedDir     string
	processingDir string
	pollInterval  time.Duration
	svc           *Service
	logger        *slog.Logger
	seen          map[string]fileSnapshot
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
	processingDir := filepath.Join(absInbox, ".processing")
	for _, dir := range []string{absInbox, processedDir, failedDir, processingDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create inbox subdir %s: %w", dir, err)
		}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Watcher{
		inboxDir:      absInbox,
		processedDir:  processedDir,
		failedDir:     failedDir,
		processingDir: processingDir,
		pollInterval:  pollInterval,
		svc:           svc,
		logger:        logger,
		seen:          make(map[string]fileSnapshot),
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

// PollOnce scans inboxDir once, recording newly observed regular files and ingesting
// files whose size and mtime have stabilized across two consecutive checks.
func (w *Watcher) PollOnce(ctx context.Context) {
	root, err := os.OpenRoot(w.inboxDir)
	if err != nil {
		w.logger.Error("open inbox root failed", "dir", w.inboxDir, "err", err)
		return
	}
	defer root.Close()

	entries, err := os.ReadDir(w.inboxDir)
	if err != nil {
		w.logger.Error("read inbox directory failed", "dir", w.inboxDir, "err", err)
		return
	}

	type candidate struct {
		name string
		info os.FileInfo
	}

	candidates := make([]candidate, 0, len(entries))
	stemCounts := make(map[string]int, len(entries))

	for _, entry := range entries {
		name := entry.Name()
		if shouldIgnoreInboxFile(name) {
			continue
		}
		info, err := root.Lstat(name)
		if err != nil {
			continue
		}
		// Reject symlinks, FIFOs, devices, sockets, and directories.
		if !info.Mode().IsRegular() {
			w.logger.Warn("ignoring non-regular inbox entry", "file", name, "mode", info.Mode().String())
			continue
		}
		candidates = append(candidates, candidate{name: name, info: info})
		stem := strings.TrimSuffix(name, filepath.Ext(name))
		stemCounts[stem]++
	}

	present := make(map[string]struct{}, len(candidates))

	for _, cand := range candidates {
		if ctx.Err() != nil {
			return
		}
		name := cand.name
		info := cand.info
		present[name] = struct{}{}

		sidecarName, scStyle, scInfo, skipAudio := w.resolveSidecar(root, name, stemCounts)
		if skipAudio {
			continue
		}

		snap := fileSnapshot{
			size:    info.Size(),
			modTime: info.ModTime(),
		}
		if sidecarName != "" && scInfo != nil {
			snap.sidecarName = sidecarName
			snap.sidecarSize = scInfo.Size()
			snap.sidecarMtime = scInfo.ModTime()
		}

		prev, exists := w.seen[name]
		if !exists || prev != snap {
			w.seen[name] = snap
			continue
		}

		// Wait if a non-streaming WAV declares a finite data length larger than the file on disk.
		if isIncompleteRootWAV(root, name) {
			continue
		}

		w.processFile(ctx, root, name, sidecarName, scStyle)
		delete(w.seen, name)
	}

	for name := range w.seen {
		if _, ok := present[name]; !ok {
			delete(w.seen, name)
		}
	}
}

func (w *Watcher) resolveSidecar(root *os.Root, audioName string, stemCounts map[string]int) (name string, style sidecarStyle, info os.FileInfo, skipAudio bool) {
	direct := audioName + sidecarExtSuffix
	if scInfo, err := root.Lstat(direct); err == nil {
		if !scInfo.Mode().IsRegular() {
			w.logger.Warn("skipping audio with non-regular sidecar", "file", audioName, "sidecar", direct, "mode", scInfo.Mode().String())
			return "", sidecarNone, nil, true
		}
		return direct, sidecarDirect, scInfo, false
	}

	ext := filepath.Ext(audioName)
	if ext == "" {
		return "", sidecarNone, nil, false
	}
	stem := strings.TrimSuffix(audioName, ext)
	stemSidecar := stem + sidecarExtSuffix
	scInfo, err := root.Lstat(stemSidecar)
	if err != nil {
		return "", sidecarNone, nil, false
	}
	if !scInfo.Mode().IsRegular() {
		w.logger.Warn("skipping audio with non-regular sidecar", "file", audioName, "sidecar", stemSidecar, "mode", scInfo.Mode().String())
		return "", sidecarNone, nil, true
	}

	// If multiple audio files share this stem, only bind <stem>.meta.json to the matching sibling.
	if stemCounts[stem] > 1 {
		if !sidecarMatchesAudio(root, audioName, stemSidecar) {
			return "", sidecarNone, nil, false
		}
	}
	return stemSidecar, sidecarStem, scInfo, false
}

func sidecarMatchesAudio(root *os.Root, audioName, sidecarName string) bool {
	raw, err := readRegularRootFile(root, sidecarName, maxSidecarReadBytes)
	if err != nil {
		return false
	}
	meta, err := ParseAndValidateMeta(raw)
	if err != nil {
		return false
	}
	hash, err := hashRootFileSHA256(root, audioName)
	if err == nil && meta.SHA256 == hash {
		return true
	}
	extCodec := allowedExtensions[strings.ToLower(filepath.Ext(audioName))]
	return meta.Codec != "" && extCodec != "" && meta.Codec == extCodec
}

func (w *Watcher) processFile(ctx context.Context, root *os.Root, audioName, sidecarName string, scStyle sidecarStyle) {
	// Claim the file into .processing/ before reading so a concurrent same-path
	// replacement in inboxDir cannot be confused with or moved instead of this file.
	claimID := uuid.NewV7().String()
	ext := filepath.Ext(audioName)
	claimedAudio := path.Join(".processing", claimID+ext)
	if err := root.Rename(audioName, claimedAudio); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			w.logger.Error("claim inbox audio failed", "file", audioName, "err", err)
		}
		return
	}

	claimedInfo, err := root.Lstat(claimedAudio)
	if err != nil || !claimedInfo.Mode().IsRegular() {
		w.logger.Warn("claimed inbox audio is not a regular file; restoring", "file", audioName)
		restoreIfAbsent(root, claimedAudio, audioName)
		return
	}

	var claimedSidecar string
	if sidecarName != "" {
		claimedSidecar = path.Join(".processing", claimID+sidecarExtSuffix)
		if err := root.Rename(sidecarName, claimedSidecar); err != nil {
			restoreIfAbsent(root, claimedAudio, audioName)
			return
		}
		scInfo, err := root.Lstat(claimedSidecar)
		if err != nil || !scInfo.Mode().IsRegular() {
			w.logger.Warn("claimed inbox sidecar is not a regular file; restoring", "sidecar", sidecarName)
			restoreIfAbsent(root, claimedAudio, audioName)
			restoreIfAbsent(root, claimedSidecar, sidecarName)
			return
		}
	}

	var meta Meta
	if claimedSidecar != "" {
		raw, readErr := readRegularRootFile(root, claimedSidecar, maxSidecarReadBytes+1)
		if readErr != nil {
			w.logger.Warn("failed reading claimed sidecar meta", "file", audioName, "sidecar", sidecarName, "err", readErr)
			restorePair(root, claimedAudio, claimedSidecar, audioName, sidecarName)
			return
		}
		if int64(len(raw)) > maxSidecarReadBytes {
			err = validationErrorf("sidecar meta exceeds 1 MiB limit")
		} else {
			meta, err = ParseAndValidateMeta(raw)
		}
	} else {
		claimedDiskPath := filepath.Join(w.inboxDir, filepath.FromSlash(claimedAudio))
		meta, err = buildAutoMeta(ctx, claimedDiskPath, audioName, claimedInfo)
	}

	if err != nil {
		if _, isVal := errors.AsType[*ValidationError](err); isVal {
			w.logger.Warn("inbox file failed validation; moving to .failed", "file", audioName, "err", err)
			w.movePairToDir(root, claimedAudio, claimedSidecar, audioName, sidecarName, scStyle, ".failed")
			return
		}
		w.logger.Error("inbox file meta preparation failed", "file", audioName, "err", err)
		restorePair(root, claimedAudio, claimedSidecar, audioName, sidecarName)
		return
	}

	f, err := root.Open(claimedAudio)
	if err != nil {
		w.logger.Error("open claimed inbox audio failed", "file", audioName, "err", err)
		restorePair(root, claimedAudio, claimedSidecar, audioName, sidecarName)
		return
	}
	res, ingestErr := w.svc.IngestStream(ctx, meta, audioName, f)
	_ = f.Close()

	if ingestErr != nil {
		if _, isVal := errors.AsType[*ValidationError](ingestErr); isVal {
			w.logger.Warn("inbox file rejected during ingest; moving to .failed", "file", audioName, "err", ingestErr)
			w.movePairToDir(root, claimedAudio, claimedSidecar, audioName, sidecarName, scStyle, ".failed")
			return
		}
		w.logger.Error("inbox file ingest failed (will retry)", "file", audioName, "err", ingestErr)
		restorePair(root, claimedAudio, claimedSidecar, audioName, sidecarName)
		return
	}

	w.logger.Info("ingested inbox audio",
		"file", audioName,
		"session_id", res.SessionID,
		"asset_id", res.AssetID,
		"role", res.Role,
		"deduplicated", res.Deduplicated,
	)
	w.movePairToDir(root, claimedAudio, claimedSidecar, audioName, sidecarName, scStyle, ".processed")
}

// movePairToDir moves claimed audio and its optional sidecar into targetSubdir under a single
// collision-safe, length-bounded base stem so findSidecarMeta can always pair them.
// The audio file is moved first; if that fails, the sidecar is never separated from it.
func (w *Watcher) movePairToDir(root *os.Root, claimedAudio, claimedSidecar, origAudioName, origSidecarName string, scStyle sidecarStyle, targetSubdir string) {
	dstAudio, dstSidecar := planPairDestinations(root, targetSubdir, origAudioName, scStyle)
	if err := root.Rename(claimedAudio, dstAudio); err != nil {
		w.logger.Error("failed moving inbox audio", "src", claimedAudio, "dst", dstAudio, "err", err)
		restorePair(root, claimedAudio, claimedSidecar, origAudioName, origSidecarName)
		return
	}
	if claimedSidecar != "" && dstSidecar != "" {
		if err := root.Rename(claimedSidecar, dstSidecar); err != nil {
			w.logger.Error("failed moving inbox sidecar", "src", claimedSidecar, "dst", dstSidecar, "err", err)
		}
	}
}

func planPairDestinations(root *os.Root, targetSubdir, origAudioName string, scStyle sidecarStyle) (dstAudio, dstSidecar string) {
	ext := filepath.Ext(origAudioName)
	stem := strings.TrimSuffix(origAudioName, ext)

	// Try the exact original name first if it fits length limits and neither target exists.
	maxStemPlain := maxInboxFilenameBytes - len(ext) - len(sidecarExtSuffix)
	if len(stem) <= maxStemPlain {
		candAudio := path.Join(targetSubdir, origAudioName)
		candSidecar := buildSidecarTarget(targetSubdir, stem, ext, scStyle)
		if !rootExists(root, candAudio) && (candSidecar == "" || !rootExists(root, candSidecar)) {
			return candAudio, candSidecar
		}
	}

	// Collision or overly long stem: allocate a shared short unique suffix so both files
	// stay within OS filename length limits and remain discoverable by findSidecarMeta.
	for range 8 {
		id := uuid.NewV7().String()
		suffix := "-" + id[len(id)-8:]
		maxStem := max(1, maxInboxFilenameBytes-len(suffix)-len(ext)-len(sidecarExtSuffix))
		baseStem := truncateUTF8(stem, maxStem) + suffix
		candAudio := path.Join(targetSubdir, baseStem+ext)
		candSidecar := buildSidecarTarget(targetSubdir, baseStem, ext, scStyle)
		if !rootExists(root, candAudio) && (candSidecar == "" || !rootExists(root, candSidecar)) {
			return candAudio, candSidecar
		}
	}

	id := uuid.NewV7().String()
	baseStem := id
	return path.Join(targetSubdir, baseStem+ext), buildSidecarTarget(targetSubdir, baseStem, ext, scStyle)
}

func buildSidecarTarget(targetSubdir, stem, ext string, scStyle sidecarStyle) string {
	switch scStyle {
	case sidecarDirect:
		return path.Join(targetSubdir, stem+ext+sidecarExtSuffix)
	case sidecarStem:
		return path.Join(targetSubdir, stem+sidecarExtSuffix)
	default:
		return ""
	}
}

func rootExists(root *os.Root, name string) bool {
	_, err := root.Lstat(name)
	return err == nil
}

func restorePair(root *os.Root, claimedAudio, claimedSidecar, origAudioName, origSidecarName string) {
	restoreIfAbsent(root, claimedAudio, origAudioName)
	if claimedSidecar != "" && origSidecarName != "" {
		restoreIfAbsent(root, claimedSidecar, origSidecarName)
	}
}

// restoreIfAbsent returns a claimed file to its original inbox path without overwriting
// any newer file that may have arrived at that path in the meantime.
func restoreIfAbsent(root *os.Root, claimedRel, origName string) {
	if err := root.Link(claimedRel, origName); err == nil {
		_ = root.Remove(claimedRel)
		return
	}
	// If origName now exists (replacement file arrived), keep claimed file out of its way
	// under a unique name in inbox so it will still be retried.
	ext := filepath.Ext(origName)
	stem := strings.TrimSuffix(origName, ext)
	id := uuid.NewV7().String()
	suffix := "-" + id[len(id)-8:]
	maxStem := max(1, maxInboxFilenameBytes-len(suffix)-len(ext)-len(sidecarExtSuffix))
	fallback := truncateUTF8(stem, maxStem) + suffix + ext
	if err := root.Link(claimedRel, fallback); err == nil {
		_ = root.Remove(claimedRel)
	}
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func isIncompleteRootWAV(root *os.Root, name string) bool {
	f, err := root.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	return isIncompleteWAVFile(f)
}

func readRegularRootFile(root *os.Root, name string, maxBytes int64) ([]byte, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

func hashRootFileSHA256(root *os.Root, name string) (string, error) {
	f, err := root.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", name)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func shouldIgnoreInboxFile(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, sidecarExtSuffix) {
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
	// Prefer <audiofile>.meta.json, then fall back to <stem>.meta.json; regular files only.
	direct := audioPath + sidecarExtSuffix
	if info, err := os.Lstat(direct); err == nil && info.Mode().IsRegular() {
		return direct
	}
	ext := filepath.Ext(audioPath)
	if ext != "" {
		stemSidecar := strings.TrimSuffix(audioPath, ext) + sidecarExtSuffix
		if info, err := os.Lstat(stemSidecar); err == nil && info.Mode().IsRegular() {
			return stemSidecar
		}
	}
	return ""
}

func buildAutoMeta(ctx context.Context, audioPath, originalName string, info os.FileInfo) (Meta, error) {
	if info.Size() <= 0 {
		return Meta{}, validationErrorf("inbox audio file is empty")
	}

	hash, err := hashFileSHA256(audioPath)
	if err != nil {
		return Meta{}, err
	}

	ext := strings.ToLower(filepath.Ext(originalName))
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

	// Preserve sub-second precision; when duration is known, file ModTime marks recording end.
	endTime := info.ModTime().UTC()
	startTime := endTime
	var endedAt string
	if durationPtr != nil && *durationPtr > 0 && *durationPtr <= maxDurationMs {
		startTime = endTime.Add(-time.Duration(*durationPtr) * time.Millisecond)
		endedAt = endTime.Format(time.RFC3339Nano)
	}

	return Meta{
		SchemaVersion: SchemaVersion,
		IsFinalChunk:  new(true),
		SourceType:    "manual_import",
		ChannelLayout: channelLayout,
		SampleRateHz:  sampleRatePtr,
		Codec:         codec,
		StartedAt:     startTime.Format(time.RFC3339Nano),
		EndedAt:       endedAt,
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
