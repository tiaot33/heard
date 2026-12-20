package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestListJobsAndRetryFailedJob(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "ops_jobs.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	ts0 := FormatTimestamp(t0)
	ts1 := FormatTimestamp(t0.Add(time.Minute))
	ts2 := FormatTimestamp(t0.Add(2 * time.Minute))

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES
			('s-fail', 'Failed Session', 'manual_import', ?, ?, 60000, 'failed', ?, ?),
			('s-done', 'Done Session', 'manual_import', ?, ?, 60000, 'done', ?, ?)
	`, ts0, ts1, ts0, ts1, ts0, ts1, ts0, ts1); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES
			('a-fail', 's-fail', 'primary', 'manual_import', 'mono_mixed', 'wav', ?, ?, 60000, 'sha-fail', 100, 'archive/2026/12/fail.wav', '{}', ?),
			('a-done', 's-done', 'primary', 'manual_import', 'mono_mixed', 'wav', ?, ?, 60000, 'sha-done', 100, 'archive/2026/12/done.wav', '{}', ?)
	`, ts0, ts1, ts0, ts0, ts1, ts0); err != nil {
		t.Fatalf("seed assets: %v", err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, lease_until, lease_token, last_error, created_at, updated_at)
		VALUES
			('job-done', 's-done', 'a-done', 'transcribe', 'done', 'done', 1, 3, NULL, '', '', ?, ?),
			('job-fail', 's-fail', 'a-fail', 'transcribe', 'failed', 'asr', 3, 3, ?, 'old-lease', 'upstream 500', ?, ?)
	`, ts0, ts1, ts2, ts0, ts2); err != nil {
		t.Fatalf("seed jobs: %v", err)
	}

	allJobs, err := store.ListJobs(ctx, "", 50)
	if err != nil {
		t.Fatalf("ListJobs all: %v", err)
	}
	if len(allJobs) != 2 || allJobs[0].ID != "job-fail" || allJobs[1].ID != "job-done" {
		t.Fatalf("unexpected jobs order/content: %+v", allJobs)
	}

	failedJobs, err := store.ListJobs(ctx, "failed", 10)
	if err != nil {
		t.Fatalf("ListJobs failed: %v", err)
	}
	if len(failedJobs) != 1 || failedJobs[0].ID != "job-fail" {
		t.Fatalf("unexpected failed jobs: %+v", failedJobs)
	}

	if _, err := store.ListJobs(ctx, "bogus", 10); err == nil {
		t.Fatalf("expected validation error for invalid status")
	}

	if _, err := store.RetryFailedJob(ctx, "job-missing", t0.Add(3*time.Minute)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("RetryFailedJob missing err = %v, want sql.ErrNoRows", err)
	}
	if _, err := store.RetryFailedJob(ctx, "job-done", t0.Add(3*time.Minute)); !errors.Is(err, ErrJobNotRetryable) {
		t.Fatalf("RetryFailedJob done err = %v, want ErrJobNotRetryable", err)
	}

	retryAt := t0.Add(3 * time.Minute)
	retried, err := store.RetryFailedJob(ctx, "job-fail", retryAt)
	if err != nil {
		t.Fatalf("RetryFailedJob failed job: %v", err)
	}
	if retried.Status != "queued" || retried.Stage != "queued" || retried.Attempts != 0 || retried.LastError != "" || retried.LeaseUntil != "" || retried.LeaseToken != "" {
		t.Fatalf("unexpected retried job state: %+v", retried)
	}

	sess, err := store.GetSession(ctx, "s-fail")
	if err != nil {
		t.Fatalf("GetSession s-fail: %v", err)
	}
	if sess.Status != "queued" {
		t.Fatalf("session status = %q, want queued", sess.Status)
	}

	claimed, ok, err := store.ClaimNextJob(ctx, retryAt.Add(time.Second), 5*time.Minute)
	if err != nil || !ok {
		t.Fatalf("ClaimNextJob after retry: ok=%v err=%v", ok, err)
	}
	if claimed.ID != "job-fail" || claimed.Attempts != 1 || claimed.Status != "processing" {
		t.Fatalf("unexpected claimed retried job: %+v", claimed)
	}
}

func TestDeleteSessionExclusivePathsAndFTSConsistency(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "ops_delete.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ts := FormatTimestamp(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES
			('s-del', 'Delete Me', 'manual_import', ?, ?, 60000, 'done', ?, ?),
			('s-keep', 'Keep Me', 'manual_import', ?, ?, 60000, 'done', ?, ?)
	`, ts, ts, ts, ts, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES
			('a-excl', 's-del', 'primary', 'manual_import', 'mono_mixed', 'wav', ?, ?, 60000, 'sha-1', 100, 'archive/2026/12/excl.wav', '{}', ?),
			('a-shared-1', 's-del', 'primary', 'manual_import', 'mono_mixed', 'wav', ?, ?, 60000, 'sha-2', 100, 'archive/2026/12/shared.wav', '{}', ?),
			('a-shared-2', 's-keep', 'primary', 'manual_import', 'mono_mixed', 'wav', ?, ?, 60000, 'sha-3', 100, 'archive/2026/12/shared.wav', '{}', ?)
	`, ts, ts, ts, ts, ts, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed assets: %v", err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES
			('s-del', 0, 'spk_1', 'right', 0, 3000, '专有关键词阿尔法删除测试', 0.99, ?),
			('s-keep', 0, 'spk_1', 'right', 0, 3000, '专有关键词贝塔保留测试', 0.99, ?)
	`, ts, ts); err != nil {
		t.Fatalf("seed segments: %v", err)
	}

	if _, err := store.DeleteSession(ctx, "no-such-session"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("DeleteSession missing err = %v, want sql.ErrNoRows", err)
	}

	exclusivePaths, err := store.DeleteSession(ctx, "s-del")
	if err != nil {
		t.Fatalf("DeleteSession s-del: %v", err)
	}
	if !slices.Equal(exclusivePaths, []string{"archive/2026/12/excl.wav"}) {
		t.Fatalf("exclusivePaths = %v, want [archive/2026/12/excl.wav]", exclusivePaths)
	}

	var ftsDeletedHits int
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM transcript_segments_fts WHERE transcript_segments_fts MATCH '"阿尔法"'
	`).Scan(&ftsDeletedHits); err != nil {
		t.Fatalf("query deleted FTS hit: %v", err)
	}
	if ftsDeletedHits != 0 {
		t.Fatalf("expected 0 FTS hits for deleted session, got %d", ftsDeletedHits)
	}

	var ftsKeptHits int
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM transcript_segments_fts WHERE transcript_segments_fts MATCH '"贝塔保留"'
	`).Scan(&ftsKeptHits); err != nil {
		t.Fatalf("query kept FTS hit: %v", err)
	}
	if ftsKeptHits != 1 {
		t.Fatalf("expected 1 FTS hit for kept session, got %d", ftsKeptHits)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments_fts(transcript_segments_fts) VALUES('integrity-check')
	`); err != nil {
		t.Fatalf("FTS5 integrity-check failed after session deletion: %v", err)
	}
}

func TestRemoveUnreferencedArchivePathDetachesCallerCancel(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "ops_cancel.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	callerCtx, cancelCaller := context.WithCancel(ctx)
	entered := make(chan struct{})
	release := make(chan struct{})
	writerDone := make(chan struct{})

	go func() {
		<-entered
		cancelCaller()
		// A competing WriteTx must remain blocked until removeFn finishes,
		// proving the detached tx keeps holding SQLite's write lock despite caller cancel.
		_ = store.WriteTx(ctx, func(tx *sql.Tx) error { return nil })
		close(writerDone)
	}()

	removed, err := store.RemoveUnreferencedArchivePath(callerCtx, "archive/2026/12/orphan.wav", func() (bool, error) {
		close(entered)
		// Give the goroutine time to cancel callerCtx and attempt WriteTx.
		select {
		case <-writerDone:
			t.Error("concurrent WriteTx acquired lock before removeFn finished after caller cancel")
		case <-time.After(80 * time.Millisecond):
		}
		close(release)
		return true, nil
	})
	<-writerDone
	if err != nil {
		t.Fatalf("RemoveUnreferencedArchivePath with canceled caller ctx failed: %v", err)
	}
	if !removed {
		t.Fatalf("expected removed=true, got false")
	}
}
