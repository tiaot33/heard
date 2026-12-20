package ingest

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"uuid"
)

const (
	posixNameMax        = 255
	sidecarExtSuffix    = ".meta.json"
	claimManifestSuffix = ".claim.json"
	maxSidecarReadBytes = 1 << 20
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

type inboxSourceProfile struct {
	subdir     string
	sourceType string
	deviceName string
	sourceApp  string
}

var inboxScanProfiles = []inboxSourceProfile{
	{subdir: "", sourceType: "manual_import", deviceName: "", sourceApp: ""},
	{subdir: "plaud", sourceType: "offline_bean", deviceName: "plaud", sourceApp: "plaud"},
	{subdir: "anker", sourceType: "offline_bean", deviceName: "anker_work", sourceApp: "anker_work"},
}

type processingClaimManifest struct {
	Subdir            string       `json:"subdir,omitempty"`
	OriginalAudioName string       `json:"original_audio_name"`
	SidecarStyle      sidecarStyle `json:"sidecar_style,omitzero"`
}

type Watcher struct {
	inboxDir      string
	processedDir  string
	failedDir     string
	processingDir string
	pollInterval  time.Duration
	svc           *Service
	logger        *slog.Logger
	location      *time.Location
	pollMu        sync.Mutex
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
		location:      time.Local,
		seen:          make(map[string]fileSnapshot),
	}, nil
}

func (w *Watcher) SetLocation(loc *time.Location) {
	w.pollMu.Lock()
	defer w.pollMu.Unlock()
	if loc == nil {
		loc = time.Local
	}
	w.location = loc
}

func (w *Watcher) Run(ctx context.Context) {
	w.RecoverProcessing(ctx)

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

// RecoverProcessing sweeps files left stranded in inbox/.processing/ after an abrupt
// crash (e.g. SIGKILL) and restores them to their original inbox directory for clean re-ingest.
func (w *Watcher) RecoverProcessing(ctx context.Context) int {
	w.pollMu.Lock()
	defer w.pollMu.Unlock()

	if ctx.Err() != nil {
		return 0
	}
	root, err := os.OpenRoot(w.inboxDir)
	if err != nil {
		w.logger.Error("open inbox root for .processing recovery failed", "dir", w.inboxDir, "err", err)
		return 0
	}
	defer root.Close()

	if _, err := validateRealDirPath(root, ".processing"); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			w.logger.Error("inbox .processing directory invalid during recovery", "err", err)
		}
		return 0
	}

	procRoot, err := root.OpenRoot(".processing")
	if err != nil {
		w.logger.Error("open inbox .processing subdir failed", "err", err)
		return 0
	}
	defer procRoot.Close()

	entries, err := readRootDirEntries(procRoot)
	if err != nil {
		w.logger.Error("read inbox .processing directory failed", "err", err)
		return 0
	}

	manifests := make(map[string]processingClaimManifest)
	manifestFiles := make([]string, 0)
	regularFiles := make(map[string]os.FileInfo)
	for _, entry := range entries {
		name := entry.Name()
		info, lstatErr := procRoot.Lstat(name)
		if lstatErr != nil || !info.Mode().IsRegular() {
			continue
		}
		if stem, ok := strings.CutSuffix(name, claimManifestSuffix); ok {
			manifestFiles = append(manifestFiles, name)
			raw, readErr := readRegularRootFile(procRoot, name, 64<<10)
			if readErr == nil {
				var m processingClaimManifest
				if json.Unmarshal(raw, &m) == nil && m.OriginalAudioName != "" {
					manifests[stem] = m
				}
			}
			continue
		}
		regularFiles[name] = info
	}

	recovered := 0
	handled := make(map[string]bool)

	// 1. Recover claimed files with known manifests first (preserving subdir & original filename).
	for _, mFile := range manifestFiles {
		claimID := strings.TrimSuffix(mFile, claimManifestSuffix)
		manifest, hasManifest := manifests[claimID]
		if !hasManifest {
			_ = procRoot.Remove(mFile)
			continue
		}
		origName := filepath.Base(strings.TrimSpace(manifest.OriginalAudioName))
		if origName == "" || origName == "." || origName == "/" {
			_ = procRoot.Remove(mFile)
			continue
		}
		subdir := sanitizeRecoverySubdir(manifest.Subdir)
		ext := filepath.Ext(origName)
		audioName := claimID + ext
		sidecarName := claimID + sidecarExtSuffix

		_, hasAudio := regularFiles[audioName]
		_, hasSidecar := regularFiles[sidecarName]
		if hasAudio {
			claimedAudio := path.Join(".processing", audioName)
			claimedSidecar := ""
			scStyle := sidecarNone
			if hasSidecar {
				claimedSidecar = path.Join(".processing", sidecarName)
				scStyle = manifest.SidecarStyle
				if scStyle == sidecarNone {
					scStyle = sidecarDirect
				}
			}
			w.restorePair(root, subdir, claimedAudio, claimedSidecar, origName, scStyle)
			handled[audioName] = true
			if hasSidecar {
				handled[sidecarName] = true
			}
			recovered++
		} else if hasSidecar {
			_ = procRoot.Remove(sidecarName)
			handled[sidecarName] = true
		}
		_ = procRoot.Remove(mFile)
	}

	// 2. Recover any remaining stranded audio files in .processing/ without a manifest.
	names := make([]string, 0, len(regularFiles))
	for name := range regularFiles {
		names = append(names, name)
	}
	slices.Sort(names)

	for _, name := range names {
		if handled[name] || strings.HasSuffix(strings.ToLower(name), sidecarExtSuffix) {
			continue
		}
		ext := strings.ToLower(filepath.Ext(name))
		if _, ok := allowedExtensions[ext]; !ok {
			continue
		}
		claimedAudio := path.Join(".processing", name)
		claimedSidecar := ""
		scStyle := sidecarNone
		directSC := name + sidecarExtSuffix
		stemSC := strings.TrimSuffix(name, filepath.Ext(name)) + sidecarExtSuffix
		if _, ok := regularFiles[directSC]; ok && !handled[directSC] {
			claimedSidecar = path.Join(".processing", directSC)
			scStyle = sidecarDirect
			handled[directSC] = true
		} else if _, ok := regularFiles[stemSC]; ok && !handled[stemSC] {
			claimedSidecar = path.Join(".processing", stemSC)
			scStyle = sidecarStem
			handled[stemSC] = true
		}
		w.restorePair(root, "", claimedAudio, claimedSidecar, name, scStyle)
		handled[name] = true
		recovered++
	}

	if recovered > 0 {
		w.logger.Info("recovered stranded files from inbox/.processing", "count", recovered)
	}
	return recovered
}

