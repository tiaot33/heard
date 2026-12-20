package pullsync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
)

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
	page = append(page, 0, 0, 0, 0)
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

func makeSyntheticOggOpus(channels uint8, sampleRate uint32, durationMs int, serial uint32) []byte {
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

	granule := uint64(max(1, durationMs)) * 48
	var out bytes.Buffer
	out.Write(makeOggPage(0x02, 0, serial, 0, opusHead[:]))
	out.Write(makeOggPage(0x00, 0, serial, 1, opusTags.Bytes()))
	out.Write(makeOggPage(0x04, granule, serial, 2, []byte{0xf8, 0xff, 0xfe}))
	return out.Bytes()
}

type fakeAdapter struct {
	name   string
	pollFn func(ctx context.Context, cursor string) (PollResult, error)
}

func (f *fakeAdapter) Name() string { return f.name }
func (f *fakeAdapter) Poll(ctx context.Context, cursor string) (PollResult, error) {
	return f.pollFn(ctx, cursor)
}

func newTestEnv(t *testing.T) (*db.Store, *ingest.Service) {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return store, svc
}

func TestRunnerSyncAdvancesCursorAndDeduplicatesWithoutRedownload(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)

	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	runner, err := NewRunner(RunnerConfig{
		Store:  store,
		Ingest: ingestSvc,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	wav1 := makeTestWAV(1, 16000, 2000, 0x11)
	wav2 := makeTestWAV(2, 16000, 3000, 0x22)
	var open1Count, open2Count atomic.Int32

	adapter := &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, cursor string) (PollResult, error) {
			switch cursor {
			case "":
				return PollResult{
					Items: []PulledRecording{
						{
							ExternalID:       "rec-1",
							DeviceName:       "plaud_note",
							Codec:            "wav",
							OriginalFilename: "rec-1.wav",
							StartedAt:        time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC),
							TitleHint:        "Morning Standup",
							Tags:             []string{"standup"},
							OpenAudio: func(context.Context) (io.ReadCloser, error) {
								open1Count.Add(1)
								return io.NopCloser(bytes.NewReader(wav1)), nil
							},
						},
					},
					NextCursor: "cur-1",
					HasMore:    true,
				}, nil
			case "cur-1":
				return PollResult{
					Items: []PulledRecording{
						{
							ExternalID:       "rec-1", // repeated item must be skipped without calling OpenAudio
							DeviceName:       "plaud_note",
							Codec:            "wav",
							OriginalFilename: "rec-1.wav",
							StartedAt:        time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC),
							OpenAudio: func(context.Context) (io.ReadCloser, error) {
								open1Count.Add(1)
								return io.NopCloser(bytes.NewReader(wav1)), nil
							},
						},
						{
							ExternalID:       "rec-2",
							Codec:            "wav",
							OriginalFilename: "rec-2.wav",
							StartedAt:        time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC),
							OpenAudio: func(context.Context) (io.ReadCloser, error) {
								open2Count.Add(1)
								return io.NopCloser(bytes.NewReader(wav2)), nil
							},
						},
					},
					NextCursor: "cur-2",
					HasMore:    false,
				}, nil
			default:
				return PollResult{NextCursor: cursor, HasMore: false}, nil
			}
		},
	}

	stats, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	if stats.Pages != 2 || stats.Ingested != 2 || stats.Skipped != 1 || stats.Cursor != "cur-2" {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if open1Count.Load() != 1 || open2Count.Load() != 1 {
		t.Fatalf("open counts = (%d, %d), want (1, 1)", open1Count.Load(), open2Count.Load())
	}

	cur, ok, err := store.GetPullSyncCursor(ctx, "plaud")
	if err != nil || !ok || cur.Cursor != "cur-2" || cur.LastError != "" {
		t.Fatalf("saved cursor = (%+v, %v, %v)", cur, ok, err)
	}

	// Verify external_source / external_id & layout on audio_assets.
	var srcType, devName, layout, extSrc, extID string
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT source_type, device_name, channel_layout, external_source, external_id
		FROM audio_assets
		WHERE external_source = 'plaud' AND external_id = 'rec-2'
	`).Scan(&srcType, &devName, &layout, &extSrc, &extID); err != nil {
		t.Fatalf("query rec-2 asset: %v", err)
	}
	if srcType != "offline_bean" || devName != "plaud" || layout != "stereo_mixed" || extSrc != "plaud" || extID != "rec-2" {
		t.Fatalf("unexpected rec-2 columns: (%q, %q, %q, %q, %q)", srcType, devName, layout, extSrc, extID)
	}
}

func TestRunnerPreservesCursorOnPartialFailureAndResumesCleanly(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)

	now := time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC)
	if err := store.SavePullSyncCursorSuccess(ctx, "anker", "cur-prev", now.Add(-time.Hour)); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}

	runner, err := NewRunner(RunnerConfig{
		Store:  store,
		Ingest: ingestSvc,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	wavA := makeTestWAV(1, 16000, 1500, 0x31)
	wavB := makeTestWAV(1, 16000, 1500, 0x32)
	var failSecond atomic.Bool
	failSecond.Store(true)
	var openACount, openBCount atomic.Int32
	var seenCursors []string

	adapter := &fakeAdapter{
		name: "anker",
		pollFn: func(_ context.Context, cursor string) (PollResult, error) {
			seenCursors = append(seenCursors, cursor)
			return PollResult{
				Items: []PulledRecording{
					{
						ExternalID:       "item-a",
						Codec:            "wav",
						OriginalFilename: "item-a.wav",
						StartedAt:        time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC),
						OpenAudio: func(context.Context) (io.ReadCloser, error) {
							openACount.Add(1)
							return io.NopCloser(bytes.NewReader(wavA)), nil
						},
					},
					{
						ExternalID:       "item-b",
						Codec:            "wav",
						OriginalFilename: "item-b.wav",
						StartedAt:        time.Date(2026, 12, 12, 10, 5, 0, 0, time.UTC),
						OpenAudio: func(context.Context) (io.ReadCloser, error) {
							openBCount.Add(1)
							if failSecond.Load() {
								return nil, errors.New("GET https://user:topsecret@api.anker.test/dl?access_token=tok_live_99999 failed: Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTYifQ.signature123456")
							}
							return io.NopCloser(bytes.NewReader(wavB)), nil
						},
					},
				},
				NextCursor: "cur-next",
				HasMore:    false,
			}, nil
		},
	}

	// First sync fails on item-b -> cursor MUST remain cur-prev and secrets MUST be scrubbed.
	stats1, syncErr := runner.SyncOnce(ctx, adapter)
	if syncErr == nil {
		t.Fatalf("expected SyncOnce to fail on item-b")
	}
	if stats1.Ingested != 1 || stats1.Cursor != "cur-prev" {
		t.Fatalf("unexpected failed sync stats: %+v", stats1)
	}

	cur, ok, err := store.GetPullSyncCursor(ctx, "anker")
	if err != nil || !ok {
		t.Fatalf("GetPullSyncCursor: ok=%v err=%v", ok, err)
	}
	if cur.Cursor != "cur-prev" {
		t.Fatalf("cursor advanced despite partial failure: got %q, want %q", cur.Cursor, "cur-prev")
	}
	for _, secret := range []string{"topsecret", "tok_live_99999", "eyJhbGciOiJIUzI1NiJ9", "signature123456"} {
		if strings.Contains(cur.LastError, secret) || strings.Contains(syncErr.Error(), secret) {
			t.Fatalf("secret %q leaked in last_error (%q) or returned error (%q)", secret, cur.LastError, syncErr.Error())
		}
	}

	// Retry after transient error resolves -> item-a is skipped via pull_sync_items without re-downloading,
	// item-b succeeds, and cursor advances to cur-next while clearing last_error.
	failSecond.Store(false)
	stats2, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("retry SyncOnce: %v", err)
	}
	if stats2.Skipped != 1 || stats2.Ingested != 1 || stats2.Cursor != "cur-next" {
		t.Fatalf("unexpected retry stats: %+v", stats2)
	}
	if openACount.Load() != 1 || openBCount.Load() != 2 {
		t.Fatalf("open counts = (%d, %d), want (1, 2)", openACount.Load(), openBCount.Load())
	}
	if len(seenCursors) != 2 || seenCursors[0] != "cur-prev" || seenCursors[1] != "cur-prev" {
		t.Fatalf("seenCursors = %v, want [cur-prev cur-prev]", seenCursors)
	}

	curAfter, _, err := store.GetPullSyncCursor(ctx, "anker")
	if err != nil {
		t.Fatalf("GetPullSyncCursor after recovery: %v", err)
	}
	if curAfter.Cursor != "cur-next" || curAfter.LastError != "" {
		t.Fatalf("unexpected cursor after recovery: %+v", curAfter)
	}
}

func TestSchedulerBoundedExponentialBackoffAndLogSanitization(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)

	clock := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	runner, err := NewRunner(RunnerConfig{
		Store:  store,
		Ingest: ingestSvc,
		Logger: logger,
		Now:    func() time.Time { return clock },
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	var shouldFail atomic.Bool
	shouldFail.Store(true)
	var pollCalls atomic.Int32

	adapter := &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, cursor string) (PollResult, error) {
			pollCalls.Add(1)
			if shouldFail.Load() {
				return PollResult{}, errors.New(`401 unauthorized: {"refresh_token":"rt_secret_abc","api_key":"sk-supersecret123456"}`)
			}
			return PollResult{NextCursor: "cur-ok"}, nil
		},
	}

	sched, err := NewScheduler(SchedulerConfig{
		Runner:         runner,
		Adapters:       []SourceAdapter{adapter},
		PollInterval:   time.Second,
		InitialBackoff: 10 * time.Second,
		MaxBackoff:     35 * time.Second,
		Logger:         logger,
		Now:            func() time.Time { return clock },
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}

	// Failure 1 -> 10s backoff.
	sched.Tick(ctx)
	if pollCalls.Load() != 1 || sched.ConsecutiveFailures("plaud") != 1 {
		t.Fatalf("after fail 1: calls=%d failures=%d", pollCalls.Load(), sched.ConsecutiveFailures("plaud"))
	}
	if got := sched.NextAttemptAt("plaud"); !got.Equal(clock.Add(10 * time.Second)) {
		t.Fatalf("nextAttempt after fail 1 = %v, want +10s", got)
	}

	// Still inside backoff window (+5s) -> skipped.
	clock = clock.Add(5 * time.Second)
	sched.Tick(ctx)
	if pollCalls.Load() != 1 {
		t.Fatalf("expected tick inside backoff window to be skipped; calls=%d", pollCalls.Load())
	}

	// Failure 2 at +10s -> 20s backoff.
	clock = clock.Add(5 * time.Second)
	sched.Tick(ctx)
	if pollCalls.Load() != 2 || sched.ConsecutiveFailures("plaud") != 2 {
		t.Fatalf("after fail 2: calls=%d failures=%d", pollCalls.Load(), sched.ConsecutiveFailures("plaud"))
	}
	if got := sched.NextAttemptAt("plaud"); !got.Equal(clock.Add(20 * time.Second)) {
		t.Fatalf("nextAttempt after fail 2 = %v, want +20s", got)
	}

	// Failure 3 at +20s -> 40s capped to MaxBackoff=35s.
	clock = clock.Add(20 * time.Second)
	sched.Tick(ctx)
	if pollCalls.Load() != 3 || sched.ConsecutiveFailures("plaud") != 3 {
		t.Fatalf("after fail 3: calls=%d failures=%d", pollCalls.Load(), sched.ConsecutiveFailures("plaud"))
	}
	if got := sched.NextAttemptAt("plaud"); !got.Equal(clock.Add(35 * time.Second)) {
		t.Fatalf("nextAttempt after fail 3 = %v, want capped +35s", got)
	}

	// Recovery at +35s -> resets consecutiveFailures and nextAttemptAt.
	shouldFail.Store(false)
	clock = clock.Add(35 * time.Second)
	sched.Tick(ctx)
	if pollCalls.Load() != 4 || sched.ConsecutiveFailures("plaud") != 0 || !sched.NextAttemptAt("plaud").IsZero() {
		t.Fatalf("after recovery: calls=%d failures=%d next=%v", pollCalls.Load(), sched.ConsecutiveFailures("plaud"), sched.NextAttemptAt("plaud"))
	}

	logs := logBuf.String()
	for _, secret := range []string{"rt_secret_abc", "sk-supersecret123456"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("secret %q leaked into scheduler logs: %s", secret, logs)
		}
	}
}

func TestRunnerGuardsStuckHasMorePagination(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)
	runner, err := NewRunner(RunnerConfig{
		Store:  store,
		Ingest: ingestSvc,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	var calls atomic.Int32
	adapter := &fakeAdapter{
		name: "buggy",
		pollFn: func(_ context.Context, cursor string) (PollResult, error) {
			calls.Add(1)
			return PollResult{NextCursor: cursor, HasMore: true}, nil
		},
	}

	if _, err := runner.SyncOnce(ctx, adapter); err == nil {
		t.Fatalf("expected error on stuck HasMore without cursor advancement")
	}
	if calls.Load() != 1 {
		t.Fatalf("expected single poll before aborting stuck pagination, got %d", calls.Load())
	}
}

func TestRunnerPulledRecordingMergesAsBackupWithDualTrackDesktop(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)

	startTS := time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)
	deskWAV := makeTestWAV(2, 16000, 10000, 0x71)
	deskRes, err := ingestSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "desktop_macos",
		SourceApp:     "feishu",
		DeviceName:    "macbook",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     startTS.Format(time.RFC3339),
		EndedAt:       startTS.Add(10 * time.Second).Format(time.RFC3339),
		DurationMs:    new(int64(10000)),
		SHA256:        sha256HexBytes(deskWAV),
	}, "desk.wav", bytes.NewReader(deskWAV))
	if err != nil {
		t.Fatalf("ingest desktop wav: %v", err)
	}

	beanWAV := makeTestWAV(1, 16000, 10000, 0x72)
	runner, err := NewRunner(RunnerConfig{
		Store:  store,
		Ingest: ingestSvc,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	adapter := &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{{
					ExternalID:       "plaud-overlap-1",
					DeviceName:       "plaud",
					Codec:            "wav",
					OriginalFilename: "plaud-overlap-1.wav",
					StartedAt:        startTS,
					OpenAudio: func(context.Context) (io.ReadCloser, error) {
						return io.NopCloser(bytes.NewReader(beanWAV)), nil
					},
				}},
				NextCursor: "cur-overlap",
			}, nil
		},
	}

	if _, err := runner.SyncOnce(ctx, adapter); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}

	var sessions int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessions)
	if sessions != 2 {
		t.Fatalf("sessions = %d, want 2", sessions)
	}
	var item db.PullSyncItem
	item, ok, err := store.GetPullSyncItem(ctx, "plaud", "plaud-overlap-1")
	if err != nil || !ok {
		t.Fatalf("GetPullSyncItem = (%+v, %v, %v)", item, ok, err)
	}
	if item.SessionID == "" || item.SessionID == deskRes.SessionID {
		t.Fatalf("pulled item session_id = %q, want distinct session from %q", item.SessionID, deskRes.SessionID)
	}
	var beanRole string
	_ = store.Reader().QueryRowContext(ctx, `SELECT role FROM audio_assets WHERE id = ?`, item.AssetID).Scan(&beanRole)
	if beanRole != "primary" {
		t.Fatalf("pulled bean role = %q, want primary", beanRole)
	}
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

type closeErrorReader struct {
	io.Reader
	closeErr error
}

func (r *closeErrorReader) Close() error { return r.closeErr }

func TestRunnerRejectsTruncatedWAVAndCloseErrorWithoutSkippingRetry(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)

	runner, err := NewRunner(RunnerConfig{
		Store:  store,
		Ingest: ingestSvc,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	fullWAV := makeTestWAV(1, 8000, 1000, 0x81) // 16,044 bytes
	truncatedWAV := fullWAV[:844]
	startTS := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	// Case 1: Truncated WAV with normal EOF must fail, preserve cursor, and NOT write pull_sync_items.
	truncAdapter := &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{{
					ExternalID:       "rec-trunc",
					Codec:            "wav",
					OriginalFilename: "rec-trunc.wav",
					StartedAt:        startTS,
					OpenAudio: func(context.Context) (io.ReadCloser, error) {
						return io.NopCloser(bytes.NewReader(truncatedWAV)), nil
					},
				}},
				NextCursor: "c1",
			}, nil
		},
	}
	if _, err := runner.SyncOnce(ctx, truncAdapter); err == nil {
		t.Fatalf("expected truncated WAV sync to fail")
	}
	if seen, _ := store.HasPullSyncItem(ctx, "plaud", "rec-trunc"); seen {
		t.Fatalf("truncated WAV must not be recorded in pull_sync_items")
	}
	if cur, ok, _ := store.GetPullSyncCursor(ctx, "plaud"); ok && cur.Cursor != "" {
		t.Fatalf("cursor advanced to %q on truncated WAV", cur.Cursor)
	}

	// Case 2: Stream Close() returns error -> must also fail without recording item or advancing cursor.
	closeErrAdapter := &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{{
					ExternalID:       "rec-trunc",
					Codec:            "wav",
					OriginalFilename: "rec-trunc.wav",
					StartedAt:        startTS,
					OpenAudio: func(context.Context) (io.ReadCloser, error) {
						return &closeErrorReader{Reader: bytes.NewReader(fullWAV), closeErr: errors.New("checksum mismatch on close")}, nil
					},
				}},
				NextCursor: "c1",
			}, nil
		},
	}
	if _, err := runner.SyncOnce(ctx, closeErrAdapter); err == nil {
		t.Fatalf("expected Close() error to fail sync")
	}
	if seen, _ := store.HasPullSyncItem(ctx, "plaud", "rec-trunc"); seen {
		t.Fatalf("close-error stream must not be recorded in pull_sync_items")
	}

	// Case 3: Complete retry with same ExternalID succeeds with full byte_size and advances cursor.
	completeAdapter := &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{{
					ExternalID:       "rec-trunc",
					Codec:            "wav",
					OriginalFilename: "rec-trunc.wav",
					StartedAt:        startTS,
					OpenAudio: func(context.Context) (io.ReadCloser, error) {
						return io.NopCloser(bytes.NewReader(fullWAV)), nil
					},
				}},
				NextCursor: "c2",
			}, nil
		},
	}
	stats, err := runner.SyncOnce(ctx, completeAdapter)
	if err != nil {
		t.Fatalf("complete retry SyncOnce: %v", err)
	}
	if stats.Ingested != 1 || stats.Skipped != 0 || stats.Cursor != "c2" {
		t.Fatalf("unexpected complete retry stats: %+v", stats)
	}
	var (
		byteSize         int64
		codec, sha, path string
	)
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT byte_size, codec, sha256, storage_path FROM audio_assets WHERE external_id = 'rec-trunc'
	`).Scan(&byteSize, &codec, &sha, &path); err != nil {
		t.Fatalf("query byte_size: %v", err)
	}
	if codec != "ogg_opus" || !strings.HasSuffix(path, ".ogg") || sha != sha256HexBytes(fullWAV) || byteSize <= 28 || byteSize >= int64(len(fullWAV)) {
		t.Fatalf("unexpected transcoded asset: byte_size=%d (wav=%d) codec=%q sha=%q path=%q", byteSize, len(fullWAV), codec, sha, path)
	}
}

