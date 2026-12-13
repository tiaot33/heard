package db

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestMigrationV9UpgradeFromV8PreservesDataAndEnforcesJobChecks(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "legacy-v8.db")

	rawDB, err := sql.Open("sqlite", buildDSN(dbPath, true))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if err := configureWriter(ctx, rawDB); err != nil {
		_ = rawDB.Close()
		t.Fatalf("configureWriter: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			applied_at TEXT NOT NULL
		)
	`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("create schema_migrations: %v", err)
	}

	now := "2026-12-12T08:00:00Z"
	for _, m := range migrations {
		if m.version >= 9 {
			continue
		}
		if _, err := rawDB.ExecContext(ctx, m.sql); err != nil {
			_ = rawDB.Close()
			t.Fatalf("apply v%d: %v", m.version, err)
		}
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)`, m.version, m.name, now); err != nil {
			_ = rawDB.Close()
			t.Fatalf("record v%d: %v", m.version, err)
		}
	}

	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('sess-v8', 'V8 Meeting', 'desktop_macos', ?, ?, 60000, 'queued', ?, ?)
	`, now, now, now, now); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v8 session: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('asset-v8', 'sess-v8', 'primary', 'desktop_macos', 'dual_me_remote', 'wav', ?, ?, 60000, 'sha-v8', 128, 'archive/2026/12/v8.wav', '{}', ?)
	`, now, now, now); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v8 asset: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
		VALUES ('job-v8', 'sess-v8', 'asset-v8', 'transcribe', 'queued', 'ingested', 0, 3, ?, ?)
	`, now, now); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v8 job: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close v8 db: %v", err)
	}

	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open (v8 -> v9): %v", err)
	}
	defer store.Close()

	sess, err := store.GetSession(ctx, "sess-v8")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.Kind != SessionKindMeeting {
		t.Fatalf("upgraded session kind = %q, want %q", sess.Kind, SessionKindMeeting)
	}

	job, err := store.GetJob(ctx, "job-v8")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.SessionID != "sess-v8" || job.AssetID != "asset-v8" || job.JobType != "transcribe" || job.RawRecordingID != "" {
		t.Fatalf("upgraded job mismatch: %+v", job)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, raw_recording_id, job_type, status, stage, created_at, updated_at)
		VALUES ('bad-slice', NULL, NULL, NULL, 'slice', 'queued', 'ingested', ?, ?)
	`, now, now); err == nil {
		t.Fatal("expected CHECK constraint to reject slice job with NULL raw_recording_id")
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, raw_recording_id, job_type, status, stage, created_at, updated_at)
		VALUES ('bad-transcribe', NULL, NULL, NULL, 'transcribe', 'queued', 'ingested', ?, ?)
	`, now, now); err == nil {
		t.Fatal("expected CHECK constraint to reject transcribe job with NULL session_id/asset_id")
	}
}

func TestDeleteSessionSharedRawArchiveRefcountAndRetrySliceJob(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "raw_refcount.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	ts := FormatTimestamp(t0)
	rawSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	rawPath := "archive/2026/12/raw.wav"

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO raw_recordings (
			id, sha256, storage_path, byte_size, original_filename,
			source_type, channel_layout, codec, started_at, ended_at, duration_ms,
			meta_json, status, created_at, updated_at
		) VALUES ('raw-1', ?, ?, 5000, 'day.wav', 'offline_bean', 'mono_mixed', 'wav', ?, ?, 3600000, '{}', 'queued', ?, ?)
	`, rawSHA, rawPath, ts, FormatTimestamp(t0.Add(time.Hour)), ts, ts); err != nil {
		t.Fatalf("insert raw_recording: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO pull_sync_items (source_name, external_id, asset_id, session_id, raw_recording_id, sha256, status, created_at)
		VALUES ('plaud', 'ext-raw-1', '', '', 'raw-1', ?, 'synced', ?)
	`, rawSHA, ts); err != nil {
		t.Fatalf("insert pull_sync_item: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, raw_recording_id, job_type, status, stage, created_at, updated_at)
		VALUES ('job-slice-1', NULL, NULL, 'raw-1', 'slice', 'queued', 'ingested', ?, ?)
	`, ts, ts); err != nil {
		t.Fatalf("insert slice job: %v", err)
	}

	claimed, ok, err := store.ClaimNextJob(ctx, t0.Add(time.Second), 5*time.Minute)
	if err != nil || !ok || claimed.ID != "job-slice-1" || claimed.RawRecordingID != "raw-1" {
		t.Fatalf("ClaimNextJob slice = (%+v, %v, %v)", claimed, ok, err)
	}

	removed, err := store.RemoveUnreferencedArchivePath(ctx, rawPath, func() (bool, error) {
		return true, nil
	})
	if err != nil || removed {
		t.Fatalf("unfinished raw recording allowed archive removal: removed=%v err=%v", removed, err)
	}

	if err := store.FailJob(ctx, claimed.ID, claimed.LeaseToken, "boom", t0.Add(2*time.Second)); err != nil {
		t.Fatalf("FailJob slice: %v", err)
	}
	rr, err := store.GetRawRecording(ctx, "raw-1")
	if err != nil || rr.Status != "failed" {
		t.Fatalf("raw recording after fail = (%+v, %v)", rr, err)
	}
	retried, err := store.RetryFailedJob(ctx, claimed.ID, t0.Add(3*time.Second))
	if err != nil || retried.Status != "queued" || retried.RawRecordingID != "raw-1" {
		t.Fatalf("RetryFailedJob slice = (%+v, %v)", retried, err)
	}
	rr, _ = store.GetRawRecording(ctx, "raw-1")
	if rr.Status != "queued" {
		t.Fatalf("raw recording after retry status = %q, want queued", rr.Status)
	}

	claimed, ok, err = store.ClaimNextJob(ctx, t0.Add(4*time.Second), 5*time.Minute)
	if err != nil || !ok {
		t.Fatalf("reclaim slice job: ok=%v err=%v", ok, err)
	}

	if err := store.CompleteSliceJob(ctx, SliceCompletion{
		JobID:          claimed.ID,
		LeaseToken:     claimed.LeaseToken,
		RawRecordingID: "raw-1",
		Episodes: []SlicedEpisodeInsert{
			{
				Kind:           SessionKindConversation,
				StartedAt:      FormatTimestamp(t0.Add(5 * time.Minute)),
				EndedAt:        FormatTimestamp(t0.Add(15 * time.Minute)),
				DurationMs:     600000,
				SourceOffsetMs: 300000,
				SourceEndMs:    900000,
			},
			{
				Kind:           SessionKindVoiceNote,
				StartedAt:      FormatTimestamp(t0.Add(30 * time.Minute)),
				EndedAt:        FormatTimestamp(t0.Add(35 * time.Minute)),
				DurationMs:     300000,
				SourceOffsetMs: 1800000,
				SourceEndMs:    2100000,
			},
		},
		Now: t0.Add(5 * time.Second),
	}); err != nil {
		t.Fatalf("CompleteSliceJob: %v", err)
	}

	rows, err := store.Reader().QueryContext(ctx, `SELECT id FROM sessions WHERE source_recording_id = 'raw-1' ORDER BY started_at ASC`)
	if err != nil {
		t.Fatalf("query sliced sessions: %v", err)
	}
	var epIDs []string
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		epIDs = append(epIDs, id)
	}
	_ = rows.Close()
	if len(epIDs) != 2 {
		t.Fatalf("expected 2 sliced sessions, got %v", epIDs)
	}

	paths1, err := store.DeleteSession(ctx, epIDs[0])
	if err != nil {
		t.Fatalf("DeleteSession ep1: %v", err)
	}
	if len(paths1) != 0 {
		t.Fatalf("expected 0 exclusive paths after deleting ep1, got %v", paths1)
	}
	if _, err := store.GetRawRecording(ctx, "raw-1"); err != nil {
		t.Fatalf("raw-1 should still exist while ep2 remains: %v", err)
	}

	paths2, err := store.DeleteSession(ctx, epIDs[1])
	if err != nil {
		t.Fatalf("DeleteSession ep2: %v", err)
	}
	if len(paths2) != 1 || paths2[0] != rawPath {
		t.Fatalf("expected exclusive path [%q], got %v", rawPath, paths2)
	}
	if _, err := store.GetRawRecording(ctx, "raw-1"); err != sql.ErrNoRows {
		t.Fatalf("expected orphaned raw-1 deleted, err=%v", err)
	}
	item, found, err := store.GetPullSyncItem(ctx, "plaud", "ext-raw-1")
	if err != nil || !found || item.Status != PullSyncItemStatusDeleted || item.RawRecordingID != "" || item.AssetID != "" {
		t.Fatalf("pull_sync_item = (%+v, %v, %v), want deleted with cleared ids", item, found, err)
	}
	removed, err = store.RemoveUnreferencedArchivePath(ctx, rawPath, func() (bool, error) {
		return true, nil
	})
	if err != nil || !removed {
		t.Fatalf("expected archive removable after deleting last episode: removed=%v err=%v", removed, err)
	}
}