func sanitizeRecoverySubdir(subdir string) string {
	cleaned := strings.TrimSpace(subdir)
	for _, p := range inboxScanProfiles {
		if p.subdir == cleaned {
			return cleaned
		}
	}
	return ""
}

func (w *Watcher) PollOnce(ctx context.Context) {
	w.pollMu.Lock()
	defer w.pollMu.Unlock()

	root, err := os.OpenRoot(w.inboxDir)
	if err != nil {
		w.logger.Error("open inbox root failed", "dir", w.inboxDir, "err", err)
		return
	}
	defer root.Close()

	present := make(map[string]struct{})
	for _, profile := range inboxScanProfiles {
		if ctx.Err() != nil {
			return
		}
		w.scanProfile(ctx, root, profile, present)
	}

	for key := range w.seen {
		if _, ok := present[key]; !ok {
			delete(w.seen, key)
		}
	}
}

func (w *Watcher) scanProfile(ctx context.Context, root *os.Root, profile inboxSourceProfile, present map[string]struct{}) {
	scanRoot := root
	var srcDirInfo os.FileInfo
	if profile.subdir != "" {
		subInfo, err := root.Lstat(profile.subdir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				w.logger.Error("stat inbox source subdir failed", "subdir", profile.subdir, "err", err)
			}
			return
		}
		if !isRealDirectory(subInfo) {
			w.logger.Warn("ignoring non-directory inbox source subdir", "subdir", profile.subdir, "mode", subInfo.Mode().String())
			return
		}
		subRoot, err := root.OpenRoot(profile.subdir)
		if err != nil {
			w.logger.Error("open inbox source subdir failed", "subdir", profile.subdir, "err", err)
			return
		}
		defer subRoot.Close()
		scanRoot = subRoot
		srcDirInfo = subInfo
	} else {
		if rootInfo, err := root.Lstat("."); err == nil {
			srcDirInfo = rootInfo
		}
	}

	entries, err := readRootDirEntries(scanRoot)
	if err != nil {
		w.logger.Error("read inbox directory failed", "dir", w.inboxDir, "subdir", profile.subdir, "err", err)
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
		info, err := scanRoot.Lstat(name)
		if err != nil {
			continue
		}
		if !info.Mode().IsRegular() {
			w.logger.Warn("ignoring non-regular inbox entry", "file", joinSubdir(profile.subdir, name), "mode", info.Mode().String())
			continue
		}
		candidates = append(candidates, candidate{name: name, info: info})
		stem := strings.TrimSuffix(name, filepath.Ext(name))
		stemCounts[stem]++
	}

	for _, cand := range candidates {
		if ctx.Err() != nil {
			return
		}
		name := cand.name
		info := cand.info
		relKey := joinSubdir(profile.subdir, name)
		present[relKey] = struct{}{}

		sidecarName, scStyle, scInfo, skipAudio := w.resolveSidecar(scanRoot, name, stemCounts)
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

		prev, exists := w.seen[relKey]
		if !exists || prev != snap {
			w.seen[relKey] = snap
			continue
		}

		if isIncompleteRootWAV(scanRoot, name) {
			continue
		}

		w.processFile(ctx, root, profile, srcDirInfo, name, info, sidecarName, scInfo, scStyle)
		delete(w.seen, relKey)
	}
}