func TestConcurrentRunnersCannotRegressAdvancedCursor(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)

	// Two separate Runner instances sharing the same DB simulate cross-instance overlap.
	runnerA, err := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatalf("NewRunner A: %v", err)
	}
	runnerB, err := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatalf("NewRunner B: %v", err)
	}

	wav1 := makeTestWAV(1, 8000, 1000, 0x91)
	wav2 := makeTestWAV(1, 8000, 1000, 0x92)
	enteredSlow := make(chan struct{})
	releaseSlow := make(chan struct{})

	slowAdapter := &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{{
					ExternalID:       "rec-1",
					Codec:            "wav",
					OriginalFilename: "rec-1.wav",
					StartedAt:        time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC),
					OpenAudio: func(context.Context) (io.ReadCloser, error) {
						close(enteredSlow)
						<-releaseSlow
						return io.NopCloser(bytes.NewReader(wav1)), nil
					},
				}},
				NextCursor: "c1",
			}, nil
		},
	}

	fastAdapter := &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{{
					ExternalID:       "rec-1",
					Codec:            "wav",
					OriginalFilename: "rec-1.wav",
					StartedAt:        time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC),
					OpenAudio: func(context.Context) (io.ReadCloser, error) {
						return io.NopCloser(bytes.NewReader(wav2)), nil
					},
				}},
				NextCursor: "c2",
			}, nil
		},
	}

	var slowErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		_, slowErr = runnerA.SyncOnce(ctx, slowAdapter)
	})

	<-enteredSlow
	if _, err := runnerB.SyncOnce(ctx, fastAdapter); err != nil {
		t.Fatalf("fast runner failed: %v", err)
	}
	close(releaseSlow)
	wg.Wait()

	if !errors.Is(slowErr, db.ErrPullSyncCursorConflict) {
		t.Fatalf("slow runner err = %v, want ErrPullSyncCursorConflict", slowErr)
	}
	cur, ok, err := store.GetPullSyncCursor(ctx, "plaud")
	if err != nil || !ok || cur.Cursor != "c2" || cur.LastError != "" {
		t.Fatalf("cursor regressed or clobbered: %+v ok=%v err=%v", cur, ok, err)
	}
	var assets, items int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets`).Scan(&assets)
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pull_sync_items`).Scan(&items)
	if assets != 1 || items != 1 {
		t.Fatalf("assets=%d items=%d, want 1 and 1 (atomic external_id dedup)", assets, items)
	}
}

