package ingest

import (
	"bytes"
	"context"
	"encoding/binary"
	json "encoding/json/v2"
	"errors"
	"fmt"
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

func findSidecarMeta(audioPath string) string {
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

func makeUnfinalizedWAV(channels uint16, sampleRate uint32, durationMs int, seed byte) []byte {
	wav := makeTestWAV(channels, sampleRate, durationMs, seed)
	binary.LittleEndian.PutUint32(wav[4:8], 0xFFFFFFFF)
	binary.LittleEndian.PutUint32(wav[40:44], 0xFFFFFFFF)
	return wav
}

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

func TestDedupHealsMissingArchiveAndReplacesCorruptOrphan(t *testing.T) {
	ctx := t.Context()
	_, svc, dataDir := newTestEnv(t)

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

func TestSweepStaleTempFilesRespectsLiveProcesses(t *testing.T) {
	store, _, dataDir := newTestEnv(t)
	archiveDir := filepath.Join(dataDir, "archive")
	tmpDir := filepath.Join(archiveDir, ".tmp")

	liveSelfPath := filepath.Join(tmpDir, fmt.Sprintf("upload-pid%d-live.tmp", os.Getpid()))
	deadPIDPath := filepath.Join(tmpDir, "upload-pid99999999-dead.tmp")
	oldLegacyPath := filepath.Join(tmpDir, "upload-stale123.tmp")
	freshLegacyPath := filepath.Join(tmpDir, "upload-fresh123.tmp")

	for _, p := range []string{liveSelfPath, deadPIDPath, oldLegacyPath, freshLegacyPath} {
		if err := os.WriteFile(p, []byte("partial"), 0o644); err != nil {
			t.Fatalf("write temp %s: %v", p, err)
		}
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(oldLegacyPath, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes old legacy temp: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc, err := NewService(store, archiveDir, logger)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	for _, p := range []string{liveSelfPath, deadPIDPath, oldLegacyPath, freshLegacyPath} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("NewService unexpectedly removed %s: %v", filepath.Base(p), err)
		}
	}

	svc.SweepStaleTempFiles()
	if _, err := os.Stat(deadPIDPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected dead-PID temp to be swept, stat err = %v", err)
	}
	if _, err := os.Stat(oldLegacyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected aged legacy temp to be swept, stat err = %v", err)
	}
	if _, err := os.Stat(liveSelfPath); err != nil {
		t.Fatalf("expected live-PID temp to survive sweep, stat err = %v", err)
	}
	if _, err := os.Stat(freshLegacyPath); err != nil {
		t.Fatalf("expected fresh legacy temp to survive sweep, stat err = %v", err)
	}
}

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

	repeatRes, err := svc.IngestStream(ctx, monoMeta, "memo.wav", bytes.NewReader(monoWAV))
	if err != nil {
		t.Fatalf("repeat mono failed: %v", err)
	}
	if !repeatRes.Deduplicated || repeatRes.Role != "backup" || repeatRes.JobID != dualRes.JobID {
		t.Fatalf("repeat mono = %+v, want role=backup job_id=%s", repeatRes, dualRes.JobID)
	}
}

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

func TestProbeUnfinalizedWAVClampsToActualLength(t *testing.T) {
	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)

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

func TestWatcherBlocksSymlinksAndFIFOs(t *testing.T) {
	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)

	inboxDir := filepath.Join(dataDir, "inbox")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	watcher, err := NewWatcher(inboxDir, 50*time.Millisecond, svc, logger)
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}

	outsideFile := filepath.Join(t.TempDir(), "secret.wav")
	if err := os.WriteFile(outsideFile, makeTestWAV(1, 8000, 1000, 0xc1), 0o644); err != nil {
		t.Fatalf("write outside fixture: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(inboxDir, "leak.wav")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	fifoAudio := filepath.Join(inboxDir, "a-fifo.wav")
	if err := os.WriteFile(fifoAudio, makeTestWAV(1, 8000, 1000, 0xc2), 0o644); err != nil {
		t.Fatalf("write fifo audio: %v", err)
	}
	fifoSidecar := filepath.Join(inboxDir, "a-fifo.wav.meta.json")
	if err := syscall.Mkfifo(fifoSidecar, 0o644); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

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

	fullWAV := makeTestWAV(1, 8000, 1000, 0xd1)
	wavPath := filepath.Join(inboxDir, "paused.wav")
	f, err := os.Create(wavPath)
	if err != nil {
		t.Fatalf("create paused.wav: %v", err)
	}
	defer f.Close()
	if _, err := f.Write(fullWAV[:844]); err != nil {
		t.Fatalf("write prefix: %v", err)
	}

	for range 4 {
		watcher.PollOnce(ctx)
	}
	var assets int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets`).Scan(&assets)
	if assets != 0 {
		t.Fatalf("partial WAV was ingested prematurely: assets=%d", assets)
	}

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

	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin lock tx: %v", err)
	}
	var pollWG sync.WaitGroup
	pollWG.Go(func() {
		watcher.PollOnce(ctx)
	})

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

	for i, seed := range []byte{0xf2, 0xf3} {
		wav := makeTestWAV(1, 8000, 1000, seed)
		sc, _ := json.Marshal(Meta{
			SchemaVersion: SchemaVersion, SourceType: "desktop_macos", ChannelLayout: "dual_me_remote", Codec: "wav",
			StartedAt:  time.Date(2026, 12, 12, 16, i, 0, 0, time.UTC).Format(time.RFC3339),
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

func TestStrictMetaValidationOverflowAndZeroDurationProbe(t *testing.T) {
	ctx := t.Context()
	store, svc, _ := newTestEnv(t)

	validHash := sha256Hex([]byte("x"))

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

	validNumJSON := `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","chunk_index":0.0,"sample_rate_hz":8e3,"duration_ms":1.5e3,"started_at":"2026-12-12T10:00:00Z","sha256":"` + validHash + `"}`
	m, err := ParseAndValidateMeta([]byte(validNumJSON))
	if err != nil {
		t.Fatalf("expected valid schema integers to pass: %v", err)
	}
	if m.EffectiveSampleRateHz() != 8000 || m.EffectiveDurationMs() != 1500 || m.EffectiveChunkIndex() != 0 {
		t.Fatalf("unexpected decoded ints: sr=%d dur=%d chunk=%d", m.EffectiveSampleRateHz(), m.EffectiveDurationMs(), m.EffectiveChunkIndex())
	}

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

func TestWatcherSubdirAutoTaggingTimestampPriorityAndSymlinkRejection(t *testing.T) {
	ctx := t.Context()

	t.Run("plaud_and_anker_subdirs_auto_tag_and_filename_timestamp", func(t *testing.T) {
		store, svc, dataDir := newTestEnv(t)
		inboxDir := filepath.Join(dataDir, "inbox")
		watcher, err := NewWatcher(inboxDir, 50*time.Millisecond, svc, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("NewWatcher: %v", err)
		}
		watcher.location = time.UTC

		plaudDir := filepath.Join(inboxDir, "plaud")
		ankerDir := filepath.Join(inboxDir, "anker")
		if err := os.MkdirAll(plaudDir, 0o755); err != nil {
			t.Fatalf("mkdir plaud: %v", err)
		}
		if err := os.MkdirAll(ankerDir, 0o755); err != nil {
			t.Fatalf("mkdir anker: %v", err)
		}

		// Stereo WAV in plaud subdir must be stereo_mixed (never dual_me_remote).
		plaudWAV := makeTestWAV(2, 16000, 3000, 0x31)
		plaudPath := filepath.Join(plaudDir, "Plaud_2026-12-12_08-15-00.wav")
		if err := os.WriteFile(plaudPath, plaudWAV, 0o644); err != nil {
			t.Fatalf("write plaud wav: %v", err)
		}

		// Mono WAV in anker subdir with compact filename timestamp.
		ankerWAV := makeTestWAV(1, 16000, 4000, 0x32)
		ankerPath := filepath.Join(ankerDir, "REC_20261212_103000.wav")
		if err := os.WriteFile(ankerPath, ankerWAV, 0o644); err != nil {
			t.Fatalf("write anker wav: %v", err)
		}

		// Root inbox file remains manual_import with empty device_name.
		rootWAV := makeTestWAV(1, 8000, 2000, 0x33)
		rootPath := filepath.Join(inboxDir, "manual_clip.wav")
		if err := os.WriteFile(rootPath, rootWAV, 0o644); err != nil {
			t.Fatalf("write root wav: %v", err)
		}

		watcher.PollOnce(ctx)
		watcher.PollOnce(ctx)

		type gotAsset struct {
			sourceType string
			deviceName string
			layout     string
			startedAt  string
		}
		fetch := func(hash string) gotAsset {
			t.Helper()
			var g gotAsset
			if err := store.Reader().QueryRowContext(ctx, `
				SELECT source_type, device_name, channel_layout, started_at
				FROM audio_assets
				WHERE sha256 = ?
			`, hash).Scan(&g.sourceType, &g.deviceName, &g.layout, &g.startedAt); err != nil {
				t.Fatalf("query asset %s: %v", hash, err)
			}
			return g
		}

		pGot := fetch(sha256Hex(plaudWAV))
		if pGot.sourceType != "offline_bean" || pGot.deviceName != "plaud" || pGot.layout != "stereo_mixed" {
			t.Fatalf("unexpected plaud asset: %+v", pGot)
		}
		if pTS, err := time.Parse(time.RFC3339Nano, pGot.startedAt); err != nil || !pTS.Equal(time.Date(2026, 12, 12, 8, 15, 0, 0, time.UTC)) {
			t.Fatalf("plaud started_at = %q, want 2026-12-12T08:15:00Z", pGot.startedAt)
		}

		aGot := fetch(sha256Hex(ankerWAV))
		if aGot.sourceType != "offline_bean" || aGot.deviceName != "anker_work" || aGot.layout != "mono_mixed" {
			t.Fatalf("unexpected anker asset: %+v", aGot)
		}
		if aTS, err := time.Parse(time.RFC3339Nano, aGot.startedAt); err != nil || !aTS.Equal(time.Date(2026, 12, 12, 10, 30, 0, 0, time.UTC)) {
			t.Fatalf("anker started_at = %q, want 2026-12-12T10:30:00Z", aGot.startedAt)
		}

		rGot := fetch(sha256Hex(rootWAV))
		if rGot.sourceType != "manual_import" || rGot.deviceName != "" || rGot.layout != "mono_mixed" {
			t.Fatalf("unexpected root asset: %+v", rGot)
		}

		if _, err := os.Stat(filepath.Join(inboxDir, ".processed", "plaud", "Plaud_2026-12-12_08-15-00.wav")); err != nil {
			t.Fatalf("expected processed plaud file under .processed/plaud: %v", err)
		}
		if _, err := os.Stat(filepath.Join(inboxDir, ".processed", "anker", "REC_20261212_103000.wav")); err != nil {
			t.Fatalf("expected processed anker file under .processed/anker: %v", err)
		}
	})

	t.Run("rejects_symlinked_subdir_and_symlinked_file_inside_subdir", func(t *testing.T) {
		store, svc, dataDir := newTestEnv(t)
		inboxDir := filepath.Join(dataDir, "inbox")
		watcher, err := NewWatcher(inboxDir, 50*time.Millisecond, svc, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("NewWatcher: %v", err)
		}

		outsideDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(outsideDir, "secret.wav"), makeTestWAV(1, 8000, 1000, 0x41), 0o644); err != nil {
			t.Fatalf("write outside wav: %v", err)
		}
		// Symlinked plaud subdir pointing outside inbox must be refused.
		if err := os.Symlink(outsideDir, filepath.Join(inboxDir, "plaud")); err != nil {
			t.Fatalf("symlink plaud subdir: %v", err)
		}

		// Real anker subdir containing a symlinked file must refuse the symlinked file only.
		ankerDir := filepath.Join(inboxDir, "anker")
		if err := os.MkdirAll(ankerDir, 0o755); err != nil {
			t.Fatalf("mkdir anker: %v", err)
		}
		if err := os.Symlink(filepath.Join(outsideDir, "secret.wav"), filepath.Join(ankerDir, "leak.wav")); err != nil {
			t.Fatalf("symlink inside anker: %v", err)
		}
		goodWAV := makeTestWAV(1, 8000, 1000, 0x42)
		if err := os.WriteFile(filepath.Join(ankerDir, "good.wav"), goodWAV, 0o644); err != nil {
			t.Fatalf("write good anker wav: %v", err)
		}

		watcher.PollOnce(ctx)
		watcher.PollOnce(ctx)

		var count int
		var gotSHA string
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets`).Scan(&count); err != nil {
			t.Fatalf("count assets: %v", err)
		}
		if count != 1 {
			t.Fatalf("assets = %d, want 1 (only anker/good.wav)", count)
		}
		_ = store.Reader().QueryRowContext(ctx, `SELECT sha256 FROM audio_assets LIMIT 1`).Scan(&gotSHA)
		if gotSHA != sha256Hex(goodWAV) {
			t.Fatalf("ingested wrong asset: %s", gotSHA)
		}

		// Replace plaud with an internal relative symlink pointing to .processed/anker:
		// os.Root follows internal symlinks unless Lstat blocks them, so verify it is ignored.
		_ = os.Remove(filepath.Join(inboxDir, "plaud"))
		if err := os.Symlink(filepath.Join(".processed", "anker"), filepath.Join(inboxDir, "plaud")); err != nil {
			t.Fatalf("internal symlink plaud: %v", err)
		}
		watcher.PollOnce(ctx)
		watcher.PollOnce(ctx)
		if _, err := os.Stat(filepath.Join(inboxDir, ".processed", "anker", "good.wav")); err != nil {
			t.Fatalf("internal symlink was followed and moved .processed/anker/good.wav: %v", err)
		}
	})

	t.Run("external_source_and_external_id_optional_validation", func(t *testing.T) {
		hash := sha256Hex([]byte("external-id-check"))
		validJSON := `{"schema_version":"1.0","source_type":"offline_bean","channel_layout":"mono_mixed","started_at":"2026-12-12T08:00:00Z","sha256":"` + hash + `","external_source":"plaud","external_id":"rec-42"}`
		m, err := ParseAndValidateMeta([]byte(validJSON))
		if err != nil {
			t.Fatalf("expected valid external_source/external_id meta to pass: %v", err)
		}
		if m.ExternalSource != "plaud" || m.ExternalID != "rec-42" {
			t.Fatalf("unexpected external fields: %+v", m)
		}

		invalidJSON := `{"schema_version":"1.0","source_type":"offline_bean","channel_layout":"mono_mixed","started_at":"2026-12-12T08:00:00Z","sha256":"` + hash + `","external_id":"rec-42"}`
		if _, err := ParseAndValidateMeta([]byte(invalidJSON)); err == nil {
			t.Fatalf("expected error when external_id is set without external_source")
		}
		whitespaceSourceJSON := `{"schema_version":"1.0","source_type":"offline_bean","channel_layout":"mono_mixed","started_at":"2026-12-12T08:00:00Z","sha256":"` + hash + `","external_source":"   ","external_id":"rec-42"}`
		if _, err := ParseAndValidateMeta([]byte(whitespaceSourceJSON)); err == nil {
			t.Fatalf("expected error when external_source is whitespace-only with external_id")
		}
	})

	t.Run("subdir_rotation_mid_poll_does_not_ingest_truncated_replacement", func(t *testing.T) {
		store, svc, dataDir := newTestEnv(t)
		inboxDir := filepath.Join(dataDir, "inbox")
		plaudDir := filepath.Join(inboxDir, "plaud")
		if err := os.MkdirAll(plaudDir, 0o755); err != nil {
			t.Fatalf("mkdir plaud: %v", err)
		}
		wavA := makeTestWAV(1, 8000, 1000, 0x51)
		wavB := makeTestWAV(1, 8000, 1000, 0x52)
		if err := os.WriteFile(filepath.Join(plaudDir, "a.wav"), wavA, 0o644); err != nil {
			t.Fatalf("write a.wav: %v", err)
		}
		if err := os.WriteFile(filepath.Join(plaudDir, "b.wav"), wavB, 0o644); err != nil {
			t.Fatalf("write b.wav: %v", err)
		}

		var rotated atomic.Bool
		rotateHandler := slog.NewTextHandler(io.Discard, nil)
		logger := slog.New(&callbackLogHandler{
			inner: rotateHandler,
			onRecord: func(msg string) {
				if msg == "ingested inbox audio" && rotated.CompareAndSwap(false, true) {
					oldPlaud := filepath.Join(dataDir, "plaud-old")
					_ = os.Rename(plaudDir, oldPlaud)
					_ = os.MkdirAll(plaudDir, 0o755)
					_ = os.WriteFile(filepath.Join(plaudDir, "b.wav"), wavB[:844], 0o644)
				}
			},
		})
		watcher, err := NewWatcher(inboxDir, 50*time.Millisecond, svc, logger)
		if err != nil {
			t.Fatalf("NewWatcher: %v", err)
		}

		watcher.PollOnce(ctx)
		watcher.PollOnce(ctx)

		var count int
		_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets`).Scan(&count)
		if count != 1 {
			t.Fatalf("assets = %d, want 1 (truncated replacement b.wav must not be ingested)", count)
		}
	})

	t.Run("internal_processed_symlink_to_dot_does_not_loop_back", func(t *testing.T) {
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

		// Replace .processed with internal symlink pointing to "." (so .processed/plaud aliases plaud).
		_ = os.RemoveAll(filepath.Join(inboxDir, ".processed"))
		if err := os.Symlink(".", filepath.Join(inboxDir, ".processed")); err != nil {
			t.Fatalf("symlink .processed -> .: %v", err)
		}

		wav := makeTestWAV(1, 8000, 1000, 0x53)
		if err := os.WriteFile(filepath.Join(plaudDir, "loop.wav"), wav, 0o644); err != nil {
			t.Fatalf("write loop.wav: %v", err)
		}

		watcher.PollOnce(ctx)
		watcher.PollOnce(ctx)

		var count int
		_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets`).Scan(&count)
		if count != 1 {
			t.Fatalf("assets = %d, want 1", count)
		}
		// Must not loop back into plaud/loop.wav via symlinked .processed.
		if _, err := os.Stat(filepath.Join(plaudDir, "loop.wav")); err == nil {
			t.Fatalf("loop.wav looped back into inbox/plaud via symlinked .processed")
		}
	})

	t.Run("restore_pair_keeps_old_sidecar_paired_and_recreates_vanished_subdir", func(t *testing.T) {
		_, svc, dataDir := newTestEnv(t)
		inboxDir := filepath.Join(dataDir, "inbox")
		plaudDir := filepath.Join(inboxDir, "plaud")
		if err := os.MkdirAll(plaudDir, 0o755); err != nil {
			t.Fatalf("mkdir plaud: %v", err)
		}
		watcher, err := NewWatcher(inboxDir, 50*time.Millisecond, svc, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("NewWatcher: %v", err)
		}
		root, err := os.OpenRoot(inboxDir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer root.Close()

		// Simulate claimed pair in .processing while a brand-new a.wav arrived in plaud/.
		oldWAV := makeTestWAV(1, 8000, 1000, 0x54)
		newWAV := makeTestWAV(1, 8000, 1000, 0x55)
		oldMeta := []byte(`{"schema_version":"1.0","source_type":"offline_bean","channel_layout":"mono_mixed","started_at":"2026-12-12T08:00:00Z","sha256":"` + sha256Hex(oldWAV) + `"}`)
		_ = os.WriteFile(filepath.Join(inboxDir, ".processing", "claim1.wav"), oldWAV, 0o644)
		_ = os.WriteFile(filepath.Join(inboxDir, ".processing", "claim1.meta.json"), oldMeta, 0o644)
		_ = os.WriteFile(filepath.Join(plaudDir, "a.wav"), newWAV, 0o644)

		watcher.restorePair(root, "plaud", ".processing/claim1.wav", ".processing/claim1.meta.json", "a.wav", sidecarDirect)

		// Old sidecar MUST NOT be named a.wav.meta.json (which would hijack new a.wav).
		if _, err := os.Stat(filepath.Join(plaudDir, "a.wav.meta.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("old sidecar collided with new a.wav as a.wav.meta.json")
		}
		// Restored old audio and sidecar must exist together under a shared suffixed stem.
		entries, _ := os.ReadDir(plaudDir)
		var restoredAudio string
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "a-") && strings.HasSuffix(e.Name(), ".wav") {
				restoredAudio = e.Name()
			}
		}
		if restoredAudio == "" {
			t.Fatalf("expected restored suffixed audio in plaud/, got %v", entries)
		}
		if _, err := os.Stat(filepath.Join(plaudDir, restoredAudio+".meta.json")); err != nil {
			t.Fatalf("expected paired restored sidecar %s.meta.json: %v", restoredAudio, err)
		}

		// Transiently removed subdir should be safely recreated on restore (not stranded in .processing).
		_ = os.RemoveAll(plaudDir)
		_ = os.WriteFile(filepath.Join(inboxDir, ".processing", "claim2.wav"), oldWAV, 0o644)
		watcher.restorePair(root, "plaud", ".processing/claim2.wav", "", "retry.wav", sidecarNone)
		if _, err := os.Stat(filepath.Join(plaudDir, "retry.wav")); err != nil {
			t.Fatalf("expected retry.wav restored into recreated plaud/: %v", err)
		}
	})

	t.Run("concurrent_poll_once_is_race_free", func(t *testing.T) {
		store, svc, dataDir := newTestEnv(t)
		inboxDir := filepath.Join(dataDir, "inbox")
		watcher, err := NewWatcher(inboxDir, 50*time.Millisecond, svc, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("NewWatcher: %v", err)
		}
		for i := range 4 {
			wav := makeTestWAV(1, 8000, 1000, byte(0x60+i))
			_ = os.WriteFile(filepath.Join(inboxDir, fmt.Sprintf("c%d.wav", i)), wav, 0o644)
		}
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for range 3 {
					watcher.PollOnce(ctx)
				}
			})
		}
		wg.Wait()
		var count int
		_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets`).Scan(&count)
		if count != 4 {
			t.Fatalf("concurrent PollOnce ingested %d assets, want 4", count)
		}
	})

	t.Run("watcher_defers_10_byte_truncated_wav_header_until_complete", func(t *testing.T) {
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

		fullWAV := makeTestWAV(1, 8000, 1000, 0x77)
		partialPath := filepath.Join(plaudDir, "partial10.wav")
		if err := os.WriteFile(partialPath, fullWAV[:10], 0o644); err != nil {
			t.Fatalf("write 10-byte partial wav: %v", err)
		}

		for range 4 {
			watcher.PollOnce(ctx)
		}
		var count int
		_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets`).Scan(&count)
		if count != 0 {
			t.Fatalf("10-byte truncated WAV was ingested prematurely: assets=%d", count)
		}

		// Finish writing full WAV -> watcher ingests complete file.
		if err := os.WriteFile(partialPath, fullWAV, 0o644); err != nil {
			t.Fatalf("write complete wav: %v", err)
		}
		watcher.PollOnce(ctx)
		watcher.PollOnce(ctx)

		var byteSize int64
		if err := store.Reader().QueryRowContext(ctx, `SELECT byte_size FROM audio_assets`).Scan(&byteSize); err != nil {
			t.Fatalf("query completed wav: %v", err)
		}
		if byteSize != int64(len(fullWAV)) {
			t.Fatalf("byte_size = %d, want %d", byteSize, len(fullWAV))
		}
	})
}

type callbackLogHandler struct {
	inner    slog.Handler
	onRecord func(msg string)
}

func (h *callbackLogHandler) Enabled(ctx context.Context, lvl slog.Level) bool {
	return h.inner.Enabled(ctx, lvl)
}
func (h *callbackLogHandler) Handle(ctx context.Context, r slog.Record) error {
	if h.onRecord != nil {
		h.onRecord(r.Message)
	}
	return h.inner.Handle(ctx, r)
}
func (h *callbackLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &callbackLogHandler{inner: h.inner.WithAttrs(attrs), onRecord: h.onRecord}
}
func (h *callbackLogHandler) WithGroup(name string) slog.Handler {
	return &callbackLogHandler{inner: h.inner.WithGroup(name), onRecord: h.onRecord}
}
