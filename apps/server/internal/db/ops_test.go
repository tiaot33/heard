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

func TestCancelJobSkipSessionAndRetry(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "ops_cancel_skip.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	t0 := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	ts0 := FormatTimestamp(t0)
	ts1 := FormatTimestamp(t0.Add(time.Minute))

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO raw_recordings (
			id, sha256, storage_path, byte_size, original_filename, source_type, channel_layout, codec,
			started_at, ended_at, duration_ms, meta_json, status, created_at, updated_at
		) VALUES (
			'raw-1', 'sha-raw-1', 'archive/2026/12/raw1.ogg', 1000, 'raw1.ogg', 'offline_bean', 'mono_mixed', 'ogg_opus',
			?, ?, 60000, '{}', 'processing', ?, ?
		)
	`, ts0, ts1, ts0, ts0); err != nil {
		t.Fatalf("seed raw recording: %v", err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES
			('s-proc', 'Processing Session', 'manual_import', ?, ?, 60000, 'processing', ?, ?),
			('s-done', 'Done Session', 'manual_import', ?, ?, 60000, 'done', ?, ?),
			('s-skip', 'Skip Session', 'manual_import', ?, ?, 60000, 'queued', ?, ?)
	`, ts0, ts1, ts0, ts0, ts0, ts1, ts0, ts0, ts0, ts1, ts0, ts0); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES
			('a-proc', 's-proc', 'primary', 'manual_import', 'mono_mixed', 'wav', ?, ?, 60000, 'sha-p', 100, 'archive/2026/12/p.wav', '{}', ?),
			('a-done', 's-done', 'primary', 'manual_import', 'mono_mixed', 'wav', ?, ?, 60000, 'sha-d', 100, 'archive/2026/12/d.wav', '{}', ?),
			('a-skip', 's-skip', 'primary', 'manual_import', 'mono_mixed', 'wav', ?, ?, 60000, 'sha-k', 100, 'archive/2026/12/k.wav', '{}', ?)
	`, ts0, ts1, ts0, ts0, ts1, ts0, ts0, ts1, ts0); err != nil {
		t.Fatalf("seed assets: %v", err)
	}

	leaseUntil := FormatTimestamp(t0.Add(5 * time.Minute))
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, raw_recording_id, job_type, status, stage, attempts, max_attempts, lease_until, lease_token, created_at, updated_at)
		VALUES
			('j-proc', 's-proc', 'a-proc', NULL, 'transcribe', 'processing', 'transcribing', 1, 3, ?, 'tok-proc', ?, ?),
			('j-rerun', 's-done', 'a-done', NULL, 'rerun_summarize', 'queued', 'queued', 0, 3, NULL, '', ?, ?),
			('j-done', 's-done', 'a-done', NULL, 'transcribe', 'done', 'done', 1, 3, NULL, '', ?, ?),
			('j-slice', NULL, NULL, 'raw-1', 'slice', 'processing', 'vad', 1, 3, ?, 'tok-slice', ?, ?),
			('j-skip-1', 's-skip', 'a-skip', NULL, 'transcribe', 'queued', 'queued', 0, 3, NULL, '', ?, ?)
	`, leaseUntil, ts0, ts0, ts0, ts0, ts0, ts0, leaseUntil, ts0, ts0, ts0, ts0); err != nil {
		t.Fatalf("seed jobs: %v", err)
	}

	// Cancel processing transcribe job -> failed/skipped, lease cleared, returns revoked lease token, session failed.
	cancelled, prevLease, err := store.CancelJob(ctx, "j-proc", "noisy lunch recording", t0.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("CancelJob j-proc: %v", err)
	}
	if prevLease != "tok-proc" {
		t.Fatalf("CancelJob j-proc prevLease = %q, want tok-proc", prevLease)
	}
	if cancelled.Status != "failed" || cancelled.Stage != "skipped" || cancelled.FailedStage != "transcribing" ||
		cancelled.LeaseToken != "" || cancelled.LeaseUntil != "" || cancelled.LastError != "noisy lunch recording" {
		t.Fatalf("unexpected cancelled job: %+v", cancelled)
	}
	sProc, err := store.GetSession(ctx, "s-proc")
	if err != nil || sProc.Status != "failed" {
		t.Fatalf("s-proc status = (%+v, %v), want failed", sProc, err)
	}

	// Cancel queued rerun job on a 'done' session keeps session 'done' and returns empty prevLease.
	if _, qLease, err := store.CancelJob(ctx, "j-rerun", "", t0.Add(2*time.Minute)); err != nil || qLease != "" {
		t.Fatalf("CancelJob j-rerun = (lease=%q, err=%v), want empty lease and nil err", qLease, err)
	}
	sDone, err := store.GetSession(ctx, "s-done")
	if err != nil || sDone.Status != "done" {
		t.Fatalf("s-done status after cancelling rerun = (%+v, %v), want done", sDone, err)
	}

	// Cancel processing slice job marks raw_recording failed and returns revoked slice lease token.
	if _, sLease, err := store.CancelJob(ctx, "j-slice", "stop slice", t0.Add(2*time.Minute)); err != nil || sLease != "tok-slice" {
		t.Fatalf("CancelJob j-slice = (lease=%q, err=%v), want tok-slice", sLease, err)
	}
	rr, err := store.GetRawRecording(ctx, "raw-1")
	if err != nil || rr.Status != "failed" {
		t.Fatalf("raw-1 status after cancel slice = (%+v, %v), want failed", rr, err)
	}

	// Non-active or missing job checks.
	if _, _, err := store.CancelJob(ctx, "j-done", "", t0.Add(2*time.Minute)); !errors.Is(err, ErrJobNotCancellable) {
		t.Fatalf("CancelJob j-done err = %v, want ErrJobNotCancellable", err)
	}
	if _, _, err := store.CancelJob(ctx, "j-proc", "", t0.Add(2*time.Minute)); !errors.Is(err, ErrJobNotCancellable) {
		t.Fatalf("CancelJob already-failed err = %v, want ErrJobNotCancellable", err)
	}
	if _, _, err := store.CancelJob(ctx, "j-missing", "", t0.Add(2*time.Minute)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("CancelJob missing err = %v, want sql.ErrNoRows", err)
	}

	// RetryFailedJob recovers a skipped job and requeues the session.
	retried, err := store.RetryFailedJob(ctx, "j-proc", t0.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("RetryFailedJob j-proc: %v", err)
	}
	if retried.Status != "queued" || retried.Stage != "queued" || retried.FailedStage != "" || retried.LastError != "" || retried.Attempts != 0 {
		t.Fatalf("unexpected retried skipped job: %+v", retried)
	}
	sProc2, err := store.GetSession(ctx, "s-proc")
	if err != nil || sProc2.Status != "queued" {
		t.Fatalf("s-proc status after retry = (%+v, %v), want queued", sProc2, err)
	}

	// SkipSession cancels active jobs and marks session failed.
	skipRes, err := store.SkipSession(ctx, "s-skip", "skip by session", t0.Add(4*time.Minute))
	if err != nil {
		t.Fatalf("SkipSession s-skip: %v", err)
	}
	if skipRes.SessionStatus != "failed" || !slices.Equal(skipRes.CancelledJobIDs, []string{"j-skip-1"}) || len(skipRes.Jobs) != 1 {
		t.Fatalf("unexpected SkipSession result: %+v", skipRes)
	}
	if _, err := store.SkipSession(ctx, "s-done", "", t0.Add(4*time.Minute)); !errors.Is(err, ErrSessionNotSkippable) {
		t.Fatalf("SkipSession done err = %v, want ErrSessionNotSkippable", err)
	}
	if _, err := store.SkipSession(ctx, "s-missing", "", t0.Add(4*time.Minute)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("SkipSession missing err = %v, want sql.ErrNoRows", err)
	}
}