func TestUntimestampedPullsDoNotMergeAndEndedAtComputesStart(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)
	frozenNow := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	runner, err := NewRunner(RunnerConfig{
		Store:  store,
		Ingest: ingestSvc,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return frozenNow },
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	wav1 := makeTestWAV(1, 8000, 2000, 0xa1)
	wav2 := makeTestWAV(1, 8000, 2000, 0xa2)
	wav3 := makeTestWAV(1, 8000, 1000, 0xa3)
	endedAt3 := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)

	adapter := &fakeAdapter{
		name: "anker",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{
					{
						ExternalID:       "notime-1",
						Codec:            "wav",
						OriginalFilename: "clip_one.wav",
						OpenAudio:        func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(wav1)), nil },
					},
					{
						ExternalID:       "notime-2",
						Codec:            "wav",
						OriginalFilename: "clip_two.wav",
						OpenAudio:        func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(wav2)), nil },
					},
					{
						ExternalID:       "endonly-3",
						Codec:            "wav",
						OriginalFilename: "clip_three.wav",
						EndedAt:          &endedAt3,
						DurationMs:       new(int64(1000)),
						OpenAudio:        func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(wav3)), nil },
					},
				},
				NextCursor: "c1",
			}, nil
		},
	}

	stats, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	if stats.Ingested != 3 {
		t.Fatalf("Ingested = %d, want 3", stats.Ingested)
	}

	var sessions, jobs int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessions)
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs`).Scan(&jobs)
	if sessions != 3 || jobs != 3 {
		t.Fatalf("sessions=%d jobs=%d, want 3 and 3 (untrusted download times must not merge)", sessions, jobs)
	}

	var started3 string
	_ = store.Reader().QueryRowContext(ctx, `SELECT started_at FROM audio_assets WHERE external_id = 'endonly-3'`).Scan(&started3)
	if ts, err := time.Parse(time.RFC3339Nano, started3); err != nil || !ts.Equal(endedAt3.Add(-time.Second)) {
		t.Fatalf("endonly-3 started_at = %q, want %s", started3, endedAt3.Add(-time.Second).Format(time.RFC3339))
	}
}

func TestSanitizationScrubsURLsCookiesSpacedSecretsAndSensitiveExternalID(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	runner, err := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: logger})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	sensitiveExtID := "https://cdn.vendor.test/PRIVATE_ID?code=TEMP_CODE"
	adapter := &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{{
					ExternalID: sensitiveExtID,
					Codec:      "wav",
					OpenAudio: func(context.Context) (io.ReadCloser, error) {
						return nil, errors.New(`GET https://dl.vendor.test/files/PRIVATE_PATH?key=SAMPLE_VALUE failed\nCookie: session=SAMPLE_SESSION\n{"client_secret": "value two"}`)
					},
				}},
				NextCursor: "c1",
			}, nil
		},
	}

	_, syncErr := runner.SyncOnce(ctx, adapter)
	if syncErr == nil {
		t.Fatalf("expected sync error")
	}
	cur, _, _ := store.GetPullSyncCursor(ctx, "plaud")
	combined := syncErr.Error() + "\n" + cur.LastError + "\n" + logBuf.String()
	for _, secret := range []string{"PRIVATE_PATH", "SAMPLE_VALUE", "SAMPLE_SESSION", "value two", "PRIVATE_ID", "TEMP_CODE"} {
		if strings.Contains(combined, secret) {
			t.Fatalf("secret %q leaked in output:\n%s", secret, combined)
		}
	}
}

