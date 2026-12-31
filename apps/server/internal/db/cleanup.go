package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// EmptySessionCleanupResult describes the outcome of auto-cleaning an empty,
// placeholder-only, or trivial-filler session right after transcription.
type EmptySessionCleanupResult struct {
	Deleted           bool
	SkippedReason     string
	SourceRecordingID string
	RawRecordingKept  bool
	ArchivedPaths     []string
}

// CleanupEmptySession atomically deletes an empty/filler session and its child rows
// while verifying job lease ownership and strict data-safety boundaries:
//   - Never deletes raw_recordings rows or archived audio files on disk.
//   - For sliced child sessions (source_recording_id != ""), keeps raw_recordings intact
//     and refreshes raw_recordings.episode_count to the remaining child count.
//   - Never deletes speakers or any session that already has verified/bound voiceprints
//     or human-confirmed speakers.
//   - When requireSingleAsset is true, skips deletion if the session has multiple primary
//     assets or an open non-final chunk (e.g. multi-chunk desktop recordings).
//   - Keeps independent pull_sync_items tombstoned (status='deleted') so pull-sync does
//     not repeatedly re-download and re-transcribe the same empty recording.
//
// Deliberate isolation: kept outside internal/db/ops.go to avoid merge conflicts with
// #105; sliced child deletion can delegate to DeleteSlicedSessionsTx once #105 lands.
func (s *Store) CleanupEmptySession(
	ctx context.Context,
	jobID, leaseToken, sessionID, assetID string,
	requireSingleAsset bool,
	expectedSnapshotHash string,
	now time.Time,
) (EmptySessionCleanupResult, error) {
	enteredAt := time.Now()
	nowUTC := now.UTC()
	var res EmptySessionCleanupResult

	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		curNow := txNow(nowUTC, enteredAt)
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, curNow)
		if err != nil {
			return err
		}
		if err := assertPrimaryAsset(owned); err != nil {
			return err
		}
		if owned.assetID != assetID {
			return ErrAssetSuperseded
		}
		activeSessionID := owned.sessionID

		var isFinalInt int
		if err := tx.QueryRowContext(ctx, `
			SELECT is_final_chunk FROM audio_assets WHERE id = ? AND session_id = ?
		`, assetID, activeSessionID).Scan(&isFinalInt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrAssetSuperseded
			}
			return fmt.Errorf("load asset finality for empty cleanup %s: %w", assetID, err)
		}

		if requireSingleAsset {
			if isFinalInt == 0 {
				res.SkippedReason = "chunk_not_final"
				return nil
			}
			var otherPrimary int
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM audio_assets
				WHERE session_id = ? AND role = 'primary' AND id != ?
			`, activeSessionID, assetID).Scan(&otherPrimary); err != nil {
				return fmt.Errorf("count sibling primary assets for %s: %w", activeSessionID, err)
			}
			if otherPrimary > 0 {
				res.SkippedReason = "multi_asset_session"
				return nil
			}
			var existingSegs int
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM transcript_segments WHERE session_id = ?
			`, activeSessionID).Scan(&existingSegs); err != nil {
				return fmt.Errorf("count existing transcript segments for %s: %w", activeSessionID, err)
			}
			if existingSegs > 0 {
				res.SkippedReason = "snapshot_stale"
				return nil
			}
		} else {
			if expectedSnapshotHash == "" {
				res.SkippedReason = "missing_snapshot_hash"
				return nil
			}
			var finalCount int
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM audio_assets
				WHERE session_id = ? AND role = 'primary' AND is_final_chunk = 1
			`, activeSessionID).Scan(&finalCount); err != nil {
				return fmt.Errorf("count final primary assets for %s: %w", activeSessionID, err)
			}
			if finalCount == 0 {
				res.SkippedReason = "no_final_chunk"
				return nil
			}
			allDone, _, currentHash, err := computeSessionSnapshotTx(ctx, tx, activeSessionID, false, owned.assetID)
			if err != nil {
				return err
			}
			if !allDone || currentHash != expectedSnapshotHash {
				res.SkippedReason = "snapshot_stale"
				return nil
			}
		}

		var verifiedVP int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM speaker_embeddings
			WHERE session_id = ? AND (verified = 1 OR speaker_id IS NOT NULL)
		`, activeSessionID).Scan(&verifiedVP); err != nil {
			return fmt.Errorf("check verified voiceprints for %s: %w", activeSessionID, err)
		}
		if verifiedVP > 0 {
			res.SkippedReason = "has_verified_voiceprints"
			return nil
		}

		var confirmedSpk int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM session_speakers
			WHERE session_id = ? AND confirmed_at != ''
		`, activeSessionID).Scan(&confirmedSpk); err != nil {
			return fmt.Errorf("check confirmed speakers for %s: %w", activeSessionID, err)
		}
		if confirmedSpk > 0 {
			res.SkippedReason = "has_confirmed_speakers"
			return nil
		}

		var sourceRecordingID string
		if err := tx.QueryRowContext(ctx, `
			SELECT source_recording_id FROM sessions WHERE id = ?
		`, activeSessionID).Scan(&sourceRecordingID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrAssetSuperseded
			}
			return fmt.Errorf("load session metadata for empty cleanup %s: %w", activeSessionID, err)
		}

		pathRows, err := tx.QueryContext(ctx, `
			SELECT DISTINCT storage_path FROM audio_assets
			WHERE session_id = ? AND storage_path != ''
		`, activeSessionID)
		if err != nil {
			return fmt.Errorf("list asset storage paths for empty cleanup %s: %w", activeSessionID, err)
		}
		var paths []string
		for pathRows.Next() {
			var p string
			if err := pathRows.Scan(&p); err != nil {
				_ = pathRows.Close()
				return fmt.Errorf("scan storage path: %w", err)
			}
			paths = append(paths, p)
		}
		if err := pathRows.Err(); err != nil {
			_ = pathRows.Close()
			return fmt.Errorf("iterate storage paths: %w", err)
		}
		if err := pathRows.Close(); err != nil {
			return fmt.Errorf("close storage paths: %w", err)
		}

		nowStr := FormatTimestamp(curNow)

		// For independent (non-sliced) sessions imported via pull-sync, mark the
		// pull_sync_items entry deleted without touching raw_recording_id links so
		// pull-sync does not re-download and re-transcribe the same empty file.
		if sourceRecordingID == "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE pull_sync_items
				SET status = ?, asset_id = '', session_id = '', updated_at = ?
				WHERE raw_recording_id = ''
				  AND (session_id = ?
				       OR (asset_id != '' AND asset_id IN (SELECT id FROM audio_assets WHERE session_id = ?)))
			`, PullSyncItemStatusDeleted, nowStr, activeSessionID, activeSessionID); err != nil {
				return fmt.Errorf("tombstone pull_sync_items for empty session %s: %w", activeSessionID, err)
			}
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET duplicate_of_session_id = '', updated_at = ?
			WHERE duplicate_of_session_id = ?
		`, nowStr, activeSessionID); err != nil {
			return fmt.Errorf("unbind duplicate children of empty session %s: %w", activeSessionID, err)
		}

		if err := deleteEmptySessionRowsTx(ctx, tx, activeSessionID); err != nil {
			return err
		}

		if sourceRecordingID != "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE raw_recordings
				SET episode_count = (SELECT COUNT(*) FROM sessions WHERE source_recording_id = ?),
				    updated_at = ?
				WHERE id = ?
			`, sourceRecordingID, nowStr, sourceRecordingID); err != nil {
				return fmt.Errorf("refresh raw recording episode_count %s: %w", sourceRecordingID, err)
			}
		}

		res = EmptySessionCleanupResult{
			Deleted:           true,
			SourceRecordingID: sourceRecordingID,
			RawRecordingKept:  sourceRecordingID != "",
			ArchivedPaths:     paths,
		}
		return nil
	})
	if err != nil {
		return EmptySessionCleanupResult{}, err
	}
	return res, nil
}

func deleteEmptySessionRowsTx(ctx context.Context, tx *sql.Tx, sessionID string) error {
	for _, stmt := range []string{
		`DELETE FROM transcript_segments WHERE session_id = ?`,
		`DELETE FROM raw_transcript_segments WHERE session_id = ?`,
		`DELETE FROM semantic_chunks WHERE session_id = ?`,
		`DELETE FROM edit_drafts WHERE session_id = ?`,
		`DELETE FROM speaker_embeddings WHERE session_id = ?`,
		`DELETE FROM voiceprint_revocations WHERE session_id = ?`,
		`DELETE FROM voiceprint_attempts WHERE session_id = ?`,
		`DELETE FROM correction_glossary_hits WHERE session_id = ?`,
		`DELETE FROM jobs WHERE session_id = ?`,
		`DELETE FROM session_speakers WHERE session_id = ?`,
		`DELETE FROM audio_assets WHERE session_id = ?`,
		`DELETE FROM sessions WHERE id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, sessionID); err != nil {
			return fmt.Errorf("delete empty session %s (%s): %w", sessionID, stmt, err)
		}
	}
	return nil
}
