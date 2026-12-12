package ingest

import (
	"bytes"
	"context"
	"encoding/binary"
	json "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func makeUnfinalizedWAV(channels uint16, sampleRate uint32, durationMs int, seed byte) []byte {
	wav := makeTestWAV(channels, sampleRate, durationMs, seed)
	// Simulate streaming / power-loss WAV with 0xFFFFFFFF in RIFF and data chunk sizes.
	binary.LittleEndian.PutUint32(wav[4:8], 0xFFFFFFFF)
	binary.LittleEndian.PutUint32(wav[40:44], 0xFFFFFFFF)
	return wav
}

// Finding 1: Canceled request must not delete a concurrent retry's committed archive file.
func TestCanceledIngestDoesNotDeleteRetryArchive(t *testing.T) {
	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)

	wav := makeTestWAV(1, 16000, 1000, 0x61)
	hash := sha256Hex(wav)
	meta := Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "desktop_macos",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     "2026-12-12T08:00:00Z",
		DurationMs:    new(int64(1000)),
		SHA256:        hash,
	}

	enteredNow := make(chan struct{})
	releaseA := make(chan struct{})
	var paused atomic.Bool
	svc.now = func() time.Time {
		if paused.CompareAndSwap(false, true) {
			close(enteredNow)
			<-releaseA
		}
		return time.Date(2026, 12, 12, 8, 0, 1, 0, time.UTC)
	}

	ctxA, cancelA := context.WithCancel(ctx)
	errACh := make(chan error, 1)
	go func() {
		_, err := svc.IngestStream(ctxA, meta, "meeting.wav", bytes.NewReader(wav))
		errACh <- err
	}()

	<-enteredNow
	cancelA()

	// Retry B runs while A is paused and canceled; B must commit cleanly.
	resB, err := svc.IngestStream(ctx, meta, "meeting.wav", bytes.NewReader(wav))
	if err != nil {
		t.Fatalf("retry B failed: %v", err)
	}
	if resB.Deduplicated {
		t.Fatalf("expected retry B to create asset, got deduplicated")
	}

	close(releaseA)
	if errA := <-errACh; errA == nil {
		t.Fatalf("expected canceled A to fail")
	}

	archivePath := filepath.Join(dataDir, "archive", "2026", "12", hash+".wav")
	got, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatalf("archive missing after canceled A resumed: %v", err)
	}
	if !bytes.Equal(got, wav) {
		t.Fatalf("archive contents corrupted")
	}

	// Third upload C should deduplicate and still leave archive intact.
	resC, err := svc.IngestStream(ctx, meta, "meeting.wav", bytes.NewReader(wav))
	if err != nil {
		t.Fatalf("retry C failed: %v", err)
	}
	if !resC.Deduplicated || resC.JobID != resB.JobID {
		t.Fatalf("unexpected retry C result: %+v (want job %s)", resC, resB.JobID)
	}
	var assets int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets`).Scan(&assets); err != nil {
		t.Fatalf("count assets: %v", err)
	}
	if assets != 1 {
		t.Fatalf("assets = %d, want 1", assets)
	}
}

// Finding 2: Dedup heals missing/corrupt archive file; corrupt orphan on disk is replaced.
func TestDedupHealsMissingArchiveAndReplacesCorruptOrphan(t *testing.T) {
	ctx := t.Context()
	_, svc, dataDir := newTestEnv(t)

	// Sub-case 1: Missing archive file healed on deduplicated re-upload.
	wav1 := makeTestWAV(1, 8000, 1000, 0x62)
	hash1 := sha256Hex(wav1)
	meta1 := Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "phone_memo",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     "2026-12-12T08:10:00Z",
		DurationMs:    new(int64(1000)),
		SHA256:        hash1,
	}
	if _, err := svc.IngestStream(ctx, meta1, "m1.wav", bytes.NewReader(wav1)); err != nil {
		t.Fatalf("initial ingest failed: %v", err)
	}
	archive1 := filepath.Join(dataDir, "archive", "2026", "12", hash1+".wav")
	if err := os.Remove(archive1); err != nil {
		t.Fatalf("remove archive to simulate loss: %v", err)
	}
	res1, err := svc.IngestStream(ctx, meta1, "m1.wav", bytes.NewReader(wav1))
	if err != nil {
		t.Fatalf("healing re-upload failed: %v", err)
	}
	if !res1.Deduplicated {
		t.Fatalf("expected deduplicated=true on healing re-upload")
	}
	healed, err := os.ReadFile(archive1)
	if err != nil {
		t.Fatalf("healed archive missing: %v", err)
	}
	if !bytes.Equal(healed, wav1) {
		t.Fatalf("healed archive content mismatch")
	}

	// Sub-case 2: Pre-existing truncated 44-byte orphan on disk is atomically replaced.
	wav2 := makeTestWAV(1, 8000, 1000, 0x63)
	hash2 := sha256Hex(wav2)
	archive2 := filepath.Join(dataDir, "archive", "2026", "12", hash2+".wav")
	if err := os.MkdirAll(filepath.Dir(archive2), 0o755); err != nil {
		t.Fatalf("mkdir archive2: %v", err)
	}
	if err := os.WriteFile(archive2, wav2[:44], 0o644); err != nil {
		t.Fatalf("write corrupt orphan: %v", err)
	}
	meta2 := Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "phone_memo",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     "2026-12-12T08:20:00Z",
		DurationMs:    new(int64(1000)),
		SHA256:        hash2,
	}
	if _, err := svc.IngestStream(ctx, meta2, "m2.wav", bytes.NewReader(wav2)); err != nil {
		t.Fatalf("ingest over corrupt orphan failed: %v", err)
	}
	got2, err := os.ReadFile(archive2)
	if err != nil {
		t.Fatalf("read archive2: %v", err)
	}
	if !bytes.Equal(got2, wav2) {
		t.Fatalf("corrupt orphan was not replaced: got %d bytes, want %d", len(got2), len(wav2))
	}
}

// Finding 3: NewService sweeps stale upload-*.tmp files on startup.
func TestNewServiceSweepsStaleUploadTemps(t *testing.T) {
	store, _, dataDir := newTestEnv(t)
	archiveDir := filepath.Join(dataDir, "archive")
	tmpDir := filepath.Join(archiveDir, ".tmp")
	stalePath := filepath.Join(tmpDir, "upload-stale123.tmp")
	if err := os.WriteFile(stalePath, []byte("partial"), 0o644); err != nil {
		t.Fatalf("write stale temp: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := NewService(store, archiveDir, logger); err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if _, err := os.Stat(stalePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale upload temp to be swept, stat err = %v", err)
	}
}

// Finding 4: Explicit meta.Codec determines archived extension even if filename disagrees.
func TestCodecPrecedenceOverFilenameExtension(t *testing.T) {
	ctx := t.Context()
	store, svc, _ := newTestEnv(t)

	payload := []byte("OggS-fake-opus-payload")
	hash := sha256Hex(payload)
	res, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "desktop_macos",
		ChannelLayout: "dual_me_remote",
		Codec:         "opus",
		StartedAt:     "2026-12-12T08:30:00Z",
		DurationMs:    new(int64(1000)),
		SHA256:        hash,
	}, "wrong.wav", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("ingest failed: %v", err)
	}

	var codec, storagePath string
	if err := store.Reader().QueryRowContext(ctx, `SELECT codec, storage_path FROM audio_assets WHERE id = ?`, res.AssetID).Scan(&codec, &storagePath); err != nil {
		t.Fatalf("query asset: %v", err)
	}
	if codec != "opus" || !strings.HasSuffix(storagePath, ".opus") {
		t.Fatalf("codec=%q storage_path=%q, want opus and .opus suffix", codec, storagePath)
	}
}

// Finding 5: MonoThenDual removes queued backup job and resolves backup dedup to active dual job.
func TestMonoThenDualPrunesDemotedBackupJob(t *testing.T) {
	ctx := t.Context()
	store, svc, _ := newTestEnv(t)

	monoWAV := makeTestWAV(1, 16000, 10000, 0x71)
	dualWAV := makeTestWAV(2, 48000, 10000, 0x72)

	monoMeta := Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "phone_memo",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     "2026-12-12T10:00:00Z",
		EndedAt:       "2026-12-12T10:15:00Z",
		DurationMs:    new(int64(900000)),
		SHA256:        sha256Hex(monoWAV),
	}
	if _, err := svc.IngestStream(ctx, monoMeta, "memo.wav", bytes.NewReader(monoWAV)); err != nil {
		t.Fatalf("ingest mono: %v", err)
	}

	dualRes, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "desktop_macos",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     "2026-12-12T10:01:00Z",
		EndedAt:       "2026-12-12T10:14:00Z",
		DurationMs:    new(int64(780000)),
		SHA256:        sha256Hex(dualWAV),
	}, "desktop.wav", bytes.NewReader(dualWAV))
	if err != nil {
		t.Fatalf("ingest dual: %v", err)
	}

	var queuedTotal, queuedBackup int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE session_id = ? AND status = 'queued'`, dualRes.SessionID).Scan(&queuedTotal); err != nil {
		t.Fatalf("count queued jobs: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM jobs j JOIN audio_assets a ON a.id = j.asset_id
		WHERE j.session_id = ? AND j.status = 'queued' AND a.role = 'backup'
	`, dualRes.SessionID).Scan(&queuedBackup); err != nil {
		t.Fatalf("count backup queued jobs: %v", err)
	}
	if queuedTotal != 1 || queuedBackup != 0 {
		t.Fatalf("queuedTotal=%d queuedBackup=%d, want 1 and 0", queuedTotal, queuedBackup)
	}

	// Re-uploading the demoted mono backup must resolve to the active dual primary job.
	repeatRes, err := svc.IngestStream(ctx, monoMeta, "memo.wav", bytes.NewReader(monoWAV))
	if err != nil {
		t.Fatalf("repeat mono failed: %v", err)
	}
	if !repeatRes.Deduplicated || repeatRes.Role != "backup" || repeatRes.JobID != dualRes.JobID {
		t.Fatalf("repeat mono = %+v, want role=backup job_id=%s", repeatRes, dualRes.JobID)
	}
}

// Finding 6: Two disjoint desktop dual recordings under one long external recording both stay primary with distinct jobs.
func TestTwoDisjointDesktopDualsUnderOneExternalRecording(t *testing.T) {
	ctx := t.Context()
	store, svc, _ := newTestEnv(t)

	extWAV := makeTestWAV(1, 8000, 1000, 0x81)
	d1WAV := makeTestWAV(2, 16000, 1000, 0x82)
	d2WAV := makeTestWAV(2, 16000, 1000, 0x83)

	if _, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "phone_memo",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     "2026-12-12T11:00:00Z",
		EndedAt:       "2026-12-12T11:02:00Z",
		DurationMs:    new(int64(120000)),
		SHA256:        sha256Hex(extWAV),
	}, "phone.wav", bytes.NewReader(extWAV)); err != nil {
		t.Fatalf("ingest external: %v", err)
	}

	r1, err := svc.IngestStream(ctx, Meta{
		SchemaVersion:   SchemaVersion,
		SessionClientID: "mac-a",
		SourceType:      "desktop_macos",
		ChannelLayout:   "dual_me_remote",
		Codec:           "wav",
		StartedAt:       "2026-12-12T11:00:00Z",
		EndedAt:         "2026-12-12T11:00:45Z",
		DurationMs:      new(int64(45000)),
		SHA256:          sha256Hex(d1WAV),
	}, "d1.wav", bytes.NewReader(d1WAV))
	if err != nil {
		t.Fatalf("ingest d1: %v", err)
	}

	r2, err := svc.IngestStream(ctx, Meta{
		SchemaVersion:   SchemaVersion,
		SessionClientID: "mac-b",
		SourceType:      "desktop_macos",
		ChannelLayout:   "dual_me_remote",
		Codec:           "wav",
		StartedAt:       "2026-12-12T11:01:10Z",
		EndedAt:         "2026-12-12T11:01:55Z",
		DurationMs:      new(int64(45000)),
		SHA256:          sha256Hex(d2WAV),
	}, "d2.wav", bytes.NewReader(d2WAV))
	if err != nil {
		t.Fatalf("ingest d2: %v", err)
	}

	if r1.Role != "primary" || r2.Role != "primary" {
		t.Fatalf("roles = (%q, %q), want both primary", r1.Role, r2.Role)
	}
	if r2.JobID == "" || r2.JobID == r1.JobID {
		t.Fatalf("expected distinct jobs for disjoint desktop recordings, got r1=%s r2=%s", r1.JobID, r2.JobID)
	}
	var sessions, monoPrimary int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessions)
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets WHERE channel_layout != 'dual_me_remote' AND role = 'primary'`).Scan(&monoPrimary)
	if sessions != 1 || monoPrimary != 0 {
		t.Fatalf("sessions=%d monoPrimary=%d, want 1 and 0", sessions, monoPrimary)
	}
}