func TestRunnerSessionAbsorbUpdatesPullSyncItemAndHealsMissingArchive(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Verify store mismatch is rejected.
	otherStore, err := db.Open(ctx, filepath.Join(t.TempDir(), "other.db"))
	if err != nil {
		t.Fatalf("db.Open other: %v", err)
	}
	t.Cleanup(func() { _ = otherStore.Close() })
	if _, err := NewRunner(RunnerConfig{Store: otherStore, Ingest: ingestSvc}); err == nil {
		t.Fatalf("expected NewRunner to reject mismatched Store and Ingest.Store()")
	}

	runner, err := NewRunner(RunnerConfig{
		Store:  store,
		Ingest: ingestSvc,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	base := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	wavA := makeTestWAV(1, 8000, 1000, 0xb1)
	wavB := makeTestWAV(1, 8000, 1000, 0xb2)
	wavBridge := makeTestWAV(1, 8000, 3000, 0xb3)

	// Bridge [0,1), [2,3), [0,3) -> absorbSession must update pull_sync_items.session_id.
	bridgeAdapter := &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{
					{
						ExternalID: "a", Codec: "wav", OriginalFilename: "a.wav", StartedAt: base,
						OpenAudio: func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(wavA)), nil },
					},
					{
						ExternalID: "b", Codec: "wav", OriginalFilename: "b.wav", StartedAt: base.Add(2 * time.Second),
						OpenAudio: func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(wavB)), nil },
					},
					{
						ExternalID: "bridge", Codec: "wav", OriginalFilename: "bridge.wav", StartedAt: base,
						OpenAudio: func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(wavBridge)), nil },
					},
				},
				NextCursor: "c-bridge",
			}, nil
		},
	}
	if _, err := runner.SyncOnce(ctx, bridgeAdapter); err != nil {
		t.Fatalf("bridge SyncOnce: %v", err)
	}

	for _, id := range []string{"a", "b", "bridge"} {
		item, ok, err := store.GetPullSyncItem(ctx, "plaud", id)
		if err != nil || !ok {
			t.Fatalf("GetPullSyncItem(%s): ok=%v err=%v", id, ok, err)
		}
		if item.SessionID == "" || item.AssetID == "" {
			t.Fatalf("item %q missing session/asset id: %+v", id, item)
		}
	}

	// Remove archive file for item "a" and replay -> must re-download and heal the missing archive.
	var storagePath string
	if err := store.Reader().QueryRowContext(ctx, `SELECT storage_path FROM audio_assets WHERE external_id = 'a'`).Scan(&storagePath); err != nil {
		t.Fatalf("query storage_path: %v", err)
	}
	archiveAbs := filepath.Join(dataDir, filepath.FromSlash(storagePath))
	if err := os.Remove(archiveAbs); err != nil {
		t.Fatalf("remove archive to simulate loss: %v", err)
	}

	var healedOpens atomic.Int32
	healAdapter := &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{{
					ExternalID: "a", Codec: "wav", OriginalFilename: "a.wav", StartedAt: base,
					OpenAudio: func(context.Context) (io.ReadCloser, error) {
						healedOpens.Add(1)
						return io.NopCloser(bytes.NewReader(wavA)), nil
					},
				}},
				NextCursor: "c-heal",
			}, nil
		},
	}
	if _, err := runner.SyncOnce(ctx, healAdapter); err != nil {
		t.Fatalf("heal SyncOnce: %v", err)
	}
	if healedOpens.Load() != 1 {
		t.Fatalf("expected missing archive to trigger 1 healing download, got %d", healedOpens.Load())
	}
	if _, err := os.Stat(archiveAbs); err != nil {
		t.Fatalf("expected healed archive at %s: %v", archiveAbs, err)
	}
}