func TestReimportBeforeArchiveCleanupBlocksUnlinkAcrossAllRawStatuses(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "reimport_guard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	ts := FormatTimestamp(t0)
	sharedPath := "archive/2026/12/reimport.wav"

	for i, status := range []string{"queued", "processing", "failed", "done"} {
		rawID := "raw-" + status
		sha := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" + string(rune('0'+i))
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO raw_recordings (
				id, sha256, storage_path, byte_size, original_filename,
				source_type, channel_layout, codec, started_at, ended_at, duration_ms,
				meta_json, status, episode_count, created_at, updated_at
			) VALUES (?, ?, ?, 5000, 'reimport.wav', 'offline_bean', 'mono_mixed', 'wav', ?, ?, 3600000, '{}', ?, 0, ?, ?)
		`, rawID, sha, sharedPath, ts, FormatTimestamp(t0.Add(time.Hour)), status, ts, ts); err != nil {
			t.Fatalf("insert raw %s: %v", status, err)
		}

		called := false
		removed, err := store.RemoveUnreferencedArchivePath(ctx, sharedPath, func() (bool, error) {
			called = true
			return true, nil
		})
		if err != nil || removed || called {
			t.Fatalf("status=%s: expected archive unlink blocked, got removed=%v called=%v err=%v", status, removed, called, err)
		}

		if _, err := store.Writer().ExecContext(ctx, `DELETE FROM raw_recordings WHERE id = ?`, rawID); err != nil {
			t.Fatalf("delete raw %s: %v", status, err)
		}
	}

	called := false
	removed, err := store.RemoveUnreferencedArchivePath(ctx, sharedPath, func() (bool, error) {
		called = true
		return true, nil
	})
	if err != nil || !removed || !called {
		t.Fatalf("expected archive removable once all raw_recordings deleted, got removed=%v called=%v err=%v", removed, called, err)
	}
}

func TestListDualTrackWindowsReturnsExactPerAssetWindows(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "dual_gap.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	ts := FormatTimestamp(t0)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, timestamp_trusted, created_at, updated_at)
		VALUES ('sess-dual-gap', 'Chunked Meeting', 'meeting', 'desktop_macos', ?, ?, 3600000, 'done', 1, ?, ?)
	`, FormatTimestamp(t0), FormatTimestamp(t0.Add(60*time.Minute)), ts, ts); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, chunk_index, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES
			('a-chunk-0', 'sess-dual-gap', 0, 'primary', 'desktop_macos', 'dual_me_remote', 'wav', ?, ?, 600000, 'sha-c0', 100, 'archive/2026/12/c0.wav', '{}', ?),
			('a-chunk-1', 'sess-dual-gap', 1, 'primary', 'desktop_macos', 'dual_me_remote', 'wav', ?, ?, 600000, 'sha-c1', 100, 'archive/2026/12/c1.wav', '{}', ?)
	`,
		FormatTimestamp(t0), FormatTimestamp(t0.Add(10*time.Minute)), ts,
		FormatTimestamp(t0.Add(50*time.Minute)), FormatTimestamp(t0.Add(60*time.Minute)), ts,
	); err != nil {
		t.Fatalf("seed dual assets: %v", err)
	}

	windows, err := store.ListDualTrackWindows(ctx, t0.Add(-5*time.Minute), t0.Add(65*time.Minute))
	if err != nil {
		t.Fatalf("ListDualTrackWindows: %v", err)
	}
	if len(windows) != 2 {
		t.Fatalf("len(windows) = %d, want 2 separate asset windows: %+v", len(windows), windows)
	}
	if windows[0].EndedAt != FormatTimestamp(t0.Add(10*time.Minute)) || windows[1].StartedAt != FormatTimestamp(t0.Add(50*time.Minute)) {
		t.Fatalf("expected 40m gap preserved between dual chunks, got %+v", windows)
	}
}

func TestCompleteSliceJobAtomicDualReevaluationAndSliceOnlyClaim(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "slice_toctou.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	ts := FormatTimestamp(t0)

	seedRaw := func(rawID, jobID, sha string) {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO raw_recordings (
				id, sha256, storage_path, byte_size, original_filename,
				source_type, channel_layout, codec, started_at, ended_at, duration_ms,
				meta_json, timestamp_trusted, status, created_at, updated_at
			) VALUES (?, ?, 'archive/2026/12/raw.wav', 5000, 'raw.wav', 'offline_bean', 'mono_mixed', 'wav', ?, ?, 3600000, '{}', 1, 'queued', ?, ?)
		`, rawID, sha, FormatTimestamp(t0), FormatTimestamp(t0.Add(time.Hour)), ts, ts); err != nil {
			t.Fatalf("seed raw %s: %v", rawID, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO jobs (id, session_id, asset_id, raw_recording_id, job_type, status, stage, created_at, updated_at)
			VALUES (?, NULL, NULL, ?, 'slice', 'queued', 'ingested', ?, ?)
		`, jobID, rawID, ts, ts); err != nil {
			t.Fatalf("seed slice job %s: %v", jobID, err)
		}
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, timestamp_trusted, created_at, updated_at)
		VALUES ('dual-del', 'Meeting', 'meeting', 'desktop_macos', ?, ?, 600000, 'done', 1, ?, ?)
	`, FormatTimestamp(t0.Add(10*time.Minute)), FormatTimestamp(t0.Add(20*time.Minute)), ts, ts); err != nil {
		t.Fatalf("seed dual-del: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('a-dual-del', 'dual-del', 'primary', 'desktop_macos', 'dual_me_remote', 'wav', ?, ?, 600000, 'sha-dual-del', 100, 'archive/2026/12/d.wav', '{}', ?)
	`, FormatTimestamp(t0.Add(10*time.Minute)), FormatTimestamp(t0.Add(20*time.Minute)), ts); err != nil {
		t.Fatalf("seed dual-del asset: %v", err)
	}

	seedRaw("raw-del-race", "job-del-race", "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc")
	j1, ok, err := store.ClaimNextSliceJob(ctx, t0.Add(time.Second), 5*time.Minute)
	if err != nil || !ok || j1.ID != "job-del-race" {
		t.Fatalf("ClaimNextSliceJob j1 = (%+v, %v, %v)", j1, ok, err)
	}

	if _, err := store.DeleteSession(ctx, "dual-del"); err != nil {
		t.Fatalf("DeleteSession dual-del: %v", err)
	}

	var sawDuals int
	if err := store.CompleteSliceJob(ctx, SliceCompletion{
		JobID:          j1.ID,
		LeaseToken:     j1.LeaseToken,
		RawRecordingID: "raw-del-race",
		ResolveEpisodes: func(dualWindows []DualTrackWindow) ([]SlicedEpisodeInsert, []SlicedBackupInsert, error) {
			sawDuals = len(dualWindows)
			if len(dualWindows) == 0 {
				return []SlicedEpisodeInsert{{
					Kind:           SessionKindConversation,
					StartedAt:      FormatTimestamp(t0.Add(12 * time.Minute)),
					EndedAt:        FormatTimestamp(t0.Add(18 * time.Minute)),
					DurationMs:     360000,
					SourceOffsetMs: 720000,
					SourceEndMs:    1080000,
				}}, nil, nil
			}
			return nil, nil, nil
		},
		Now: t0.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("CompleteSliceJob delete race: %v", err)
	}
	if sawDuals != 0 {
		t.Fatalf("expected 0 dual windows after concurrent delete, got %d", sawDuals)
	}
	rr1, _ := store.GetRawRecording(ctx, "raw-del-race")
	if rr1.EpisodeCount != 1 {
		t.Fatalf("raw-del-race episode_count = %d, want 1", rr1.EpisodeCount)
	}

	if _, ok, err := store.ClaimNextSliceJob(ctx, t0.Add(3*time.Second), 5*time.Minute); err != nil || ok {
		t.Fatalf("ClaimNextSliceJob must not claim transcribe jobs: ok=%v err=%v", ok, err)
	}

	seedRaw("raw-new-race", "job-new-race", "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd")
	j2, ok, err := store.ClaimNextSliceJob(ctx, t0.Add(4*time.Second), 5*time.Minute)
	if err != nil || !ok || j2.ID != "job-new-race" {
		t.Fatalf("ClaimNextSliceJob j2 = (%+v, %v, %v)", j2, ok, err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, timestamp_trusted, created_at, updated_at)
		VALUES ('dual-new', 'New Meeting', 'meeting', 'desktop_macos', ?, ?, 600000, 'queued', 1, ?, ?)
	`, FormatTimestamp(t0.Add(30*time.Minute)), FormatTimestamp(t0.Add(40*time.Minute)), ts, ts); err != nil {
		t.Fatalf("seed dual-new: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('a-dual-new', 'dual-new', 'primary', 'desktop_macos', 'dual_me_remote', 'wav', ?, ?, 600000, 'sha-dual-new', 100, 'archive/2026/12/d2.wav', '{}', ?)
	`, FormatTimestamp(t0.Add(30*time.Minute)), FormatTimestamp(t0.Add(40*time.Minute)), ts); err != nil {
		t.Fatalf("seed dual-new asset: %v", err)
	}

	if err := store.CompleteSliceJob(ctx, SliceCompletion{
		JobID:          j2.ID,
		LeaseToken:     j2.LeaseToken,
		RawRecordingID: "raw-new-race",
		ResolveEpisodes: func(dualWindows []DualTrackWindow) ([]SlicedEpisodeInsert, []SlicedBackupInsert, error) {
			sawDuals = len(dualWindows)
			if len(dualWindows) == 1 && dualWindows[0].SessionID == "dual-new" {
				return nil, []SlicedBackupInsert{{
					TargetSessionID: "dual-new",
					StartedAt:       FormatTimestamp(t0.Add(32 * time.Minute)),
					EndedAt:         FormatTimestamp(t0.Add(38 * time.Minute)),
					DurationMs:      360000,
					SourceOffsetMs:  1920000,
					SourceEndMs:     2280000,
				}}, nil
			}
			return nil, nil, nil
		},
		Now: t0.Add(5 * time.Second),
	}); err != nil {
		t.Fatalf("CompleteSliceJob new desktop race: %v", err)
	}
	if sawDuals != 1 {
		t.Fatalf("expected 1 dual window after concurrent insert, got %d", sawDuals)
	}
	rr2, _ := store.GetRawRecording(ctx, "raw-new-race")
	if rr2.EpisodeCount != 0 {
		t.Fatalf("raw-new-race episode_count = %d, want 0", rr2.EpisodeCount)
	}
	dualAssets, err := store.ListSessionAudioAssets(ctx, "dual-new")
	if err != nil || len(dualAssets) != 2 {
		t.Fatalf("dual-new assets = (%+v, %v), want primary + backup", dualAssets, err)
	}
}