// Finding 7: Multi-chunk session_client_id lookup via audio_assets & bridging merge across sessions.
func TestMultiChunkClientIDAndBridgingMerge(t *testing.T) {
	ctx := t.Context()

	t.Run("bridge_two_external_sessions", func(t *testing.T) {
		store, svc, _ := newTestEnv(t)

		ext1 := makeTestWAV(1, 8000, 1000, 0x91)
		ext2 := makeTestWAV(1, 8000, 1000, 0x92)
		desk0 := makeTestWAV(2, 16000, 1000, 0x93)
		desk1 := makeTestWAV(2, 16000, 1000, 0x94)

		if _, err := svc.IngestStream(ctx, Meta{
			SchemaVersion: SchemaVersion, SourceType: "phone_memo", ChannelLayout: "mono_mixed", Codec: "wav",
			StartedAt: "2026-12-12T13:00:00Z", EndedAt: "2026-12-12T13:00:50Z", DurationMs: new(int64(50000)), SHA256: sha256Hex(ext1),
		}, "e1.wav", bytes.NewReader(ext1)); err != nil {
			t.Fatalf("ext1: %v", err)
		}
		if _, err := svc.IngestStream(ctx, Meta{
			SchemaVersion: SchemaVersion, SourceType: "phone_memo", ChannelLayout: "mono_mixed", Codec: "wav",
			StartedAt: "2026-12-12T13:01:02Z", EndedAt: "2026-12-12T13:01:47Z", DurationMs: new(int64(45000)), SHA256: sha256Hex(ext2),
		}, "e2.wav", bytes.NewReader(ext2)); err != nil {
			t.Fatalf("ext2: %v", err)
		}
		if _, err := svc.IngestStream(ctx, Meta{
			SchemaVersion: SchemaVersion, SessionClientID: "mac-1", ChunkIndex: new(0), IsFinalChunk: new(false),
			SourceType: "desktop_macos", ChannelLayout: "dual_me_remote", Codec: "wav",
			StartedAt: "2026-12-12T13:00:00Z", EndedAt: "2026-12-12T13:01:00Z", DurationMs: new(int64(60000)), SHA256: sha256Hex(desk0),
		}, "d0.wav", bytes.NewReader(desk0)); err != nil {
			t.Fatalf("desk0: %v", err)
		}
		if _, err := svc.IngestStream(ctx, Meta{
			SchemaVersion: SchemaVersion, SessionClientID: "mac-1", ChunkIndex: new(1), IsFinalChunk: new(true),
			SourceType: "desktop_macos", ChannelLayout: "dual_me_remote", Codec: "wav",
			StartedAt: "2026-12-12T13:01:00Z", EndedAt: "2026-12-12T13:02:00Z", DurationMs: new(int64(60000)), SHA256: sha256Hex(desk1),
		}, "d1.wav", bytes.NewReader(desk1)); err != nil {
			t.Fatalf("desk1: %v", err)
		}

		var sessions, extPrimary, queuedJobs int
		_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessions)
		_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets WHERE source_type = 'phone_memo' AND role = 'primary'`).Scan(&extPrimary)
		_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE status = 'queued'`).Scan(&queuedJobs)
		if sessions != 1 || extPrimary != 0 || queuedJobs != 2 {
			t.Fatalf("sessions=%d extPrimary=%d queuedJobs=%d, want 1, 0, 2", sessions, extPrimary, queuedJobs)
		}
	})

	t.Run("phone_client_chunks_stay_in_merged_session", func(t *testing.T) {
		for _, phoneFirst := range []bool{true, false} {
			store, svc, _ := newTestEnv(t)
			p0 := makeTestWAV(1, 8000, 1000, 0xa1)
			p1 := makeTestWAV(1, 8000, 1000, 0xa2)
			d0 := makeTestWAV(2, 16000, 1000, 0xa3)

			mP0 := Meta{
				SchemaVersion: SchemaVersion, SessionClientID: "phone-1", ChunkIndex: new(0), IsFinalChunk: new(false),
				SourceType: "phone_memo", ChannelLayout: "mono_mixed", Codec: "wav",
				StartedAt: "2026-12-12T14:00:00Z", EndedAt: "2026-12-12T14:01:00Z", DurationMs: new(int64(60000)), SHA256: sha256Hex(p0),
			}
			mD0 := Meta{
				SchemaVersion: SchemaVersion, SessionClientID: "mac-2", ChunkIndex: new(0), IsFinalChunk: new(true),
				SourceType: "desktop_macos", ChannelLayout: "dual_me_remote", Codec: "wav",
				StartedAt: "2026-12-12T14:00:00Z", EndedAt: "2026-12-12T14:00:50Z", DurationMs: new(int64(50000)), SHA256: sha256Hex(d0),
			}
			mP1 := Meta{
				SchemaVersion: SchemaVersion, SessionClientID: "phone-1", ChunkIndex: new(1), IsFinalChunk: new(true),
				SourceType: "phone_memo", ChannelLayout: "mono_mixed", Codec: "wav",
				StartedAt: "2026-12-12T14:01:00Z", EndedAt: "2026-12-12T14:02:00Z", DurationMs: new(int64(60000)), SHA256: sha256Hex(p1),
			}

			if phoneFirst {
				if _, err := svc.IngestStream(ctx, mP0, "p0.wav", bytes.NewReader(p0)); err != nil {
					t.Fatalf("p0: %v", err)
				}
				if _, err := svc.IngestStream(ctx, mD0, "d0.wav", bytes.NewReader(d0)); err != nil {
					t.Fatalf("d0: %v", err)
				}
			} else {
				if _, err := svc.IngestStream(ctx, mD0, "d0.wav", bytes.NewReader(d0)); err != nil {
					t.Fatalf("d0: %v", err)
				}
				if _, err := svc.IngestStream(ctx, mP0, "p0.wav", bytes.NewReader(p0)); err != nil {
					t.Fatalf("p0: %v", err)
				}
			}
			if _, err := svc.IngestStream(ctx, mP1, "p1.wav", bytes.NewReader(p1)); err != nil {
				t.Fatalf("p1: %v", err)
			}

			var distinctSessions int
			_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(DISTINCT session_id) FROM audio_assets WHERE session_client_id = 'phone-1'`).Scan(&distinctSessions)
			if distinctSessions != 1 {
				t.Fatalf("phoneFirst=%v: phone-1 split across %d sessions, want 1", phoneFirst, distinctSessions)
			}
		}
	})
}

// Finding 8: Unfinalized 0xFFFFFFFF WAV header clamps data size to actual bytes on disk.
func TestProbeUnfinalizedWAVClampsToActualLength(t *testing.T) {
	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)

	// 0.5s 48kHz stereo 16-bit PCM = 96,000 audio bytes + 44 header bytes = 96,044 bytes.
	wav := makeUnfinalizedWAV(2, 48000, 500, 0xb1)
	wavPath := filepath.Join(dataDir, "stream.wav")
	if err := os.WriteFile(wavPath, wav, 0o644); err != nil {
		t.Fatalf("write wav: %v", err)
	}

	probe, err := ProbeAudio(ctx, wavPath)
	if err != nil {
		t.Fatalf("ProbeAudio failed: %v", err)
	}
	if probe.DurationMs != 500 || probe.Channels != 2 || probe.SampleRateHz != 48000 {
		t.Fatalf("unexpected probe: %+v, want 500ms 2ch 48000Hz", probe)
	}

	// Ensure next-day recording does not falsely merge.
	if _, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion, SourceType: "desktop_macos", ChannelLayout: "dual_me_remote", Codec: "wav",
		StartedAt: "2026-12-12T09:00:00Z", SHA256: sha256Hex(wav),
	}, "stream.wav", bytes.NewReader(wav)); err != nil {
		t.Fatalf("ingest unfinalized wav: %v", err)
	}
	later := makeTestWAV(1, 8000, 1000, 0xb2)
	if _, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion, SourceType: "phone_call", ChannelLayout: "mono_mixed", Codec: "wav",
		StartedAt: "2026-12-12T14:00:00Z", DurationMs: new(int64(1000)), SHA256: sha256Hex(later),
	}, "later.wav", bytes.NewReader(later)); err != nil {
		t.Fatalf("ingest later call: %v", err)
	}

	var sessions int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessions)
	if sessions != 2 {
		t.Fatalf("sessions = %d, want 2", sessions)
	}
}

// Findings 9, 10, 11, 12, 13: Inbox watcher security, completeness, claiming, pairing, and timestamps.
func TestWatcherBlocksSymlinksAndFIFOs(t *testing.T) {
	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)

	inboxDir := filepath.Join(dataDir, "inbox")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	watcher, err := NewWatcher(inboxDir, 50*time.Millisecond, svc, logger)
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}

	// 1. Symlink pointing outside inboxDir must be ignored.
	outsideFile := filepath.Join(t.TempDir(), "secret.wav")
	if err := os.WriteFile(outsideFile, makeTestWAV(1, 8000, 1000, 0xc1), 0o644); err != nil {
		t.Fatalf("write outside fixture: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(inboxDir, "leak.wav")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	// 2. Audio with FIFO sidecar must not hang and must allow subsequent regular audio.
	fifoAudio := filepath.Join(inboxDir, "a-fifo.wav")
	if err := os.WriteFile(fifoAudio, makeTestWAV(1, 8000, 1000, 0xc2), 0o644); err != nil {
		t.Fatalf("write fifo audio: %v", err)
	}
	fifoSidecar := filepath.Join(inboxDir, "a-fifo.wav.meta.json")
	if err := syscall.Mkfifo(fifoSidecar, 0o644); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	// 3. Regular audio file after the FIFO entry must still be ingested.
	normalWAV := makeTestWAV(1, 8000, 1000, 0xc3)
	if err := os.WriteFile(filepath.Join(inboxDir, "z-normal.wav"), normalWAV, 0o644); err != nil {
		t.Fatalf("write normal wav: %v", err)
	}

	watcher.PollOnce(ctx)
	watcher.PollOnce(ctx)

	var assets int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets`).Scan(&assets)
	if assets != 1 {
		t.Fatalf("assets = %d, want 1 (only z-normal.wav)", assets)
	}
	var gotSHA string
	_ = store.Reader().QueryRowContext(ctx, `SELECT sha256 FROM audio_assets LIMIT 1`).Scan(&gotSHA)
	if gotSHA != sha256Hex(normalWAV) {
		t.Fatalf("ingested wrong sha256: got %s, want %s", gotSHA, sha256Hex(normalWAV))
	}
}

func TestWatcherWaitsForPausedWAVWriter(t *testing.T) {
	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)

	inboxDir := filepath.Join(dataDir, "inbox")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	watcher, err := NewWatcher(inboxDir, 50*time.Millisecond, svc, logger)
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}

	fullWAV := makeTestWAV(1, 8000, 1000, 0xd1) // 16,044 bytes
	wavPath := filepath.Join(inboxDir, "paused.wav")
	f, err := os.Create(wavPath)
	if err != nil {
		t.Fatalf("create paused.wav: %v", err)
	}
	defer f.Close()
	if _, err := f.Write(fullWAV[:844]); err != nil {
		t.Fatalf("write prefix: %v", err)
	}

	// Poll 4 times while writer is paused: must NOT ingest partial WAV.
	for range 4 {
		watcher.PollOnce(ctx)
	}
	var assets int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets`).Scan(&assets)
	if assets != 0 {
		t.Fatalf("partial WAV was ingested prematurely: assets=%d", assets)
	}

	// Complete writing the remaining bytes.
	if _, err := f.Write(fullWAV[844:]); err != nil {
		t.Fatalf("write remainder: %v", err)
	}
	_ = f.Close()

	watcher.PollOnce(ctx)
	watcher.PollOnce(ctx)

	var byteSize int64
	var sha string
	if err := store.Reader().QueryRowContext(ctx, `SELECT byte_size, sha256 FROM audio_assets`).Scan(&byteSize, &sha); err != nil {
		t.Fatalf("query completed WAV asset: %v", err)
	}
	if byteSize != int64(len(fullWAV)) || sha != sha256Hex(fullWAV) {
		t.Fatalf("byteSize=%d sha=%s, want %d %s", byteSize, sha, len(fullWAV), sha256Hex(fullWAV))
	}
}

func TestWatcherSamePathReplacementRacePreservesSecondFile(t *testing.T) {
	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)

	inboxDir := filepath.Join(dataDir, "inbox")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	watcher, err := NewWatcher(inboxDir, 50*time.Millisecond, svc, logger)
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}

	wavA := makeTestWAV(1, 8000, 1000, 0xe1)
	wavB := makeTestWAV(1, 8000, 1000, 0xe2)
	targetPath := filepath.Join(inboxDir, "sync.wav")
	if err := os.WriteFile(targetPath, wavA, 0o644); err != nil {
		t.Fatalf("write A: %v", err)
	}

	watcher.PollOnce(ctx)

	// Hold SQLite write lock so watcher claims A and pauses waiting for WriteTx.
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin lock tx: %v", err)
	}
	var pollWG sync.WaitGroup
	pollWG.Go(func() {
		watcher.PollOnce(ctx)
	})

	// Wait until watcher has claimed sync.wav into .processing/, then rename B onto sync.wav.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(targetPath); errors.Is(err, os.ErrNotExist) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	tmpB := filepath.Join(t.TempDir(), "b.wav")
	if err := os.WriteFile(tmpB, wavB, 0o644); err != nil {
		t.Fatalf("write tmpB: %v", err)
	}
	if err := os.Rename(tmpB, targetPath); err != nil {
		t.Fatalf("rename B onto sync.wav: %v", err)
	}
	_ = tx.Rollback()
	pollWG.Wait()

	// Next polls must discover and ingest B as well.
	watcher.PollOnce(ctx)
	watcher.PollOnce(ctx)

	var countA, countB int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets WHERE sha256 = ?`, sha256Hex(wavA)).Scan(&countA)
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets WHERE sha256 = ?`, sha256Hex(wavB)).Scan(&countB)
	if countA != 1 || countB != 1 {
		t.Fatalf("countA=%d countB=%d, want 1 and 1", countA, countB)
	}
}

func TestWatcherPairedMovesLongNamesRepeatNamesAndNoSidecarTheft(t *testing.T) {
	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)

	inboxDir := filepath.Join(dataDir, "inbox")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	watcher, err := NewWatcher(inboxDir, 50*time.Millisecond, svc, logger)
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}

	// 1. Long 240-char filename with wrong SHA sidecar + existing collision in .failed/.
	longStem := strings.Repeat("a", 236)
	longName := longStem + ".wav"
	if err := os.WriteFile(filepath.Join(inboxDir, ".failed", longName), []byte{}, 0o644); err != nil {
		t.Fatalf("seed failed collision: %v", err)
	}
	badWAV := makeTestWAV(1, 8000, 1000, 0xf1)
	if err := os.WriteFile(filepath.Join(inboxDir, longName), badWAV, 0o644); err != nil {
		t.Fatalf("write long wav: %v", err)
	}
	wrongMeta, _ := json.Marshal(Meta{
		SchemaVersion: SchemaVersion, SourceType: "desktop_macos", ChannelLayout: "dual_me_remote", Codec: "wav",
		StartedAt: "2026-12-12T15:00:00Z", SHA256: sha256Hex([]byte("wrong")),
	})
	if err := os.WriteFile(filepath.Join(inboxDir, longName+".meta.json"), wrongMeta, 0o644); err != nil {
		t.Fatalf("write long sidecar: %v", err)
	}
	watcher.PollOnce(ctx)
	watcher.PollOnce(ctx)
	watcher.PollOnce(ctx)
	watcher.PollOnce(ctx)

	var badCount int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets WHERE sha256 = ?`, sha256Hex(badWAV)).Scan(&badCount)
	if badCount != 0 {
		t.Fatalf("rejected long-named WAV was re-ingested: count=%d", badCount)
	}
	if _, err := os.Stat(filepath.Join(inboxDir, longName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected long-named WAV moved out of inbox, err=%v", err)
	}

	// 2. Repeated drops of identical filename + sidecar remain discoverable in .processed/.
	for i, seed := range []byte{0xf2, 0xf3} {
		wav := makeTestWAV(1, 8000, 1000, seed)
		sc, _ := json.Marshal(Meta{
			SchemaVersion: SchemaVersion, SourceType: "desktop_macos", ChannelLayout: "dual_me_remote", Codec: "wav",
			StartedAt: time.Date(2026, 12, 12, 16, i, 0, 0, time.UTC).Format(time.RFC3339),
			DurationMs: new(int64(1000)), SHA256: sha256Hex(wav),
		})
		if err := os.WriteFile(filepath.Join(inboxDir, "repeat.wav"), wav, 0o644); err != nil {
			t.Fatalf("write repeat %d: %v", i, err)
		}
		if err := os.WriteFile(filepath.Join(inboxDir, "repeat.meta.json"), sc, 0o644); err != nil {
			t.Fatalf("write repeat sidecar %d: %v", i, err)
		}
		watcher.PollOnce(ctx)
		watcher.PollOnce(ctx)
	}
	processedEntries, err := os.ReadDir(filepath.Join(inboxDir, ".processed"))
	if err != nil {
		t.Fatalf("readdir .processed: %v", err)
	}
	var repeatWAVs, discoverable int
	for _, e := range processedEntries {
		if strings.HasPrefix(e.Name(), "repeat") && strings.HasSuffix(e.Name(), ".wav") {
			repeatWAVs++
			if findSidecarMeta(filepath.Join(inboxDir, ".processed", e.Name())) != "" {
				discoverable++
			}
		}
	}
	if repeatWAVs != 2 || discoverable != 2 {
		t.Fatalf("repeatWAVs=%d discoverable=%d, want 2 and 2", repeatWAVs, discoverable)
	}

	// 3. Sibling sync.flac must not steal sync.meta.json belonging to sync.wav.
	syncWAV := makeTestWAV(2, 16000, 1000, 0xf4)
	syncFLAC := []byte("fLaC-sibling-audio-bytes")
	syncMeta, _ := json.Marshal(Meta{
		SchemaVersion: SchemaVersion, SourceType: "desktop_macos", SourceApp: "feishu",
		ChannelLayout: "dual_me_remote", Codec: "wav", TitleHint: "Important Feishu Review",
		StartedAt: "2026-12-12T17:00:00Z", DurationMs: new(int64(1000)), SHA256: sha256Hex(syncWAV),
	})
	_ = os.WriteFile(filepath.Join(inboxDir, "sync.flac"), syncFLAC, 0o644)
	_ = os.WriteFile(filepath.Join(inboxDir, "sync.wav"), syncWAV, 0o644)
	_ = os.WriteFile(filepath.Join(inboxDir, "sync.meta.json"), syncMeta, 0o644)
	watcher.PollOnce(ctx)
	watcher.PollOnce(ctx)

	var srcType, srcApp, layout, title string
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT a.source_type, a.source_app, a.channel_layout, s.title
		FROM audio_assets a JOIN sessions s ON s.id = a.session_id
		WHERE a.sha256 = ?
	`, sha256Hex(syncWAV)).Scan(&srcType, &srcApp, &layout, &title); err != nil {
		t.Fatalf("query sync.wav asset: %v", err)
	}
	if srcType != "desktop_macos" || srcApp != "feishu" || layout != "dual_me_remote" || title != "Important Feishu Review" {
		t.Fatalf("sync.wav metadata lost: (%q, %q, %q, %q)", srcType, srcApp, layout, title)
	}
}

func TestWatcherAutoMetaTimestampsModTimeAsEndAndSubsecondPrecision(t *testing.T) {
	ctx := t.Context()

	t.Run("mtime_as_ended_at_merges_with_desktop", func(t *testing.T) {
		store, svc, dataDir := newTestEnv(t)
		inboxDir := filepath.Join(dataDir, "inbox")
		watcher, err := NewWatcher(inboxDir, 50*time.Millisecond, svc, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("NewWatcher: %v", err)
		}

		deskWAV := makeTestWAV(2, 16000, 10000, 0x12)
		if _, err := svc.IngestStream(ctx, Meta{
			SchemaVersion: SchemaVersion, SourceType: "desktop_macos", ChannelLayout: "dual_me_remote", Codec: "wav",
			StartedAt: "2026-12-12T09:00:00Z", EndedAt: "2026-12-12T09:00:10Z", DurationMs: new(int64(10000)), SHA256: sha256Hex(deskWAV),
		}, "desk.wav", bytes.NewReader(deskWAV)); err != nil {
			t.Fatalf("ingest desktop: %v", err)
		}

		extWAV := makeTestWAV(1, 8000, 10000, 0x13)
		extPath := filepath.Join(inboxDir, "ext.wav")
		if err := os.WriteFile(extPath, extWAV, 0o644); err != nil {
			t.Fatalf("write ext.wav: %v", err)
		}
		endTS := time.Date(2026, 12, 12, 9, 0, 10, 0, time.UTC)
		if err := os.Chtimes(extPath, endTS, endTS); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
		watcher.PollOnce(ctx)
		watcher.PollOnce(ctx)

		var sessions int
		var extRole string
		_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessions)
		_ = store.Reader().QueryRowContext(ctx, `SELECT role FROM audio_assets WHERE sha256 = ?`, sha256Hex(extWAV)).Scan(&extRole)
		if sessions != 1 || extRole != "backup" {
			t.Fatalf("sessions=%d extRole=%q, want 1 and backup", sessions, extRole)
		}
	})

	t.Run("subsecond_mtime_keeps_disjoint_recordings_separate", func(t *testing.T) {
		store, svc, dataDir := newTestEnv(t)
		inboxDir := filepath.Join(dataDir, "inbox")
		watcher, err := NewWatcher(inboxDir, 50*time.Millisecond, svc, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("NewWatcher: %v", err)
		}

		base := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		w1 := makeTestWAV(1, 8000, 100, 0x14)
		w2 := makeTestWAV(1, 8000, 100, 0x15)
		p1 := filepath.Join(inboxDir, "clip1.wav")
		p2 := filepath.Join(inboxDir, "clip2.wav")
		_ = os.WriteFile(p1, w1, 0o644)
		_ = os.WriteFile(p2, w2, 0o644)
		_ = os.Chtimes(p1, base.Add(100*time.Millisecond), base.Add(100*time.Millisecond))
		_ = os.Chtimes(p2, base.Add(400*time.Millisecond), base.Add(400*time.Millisecond))

		watcher.PollOnce(ctx)
		watcher.PollOnce(ctx)

		var sessions, jobs int
		_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessions)
		_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs`).Scan(&jobs)
		if sessions != 2 || jobs != 2 {
			t.Fatalf("sessions=%d jobs=%d, want 2 and 2", sessions, jobs)
		}
	})
}

