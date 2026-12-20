package ingest

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestParseContainerCreationTime(t *testing.T) {
	cases := []struct {
		name   string
		raw    string
		wantOK bool
		want   time.Time
	}{
		{
			name:   "rfc3339_microseconds_utc",
			raw:    "2026-12-12T06:30:15.123456Z",
			wantOK: true,
			want:   time.Date(2026, 12, 12, 6, 30, 15, 123456000, time.UTC),
		},
		{
			name:   "rfc3339_offset",
			raw:    "2026-12-12T14:30:00+08:00",
			wantOK: true,
			want:   time.Date(2026, 12, 12, 6, 30, 0, 0, time.UTC),
		},
		{
			name:   "iso_compact_offset",
			raw:    "2026-12-12T14:30:00+0800",
			wantOK: true,
			want:   time.Date(2026, 12, 12, 6, 30, 0, 0, time.UTC),
		},
		{
			name:   "space_separated_no_tz_assumes_utc",
			raw:    "2026-12-12 06:30:00",
			wantOK: true,
			want:   time.Date(2026, 12, 12, 6, 30, 0, 0, time.UTC),
		},
		{
			name:   "space_separated_utc_label",
			raw:    "2026-12-12 06:30:00 UTC",
			wantOK: true,
			want:   time.Date(2026, 12, 12, 6, 30, 0, 0, time.UTC),
		},
		{
			name:   "space_separated_gmt_label",
			raw:    "2026-12-12 06:30:00 GMT",
			wantOK: true,
			want:   time.Date(2026, 12, 12, 6, 30, 0, 0, time.UTC),
		},
		{
			name:   "ambiguous_pst_rejected",
			raw:    "2026-12-12 10:00:00 PST",
			wantOK: false,
		},
		{
			name:   "unknown_tz_abbr_rejected",
			raw:    "2026-12-12 10:00:00 XYZ",
			wantOK: false,
		},
		{
			name:   "offset_hour_24_rejected",
			raw:    "2026-12-12T10:00:00+24:00",
			wantOK: false,
		},
		{
			name:   "offset_min_60_rejected",
			raw:    "2026-12-12T10:00:00+08:60",
			wantOK: false,
		},
		{
			name:   "comma_fractional_rejected",
			raw:    "2026-12-12T10:00:00,125Z",
			wantOK: false,
		},
		{
			name:   "quicktime_zero_epoch_rejected",
			raw:    "1904-01-01T00:00:00.000000Z",
			wantOK: false,
		},
		{
			name:   "unix_zero_epoch_rejected",
			raw:    "1970-01-01T00:00:00Z",
			wantOK: false,
		},
		{
			name:   "far_future_rejected",
			raw:    "2200-01-01T00:00:00Z",
			wantOK: false,
		},
		{
			name:   "garbage_rejected",
			raw:    "not-a-timestamp",
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseContainerCreationTime(tc.raw)
			if ok != tc.wantOK {
				t.Fatalf("parseContainerCreationTime(%q) ok = %v, want %v (got=%v)", tc.raw, ok, tc.wantOK, got)
			}
			if tc.wantOK && !got.Equal(tc.want) {
				t.Fatalf("parseContainerCreationTime(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestParseRecordingTimestampFromFilename(t *testing.T) {
	shanghai := time.FixedZone("CST", 8*3600)

	cases := []struct {
		name   string
		file   string
		loc    *time.Location
		wantOK bool
		want   time.Time
	}{
		{
			name:   "plaud_underscore_dashes",
			file:   "Plaud_2026-12-12_09-30-45.m4a",
			loc:    time.UTC,
			wantOK: true,
			want:   time.Date(2026, 12, 12, 9, 30, 45, 0, time.UTC),
		},
		{
			name:   "anker_compact_underscore",
			file:   "REC_20261212_093045.wav",
			loc:    shanghai,
			wantOK: true,
			want:   time.Date(2026, 12, 12, 1, 30, 45, 0, time.UTC),
		},
		{
			name:   "macos_space_dots_with_ext",
			file:   "2026-12-12 09.30.45.m4a",
			loc:    time.UTC,
			wantOK: true,
			want:   time.Date(2026, 12, 12, 9, 30, 45, 0, time.UTC),
		},
		{
			name:   "macos_space_dots_without_ext",
			file:   "2026-12-12 09.30.45",
			loc:    time.UTC,
			wantOK: true,
			want:   time.Date(2026, 12, 12, 9, 30, 45, 0, time.UTC),
		},
		{
			name:   "iso_utc_z_overrides_loc",
			file:   "2026-12-12T09-30-45Z.m4a",
			loc:    shanghai,
			wantOK: true,
			want:   time.Date(2026, 12, 12, 9, 30, 45, 0, time.UTC),
		},
		{
			name:   "iso_explicit_offset_overrides_loc",
			file:   "2026-12-12T17-30-45+0800_sync.mp3",
			loc:    time.UTC,
			wantOK: true,
			want:   time.Date(2026, 12, 12, 9, 30, 45, 0, time.UTC),
		},
		{
			name:   "suffix_zoom_does_not_force_utc",
			file:   "2026-12-12T17-30-45Zoom.m4a",
			loc:    shanghai,
			wantOK: true,
			want:   time.Date(2026, 12, 12, 9, 30, 45, 0, time.UTC),
		},
		{
			name:   "two_digit_dash_suffix_not_timezone",
			file:   "2026-12-12_17-30-45-01.wav",
			loc:    shanghai,
			wantOK: true,
			want:   time.Date(2026, 12, 12, 9, 30, 45, 0, time.UTC),
		},
		{
			name:   "compact_14_digits",
			file:   "REC20261212093045_note.mp3",
			loc:    time.UTC,
			wantOK: true,
			want:   time.Date(2026, 12, 12, 9, 30, 45, 0, time.UTC),
		},
		{
			name:   "nil_loc_defaults_utc",
			file:   "2026-12-12_09-30-45.wav",
			loc:    nil,
			wantOK: true,
			want:   time.Date(2026, 12, 12, 9, 30, 45, 0, time.UTC),
		},
		{
			name:   "absurd_year_1999_rejected",
			file:   "1999-12-31_23-59-59.wav",
			loc:    time.UTC,
			wantOK: false,
		},
		{
			name:   "absurd_year_2150_rejected",
			file:   "2150-01-01_00-00-00.wav",
			loc:    time.UTC,
			wantOK: false,
		},
		{
			name:   "invalid_calendar_date_feb30_rejected",
			file:   "2026-02-30_10-00-00.wav",
			loc:    time.UTC,
			wantOK: false,
		},
		{
			name:   "long_numeric_id_rejected",
			file:   "1202612120930459.m4a",
			loc:    time.UTC,
			wantOK: false,
		},
		{
			name:   "no_timestamp_rejected",
			file:   "weekly_standup.m4a",
			loc:    time.UTC,
			wantOK: false,
		},
		{
			name:   "fractional_seconds_with_z",
			file:   "2026-12-12T10-00-00.125Z.m4a",
			loc:    shanghai,
			wantOK: true,
			want:   time.Date(2026, 12, 12, 10, 0, 0, 125_000_000, time.UTC),
		},
		{
			name:   "fractional_seconds_with_offset",
			file:   "2026-12-12T10-00-00.125+08:00.m4a",
			loc:    time.UTC,
			wantOK: true,
			want:   time.Date(2026, 12, 12, 2, 0, 0, 125_000_000, time.UTC),
		},
		{
			name:   "invalid_offset_25_rejected",
			file:   "2026-12-12T10-00-00+25:00.m4a",
			loc:    time.UTC,
			wantOK: false,
		},
		{
			name:   "invalid_offset_min60_rejected",
			file:   "2026-12-12T10-00-00+08:60.m4a",
			loc:    time.UTC,
			wantOK: false,
		},
	}

	if nyLoc, err := time.LoadLocation("America/New_York"); err == nil {
		cases = append(cases, struct {
			name   string
			file   string
			loc    *time.Location
			wantOK bool
			want   time.Time
		}{
			name:   "dst_spring_forward_nonexistent_rejected",
			file:   "2026-03-08_02-30-00.wav",
			loc:    nyLoc,
			wantOK: false,
		})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseRecordingTimestampFromFilename(tc.file, tc.loc)
			if ok != tc.wantOK {
				t.Fatalf("ParseRecordingTimestampFromFilename(%q) ok = %v, want %v (got=%v)", tc.file, ok, tc.wantOK, got)
			}
			if tc.wantOK && !got.Equal(tc.want) {
				t.Fatalf("ParseRecordingTimestampFromFilename(%q) = %v, want %v", tc.file, got, tc.want)
			}
		})
	}
}

func TestProbeAudioExtractsM4ACreationTime(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found in PATH")
	}

	ctx := t.Context()
	wantTS := time.Date(2026, 12, 12, 5, 15, 30, 0, time.UTC)
	m4aPath := filepath.Join(t.TempDir(), "plaud_export.m4a")

	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono",
		"-t", "2",
		"-c:a", "aac",
		"-metadata", "creation_time="+wantTS.Format(time.RFC3339),
		m4aPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate m4a: %v (%s)", err, string(out))
	}

	probe, err := ProbeAudio(ctx, m4aPath)
	if err != nil {
		t.Fatalf("ProbeAudio(m4a): %v", err)
	}
	if probe.Channels != 1 || probe.SampleRateHz != 16000 || probe.DurationMs < 1500 {
		t.Fatalf("unexpected probe geometry: %+v", probe)
	}
	if probe.CreationTime == nil {
		t.Fatalf("expected non-nil CreationTime from m4a metadata")
	}
	if !probe.CreationTime.Equal(wantTS) {
		t.Fatalf("CreationTime = %v, want %v", *probe.CreationTime, wantTS)
	}
}

