package db

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestPullSyncCursorsAndItemsStore(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "pullsync.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	if _, ok, err := store.GetPullSyncCursor(ctx, "plaud"); err != nil || ok {
		t.Fatalf("initial GetPullSyncCursor = (%v, %v), want (false, nil)", ok, err)
	}

	t1 := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	if err := store.SavePullSyncCursorSuccess(ctx, "plaud", "cursor-page-1", t1); err != nil {
		t.Fatalf("SavePullSyncCursorSuccess: %v", err)
	}
	cur, ok, err := store.GetPullSyncCursor(ctx, "plaud")
	if err != nil || !ok {
		t.Fatalf("GetPullSyncCursor after save = (%+v, %v, %v)", cur, ok, err)
	}
	if cur.Cursor != "cursor-page-1" || cur.LastError != "" || cur.LastSyncedAt == "" {
		t.Fatalf("unexpected saved cursor: %+v", cur)
	}

	t2 := t1.Add(5 * time.Minute)
	if err := store.RecordPullSyncError(ctx, "plaud", "upstream 503", t2); err != nil {
		t.Fatalf("RecordPullSyncError: %v", err)
	}
	curAfterErr, ok, err := store.GetPullSyncCursor(ctx, "plaud")
	if err != nil || !ok {
		t.Fatalf("GetPullSyncCursor after error = (%+v, %v, %v)", curAfterErr, ok, err)
	}
	if curAfterErr.Cursor != "cursor-page-1" {
		t.Fatalf("RecordPullSyncError mutated cursor: got %q, want %q", curAfterErr.Cursor, "cursor-page-1")
	}
	if curAfterErr.LastSyncedAt != cur.LastSyncedAt {
		t.Fatalf("RecordPullSyncError mutated last_synced_at: got %q, want %q", curAfterErr.LastSyncedAt, cur.LastSyncedAt)
	}
	if curAfterErr.LastError != "upstream 503" {
		t.Fatalf("last_error = %q, want %q", curAfterErr.LastError, "upstream 503")
	}

	t3 := t2.Add(5 * time.Minute)
	if err := store.SavePullSyncCursorSuccess(ctx, "plaud", "cursor-page-2", t3); err != nil {
		t.Fatalf("SavePullSyncCursorSuccess recovery: %v", err)
	}
	curRecovered, _, err := store.GetPullSyncCursor(ctx, "plaud")
	if err != nil {
		t.Fatalf("GetPullSyncCursor after recovery: %v", err)
	}
	if curRecovered.Cursor != "cursor-page-2" || curRecovered.LastError != "" {
		t.Fatalf("unexpected recovered cursor: %+v", curRecovered)
	}

	if err := store.RecordPullSyncError(ctx, "anker", "initial failure", t3); err != nil {
		t.Fatalf("RecordPullSyncError initial row: %v", err)
	}
	ankerCur, ok, err := store.GetPullSyncCursor(ctx, "anker")
	if err != nil || !ok || ankerCur.Cursor != "" || ankerCur.LastSyncedAt != "" || ankerCur.LastError != "initial failure" {
		t.Fatalf("unexpected initial error cursor: %+v ok=%v err=%v", ankerCur, ok, err)
	}

	all, err := store.ListPullSyncCursors(ctx)
	if err != nil || len(all) != 2 || all[0].SourceName != "anker" || all[1].SourceName != "plaud" {
		t.Fatalf("ListPullSyncCursors = (%+v, %v)", all, err)
	}

	// Items dedup & composite PK isolation across sources.
	exists, err := store.HasPullSyncItem(ctx, "plaud", "ext-1")
	if err != nil || exists {
		t.Fatalf("initial HasPullSyncItem = (%v, %v), want (false, nil)", exists, err)
	}

	item := PullSyncItem{
		SourceName: "plaud",
		ExternalID: "ext-1",
		AssetID:    "asset-1",
		SessionID:  "sess-1",
		SHA256:     "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		CreatedAt:  FormatTimestamp(t1),
	}
	if err := store.RecordPullSyncItem(ctx, item); err != nil {
		t.Fatalf("RecordPullSyncItem: %v", err)
	}
	// Idempotent duplicate insert should succeed without overwriting original row.
	dup := item
	dup.AssetID = "asset-different"
	if err := store.RecordPullSyncItem(ctx, dup); err != nil {
		t.Fatalf("duplicate RecordPullSyncItem: %v", err)
	}

	got, ok, err := store.GetPullSyncItem(ctx, "plaud", "ext-1")
	if err != nil || !ok {
		t.Fatalf("GetPullSyncItem = (%+v, %v, %v)", got, ok, err)
	}
	if got.AssetID != "asset-1" || got.SessionID != "sess-1" || got.SHA256 != item.SHA256 {
		t.Fatalf("unexpected stored pull sync item: %+v", got)
	}

	existsOtherSource, err := store.HasPullSyncItem(ctx, "anker", "ext-1")
	if err != nil || existsOtherSource {
		t.Fatalf("other source HasPullSyncItem = (%v, %v), want (false, nil)", existsOtherSource, err)
	}

	// Raw external_id must not be trimmed ("a" != " a").
	if err := store.RecordPullSyncItem(ctx, PullSyncItem{
		SourceName: "plaud", ExternalID: "a", AssetID: "asset-a", SessionID: "sess-a", CreatedAt: FormatTimestamp(t1),
	}); err != nil {
		t.Fatalf("RecordPullSyncItem(a): %v", err)
	}
	if hasSpaced, err := store.HasPullSyncItem(ctx, "plaud", " a"); err != nil || hasSpaced {
		t.Fatalf("HasPullSyncItem(' a') = (%v, %v), want (false, nil)", hasSpaced, err)
	}

	// CAS cursor advancement rejects stale version and succeeds after initial error row (version 0).
	if err := store.RecordPullSyncError(ctx, "cas-src", "init err", t1); err != nil {
		t.Fatalf("RecordPullSyncError(cas-src): %v", err)
	}
	v1, err := store.CompareAndSwapPullSyncCursor(ctx, "cas-src", 0, "c1", t1)
	if err != nil || v1 != 1 {
		t.Fatalf("CAS 0->1 = (%d, %v), want (1, nil)", v1, err)
	}
	v2, err := store.CompareAndSwapPullSyncCursor(ctx, "cas-src", 1, "c2", t2)
	if err != nil || v2 != 2 {
		t.Fatalf("CAS 1->2 = (%d, %v), want (2, nil)", v2, err)
	}
	if _, err := store.CompareAndSwapPullSyncCursor(ctx, "cas-src", 1, "c1-stale", t3); !errors.Is(err, ErrPullSyncCursorConflict) {
		t.Fatalf("stale CAS err = %v, want ErrPullSyncCursorConflict", err)
	}
	finalCur, _, err := store.GetPullSyncCursor(ctx, "cas-src")
	if err != nil || finalCur.Cursor != "c2" || finalCur.Version != 2 {
		t.Fatalf("final cas-src cursor = (%+v, %v), want cursor=c2 version=2", finalCur, err)
	}

	// Version-guarded error recording must not clobber a newer cursor version.
	if err := store.RecordPullSyncErrorIfVersion(ctx, "cas-src", 1, "stale error", t3); err != nil {
		t.Fatalf("RecordPullSyncErrorIfVersion(stale): %v", err)
	}
	afterStaleErr, _, _ := store.GetPullSyncCursor(ctx, "cas-src")
	if afterStaleErr.LastError != "" || afterStaleErr.Cursor != "c2" {
		t.Fatalf("stale RecordPullSyncErrorIfVersion clobbered newer row: %+v", afterStaleErr)
	}
	if err := store.RecordPullSyncErrorIfVersion(ctx, "cas-src", 2, "current error", t3); err != nil {
		t.Fatalf("RecordPullSyncErrorIfVersion(current): %v", err)
	}
	afterCurErr, _, _ := store.GetPullSyncCursor(ctx, "cas-src")
	if afterCurErr.LastError != "current error" || afterCurErr.Cursor != "c2" {
		t.Fatalf("current RecordPullSyncErrorIfVersion = %+v, want last_error='current error'", afterCurErr)
	}
}