func TestRunnerCancelsBlockingPipePreservesRawIDAndDetectsCursorCycle(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)
	runner, err := NewRunner(RunnerConfig{
		Store:  store,
		Ingest: ingestSvc,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	// P3 #19: Blocking io.Pipe must unblock promptly on ctx cancel.
	pr, pw := io.Pipe()
	defer pw.Close()
	go func() { _, _ = pw.Write([]byte("RIFF\x00\x00\x00\x00WAVE")) }()

	blockCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := runner.SyncOnce(blockCtx, &fakeAdapter{
			name: "blocking",
			pollFn: func(_ context.Context, _ string) (PollResult, error) {
				return PollResult{
					Items: []PulledRecording{{
						ExternalID: "blk-1", Codec: "wav", OriginalFilename: "blk.wav",
						OpenAudio: func(context.Context) (io.ReadCloser, error) { return pr, nil },
					}},
					NextCursor: "c1",
				}, nil
			},
		})
		done <- err
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("SyncOnce stayed blocked after context cancellation")
	}

	// P3 #20: Raw external IDs "a" and " a" must remain distinct.
	wavA := makeTestWAV(1, 8000, 1000, 0xc1)
	wavSpaceA := makeTestWAV(1, 8000, 1000, 0xc2)
	stats, err := runner.SyncOnce(ctx, &fakeAdapter{
		name: "rawid",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{
					{
						ExternalID: "a", Codec: "wav", OriginalFilename: "a.wav",
						StartedAt: time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC),
						OpenAudio: func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(wavA)), nil },
					},
					{
						ExternalID: " a", Codec: "wav", OriginalFilename: "space_a.wav",
						StartedAt: time.Date(2026, 12, 12, 16, 10, 0, 0, time.UTC),
						OpenAudio: func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(wavSpaceA)), nil },
					},
				},
				NextCursor: "c-raw",
			}, nil
		},
	})
	if err != nil || stats.Ingested != 2 || stats.Skipped != 0 {
		t.Fatalf("rawid stats = (%+v, %v), want Ingested=2 Skipped=0", stats, err)
	}

	// P3 #21: Multi-page cursor cycle ("" -> "A" -> "B" -> "A") must abort with error.
	var cyclePolls atomic.Int32
	_, cycleErr := runner.SyncOnce(ctx, &fakeAdapter{
		name: "cyclic",
		pollFn: func(_ context.Context, cursor string) (PollResult, error) {
			cyclePolls.Add(1)
			switch cursor {
			case "":
				return PollResult{NextCursor: "A", HasMore: true}, nil
			case "A":
				return PollResult{NextCursor: "B", HasMore: true}, nil
			default:
				return PollResult{NextCursor: "A", HasMore: true}, nil
			}
		},
	})
	if cycleErr == nil {
		t.Fatalf("expected cyclic pagination error")
	}
	if cyclePolls.Load() != 3 {
		t.Fatalf("expected 3 polls before cycle detection, got %d", cyclePolls.Load())
	}
	cur, _, _ := store.GetPullSyncCursor(ctx, "cyclic")
	if cur.Cursor != "B" || cur.LastError == "" {
		t.Fatalf("unexpected cyclic cursor state: %+v", cur)
	}
}

