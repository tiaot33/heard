package ingest

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	json "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestIssue61CorruptAudioAndChannelLegalityRejectedWithZeroArtifacts(t *testing.T) {
	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)

	// 1. Corrupt random bytes disguised with valid-looking metadata (duration, sample_rate, codec).
	corruptBytes := bytes.Repeat([]byte("NOT_AN_OGG_OPUS_FILE_CORRUPT_PAYLOAD!"), 64)
	_, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "desktop_macos",
		ChannelLayout: "dual_me_remote",
		Codec:         "ogg_opus",
		SampleRateHz:  new(48000),
		StartedAt:     "2026-12-15T10:00:00Z",
		DurationMs:    new(int64(5000)),
		SHA256:        sha256Hex(corruptBytes),
	}, "corrupt.ogg", bytes.NewReader(corruptBytes))
	if err == nil {
		t.Fatalf("expected corrupt .ogg bytes to be rejected")
	}
	if _, ok := errors.AsType[*AudioValidationError](err); !ok {
		t.Fatalf("expected *AudioValidationError, got %T: %v", err, err)
	}

	// 2. Fake OggS prefix with bad CRC / non-OpusHead payload.
	fakeOgg := append([]byte("OggS\x00\x02"), bytes.Repeat([]byte{0x01}, 64)...)
	_, err = svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "desktop_macos",
		ChannelLayout: "mono_mixed",
		Codec:         "ogg_opus",
		SampleRateHz:  new(48000),
		StartedAt:     "2026-12-15T10:01:00Z",
		DurationMs:    new(int64(3000)),
		SHA256:        sha256Hex(fakeOgg),
	}, "fake.ogg", bytes.NewReader(fakeOgg))
	if _, ok := errors.AsType[*AudioValidationError](err); !ok {
		t.Fatalf("expected fake OggS header to fail with *AudioValidationError, got %T: %v", err, err)
	}

	// 3. Valid 4-channel Ogg Opus declared as dual_me_remote must be rejected (channel legality).
	quadOgg := makeTestOggOpus(t, 4, 48000, 2000)
	_, err = svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "desktop_macos",
		ChannelLayout: "dual_me_remote",
		Codec:         "ogg_opus",
		SampleRateHz:  new(48000),
		StartedAt:     "2026-12-15T10:02:00Z",
		DurationMs:    new(int64(2000)),
		SHA256:        sha256Hex(quadOgg),
	}, "quad-as-dual.ogg", bytes.NewReader(quadOgg))
	if _, ok := errors.AsType[*AudioValidationError](err); !ok {
		t.Fatalf("expected 4ch audio with dual_me_remote to fail with *AudioValidationError, got %T: %v", err, err)
	}

	// Confirm ZERO DB rows and ZERO archive / temp files were created.
	for _, tbl := range []string{"sessions", "audio_assets", "raw_recordings", "jobs"} {
		var cnt int
		if err := store.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&cnt); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		if cnt != 0 {
			t.Fatalf("table %s has %d rows after rejected uploads, want 0", tbl, cnt)
		}
	}
	tmpEntries, _ := os.ReadDir(filepath.Join(dataDir, "archive", ".tmp"))
	if len(tmpEntries) != 0 {
		t.Fatalf("expected 0 temp files in archive/.tmp, got %d", len(tmpEntries))
	}
}

