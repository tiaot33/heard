package ingest

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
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

func makeOggPage(headerType byte, granule uint64, serial, seq uint32, payload []byte) []byte {
	var segs []byte
	rem := len(payload)
	for rem >= 255 {
		segs = append(segs, 255)
		rem -= 255
	}
	segs = append(segs, byte(rem))

	page := make([]byte, 0, 27+len(segs)+len(payload))
	page = append(page, 'O', 'g', 'g', 'S', 0, headerType)
	var u64 [8]byte
	binary.LittleEndian.PutUint64(u64[:], granule)
	page = append(page, u64[:]...)
	var u32 [4]byte
	binary.LittleEndian.PutUint32(u32[:], serial)
	page = append(page, u32[:]...)
	binary.LittleEndian.PutUint32(u32[:], seq)
	page = append(page, u32[:]...)
	page = append(page, 0, 0, 0, 0) // CRC placeholder
	page = append(page, byte(len(segs)))
	page = append(page, segs...)
	page = append(page, payload...)

	var crc uint32
	for _, b := range page {
		crc ^= uint32(b) << 24
		for range 8 {
			if crc&0x80000000 != 0 {
				crc = (crc << 1) ^ 0x04c11db7
			} else {
				crc <<= 1
			}
		}
	}
	binary.LittleEndian.PutUint32(page[22:26], crc)
	return page
}

