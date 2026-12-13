package ingest

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func makeTestWAV(channels uint16, sampleRate uint32, durationMs int, seed byte) []byte {
	bitsPerSample := uint16(16)
	blockAlign := channels * (bitsPerSample / 8)
	byteRate := sampleRate * uint32(blockAlign)
	numSamples := int(uint64(sampleRate) * uint64(durationMs) / 1000)
	dataSize := uint32(numSamples) * uint32(blockAlign)

	buf := new(bytes.Buffer)
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36)+dataSize)
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(buf, binary.LittleEndian, channels)
	_ = binary.Write(buf, binary.LittleEndian, sampleRate)
	_ = binary.Write(buf, binary.LittleEndian, byteRate)
	_ = binary.Write(buf, binary.LittleEndian, blockAlign)
	_ = binary.Write(buf, binary.LittleEndian, bitsPerSample)
	buf.WriteString("data")
	_ = binary.Write(buf, binary.LittleEndian, dataSize)

	payload := bytes.Repeat([]byte{seed, seed ^ 0x55}, int(dataSize)/2)
	if len(payload) < int(dataSize) {
		payload = append(payload, seed)
	}
	buf.Write(payload[:dataSize])
	return buf.Bytes()
}

func newTestEnv(t *testing.T) (*db.Store, *Service, string) {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc, err := NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return store, svc, dataDir
}