func TestWatcherCreationTimePriorityOverFilenameAndMtime(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found in PATH")
	}

	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)
	inboxDir := filepath.Join(dataDir, "inbox")
	plaudDir := filepath.Join(inboxDir, "plaud")
	if err := os.MkdirAll(plaudDir, 0o755); err != nil {
		t.Fatalf("mkdir plaud: %v", err)
	}
	watcher, err := NewWatcher(inboxDir, 50*time.Millisecond, svc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	watcher.location = time.UTC

	// creation_time is 2 hours in the past; filename has a different timestamp; mtime is "now".
	creationTS := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Hour)
	m4aName := "Plaud_2026-12-12_23-59-59.m4a"
	m4aPath := filepath.Join(plaudDir, m4aName)
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono",
		"-t", "5",
		"-c:a", "aac",
		"-metadata", "creation_time="+creationTS.Format(time.RFC3339),
		m4aPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate plaud m4a: %v (%s)", err, string(out))
	}
	m4aBytes, err := os.ReadFile(m4aPath)
	if err != nil {
		t.Fatalf("read plaud m4a: %v", err)
	}

	watcher.PollOnce(ctx)
	watcher.PollOnce(ctx)

	deskWAV := makeTestWAV(2, 16000, 5000, 0x51)
	deskRes, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "desktop_macos",
		SourceApp:     "tencent_meeting",
		DeviceName:    "macbook",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     creationTS.Format(time.RFC3339),
		EndedAt:       creationTS.Add(5 * time.Second).Format(time.RFC3339),
		DurationMs:    new(int64(5000)),
		SHA256:        sha256Hex(deskWAV),
	}, "desktop.wav", bytes.NewReader(deskWAV))
	if err != nil {
		t.Fatalf("ingest desktop wav: %v", err)
	}

	var sessionCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessionCount); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if sessionCount != 2 {
		t.Fatalf("sessionCount = %d, want 2 (cross-device dedup happens post-transcription)", sessionCount)
	}

	var plaudRole, plaudSrc, plaudDev, plaudLayout, plaudStarted, plaudSession string
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT session_id, role, source_type, device_name, channel_layout, started_at
		FROM audio_assets
		WHERE sha256 = ?
	`, sha256Hex(m4aBytes)).Scan(&plaudSession, &plaudRole, &plaudSrc, &plaudDev, &plaudLayout, &plaudStarted); err != nil {
		t.Fatalf("query plaud asset: %v", err)
	}
	if plaudSession == deskRes.SessionID {
		t.Fatalf("plaud session_id = %q, want distinct session from desktop %q", plaudSession, deskRes.SessionID)
	}
	if plaudRole != "primary" || plaudSrc != "offline_bean" || plaudDev != "plaud" || plaudLayout != "mono_mixed" {
		t.Fatalf("unexpected plaud asset: role=%q src=%q dev=%q layout=%q", plaudRole, plaudSrc, plaudDev, plaudLayout)
	}
	gotStart, err := time.Parse(time.RFC3339Nano, plaudStarted)
	if err != nil || !gotStart.Equal(creationTS) {
		t.Fatalf("plaud started_at = %q, want %s (creation_time, not filename or mtime)", plaudStarted, creationTS.Format(time.RFC3339))
	}

	var deskRole string
	if err := store.Reader().QueryRowContext(ctx, `SELECT role FROM audio_assets WHERE id = ?`, deskRes.AssetID).Scan(&deskRole); err != nil {
		t.Fatalf("query desktop asset: %v", err)
	}
	if deskRole != "primary" {
		t.Fatalf("desktop role = %q, want primary", deskRole)
	}
}

func readProcessRSSMB(t *testing.T) float64 {
	t.Helper()
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		t.Fatalf("read process RSS: %v", err)
	}
	kb, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		t.Fatalf("parse process RSS %q: %v", string(out), err)
	}
	return float64(kb) / 1024.0
}

func TestPerfInbox20FilesPollOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 20-file inbox perf test in short mode")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found in PATH")
	}

	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)
	inboxDir := filepath.Join(dataDir, "inbox")
	plaudDir := filepath.Join(inboxDir, "plaud")
	ankerDir := filepath.Join(inboxDir, "anker")
	for _, d := range []string{plaudDir, ankerDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	watcher, err := NewWatcher(inboxDir, 50*time.Millisecond, svc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	watcher.location = time.UTC

	// Generate 20 distinct audio files: 10 M4As with creation_time (ffprobe path) and 10 WAVs (fast WAV path).
	const totalFiles = 20
	baseTS := time.Date(2026, 12, 12, 1, 0, 0, 0, time.UTC)
	for i := range totalFiles {
		ts := baseTS.Add(time.Duration(i*5) * time.Minute)
		if i < 10 {
			m4aPath := filepath.Join(plaudDir, fmt.Sprintf("plaud_%02d.m4a", i))
			cmd := exec.CommandContext(ctx, "ffmpeg",
				"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
				"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:sample_rate=16000:duration=1", 400+i*20),
				"-c:a", "aac",
				"-metadata", "creation_time="+ts.Format(time.RFC3339),
				m4aPath,
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("ffmpeg m4a %d: %v (%s)", i, err, string(out))
			}
		} else {
			wav := makeTestWAV(1, 16000, 1000, byte(0x80+i))
			dir := inboxDir
			if i%2 == 0 {
				dir = ankerDir
			}
			wavPath := filepath.Join(dir, fmt.Sprintf("REC_%s_%02d.wav", ts.Format("20060102_150405"), i))
			if err := os.WriteFile(wavPath, wav, 0o644); err != nil {
				t.Fatalf("write wav %d: %v", i, err)
			}
		}
	}

	// First poll records initial snapshots; second poll probes and ingests all 20 files.
	watcher.PollOnce(ctx)

	// Measure per-file direct probe bound on a representative M4A and track peak RSS during PollOnce.
	probeStart := time.Now()
	if _, err := ProbeAudio(ctx, filepath.Join(plaudDir, "plaud_00.m4a")); err != nil {
		t.Fatalf("direct probe sample: %v", err)
	}
	sampleProbeDur := time.Since(probeStart)

	var peakRSSMB float64
	rssDone := make(chan struct{})
	rssStop := make(chan struct{})
	go func() {
		defer close(rssDone)
		ticker := time.NewTicker(15 * time.Millisecond)
		defer ticker.Stop()
		for {
			if cur := readProcessRSSMB(t); cur > peakRSSMB {
				peakRSSMB = cur
			}
			select {
			case <-rssStop:
				return
			case <-ticker.C:
			}
		}
	}()

	start := time.Now()
	watcher.PollOnce(ctx)
	elapsed := time.Since(start)
	close(rssStop)
	<-rssDone
	if finalRSS := readProcessRSSMB(t); finalRSS > peakRSSMB {
		peakRSSMB = finalRSS
	}

	var assetCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets`).Scan(&assetCount); err != nil {
		t.Fatalf("count ingested assets: %v", err)
	}
	if assetCount != totalFiles {
		t.Fatalf("ingested assets = %d, want %d", assetCount, totalFiles)
	}

	perFile := elapsed / totalFiles
	t.Logf("inbox 20-file PollOnce: total=%v per_file=%v sample_probe=%v peak_rss=%.2fMB (race=%v)", elapsed, perFile, sampleProbeDur, peakRSSMB, raceDetectorEnabled)

	if !raceDetectorEnabled {
		if sampleProbeDur > 5*time.Second {
			t.Fatalf("single-file probe latency %v exceeded 5s gate", sampleProbeDur)
		}
		if perFile > 5*time.Second {
			t.Fatalf("per-file probe+ingest latency %v exceeded 5s gate", perFile)
		}
		if peakRSSMB > 120.0 {
			t.Fatalf("peak RSS %.2f MB exceeded 120 MB gate", peakRSSMB)
		}
	}
}

