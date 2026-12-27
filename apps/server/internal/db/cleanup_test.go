package db

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func assertZeroForeignKeyViolations(t *testing.T, store *Store) {
	t.Helper()
	rows, err := store.Reader().QueryContext(t.Context(), `PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatalf("PRAGMA foreign_key_check: %v", err)
	}
	defer rows.Close()
	if rows.Next() {
		var tbl, parent string
		var rowid, fkid any
		_ = rows.Scan(&tbl, &rowid, &parent, &fkid)
		t.Fatalf("foreign key violation found: table=%q rowid=%v parent=%q fkid=%v", tbl, rowid, parent, fkid)
	}
}

func TestCleanupEmptySessionSlicedPreservesRawRecordingAndVoiceprints(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "cleanup_sliced.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(now)

	leaseUntil := FormatTimestamp(now.Add(5 * time.Minute))

	// Seed a raw recording, a pull_sync_item linked to it, an unrelated confirmed speaker + voiceprint,
	// and two sliced child sessions with queued transcribe jobs.
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := store.Writer().ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("seed exec failed: %v\nquery: %s", err, q)
		}
	}
	mustExec(`
		INSERT INTO raw_recordings (
			id, sha256, archive_sha256, storage_path, byte_size, original_filename,
			source_type, channel_layout, codec, started_at, ended_at, duration_ms,
			meta_json, status, episode_count, created_at, updated_at
		) VALUES (
			'raw-1', 'sha-raw-1', 'sha-raw-1', 'archive/raw-1.ogg', 4096, 'bean.ogg',
			'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 18000000,
			'{}', 'done', 2, ?, ?
		)`, nowStr, nowStr, nowStr, nowStr)
	mustExec(`
		INSERT INTO pull_sync_items (source_name, external_id, asset_id, session_id, raw_recording_id, sha256, status, created_at, updated_at)
		VALUES ('plaud', 'ext-raw-1', '', '', 'raw-1', 'sha-raw-1', 'synced', ?, ?)`, nowStr, nowStr)
	mustExec(`
		INSERT INTO speakers (id, display_name, is_self, created_at, updated_at)
		VALUES ('spk-self', '机主', 1, ?, ?)`, nowStr, nowStr)
	mustExec(`
		INSERT INTO sessions (
			id, title, kind, source_recording_id, source_type, started_at, ended_at, duration_ms,
			primary_asset_id, status, created_at, updated_at
		) VALUES
			('sess-other', 'Other Confirmed', 'meeting', '', 'desktop_macos', ?, ?, 60000, 'asset-other', 'done', ?, ?),
			('sess-ep1', '', 'conversation', 'raw-1', 'offline_bean', ?, ?, 60000, 'asset-ep1', 'queued', ?, ?),
			('sess-ep2', '', 'conversation', 'raw-1', 'offline_bean', ?, ?, 60000, 'asset-ep2', 'queued', ?, ?)`,
		nowStr, nowStr, nowStr, nowStr,
		nowStr, nowStr, nowStr, nowStr,
		nowStr, nowStr, nowStr, nowStr)
	mustExec(`
		INSERT INTO audio_assets (
			id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout, codec,
			started_at, ended_at, duration_ms, sha256, archive_sha256, byte_size, storage_path,
			meta_json, source_offset_ms, source_end_ms, raw_recording_id, created_at
		) VALUES
			('asset-other', 'sess-other', 0, 1, 'primary', 'desktop_macos', 'dual_me_remote', 'ogg_opus', ?, ?, 60000, 'sha-other', 'sha-other', 1024, 'archive/other.ogg', '{}', 0, 0, '', ?),
			('asset-ep1', 'sess-ep1', 0, 1, 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 60000, 'sha-ep1', 'sha-raw-1', 4096, 'archive/raw-1.ogg', '{}', 0, 60000, 'raw-1', ?),
			('asset-ep2', 'sess-ep2', 0, 1, 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 60000, 'sha-ep2', 'sha-raw-1', 4096, 'archive/raw-1.ogg', '{}', 120000, 180000, 'raw-1', ?)`,
		nowStr, nowStr, nowStr,
		nowStr, nowStr, nowStr,
		nowStr, nowStr, nowStr)
	mustExec(`
		INSERT INTO speaker_embeddings (
			id, speaker_id, session_id, speaker_label, source_type, model_id, dim,
			vector_blob, speech_ms, quality_score, verified, created_at
		) VALUES (
			'emb-other', 'spk-self', 'sess-other', '[我]', 'desktop_macos', 'm1', 4,
			X'0000803f000000000000000000000000', 8000, 0.9, 1, ?
		)`, nowStr)
	mustExec(`
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, lease_token, lease_until, created_at, updated_at)
		VALUES
			('job-ep1', 'sess-ep1', 'asset-ep1', 'transcribe', 'processing', 'transcribing', 'tok-ep1', ?, ?, ?),
			('job-ep2', 'sess-ep2', 'asset-ep2', 'transcribe', 'processing', 'transcribing', 'tok-ep2', ?, ?, ?)`,
		leaseUntil, nowStr, nowStr,
		leaseUntil, nowStr, nowStr)

	// Clean up ep1.
	res1, err := store.CleanupEmptySession(ctx, "job-ep1", "tok-ep1", "sess-ep1", "asset-ep1", true, "", now)
	if err != nil {
		t.Fatalf("CleanupEmptySession ep1: %v", err)
	}
	if !res1.Deleted || res1.SourceRecordingID != "raw-1" || !res1.RawRecordingKept {
		t.Fatalf("unexpected cleanup result ep1: %+v", res1)
	}
	if _, err := store.GetSession(ctx, "sess-ep1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sess-ep1 deleted, got err=%v", err)
	}
	rr, err := store.GetRawRecording(ctx, "raw-1")
	if err != nil {
		t.Fatalf("raw_recordings must survive child cleanup: %v", err)
	}
	if rr.EpisodeCount != 1 {
		t.Fatalf("raw_recordings.episode_count = %d, want 1", rr.EpisodeCount)
	}

	// Clean up ep2 as well -> raw_recordings MUST STILL survive with episode_count=0!
	res2, err := store.CleanupEmptySession(ctx, "job-ep2", "tok-ep2", "sess-ep2", "asset-ep2", true, "", now)
	if err != nil {
		t.Fatalf("CleanupEmptySession ep2: %v", err)
	}
	if !res2.Deleted || !res2.RawRecordingKept {
		t.Fatalf("unexpected cleanup result ep2: %+v", res2)
	}
	rr2, err := store.GetRawRecording(ctx, "raw-1")
	if err != nil {
		t.Fatalf("raw_recordings must survive deleting all child episodes: %v", err)
	}
	if rr2.EpisodeCount != 0 {
		t.Fatalf("raw_recordings.episode_count = %d, want 0", rr2.EpisodeCount)
	}

	// Verify pull_sync_items for raw-1 stays synced, and speaker + other embedding survive.
	var psStatus string
	if err := store.Reader().QueryRowContext(ctx, `SELECT status FROM pull_sync_items WHERE external_id = 'ext-raw-1'`).Scan(&psStatus); err != nil || psStatus != "synced" {
		t.Fatalf("pull_sync_items status = (%q, %v), want synced", psStatus, err)
	}
	var spkCount, embCount int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speakers WHERE id = 'spk-self'`).Scan(&spkCount)
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speaker_embeddings WHERE id = 'emb-other'`).Scan(&embCount)
	if spkCount != 1 || embCount != 1 {
		t.Fatalf("speakers/embeddings damaged: spk=%d emb=%d", spkCount, embCount)
	}
	assertZeroForeignKeyViolations(t, store)
}

func TestCleanupEmptySessionIndependentAndSafetyGuards(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "cleanup_guards.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 28, 11, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(now)
	leaseUntil := FormatTimestamp(now.Add(5 * time.Minute))

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := store.Writer().ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("seed exec failed: %v\nquery: %s", err, q)
		}
	}

	// 1. Independent session with pull_sync_items -> deleted cleanly, pull_sync tombstoned, zero FKs.
	mustExec(`
		INSERT INTO sessions (id, title, kind, source_recording_id, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
		VALUES ('sess-ind', '', 'conversation', '', 'offline_bean', ?, ?, 30000, 'asset-ind', 'processing', ?, ?)`,
		nowStr, nowStr, nowStr, nowStr)
	mustExec(`
		INSERT INTO audio_assets (id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, archive_sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('asset-ind', 'sess-ind', 0, 1, 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 30000, 'sha-ind', 'sha-ind', 512, 'archive/ind.ogg', '{}', ?)`,
		nowStr, nowStr, nowStr)
	mustExec(`
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, lease_token, lease_until, created_at, updated_at)
		VALUES ('job-ind', 'sess-ind', 'asset-ind', 'transcribe', 'processing', 'transcribing', 'tok-ind', ?, ?, ?)`,
		leaseUntil, nowStr, nowStr)
	mustExec(`
		INSERT INTO pull_sync_items (source_name, external_id, asset_id, session_id, raw_recording_id, sha256, status, created_at, updated_at)
		VALUES ('anker_lark', 'ext-ind', 'asset-ind', 'sess-ind', '', 'sha-ind', 'synced', ?, ?)`,
		nowStr, nowStr)

	// Wrong lease token must fail with ErrLeaseLost and keep session intact.
	if _, err := store.CleanupEmptySession(ctx, "job-ind", "wrong-tok", "sess-ind", "asset-ind", true, "", now); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost for bad token, got %v", err)
	}

	resInd, err := store.CleanupEmptySession(ctx, "job-ind", "tok-ind", "sess-ind", "asset-ind", true, "", now)
	if err != nil {
		t.Fatalf("CleanupEmptySession independent: %v", err)
	}
	if !resInd.Deleted || resInd.RawRecordingKept || len(resInd.ArchivedPaths) != 1 || resInd.ArchivedPaths[0] != "archive/ind.ogg" {
		t.Fatalf("unexpected independent cleanup result: %+v", resInd)
	}
	if _, err := store.GetSession(ctx, "sess-ind"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sess-ind deleted, got err=%v", err)
	}
	var psStatus, psSess, psSHA string
	if err := store.Reader().QueryRowContext(ctx, `SELECT status, session_id, sha256 FROM pull_sync_items WHERE external_id = 'ext-ind'`).Scan(&psStatus, &psSess, &psSHA); err != nil {
		t.Fatalf("query pull_sync_items: %v", err)
	}
	if psStatus != PullSyncItemStatusDeleted || psSess != "" || psSHA != "sha-ind" {
		t.Fatalf("unexpected pull_sync_items tombstone: status=%q sess=%q sha=%q", psStatus, psSess, psSHA)
	}

	// 2. Multi-chunk session (chunk 0 non-final) -> requireSingleAsset=true skips deletion!
	mustExec(`
		INSERT INTO sessions (id, title, kind, source_recording_id, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
		VALUES ('sess-multi', '', 'meeting', '', 'desktop_macos', ?, ?, 60000, 'asset-c0', 'processing', ?, ?)`,
		nowStr, nowStr, nowStr, nowStr)
	mustExec(`
		INSERT INTO audio_assets (id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, archive_sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('asset-c0', 'sess-multi', 0, 0, 'primary', 'desktop_macos', 'dual_me_remote', 'ogg_opus', ?, ?, 60000, 'sha-c0', 'sha-c0', 512, 'archive/c0.ogg', '{}', ?)`,
		nowStr, nowStr, nowStr)
	mustExec(`
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, lease_token, lease_until, created_at, updated_at)
		VALUES ('job-c0', 'sess-multi', 'asset-c0', 'transcribe', 'processing', 'transcribing', 'tok-c0', ?, ?, ?)`,
		leaseUntil, nowStr, nowStr)
	resMulti, err := store.CleanupEmptySession(ctx, "job-c0", "tok-c0", "sess-multi", "asset-c0", true, "", now)
	if err != nil {
		t.Fatalf("CleanupEmptySession multi-chunk: %v", err)
	}
	if resMulti.Deleted || resMulti.SkippedReason != "chunk_not_final" {
		t.Fatalf("expected non-final chunk skipped, got %+v", resMulti)
	}

	// 3. Session with verified speaker_embeddings -> MUST NOT delete!
	mustExec(`
		INSERT INTO speakers (id, display_name, is_self, created_at, updated_at)
		VALUES ('spk-alice', 'Alice', 0, ?, ?)`, nowStr, nowStr)
	mustExec(`
		INSERT INTO sessions (id, title, kind, source_recording_id, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
		VALUES ('sess-vp', '', 'conversation', '', 'offline_bean', ?, ?, 30000, 'asset-vp', 'processing', ?, ?)`,
		nowStr, nowStr, nowStr, nowStr)
	mustExec(`
		INSERT INTO audio_assets (id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, archive_sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('asset-vp', 'sess-vp', 0, 1, 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 30000, 'sha-vp', 'sha-vp', 512, 'archive/vp.ogg', '{}', ?)`,
		nowStr, nowStr, nowStr)
	mustExec(`
		INSERT INTO speaker_embeddings (id, speaker_id, session_id, speaker_label, source_type, model_id, dim, vector_blob, speech_ms, quality_score, verified, created_at)
		VALUES ('emb-vp', 'spk-alice', 'sess-vp', 'spk_0', 'offline_bean', 'm1', 4, X'0000803f000000000000000000000000', 8000, 0.9, 1, ?)`,
		nowStr)
	mustExec(`
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, lease_token, lease_until, created_at, updated_at)
		VALUES ('job-vp', 'sess-vp', 'asset-vp', 'transcribe', 'processing', 'transcribing', 'tok-vp', ?, ?, ?)`,
		leaseUntil, nowStr, nowStr)
	resVP, err := store.CleanupEmptySession(ctx, "job-vp", "tok-vp", "sess-vp", "asset-vp", true, "", now)
	if err != nil {
		t.Fatalf("CleanupEmptySession verified vp: %v", err)
	}
	if resVP.Deleted || resVP.SkippedReason != "has_verified_voiceprints" {
		t.Fatalf("expected verified voiceprint session preserved, got %+v", resVP)
	}
	if _, err := store.GetSession(ctx, "sess-vp"); err != nil {
		t.Fatalf("sess-vp should still exist: %v", err)
	}

	// 4. Concurrent multi-worker snapshot guard (P1-2):
	//    Worker A observes an empty snapshot on chunk 0, then Worker B commits real speech on final chunk 1.
	//    Worker A calling CleanupEmptySession with stale snapshot hash MUST be rejected with snapshot_stale!
	mustExec(`
		INSERT INTO sessions (id, title, kind, source_recording_id, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
		VALUES ('sess-race', '', 'meeting', '', 'desktop_macos', ?, ?, 120000, 'asset-r0', 'processing', ?, ?)`,
		nowStr, nowStr, nowStr, nowStr)
	mustExec(`
		INSERT INTO audio_assets (id, session_id, chunk_index, is_final_chunk, role, asr_done, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, archive_sha256, byte_size, storage_path, meta_json, created_at)
		VALUES
			('asset-r0', 'sess-race', 0, 0, 'primary', 1, 'desktop_macos', 'mono_mixed', 'ogg_opus', ?, ?, 60000, 'sha-r0', 'sha-r0', 512, 'archive/r0.ogg', '{}', ?),
			('asset-r1', 'sess-race', 1, 1, 'primary', 0, 'desktop_macos', 'mono_mixed', 'ogg_opus', ?, ?, 60000, 'sha-r1', 'sha-r1', 512, 'archive/r1.ogg', '{}', ?)`,
		nowStr, nowStr, nowStr, nowStr, nowStr, nowStr)
	mustExec(`
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, lease_token, lease_until, created_at, updated_at)
		VALUES
			('job-r0', 'sess-race', 'asset-r0', 'transcribe', 'processing', 'transcribing', 'tok-r0', ?, ?, ?),
			('job-r1', 'sess-race', 'asset-r1', 'transcribe', 'processing', 'transcribing', 'tok-r1', ?, ?, ?)`,
		leaseUntil, nowStr, nowStr, leaseUntil, nowStr, nowStr)

	// Worker A captures empty snapshot hash BEFORE Worker B saves real speech for chunk 1.
	snapBefore, err := store.SaveAssetTranscript(ctx, "job-r0", "tok-r0", "sess-race", "asset-r0", nil, now)
	if err != nil {
		t.Fatalf("SaveAssetTranscript chunk 0: %v", err)
	}
	// Worker B commits real transcript on final chunk 1.
	_, err = store.SaveAssetTranscript(ctx, "job-r1", "tok-r1", "sess-race", "asset-r1", []TranscriptSegment{
		{SessionID: "sess-race", AssetID: "asset-r1", Seq: 0, SpeakerLabel: "spk_0", StartMs: 60000, EndMs: 65000, Text: "下周二上线发布", CreatedAt: nowStr},
	}, now)
	if err != nil {
		t.Fatalf("SaveAssetTranscript chunk 1: %v", err)
	}
	// Worker A now tries to clean up using its stale empty snapshot hash -> MUST NOT delete!
	resStale, err := store.CleanupEmptySession(ctx, "job-r0", "tok-r0", "sess-race", "asset-r0", false, snapBefore.SnapshotHash, now)
	if err != nil {
		t.Fatalf("CleanupEmptySession stale snapshot: %v", err)
	}
	if resStale.Deleted || resStale.SkippedReason != "snapshot_stale" {
		t.Fatalf("expected stale snapshot skipped, got %+v", resStale)
	}
	segsAfter, err := store.ListTranscriptSegments(ctx, "sess-race")
	if err != nil || len(segsAfter) != 1 || segsAfter[0].Text != "下周二上线发布" {
		t.Fatalf("concurrent worker transcript was damaged: segs=%+v err=%v", segsAfter, err)
	}
	assertZeroForeignKeyViolations(t, store)
}
