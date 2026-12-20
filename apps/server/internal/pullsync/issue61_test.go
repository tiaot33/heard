package pullsync

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

func TestIssue61PoisonPillQuarantinedWithoutBlockingCursorAndTombstoneClear(t *testing.T) {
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

	good1 := makeSyntheticOggOpus(1, 48000, 2000, 0x1001)
	poison := []byte("<html>502 Bad Gateway - corrupt poison pill audio</html>")
	good2 := makeSyntheticOggOpus(1, 48000, 3000, 0x1002)
	t0 := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)

	poisonOpens := 0
	adapter := &fakeAdapter{
		name: PlaudSourceName,
		pollFn: func(_ context.Context, cursor string) (PollResult, error) {
			if cursor == "page-1-done" {
				return PollResult{NextCursor: "page-1-done"}, nil
			}
			return PollResult{
				Items: []PulledRecording{
					{
						ExternalID:       "rec-good-1",
						DeviceName:       "plaud",
						SourceApp:        "plaud",
						Codec:            "ogg_opus",
						OriginalFilename: "good-1.ogg",
						StartedAt:        t0,
						OpenAudio:        func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(good1)), nil },
					},
					{
						ExternalID:       "rec-poison",
						DeviceName:       "plaud",
						SourceApp:        "plaud",
						Codec:            "ogg_opus",
						OriginalFilename: "poison.ogg",
						StartedAt:        t0.Add(10 * time.Minute),
						OpenAudio: func(context.Context) (io.ReadCloser, error) {
							poisonOpens++
							return io.NopCloser(bytes.NewReader(poison)), nil
						},
					},
					{
						ExternalID:       "rec-good-2",
						DeviceName:       "plaud",
						SourceApp:        "plaud",
						Codec:            "ogg_opus",
						OriginalFilename: "good-2.ogg",
						StartedAt:        t0.Add(20 * time.Minute),
						OpenAudio:        func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(good2)), nil },
					},
				},
				NextCursor: "page-1-done",
			}, nil
		},
	}

	// Sync 1: good-1 and good-2 succeed, poison is quarantined, and cursor advances to page-1-done!
	stats1, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("SyncOnce with poison pill: %v", err)
	}
	if stats1.Ingested != 2 || stats1.Failed != 1 || stats1.Cursor != "page-1-done" {
		t.Fatalf("stats1 = %+v, want Ingested=2 Failed=1 Cursor=page-1-done", stats1)
	}

	qItem, ok, err := store.GetPullSyncItem(ctx, PlaudSourceName, "rec-poison")
	if err != nil || !ok || qItem.Status != db.PullSyncItemStatusFailed || qItem.LastError == "" {
		t.Fatalf("quarantined item = (%+v, %v, %v), want status=failed with error", qItem, ok, err)
	}

	// Delete good-1 session -> creates 'deleted' tombstone in pull_sync_items.
	g1Item, ok, err := store.GetPullSyncItem(ctx, PlaudSourceName, "rec-good-1")
	if err != nil || !ok || g1Item.SessionID == "" {
		t.Fatalf("get good-1 item: (%+v, %v, %v)", g1Item, ok, err)
	}
	if _, err := store.DeleteSession(ctx, g1Item.SessionID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}

	mgr, err := NewManager(ManagerConfig{
		Store:  store,
		Runner: runner,
		Plaud: SourceConfig{
			Adapter: adapter,
			Enabled: true,
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	statusBefore, err := mgr.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	plaudSt := statusBefore.Sources[0]
	if plaudSt.DeletedCount != 1 || plaudSt.FailedCount != 1 {
		t.Fatalf("plaud counts = (deleted=%d failed=%d), want (1, 1)", plaudSt.DeletedCount, plaudSt.FailedCount)
	}

	// Clear deleted tombstones with reset_cursor=true, then re-sync -> good-1 is re-pulled while poison remains skipped!
	clearRes, err := mgr.ClearTombstones(ctx, PlaudSourceName, "", db.PullSyncItemStatusDeleted, true)
	if err != nil {
		t.Fatalf("ClearTombstones: %v", err)
	}
	if clearRes.Cleared != 1 || !clearRes.CursorReset {
		t.Fatalf("clearRes = %+v, want Cleared=1 CursorReset=true", clearRes)
	}

	stats2, err := mgr.SyncSource(ctx, PlaudSourceName)
	if err != nil {
		t.Fatalf("SyncSource after tombstone clear: %v", err)
	}
	if stats2.Ingested != 1 || stats2.Skipped != 2 || poisonOpens != 1 {
		t.Fatalf("after tombstone clear: stats2=%+v poisonOpens=%d, want Ingested=1 Skipped=2 poisonOpens=1", stats2, poisonOpens)
	}
}

type failingReadCloser struct {
	err error
}

func (f *failingReadCloser) Read([]byte) (int, error) { return 0, f.err }
func (f *failingReadCloser) Close() error             { return nil }

func TestStreamingPlaudFileTooLargeQuarantinesWithoutStallingPageAndTransientStillRetries(t *testing.T) {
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

	good := makeSyntheticOggOpus(1, 48000, 2000, 0x8888)
	t0 := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)

	adapter := &fakeAdapter{
		name: PlaudSourceName,
		pollFn: func(context.Context, string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{
					{
						ExternalID:       "rec-stream-oversize",
						DeviceName:       "plaud",
						SourceApp:        "plaud",
						Codec:            "ogg_opus",
						OriginalFilename: "oversize.ogg",
						StartedAt:        t0,
						OpenAudio: func(context.Context) (io.ReadCloser, error) {
							return &limitedAudioReadCloser{
								rc:                 io.NopCloser(bytes.NewReader([]byte("12345678"))),
								limit:              4,
								expectedObjSize:    -1,
								expectedContentLen: -1,
							}, nil
						},
					},
					{
						ExternalID:       "rec-good-after-oversize",
						DeviceName:       "plaud",
						SourceApp:        "plaud",
						Codec:            "ogg_opus",
						OriginalFilename: "good.ogg",
						StartedAt:        t0.Add(5 * time.Minute),
						OpenAudio: func(context.Context) (io.ReadCloser, error) {
							return io.NopCloser(bytes.NewReader(good)), nil
						},
					},
				},
				NextCursor: "cursor-after-oversize-page",
			}, nil
		},
	}

	stats, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("SyncOnce with streaming oversize item: %v", err)
	}
	if stats.Pages != 1 || stats.Ingested != 1 || stats.Failed != 1 || stats.Cursor != "cursor-after-oversize-page" {
		t.Fatalf("stats = %+v, want Pages=1 Ingested=1 Failed=1 Cursor=cursor-after-oversize-page", stats)
	}

	failedItem, ok, err := store.GetPullSyncItem(ctx, PlaudSourceName, "rec-stream-oversize")
	if err != nil || !ok || failedItem.Status != db.PullSyncItemStatusFailed {
		t.Fatalf("oversized item = (%+v, %v, %v), want status=failed", failedItem, ok, err)
	}
	goodItem, ok, err := store.GetPullSyncItem(ctx, PlaudSourceName, "rec-good-after-oversize")
	if err != nil || !ok || goodItem.SessionID == "" {
		t.Fatalf("good item = (%+v, %v, %v), want ingested session", goodItem, ok, err)
	}

	// Normal transient network/IO read error during StageStream must remain retryable (abort page, do NOT quarantine or advance cursor).
	transientAdapter := &fakeAdapter{
		name: PlaudSourceName,
		pollFn: func(context.Context, string) (PollResult, error) {
			return PollResult{
				Items: []PulledRecording{
					{
						ExternalID:       "rec-transient-io",
						DeviceName:       "plaud",
						SourceApp:        "plaud",
						Codec:            "ogg_opus",
						OriginalFilename: "transient.ogg",
						StartedAt:        t0.Add(10 * time.Minute),
						OpenAudio: func(context.Context) (io.ReadCloser, error) {
							return &failingReadCloser{err: errors.New("connection reset by peer")}, nil
						},
					},
				},
				NextCursor: "cursor-must-not-advance",
			}, nil
		},
	}
	stats2, err := runner.SyncOnce(ctx, transientAdapter)
	if err == nil {
		t.Fatalf("expected transient stream read error to fail SyncOnce, got stats=%+v", stats2)
	}
	if stats2.Cursor != "cursor-after-oversize-page" {
		t.Fatalf("transient error must preserve previous cursor, got %q", stats2.Cursor)
	}
	if _, seen, err := store.GetPullSyncItem(ctx, PlaudSourceName, "rec-transient-io"); err != nil || seen {
		t.Fatalf("transient error must not quarantine item, got seen=%v err=%v", seen, err)
	}
}
