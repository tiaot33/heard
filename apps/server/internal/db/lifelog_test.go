package db

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestJobsCheckConstraints(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "jobs-check.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := "2026-12-12T08:00:00Z"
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

func TestCompleteSliceJobAndSliceOnlyClaim(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "slice_only.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	ts := FormatTimestamp(t0)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO raw_recordings (
			id, sha256, storage_path, byte_size, original_filename,
			source_type, channel_layout, codec, started_at, ended_at, duration_ms,
			meta_json, timestamp_trusted, status, created_at, updated_at
		) VALUES ('raw-1', 'cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc', 'archive/2026/12/raw.wav', 5000, 'raw.wav', 'offline_bean', 'mono_mixed', 'wav', ?, ?, 3600000, '{}', 1, 'queued', ?, ?)
	`, FormatTimestamp(t0), FormatTimestamp(t0.Add(time.Hour)), ts, ts); err != nil {
		t.Fatalf("seed raw: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, raw_recording_id, job_type, status, stage, created_at, updated_at)
		VALUES ('job-slice-only', NULL, NULL, 'raw-1', 'slice', 'queued', 'ingested', ?, ?)
	`, ts, ts); err != nil {
		t.Fatalf("seed slice job: %v", err)
	}

	j1, ok, err := store.ClaimNextSliceJob(ctx, t0.Add(time.Second), 5*time.Minute)
	if err != nil || !ok || j1.ID != "job-slice-only" {
		t.Fatalf("ClaimNextSliceJob j1 = (%+v, %v, %v)", j1, ok, err)
	}

	if err := store.CompleteSliceJob(ctx, SliceCompletion{
		JobID:          j1.ID,
		LeaseToken:     j1.LeaseToken,
		RawRecordingID: "raw-1",
		Episodes: []SlicedEpisodeInsert{{
			Kind:           SessionKindConversation,
			StartedAt:      FormatTimestamp(t0.Add(12 * time.Minute)),
			EndedAt:        FormatTimestamp(t0.Add(18 * time.Minute)),
			DurationMs:     360000,
			SourceOffsetMs: 720000,
			SourceEndMs:    1080000,
		}},
		Now: t0.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("CompleteSliceJob: %v", err)
	}
	rr1, err := store.GetRawRecording(ctx, "raw-1")
	if err != nil || rr1.EpisodeCount != 1 || rr1.Status != "done" {
		t.Fatalf("raw-1 = (%+v, %v), want done with episode_count=1", rr1, err)
	}

	if _, ok, err := store.ClaimNextSliceJob(ctx, t0.Add(3*time.Second), 5*time.Minute); err != nil || ok {
		t.Fatalf("ClaimNextSliceJob must not claim transcribe jobs: ok=%v err=%v", ok, err)
	}
}

func TestOpenExistingDBWithLegacyExtraAssetColumn(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "legacy_extra_col.db")
	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open initial: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		ALTER TABLE audio_assets ADD COLUMN legacy_unused_json TEXT NOT NULL DEFAULT ''
	`); err != nil {
		t.Fatalf("add legacy column: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close initial: %v", err)
	}

	reopened, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen DB with extra column: %v", err)
	}
	defer reopened.Close()

	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	ts := FormatTimestamp(t0)
	if _, err := reopened.Writer().ExecContext(ctx, `
		INSERT INTO raw_recordings (
			id, sha256, storage_path, byte_size, original_filename,
			source_type, channel_layout, codec, started_at, ended_at, duration_ms,
			meta_json, timestamp_trusted, status, created_at, updated_at
		) VALUES ('raw-legacy', 'dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd', 'archive/2026/12/raw.ogg', 5000, 'raw.ogg', 'offline_bean', 'mono_mixed', 'opus', ?, ?, 3600000, '{}', 1, 'queued', ?, ?)
	`, ts, FormatTimestamp(t0.Add(time.Hour)), ts, ts); err != nil {
		t.Fatalf("seed raw: %v", err)
	}
	if _, err := reopened.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, raw_recording_id, job_type, status, stage, created_at, updated_at)
		VALUES ('job-legacy', NULL, NULL, 'raw-legacy', 'slice', 'queued', 'ingested', ?, ?)
	`, ts, ts); err != nil {
		t.Fatalf("seed slice job: %v", err)
	}

	j, ok, err := reopened.ClaimNextSliceJob(ctx, t0.Add(time.Second), 5*time.Minute)
	if err != nil || !ok {
		t.Fatalf("ClaimNextSliceJob = (%v, %v)", ok, err)
	}
	if err := reopened.CompleteSliceJob(ctx, SliceCompletion{
		JobID:          j.ID,
		LeaseToken:     j.LeaseToken,
		RawRecordingID: "raw-legacy",
		Episodes: []SlicedEpisodeInsert{{
			Kind:           SessionKindConversation,
			StartedAt:      FormatTimestamp(t0.Add(5 * time.Minute)),
			EndedAt:        FormatTimestamp(t0.Add(10 * time.Minute)),
			DurationMs:     300000,
			SourceOffsetMs: 300000,
			SourceEndMs:    600000,
		}},
		Now: t0.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("CompleteSliceJob on DB with extra column: %v", err)
	}

	var sessID, assetID string
	if err := reopened.Reader().QueryRowContext(ctx, `SELECT id, primary_asset_id FROM sessions WHERE source_recording_id = 'raw-legacy'`).Scan(&sessID, &assetID); err != nil {
		t.Fatalf("query sliced session: %v", err)
	}
	asset, err := reopened.GetAudioAsset(ctx, assetID)
	if err != nil || asset.SourceOffsetMs != 300000 || asset.SourceEndMs != 600000 {
		t.Fatalf("GetAudioAsset = (%+v, %v)", asset, err)
	}
	list, err := reopened.ListSessionAudioAssets(ctx, sessID)
	if err != nil || len(list) != 1 || list[0].ID != assetID {
		t.Fatalf("ListSessionAudioAssets = (%+v, %v)", list, err)
	}
}