func TestRunnerAtomicRollbackSharedLocationAndCursorErrorLogging(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)

	shanghai := time.FixedZone("CST", 8*3600)
	runner, err := NewRunner(RunnerConfig{
		Store:    store,
		Ingest:   ingestSvc,
		Location: shanghai,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	// P2 #16: Timezone-less filename uses configured Location (+08:00), matching Watcher.
	wavLoc := makeTestWAV(1, 8000, 1000, 0xd1)
	if _, err := runner.SyncOnce(ctx, &fakeAdapter{
		name: "locsrc",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{{
					ExternalID:       "loc-1",
					Codec:            "wav",
					OriginalFilename: "REC_20261201_103000.wav",
					OpenAudio:        func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(wavLoc)), nil },
				}},
				NextCursor: "c-loc",
			}, nil
		},
	}); err != nil {
		t.Fatalf("locsrc SyncOnce: %v", err)
	}
	var gotStarted string
	_ = store.Reader().QueryRowContext(ctx, `SELECT started_at FROM audio_assets WHERE external_id = 'loc-1'`).Scan(&gotStarted)
	wantTS := time.Date(2026, 12, 1, 2, 30, 0, 0, time.UTC)
	if parsed, err := time.Parse(time.RFC3339Nano, gotStarted); err != nil || !parsed.Equal(wantTS) {
		t.Fatalf("loc-1 started_at = %q, want %s", gotStarted, wantTS.Format(time.RFC3339))
	}

	// P2 #6: Trigger failing pull_sync_items INSERT rolls back audio_assets atomically (no orphan asset).
	if _, err := store.Writer().ExecContext(ctx, `
		CREATE TRIGGER fail_pull_sync_item_insert BEFORE INSERT ON pull_sync_items
		WHEN NEW.source_name = 'atomicfail'
		BEGIN SELECT RAISE(ABORT, 'injected pull_sync_items failure'); END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	wavFail := makeTestWAV(1, 8000, 1000, 0xd2)
	if _, err := runner.SyncOnce(ctx, &fakeAdapter{
		name: "atomicfail",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{{
					ExternalID:       "af-1",
					Codec:            "wav",
					OriginalFilename: "af-1.wav",
					StartedAt:        time.Date(2026, 12, 12, 17, 0, 0, 0, time.UTC),
					OpenAudio:        func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(wavFail)), nil },
				}},
				NextCursor: "c-af",
			}, nil
		},
	}); err == nil {
		t.Fatalf("expected atomicfail SyncOnce to fail")
	}
	var afAssets int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets WHERE external_source = 'atomicfail'`).Scan(&afAssets)
	if afAssets != 0 {
		t.Fatalf("expected rolled-back audio_assets = 0 on pull_sync_items failure, got %d", afAssets)
	}

	// P3 #22: Cursor update failure records sanitized last_error while preserving old cursor.
	if err := store.SavePullSyncCursorSuccess(ctx, "curfail", "A", time.Date(2026, 12, 12, 17, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("seed curfail cursor: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		CREATE TRIGGER fail_cursor_advance BEFORE UPDATE OF cursor ON pull_sync_cursors
		WHEN NEW.source_name = 'curfail' AND NEW.cursor != OLD.cursor
		BEGIN SELECT RAISE(ABORT, 'injected cursor advance failure'); END;
	`); err != nil {
		t.Fatalf("create cursor trigger: %v", err)
	}
	if _, err := runner.SyncOnce(ctx, &fakeAdapter{
		name: "curfail",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{NextCursor: "B"}, nil
		},
	}); err == nil {
		t.Fatalf("expected curfail SyncOnce to fail on cursor advance")
	}
	cur, ok, err := store.GetPullSyncCursor(ctx, "curfail")
	if err != nil || !ok || cur.Cursor != "A" || cur.LastError == "" {
		t.Fatalf("curfail cursor = (%+v, %v, %v), want cursor=A with non-empty last_error", cur, ok, err)
	}
}

func TestUntimestampedSessionsNeverReverseMergedByTimestampedOrDesktopAudio(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)
	frozenNow := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	runner, err := NewRunner(RunnerConfig{
		Store:  store,
		Ingest: ingestSvc,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return frozenNow },
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	wav1 := makeTestWAV(1, 8000, 2000, 0xe1)
	wav2 := makeTestWAV(1, 8000, 2000, 0xe2)
	wavReal := makeTestWAV(1, 8000, 2000, 0xe3)

	// Scenario 1: Pull two untimestamped memos + one real timestamped recording at frozenNow.
	adapter := &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{
					{
						ExternalID: "notime-1", Codec: "wav", OriginalFilename: "memo1.wav",
						OpenAudio: func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(wav1)), nil },
					},
					{
						ExternalID: "notime-2", Codec: "wav", OriginalFilename: "memo2.wav",
						OpenAudio: func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(wav2)), nil },
					},
					{
						ExternalID: "real-now-3", Codec: "wav", OriginalFilename: "real3.wav", StartedAt: frozenNow,
						OpenAudio: func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(wavReal)), nil },
					},
				},
				NextCursor: "c1",
			}, nil
		},
	}
	stats, err := runner.SyncOnce(ctx, adapter)
	if err != nil || stats.Ingested != 3 {
		t.Fatalf("SyncOnce = (%+v, %v), want Ingested=3", stats, err)
	}

	// Scenario 2: Desktop dual_me_remote meeting overlapping frozenNow (09:58..10:03) uploads afterward.
	// It MUST merge with real-now-3 (trusted timestamp), NOT absorb or prune jobs of notime-1 / notime-2!
	deskWAV := makeTestWAV(2, 16000, 5000, 0xe4)
	if _, err := ingestSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "desktop_macos",
		SourceApp:     "tencent_meeting",
		DeviceName:    "macbook",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     frozenNow.Add(-2 * time.Minute).Format(time.RFC3339),
		EndedAt:       frozenNow.Add(3 * time.Minute).Format(time.RFC3339),
		DurationMs:    new(int64(300_000)),
		SHA256:        sha256HexBytes(deskWAV),
	}, "desk.wav", bytes.NewReader(deskWAV)); err != nil {
		t.Fatalf("ingest desktop wav: %v", err)
	}

	var sessions, jobs int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessions)
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs`).Scan(&jobs)
	if sessions != 4 || jobs != 4 {
		t.Fatalf("sessions=%d jobs=%d, want 4 and 4", sessions, jobs)
	}
	for _, extID := range []string{"notime-1", "notime-2"} {
		var role string
		var jobCount, tsTrusted int
		if err := store.Reader().QueryRowContext(ctx, `
			SELECT a.role, s.timestamp_trusted, (SELECT COUNT(*) FROM jobs j WHERE j.asset_id = a.id)
			FROM audio_assets a
			JOIN sessions s ON s.id = a.session_id
			WHERE a.external_id = ?
		`, extID).Scan(&role, &tsTrusted, &jobCount); err != nil {
			t.Fatalf("query %s: %v", extID, err)
		}
		if role != "primary" || tsTrusted != 0 || jobCount != 1 {
			t.Fatalf("%s role=%q tsTrusted=%d jobs=%d, want primary, 0, 1", extID, role, tsTrusted, jobCount)
		}
	}
	var realTrusted int
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT s.timestamp_trusted
		FROM audio_assets a
		JOIN sessions s ON s.id = a.session_id
		WHERE a.external_id = 'real-now-3'
	`).Scan(&realTrusted); err != nil || realTrusted != 1 {
		t.Fatalf("real-now-3 timestamp_trusted = (%d, %v), want (1, nil)", realTrusted, err)
	}
}

func TestRunnerRejects10ByteWAVTruncatedM4AAndExpectedMismatch(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)
	runner, err := NewRunner(RunnerConfig{
		Store:  store,
		Ingest: ingestSvc,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	// 1. 10-byte truncated WAV header must fail without advancing cursor; complete retry succeeds.
	fullWAV := makeTestWAV(1, 8000, 1000, 0xf1)
	startTS := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	if _, err := runner.SyncOnce(ctx, &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{{
					ExternalID: "wav-10b", Codec: "wav", OriginalFilename: "wav-10b.wav", StartedAt: startTS,
					OpenAudio: func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(fullWAV[:10])), nil },
				}},
				NextCursor: "c1",
			}, nil
		},
	}); err == nil {
		t.Fatalf("expected 10-byte WAV header to fail")
	}
	if seen, _ := store.HasPullSyncItem(ctx, "plaud", "wav-10b"); seen {
		t.Fatalf("10-byte WAV must not write pull_sync_items")
	}

	// 2. ExpectedBytes & ExpectedSHA256 mismatch must fail before ingest; matching values succeed.
	wrongSize := int64(len(fullWAV) + 100)
	if _, err := runner.SyncOnce(ctx, &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{{
					ExternalID: "wav-10b", Codec: "wav", OriginalFilename: "wav-10b.wav", StartedAt: startTS,
					ExpectedBytes: &wrongSize,
					OpenAudio:     func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(fullWAV)), nil },
				}},
				NextCursor: "c1",
			}, nil
		},
	}); err == nil {
		t.Fatalf("expected ExpectedBytes mismatch to fail")
	}
	if _, err := runner.SyncOnce(ctx, &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{{
					ExternalID: "wav-10b", Codec: "wav", OriginalFilename: "wav-10b.wav", StartedAt: startTS,
					ExpectedSHA256: "0000000000000000000000000000000000000000000000000000000000000000",
					OpenAudio:      func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(fullWAV)), nil },
				}},
				NextCursor: "c1",
			}, nil
		},
	}); err == nil {
		t.Fatalf("expected ExpectedSHA256 mismatch to fail")
	}

	exactSize := int64(len(fullWAV))
	stats, err := runner.SyncOnce(ctx, &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{{
					ExternalID: "wav-10b", Codec: "wav", OriginalFilename: "wav-10b.wav", StartedAt: startTS,
					ExpectedBytes:  &exactSize,
					ExpectedSHA256: sha256HexBytes(fullWAV),
					OpenAudio:      func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(fullWAV)), nil },
				}},
				NextCursor: "c2",
			}, nil
		},
	})
	if err != nil || stats.Ingested != 1 || stats.Cursor != "c2" {
		t.Fatalf("complete WAV retry = (%+v, %v), want Ingested=1 Cursor=c2", stats, err)
	}

	// 3. Truncated M4A (missing moov atom) must fail when ffprobe is present; complete M4A retry succeeds.
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		return
	}
	m4aPath := filepath.Join(t.TempDir(), "plaud.m4a")
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=16000:duration=2",
		"-c:a", "aac",
		"-metadata", "creation_time=2026-12-12T09:00:00Z",
		m4aPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate m4a: %v (%s)", err, string(out))
	}
	m4aBytes, err := os.ReadFile(m4aPath)
	if err != nil {
		t.Fatalf("read m4a: %v", err)
	}

	if _, err := runner.SyncOnce(ctx, &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{{
					ExternalID: "m4a-trunc", Codec: "m4a", OriginalFilename: "plaud.m4a",
					OpenAudio: func(context.Context) (io.ReadCloser, error) {
						return io.NopCloser(bytes.NewReader(m4aBytes[:len(m4aBytes)/3])), nil
					},
				}},
				NextCursor: "c3",
			}, nil
		},
	}); err == nil {
		t.Fatalf("expected truncated M4A to fail")
	}
	if seen, _ := store.HasPullSyncItem(ctx, "plaud", "m4a-trunc"); seen {
		t.Fatalf("truncated M4A must not write pull_sync_items")
	}

	m4aStats, err := runner.SyncOnce(ctx, &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{{
					ExternalID: "m4a-trunc", Codec: "m4a", OriginalFilename: "plaud.m4a",
					OpenAudio: func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(m4aBytes)), nil },
				}},
				NextCursor: "c4",
			}, nil
		},
	})
	if err != nil || m4aStats.Ingested != 1 || m4aStats.Cursor != "c4" {
		t.Fatalf("complete M4A retry = (%+v, %v), want Ingested=1 Cursor=c4", m4aStats, err)
	}
}

func TestSanitizationEscapedJSONSingleQuotesNonHTTPURLsDBErrorsAndIdempotency(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)

	var logBuf bytes.Buffer
	runner, err := NewRunner(RunnerConfig{
		Store:  store,
		Ingest: ingestSvc,
		Logger: slog.New(slog.NewTextHandler(&logBuf, nil)),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	// 1. %q-escaped JSON secrets, single-quoted spaced secrets, and wss:// URL with userinfo+path+ticket.
	escapedResp := `{"access_token":"TOK_ESCAPED_SECRET","client_secret":"escaped value two"}`
	_, syncErr1 := runner.SyncOnce(ctx, &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{}, errors.New(
				"oauth refresh 401: " + `"` + strings.ReplaceAll(escapedResp, `"`, `\"`) + `"` +
					" | 'password': 'single value two'" +
					" | wss://user:WSS_SECRET_PASS@live.vendor.test/private/ROOM_PATH?ticket=WSS_TICKET",
			)
		},
	})
	if syncErr1 == nil {
		t.Fatalf("expected error from adapter")
	}
	cur1, _, _ := store.GetPullSyncCursor(ctx, "plaud")
	combined1 := syncErr1.Error() + "\n" + cur1.LastError + "\n" + logBuf.String()
	for _, secret := range []string{"TOK_ESCAPED_SECRET", "escaped value two", "single value two", "WSS_SECRET_PASS", "ROOM_PATH", "WSS_TICKET"} {
		if strings.Contains(combined1, secret) {
			t.Fatalf("secret %q leaked in output:\n%s", secret, combined1)
		}
	}

	// 2. Relative sensitive ExternalID in DB error & empty OriginalFilename must not leak.
	if _, err := store.Writer().ExecContext(ctx, `
		CREATE TRIGGER fail_sensitive_ext BEFORE INSERT ON pull_sync_items
		WHEN NEW.source_name = 'dbsecret'
		BEGIN SELECT RAISE(ABORT, 'trigger failed for item'); END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	wav := makeTestWAV(1, 8000, 1000, 0xf2)
	relExtID := "files/PRIVATE_CAPABILITY_PATH?download_ticket=TEMP_DL_TICKET"
	_, syncErr2 := runner.SyncOnce(ctx, &fakeAdapter{
		name: "dbsecret",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{{
					ExternalID: relExtID,
					Codec:      "wav",
					StartedAt:  time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC),
					OpenAudio:  func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(wav)), nil },
				}},
				NextCursor: "c1",
			}, nil
		},
	})
	if syncErr2 == nil {
		t.Fatalf("expected dbsecret trigger error")
	}
	cur2, _, _ := store.GetPullSyncCursor(ctx, "dbsecret")
	combined2 := syncErr2.Error() + "\n" + cur2.LastError + "\n" + logBuf.String()
	for _, secret := range []string{"PRIVATE_CAPABILITY_PATH", "TEMP_DL_TICKET"} {
		if strings.Contains(combined2, secret) {
			t.Fatalf("relative external_id secret %q leaked:\n%s", secret, combined2)
		}
	}

	// 3. Double sanitization must be idempotent (no extra trailing ']').
	once := SanitizeErrorMessage("key=secret_val token=tok_val")
	twice := SanitizeErrorMessage(once)
	if twice != once || strings.Contains(twice, "]]") {
		t.Fatalf("double sanitization not idempotent: once=%q twice=%q", once, twice)
	}

	// 4. Slow concurrent failure must not clobber last_error after fast runner advanced version (P3-3).
	runnerFast, _ := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	entered := make(chan struct{})
	release := make(chan struct{})
	var slowErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		_, slowErr = runner.SyncOnce(ctx, &fakeAdapter{
			name: "verguard",
			pollFn: func(_ context.Context, _ string) (PollResult, error) {
				return PollResult{
					Items: []PulledRecording{{
						ExternalID: "v-1", Codec: "wav", OriginalFilename: "v1.wav",
						StartedAt: time.Date(2026, 12, 12, 19, 0, 0, 0, time.UTC),
						OpenAudio: func(context.Context) (io.ReadCloser, error) {
							close(entered)
							<-release
							return nil, errors.New("stale upstream timeout")
						},
					}},
					NextCursor: "c1",
				}, nil
			},
		})
	})
	<-entered
	if _, err := runnerFast.SyncOnce(ctx, &fakeAdapter{
		name:   "verguard",
		pollFn: func(_ context.Context, _ string) (PollResult, error) { return PollResult{NextCursor: "c2"}, nil },
	}); err != nil {
		t.Fatalf("fast runner failed: %v", err)
	}
	close(release)
	wg.Wait()
	if slowErr == nil {
		t.Fatalf("expected slow runner to fail")
	}
	vgCur, _, _ := store.GetPullSyncCursor(ctx, "verguard")
	if vgCur.Cursor != "c2" || vgCur.LastError != "" {
		t.Fatalf("stale slow failure clobbered verguard cursor/last_error: %+v", vgCur)
	}
}