func TestParseAndValidateMeta(t *testing.T) {
	validHash := sha256Hex([]byte("audio-bytes"))
	validJSON := `{
		"schema_version": "1.0",
		"session_client_id": "client-1",
		"chunk_index": 0,
		"is_final_chunk": true,
		"source_type": "desktop_macos",
		"source_app": "tencent_meeting",
		"device_name": "macbook",
		"channel_layout": "dual_me_remote",
		"sample_rate_hz": 48000,
		"codec": "wav",
		"started_at": "2026-12-12T07:00:00Z",
		"ended_at": "2026-12-12T07:01:00Z",
		"duration_ms": 60000,
		"sha256": "` + validHash + `",
		"title_hint": "Architecture Sync",
		"tags": ["arch", "weekly"]
	}`

	meta, err := ParseAndValidateMeta([]byte(validJSON))
	if err != nil {
		t.Fatalf("expected valid meta to pass, got: %v", err)
	}
	if !meta.EffectiveIsFinalChunk() || meta.EffectiveChunkIndex() != 0 {
		t.Fatalf("unexpected defaults: %+v", meta)
	}

	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "missing required schema_version",
			raw:  `{"source_type":"desktop_macos","channel_layout":"dual_me_remote","started_at":"2026-12-12T07:00:00Z","sha256":"` + validHash + `"}`,
		},
		{
			name: "wrong schema_version",
			raw:  `{"schema_version":"2.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","started_at":"2026-12-12T07:00:00Z","sha256":"` + validHash + `"}`,
		},
		{
			name: "invalid source_type enum",
			raw:  `{"schema_version":"1.0","source_type":"smartwatch","channel_layout":"dual_me_remote","started_at":"2026-12-12T07:00:00Z","sha256":"` + validHash + `"}`,
		},
		{
			name: "invalid channel_layout enum",
			raw:  `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"quad","started_at":"2026-12-12T07:00:00Z","sha256":"` + validHash + `"}`,
		},
		{
			name: "invalid codec enum",
			raw:  `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","codec":"wma","started_at":"2026-12-12T07:00:00Z","sha256":"` + validHash + `"}`,
		},
		{
			name: "unknown property rejected",
			raw:  `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","started_at":"2026-12-12T07:00:00Z","sha256":"` + validHash + `","extra":"nope"}`,
		},
		{
			name: "null value rejected",
			raw:  `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","started_at":"2026-12-12T07:00:00Z","sha256":"` + validHash + `","title_hint":null}`,
		},
		{
			name: "invalid timestamp",
			raw:  `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","started_at":"2026-12-12 07:00:00","sha256":"` + validHash + `"}`,
		},
		{
			name: "ended_at before started_at",
			raw:  `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","started_at":"2026-12-12T07:05:00Z","ended_at":"2026-12-12T07:00:00Z","sha256":"` + validHash + `"}`,
		},
		{
			name: "uppercase sha256 rejected",
			raw:  `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","started_at":"2026-12-12T07:00:00Z","sha256":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}`,
		},
		{
			name: "short sha256 rejected",
			raw:  `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","started_at":"2026-12-12T07:00:00Z","sha256":"abcd"}`,
		},
		{
			name: "sample_rate_hz below 8000",
			raw:  `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","sample_rate_hz":4000,"started_at":"2026-12-12T07:00:00Z","sha256":"` + validHash + `"}`,
		},
		{
			name: "negative chunk_index",
			raw:  `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","chunk_index":-1,"started_at":"2026-12-12T07:00:00Z","sha256":"` + validHash + `"}`,
		},
		{
			name: "negative duration_ms",
			raw:  `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","duration_ms":-5,"started_at":"2026-12-12T07:00:00Z","sha256":"` + validHash + `"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseAndValidateMeta([]byte(tc.raw))
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if _, ok := errors.AsType[*ValidationError](err); !ok {
				t.Fatalf("expected *ValidationError, got %T: %v", err, err)
			}
		})
	}
}

func TestIngestSHA256MismatchCleansUpTemp(t *testing.T) {
	ctx := t.Context()
	_, svc, dataDir := newTestEnv(t)

	wav := makeTestWAV(2, 16000, 1000, 0x11)
	meta := Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "desktop_macos",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     "2026-12-12T08:00:00Z",
		SHA256:        sha256Hex([]byte("different-payload")),
	}

	_, err := svc.IngestStream(ctx, meta, "clip.wav", bytes.NewReader(wav))
	if _, ok := errors.AsType[*ValidationError](err); !ok {
		t.Fatalf("expected ValidationError on sha256 mismatch, got: %v", err)
	}
	if strings.Contains(err.Error(), sha256Hex(wav)) {
		t.Fatalf("sha256 mismatch error must not leak computed actual hash: %v", err)
	}

	entries, err := os.ReadDir(filepath.Join(dataDir, "archive", ".tmp"))
	if err != nil {
		t.Fatalf("readdir tmp: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected archive/.tmp to be empty after rejected upload, got %d files", len(entries))
	}
}

func TestIngestSequentialAndConcurrentDeduplication(t *testing.T) {
	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)

	wav := makeTestWAV(2, 16000, 2000, 0x22)
	hash := sha256Hex(wav)
	meta := Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "desktop_macos",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     "2026-12-12T08:30:00Z",
		DurationMs:    new(int64(2000)),
		SHA256:        hash,
	}

	const n = 10
	results := make([]Result, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			results[i], errs[i] = svc.IngestStream(ctx, meta, "../../evil/meeting.wav", bytes.NewReader(wav))
		})
	}
	wg.Wait()

	var createdCount, dedupCount int
	var firstSession, firstAsset, firstJob string
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("concurrent upload %d failed: %v", i, errs[i])
		}
		if i == 0 {
			firstSession = results[i].SessionID
			firstAsset = results[i].AssetID
			firstJob = results[i].JobID
		}
		if results[i].SessionID != firstSession || results[i].AssetID != firstAsset || results[i].JobID != firstJob {
			t.Fatalf("inconsistent IDs across duplicate uploads: got %+v vs (%s, %s, %s)", results[i], firstSession, firstAsset, firstJob)
		}
		if results[i].Deduplicated {
			dedupCount++
		} else {
			createdCount++
		}
	}
	if createdCount != 1 || dedupCount != n-1 {
		t.Fatalf("created=%d dedup=%d, want created=1 dedup=%d", createdCount, dedupCount, n-1)
	}

	seqRes, err := svc.IngestStream(ctx, meta, "meeting.wav", bytes.NewReader(wav))
	if err != nil {
		t.Fatalf("sequential duplicate failed: %v", err)
	}
	if !seqRes.Deduplicated || seqRes.AssetID != firstAsset {
		t.Fatalf("expected deduplicated result matching %s, got %+v", firstAsset, seqRes)
	}

	for _, tbl := range []string{"sessions", "audio_assets", "jobs"} {
		var cnt int
		if err := store.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&cnt); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		if cnt != 1 {
			t.Fatalf("table %s count = %d, want 1", tbl, cnt)
		}
	}

	expectedArchive := filepath.Join(dataDir, "archive", "2026", "12", hash+".wav")
	archivedBytes, err := os.ReadFile(expectedArchive)
	if err != nil {
		t.Fatalf("read archived file: %v", err)
	}
	if !bytes.Equal(archivedBytes, wav) {
		t.Fatal("archived audio content mismatch")
	}

	tmpEntries, err := os.ReadDir(filepath.Join(dataDir, "archive", ".tmp"))
	if err != nil {
		t.Fatalf("readdir tmp: %v", err)
	}
	if len(tmpEntries) != 0 {
		t.Fatalf("expected 0 leftover temp files, got %d", len(tmpEntries))
	}
}

func TestCrossDeviceOverlapMerge_DualThenMono(t *testing.T) {
	ctx := t.Context()
	store, svc, _ := newTestEnv(t)

	dualWAV := makeTestWAV(2, 48000, 10000, 0x31)
	monoWAV := makeTestWAV(1, 16000, 10000, 0x32)

	dualRes, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "desktop_macos",
		SourceApp:     "tencent_meeting",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     "2026-12-12T09:00:00Z",
		EndedAt:       "2026-12-12T09:10:00Z",
		DurationMs:    new(int64(600000)),
		SHA256:        sha256Hex(dualWAV),
	}, "desktop.wav", bytes.NewReader(dualWAV))
	if err != nil {
		t.Fatalf("ingest dual: %v", err)
	}
	if dualRes.Role != "primary" || dualRes.JobID == "" {
		t.Fatalf("unexpected dual result: %+v", dualRes)
	}

	monoRes, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "offline_bean",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     "2026-12-12T09:02:00Z",
		EndedAt:       "2026-12-12T09:12:00Z",
		DurationMs:    new(int64(600000)),
		SHA256:        sha256Hex(monoWAV),
	}, "bean.wav", bytes.NewReader(monoWAV))
	if err != nil {
		t.Fatalf("ingest mono: %v", err)
	}

	if monoRes.SessionID != dualRes.SessionID {
		t.Fatalf("expected same session_id, got mono=%s dual=%s", monoRes.SessionID, dualRes.SessionID)
	}
	if monoRes.Role != "backup" {
		t.Fatalf("expected mono role=backup, got %q", monoRes.Role)
	}

	var primaryAssetID string
	if err := store.Reader().QueryRowContext(ctx, `SELECT primary_asset_id FROM sessions WHERE id = ?`, dualRes.SessionID).Scan(&primaryAssetID); err != nil {
		t.Fatalf("query primary_asset_id: %v", err)
	}
	if primaryAssetID != dualRes.AssetID {
		t.Fatalf("primary_asset_id = %s, want dual asset %s", primaryAssetID, dualRes.AssetID)
	}

	var jobCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE session_id = ?`, dualRes.SessionID).Scan(&jobCount); err != nil {
		t.Fatalf("count jobs: %v", err)
	}
	if jobCount != 1 {
		t.Fatalf("jobs count = %d, want 1 (no duplicate primary job)", jobCount)
	}
}

