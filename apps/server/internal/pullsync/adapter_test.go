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
	"path/filepath"
	"strings"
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
	if sessions != 1 {
		t.Fatalf("sessions = %d, want 1", sessions)
	}
	var item db.PullSyncItem
	item, ok, err := store.GetPullSyncItem(ctx, "plaud", "plaud-overlap-1")
	if err != nil || !ok {
		t.Fatalf("GetPullSyncItem = (%+v, %v, %v)", item, ok, err)
	}
	if item.SessionID != deskRes.SessionID {
		t.Fatalf("pulled item session_id = %q, want %q", item.SessionID, deskRes.SessionID)
	}
	var beanRole string
	_ = store.Reader().QueryRowContext(ctx, `SELECT role FROM audio_assets WHERE id = ?`, item.AssetID).Scan(&beanRole)
	if beanRole != "backup" {
		t.Fatalf("pulled bean role = %q, want backup", beanRole)
	}
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