// Findings 14, 15, 16, 17: Strict meta validation, overflow guard, duration_ms==0 probe, schema integers.
func TestStrictMetaValidationOverflowAndZeroDurationProbe(t *testing.T) {
	ctx := t.Context()
	store, svc, _ := newTestEnv(t)

	validHash := sha256Hex([]byte("x"))

	// Reject explicit empty codec/ended_at, non-RFC3339 timestamps, overflow duration_ms, fractional ints.
	invalidCases := []string{
		`{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","codec":"","started_at":"2026-12-12T10:00:00Z","sha256":"` + validHash + `"}`,
		`{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","ended_at":"","started_at":"2026-12-12T10:00:00Z","sha256":"` + validHash + `"}`,
		`{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","started_at":"2026-12-12T1:00:00Z","sha256":"` + validHash + `"}`,
		`{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","started_at":"2026-12-12T10:00:00+24:00","sha256":"` + validHash + `"}`,
		`{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","started_at":"2026-12-12T10:00:00+01:60","sha256":"` + validHash + `"}`,
		`{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","started_at":"2026-12-12T10:00:00,123Z","sha256":"` + validHash + `"}`,
		`{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","duration_ms":9223372036855,"started_at":"2026-12-12T10:00:00Z","sha256":"` + validHash + `"}`,
		`{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","sample_rate_hz":8000.5,"started_at":"2026-12-12T10:00:00Z","sha256":"` + validHash + `"}`,
	}
	for i, raw := range invalidCases {
		if _, err := ParseAndValidateMeta([]byte(raw)); err == nil {
			t.Fatalf("case %d (%s): expected error, got nil", i, raw)
		}
	}

	// Accept JSON Schema integral numbers (8000.0, 8e3, 0.0, 1e3).
	validNumJSON := `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","chunk_index":0.0,"sample_rate_hz":8e3,"duration_ms":1.5e3,"started_at":"2026-12-12T10:00:00Z","sha256":"` + validHash + `"}`
	m, err := ParseAndValidateMeta([]byte(validNumJSON))
	if err != nil {
		t.Fatalf("expected valid schema integers to pass: %v", err)
	}
	if m.EffectiveSampleRateHz() != 8000 || m.EffectiveDurationMs() != 1500 || m.EffectiveChunkIndex() != 0 {
		t.Fatalf("unexpected decoded ints: sr=%d dur=%d chunk=%d", m.EffectiveSampleRateHz(), m.EffectiveDurationMs(), m.EffectiveChunkIndex())
	}

	// duration_ms == 0 with omitted ended_at must populate probed duration and merge overlapping desktop recording.
	phoneWAV := makeTestWAV(1, 8000, 60000, 0x25)
	if _, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion, SourceType: "phone_memo", ChannelLayout: "mono_mixed", Codec: "wav",
		StartedAt: "2026-12-12T16:00:00Z", DurationMs: new(int64(0)), SHA256: sha256Hex(phoneWAV),
	}, "phone.wav", bytes.NewReader(phoneWAV)); err != nil {
		t.Fatalf("ingest phone zero duration: %v", err)
	}
	deskWAV := makeTestWAV(2, 16000, 20000, 0x26)
	if _, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion, SourceType: "desktop_macos", ChannelLayout: "dual_me_remote", Codec: "wav",
		StartedAt: "2026-12-12T16:00:05Z", DurationMs: new(int64(20000)), SHA256: sha256Hex(deskWAV),
	}, "desk.wav", bytes.NewReader(deskWAV)); err != nil {
		t.Fatalf("ingest desktop: %v", err)
	}

	var sessions int
	var storedMs int64
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessions)
	_ = store.Reader().QueryRowContext(ctx, `SELECT duration_ms FROM audio_assets WHERE sha256 = ?`, sha256Hex(phoneWAV)).Scan(&storedMs)
	if sessions != 1 || storedMs != 60000 {
		t.Fatalf("sessions=%d storedMs=%d, want 1 and 60000", sessions, storedMs)
	}
}
