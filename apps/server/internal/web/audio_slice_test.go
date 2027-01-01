package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

func TestHandleStreamAudioServerSideSliceAndRange(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobeBin, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}

	fx := newTestFixture(t)
	fx.handler.sliceCache = newAudioSliceCache(filepath.Join(t.TempDir(), "slice-cache"))
	ctx := t.Context()

	// Create a 20-second Ogg Opus raw recording representing a long wearable bean recording.
	rawRel := filepath.Join("2026", "12", "long-bean.ogg")
	rawFull := filepath.Join(fx.archiveDir, rawRel)
	if err := os.MkdirAll(filepath.Dir(rawFull), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	if out, err := exec.CommandContext(ctx, ffmpegBin,
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=20",
		"-c:a", "libopus", "-b:a", "48k", rawFull,
	).CombinedOutput(); err != nil {
		t.Fatalf("synthesize ogg opus: %v\n%s", err, string(out))
	}
	rawBytes, err := os.ReadFile(rawFull)
	if err != nil {
		t.Fatalf("read raw ogg: %v", err)
	}
	sum := sha256.Sum256(rawBytes)

	// Insert a 6-second logical episode [5000ms, 11000ms) referencing the 20-second raw file.
	if _, err := fx.store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
		VALUES ('sess-sliced', 'Lunch Episode', 'offline_bean', '2026-12-18T04:00:05Z', '2026-12-18T04:00:11Z', 6000, 'asset-sliced', 'done', '2026-12-18T04:00:11Z', '2026-12-18T04:00:11Z')
	`); err != nil {
		t.Fatalf("insert sliced session: %v", err)
	}
	if _, err := fx.store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, source_offset_ms, source_end_ms, sha256, byte_size, storage_path, original_filename, meta_json, created_at)
		VALUES ('asset-sliced', 'sess-sliced', 0, 1, 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', '2026-12-18T04:00:05Z', '2026-12-18T04:00:11Z', 6000, 5000, 11000, ?, ?, 'archive/2026/12/long-bean.ogg', 'anker_long.ogg', '{}', '2026-12-18T04:00:11Z')
	`, hex.EncodeToString(sum[:]), len(rawBytes)); err != nil {
		t.Fatalf("insert sliced asset: %v", err)
	}

	// 1. Invalid slice query param returns 400.
	badReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-sliced/audio?asset_id=asset-sliced&slice=banana", nil)
	badReq.Header.Set("Authorization", "Bearer "+fx.token)
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("GET invalid slice: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid slice param status = %d, want 400", badResp.StatusCode)
	}

	// 2. Without slice=1, legacy raw stream behavior is preserved.
	fullReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-sliced/audio?asset_id=asset-sliced", nil)
	fullReq.Header.Set("Authorization", "Bearer "+fx.token)
	fullResp, err := http.DefaultClient.Do(fullReq)
	if err != nil {
		t.Fatalf("GET full audio: %v", err)
	}
	fullBody, _ := io.ReadAll(fullResp.Body)
	_ = fullResp.Body.Close()
	if fullResp.StatusCode != http.StatusOK || fullResp.Header.Get("X-Heard-Audio-Sliced") != "" {
		t.Fatalf("full audio status=%d sliced=%q", fullResp.StatusCode, fullResp.Header.Get("X-Heard-Audio-Sliced"))
	}
	if !bytes.Equal(fullBody, rawBytes) {
		t.Fatalf("full audio body length %d != raw %d", len(fullBody), len(rawBytes))
	}

	// 3. With slice=1, server returns only the 6-second cropped Ogg Opus episode starting at 00:00.
	sliceReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-sliced/audio?asset_id=asset-sliced&slice=1", nil)
	sliceReq.Header.Set("Authorization", "Bearer "+fx.token)
	sliceResp, err := http.DefaultClient.Do(sliceReq)
	if err != nil {
		t.Fatalf("GET sliced audio: %v", err)
	}
	slicedBody, _ := io.ReadAll(sliceResp.Body)
	_ = sliceResp.Body.Close()
	if sliceResp.StatusCode != http.StatusOK {
		t.Fatalf("GET sliced audio status = %d, want 200", sliceResp.StatusCode)
	}
	if got := sliceResp.Header.Get("X-Heard-Audio-Sliced"); got != "1" {
		t.Fatalf("X-Heard-Audio-Sliced = %q, want 1", got)
	}
	if got := sliceResp.Header.Get("Content-Type"); got != "audio/ogg" {
		t.Fatalf("sliced Content-Type = %q, want audio/ogg", got)
	}
	if !bytes.HasPrefix(slicedBody, []byte("OggS")) {
		t.Fatalf("sliced audio missing OggS header")
	}
	if len(slicedBody) >= len(rawBytes) {
		t.Fatalf("sliced audio size %d should be smaller than full 20s raw file %d", len(slicedBody), len(rawBytes))
	}

	slicedOut := filepath.Join(t.TempDir(), "out.ogg")
	if err := os.WriteFile(slicedOut, slicedBody, 0o600); err != nil {
		t.Fatalf("write sliced out: %v", err)
	}
	probeOut, err := exec.CommandContext(ctx, ffprobeBin,
		"-v", "error", "-show_entries", "format=duration,start_time", "-of", "json", slicedOut,
	).Output()
	if err != nil {
		t.Fatalf("ffprobe sliced out: %v", err)
	}
	var probe struct {
		Format struct {
			Duration  string `json:"duration"`
			StartTime string `json:"start_time"`
		} `json:"format"`
	}
	if err := json.Unmarshal(probeOut, &probe); err != nil {
		t.Fatalf("unmarshal ffprobe: %v", err)
	}
	durSec, err := strconv.ParseFloat(probe.Format.Duration, 64)
	if err != nil || durSec < 5.5 || durSec > 6.5 {
		t.Fatalf("sliced episode duration = %q (%.3fs), want ~6.0s (not 20s)", probe.Format.Duration, durSec)
	}
	startSec, err := strconv.ParseFloat(probe.Format.StartTime, 64)
	if err != nil || startSec > 0.1 {
		t.Fatalf("sliced episode start_time = %q, want ~0.0s", probe.Format.StartTime)
	}

	// 4. Subsequent HTTP Range request hits slice cache and returns 206 Partial Content.
	rangeReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-sliced/audio?asset_id=asset-sliced&slice=1", nil)
	rangeReq.Header.Set("Authorization", "Bearer "+fx.token)
	rangeReq.Header.Set("Range", "bytes=0-127")
	rangeResp, err := http.DefaultClient.Do(rangeReq)
	if err != nil {
		t.Fatalf("GET sliced audio range: %v", err)
	}
	rangeBody, _ := io.ReadAll(rangeResp.Body)
	_ = rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("sliced range status = %d, want 206", rangeResp.StatusCode)
	}
	if len(rangeBody) != 128 || !bytes.Equal(rangeBody, slicedBody[:128]) {
		t.Fatalf("sliced range body mismatch (len=%d)", len(rangeBody))
	}
}