func TestArchiveSHA256MigrationAndSlicePropagation(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "archive_sha_migration.db")
	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	t0 := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	ts := FormatTimestamp(t0)
	origSHA := "1111111111111111111111111111111111111111111111111111111111111111"
	archSHA := "2222222222222222222222222222222222222222222222222222222222222222"

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO raw_recordings (
			id, sha256, archive_sha256, storage_path, byte_size, original_filename,
			source_type, channel_layout, codec, started_at, ended_at, duration_ms,
			meta_json, timestamp_trusted, status, created_at, updated_at
		) VALUES ('raw-transcoded', ?, ?, 'archive/2026/12/raw.ogg', 4096, 'raw.wav', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 3600000, '{}', 1, 'queued', ?, ?)
	`, origSHA, archSHA, ts, FormatTimestamp(t0.Add(time.Hour)), ts, ts); err != nil {
		t.Fatalf("seed transcoded raw recording: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, raw_recording_id, job_type, status, stage, created_at, updated_at)
		VALUES ('job-transcoded', NULL, NULL, 'raw-transcoded', 'slice', 'queued', 'ingested', ?, ?)
	`, ts, ts); err != nil {
		t.Fatalf("seed slice job: %v", err)
	}

	rr, err := store.GetRawRecording(ctx, "raw-transcoded")
	if err != nil {
		t.Fatalf("GetRawRecording: %v", err)
	}
	if rr.SHA256 != origSHA || rr.ArchiveSHA256 != archSHA || rr.EffectiveArchiveSHA256() != archSHA {
		t.Fatalf("unexpected raw recording hashes: %+v", rr)
	}

	j, ok, err := store.ClaimNextSliceJob(ctx, t0.Add(time.Second), 5*time.Minute)
	if err != nil || !ok {
		t.Fatalf("ClaimNextSliceJob = (%v, %v)", ok, err)
	}
	if err := store.CompleteSliceJob(ctx, SliceCompletion{
		JobID:          j.ID,
		LeaseToken:     j.LeaseToken,
		RawRecordingID: "raw-transcoded",
		Episodes: []SlicedEpisodeInsert{{
			Kind:           SessionKindConversation,
			StartedAt:      FormatTimestamp(t0.Add(5 * time.Minute)),
			EndedAt:        FormatTimestamp(t0.Add(15 * time.Minute)),
			DurationMs:     600000,
			SourceOffsetMs: 300000,
			SourceEndMs:    900000,
		}},
		Now: t0.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("CompleteSliceJob: %v", err)
	}

	var assetID string
	if err := store.Reader().QueryRowContext(ctx, `SELECT primary_asset_id FROM sessions WHERE source_recording_id = 'raw-transcoded'`).Scan(&assetID); err != nil {
		t.Fatalf("query sliced asset id: %v", err)
	}
	asset, err := store.GetAudioAsset(ctx, assetID)
	if err != nil {
		t.Fatalf("GetAudioAsset: %v", err)
	}
	if asset.ArchiveSHA256 != archSHA || asset.EffectiveArchiveSHA256() != archSHA {
		t.Fatalf("sliced asset ArchiveSHA256 = %q, want %q", asset.ArchiveSHA256, archSHA)
	}
	if asset.SHA256 == archSHA || asset.SHA256 == origSHA {
		t.Fatalf("sliced asset SHA256 = %q should be derived per-window hash", asset.SHA256)
	}
}
