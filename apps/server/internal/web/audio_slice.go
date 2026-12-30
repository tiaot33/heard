package web

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/audioclip"
)

const (
	defaultSliceCacheMaxFiles = 16
	defaultSliceCacheMaxBytes = 128 << 20 // 128 MiB
	sliceExtractTimeout       = 45 * time.Second
)

type sliceInFlight struct {
	done chan struct{}
	res  slicedAudioFile
	err  error
}

type slicedAudioFile struct {
	path        string
	contentType string
	ext         string
}

type audioSliceCache struct {
	dir      string
	maxFiles int
	maxBytes int64

	mu       sync.Mutex
	inFlight map[string]*sliceInFlight
}

func newAudioSliceCache(dir string) *audioSliceCache {
	if strings.TrimSpace(dir) == "" {
		dir = filepath.Join(os.TempDir(), "heard-web-audio-slices")
	}
	return &audioSliceCache{
		dir:      dir,
		maxFiles: defaultSliceCacheMaxFiles,
		maxBytes: defaultSliceCacheMaxBytes,
		inFlight: make(map[string]*sliceInFlight),
	}
}

func preferredSliceExtAndMime(codec, filename string) (ext string, contentType string, fastStart bool) {
	c := strings.ToLower(strings.TrimSpace(codec))
	fileExt := strings.ToLower(strings.TrimSpace(filepath.Ext(filename)))
	switch {
	case c == "ogg_opus" || c == "opus" || fileExt == ".ogg" || fileExt == ".opus":
		return ".ogg", "audio/ogg", false
	case c == "wav" || c == "pcm" || c == "pcm16" || fileExt == ".wav":
		return ".wav", "audio/wav", false
	case c == "m4a" || c == "aac" || fileExt == ".m4a":
		return ".m4a", "audio/mp4", true
	case fileExt == ".mp4":
		return ".mp4", "audio/mp4", true
	case c == "mp3" || fileExt == ".mp3":
		return ".mp3", "audio/mpeg", false
	case c == "flac" || fileExt == ".flac":
		return ".flac", "audio/flac", false
	case c == "webm" || fileExt == ".webm":
		return ".webm", "audio/webm", false
	default:
		return ".ogg", "audio/ogg", false
	}
}

func (c *audioSliceCache) getOrBuild(
	ctx context.Context,
	ffmpegBin string,
	srcPath string,
	srcInfo os.FileInfo,
	codec string,
	filename string,
	sourceOffsetMs int64,
	sourceEndMs int64,
) (slicedAudioFile, error) {
	if sourceEndMs <= sourceOffsetMs {
		return slicedAudioFile{}, errors.New("invalid slice bounds")
	}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return slicedAudioFile{}, fmt.Errorf("create audio slice cache dir: %w", err)
	}

	ext, contentType, fastStart := preferredSliceExtAndMime(codec, filename)
	keyInput := fmt.Sprintf("%s|%d|%d|%d|%d|%s", srcPath, srcInfo.Size(), srcInfo.ModTime().UnixNano(), sourceOffsetMs, sourceEndMs, ext)
	sum := sha256.Sum256([]byte(keyInput))
	key := hex.EncodeToString(sum[:16])

	primaryPath := filepath.Join(c.dir, key+ext)
	fallbackPath := filepath.Join(c.dir, key+".fallback.ogg")

	// Fast cache hit check without serializing readers.
	if hit, ok := c.lookupExisting(primaryPath, contentType, ext, fallbackPath); ok {
		return hit, nil
	}

	c.mu.Lock()
	if hit, ok := c.lookupExisting(primaryPath, contentType, ext, fallbackPath); ok {
		c.mu.Unlock()
		return hit, nil
	}
	if call, ok := c.inFlight[key]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.res, call.err
		case <-ctx.Done():
			return slicedAudioFile{}, ctx.Err()
		}
	}
	call := &sliceInFlight{done: make(chan struct{})}
	c.inFlight[key] = call
	c.mu.Unlock()

	buildCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sliceExtractTimeout)
	res, err := c.buildSlice(buildCtx, ffmpegBin, srcPath, primaryPath, fallbackPath, ext, contentType, fastStart, sourceOffsetMs, sourceEndMs)
	cancel()

	c.mu.Lock()
	call.res = res
	call.err = err
	close(call.done)
	delete(c.inFlight, key)
	if err == nil {
		c.pruneLocked(res.path)
	}
	c.mu.Unlock()

	return res, err
}