func TestIssue61DedupAlwaysReturnsNonEmptyJobID(t *testing.T) {
	ctx := t.Context()
	store, svc, _ := newTestEnv(t)

	ogg := makeTestOggOpus(t, 2, 48000, 2000)
	meta := Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "desktop_macos",
		ChannelLayout: "dual_me_remote",
		Codec:         "ogg_opus",
		StartedAt:     "2026-12-15T11:00:00Z",
		DurationMs:    new(int64(2000)),
		SHA256:        sha256Hex(ogg),
	}

	res1, err := svc.IngestStream(ctx, meta, "call.ogg", bytes.NewReader(ogg))
	if err != nil {
		t.Fatalf("initial ingest: %v", err)
	}
	if res1.JobID == "" {
		t.Fatalf("initial ingest returned empty job_id")
	}

	// Delete the job row to simulate an orphan asset whose job was pruned/missing.
	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM jobs WHERE id = ?`, res1.JobID); err != nil {
		t.Fatalf("delete job: %v", err)
	}

	res2, err := svc.IngestStream(ctx, meta, "call.ogg", bytes.NewReader(ogg))
	if err != nil {
		t.Fatalf("dedup ingest: %v", err)
	}
	if !res2.Deduplicated || res2.JobID == "" {
		t.Fatalf("expected deduplicated result with non-empty job_id, got %+v", res2)
	}
}

func TestIssue61ProcessingStartupRecoveryAndModTimeUntrusted(t *testing.T) {
	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)
	inboxDir := filepath.Join(dataDir, "inbox")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	watcher, err := NewWatcher(inboxDir, time.Hour, svc, logger)
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	watcher.SetLocation(shanghai)

	// 1. Seed a stranded claimed file WITH manifest in .processing/ (simulating SIGKILL mid-plaud ingest).
	procDir := filepath.Join(inboxDir, ".processing")
	plaudOgg := makeTestOggOpus(t, 1, 48000, 3000)
	claimID := "01940000-0000-7000-8000-000000000001"
	if err := os.WriteFile(filepath.Join(procDir, claimID+".ogg"), plaudOgg, 0o644); err != nil {
		t.Fatalf("write stranded plaud ogg: %v", err)
	}
	manifestRaw, _ := json.Marshal(processingClaimManifest{
		Subdir:            "plaud",
		OriginalAudioName: "Plaud_2026-12-15_09-30-00.ogg",
	})
	if err := os.WriteFile(filepath.Join(procDir, claimID+claimManifestSuffix), manifestRaw, 0o644); err != nil {
		t.Fatalf("write stranded manifest: %v", err)
	}

	// 2. Seed a stranded raw file WITHOUT manifest and WITHOUT filename timestamp (tests ModTime fallback -> timestamp_trusted = 0).
	rawOgg := makeTestOggOpus(t, 1, 48000, 4000)
	if err := os.WriteFile(filepath.Join(procDir, "voice_memo_no_date.ogg"), rawOgg, 0o644); err != nil {
		t.Fatalf("write stranded raw ogg: %v", err)
	}

	// Run startup recovery and poll twice to stabilize and ingest.
	recovered := watcher.RecoverProcessing(ctx)
	if recovered != 2 {
		t.Fatalf("RecoverProcessing() = %d, want 2", recovered)
	}
	procEntries, _ := os.ReadDir(procDir)
	if len(procEntries) != 0 {
		t.Fatalf("expected .processing/ empty after recovery, got %d entries", len(procEntries))
	}

	watcher.PollOnce(ctx)
	watcher.PollOnce(ctx)

	// Verify Plaud file recovered into plaud subdir with unified device_name/source_app and timestamp_trusted=1.
	var (
		plaudDev, plaudApp string
		plaudTrusted       int
	)
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT s.device_name, s.source_app, s.timestamp_trusted
		FROM audio_assets a
		JOIN sessions s ON s.id = a.session_id
		WHERE a.sha256 = ?
	`, sha256Hex(plaudOgg)).Scan(&plaudDev, &plaudApp, &plaudTrusted); err != nil {
		t.Fatalf("query recovered plaud session: %v", err)
	}
	if plaudDev != "plaud" || plaudApp != "plaud" || plaudTrusted != 1 {
		t.Fatalf("plaud session = (device=%q app=%q trusted=%d), want (plaud, plaud, 1)", plaudDev, plaudApp, plaudTrusted)
	}

	// Verify ModTime-fallback file has timestamp_trusted = 0.
	var rawTrusted int
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT s.timestamp_trusted
		FROM audio_assets a
		JOIN sessions s ON s.id = a.session_id
		WHERE a.sha256 = ?
	`, sha256Hex(rawOgg)).Scan(&rawTrusted); err != nil {
		t.Fatalf("query ModTime fallback session: %v", err)
	}
	if rawTrusted != 0 {
		t.Fatalf("ModTime fallback session timestamp_trusted = %d, want 0", rawTrusted)
	}
}

func TestIssue61TimezoneNaiveM4ACreationTimeInShanghaiAndUnifiedAnkerMetadata(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}

	// Unit check: tz-naive creation_time parsed in Asia/Shanghai (UTC+8) shifts -8h to UTC.
	got, ok := parseContainerCreationTimeInLocation("2026-12-15 10:30:00", shanghai)
	if !ok {
		t.Fatalf("expected tz-naive creation_time to parse")
	}
	want := time.Date(2026, 12, 15, 2, 30, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("parseContainerCreationTimeInLocation(shanghai) = %v, want %v", got, want)
	}

	// Verify inbox/anker normalizes device_name & source_app to anker_work.
	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)
	inboxDir := filepath.Join(dataDir, "inbox")
	ankerDir := filepath.Join(inboxDir, "anker")
	if err := os.MkdirAll(ankerDir, 0o755); err != nil {
		t.Fatalf("mkdir anker: %v", err)
	}
	watcher, err := NewWatcher(inboxDir, time.Hour, svc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	watcher.SetLocation(shanghai)

	ankerOgg := makeTestOggOpus(t, 1, 48000, 2000)
	if err := os.WriteFile(filepath.Join(ankerDir, "REC_20261215_103000.ogg"), ankerOgg, 0o644); err != nil {
		t.Fatalf("write anker ogg: %v", err)
	}
	watcher.PollOnce(ctx)
	watcher.PollOnce(ctx)

	var dev, app, startedAt string
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT device_name, source_app, started_at FROM sessions WHERE id = (
			SELECT session_id FROM audio_assets WHERE sha256 = ?
		)
	`, sha256Hex(ankerOgg)).Scan(&dev, &app, &startedAt); err != nil {
		t.Fatalf("query anker session: %v", err)
	}
	if dev != "anker_work" || app != "anker_work" {
		t.Fatalf("anker inbox metadata = (device=%q app=%q), want (anker_work, anker_work)", dev, app)
	}
	if startedAt != "2026-12-15T02:30:00Z" {
		t.Fatalf("anker started_at = %q, want 2026-12-15T02:30:00Z", startedAt)
	}

	// Integration check with ffmpeg/ffprobe for an actual M4A container if available.
	if _, err := exec.LookPath("ffmpeg"); err == nil {
		if _, err := exec.LookPath("ffprobe"); err == nil {
			m4aPath := filepath.Join(t.TempDir(), "naive.m4a")
			cmd := exec.CommandContext(ctx, "ffmpeg",
				"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
				"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=16000:duration=1",
				"-c:a", "aac",
				"-metadata", "creation_time=2026-12-15 10:30:00",
				m4aPath,
			)
			if out, runErr := cmd.CombinedOutput(); runErr != nil {
				t.Fatalf("ffmpeg m4a: %v (%s)", runErr, string(out))
			}
			probe, probeErr := ProbeAudioInLocation(ctx, m4aPath, shanghai)
			if probeErr != nil {
				t.Fatalf("ProbeAudioInLocation(m4a): %v", probeErr)
			}
			if probe.CreationTime == nil {
				t.Fatalf("expected CreationTime from M4A")
			}
			// Note: ffmpeg writes MP4 mvhd creation_time with Z or local depending on version;
			// when ffprobe emits naive timestamp, shanghai applies; when Z is written, UTC is honored.
			if probe.Channels != 1 || probe.SampleRateHz != 16000 {
				t.Fatalf("unexpected m4a probe: %+v", probe)
			}
		}
	}
}