func TestDeleteSlicedSessionsTxAndResliceRawRecordingBoundaries(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "ops_reslice.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	tDay1 := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	tDay2 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	d1Start := FormatTimestamp(tDay1)
	d1Mid := FormatTimestamp(tDay1.Add(30 * time.Minute))
	d1End := FormatTimestamp(tDay1.Add(time.Hour))
	d2Start := FormatTimestamp(tDay2)
	d2End := FormatTimestamp(tDay2.Add(time.Hour))

	// Seed two raw_recordings on different days + pull_sync_items.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO raw_recordings (
			id, sha256, storage_path, byte_size, original_filename, source_type, channel_layout, codec,
			started_at, ended_at, duration_ms, meta_json, status, episode_count, audio_pruned, created_at, updated_at
		) VALUES
			('raw-d1', 'sha-raw-d1', 'archive/2026/12/day1.ogg', 5000, 'day1.ogg', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 3600000, '{}', 'done', 2, 0, ?, ?),
			('raw-d2', 'sha-raw-d2', 'archive/2026/12/day2.ogg', 5000, 'day2.ogg', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 3600000, '{}', 'done', 1, 0, ?, ?)
	`, d1Start, d1End, d1Start, d1End, d2Start, d2End, d2Start, d2End); err != nil {
		t.Fatalf("seed raw_recordings: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO pull_sync_items (source_name, external_id, raw_recording_id, sha256, status, created_at, updated_at)
		VALUES ('plaud', 'ext-d1', 'raw-d1', 'sha-raw-d1', 'synced', ?, ?)
	`, d1Start, d1Start); err != nil {
		t.Fatalf("seed pull_sync_items: %v", err)
	}

	// Seed confirmed speaker + sessions (2 from raw-d1, 1 from raw-d2, 1 standalone folded as dup of s-d1-b).
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
		VALUES ('spk-alice', 'Alice', 0, 'PM', ?, ?)
	`, d1Start, d1Start); err != nil {
		t.Fatalf("seed speaker: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_recording_id, source_type, started_at, ended_at, duration_ms, status, duplicate_of_session_id, created_at, updated_at)
		VALUES
			('s-d1-a', 'Day1 Ep A', 'raw-d1', 'offline_bean', ?, ?, 1800000, 'processing', '', ?, ?),
			('s-d1-b', 'Day1 Ep B', 'raw-d1', 'offline_bean', ?, ?, 1800000, 'done', '', ?, ?),
			('s-d2-a', 'Day2 Ep A', 'raw-d2', 'offline_bean', ?, ?, 1800000, 'done', '', ?, ?),
			('s-standalone', 'Desktop Recording', '', 'desktop_macos', ?, ?, 1800000, 'done', 's-d1-b', ?, ?)
	`,
		d1Start, d1Mid, d1Start, d1Start,
		d1Mid, d1End, d1Mid, d1End,
		d2Start, d2End, d2Start, d2End,
		d1Mid, d1End, d1Mid, d1End,
	); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, raw_recording_id, created_at)
		VALUES
			('a-d1-a', 's-d1-a', 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 1800000, 'sha-ad1a', 5000, 'archive/2026/12/day1.ogg', '{}', 'raw-d1', ?),
			('a-d1-b', 's-d1-b', 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 1800000, 'sha-ad1b', 5000, 'archive/2026/12/day1.ogg', '{}', 'raw-d1', ?),
			('a-d2-a', 's-d2-a', 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 1800000, 'sha-ad2a', 5000, 'archive/2026/12/day2.ogg', '{}', 'raw-d2', ?),
			('a-std', 's-standalone', 'primary', 'desktop_macos', 'dual_me_remote', 'wav', ?, ?, 1800000, 'sha-astd', 3000, 'archive/2026/12/std.wav', '{}', '', ?)
	`,
		d1Start, d1Mid, d1Start,
		d1Mid, d1End, d1Mid,
		d2Start, d2End, d2Start,
		d1Mid, d1End, d1Mid,
	); err != nil {
		t.Fatalf("seed assets: %v", err)
	}

	// Seed child tables for s-d1-b and s-d2-a including confirmed speaker embeddings.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES
			('s-d1-b', 'a-d1-b', 0, 'spk_0', 'mixed', 0, 5000, '第一天切场旧内容关键词甲', 0.95, ?),
			('s-d2-a', 'a-d2-a', 0, 'spk_0', 'mixed', 0, 5000, '第二天完整保留关键词乙', 0.95, ?)
	`, d1End, d2End); err != nil {
		t.Fatalf("seed transcript_segments: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, text, created_at)
		VALUES
			('chk-d1-b', 's-d1-b', 0, 0, 5000, '第一天切场旧内容', ?),
			('chk-d2-a', 's-d2-a', 0, 0, 5000, '第二天完整保留', ?)
	`, d1End, d2End); err != nil {
		t.Fatalf("seed semantic_chunks: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, speaker_id, display_name, talk_duration_ms, turn_count, talk_ratio, resolution_source, confidence, confirmed_at, updated_at)
		VALUES
			('s-d1-b', 'spk_0', 'spk-alice', 'Alice', 5000, 1, 1.0, 'manual', 1.0, ?, ?),
			('s-d2-a', 'spk_0', 'spk-alice', 'Alice', 5000, 1, 1.0, 'manual', 1.0, ?, ?)
	`, d1End, d1End, d2End, d2End); err != nil {
		t.Fatalf("seed session_speakers: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO speaker_embeddings (id, speaker_id, session_id, speaker_label, source_type, model_id, dim, vector_blob, speech_ms, quality_score, verified, created_at)
		VALUES
			('emb-d1', 'spk-alice', 's-d1-b', 'spk_0', 'offline_bean', 'wespeaker-v1', 2, X'0000803F00000000', 5000, 0.9, 1, ?),
			('emb-d2', 'spk-alice', 's-d2-a', 'spk_0', 'offline_bean', 'wespeaker-v1', 2, X'0000803F00000000', 5000, 0.9, 1, ?)
	`, d1End, d2End); err != nil {
		t.Fatalf("seed speaker_embeddings: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, status, created_at)
		VALUES ('draft-d1', 's-d1-b', 'update_title', '{"title":"new"}', 'pending_review', ?)
	`, d1End); err != nil {
		t.Fatalf("seed edit_drafts: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, raw_recording_id, job_type, status, stage, attempts, max_attempts, lease_until, lease_token, created_at, updated_at)
		VALUES
			('j-d1-proc', 's-d1-a', 'a-d1-a', NULL, 'transcribe', 'processing', 'transcribing', 1, 3, ?, 'tok-d1a', ?, ?),
			('j-d1-slice-old-fail', NULL, NULL, 'raw-d1', 'slice', 'failed', 'failed', 3, 3, NULL, '', ?, ?),
			('j-d1-slice-active', NULL, NULL, 'raw-d1', 'slice', 'processing', 'vad', 1, 3, ?, 'tok-s1', ?, ?),
			('j-d2-done', 's-d2-a', 'a-d2-a', NULL, 'transcribe', 'done', 'done', 1, 3, NULL, '', ?, ?)
	`,
		FormatTimestamp(tDay2), d1Start, d1Start,
		d1Start, d1Start,
		FormatTimestamp(tDay2), d1Start, d1Start,
		d2Start, d2End,
	); err != nil {
		t.Fatalf("seed jobs: %v", err)
	}

	// 1. Archive check failure must abort atomically without deleting any old child sessions.
	archiveErr := errors.New("archive missing on disk")
	if _, err := store.ResliceRawRecording(ctx, "raw-d1", ResliceRawRecordingOptions{
		CheckArchive: func(RawRecording) error { return archiveErr },
		Now:          tDay2.Add(time.Hour),
	}); !errors.Is(err, archiveErr) {
		t.Fatalf("ResliceRawRecording missing archive err = %v, want %v", err, archiveErr)
	}
	var countD1 int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE source_recording_id = 'raw-d1'`).Scan(&countD1); err != nil || countD1 != 2 {
		t.Fatalf("expected 2 intact raw-d1 sessions after rejected reslice, got (%d, %v)", countD1, err)
	}

	// 2. Valid reslice on raw-d1 deletes ONLY raw-d1 child sessions, cancels active jobs,
	// resets raw-d1 to queued with a single new slice job, unfolds s-standalone, and keeps day2 + speaker + cross-session voiceprint intact.
	res, err := store.ResliceRawRecording(ctx, "raw-d1", ResliceRawRecordingOptions{
		CheckArchive: func(RawRecording) error { return nil },
		Now:          tDay2.Add(2 * time.Hour),
	})
	if err != nil {
		t.Fatalf("ResliceRawRecording raw-d1: %v", err)
	}
	if !slices.Equal(res.DeletedSessionIDs, []string{"s-d1-a", "s-d1-b"}) {
		t.Fatalf("DeletedSessionIDs = %v, want [s-d1-a s-d1-b]", res.DeletedSessionIDs)
	}
	if !slices.Equal(res.CancelledJobIDs, []string{"j-d1-proc", "j-d1-slice-active"}) {
		t.Fatalf("CancelledJobIDs = %v, want [j-d1-proc j-d1-slice-active]", res.CancelledJobIDs)
	}
	wantLeases := []CancelledJobLease{
		{JobID: "j-d1-proc", LeaseToken: "tok-d1a"},
		{JobID: "j-d1-slice-active", LeaseToken: "tok-s1"},
	}
	if !slices.Equal(res.CancelledLeases, wantLeases) {
		t.Fatalf("CancelledLeases = %+v, want %+v", res.CancelledLeases, wantLeases)
	}
	if !slices.Equal(res.UnfoldedSessionIDs, []string{"s-standalone"}) {
		t.Fatalf("UnfoldedSessionIDs = %v, want [s-standalone]", res.UnfoldedSessionIDs)
	}
	if res.SliceJob.JobType != "slice" || res.SliceJob.Status != "queued" || res.SliceJob.RawRecordingID != "raw-d1" {
		t.Fatalf("unexpected new slice job: %+v", res.SliceJob)
	}

	// raw-d1 still exists, status=queued, episode_count=0, pull_sync_items still synced.
	rr1, err := store.GetRawRecording(ctx, "raw-d1")
	if err != nil || rr1.Status != "queued" || rr1.EpisodeCount != 0 {
		t.Fatalf("raw-d1 after reslice = (%+v, %v), want queued episode_count=0", rr1, err)
	}
	var psStatus string
	if err := store.Reader().QueryRowContext(ctx, `SELECT status FROM pull_sync_items WHERE raw_recording_id = 'raw-d1'`).Scan(&psStatus); err != nil || psStatus != "synced" {
		t.Fatalf("pull_sync_items status = (%q, %v), want synced", psStatus, err)
	}

	// Exactly ONE slice job exists for raw-d1 (old failed and old active slice jobs removed).
	var sliceJobCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE raw_recording_id = 'raw-d1' AND job_type = 'slice'`).Scan(&sliceJobCount); err != nil || sliceJobCount != 1 {
		t.Fatalf("raw-d1 slice job count = (%d, %v), want 1", sliceJobCount, err)
	}

	// s-standalone was unfolded cleanly.
	sStd, err := store.GetSession(ctx, "s-standalone")
	if err != nil || sStd.DuplicateOfSessionID != "" {
		t.Fatalf("s-standalone after reslice = (%+v, %v), want empty duplicate_of_session_id", sStd, err)
	}

	// Day 2 raw_recording, session, segments, chunks, speaker directory, and cross-session voiceprint embedding are 100% intact.
	rr2, err := store.GetRawRecording(ctx, "raw-d2")
	if err != nil || rr2.Status != "done" || rr2.EpisodeCount != 1 {
		t.Fatalf("raw-d2 corrupted: (%+v, %v)", rr2, err)
	}
	if _, err := store.GetSession(ctx, "s-d2-a"); err != nil {
		t.Fatalf("s-d2-a missing after raw-d1 reslice: %v", err)
	}
	var spkCount, embD2Count, ftsD1Count, ftsD2Count int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speakers WHERE id = 'spk-alice'`).Scan(&spkCount)
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speaker_embeddings WHERE id = 'emb-d2' AND speaker_id = 'spk-alice' AND verified = 1`).Scan(&embD2Count)
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM transcript_segments_fts WHERE transcript_segments_fts MATCH '"关键词甲"'`).Scan(&ftsD1Count)
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM transcript_segments_fts WHERE transcript_segments_fts MATCH '"关键词乙"'`).Scan(&ftsD2Count)
	if spkCount != 1 || embD2Count != 1 || ftsD1Count != 0 || ftsD2Count != 1 {
		t.Fatalf("post-reslice invariants failed: spk=%d embD2=%d ftsD1=%d ftsD2=%d", spkCount, embD2Count, ftsD1Count, ftsD2Count)
	}
	if _, err := store.Writer().ExecContext(ctx, `INSERT INTO transcript_segments_fts(transcript_segments_fts) VALUES('integrity-check')`); err != nil {
		t.Fatalf("FTS5 integrity-check failed after reslice: %v", err)
	}

	// 3. Direct reuse check of DeleteSlicedSessionsTx (as #104 will use for deleting a single empty episode while preserving raw-d2).
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		delRes, delErr := DeleteSlicedSessionsTx(ctx, tx, []string{"s-d2-a"}, DeleteSlicedSessionsOptions{Now: tDay2.Add(3 * time.Hour)})
		if delErr != nil {
			return delErr
		}
		if !slices.Equal(delRes.DeletedSessionIDs, []string{"s-d2-a"}) {
			t.Fatalf("DeleteSlicedSessionsTx deleted = %v, want [s-d2-a]", delRes.DeletedSessionIDs)
		}
		return nil
	}); err != nil {
		t.Fatalf("DeleteSlicedSessionsTx direct call: %v", err)
	}
	// raw-d2 and speakers remain preserved!
	if _, err := store.GetRawRecording(ctx, "raw-d2"); err != nil {
		t.Fatalf("raw-d2 must remain intact after DeleteSlicedSessionsTx: %v", err)
	}
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speakers WHERE id = 'spk-alice'`).Scan(&spkCount)
	if spkCount != 1 {
		t.Fatalf("speaker spk-alice must remain intact after DeleteSlicedSessionsTx")
	}
}