func TestCrossDeviceOverlapMerge_MonoThenDual(t *testing.T) {
	ctx := t.Context()
	store, svc, _ := newTestEnv(t)

	monoWAV := makeTestWAV(1, 16000, 10000, 0x41)
	dualWAV := makeTestWAV(2, 48000, 10000, 0x42)

	monoRes, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "phone_memo",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     "2026-12-12T10:00:00Z",
		EndedAt:       "2026-12-12T10:15:00Z",
		DurationMs:    new(int64(900000)),
		SHA256:        sha256Hex(monoWAV),
	}, "memo.wav", bytes.NewReader(monoWAV))
	if err != nil {
		t.Fatalf("ingest mono: %v", err)
	}
	if monoRes.Role != "primary" {
		t.Fatalf("expected initial mono role=primary, got %q", monoRes.Role)
	}

	dualRes, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "desktop_macos",
		SourceApp:     "feishu",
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

	if dualRes.SessionID != monoRes.SessionID {
		t.Fatalf("expected same session_id, got dual=%s mono=%s", dualRes.SessionID, monoRes.SessionID)
	}
	if dualRes.Role != "primary" {
		t.Fatalf("expected dual role=primary, got %q", dualRes.Role)
	}
	if dualRes.JobID == "" || dualRes.JobID == monoRes.JobID {
		t.Fatalf("expected fresh job for newly promoted dual primary, got dualJob=%q monoJob=%q", dualRes.JobID, monoRes.JobID)
	}

	var monoRole, dualRole, primaryAssetID string
	if err := store.Reader().QueryRowContext(ctx, `SELECT role FROM audio_assets WHERE id = ?`, monoRes.AssetID).Scan(&monoRole); err != nil {
		t.Fatalf("query mono role: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT role FROM audio_assets WHERE id = ?`, dualRes.AssetID).Scan(&dualRole); err != nil {
		t.Fatalf("query dual role: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT primary_asset_id FROM sessions WHERE id = ?`, dualRes.SessionID).Scan(&primaryAssetID); err != nil {
		t.Fatalf("query primary_asset_id: %v", err)
	}
	if monoRole != "backup" || dualRole != "primary" || primaryAssetID != dualRes.AssetID {
		t.Fatalf("unexpected post-promotion state: monoRole=%q dualRole=%q primary_asset_id=%q (want %q)", monoRole, dualRole, primaryAssetID, dualRes.AssetID)
	}
}

func TestInboxWatcher_AutoMetaSidecarIgnoreAndFailed(t *testing.T) {
	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)

	inboxDir := filepath.Join(dataDir, "inbox")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	watcher, err := NewWatcher(inboxDir, 50*time.Millisecond, svc, logger)
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}

	autoWAV := makeTestWAV(1, 16000, 3000, 0x51)
	autoPath := filepath.Join(inboxDir, "voice-memo.wav")
	if err := os.WriteFile(autoPath, autoWAV, 0o644); err != nil {
		t.Fatalf("write auto wav: %v", err)
	}
	partPath := filepath.Join(inboxDir, "downloading.wav.part")
	if err := os.WriteFile(partPath, []byte("partial"), 0o644); err != nil {
		t.Fatalf("write part file: %v", err)
	}
	dotPath := filepath.Join(inboxDir, ".hidden.wav")
	if err := os.WriteFile(dotPath, autoWAV, 0o644); err != nil {
		t.Fatalf("write dotfile: %v", err)
	}

	sidecarWAV := makeTestWAV(2, 48000, 2000, 0x52)
	sidecarAudioPath := filepath.Join(inboxDir, "meeting.wav")
	sidecarMetaPath := filepath.Join(inboxDir, "meeting.meta.json")
	if err := os.WriteFile(sidecarAudioPath, sidecarWAV, 0o644); err != nil {
		t.Fatalf("write sidecar wav: %v", err)
	}
	scMeta, _ := json.Marshal(Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "desktop_macos",
		SourceApp:     "zoom",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     "2026-12-12T12:00:00Z",
		DurationMs:    new(int64(2000)),
		SHA256:        sha256Hex(sidecarWAV),
	})
	if err := os.WriteFile(sidecarMetaPath, scMeta, 0o644); err != nil {
		t.Fatalf("write sidecar meta: %v", err)
	}

	badWAV := makeTestWAV(1, 16000, 1000, 0x53)
	badAudioPath := filepath.Join(inboxDir, "bad.wav")
	badMetaPath := filepath.Join(inboxDir, "bad.wav.meta.json")
	if err := os.WriteFile(badAudioPath, badWAV, 0o644); err != nil {
		t.Fatalf("write bad wav: %v", err)
	}
	if err := os.WriteFile(badMetaPath, []byte(`{"schema_version":"1.0","unknown":true}`), 0o644); err != nil {
		t.Fatalf("write bad meta: %v", err)
	}

	watcher.PollOnce(ctx)
	var assetCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets`).Scan(&assetCount); err != nil {
		t.Fatalf("count assets after poll 1: %v", err)
	}
	if assetCount != 0 {
		t.Fatalf("expected 0 assets after first poll (settle guard), got %d", assetCount)
	}

	watcher.PollOnce(ctx)

	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets`).Scan(&assetCount); err != nil {
		t.Fatalf("count assets after poll 2: %v", err)
	}
	if assetCount != 2 {
		t.Fatalf("expected 2 ingested assets after poll 2, got %d", assetCount)
	}

	var srcType, layout string
	var sr int
	var dur int64
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT source_type, channel_layout, sample_rate_hz, duration_ms
		FROM audio_assets WHERE sha256 = ?
	`, sha256Hex(autoWAV)).Scan(&srcType, &layout, &sr, &dur); err != nil {
		t.Fatalf("query auto-meta asset: %v", err)
	}
	if srcType != "manual_import" || layout != "mono_mixed" || sr != 16000 || dur != 3000 {
		t.Fatalf("unexpected auto-meta values: source=%q layout=%q sr=%d dur=%d", srcType, layout, sr, dur)
	}

	for _, mustExist := range []string{
		filepath.Join(inboxDir, ".processed", "voice-memo.wav"),
		filepath.Join(inboxDir, ".processed", "meeting.wav"),
		filepath.Join(inboxDir, ".processed", "meeting.meta.json"),
		filepath.Join(inboxDir, ".failed", "bad.wav"),
		filepath.Join(inboxDir, ".failed", "bad.wav.meta.json"),
		partPath,
		dotPath,
	} {
		if _, err := os.Stat(mustExist); err != nil {
			t.Errorf("expected file %s to exist: %v", mustExist, err)
		}
	}
}

func TestIngestSkipsUserDeletedPullSyncItem(t *testing.T) {
	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)

	if err := store.RecordPullSyncItem(ctx, db.PullSyncItem{
		SourceName: "plaud",
		ExternalID: "ext-deleted-in-flight",
		Status:     db.PullSyncItemStatusDeleted,
	}); err != nil {
		t.Fatalf("RecordPullSyncItem: %v", err)
	}

	wav := makeTestWAV(1, 16000, 1000, 0x66)
	staged, err := svc.StageStream(bytes.NewReader(wav), "deleted.wav")
	if err != nil {
		t.Fatalf("StageStream: %v", err)
	}
	defer staged.Cleanup()

	res, err := svc.IngestStagedWithOptions(ctx, Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "offline_bean",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     "2026-12-12T10:00:00Z",
		DurationMs:    new(int64(1000)),
		SHA256:        sha256Hex(wav),
	}, staged, IngestOptions{
		PullSyncSource:     "plaud",
		PullSyncExternalID: "ext-deleted-in-flight",
	})
	if err != nil {
		t.Fatalf("IngestStreamWithOptions: %v", err)
	}
	if !res.Deduplicated || res.Status != db.PullSyncItemStatusDeleted || res.SessionID != "" || res.AssetID != "" {
		t.Fatalf("unexpected result for deleted pull_sync_item: %+v", res)
	}

	var sessCount, assetCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessCount); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets`).Scan(&assetCount); err != nil {
		t.Fatalf("count assets: %v", err)
	}
	if sessCount != 0 || assetCount != 0 {
		t.Fatalf("deleted pull_sync_item resurrected rows: sessions=%d assets=%d", sessCount, assetCount)
	}

	archivePath := filepath.Join(dataDir, "archive", "2026", "12", sha256Hex(wav)+".wav")
	if _, err := os.Stat(archivePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no archive file written for deleted pull_sync_item, stat err = %v", err)
	}
}