func TestSchedulerIndependentPollIntervalsAndIsolatedBackoff(t *testing.T) {
	store, ingestSvc := newTestEnv(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	runner, err := NewRunner(RunnerConfig{
		Store:  store,
		Ingest: ingestSvc,
		Logger: logger,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	var fastCalls, slowCalls, failingCalls atomic.Int32
	fastAdapter := &fakeAdapter{
		name: "plaud",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			fastCalls.Add(1)
			return PollResult{NextCursor: "fast-cur"}, nil
		},
	}
	slowAdapter := &fakeAdapter{
		name: "anker_lark",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			slowCalls.Add(1)
			return PollResult{NextCursor: "slow-cur"}, nil
		},
	}
	failingAdapter := &fakeAdapter{
		name: "flaky",
		pollFn: func(_ context.Context, _ string) (PollResult, error) {
			failingCalls.Add(1)
			return PollResult{}, errors.New("upstream unavailable")
		},
	}

	sched, err := NewScheduler(SchedulerConfig{
		Runner: runner,
		Schedules: []AdapterSchedule{
			{Adapter: fastAdapter, PollInterval: 20 * time.Millisecond},
			{Adapter: slowAdapter, PollInterval: 220 * time.Millisecond},
			{Adapter: failingAdapter, PollInterval: 20 * time.Millisecond},
		},
		InitialBackoff: 150 * time.Millisecond,
		MaxBackoff:     600 * time.Millisecond,
		Logger:         logger,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}

	if got := sched.PollInterval("plaud"); got != 20*time.Millisecond {
		t.Fatalf("plaud PollInterval = %v, want 20ms", got)
	}
	if got := sched.PollInterval("anker_lark"); got != 220*time.Millisecond {
		t.Fatalf("anker_lark PollInterval = %v, want 220ms", got)
	}

	runCtx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		sched.Run(runCtx)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fastCalls.Load() >= 5 && slowCalls.Load() >= 1 && failingCalls.Load() >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	fast := fastCalls.Load()
	slow := slowCalls.Load()
	failing := failingCalls.Load()
	if fast < 5 {
		t.Fatalf("fast healthy adapter calls = %d, want >= 5", fast)
	}
	if slow >= fast {
		t.Fatalf("slow adapter (%d calls) should not tick as frequently as fast adapter (%d calls)", slow, fast)
	}
	if failing >= fast {
		t.Fatalf("failing adapter (%d calls) should be held back by independent backoff compared to healthy fast adapter (%d calls)", failing, fast)
	}
	if sched.ConsecutiveFailures("plaud") != 0 || !sched.NextAttemptAt("plaud").IsZero() {
		t.Fatalf("healthy adapter affected by failing adapter: failures=%d next=%v", sched.ConsecutiveFailures("plaud"), sched.NextAttemptAt("plaud"))
	}
	if sched.ConsecutiveFailures("flaky") == 0 || sched.NextAttemptAt("flaky").IsZero() {
		t.Fatalf("expected failing adapter to be backed off: failures=%d next=%v", sched.ConsecutiveFailures("flaky"), sched.NextAttemptAt("flaky"))
	}

	sched.ResetBackoff("flaky")
	if sched.ConsecutiveFailures("flaky") != 0 || !sched.NextAttemptAt("flaky").IsZero() {
		t.Fatalf("ResetBackoff did not clear flaky backoff state")
	}
}