func TestReslicePreservesSoleVerifiedEmbeddingAndMigratesLegacySchema(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "legacy_vp_reslice.db")

	// Simulate an existing pre-migration database with legacy NOT NULL ON DELETE CASCADE
	// on speaker_embeddings.session_id, then reopen via db.Open to verify in-place migration.
	rawDB, err := sql.Open("sqlite", buildDSN(dbPath, true))
	if err != nil {
		t.Fatalf("sql.Open legacy db: %v", err)
	}
	if err := configureWriter(ctx, rawDB); err != nil {
		_ = rawDB.Close()
		t.Fatalf("configureWriter: %v", err)
	}
	if err := InitSchema(ctx, rawDB); err != nil {
		_ = rawDB.Close()
		t.Fatalf("InitSchema initial: %v", err)
	}
	// Downgrade speaker_embeddings to legacy DDL to test migration path explicitly.
	if _, err := rawDB.ExecContext(ctx, `
		DROP TABLE speaker_embeddings;
		CREATE TABLE speaker_embeddings (
			id TEXT PRIMARY KEY,
			speaker_id TEXT REFERENCES speakers(id) ON DELETE SET NULL,
			session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			speaker_label TEXT NOT NULL,
			source_type TEXT NOT NULL,
			model_id TEXT NOT NULL,
			dim INTEGER NOT NULL,
			vector_blob BLOB NOT NULL,
			speech_ms INTEGER NOT NULL,
			quality_score REAL NOT NULL,
			verified INTEGER NOT NULL DEFAULT 0,
			sample_start_ms INTEGER NOT NULL DEFAULT 0,
			sample_end_ms INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL,
			UNIQUE (session_id, speaker_label, model_id)
		);
	`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed legacy speaker_embeddings DDL: %v", err)
	}

	const ts = "2026-12-18T10:00:00Z"
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO raw_recordings (
			id, sha256, storage_path, byte_size, original_filename, source_type, channel_layout, codec,
			started_at, ended_at, duration_ms, meta_json, status, episode_count, audio_pruned, created_at, updated_at
		) VALUES (
			'raw-sole', 'sha-sole', 'archive/2026/12/sole.ogg', 100, 'sole.ogg', 'offline_bean', 'mono_mixed', 'ogg_opus',
			?, ?, 3600000, '{}', 'done', 1, 0, ?, ?
		);
		INSERT INTO speakers (id, display_name, is_self, created_at, updated_at)
		VALUES ('spk-carol', 'Carol', 0, ?, ?);
		INSERT INTO sessions (id, title, source_recording_id, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-sole-ep', 'Sole Ep', 'raw-sole', 'offline_bean', ?, ?, 600000, 'done', ?, ?);
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, raw_recording_id, created_at)
		VALUES ('a-sole', 's-sole-ep', 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 600000, 'sha-asole', 100, 'archive/2026/12/sole.ogg', '{}', 'raw-sole', ?);
		INSERT INTO speaker_embeddings (id, speaker_id, session_id, speaker_label, source_type, model_id, dim, vector_blob, speech_ms, quality_score, verified, sample_start_ms, sample_end_ms, created_at)
		VALUES
			('emb-carol-sole', 'spk-carol', 's-sole-ep', 'spk_0', 'offline_bean', 'wespeaker-v1', 2, X'0000803F00000000', 8000, 0.96, 1, 1000, 9000, ?),
			('emb-unverified', NULL, 's-sole-ep', 'spk_1', 'offline_bean', 'wespeaker-v1', 2, X'000000000000803F', 5000, 0.80, 0, 10000, 15000, ?);
	`, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed legacy data: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	// Reopen through db.Open -> triggers ensureSpeakerEmbeddingsSchema migration.
	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open migrated db: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Before reslice: Carol has 1 verified embedding.
	before, err := store.ListVerifiedEmbeddings(ctx, "wespeaker-v1")
	if err != nil || len(before) != 1 || before[0].ID != "emb-carol-sole" {
		t.Fatalf("before reslice verified embeddings = (%+v, %v), want [emb-carol-sole]", before, err)
	}

	// Reslice raw-sole: s-sole-ep is deleted, unverified emb-unverified is deleted,
	// but Carol's sole verified embedding MUST survive in ListVerifiedEmbeddings!
	res, err := store.ResliceRawRecording(ctx, "raw-sole", ResliceRawRecordingOptions{
		CheckArchive: func(RawRecording) error { return nil },
		Now:          time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("ResliceRawRecording raw-sole: %v", err)
	}
	if !slices.Equal(res.DeletedSessionIDs, []string{"s-sole-ep"}) {
		t.Fatalf("DeletedSessionIDs = %v, want [s-sole-ep]", res.DeletedSessionIDs)
	}

	after, err := store.ListVerifiedEmbeddings(ctx, "wespeaker-v1")
	if err != nil || len(after) != 1 {
		t.Fatalf("after reslice verified embeddings = (%+v, %v), want 1 preserved verified embedding", after, err)
	}
	got := after[0]
	if got.ID != "emb-carol-sole" || got.SpeakerID != "spk-carol" || got.DisplayName != "Carol" ||
		got.SessionID != "" || got.SampleStartMs != 0 || got.SampleEndMs != 0 || !got.Verified {
		t.Fatalf("unexpected detached verified embedding: %+v", got)
	}

	counts, err := store.CountVoiceprintStats(ctx, "wespeaker-v1")
	if err != nil || counts.VerifiedEmbeddings != 1 || counts.UnmatchedEmbeddings != 0 {
		t.Fatalf("CountVoiceprintStats = (%+v, %v), want verified=1 unmatched=0", counts, err)
	}

	// Verify InitSchema + migrateLegacyWeSpeakerModelID safely handles detached (session_id IS NULL)
	// verified rows with a legacy WeSpeaker 256-dim model_id across server restarts.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO speaker_embeddings (id, speaker_id, session_id, speaker_label, source_type, model_id, dim, vector_blob, speech_ms, quality_score, verified, sample_start_ms, sample_end_ms, created_at)
		VALUES ('emb-carol-legacy-detached', 'spk-carol', NULL, 'spk_0', 'offline_bean', ?, ?, X'0000803F', 8000, 0.91, 1, 0, 0, ?)
	`, legacyWeSpeakerModelIDFilename, canonicalWeSpeakerDim, ts); err != nil {
		t.Fatalf("seed detached legacy model embedding: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store before restart reopen: %v", err)
	}
	reopened, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen db with detached legacy WeSpeaker embedding: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })

	canonList, err := reopened.ListVerifiedEmbeddings(ctx, canonicalWeSpeakerModelID)
	if err != nil || len(canonList) != 1 || canonList[0].ID != "emb-carol-legacy-detached" || canonList[0].SessionID != "" {
		t.Fatalf("canonical detached embedding after restart InitSchema = (%+v, %v), want [emb-carol-legacy-detached]", canonList, err)
	}
}