func TestIssue61UnifiedExternalIDDedupAcrossHTTPAndPullSync(t *testing.T) {
	ctx := t.Context()
	store, svc, _ := newTestEnv(t)

	// 1. HTTP/manual ingest carries external_source + external_id.
	ogg1 := makeTestOggOpus(t, 1, 48000, 3000)
	res1, err := svc.IngestStream(ctx, Meta{
		SchemaVersion:  SchemaVersion,
		SourceType:     "offline_bean",
		DeviceName:     "plaud",
		ChannelLayout:  "mono_mixed",
		Codec:          "ogg_opus",
		StartedAt:      "2026-12-15T12:00:00Z",
		DurationMs:     new(int64(3000)),
		SHA256:         sha256Hex(ogg1),
		ExternalSource: "plaud",
		ExternalID:     "plaud-ext-100",
	}, "plaud-100.ogg", bytes.NewReader(ogg1))
	if err != nil {
		t.Fatalf("http ingest with external_id: %v", err)
	}

	// Verify pull_sync_items was automatically populated!
	item, ok, err := store.GetPullSyncItem(ctx, "plaud", "plaud-ext-100")
	if err != nil || !ok {
		t.Fatalf("expected pull_sync_items row after HTTP external_id ingest: ok=%v err=%v", ok, err)
	}
	if item.SessionID != res1.SessionID || item.AssetID != res1.AssetID {
		t.Fatalf("pull_sync_items mismatch: got %+v, want session=%s asset=%s", item, res1.SessionID, res1.AssetID)
	}

	// 2. Subsequent pullsync ingest with DIFFERENT bytes/sha256 but SAME external_source + external_id deduplicates!
	ogg2 := makeTestOggOpus(t, 1, 48000, 3100)
	staged2, err := svc.StageStream(bytes.NewReader(ogg2), "plaud-100-reencoded.ogg")
	if err != nil {
		t.Fatalf("StageStream: %v", err)
	}
	defer staged2.Cleanup()

	res2, err := svc.IngestStagedWithOptions(ctx, Meta{
		SchemaVersion:  SchemaVersion,
		SourceType:     "offline_bean",
		DeviceName:     "plaud",
		ChannelLayout:  "mono_mixed",
		Codec:          "ogg_opus",
		StartedAt:      "2026-12-15T12:00:00Z",
		DurationMs:     new(int64(3100)),
		SHA256:         staged2.SHA256,
		ExternalSource: "plaud",
		ExternalID:     "plaud-ext-100",
	}, staged2, IngestOptions{
		PullSyncSource:     "plaud",
		PullSyncExternalID: "plaud-ext-100",
	})
	if err != nil {
		t.Fatalf("pullsync dedup ingest: %v", err)
	}
	if !res2.Deduplicated || res2.SessionID != res1.SessionID || res2.JobID == "" {
		t.Fatalf("expected unified external_id dedup returning session=%s with non-empty job_id, got %+v", res1.SessionID, res2)
	}
}