func TestRF64WAVValidIngestAndCorruptRejected(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}

	ctx := t.Context()
	store, svc, dir := newTestEnv(t)

	// 1. Real ffmpeg -rf64 always valid WAV must probe, validate, and ingest cleanly (transcoding to Ogg Opus).
	rf64Path := filepath.Join(dir, "valid-rf64.wav")
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=16000:duration=1",
		"-rf64", "always",
		rf64Path,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate RF64 WAV: %v (%s)", err, string(out))
	}
	validData, err := os.ReadFile(rf64Path)
	if err != nil {
		t.Fatalf("read RF64 WAV: %v", err)
	}
	if len(validData) < 12 || string(validData[:4]) != "RF64" || string(validData[8:12]) != "WAVE" {
		t.Fatalf("expected RF64/WAVE fixture, got header %q", string(validData[:min(12, len(validData))]))
	}

	probe, err := ProbeAudio(ctx, rf64Path)
	if err != nil {
		t.Fatalf("ProbeAudio(valid RF64): %v", err)
	}
	if probe.Channels != 1 || probe.SampleRateHz != 16000 || probe.DurationMs != 1000 || probe.Incomplete {
		t.Fatalf("ProbeAudio(valid RF64) = %+v, want channels=1 sr=16000 dur=1000 incomplete=false", probe)
	}

	res, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "manual_import",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		SampleRateHz:  new(16000),
		StartedAt:     "2026-12-20T10:00:00Z",
		DurationMs:    new(int64(1000)),
		SHA256:        sha256Hex(validData),
	}, "valid-rf64.wav", bytes.NewReader(validData))
	if err != nil {
		t.Fatalf("IngestStream(valid RF64) failed: %v", err)
	}
	if res.SessionID == "" || res.AssetID == "" {
		t.Fatalf("IngestStream(valid RF64) returned empty IDs: %+v", res)
	}
	var storedCodec string
	if err := store.Reader().QueryRowContext(ctx, `SELECT codec FROM audio_assets WHERE id = ?`, res.AssetID).Scan(&storedCodec); err != nil {
		t.Fatalf("query stored codec: %v", err)
	}
	if storedCodec != "ogg_opus" {
		t.Fatalf("expected RF64 WAV to transcode to ogg_opus, got %q", storedCodec)
	}

	// 2. Corrupt / forged / truncated RF64 variants must fail with *AudioValidationError and write zero DB rows.
	_, corruptSvc, _ := newTestEnv(t)
	corruptStore := corruptSvc.Store()

	var forgedNoData bytes.Buffer
	forgedNoData.WriteString("RF64")
	_ = binary.Write(&forgedNoData, binary.LittleEndian, uint32(0xFFFFFFFF))
	forgedNoData.WriteString("WAVE")
	forgedNoData.WriteString("ds64")
	_ = binary.Write(&forgedNoData, binary.LittleEndian, uint32(28))
	_ = binary.Write(&forgedNoData, binary.LittleEndian, uint64(64)) // riffSize
	_ = binary.Write(&forgedNoData, binary.LittleEndian, uint64(0))  // dataSize
	_ = binary.Write(&forgedNoData, binary.LittleEndian, uint64(0))  // sampleCount
	_ = binary.Write(&forgedNoData, binary.LittleEndian, uint32(0))  // tableLen
	forgedNoData.WriteString("fmt ")
	_ = binary.Write(&forgedNoData, binary.LittleEndian, uint32(16))
	_ = binary.Write(&forgedNoData, binary.LittleEndian, uint16(1))     // PCM
	_ = binary.Write(&forgedNoData, binary.LittleEndian, uint16(1))     // 1 ch
	_ = binary.Write(&forgedNoData, binary.LittleEndian, uint32(16000)) // sr
	_ = binary.Write(&forgedNoData, binary.LittleEndian, uint32(32000)) // byteRate
	_ = binary.Write(&forgedNoData, binary.LittleEndian, uint16(2))     // blockAlign
	_ = binary.Write(&forgedNoData, binary.LittleEndian, uint16(16))    // bitsPerSample

	badCases := []struct {
		name string
		data []byte
	}{
		{name: "header_only_12b", data: []byte("RF64\xff\xff\xff\xffWAVE")},
		{name: "missing_ds64_chunk", data: append([]byte("RF64\xff\xff\xff\xffWAVE"), []byte("fmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00")...)},
		{name: "truncated_ds64", data: append([]byte("RF64\xff\xff\xff\xffWAVEds64\x1c\x00\x00\x00"), make([]byte, 10)...)},
		{name: "truncated_data", data: validData[:len(validData)-512]},
		{name: "missing_data_chunk", data: forgedNoData.Bytes()},
	}
	for i, tc := range badCases {
		_, err := corruptSvc.IngestStream(ctx, Meta{
			SchemaVersion: SchemaVersion,
			SourceType:    "manual_import",
			ChannelLayout: "mono_mixed",
			Codec:         "wav",
			StartedAt:     time.Date(2026, 12, 20, 11, i, 0, 0, time.UTC).Format(time.RFC3339),
			SHA256:        sha256Hex(tc.data),
		}, tc.name+".wav", bytes.NewReader(tc.data))
		if _, ok := errors.AsType[*AudioValidationError](err); !ok {
			t.Fatalf("case %s: expected *AudioValidationError, got %T: %v", tc.name, err, err)
		}
	}

	for _, tbl := range []string{"sessions", "audio_assets", "raw_recordings", "jobs"} {
		var cnt int
		if err := corruptStore.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&cnt); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		if cnt != 0 {
			t.Fatalf("table %s has %d rows after corrupt RF64 uploads, want 0", tbl, cnt)
		}
	}
}