func TestListRawRecordingsOrderedByStartedAtDesc(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "raw_order.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Seed raw_recordings where an older recording (raw-dec18) has a much newer updated_at
	// (e.g. after reslicing on 2027-01-01), plus a row with empty started_at that must fall back to created_at,
	// plus a row with a non-UTC offset to verify chronological (not lexical) ordering.
	rows := []struct {
		id, sha, path, filename, startedAt, endedAt, createdAt, updatedAt string
	}{
		{
			id:        "raw-dec28",
			sha:       "sha-dec28",
			path:      "archive/2026/12/dec28.ogg",
			filename:  "dec28.ogg",
			startedAt: "2026-12-28T10:00:00Z",
			endedAt:   "2026-12-28T11:00:00Z",
			createdAt: "2026-12-28T11:05:00Z",
			updatedAt: "2026-12-28T11:10:00Z",
		},
		{
			id:        "raw-dec26-empty-start",
			sha:       "sha-dec26",
			path:      "archive/2026/12/dec26.ogg",
			filename:  "dec26.ogg",
			startedAt: "",
			endedAt:   "",
			createdAt: "2026-12-26T08:00:00Z",
			updatedAt: "2026-12-26T08:05:00Z",
		},
		{
			id:        "raw-dec24-tz",
			sha:       "sha-dec24",
			path:      "archive/2026/12/dec24.ogg",
			filename:  "dec24.ogg",
			startedAt: "2026-12-24T19:00:00+08:00", // 2026-12-24T11:00:00Z
			endedAt:   "2026-12-24T20:00:00+08:00",
			createdAt: "2026-12-24T12:05:00Z",
			updatedAt: "2026-12-24T12:10:00Z",
		},
		{
			id:        "raw-dec24-earlier-utc",
			sha:       "sha-dec24-early",
			path:      "archive/2026/12/dec24-early.ogg",
			filename:  "dec24-early.ogg",
			startedAt: "2026-12-24T10:30:00Z",
			endedAt:   "2026-12-24T11:30:00Z",
			createdAt: "2026-12-24T11:35:00Z",
			updatedAt: "2026-12-24T11:40:00Z",
		},
		{
			id:        "raw-dec18-resliced",
			sha:       "sha-dec18",
			path:      "archive/2026/12/dec18.ogg",
			filename:  "dec18.ogg",
			startedAt: "2026-12-18T09:00:00Z",
			endedAt:   "2026-12-18T10:00:00Z",
			createdAt: "2026-12-18T10:05:00Z",
			updatedAt: "2027-01-01T12:00:00Z", // newest updated_at!
		},
	}
	for _, r := range rows {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO raw_recordings (
				id, sha256, storage_path, byte_size, original_filename, source_type, channel_layout, codec,
				started_at, ended_at, duration_ms, meta_json, status, episode_count, audio_pruned, created_at, updated_at
			) VALUES (
				?, ?, ?, 1024, ?, 'offline_bean', 'mono_mixed', 'ogg_opus',
				?, ?, 3600000, '{}', 'done', 1, 0, ?, ?
			)
		`, r.id, r.sha, r.path, r.filename, r.startedAt, r.endedAt, r.createdAt, r.updatedAt); err != nil {
			t.Fatalf("seed %s: %v", r.id, err)
		}
	}

	got, err := store.ListRawRecordings(ctx, "", 20)
	if err != nil {
		t.Fatalf("ListRawRecordings: %v", err)
	}
	gotIDs := make([]string, len(got))
	for i, item := range got {
		gotIDs[i] = item.ID
	}
	wantIDs := []string{
		"raw-dec28",
		"raw-dec26-empty-start",
		"raw-dec24-tz",
		"raw-dec24-earlier-utc",
		"raw-dec18-resliced",
	}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("ListRawRecordings order = %v, want %v", gotIDs, wantIDs)
	}

	// Simulate an actual ResliceRawRecording on raw-dec18-resliced advancing its updated_at even further;
	// its position must remain last (oldest started_at).
	if _, err := store.ResliceRawRecording(ctx, "raw-dec18-resliced", ResliceRawRecordingOptions{
		CheckArchive: func(RawRecording) error { return nil },
		Now:          time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("ResliceRawRecording raw-dec18-resliced: %v", err)
	}

	gotAfter, err := store.ListRawRecordings(ctx, "", 20)
	if err != nil {
		t.Fatalf("ListRawRecordings after reslice: %v", err)
	}
	gotAfterIDs := make([]string, len(gotAfter))
	for i, item := range gotAfter {
		gotAfterIDs[i] = item.ID
	}
	if !slices.Equal(gotAfterIDs, wantIDs) {
		t.Fatalf("ListRawRecordings after reslice order = %v, want %v", gotAfterIDs, wantIDs)
	}
}