func makeTestOggOpus(t *testing.T, channels uint8, sampleRate uint32, durationMs int) []byte {
	t.Helper()
	var opusHead [19]byte
	copy(opusHead[0:8], "OpusHead")
	opusHead[8] = 1
	opusHead[9] = channels
	binary.LittleEndian.PutUint16(opusHead[10:12], 312)
	binary.LittleEndian.PutUint32(opusHead[12:16], sampleRate)

	var opusTags bytes.Buffer
	opusTags.WriteString("OpusTags")
	_ = binary.Write(&opusTags, binary.LittleEndian, uint32(5))
	opusTags.WriteString("heard")
	_ = binary.Write(&opusTags, binary.LittleEndian, uint32(0))

	// Valid 20ms Opus DTX/silence packet (TOC byte 0xf8 = SILK/CELT 20ms frame).
	granule := uint64(max(1, durationMs)) * 48
	var out bytes.Buffer
	out.Write(makeOggPage(0x02, 0, 0x12345678, 0, opusHead[:]))
	out.Write(makeOggPage(0x00, 0, 0x12345678, 1, opusTags.Bytes()))
	out.Write(makeOggPage(0x04, granule, 0x12345678, 2, []byte{0xf8, 0xff, 0xfe}))
	return out.Bytes()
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

	expectedArchive := filepath.Join(dataDir, "archive", "2026", "12", hash+".ogg")
	archivedBytes, err := os.ReadFile(expectedArchive)
	if err != nil {
		t.Fatalf("read archived ogg file: %v", err)
	}
	if len(archivedBytes) <= 28 || string(archivedBytes[:4]) != "OggS" {
		t.Fatalf("expected valid Ogg Opus archive, got %d bytes", len(archivedBytes))
	}
	if _, err := os.Stat(filepath.Join(dataDir, "archive", "2026", "12", hash+".wav")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected zero .wav files in archive/, stat err = %v", err)
	}

	var storedCodec, storedSHA, storedArchiveSHA string
	var storedByteSize int64
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT codec, sha256, archive_sha256, byte_size FROM audio_assets WHERE id = ?
	`, firstAsset).Scan(&storedCodec, &storedSHA, &storedArchiveSHA, &storedByteSize); err != nil {
		t.Fatalf("query transcoded asset metadata: %v", err)
	}
	if storedCodec != "ogg_opus" || storedSHA != hash || storedArchiveSHA != sha256Hex(archivedBytes) || storedByteSize != int64(len(archivedBytes)) {
		t.Fatalf("unexpected transcoded asset row: codec=%q sha=%q archive_sha=%q bytes=%d (ogg_len=%d)",
			storedCodec, storedSHA, storedArchiveSHA, storedByteSize, len(archivedBytes))
	}
	intact, err := svc.IsAssetArchiveIntact(ctx, firstAsset)
	if err != nil || !intact {
		t.Fatalf("IsAssetArchiveIntact = (%v, %v), want (true, nil)", intact, err)
	}

	tmpEntries, err := os.ReadDir(filepath.Join(dataDir, "archive", ".tmp"))
	if err != nil {
		t.Fatalf("readdir tmp: %v", err)
	}
	if len(tmpEntries) != 0 {
		t.Fatalf("expected 0 leftover temp files, got %d", len(tmpEntries))
	}
}

func TestCrossDeviceRecordingsStayIndependentAndSameClientIDMerges(t *testing.T) {
	ctx := t.Context()
	store, svc, _ := newTestEnv(t)

	dualWAV0 := makeTestWAV(2, 48000, 10000, 0x31)
	dualWAV1 := makeTestWAV(2, 48000, 10000, 0x33)
	monoWAV := makeTestWAV(1, 16000, 10000, 0x32)

	dual0, err := svc.IngestStream(ctx, Meta{
		SchemaVersion:   SchemaVersion,
		SessionClientID: "desktop-sess-1",
		ChunkIndex:      new(0),
		IsFinalChunk:    new(false),
		SourceType:      "desktop_macos",
		SourceApp:       "tencent_meeting",
		ChannelLayout:   "dual_me_remote",
		Codec:           "wav",
		StartedAt:       "2026-12-12T09:00:00Z",
		EndedAt:         "2026-12-12T09:05:00Z",
		DurationMs:      new(int64(300000)),
		SHA256:          sha256Hex(dualWAV0),
	}, "desktop-0.wav", bytes.NewReader(dualWAV0))
	if err != nil {
		t.Fatalf("ingest dual0: %v", err)
	}
	if dual0.Role != "primary" || dual0.JobID == "" {
		t.Fatalf("unexpected dual0 result: %+v", dual0)
	}

	dual1, err := svc.IngestStream(ctx, Meta{
		SchemaVersion:   SchemaVersion,
		SessionClientID: "desktop-sess-1",
		ChunkIndex:      new(1),
		IsFinalChunk:    new(true),
		SourceType:      "desktop_macos",
		SourceApp:       "tencent_meeting",
		ChannelLayout:   "dual_me_remote",
		Codec:           "wav",
		StartedAt:       "2026-12-12T09:05:00Z",
		EndedAt:         "2026-12-12T09:10:00Z",
		DurationMs:      new(int64(300000)),
		SHA256:          sha256Hex(dualWAV1),
	}, "desktop-1.wav", bytes.NewReader(dualWAV1))
	if err != nil {
		t.Fatalf("ingest dual1: %v", err)
	}
	if dual1.SessionID != dual0.SessionID || dual1.Role != "primary" || dual1.JobID == dual0.JobID {
		t.Fatalf("expected dual1 to append as primary chunk to %s, got %+v", dual0.SessionID, dual1)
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
	if monoRes.SessionID == dual0.SessionID || monoRes.Role != "primary" || monoRes.JobID == "" {
		t.Fatalf("expected overlapping mono to stay independent primary session, got %+v", monoRes)
	}

	var sessionCount, dualJobs int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessionCount)
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE session_id = ?`, dual0.SessionID).Scan(&dualJobs)
	if sessionCount != 2 || dualJobs != 2 {
		t.Fatalf("sessionCount=%d dualJobs=%d, want 2 and 2", sessionCount, dualJobs)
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

func TestIngestAppendChunkClearsDuplicateOfAndPreservesDismissed(t *testing.T) {
	ctx := t.Context()
	store, svc, _ := newTestEnv(t)

	wav0 := makeTestWAV(1, 16000, 2000, 0x61)
	wav1 := makeTestWAV(1, 16000, 2000, 0x62)

	res0, err := svc.IngestStream(ctx, Meta{
		SchemaVersion:   SchemaVersion,
		SessionClientID: "bean-multi-1",
		ChunkIndex:      new(0),
		IsFinalChunk:    new(false),
		SourceType:      "offline_bean",
		ChannelLayout:   "mono_mixed",
		Codec:           "wav",
		StartedAt:       "2026-12-14T08:00:00Z",
		EndedAt:         "2026-12-14T08:02:00Z",
		DurationMs:      new(int64(120000)),
		SHA256:          sha256Hex(wav0),
	}, "bean-0.wav", bytes.NewReader(wav0))
	if err != nil {
		t.Fatalf("ingest chunk 0: %v", err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE sessions
		SET status = 'done', duplicate_of_session_id = 'dual-primary', dedup_dismissed = 1
		WHERE id = ?
	`, res0.SessionID); err != nil {
		t.Fatalf("mark folded session: %v", err)
	}

	res1, err := svc.IngestStream(ctx, Meta{
		SchemaVersion:   SchemaVersion,
		SessionClientID: "bean-multi-1",
		ChunkIndex:      new(1),
		IsFinalChunk:    new(true),
		SourceType:      "offline_bean",
		ChannelLayout:   "mono_mixed",
		Codec:           "wav",
		StartedAt:       "2026-12-14T08:02:00Z",
		EndedAt:         "2026-12-14T08:04:00Z",
		DurationMs:      new(int64(120000)),
		SHA256:          sha256Hex(wav1),
	}, "bean-1.wav", bytes.NewReader(wav1))
	if err != nil {
		t.Fatalf("ingest chunk 1: %v", err)
	}
	if res1.SessionID != res0.SessionID {
		t.Fatalf("chunk 1 session=%q, want %q", res1.SessionID, res0.SessionID)
	}

	sess, err := store.GetSession(ctx, res0.SessionID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.Status != "queued" {
		t.Fatalf("status=%q, want queued", sess.Status)
	}
	if sess.DuplicateOfSessionID != "" {
		t.Fatalf("duplicate_of_session_id=%q, want cleared on new primary chunk", sess.DuplicateOfSessionID)
	}
	if !sess.DedupDismissed {
		t.Fatalf("dedup_dismissed=%v, want preserved true", sess.DedupDismissed)
	}
}

func TestIngestAppendChunkToDoneDualReevaluatesFoldedChild(t *testing.T) {
	ctx := t.Context()
	store, svc, _ := newTestEnv(t)

	wav0 := makeTestWAV(2, 16000, 2000, 0x71)
	wav1 := makeTestWAV(2, 16000, 2000, 0x72)

	res0, err := svc.IngestStream(ctx, Meta{
		SchemaVersion:   SchemaVersion,
		SessionClientID: "dual-multi-1",
		ChunkIndex:      new(0),
		IsFinalChunk:    new(false),
		SourceType:      "desktop_macos",
		ChannelLayout:   "dual_me_remote",
		Codec:           "wav",
		StartedAt:       "2026-12-14T09:00:00Z",
		EndedAt:         "2026-12-14T09:02:00Z",
		DurationMs:      new(int64(120000)),
		SHA256:          sha256Hex(wav0),
	}, "dual-0.wav", bytes.NewReader(wav0))
	if err != nil {
		t.Fatalf("ingest dual chunk 0: %v", err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE sessions SET status = 'done' WHERE id = ?
	`, res0.SessionID); err != nil {
		t.Fatalf("mark dual done: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (
			id, title, kind, duplicate_of_session_id, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at
		) VALUES (
			'bean-child-reopen', 'Bean Child', 'conversation', ?, 'offline_bean',
			'2026-12-14T09:00:00Z', '2026-12-14T09:02:00Z', 120000, 'done',
			'2026-12-14T09:02:00Z', '2026-12-14T09:02:00Z'
		)
	`, res0.SessionID); err != nil {
		t.Fatalf("seed folded bean child: %v", err)
	}

	if _, err := svc.IngestStream(ctx, Meta{
		SchemaVersion:   SchemaVersion,
		SessionClientID: "dual-multi-1",
		ChunkIndex:      new(1),
		IsFinalChunk:    new(true),
		SourceType:      "desktop_macos",
		ChannelLayout:   "dual_me_remote",
		Codec:           "wav",
		StartedAt:       "2026-12-14T09:02:00Z",
		EndedAt:         "2026-12-14T09:04:00Z",
		DurationMs:      new(int64(120000)),
		SHA256:          sha256Hex(wav1),
	}, "dual-1.wav", bytes.NewReader(wav1)); err != nil {
		t.Fatalf("ingest dual chunk 1: %v", err)
	}

	child, err := store.GetSession(ctx, "bean-child-reopen")
	if err != nil {
		t.Fatalf("GetSession bean-child-reopen: %v", err)
	}
	if child.DuplicateOfSessionID != "" {
		t.Fatalf("bean-child-reopen duplicate_of_session_id = %q, want empty after dual reopened to queued", child.DuplicateOfSessionID)
	}
}

func TestIngestSHA256DedupIgnoresFailedVoiceprintJob(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "ingest-vp.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	svc, err := NewService(store, filepath.Join(tmp, "archive"), nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	payload := []byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\x00\x00\x00\x00")
	meta := Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "offline_bean",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     "2026-12-14T10:00:00Z",
		DurationMs:    new(int64(1000)),
		SHA256:        sha256Hex(payload),
	}
	res1, err := svc.IngestStream(ctx, meta, "bean.wav", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("IngestStream first: %v", err)
	}

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status = 'done', stage = 'done' WHERE id = ?`, res1.JobID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
			VALUES ('j-vp-newer-failed', ?, ?, 'voiceprint', 'failed', 'failed', 3, 3, '2026-12-14T11:00:00Z', '2026-12-14T11:00:00Z')
		`, res1.SessionID, res1.AssetID)
		return err
	}); err != nil {
		t.Fatalf("seed done transcribe + failed voiceprint job: %v", err)
	}

	res2, err := svc.IngestStream(ctx, meta, "bean.wav", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("IngestStream dedup: %v", err)
	}
	if !res2.Deduplicated || res2.JobID != res1.JobID || res2.Status != "done" {
		t.Fatalf("SHA-256 dedup returned wrong job: got %+v, want transcribe job %q status done", res2, res1.JobID)
	}

	ro, ok, err := svc.lookupExistingReadOnly(ctx, meta.SHA256)
	if err != nil || !ok || ro.JobID != res1.JobID || ro.Status != "done" {
		t.Fatalf("lookupExistingReadOnly returned wrong job: got (%+v, %v, %v), want transcribe job %q status done", ro, ok, err, res1.JobID)
	}
}

func TestExternalWAVAutoTranscodeDedupAndArchiveIntegrity(t *testing.T) {
	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)

	wav := makeTestWAV(1, 16000, 3000, 0x39)
	origSHA := sha256Hex(wav)
	meta := Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "manual_import",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     "2026-12-15T10:00:00Z",
		DurationMs:    new(int64(3000)),
		SHA256:        origSHA,
	}

	res1, err := svc.IngestStream(ctx, meta, "external-recording.wav", bytes.NewReader(wav))
	if err != nil {
		t.Fatalf("first WAV ingest: %v", err)
	}
	if res1.Deduplicated {
		t.Fatalf("first ingest unexpectedly marked deduplicated: %+v", res1)
	}

	// Verify zero .wav files exist anywhere under archive/.
	var wavFiles, oggFiles []string
	if err := filepath.WalkDir(filepath.Join(dataDir, "archive"), func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		switch strings.ToLower(filepath.Ext(p)) {
		case ".wav":
			wavFiles = append(wavFiles, p)
		case ".ogg":
			oggFiles = append(oggFiles, p)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk archive: %v", err)
	}
	if len(wavFiles) != 0 {
		t.Fatalf("expected 0 .wav files in archive/, found: %v", wavFiles)
	}
	if len(oggFiles) != 1 {
		t.Fatalf("expected 1 .ogg file in archive/, found: %v", oggFiles)
	}

	asset, err := store.GetAudioAsset(ctx, res1.AssetID)
	if err != nil {
		t.Fatalf("GetAudioAsset: %v", err)
	}
	oggBytes, err := os.ReadFile(oggFiles[0])
	if err != nil {
		t.Fatalf("read archived ogg: %v", err)
	}
	oggSHA := sha256Hex(oggBytes)
	if asset.Codec != "ogg_opus" {
		t.Fatalf("asset.Codec = %q, want ogg_opus", asset.Codec)
	}
	if asset.SHA256 != origSHA {
		t.Fatalf("asset.SHA256 = %q, want original wav sha256 %q", asset.SHA256, origSHA)
	}
	if asset.ArchiveSHA256 != oggSHA || asset.ArchiveSHA256 == origSHA {
		t.Fatalf("asset.ArchiveSHA256 = %q, want distinct ogg sha256 %q", asset.ArchiveSHA256, oggSHA)
	}
	if asset.ByteSize != int64(len(oggBytes)) || asset.ByteSize >= int64(len(wav)) {
		t.Fatalf("asset.ByteSize = %d, want transcoded ogg size %d (< wav %d)", asset.ByteSize, len(oggBytes), len(wav))
	}

	intact, err := svc.IsAssetArchiveIntact(ctx, res1.AssetID)
	if err != nil || !intact {
		t.Fatalf("IsAssetArchiveIntact = (%v, %v), want (true, nil)", intact, err)
	}

	// Second upload of the same WAV must deduplicate without invoking ffmpeg.
	svcNoFFmpeg, err := NewService(store, filepath.Join(dataDir, "archive"), slog.New(slog.NewTextHandler(io.Discard, nil)), WithFFmpegBin("/nonexistent/ffmpeg-dedup-fast-path"))
	if err != nil {
		t.Fatalf("NewService(no-ffmpeg): %v", err)
	}
	res2, err := svcNoFFmpeg.IngestStream(ctx, meta, "external-recording.wav", bytes.NewReader(wav))
	if err != nil {
		t.Fatalf("second WAV ingest dedup: %v", err)
	}
	if !res2.Deduplicated || res2.AssetID != res1.AssetID || res2.SessionID != res1.SessionID || res2.JobID != res1.JobID {
		t.Fatalf("second WAV ingest = %+v, want deduplicated match for %+v", res2, res1)
	}

	// Corrupting the archived .ogg breaks integrity; re-uploading original WAV heals it.
	if err := os.WriteFile(oggFiles[0], []byte("corrupt"), 0o644); err != nil {
		t.Fatalf("corrupt archived ogg: %v", err)
	}
	intactCorrupt, err := svc.IsAssetArchiveIntact(ctx, res1.AssetID)
	if err != nil || intactCorrupt {
		t.Fatalf("IsAssetArchiveIntact(corrupt) = (%v, %v), want (false, nil)", intactCorrupt, err)
	}
	res3, err := svc.IngestStream(ctx, meta, "external-recording.wav", bytes.NewReader(wav))
	if err != nil || !res3.Deduplicated {
		t.Fatalf("heal re-upload = (%+v, %v), want deduplicated heal", res3, err)
	}
	intactHealed, err := svc.IsAssetArchiveIntact(ctx, res1.AssetID)
	if err != nil || !intactHealed {
		t.Fatalf("IsAssetArchiveIntact(healed) = (%v, %v), want (true, nil)", intactHealed, err)
	}
}

func TestSniffedRIFFWaveWithOpusMetaForcesTranscode(t *testing.T) {
	ctx := t.Context()
	store, svc, dataDir := newTestEnv(t)

	wav := makeTestWAV(1, 16000, 1500, 0x42)
	origSHA := sha256Hex(wav)
	res, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "manual_import",
		ChannelLayout: "mono_mixed",
		Codec:         "ogg_opus",
		StartedAt:     "2026-12-15T11:00:00Z",
		DurationMs:    new(int64(1500)),
		SHA256:        origSHA,
	}, "disguised.ogg", bytes.NewReader(wav))
	if err != nil {
		t.Fatalf("IngestStream disguised WAV: %v", err)
	}

	asset, err := store.GetAudioAsset(ctx, res.AssetID)
	if err != nil {
		t.Fatalf("GetAudioAsset: %v", err)
	}
	if asset.Codec != "ogg_opus" || !strings.HasSuffix(asset.StoragePath, ".ogg") {
		t.Fatalf("asset codec=%q path=%q, want ogg_opus/.ogg", asset.Codec, asset.StoragePath)
	}
	if asset.SHA256 != origSHA {
		t.Fatalf("asset.SHA256 = %q, want original wav sha %q", asset.SHA256, origSHA)
	}

	diskPath := filepath.Join(dataDir, filepath.FromSlash(asset.StoragePath))
	archived, err := os.ReadFile(diskPath)
	if err != nil {
		t.Fatalf("read archived ogg: %v", err)
	}
	if len(archived) <= 28 || string(archived[:4]) != "OggS" {
		t.Fatalf("expected transcoded OggS magic on disk, got len=%d magic=%q", len(archived), string(archived[:min(4, len(archived))]))
	}
	if bytes.Equal(archived, wav) || asset.ArchiveSHA256 == origSHA || asset.ArchiveSHA256 != sha256Hex(archived) {
		t.Fatalf("raw WAV bytes slipped into archive: archive_sha=%q orig_sha=%q disk_sha=%q", asset.ArchiveSHA256, origSHA, sha256Hex(archived))
	}

	intact, err := svc.IsAssetArchiveIntact(ctx, res.AssetID)
	if err != nil || !intact {
		t.Fatalf("IsAssetArchiveIntact = (%v, %v), want (true, nil)", intact, err)
	}

	// Re-uploading the same disguised WAV deduplicates cleanly.
	res2, err := svc.IngestStream(ctx, Meta{
		SchemaVersion: SchemaVersion,
		SourceType:    "manual_import",
		ChannelLayout: "mono_mixed",
		Codec:         "ogg_opus",
		StartedAt:     "2026-12-15T11:00:00Z",
		DurationMs:    new(int64(1500)),
		SHA256:        origSHA,
	}, "disguised.ogg", bytes.NewReader(wav))
	if err != nil || !res2.Deduplicated || res2.AssetID != res.AssetID {
		t.Fatalf("re-upload disguised WAV = (%+v, %v), want deduplicated match", res2, err)
	}
}