func isRealDirectory(info os.FileInfo) bool {
	return info != nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

func joinSubdir(subdir, name string) string {
	if subdir == "" {
		return name
	}
	return path.Join(subdir, name)
}

func readRootDirEntries(r *os.Root) ([]os.DirEntry, error) {
	f, err := r.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int {
		return cmp.Compare(a.Name(), b.Name())
	})
	return entries, nil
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

func (w *Watcher) processFile(
	ctx context.Context,
	root *os.Root,
	profile inboxSourceProfile,
	srcDirInfo os.FileInfo,
	audioBaseName string,
	expectedAudioInfo os.FileInfo,
	sidecarBaseName string,
	expectedSidecarInfo os.FileInfo,
	scStyle sidecarStyle,
) {
	if _, err := validateRealDirPath(root, ".processing"); err != nil {
		w.logger.Error("inbox .processing directory invalid", "err", err)
		return
	}
	if profile.subdir != "" {
		subInfo, err := root.Lstat(profile.subdir)
		if err != nil || !isRealDirectory(subInfo) {
			w.logger.Warn("inbox source subdir changed or became non-directory; skipping", "subdir", profile.subdir)
			return
		}
		if srcDirInfo != nil && !os.SameFile(srcDirInfo, subInfo) {
			w.logger.Warn("inbox source subdir was rotated since scan; deferring to next poll", "subdir", profile.subdir)
			return
		}
	}

	relAudio := joinSubdir(profile.subdir, audioBaseName)
	var relSidecar string
	if sidecarBaseName != "" {
		relSidecar = joinSubdir(profile.subdir, sidecarBaseName)
	}

	claimID := uuid.NewV7().String()
	ext := filepath.Ext(audioBaseName)
	claimedAudio := path.Join(".processing", claimID+ext)
	claimedManifest := path.Join(".processing", claimID+claimManifestSuffix)
	if err := root.Rename(relAudio, claimedAudio); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			w.logger.Error("claim inbox audio failed", "file", relAudio, "err", err)
		}
		return
	}
	w.writeClaimManifest(root, claimedManifest, processingClaimManifest{
		Subdir:            profile.subdir,
		OriginalAudioName: audioBaseName,
		SidecarStyle:      scStyle,
	})
	defer func() {
		_ = root.Remove(claimedManifest)
	}()

	claimedInfo, err := root.Lstat(claimedAudio)
	if err != nil || !claimedInfo.Mode().IsRegular() {
		w.logger.Warn("claimed inbox audio is not a regular file; restoring", "file", relAudio)
		w.restorePair(root, profile.subdir, claimedAudio, "", audioBaseName, sidecarNone)
		return
	}
	if !matchesExpectedFile(expectedAudioInfo, claimedInfo) || isIncompleteRootWAV(root, claimedAudio) {
		w.logger.Warn("claimed inbox audio changed or incomplete; restoring", "file", relAudio)
		w.restorePair(root, profile.subdir, claimedAudio, "", audioBaseName, sidecarNone)
		return
	}

	var claimedSidecar string
	if relSidecar != "" {
		claimedSidecar = path.Join(".processing", claimID+sidecarExtSuffix)
		if err := root.Rename(relSidecar, claimedSidecar); err != nil {
			w.restorePair(root, profile.subdir, claimedAudio, "", audioBaseName, sidecarNone)
			return
		}
		scInfo, err := root.Lstat(claimedSidecar)
		if err != nil || !scInfo.Mode().IsRegular() || !matchesExpectedFile(expectedSidecarInfo, scInfo) {
			w.logger.Warn("claimed inbox sidecar changed or is not a regular file; restoring", "sidecar", relSidecar)
			w.restorePair(root, profile.subdir, claimedAudio, claimedSidecar, audioBaseName, scStyle)
			return
		}
	}

	f, err := root.Open(claimedAudio)
	if err != nil {
		w.logger.Error("open claimed inbox audio failed", "file", relAudio, "err", err)
		w.restorePair(root, profile.subdir, claimedAudio, claimedSidecar, audioBaseName, scStyle)
		return
	}
	fi, statErr := f.Stat()
	if statErr != nil || !fi.Mode().IsRegular() || !os.SameFile(claimedInfo, fi) {
		_ = f.Close()
		w.logger.Warn("opened claimed inbox audio identity mismatch; restoring", "file", relAudio)
		w.restorePair(root, profile.subdir, claimedAudio, claimedSidecar, audioBaseName, scStyle)
		return
	}
	staged, stageErr := w.svc.StageStream(f, audioBaseName)
	_ = f.Close()
	if stageErr != nil {
		w.logger.Error("stage claimed inbox audio failed", "file", relAudio, "err", stageErr)
		w.restorePair(root, profile.subdir, claimedAudio, claimedSidecar, audioBaseName, scStyle)
		return
	}
	defer staged.Cleanup()

	var (
		meta             Meta
		metaErr          error
		timestampTrusted = true
	)
	if claimedSidecar != "" {
		raw, readErr := readRegularRootFile(root, claimedSidecar, maxSidecarReadBytes+1)
		if readErr != nil {
			w.logger.Warn("failed reading claimed sidecar meta", "file", relAudio, "sidecar", relSidecar, "err", readErr)
			w.restorePair(root, profile.subdir, claimedAudio, claimedSidecar, audioBaseName, scStyle)
			return
		}
		if int64(len(raw)) > maxSidecarReadBytes {
			metaErr = validationErrorf("sidecar meta exceeds 1 MiB limit")
		} else {
			meta, metaErr = ParseAndValidateMeta(raw)
		}
	} else {
		var incompleteWAV bool
		meta, incompleteWAV, timestampTrusted, metaErr = buildAutoMetaFromStaged(ctx, staged, audioBaseName, claimedInfo, profile, w.location)
		if incompleteWAV {
			w.logger.Warn("staged inbox WAV is incomplete; restoring for retry", "file", relAudio)
			w.restorePair(root, profile.subdir, claimedAudio, claimedSidecar, audioBaseName, scStyle)
			return
		}
	}

	if metaErr != nil {
		if _, isVal := errors.AsType[*ValidationError](metaErr); isVal {
			w.logger.Warn("inbox file failed validation; moving to .failed", "file", relAudio, "err", metaErr)
			w.movePairToDir(root, profile.subdir, srcDirInfo, claimedAudio, claimedSidecar, audioBaseName, scStyle, ".failed")
			return
		}
		if audioVal, isAudioVal := errors.AsType[*AudioValidationError](metaErr); isAudioVal && !audioVal.Incomplete {
			w.logger.Warn("inbox file failed audio validation; moving to .failed", "file", relAudio, "err", metaErr)
			w.movePairToDir(root, profile.subdir, srcDirInfo, claimedAudio, claimedSidecar, audioBaseName, scStyle, ".failed")
			return
		}
		w.logger.Error("inbox file meta preparation failed", "file", relAudio, "err", metaErr)
		w.restorePair(root, profile.subdir, claimedAudio, claimedSidecar, audioBaseName, scStyle)
		return
	}

	res, ingestErr := w.svc.IngestStagedWithOptions(ctx, meta, staged, IngestOptions{
		TimestampUntrusted: !timestampTrusted,
	})
	if ingestErr != nil {
		if _, isVal := errors.AsType[*ValidationError](ingestErr); isVal {
			w.logger.Warn("inbox file rejected during ingest; moving to .failed", "file", relAudio, "err", ingestErr)
			w.movePairToDir(root, profile.subdir, srcDirInfo, claimedAudio, claimedSidecar, audioBaseName, scStyle, ".failed")
			return
		}
		if audioVal, isAudioVal := errors.AsType[*AudioValidationError](ingestErr); isAudioVal {
			if audioVal.Incomplete {
				w.logger.Warn("inbox audio appears incomplete; restoring for retry", "file", relAudio, "err", ingestErr)
				w.restorePair(root, profile.subdir, claimedAudio, claimedSidecar, audioBaseName, scStyle)
				return
			}
			w.logger.Warn("inbox audio rejected as corrupt/invalid; moving to .failed", "file", relAudio, "err", ingestErr)
			w.movePairToDir(root, profile.subdir, srcDirInfo, claimedAudio, claimedSidecar, audioBaseName, scStyle, ".failed")
			return
		}
		w.logger.Error("inbox file ingest failed (will retry)", "file", relAudio, "err", ingestErr)
		w.restorePair(root, profile.subdir, claimedAudio, claimedSidecar, audioBaseName, scStyle)
		return
	}

	w.logger.Info("ingested inbox audio",
		"file", relAudio,
		"source_type", meta.SourceType,
		"device_name", meta.DeviceName,
		"session_id", res.SessionID,
		"asset_id", res.AssetID,
		"role", res.Role,
		"deduplicated", res.Deduplicated,
	)
	w.movePairToDir(root, profile.subdir, srcDirInfo, claimedAudio, claimedSidecar, audioBaseName, scStyle, ".processed")
}