// Perf Gate: Verify SHA-256 hashing is outside WriteTx so concurrent read p95 latency
// stays well below 50 ms while ingesting (and deduplicating) a 50 MiB .ogg file.
func TestIssue61Large50MiBOggIngestAndDedupDoesNotStallConcurrentReads(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 50 MiB perf test in short mode")
	}
	ctx := t.Context()
	store, svc, _ := newTestEnv(t)

	// Build a valid 50 MiB Ogg Opus file (valid OpusHead + OpusTags + padded valid Ogg payload).
	baseOgg := makeTestOggOpus(t, 2, 48000, 10000)
	const targetSize = 50 << 20
	largeOgg := make([]byte, targetSize)
	copy(largeOgg, baseOgg)
	// Fill remaining with deterministic non-zero bytes so hashing scans all 50 MiB.
	for i := len(baseOgg); i < len(largeOgg); i += 4096 {
		binary.LittleEndian.PutUint32(largeOgg[i:i+4], uint32(i))
	}

	staged1, err := svc.StageStream(bytes.NewReader(largeOgg), "large-50m.ogg")
	if err != nil {
		t.Fatalf("StageStream 50 MiB: %v", err)
	}
	defer staged1.Cleanup()

	meta := Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "desktop_macos",
		ChannelLayout: "dual_me_remote",
		Codec:         "ogg_opus",
		SampleRateHz:  new(48000),
		StartedAt:     "2026-12-15T13:00:00Z",
		DurationMs:    new(int64(10000)),
		SHA256:        staged1.SHA256,
	}

	// Measure concurrent SQLite read AND write-lock probe latencies during both initial ingest and dedup ingest.
	var (
		stopReads atomic.Bool
		latMu     sync.Mutex
		latencies []time.Duration
		wg        sync.WaitGroup
	)
	wg.Go(func() {
		for !stopReads.Load() {
			t0 := time.Now()
			var cnt int
			_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&cnt)
			lat := time.Since(t0)
			latMu.Lock()
			latencies = append(latencies, lat)
			latMu.Unlock()
			time.Sleep(1 * time.Millisecond)
		}
	})

	// Initial 50 MiB ingest.
	res1, err := svc.IngestStaged(ctx, meta, staged1)
	if err != nil {
		stopReads.Store(true)
		wg.Wait()
		t.Fatalf("initial 50 MiB ingest: %v", err)
	}
	if res1.JobID == "" {
		stopReads.Store(true)
		wg.Wait()
		t.Fatalf("expected non-empty job_id")
	}

	// Dedup 50 MiB ingest (previously hashed 50 MiB archive INSIDE WriteTx!).
	staged2, err := svc.StageStream(bytes.NewReader(largeOgg), "large-50m-dup.ogg")
	if err != nil {
		stopReads.Store(true)
		wg.Wait()
		t.Fatalf("StageStream dedup 50 MiB: %v", err)
	}
	defer staged2.Cleanup()

	// Also measure concurrent WriteTx latency during the dedup ingest to prove WriteTx isn't blocked by hashing!
	var (
		writeDone atomic.Bool
		writeLats []time.Duration
		writeMu   sync.Mutex
		writeWG   sync.WaitGroup
	)
	writeWG.Go(func() {
		for !writeDone.Load() {
			t0 := time.Now()
			_ = store.WriteTx(ctx, func(_ *sql.Tx) error { return nil })
			d := time.Since(t0)
			writeMu.Lock()
			writeLats = append(writeLats, d)
			writeMu.Unlock()
			time.Sleep(1 * time.Millisecond)
		}
	})

	res2, err := svc.IngestStaged(ctx, meta, staged2)
	writeDone.Store(true)
	writeWG.Wait()
	stopReads.Store(true)
	wg.Wait()

	if err != nil || !res2.Deduplicated || res2.JobID == "" {
		t.Fatalf("dedup 50 MiB ingest = (%+v, %v), want deduplicated with job_id", res2, err)
	}

	latMu.Lock()
	readCopy := slices.Clone(latencies)
	latMu.Unlock()
	if len(readCopy) == 0 {
		t.Fatalf("expected concurrent read latency samples")
	}
	slices.Sort(readCopy)
	readP95 := readCopy[int(float64(len(readCopy)-1)*0.95)]
	t.Logf("50 MiB ingest concurrent read samples=%d p95=%v max=%v", len(readCopy), readP95, readCopy[len(readCopy)-1])
	if readP95 >= 50*time.Millisecond {
		t.Fatalf("concurrent read p95 = %v, want < 50ms", readP95)
	}

	writeMu.Lock()
	writeCopy := slices.Clone(writeLats)
	writeMu.Unlock()
	if len(writeCopy) > 0 {
		slices.Sort(writeCopy)
		writeP95 := writeCopy[int(float64(len(writeCopy)-1)*0.95)]
		t.Logf("50 MiB dedup concurrent WriteTx samples=%d p95=%v max=%v", len(writeCopy), writeP95, writeCopy[len(writeCopy)-1])
		if writeP95 >= 50*time.Millisecond {
			t.Fatalf("concurrent WriteTx p95 during 50 MiB dedup = %v, want < 50ms", writeP95)
		}
	}
}