func (c *audioSliceCache) lookupExisting(primaryPath, contentType, ext, fallbackPath string) (slicedAudioFile, bool) {
	if st, err := os.Stat(primaryPath); err == nil && st.Mode().IsRegular() && st.Size() > 44 {
		now := time.Now()
		_ = os.Chtimes(primaryPath, now, now)
		return slicedAudioFile{path: primaryPath, contentType: contentType, ext: ext}, true
	}
	if st, err := os.Stat(fallbackPath); err == nil && st.Mode().IsRegular() && st.Size() > 44 {
		now := time.Now()
		_ = os.Chtimes(fallbackPath, now, now)
		return slicedAudioFile{path: fallbackPath, contentType: "audio/ogg", ext: ".ogg"}, true
	}
	return slicedAudioFile{}, false
}

func (c *audioSliceCache) buildSlice(
	ctx context.Context,
	ffmpegBin string,
	srcPath string,
	primaryPath string,
	fallbackPath string,
	ext string,
	contentType string,
	fastStart bool,
	sourceOffsetMs int64,
	sourceEndMs int64,
) (slicedAudioFile, error) {
	tmpFile, err := os.CreateTemp(c.dir, "slice-*"+ext)
	if err != nil {
		return slicedAudioFile{}, fmt.Errorf("create temp audio slice: %w", err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer os.Remove(tmpPath)

	if err := audioclip.SliceAudioStreamCopy(ctx, ffmpegBin, srcPath, tmpPath, sourceOffsetMs, sourceEndMs, fastStart); err == nil {
		if err := os.Rename(tmpPath, primaryPath); err != nil {
			return slicedAudioFile{}, fmt.Errorf("commit audio slice cache file: %w", err)
		}
		return slicedAudioFile{path: primaryPath, contentType: contentType, ext: ext}, nil
	}

	// Fallback: re-encode slice into 24kHz mono Ogg Opus (BSD-3-Clause libopus).
	fbFile, err := os.CreateTemp(c.dir, "slice-*.ogg")
	if err != nil {
		return slicedAudioFile{}, fmt.Errorf("create fallback temp audio slice: %w", err)
	}
	fbTmpPath := fbFile.Name()
	_ = fbFile.Close()
	defer os.Remove(fbTmpPath)

	if err := audioclip.ExtractSpeechClipOpus(ctx, ffmpegBin, srcPath, fbTmpPath, sourceOffsetMs, sourceEndMs); err != nil {
		return slicedAudioFile{}, err
	}
	if err := os.Rename(fbTmpPath, fallbackPath); err != nil {
		return slicedAudioFile{}, fmt.Errorf("commit fallback audio slice cache file: %w", err)
	}
	return slicedAudioFile{path: fallbackPath, contentType: "audio/ogg", ext: ".ogg"}, nil
}

func (c *audioSliceCache) pruneLocked(keepPath string) {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	type item struct {
		path    string
		size    int64
		modTime time.Time
	}
	var items []item
	var totalBytes int64
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), "slice-") {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		full := filepath.Join(c.dir, e.Name())
		items = append(items, item{path: full, size: info.Size(), modTime: info.ModTime()})
		totalBytes += info.Size()
	}
	if len(items) <= c.maxFiles && totalBytes <= c.maxBytes {
		return
	}
	slices.SortFunc(items, func(a, b item) int {
		if a.modTime.Before(b.modTime) {
			return -1
		}
		if a.modTime.After(b.modTime) {
			return 1
		}
		return cmp.Compare(a.path, b.path)
	})
	count := len(items)
	for _, it := range items {
		if count <= c.maxFiles && totalBytes <= c.maxBytes {
			break
		}
		if it.path == keepPath {
			continue
		}
		if err := os.Remove(it.path); err == nil {
			count--
			totalBytes -= it.size
		}
	}
}