func (w *Watcher) writeClaimManifest(root *os.Root, relPath string, manifest processingClaimManifest) {
	raw, err := json.Marshal(manifest)
	if err != nil {
		return
	}
	f, err := root.OpenFile(relPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(raw)
	_ = f.Close()
}

func matchesExpectedFile(expected, actual os.FileInfo) bool {
	if expected == nil || actual == nil {
		return true
	}
	return os.SameFile(expected, actual) &&
		actual.Size() == expected.Size() &&
		actual.ModTime().Equal(expected.ModTime())
}

func validateRealDirPath(root *os.Root, relDir string) (os.FileInfo, error) {
	parts := strings.Split(path.Clean(relDir), "/")
	var (
		cur  string
		info os.FileInfo
	)
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		cur = joinSubdir(cur, part)
		fi, err := root.Lstat(cur)
		if err != nil {
			return nil, err
		}
		if !isRealDirectory(fi) {
			return nil, fmt.Errorf("%s is not a real directory (mode=%s)", cur, fi.Mode())
		}
		info = fi
	}
	if info == nil {
		return root.Lstat(".")
	}
	return info, nil
}

func (w *Watcher) movePairToDir(root *os.Root, subdir string, srcDirInfo os.FileInfo, claimedAudio, claimedSidecar, origAudioBase string, scStyle sidecarStyle, targetSubdir string) {
	destInfo, err := validateRealDirPath(root, targetSubdir)
	if err != nil {
		w.logger.Error("inbox destination root dir invalid; leaving file in .processing", "dir", targetSubdir, "err", err)
		return
	}

	destDir := targetSubdir
	if subdir != "" {
		destDir = path.Join(targetSubdir, subdir)
		if info, statErr := root.Lstat(destDir); statErr == nil {
			if !isRealDirectory(info) {
				w.logger.Error("inbox destination subdir is not a directory; leaving file in .processing", "dir", destDir)
				return
			}
			destInfo = info
		} else if errors.Is(statErr, os.ErrNotExist) {
			if mkErr := root.Mkdir(destDir, 0o755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				w.logger.Error("create inbox destination subdir failed; leaving file in .processing", "dir", destDir, "err", mkErr)
				return
			}
			info, verifyErr := validateRealDirPath(root, destDir)
			if verifyErr != nil {
				w.logger.Error("verify created inbox destination subdir failed; leaving file in .processing", "dir", destDir, "err", verifyErr)
				return
			}
			destInfo = info
		} else {
			w.logger.Error("stat inbox destination subdir failed; leaving file in .processing", "dir", destDir, "err", statErr)
			return
		}
	}

	if srcDirInfo != nil && destInfo != nil && os.SameFile(srcDirInfo, destInfo) {
		w.logger.Error("refusing to move inbox file back into source directory", "src_subdir", subdir, "dst", destDir)
		return
	}

	dstAudio, dstSidecar := planPairDestinations(root, destDir, origAudioBase, scStyle)
	if err := root.Rename(claimedAudio, dstAudio); err != nil {
		w.logger.Error("failed moving inbox audio", "src", claimedAudio, "dst", dstAudio, "err", err)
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

	maxStemPlain := posixNameMax - len(ext) - len(sidecarExtSuffix)
	if len(stem) <= maxStemPlain {
		candAudio := path.Join(targetSubdir, origAudioName)
		candSidecar := buildSidecarTarget(targetSubdir, stem, ext, scStyle)
		if !rootExists(root, candAudio) && (candSidecar == "" || !rootExists(root, candSidecar)) {
			return candAudio, candSidecar
		}
	}

	for range 8 {
		id := uuid.NewV7().String()
		suffix := "-" + id[len(id)-8:]
		maxStem := max(1, posixNameMax-len(suffix)-len(ext)-len(sidecarExtSuffix))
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

func (w *Watcher) restorePair(root *os.Root, subdir, claimedAudio, claimedSidecar, origAudioBase string, scStyle sidecarStyle) {
	if subdir != "" {
		info, err := root.Lstat(subdir)
		if errors.Is(err, os.ErrNotExist) {
			if mkErr := root.Mkdir(subdir, 0o755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				w.logger.Error("recreate vanished inbox subdir failed during restore", "subdir", subdir, "err", mkErr)
				return
			}
			info, err = root.Lstat(subdir)
		}
		if err != nil || !isRealDirectory(info) {
			w.logger.Error("cannot restore into non-directory inbox subdir", "subdir", subdir, "err", err)
			return
		}
	}

	if claimedSidecar == "" || scStyle == sidecarNone {
		for range 8 {
			dstAudio, _ := planPairDestinations(root, subdir, origAudioBase, sidecarNone)
			if err := root.Link(claimedAudio, dstAudio); err == nil {
				_ = root.Remove(claimedAudio)
				return
			}
		}
		w.logger.Error("failed restoring claimed inbox audio", "subdir", subdir, "file", origAudioBase)
		return
	}

	for range 8 {
		dstAudio, dstSidecar := planPairDestinations(root, subdir, origAudioBase, scStyle)
		if dstSidecar == "" {
			break
		}
		if err := root.Link(claimedSidecar, dstSidecar); err != nil {
			continue
		}
		if err := root.Link(claimedAudio, dstAudio); err != nil {
			_ = root.Remove(dstSidecar)
			continue
		}
		_ = root.Remove(claimedAudio)
		_ = root.Remove(claimedSidecar)
		return
	}
	w.logger.Error("failed restoring claimed inbox pair", "subdir", subdir, "file", origAudioBase)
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
	res, probeErr := probeWAVFile(f)
	if res.Incomplete {
		return true
	}
	return strings.EqualFold(filepath.Ext(name), ".wav") && probeErr != nil && fi.Size() > 0 && fi.Size() < 44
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

func buildAutoMetaFromStaged(ctx context.Context, staged *StagedFile, originalName string, info os.FileInfo, profile inboxSourceProfile, loc *time.Location) (Meta, bool, bool, error) {
	if staged.ByteSize <= 0 {
		return Meta{}, false, false, validationErrorf("inbox audio file is empty")
	}

	ext := strings.ToLower(filepath.Ext(originalName))
	codec, ok := allowedExtensions[ext]
	if !ok {
		return Meta{}, false, false, validationErrorf("unsupported audio extension %q", ext)
	}

	channelLayout := "mono_mixed"
	var (
		sampleRatePtr *int
		durationPtr   *int64
		creationTime  *time.Time
	)

	probe, probeErr := ProbeAudioInLocation(ctx, staged.TempPath, loc)
	if probe.Incomplete {
		return Meta{}, true, false, nil
	}
	if codec == "wav" && probeErr != nil {
		// Distinguish truncated WAV prefix (retryable) from non-WAV corrupt bytes (.failed).
		if f, openErr := os.Open(staged.TempPath); openErr == nil {
			var hdr [12]byte
			n, _ := io.ReadFull(f, hdr[:])
			_ = f.Close()
			if n > 0 && isWAVHeaderPrefix(hdr[:n]) {
				return Meta{}, true, false, nil
			}
		}
		return Meta{}, false, false, audioValidationErrorf("invalid WAV file: %v", probeErr)
	}
	if probeErr != nil && !errors.Is(probeErr, exec.ErrNotFound) && ctx.Err() == nil {
		if retryProbe, retryErr := ProbeAudioInLocation(ctx, staged.TempPath, loc); retryErr == nil {
			probe = retryProbe
			probeErr = nil
		} else if retryProbe.Incomplete {
			return Meta{}, true, false, nil
		}
	}
	if probeErr == nil {
		if probe.Incomplete {
			return Meta{}, true, false, nil
		}
		if probe.Channels >= 2 {
			channelLayout = "stereo_mixed"
		}
		if probe.SampleRateHz >= 8000 {
			sampleRatePtr = new(probe.SampleRateHz)
		}
		if probe.DurationMs > 0 {
			durationPtr = new(probe.DurationMs)
		}
		creationTime = probe.CreationTime
	}

	var (
		startTime        time.Time
		endedAt          string
		timestampTrusted bool
	)
	switch {
	case creationTime != nil:
		startTime = creationTime.UTC()
		timestampTrusted = true
		if durationPtr != nil && *durationPtr > 0 && *durationPtr <= maxDurationMs {
			endTime := startTime.Add(time.Duration(*durationPtr) * time.Millisecond)
			if endTime.After(startTime) && endTime.Year() <= 9999 {
				endedAt = endTime.Format(time.RFC3339Nano)
			}
		}
	default:
		if fnTime, ok := ParseRecordingTimestampFromFilename(originalName, loc); ok {
			startTime = fnTime.UTC()
			timestampTrusted = true
			if durationPtr != nil && *durationPtr > 0 && *durationPtr <= maxDurationMs {
				endTime := startTime.Add(time.Duration(*durationPtr) * time.Millisecond)
				if endTime.After(startTime) && endTime.Year() <= 9999 {
					endedAt = endTime.Format(time.RFC3339Nano)
				}
			}
		} else {
			// Fallback to filesystem ModTime is untrusted (file copy/export time != recording time).
			timestampTrusted = false
			endTime := info.ModTime().UTC()
			startTime = endTime
			if durationPtr != nil && *durationPtr > 0 && *durationPtr <= maxDurationMs {
				startTime = endTime.Add(-time.Duration(*durationPtr) * time.Millisecond)
				endedAt = endTime.Format(time.RFC3339Nano)
			}
		}
	}

	sourceType := cmp.Or(profile.sourceType, "manual_import")

	return Meta{
		SchemaVersion: SchemaVersion,
		IsFinalChunk:  new(true),
		SourceType:    sourceType,
		SourceApp:     profile.sourceApp,
		DeviceName:    profile.deviceName,
		ChannelLayout: channelLayout,
		SampleRateHz:  sampleRatePtr,
		Codec:         codec,
		StartedAt:     startTime.Format(time.RFC3339Nano),
		EndedAt:       endedAt,
		DurationMs:    durationPtr,
		SHA256:        staged.SHA256,
	}, false, timestampTrusted, nil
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
