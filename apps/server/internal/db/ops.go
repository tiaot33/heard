package db

import (
	"cmp"
	"context"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"
)

const (
	DefaultJobsListLimit = 50
	MaxJobsListLimit     = 200
)

var (
	ErrJobNotRetryable       = errors.New("job is not in failed state")
	ErrJobNotCancellable     = errors.New("job is not in queued or processing state")
	ErrSessionNotDone        = errors.New("session is not in done state")
	ErrSessionHasActiveJob   = errors.New("session already has an active processing job")
	ErrSessionNotSkippable   = errors.New("session has no active job to skip")
	ErrRawArchiveUnavailable = errors.New("raw recording archive file is missing or pruned")
)

const defaultCancelReason = "skipped by user"

func (s *Store) ListJobs(ctx context.Context, status string, limit int) ([]Job, error) {
	status = strings.TrimSpace(status)
	if status != "" && status != "queued" && status != "processing" && status != "done" && status != "failed" {
		return nil, &ValidationError{Msg: fmt.Sprintf("invalid job status %q (expected queued, processing, done, or failed)", status)}
	}
	if limit <= 0 {
		limit = DefaultJobsListLimit
	}
	limit = min(limit, MaxJobsListLimit)

	var (
		sqlBuf strings.Builder
		args   []any
	)
	sqlBuf.WriteString(`
		SELECT j.id, COALESCE(j.session_id, ''), COALESCE(s.title, ''), COALESCE(j.asset_id, ''), COALESCE(j.raw_recording_id, ''),
		       j.job_type, j.status, j.stage, j.failed_stage,
		       j.attempts, j.max_attempts, j.lease_until, j.lease_token, j.last_error, j.created_at, j.updated_at
		FROM jobs j
		LEFT JOIN sessions s ON s.id = j.session_id
	`)
	if status != "" {
		sqlBuf.WriteString(` WHERE j.status = ?`)
		args = append(args, status)
	}
	sqlBuf.WriteString(` ORDER BY j.updated_at DESC, j.created_at DESC, j.id DESC LIMIT ?`)
	args = append(args, limit)

	rows, err := s.reader.QueryContext(ctx, sqlBuf.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	defer rows.Close()

	out := make([]Job, 0, min(limit, 32))
	for rows.Next() {
		var (
			j          Job
			leaseUntil sql.NullString
		)
		if err := rows.Scan(
			&j.ID, &j.SessionID, &j.SessionTitle, &j.AssetID, &j.RawRecordingID,
			&j.JobType, &j.Status, &j.Stage, &j.FailedStage,
			&j.Attempts, &j.MaxAttempts, &leaseUntil, &j.LeaseToken, &j.LastError, &j.CreatedAt, &j.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan job: %w", err)
		}
		if leaseUntil.Valid {
			j.LeaseUntil = leaseUntil.String
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate jobs: %w", err)
	}
	return out, nil
}

func (s *Store) RetryFailedJob(ctx context.Context, jobID string, now time.Time) (Job, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return Job{}, &ValidationError{Msg: "job_id is required"}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now)

	var updated Job
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var (
			curStatus      string
			sessionID      string
			rawRecordingID string
			jobType        string
		)
		err := tx.QueryRowContext(ctx, `
			SELECT status, COALESCE(session_id, ''), COALESCE(raw_recording_id, ''), job_type FROM jobs WHERE id = ?
		`, jobID).Scan(&curStatus, &sessionID, &rawRecordingID, &jobType)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return sql.ErrNoRows
			}
			return fmt.Errorf("load job %s for retry: %w", jobID, err)
		}
		if curStatus != "failed" {
			return fmt.Errorf("job %q has status %q: %w", jobID, curStatus, ErrJobNotRetryable)
		}
		if jobType == "voiceprint" && sessionID != "" {
			var hasActiveVP bool
			if err := tx.QueryRowContext(ctx, `
				SELECT EXISTS(
					SELECT 1 FROM jobs
					WHERE session_id = ?
					  AND job_type = 'voiceprint'
					  AND status IN ('queued', 'processing')
				)
			`, sessionID).Scan(&hasActiveVP); err != nil {
				return fmt.Errorf("check active voiceprint job for retry %s: %w", sessionID, err)
			}
			if hasActiveVP {
				return fmt.Errorf("session %q already has an active voiceprint job: %w", sessionID, ErrJobNotRetryable)
			}
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'queued',
			    stage = 'queued',
			    failed_stage = '',
			    attempts = 0,
			    defer_count = 0,
			    lease_until = NULL,
			    lease_token = '',
			    last_error = '',
			    updated_at = ?
			WHERE id = ? AND status = 'failed'
		`, nowStr, jobID)
		if err != nil {
			return fmt.Errorf("reset failed job %s: %w", jobID, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("job %q: %w", jobID, ErrJobNotRetryable)
		}

		if jobType == "slice" && rawRecordingID != "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE raw_recordings
				SET status = 'queued', updated_at = ?
				WHERE id = ? AND status = 'failed'
			`, nowStr, rawRecordingID); err != nil {
				return fmt.Errorf("requeue raw recording %s: %w", rawRecordingID, err)
			}
		} else if jobType == "transcribe" && sessionID != "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions
				SET status = 'queued', updated_at = ?
				WHERE id = ? AND status = 'failed'
			`, nowStr, sessionID); err != nil {
				return fmt.Errorf("requeue session %s: %w", sessionID, err)
			}
		}

		var leaseUntil sql.NullString
		if err := tx.QueryRowContext(ctx, `
			SELECT id, COALESCE(session_id, ''), COALESCE(asset_id, ''), COALESCE(raw_recording_id, ''),
			       job_type, status, stage, failed_stage,
			       attempts, max_attempts, lease_until, lease_token, last_error, created_at, updated_at
			FROM jobs
			WHERE id = ?
		`, jobID).Scan(
			&updated.ID, &updated.SessionID, &updated.AssetID, &updated.RawRecordingID,
			&updated.JobType, &updated.Status, &updated.Stage, &updated.FailedStage,
			&updated.Attempts, &updated.MaxAttempts, &leaseUntil, &updated.LeaseToken, &updated.LastError, &updated.CreatedAt, &updated.UpdatedAt,
		); err != nil {
			return fmt.Errorf("reload retried job %s: %w", jobID, err)
		}
		if leaseUntil.Valid {
			updated.LeaseUntil = leaseUntil.String
		}
		return nil
	})
	if err != nil {
		return Job{}, err
	}
	return updated, nil
}

type RetryAllFailedJobsResult struct {
	RetriedCount int
	SkippedCount int
	JobIDs       []string
}

func (s *Store) RetryAllFailedJobs(ctx context.Context, now time.Time) (RetryAllFailedJobsResult, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now.UTC())
	result := RetryAllFailedJobsResult{
		JobIDs: []string{},
	}

	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, COALESCE(session_id, ''), COALESCE(raw_recording_id, ''), job_type
			FROM jobs
			WHERE status = 'failed'
			ORDER BY created_at ASC, id ASC
		`)
		if err != nil {
			return fmt.Errorf("list failed jobs for bulk retry: %w", err)
		}
		type failedJob struct {
			id             string
			sessionID      string
			rawRecordingID string
			jobType        string
		}
		var failed []failedJob
		for rows.Next() {
			var fj failedJob
			if err := rows.Scan(&fj.id, &fj.sessionID, &fj.rawRecordingID, &fj.jobType); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan failed job for bulk retry: %w", err)
			}
			failed = append(failed, fj)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate failed jobs for bulk retry: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close failed jobs for bulk retry: %w", err)
		}

		retriedVPSessions := make(map[string]bool)
		for _, fj := range failed {
			if fj.jobType == "voiceprint" && fj.sessionID != "" {
				if retriedVPSessions[fj.sessionID] {
					result.SkippedCount++
					continue
				}
				var hasActiveVP bool
				if err := tx.QueryRowContext(ctx, `
					SELECT EXISTS(
						SELECT 1 FROM jobs
						WHERE session_id = ?
						  AND job_type = 'voiceprint'
						  AND status IN ('queued', 'processing')
					)
				`, fj.sessionID).Scan(&hasActiveVP); err != nil {
					return fmt.Errorf("check active voiceprint job for bulk retry %s: %w", fj.sessionID, err)
				}
				if hasActiveVP {
					result.SkippedCount++
					continue
				}
				retriedVPSessions[fj.sessionID] = true
			}

			res, err := tx.ExecContext(ctx, `
				UPDATE jobs
				SET status = 'queued',
				    stage = 'queued',
				    failed_stage = '',
				    attempts = 0,
				    defer_count = 0,
				    lease_until = NULL,
				    lease_token = '',
				    last_error = '',
				    updated_at = ?
				WHERE id = ? AND status = 'failed'
			`, nowStr, fj.id)
			if err != nil {
				return fmt.Errorf("reset failed job %s: %w", fj.id, err)
			}
			if n, _ := res.RowsAffected(); n == 0 {
				result.SkippedCount++
				continue
			}

			if fj.jobType == "slice" && fj.rawRecordingID != "" {
				if _, err := tx.ExecContext(ctx, `
					UPDATE raw_recordings
					SET status = 'queued', updated_at = ?
					WHERE id = ? AND status = 'failed'
				`, nowStr, fj.rawRecordingID); err != nil {
					return fmt.Errorf("requeue raw recording %s: %w", fj.rawRecordingID, err)
				}
			} else if fj.jobType == "transcribe" && fj.sessionID != "" {
				if _, err := tx.ExecContext(ctx, `
					UPDATE sessions
					SET status = 'queued', updated_at = ?
					WHERE id = ? AND status = 'failed'
				`, nowStr, fj.sessionID); err != nil {
					return fmt.Errorf("requeue session %s: %w", fj.sessionID, err)
				}
			}

			result.RetriedCount++
			result.JobIDs = append(result.JobIDs, fj.id)
		}
		return nil
	})
	if err != nil {
		return RetryAllFailedJobsResult{}, err
	}
	return result, nil
}

type DeleteSessionResult struct {
	ExclusivePaths     []string
	UnfoldedSessionIDs []string
}

// DeleteSession deletes the session and all dependent rows atomically and returns
// the distinct storage_path values that were exclusively referenced by this session's
// audio assets (not referenced by any remaining asset in another session).
func (s *Store) DeleteSession(ctx context.Context, sessionID string) ([]string, error) {
	res, err := s.DeleteSessionWithOptions(ctx, sessionID, false, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	return res.ExclusivePaths, nil
}

func (s *Store) DeleteSessionWithOptions(ctx context.Context, sessionID string, enqueueVoiceprint bool, now time.Time) (DeleteSessionResult, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return DeleteSessionResult{}, &ValidationError{Msg: "session_id is required"}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var result DeleteSessionResult
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, sessionID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return sql.ErrNoRows
			}
			return fmt.Errorf("check session %s: %w", sessionID, err)
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT DISTINCT a.storage_path
			FROM audio_assets a
			WHERE a.session_id = ?
			  AND a.storage_path != ''
			  AND NOT EXISTS (
			      SELECT 1 FROM audio_assets other
			      WHERE other.storage_path = a.storage_path
			        AND other.session_id != ?
			  )
			  AND NOT EXISTS (
			      SELECT 1 FROM raw_recordings rr
			      WHERE rr.storage_path = a.storage_path
			        AND rr.status IN ('queued', 'processing')
			  )
		`, sessionID, sessionID)
		if err != nil {
			return fmt.Errorf("query exclusive archive paths for session %s: %w", sessionID, err)
		}
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan archive path: %w", err)
			}
			result.ExclusivePaths = append(result.ExclusivePaths, p)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate archive paths: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close archive paths rows: %w", err)
		}

		rawRows, err := tx.QueryContext(ctx, `
			SELECT DISTINCT raw_recording_id
			FROM audio_assets
			WHERE session_id = ? AND raw_recording_id != ''
		`, sessionID)
		if err != nil {
			return fmt.Errorf("query linked raw recordings for session %s: %w", sessionID, err)
		}
		var linkedRawIDs []string
		for rawRows.Next() {
			var rid string
			if err := rawRows.Scan(&rid); err != nil {
				_ = rawRows.Close()
				return fmt.Errorf("scan linked raw recording id: %w", err)
			}
			linkedRawIDs = append(linkedRawIDs, rid)
		}
		if err := rawRows.Err(); err != nil {
			_ = rawRows.Close()
			return fmt.Errorf("iterate linked raw recording ids: %w", err)
		}
		if err := rawRows.Close(); err != nil {
			return fmt.Errorf("close linked raw recording rows: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE pull_sync_items
			SET status = ?, asset_id = '', session_id = '', raw_recording_id = ''
			WHERE session_id = ?
			   OR (asset_id != '' AND asset_id IN (SELECT id FROM audio_assets WHERE session_id = ?))
		`, PullSyncItemStatusDeleted, sessionID, sessionID); err != nil {
			return fmt.Errorf("mark pull_sync_items deleted for session %s: %w", sessionID, err)
		}

		targetMeta, hasTargetMeta, err := loadDedupSessionMetaTx(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		childRows, err := tx.QueryContext(ctx, `
			SELECT id FROM sessions WHERE duplicate_of_session_id = ?
		`, sessionID)
		if err != nil {
			return fmt.Errorf("query direct duplicate children of %s: %w", sessionID, err)
		}
		var directChildOrder []string
		for childRows.Next() {
			var cid string
			if err := childRows.Scan(&cid); err != nil {
				_ = childRows.Close()
				return fmt.Errorf("scan direct duplicate child: %w", err)
			}
			directChildOrder = append(directChildOrder, cid)
		}
		if err := childRows.Err(); err != nil {
			_ = childRows.Close()
			return fmt.Errorf("iterate direct duplicate children: %w", err)
		}
		if err := childRows.Close(); err != nil {
			return fmt.Errorf("close direct duplicate children: %w", err)
		}

		nowStr := FormatTimestamp(now)
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET duplicate_of_session_id = '', updated_at = ?
			WHERE duplicate_of_session_id = ?
		`, nowStr, sessionID); err != nil {
			return fmt.Errorf("unbind duplicate sessions of %s: %w", sessionID, err)
		}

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
				return fmt.Errorf("delete session %s (%s): %w", sessionID, stmt, err)
			}
		}

		candidateUnfolded := make(map[string]bool, len(directChildOrder))
		for _, cid := range directChildOrder {
			candidateUnfolded[cid] = true
		}

		if hasTargetMeta {
			winStart := FormatTimestamp(targetMeta.startedAt.Add(-dedupCandidateMargin))
			winEnd := FormatTimestamp(targetMeta.endedAt.Add(dedupCandidateMargin))
			foldedRows, err := tx.QueryContext(ctx, `
				SELECT id
				FROM sessions
				WHERE status = 'done'
				  AND duplicate_of_session_id != ''
				  AND unixepoch(ended_at, 'subsec') >= unixepoch(?, 'subsec')
				  AND unixepoch(started_at, 'subsec') <= unixepoch(?, 'subsec')
			`, winStart, winEnd)
			if err != nil {
				return fmt.Errorf("query folded window sessions before reconcile after deleting %s: %w", sessionID, err)
			}
			for foldedRows.Next() {
				var fid string
				if err := foldedRows.Scan(&fid); err != nil {
					_ = foldedRows.Close()
					return fmt.Errorf("scan folded window session: %w", err)
				}
				candidateUnfolded[fid] = true
			}
			if err := foldedRows.Err(); err != nil {
				_ = foldedRows.Close()
				return fmt.Errorf("iterate folded window sessions: %w", err)
			}
			if err := foldedRows.Close(); err != nil {
				return fmt.Errorf("close folded window sessions: %w", err)
			}

			if err := ReconcileWindowNonDualDuplicatesTx(ctx, tx, targetMeta.startedAt, targetMeta.endedAt, nowStr); err != nil {
				return fmt.Errorf("reconcile duplicates after deleting session %s: %w", sessionID, err)
			}
		}

		if len(candidateUnfolded) > 0 {
			ids := make([]string, 0, len(candidateUnfolded))
			for id := range candidateUnfolded {
				ids = append(ids, id)
			}
			slices.Sort(ids)
			for _, uid := range ids {
				var (
					uStatus    string
					uKind      string
					uDupOf     string
					uAssetID   sql.NullString
				)
				if err := tx.QueryRowContext(ctx, `
					SELECT status, kind, duplicate_of_session_id, primary_asset_id
					FROM sessions
					WHERE id = ?
				`, uid).Scan(&uStatus, &uKind, &uDupOf, &uAssetID); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						continue
					}
					return fmt.Errorf("inspect unfolded session %s: %w", uid, err)
				}
				if uDupOf != "" {
					continue
				}
				result.UnfoldedSessionIDs = append(result.UnfoldedSessionIDs, uid)
				if err := ClearVoiceprintAttemptsTx(ctx, tx, uid); err != nil {
					return err
				}
				if enqueueVoiceprint && uStatus == "done" && uKind != SessionKindMediaOrNoise {
					if _, _, err := EnqueueVoiceprintJobTx(ctx, tx, uid, uAssetID.String, "queued", nowStr); err != nil {
						return fmt.Errorf("enqueue voiceprint job for unfolded session %s: %w", uid, err)
					}
				}
			}
		}

		for _, rid := range linkedRawIDs {
			var (
				rawSHA         string
				rawStoragePath string
				rawStatus      string
			)
			err := tx.QueryRowContext(ctx, `
				SELECT sha256, storage_path, status FROM raw_recordings WHERE id = ?
			`, rid).Scan(&rawSHA, &rawStoragePath, &rawStatus)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return fmt.Errorf("load raw recording %s: %w", rid, err)
			}
			if rawStatus == "queued" || rawStatus == "processing" {
				continue
			}
			var remaining int
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM audio_assets
				WHERE raw_recording_id = ? OR (storage_path != '' AND storage_path = ?)
			`, rid, rawStoragePath).Scan(&remaining); err != nil {
				return fmt.Errorf("count remaining assets for raw recording %s: %w", rid, err)
			}
			if remaining > 0 {
				continue
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE pull_sync_items
				SET status = ?, asset_id = '', session_id = '', raw_recording_id = ''
				WHERE raw_recording_id = ? OR asset_id = ? OR (sha256 != '' AND sha256 = ?)
			`, PullSyncItemStatusDeleted, rid, rid, rawSHA); err != nil {
				return fmt.Errorf("mark pull_sync_items deleted for raw recording %s: %w", rid, err)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM raw_recordings WHERE id = ?`, rid); err != nil {
				return fmt.Errorf("delete orphaned raw recording %s: %w", rid, err)
			}
		}
		return nil
	})
	if err != nil {
		return DeleteSessionResult{}, err
	}
	return result, nil
}

// EnqueueSessionStageRerun enqueues a cognitive stage rerun job ("correct", "summarize", or "embed")
// for a completed ('done') session without re-transcribing audio.
func (s *Store) EnqueueSessionStageRerun(ctx context.Context, sessionID, stage string, now time.Time) (Job, error) {
	sessionID = strings.TrimSpace(sessionID)
	stage = strings.ToLower(strings.TrimSpace(stage))
	if sessionID == "" {
		return Job{}, &ValidationError{Msg: "session_id is required"}
	}
	var jobType string
	switch stage {
	case "correct":
		jobType = "rerun_correct"
	case "summarize":
		jobType = "rerun_summarize"
	case "embed":
		jobType = "rerun_embed"
	default:
		return Job{}, &ValidationError{Msg: fmt.Sprintf("invalid rerun stage %q (expected correct, summarize, or embed)", stage)}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now)

	var created Job
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var (
			sessStatus     string
			primaryAssetID sql.NullString
		)
		if err := tx.QueryRowContext(ctx, `
			SELECT status, primary_asset_id FROM sessions WHERE id = ?
		`, sessionID).Scan(&sessStatus, &primaryAssetID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return sql.ErrNoRows
			}
			return fmt.Errorf("load session %s for stage rerun: %w", sessionID, err)
		}
		if sessStatus != "done" {
			return fmt.Errorf("session %q has status %q: %w", sessionID, sessStatus, ErrSessionNotDone)
		}

		var hasActiveJob bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM jobs
				WHERE session_id = ?
				  AND job_type != 'voiceprint'
				  AND status IN ('queued', 'processing')
			)
		`, sessionID).Scan(&hasActiveJob); err != nil {
			return fmt.Errorf("check active jobs for session %s rerun: %w", sessionID, err)
		}
		if hasActiveJob {
			return fmt.Errorf("session %q: %w", sessionID, ErrSessionHasActiveJob)
		}

		assetID := strings.TrimSpace(primaryAssetID.String)
		if assetID == "" {
			if err := tx.QueryRowContext(ctx, `
				SELECT id FROM audio_assets
				WHERE session_id = ?
				ORDER BY CASE WHEN role = 'primary' THEN 0 ELSE 1 END, chunk_index ASC, id ASC
				LIMIT 1
			`, sessionID).Scan(&assetID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return &ValidationError{Msg: fmt.Sprintf("session %q has no audio assets", sessionID)}
				}
				return fmt.Errorf("lookup primary asset for session %s rerun: %w", sessionID, err)
			}
		}

		if stage == "correct" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE audio_assets
				SET correction_done = 0
				WHERE session_id = ? AND role = 'primary'
			`, sessionID); err != nil {
				return fmt.Errorf("reset correction_done for session %s rerun: %w", sessionID, err)
			}
		}

		jobID := uuid.NewV7().String()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (
				id, session_id, asset_id, raw_recording_id, job_type, status, stage,
				attempts, max_attempts, created_at, updated_at
			) VALUES (?, ?, ?, NULL, ?, 'queued', 'queued', 0, 3, ?, ?)
		`, jobID, sessionID, assetID, jobType, nowStr, nowStr); err != nil {
			return fmt.Errorf("insert stage rerun job (%s/%s): %w", sessionID, jobType, err)
		}

		created = Job{
			ID:          jobID,
			SessionID:   sessionID,
			AssetID:     assetID,
			JobType:     jobType,
			Status:      "queued",
			Stage:       "queued",
			Attempts:    0,
			MaxAttempts: 3,
			CreatedAt:   nowStr,
			UpdatedAt:   nowStr,
		}
		return nil
	})
	if err != nil {
		return Job{}, err
	}
	return created, nil
}

// RefreshSessionSemanticChunkSpeakerNameTx synchronously updates speaker display name prefixes
// in semantic_chunks.text for a session while preserving embedding blobs and chunk IDs.
func RefreshSessionSemanticChunkSpeakerNameTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID string,
	speakerLabel string,
	oldDisplayName string,
	newDisplayName string,
) error {
	sessionID = strings.TrimSpace(sessionID)
	speakerLabel = strings.TrimSpace(speakerLabel)
	if sessionID == "" || speakerLabel == "" {
		return nil
	}
	targetPrefix := cmp.Or(strings.TrimSpace(newDisplayName), speakerLabel)
	oldDisplayName = strings.TrimSpace(oldDisplayName)

	var oldPrefixes []string
	if speakerLabel != targetPrefix {
		oldPrefixes = append(oldPrefixes, speakerLabel)
	}
	if oldDisplayName != "" && oldDisplayName != targetPrefix && oldDisplayName != speakerLabel {
		var otherUsesOld bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM session_speakers
				WHERE session_id = ? AND speaker_label != ? AND display_name = ?
			)
		`, sessionID, speakerLabel, oldDisplayName).Scan(&otherUsesOld); err != nil {
			return fmt.Errorf("check shared speaker display_name %q in session %s: %w", oldDisplayName, sessionID, err)
		}
		if !otherUsesOld {
			oldPrefixes = append(oldPrefixes, oldDisplayName)
		}
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT id, start_ms, end_ms, speaker_labels_json, text
		FROM semantic_chunks
		WHERE session_id = ?
	`, sessionID)
	if err != nil {
		return fmt.Errorf("query semantic_chunks for speaker refresh (%s): %w", sessionID, err)
	}
	type chunkRow struct {
		id      string
		startMs int64
		endMs   int64
		labels  []string
		text    string
	}
	var chunks []chunkRow
	for rows.Next() {
		var (
			id, labelsJSON, text string
			startMs, endMs       int64
		)
		if err := rows.Scan(&id, &startMs, &endMs, &labelsJSON, &text); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan semantic_chunk for speaker refresh: %w", err)
		}
		var labels []string
		if strings.TrimSpace(labelsJSON) != "" {
			_ = json.Unmarshal([]byte(labelsJSON), &labels)
		}
		if len(labels) > 0 && !slices.Contains(labels, speakerLabel) {
			continue
		}
		chunks = append(chunks, chunkRow{id: id, startMs: startMs, endMs: endMs, labels: labels, text: text})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate semantic_chunks for speaker refresh: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close semantic_chunks for speaker refresh: %w", err)
	}

	// Load transcript segment effective texts and time ranges for this session so
	// multi-speaker chunks with pre-matched voiceprint display names (including long
	// >500-rune segments split across multiple chunks) are accurately refreshed.
	type segEntry struct {
		startMs int64
		endMs   int64
		text    string
	}
	targetSegTexts := make(map[string]bool)
	otherSegTexts := make(map[string]bool)
	var (
		targetSegs []segEntry
		otherSegs  []segEntry
	)
	segRows, err := tx.QueryContext(ctx, `
		SELECT speaker_label, start_ms, end_ms, COALESCE(NULLIF(corrected_text, ''), text)
		FROM transcript_segments
		WHERE session_id = ?
		ORDER BY seq ASC
	`, sessionID)
	if err != nil {
		return fmt.Errorf("query transcript_segments for speaker refresh (%s): %w", sessionID, err)
	}
	for segRows.Next() {
		var (
			lbl, txt       string
			startMs, endMs int64
		)
		if err := segRows.Scan(&lbl, &startMs, &endMs, &txt); err != nil {
			_ = segRows.Close()
			return fmt.Errorf("scan transcript_segment for speaker refresh: %w", err)
		}
		trimmed := strings.TrimSpace(txt)
		if trimmed == "" {
			continue
		}
		if lbl == speakerLabel {
			targetSegTexts[trimmed] = true
			targetSegs = append(targetSegs, segEntry{startMs: startMs, endMs: endMs, text: trimmed})
		} else {
			otherSegTexts[trimmed] = true
			otherSegs = append(otherSegs, segEntry{startMs: startMs, endMs: endMs, text: trimmed})
		}
	}
	if err := segRows.Err(); err != nil {
		_ = segRows.Close()
		return fmt.Errorf("iterate transcript_segments for speaker refresh: %w", err)
	}
	if err := segRows.Close(); err != nil {
		return fmt.Errorf("close transcript_segments for speaker refresh: %w", err)
	}

	splitChunkSpeakerLine := func(line string) (tsPrefix, speakerPrefix, rest string, ok bool) {
		body := line
		if strings.HasPrefix(body, "[") {
			if closeIdx := strings.Index(body, "] "); closeIdx > 1 {
				// Distinguish timestamp "[00:00] " from speaker label "[我]: ".
				candTS := body[:closeIdx+2]
				if !strings.HasPrefix(body[closeIdx+1:], ":") {
					tsPrefix = candTS
					body = body[closeIdx+2:]
				}
			}
		}
		sp, r, found := strings.Cut(body, ": ")
		if !found || sp == "" {
			return "", "", "", false
		}
		return tsPrefix, sp, r, true
	}

	matchesSegmentSubstring := func(segs []segEntry, ch chunkRow, fragment string, requireOverlap bool) bool {
		if fragment == "" {
			return false
		}
		for _, seg := range segs {
			if requireOverlap {
				segEnd := max(seg.startMs, seg.endMs)
				chEnd := max(ch.startMs, ch.endMs)
				if segEnd < ch.startMs || seg.startMs > chEnd {
					continue
				}
			}
			if strings.Contains(seg.text, fragment) {
				return true
			}
		}
		return false
	}

	for _, ch := range chunks {
		onlyTargetSpeaker := len(ch.labels) == 1 && ch.labels[0] == speakerLabel
		lines := strings.Split(ch.text, "\n")
		changed := false
		for i, line := range lines {
			tsPrefix, curPrefix, rest, ok := splitChunkSpeakerLine(line)
			if !ok || curPrefix == targetPrefix {
				continue
			}
			shouldReplace := onlyTargetSpeaker || slices.Contains(oldPrefixes, curPrefix)
			if !shouldReplace {
				trimmedRest := strings.TrimSpace(rest)
				if targetSegTexts[trimmedRest] && !otherSegTexts[trimmedRest] {
					shouldReplace = true
				} else if trimmedRest != "" {
					inTargetOverlap := matchesSegmentSubstring(targetSegs, ch, trimmedRest, true)
					inOtherOverlap := matchesSegmentSubstring(otherSegs, ch, trimmedRest, true)
					if inTargetOverlap && !inOtherOverlap {
						shouldReplace = true
					} else if !inTargetOverlap && !inOtherOverlap {
						if matchesSegmentSubstring(targetSegs, ch, trimmedRest, false) &&
							!matchesSegmentSubstring(otherSegs, ch, trimmedRest, false) {
							shouldReplace = true
						}
					}
				}
			}
			if shouldReplace {
				lines[i] = tsPrefix + targetPrefix + ": " + rest
				changed = true
			}
		}
		if !changed {
			continue
		}
		newText := strings.Join(lines, "\n")
		if _, err := tx.ExecContext(ctx, `UPDATE semantic_chunks SET text = ? WHERE id = ?`, newText, ch.id); err != nil {
			return fmt.Errorf("update semantic_chunk %s speaker prefix: %w", ch.id, err)
		}
	}
	return nil
}

// RemoveUnreferencedArchivePath acquires SQLite's immediate write lock, verifies
// that no audio_assets or raw_recordings row currently references storagePath,
// and runs removeFn while still holding the write lock so a concurrent ingest
// cannot re-create the file between the check and unlink. Uses a detached short
// timeout context so an async caller disconnect cannot roll back the lock tx
// while removeFn is running.
func (s *Store) RemoveUnreferencedArchivePath(ctx context.Context, storagePath string, removeFn func() (bool, error)) (bool, error) {
	txCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	var removed bool
	err := s.WriteTx(txCtx, func(tx *sql.Tx) error {
		var refCount int
		if err := tx.QueryRowContext(txCtx, `
			SELECT (SELECT COUNT(*) FROM audio_assets WHERE storage_path = ? AND audio_pruned = 0)
			     + (SELECT COUNT(*) FROM raw_recordings WHERE storage_path = ? AND audio_pruned = 0)
		`, storagePath, storagePath).Scan(&refCount); err != nil {
			return fmt.Errorf("count archive references for %q: %w", storagePath, err)
		}
		if refCount > 0 {
			return nil
		}
		var rmErr error
		removed, rmErr = removeFn()
		return rmErr
	})
	return removed, err
}

func (s *Store) GetSessionLatestJob(ctx context.Context, sessionID string) (Job, bool, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return Job{}, false, &ValidationError{Msg: "session_id is required"}
	}
	var (
		j               Job
		leaseUntil      sql.NullString
		echoDetectedInt int
	)
	err := s.reader.QueryRowContext(ctx, `
		SELECT j.id, COALESCE(j.session_id, ''), COALESCE(j.asset_id, ''), COALESCE(j.raw_recording_id, ''),
		       j.job_type, j.status, j.stage, j.failed_stage,
		       j.attempts, j.max_attempts, j.lease_until, j.lease_token, j.last_error,
		       COALESCE(s.echo_detected, 0), COALESCE(s.echo_segments_removed, 0), COALESCE(s.echo_bleed_ratio, 0),
		       j.created_at, j.updated_at
		FROM jobs j
		LEFT JOIN sessions s ON s.id = j.session_id
		WHERE j.session_id = ?
		ORDER BY CASE WHEN j.job_type = 'transcribe' THEN 0 ELSE 1 END, j.updated_at DESC, j.created_at DESC, j.id DESC
		LIMIT 1
	`, sessionID).Scan(
		&j.ID, &j.SessionID, &j.AssetID, &j.RawRecordingID,
		&j.JobType, &j.Status, &j.Stage, &j.FailedStage,
		&j.Attempts, &j.MaxAttempts, &leaseUntil, &j.LeaseToken, &j.LastError,
		&echoDetectedInt, &j.EchoSegmentsRemoved, &j.EchoBleedRatio,
		&j.CreatedAt, &j.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, false, nil
	}
	if err != nil {
		return Job{}, false, fmt.Errorf("get latest job for session %s: %w", sessionID, err)
	}
	if leaseUntil.Valid {
		j.LeaseUntil = leaseUntil.String
	}
	j.EchoDetected = echoDetectedInt != 0
	return j, true, nil
}

type RawRecordingWithJob struct {
	RawRecording
	LatestJobID          string
	LatestJobStatus      string
	LatestJobStage       string
	LatestJobFailedStage string
	LatestJobError       string
}

func (s *Store) ListRawRecordings(ctx context.Context, status string, limit int) ([]RawRecordingWithJob, error) {
	status = strings.TrimSpace(status)
	switch status {
	case "", "queued", "processing", "done", "done_empty", "failed":
	default:
		return nil, &ValidationError{Msg: fmt.Sprintf("invalid raw recording status %q (expected queued, processing, done, done_empty, or failed)", status)}
	}
	if limit <= 0 {
		limit = DefaultJobsListLimit
	}
	limit = min(limit, MaxJobsListLimit)

	var (
		sqlBuf strings.Builder
		args   []any
	)
	sqlBuf.WriteString(`
		SELECT r.id, r.sha256, COALESCE(NULLIF(r.archive_sha256, ''), r.sha256), r.storage_path, r.byte_size, r.original_filename,
		       r.source_type, r.source_app, r.device_name, r.channel_layout, r.sample_rate_hz, r.codec,
		       r.started_at, r.ended_at, r.duration_ms, r.title_hint, r.tags_json, r.meta_json,
		       r.external_source, r.external_id, r.timestamp_trusted, r.status, r.episode_count, r.audio_pruned,
		       r.created_at, r.updated_at,
		       COALESCE((SELECT j.id FROM jobs j WHERE j.raw_recording_id = r.id AND j.job_type = 'slice' ORDER BY j.updated_at DESC, j.created_at DESC LIMIT 1), ''),
		       COALESCE((SELECT j.status FROM jobs j WHERE j.raw_recording_id = r.id AND j.job_type = 'slice' ORDER BY j.updated_at DESC, j.created_at DESC LIMIT 1), ''),
		       COALESCE((SELECT j.stage FROM jobs j WHERE j.raw_recording_id = r.id AND j.job_type = 'slice' ORDER BY j.updated_at DESC, j.created_at DESC LIMIT 1), ''),
		       COALESCE((SELECT j.failed_stage FROM jobs j WHERE j.raw_recording_id = r.id AND j.job_type = 'slice' ORDER BY j.updated_at DESC, j.created_at DESC LIMIT 1), ''),
		       COALESCE((SELECT j.last_error FROM jobs j WHERE j.raw_recording_id = r.id AND j.job_type = 'slice' ORDER BY j.updated_at DESC, j.created_at DESC LIMIT 1), '')
		FROM raw_recordings r
		WHERE 1 = 1
	`)
	switch status {
	case "done_empty":
		sqlBuf.WriteString(` AND r.status = 'done' AND r.episode_count = 0`)
	case "":
	default:
		sqlBuf.WriteString(` AND r.status = ?`)
		args = append(args, status)
	}
	sqlBuf.WriteString(` ORDER BY unixepoch(COALESCE(NULLIF(r.started_at, ''), r.created_at), 'subsec') DESC, COALESCE(NULLIF(r.started_at, ''), r.created_at) DESC, r.created_at DESC, r.id DESC LIMIT ?`)
	args = append(args, limit)

	rows, err := s.reader.QueryContext(ctx, sqlBuf.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list raw recordings: %w", err)
	}
	defer rows.Close()

	out := make([]RawRecordingWithJob, 0, min(limit, 32))
	for rows.Next() {
		var (
			item        RawRecordingWithJob
			tsTrusted   int
			audioPruned int
		)
		if err := rows.Scan(
			&item.ID, &item.SHA256, &item.ArchiveSHA256, &item.StoragePath, &item.ByteSize, &item.OriginalFilename,
			&item.SourceType, &item.SourceApp, &item.DeviceName, &item.ChannelLayout, &item.SampleRateHz, &item.Codec,
			&item.StartedAt, &item.EndedAt, &item.DurationMs, &item.TitleHint, &item.TagsJSON, &item.MetaJSON,
			&item.ExternalSource, &item.ExternalID, &tsTrusted, &item.Status, &item.EpisodeCount, &audioPruned,
			&item.CreatedAt, &item.UpdatedAt,
			&item.LatestJobID, &item.LatestJobStatus, &item.LatestJobStage, &item.LatestJobFailedStage, &item.LatestJobError,
		); err != nil {
			return nil, fmt.Errorf("scan raw recording: %w", err)
		}
		item.TimestampTrusted = tsTrusted != 0
		item.AudioPruned = audioPruned != 0
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate raw recordings: %w", err)
	}
	return out, nil
}

const (
	StorageCategoryNormal          = "normal"
	StorageCategoryMediaOrNoise    = "media_or_noise"
	StorageCategoryFoldedDuplicate = "folded_duplicate"
)

type ActiveArchiveAssetRow struct {
	SessionID            string
	AssetID              string
	StoragePath          string
	ByteSize             int64
	SessionKind          string
	DuplicateOfSessionID string
	SessionStatus        string
	HasActiveRaw         bool
}

func (s *Store) ListActiveArchiveAssets(ctx context.Context) ([]ActiveArchiveAssetRow, int, error) {
	var prunedSessions int
	if err := s.reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE audio_pruned = 1`).Scan(&prunedSessions); err != nil {
		return nil, 0, fmt.Errorf("count pruned sessions: %w", err)
	}

	rows, err := s.reader.QueryContext(ctx, `
		SELECT a.session_id, a.id, a.storage_path, a.byte_size,
		       s.kind, s.duplicate_of_session_id, s.status,
		       EXISTS(
		           SELECT 1 FROM raw_recordings rr
		           WHERE rr.storage_path = a.storage_path
		             AND rr.status IN ('queued', 'processing')
		       ) AS has_active_raw
		FROM audio_assets a
		JOIN sessions s ON s.id = a.session_id
		WHERE a.audio_pruned = 0
		  AND s.audio_pruned = 0
		  AND a.storage_path != ''
		ORDER BY a.storage_path ASC, a.session_id ASC
	`)
	if err != nil {
		return nil, 0, fmt.Errorf("list active archive assets: %w", err)
	}
	defer rows.Close()

	var out []ActiveArchiveAssetRow
	for rows.Next() {
		var (
			row          ActiveArchiveAssetRow
			activeRawInt int
		)
		if err := rows.Scan(
			&row.SessionID, &row.AssetID, &row.StoragePath, &row.ByteSize,
			&row.SessionKind, &row.DuplicateOfSessionID, &row.SessionStatus,
			&activeRawInt,
		); err != nil {
			return nil, 0, fmt.Errorf("scan active archive asset: %w", err)
		}
		row.HasActiveRaw = activeRawInt != 0
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate active archive assets: %w", err)
	}
	return out, prunedSessions, nil
}

type ActiveRawArchiveRow struct {
	RawRecordingID string
	StoragePath    string
	ByteSize       int64
	Status         string
}

func (s *Store) ListActiveRawRecordingArchives(ctx context.Context) ([]ActiveRawArchiveRow, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, storage_path, byte_size, status
		FROM raw_recordings
		WHERE audio_pruned = 0
		  AND storage_path != ''
		ORDER BY storage_path ASC, id ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list active raw recording archives: %w", err)
	}
	defer rows.Close()

	var out []ActiveRawArchiveRow
	for rows.Next() {
		var row ActiveRawArchiveRow
		if err := rows.Scan(&row.RawRecordingID, &row.StoragePath, &row.ByteSize, &row.Status); err != nil {
			return nil, fmt.Errorf("scan active raw recording archive: %w", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active raw recording archives: %w", err)
	}
	return out, nil
}

type PruneDBResult struct {
	SessionsPruned int
	FilesDeleted   int
	BytesFreed     int64
	FilesSkipped   int
	ExclusivePaths []string
}

// MarkSessionsAudioPruned marks eligible done sessions (and their audio assets)
// in the requested prunable categories as audio_pruned = 1 without performing
// disk unlinks itself. Callers that need crash/retry-safe physical file removal
// should use PruneSessionsAudioWithUnlink so files are unlinked before committing
// audio_pruned = 1.
func (s *Store) MarkSessionsAudioPruned(ctx context.Context, categories []string, cutoff *time.Time, now time.Time) (PruneDBResult, error) {
	return s.PruneSessionsAudioWithUnlink(ctx, categories, cutoff, now, nil)
}

// PruneSessionsAudioWithUnlink unlinks exclusively referenced archive files while
// holding SQLite's immediate write lock and ONLY commits audio_pruned = 1 for
// sessions/assets whose exclusive files were actually deleted (or already absent),
// so permission or I/O errors never hide undeleted files from storage stats or retries.
func (s *Store) PruneSessionsAudioWithUnlink(
	ctx context.Context,
	categories []string,
	cutoff *time.Time,
	now time.Time,
	unlinkFn func(storagePath string) (deleted bool, bytesFreed int64, err error),
) (PruneDBResult, error) {
	if len(categories) == 0 {
		return PruneDBResult{}, &ValidationError{Msg: "at least one prunable category is required"}
	}
	var wantNoise, wantDup bool
	for _, cat := range categories {
		switch strings.ToLower(strings.TrimSpace(cat)) {
		case StorageCategoryMediaOrNoise:
			wantNoise = true
		case StorageCategoryFoldedDuplicate:
			wantDup = true
		default:
			return PruneDBResult{}, &ValidationError{Msg: fmt.Sprintf("category %q cannot be pruned (expected media_or_noise or folded_duplicate)", cat)}
		}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now)

	var (
		catClauses []string
		args       []any
	)
	if wantNoise {
		catClauses = append(catClauses, "(s.kind = ? AND s.duplicate_of_session_id = '')")
		args = append(args, SessionKindMediaOrNoise)
	}
	if wantDup {
		catClauses = append(catClauses, "(s.duplicate_of_session_id != '')")
	}

	var q strings.Builder
	q.WriteString(`
		SELECT s.id
		FROM sessions s
		WHERE s.audio_pruned = 0
		  AND s.status = 'done'
		  AND (` + strings.Join(catClauses, " OR ") + `)
		  AND NOT EXISTS (
		      SELECT 1 FROM jobs j
		      WHERE j.session_id = s.id
		        AND j.status IN ('queued', 'processing')
		  )
	`)
	if cutoff != nil {
		q.WriteString(` AND unixepoch(s.ended_at, 'subsec') <= unixepoch(?, 'subsec')`)
		args = append(args, FormatTimestamp(cutoff.UTC()))
	}
	q.WriteString(` ORDER BY unixepoch(s.started_at, 'subsec') ASC, s.id ASC`)

	var out PruneDBResult
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, q.String(), args...)
		if err != nil {
			return fmt.Errorf("query prunable sessions: %w", err)
		}
		var sessionIDs []string
		for rows.Next() {
			var sid string
			if err := rows.Scan(&sid); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan prunable session id: %w", err)
			}
			sessionIDs = append(sessionIDs, sid)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate prunable sessions: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close prunable sessions: %w", err)
		}
		if len(sessionIDs) == 0 {
			return nil
		}
		out, err = pruneSessionIDsAudioWithUnlinkTx(ctx, tx, sessionIDs, nowStr, unlinkFn)
		return err
	})
	if err != nil {
		return PruneDBResult{}, err
	}
	return out, nil
}

// pruneSessionIDsAudioWithUnlinkTx atomically unlinks exclusive archive files and
// marks sessions, audio_assets, raw_recordings, and pull_sync_items for the given
// verified sessionIDs inside an active SQLite immediate write transaction.
func pruneSessionIDsAudioWithUnlinkTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionIDs []string,
	nowStr string,
	unlinkFn func(storagePath string) (deleted bool, bytesFreed int64, err error),
) (PruneDBResult, error) {
	var out PruneDBResult
	if len(sessionIDs) == 0 {
		return out, nil
	}

	candidateSet := make(map[string]bool, len(sessionIDs))
	sessionPaths := make(map[string][]string, len(sessionIDs))
	candidatePathSet := make(map[string]struct{})
	for _, sid := range sessionIDs {
		candidateSet[sid] = true
		pRows, err := tx.QueryContext(ctx, `
			SELECT DISTINCT storage_path
			FROM audio_assets
			WHERE session_id = ? AND audio_pruned = 0 AND storage_path != ''
		`, sid)
		if err != nil {
			return PruneDBResult{}, fmt.Errorf("query storage paths for pruned session %s: %w", sid, err)
		}
		for pRows.Next() {
			var p string
			if err := pRows.Scan(&p); err != nil {
				_ = pRows.Close()
				return PruneDBResult{}, fmt.Errorf("scan pruned storage path: %w", err)
			}
			sessionPaths[sid] = append(sessionPaths[sid], p)
			candidatePathSet[p] = struct{}{}
		}
		if err := pRows.Err(); err != nil {
			_ = pRows.Close()
			return PruneDBResult{}, fmt.Errorf("iterate pruned storage paths: %w", err)
		}
		if err := pRows.Close(); err != nil {
			return PruneDBResult{}, fmt.Errorf("close pruned storage paths: %w", err)
		}
	}

	sortedPaths := make([]string, 0, len(candidatePathSet))
	for p := range candidatePathSet {
		sortedPaths = append(sortedPaths, p)
	}
	slices.Sort(sortedPaths)

	pathCanPrune := make(map[string]bool, len(sortedPaths))
	pathUnlinked := make(map[string]bool, len(sortedPaths))

	for _, storagePath := range sortedPaths {
		refRows, err := tx.QueryContext(ctx, `
			SELECT DISTINCT session_id
			FROM audio_assets
			WHERE storage_path = ? AND audio_pruned = 0
		`, storagePath)
		if err != nil {
			return PruneDBResult{}, fmt.Errorf("query active session refs for %q: %w", storagePath, err)
		}
		hasExternalRef := false
		for refRows.Next() {
			var refSID string
			if err := refRows.Scan(&refSID); err != nil {
				_ = refRows.Close()
				return PruneDBResult{}, fmt.Errorf("scan active session ref for %q: %w", storagePath, err)
			}
			if !candidateSet[refSID] {
				hasExternalRef = true
			}
		}
		if err := refRows.Err(); err != nil {
			_ = refRows.Close()
			return PruneDBResult{}, fmt.Errorf("iterate active session refs for %q: %w", storagePath, err)
		}
		if err := refRows.Close(); err != nil {
			return PruneDBResult{}, fmt.Errorf("close active session refs for %q: %w", storagePath, err)
		}

		if !hasExternalRef {
			var activeRaw int
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM raw_recordings
				WHERE storage_path = ? AND status IN ('queued', 'processing')
			`, storagePath).Scan(&activeRaw); err != nil {
				return PruneDBResult{}, fmt.Errorf("check active raw_recordings for %q: %w", storagePath, err)
			}
			if activeRaw > 0 {
				hasExternalRef = true
			}
		}

		if hasExternalRef {
			// File is still needed by another unpruned session or active raw recording.
			// Mark only the candidate sessions/assets pruned without unlinking the shared file.
			pathCanPrune[storagePath] = true
			continue
		}

		if unlinkFn != nil {
			deleted, freed, rmErr := unlinkFn(storagePath)
			if rmErr != nil {
				// Leave audio_pruned = 0 so the undeleted file remains visible in stats and retryable.
				out.FilesSkipped++
				pathCanPrune[storagePath] = false
				continue
			}
			if deleted {
				out.FilesDeleted++
				out.BytesFreed += freed
			}
		}

		out.ExclusivePaths = append(out.ExclusivePaths, storagePath)
		pathCanPrune[storagePath] = true
		pathUnlinked[storagePath] = true
	}

	for _, sid := range sessionIDs {
		if _, err := tx.ExecContext(ctx, `
			UPDATE audio_assets SET audio_pruned = 1
			WHERE session_id = ? AND audio_pruned = 0 AND storage_path = ''
		`, sid); err != nil {
			return PruneDBResult{}, fmt.Errorf("mark empty-path audio_assets pruned for session %s: %w", sid, err)
		}

		allPathsPruned := true
		for _, p := range sessionPaths[sid] {
			if !pathCanPrune[p] {
				allPathsPruned = false
				continue
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE audio_assets SET audio_pruned = 1
				WHERE session_id = ? AND storage_path = ?
			`, sid, p); err != nil {
				return PruneDBResult{}, fmt.Errorf("mark audio_assets pruned for session %s path %q: %w", sid, p, err)
			}
		}
		if !allPathsPruned {
			continue
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions SET audio_pruned = 1, updated_at = ? WHERE id = ?
		`, nowStr, sid); err != nil {
			return PruneDBResult{}, fmt.Errorf("mark session %s audio_pruned: %w", sid, err)
		}
		out.SessionsPruned++
	}

	for _, storagePath := range sortedPaths {
		if !pathUnlinked[storagePath] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE raw_recordings SET audio_pruned = 1, updated_at = ?
			WHERE storage_path = ? AND status NOT IN ('queued', 'processing')
		`, nowStr, storagePath); err != nil {
			return PruneDBResult{}, fmt.Errorf("mark raw_recordings audio_pruned for %q: %w", storagePath, err)
		}

		// Mark matching pull_sync_items as deleted so pullsync does not re-download intentionally pruned audio.
		if _, err := tx.ExecContext(ctx, `
			UPDATE pull_sync_items
			SET status = ?
			WHERE session_id IN (SELECT session_id FROM audio_assets WHERE storage_path = ? AND audio_pruned = 1)
			   OR asset_id IN (SELECT id FROM audio_assets WHERE storage_path = ? AND audio_pruned = 1)
			   OR raw_recording_id IN (SELECT id FROM raw_recordings WHERE storage_path = ? AND audio_pruned = 1)
		`, PullSyncItemStatusDeleted, storagePath, storagePath, storagePath); err != nil {
			return PruneDBResult{}, fmt.Errorf("mark pull_sync_items deleted for pruned path %q: %w", storagePath, err)
		}
	}

	return out, nil
}

func normalizeCancelReason(reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return defaultCancelReason
	}
	const maxRunes = 512
	runes := []rune(reason)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return reason
}

func scanJobRow(row interface{ Scan(...any) error }) (Job, error) {
	var (
		j          Job
		leaseUntil sql.NullString
	)
	if err := row.Scan(
		&j.ID, &j.SessionID, &j.AssetID, &j.RawRecordingID,
		&j.JobType, &j.Status, &j.Stage, &j.FailedStage,
		&j.Attempts, &j.MaxAttempts, &leaseUntil, &j.LeaseToken, &j.LastError, &j.CreatedAt, &j.UpdatedAt,
	); err != nil {
		return Job{}, err
	}
	if leaseUntil.Valid {
		j.LeaseUntil = leaseUntil.String
	}
	return j, nil
}

// CancelledJobLease identifies an in-flight processing job lease revoked by a
// cancel, skip, or reslice transaction so in-process worker cancellation only
// aborts the exact revoked lease and never cancels a subsequently retried run.
type CancelledJobLease struct {
	JobID      string
	LeaseToken string
}

// CancelJob marks an active ('queued' or 'processing') job as terminal 'failed'
// (stage='skipped'), clears its lease_until/lease_token so any in-flight worker
// loses lease ownership immediately, and synchronizes the parent session or raw
// recording status. Returns the updated job and the revoked processing lease
// token (empty if the job was queued). The job remains eligible for manual
// recovery via RetryFailedJob.
func (s *Store) CancelJob(ctx context.Context, jobID, reason string, now time.Time) (Job, string, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return Job{}, "", &ValidationError{Msg: "job_id is required"}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now.UTC())
	reason = normalizeCancelReason(reason)

	var (
		updated        Job
		prevLeaseToken string
	)
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var (
			curStatus      string
			sessionID      string
			rawRecordingID string
			jobType        string
			leaseToken     string
		)
		if err := tx.QueryRowContext(ctx, `
			SELECT status, COALESCE(session_id, ''), COALESCE(raw_recording_id, ''), job_type, COALESCE(lease_token, '')
			FROM jobs
			WHERE id = ?
		`, jobID).Scan(&curStatus, &sessionID, &rawRecordingID, &jobType, &leaseToken); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return sql.ErrNoRows
			}
			return fmt.Errorf("load job %s for cancel: %w", jobID, err)
		}
		if curStatus != "queued" && curStatus != "processing" {
			return fmt.Errorf("job %q has status %q: %w", jobID, curStatus, ErrJobNotCancellable)
		}
		if curStatus == "processing" {
			prevLeaseToken = strings.TrimSpace(leaseToken)
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'failed',
			    failed_stage = CASE WHEN stage NOT IN ('', 'failed', 'skipped') THEN stage ELSE failed_stage END,
			    stage = 'skipped',
			    lease_until = NULL,
			    lease_token = '',
			    last_error = ?,
			    updated_at = ?
			WHERE id = ? AND status IN ('queued', 'processing')
		`, reason, nowStr, jobID)
		if err != nil {
			return fmt.Errorf("cancel job %s: %w", jobID, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("job %q: %w", jobID, ErrJobNotCancellable)
		}

		switch jobType {
		case "slice":
			if rawRecordingID != "" {
				var hasOtherActive bool
				if err := tx.QueryRowContext(ctx, `
					SELECT EXISTS(
						SELECT 1 FROM jobs
						WHERE raw_recording_id = ?
						  AND id != ?
						  AND job_type = 'slice'
						  AND status IN ('queued', 'processing')
					)
				`, rawRecordingID, jobID).Scan(&hasOtherActive); err != nil {
					return fmt.Errorf("check remaining active slice jobs for %s: %w", rawRecordingID, err)
				}
				if !hasOtherActive {
					if _, err := tx.ExecContext(ctx, `
						UPDATE raw_recordings
						SET status = 'failed', updated_at = ?
						WHERE id = ? AND status != 'done'
					`, nowStr, rawRecordingID); err != nil {
						return fmt.Errorf("mark cancelled raw recording %s failed: %w", rawRecordingID, err)
					}
				}
			}
		case "transcribe":
			if sessionID != "" {
				var hasOtherActive bool
				if err := tx.QueryRowContext(ctx, `
					SELECT EXISTS(
						SELECT 1 FROM jobs j
						JOIN audio_assets a ON a.id = j.asset_id
						WHERE j.session_id = ?
						  AND j.id != ?
						  AND j.job_type = 'transcribe'
						  AND a.role = 'primary'
						  AND j.status IN ('queued', 'processing')
					)
				`, sessionID, jobID).Scan(&hasOtherActive); err != nil {
					return fmt.Errorf("check remaining active transcribe jobs for session %s: %w", sessionID, err)
				}
				if hasOtherActive {
					if err := syncPendingSessionStatusTx(ctx, tx, sessionID, jobID, nowStr); err != nil {
						return err
					}
				} else {
					if _, err := tx.ExecContext(ctx, `
						UPDATE sessions
						SET status = 'failed', updated_at = ?
						WHERE id = ? AND status != 'done'
					`, nowStr, sessionID); err != nil {
						return fmt.Errorf("mark cancelled session %s failed: %w", sessionID, err)
					}
					if err := ReconcileSessionDuplicatesTx(ctx, tx, sessionID, nowStr); err != nil {
						return fmt.Errorf("reconcile duplicates after cancelling job %s for session %s: %w", jobID, sessionID, err)
					}
				}
			}
		}

		updated, err = scanJobRow(tx.QueryRowContext(ctx, `
			SELECT id, COALESCE(session_id, ''), COALESCE(asset_id, ''), COALESCE(raw_recording_id, ''),
			       job_type, status, stage, failed_stage,
			       attempts, max_attempts, lease_until, lease_token, last_error, created_at, updated_at
			FROM jobs
			WHERE id = ?
		`, jobID))
		if err != nil {
			return fmt.Errorf("reload cancelled job %s: %w", jobID, err)
		}
		return nil
	})
	if err != nil {
		return Job{}, "", err
	}
	return updated, prevLeaseToken, nil
}

type SkipSessionResult struct {
	SessionID       string
	SessionStatus   string
	CancelledJobIDs []string
	CancelledLeases []CancelledJobLease
	Jobs            []Job
}

// SkipSession cancels all active ('queued' or 'processing') jobs belonging to
// sessionID, clears their leases, and transitions an unfinished session to
// 'failed' so it stops blocking the queue while remaining retryable.
func (s *Store) SkipSession(ctx context.Context, sessionID, reason string, now time.Time) (SkipSessionResult, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return SkipSessionResult{}, &ValidationError{Msg: "session_id is required"}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now.UTC())
	reason = normalizeCancelReason(reason)

	out := SkipSessionResult{
		SessionID:       sessionID,
		CancelledJobIDs: []string{},
		CancelledLeases: []CancelledJobLease{},
		Jobs:            []Job{},
	}

	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var sessStatus string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM sessions WHERE id = ?`, sessionID).Scan(&sessStatus); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return sql.ErrNoRows
			}
			return fmt.Errorf("load session %s for skip: %w", sessionID, err)
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT id, status, COALESCE(lease_token, '')
			FROM jobs
			WHERE session_id = ? AND status IN ('queued', 'processing')
			ORDER BY created_at ASC, id ASC
		`, sessionID)
		if err != nil {
			return fmt.Errorf("list active jobs for session %s skip: %w", sessionID, err)
		}
		var (
			activeIDs    []string
			activeLeases []CancelledJobLease
		)
		for rows.Next() {
			var jid, jStatus, jLease string
			if err := rows.Scan(&jid, &jStatus, &jLease); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan active job for session %s skip: %w", sessionID, err)
			}
			activeIDs = append(activeIDs, jid)
			if jStatus == "processing" && strings.TrimSpace(jLease) != "" {
				activeLeases = append(activeLeases, CancelledJobLease{
					JobID:      jid,
					LeaseToken: strings.TrimSpace(jLease),
				})
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate active jobs for session %s skip: %w", sessionID, err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close active jobs for session %s skip: %w", sessionID, err)
		}

		if len(activeIDs) == 0 && sessStatus != "queued" && sessStatus != "processing" {
			return fmt.Errorf("session %q has status %q: %w", sessionID, sessStatus, ErrSessionNotSkippable)
		}

		if len(activeIDs) > 0 {
			if _, err := tx.ExecContext(ctx, `
				UPDATE jobs
				SET status = 'failed',
				    failed_stage = CASE WHEN stage NOT IN ('', 'failed', 'skipped') THEN stage ELSE failed_stage END,
				    stage = 'skipped',
				    lease_until = NULL,
				    lease_token = '',
				    last_error = ?,
				    updated_at = ?
				WHERE session_id = ? AND status IN ('queued', 'processing')
			`, reason, nowStr, sessionID); err != nil {
				return fmt.Errorf("cancel active jobs for session %s: %w", sessionID, err)
			}
		}

		if sessStatus != "done" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions
				SET status = 'failed', updated_at = ?
				WHERE id = ? AND status != 'done'
			`, nowStr, sessionID); err != nil {
				return fmt.Errorf("mark skipped session %s failed: %w", sessionID, err)
			}
			if err := ReconcileSessionDuplicatesTx(ctx, tx, sessionID, nowStr); err != nil {
				return fmt.Errorf("reconcile duplicates after skipping session %s: %w", sessionID, err)
			}
		}

		if err := tx.QueryRowContext(ctx, `SELECT status FROM sessions WHERE id = ?`, sessionID).Scan(&out.SessionStatus); err != nil {
			return fmt.Errorf("reload skipped session %s status: %w", sessionID, err)
		}

		out.CancelledJobIDs = activeIDs
		out.CancelledLeases = activeLeases
		for _, jid := range activeIDs {
			j, err := scanJobRow(tx.QueryRowContext(ctx, `
				SELECT id, COALESCE(session_id, ''), COALESCE(asset_id, ''), COALESCE(raw_recording_id, ''),
				       job_type, status, stage, failed_stage,
				       attempts, max_attempts, lease_until, lease_token, last_error, created_at, updated_at
				FROM jobs
				WHERE id = ?
			`, jid))
			if err != nil {
				return fmt.Errorf("reload cancelled job %s for session %s: %w", jid, sessionID, err)
			}
			out.Jobs = append(out.Jobs, j)
		}
		return nil
	})
	if err != nil {
		return SkipSessionResult{}, err
	}
	return out, nil
}

type DeleteSlicedSessionsOptions struct {
	EnqueueVoiceprintForUnfolded bool
	Now                          time.Time
}

type DeleteSlicedSessionsResult struct {
	DeletedSessionIDs  []string
	CancelledJobIDs    []string
	CancelledLeases    []CancelledJobLease
	UnfoldedSessionIDs []string
}

// ListRawRecordingChildSessionIDsTx returns all session IDs produced from
// rawRecordingID (matched by either sessions.source_recording_id or
// audio_assets.raw_recording_id) in deterministic ID order.
func ListRawRecordingChildSessionIDsTx(ctx context.Context, tx *sql.Tx, rawRecordingID string) ([]string, error) {
	rawRecordingID = strings.TrimSpace(rawRecordingID)
	if rawRecordingID == "" {
		return nil, &ValidationError{Msg: "raw_recording_id is required"}
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT id
		FROM sessions
		WHERE source_recording_id = ?
		   OR id IN (SELECT session_id FROM audio_assets WHERE raw_recording_id = ?)
		ORDER BY id ASC
	`, rawRecordingID, rawRecordingID)
	if err != nil {
		return nil, fmt.Errorf("list child sessions for raw recording %s: %w", rawRecordingID, err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return nil, fmt.Errorf("scan child session id for raw recording %s: %w", rawRecordingID, err)
		}
		ids = append(ids, sid)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate child session ids for raw recording %s: %w", rawRecordingID, err)
	}
	return ids, nil
}

// DeleteSlicedSessionsTx safely cascade-deletes the specified sliced child
// sessions and all dependent child records inside an active SQLite write
// transaction.
//
// Data-protection boundaries (shared by #105 raw_recordings reslice and #104
// empty-episode auto-cleanup):
//   - Never deletes or modifies raw_recordings rows or archived files on disk.
//   - Never deletes speakers directory rows or verified cross-session voiceprint
//     library samples: confirmed speaker_embeddings (verified=1, speaker_id IS NOT NULL)
//     originating from deleted child sessions are detached (session_id=NULL) so they
//     remain active in ListVerifiedEmbeddings and speaker directory counts.
//   - Never marks pull_sync_items as deleted.
//   - Unbinds duplicate_of_session_id references and reconciles surviving
//     sessions in overlapping time windows.
//   - Returns active ('queued'/'processing') job IDs and revoked processing
//     (jobID, leaseToken) pairs so callers can cancel exact in-flight worker runs.
func DeleteSlicedSessionsTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionIDs []string,
	opts DeleteSlicedSessionsOptions,
) (DeleteSlicedSessionsResult, error) {
	res := DeleteSlicedSessionsResult{
		DeletedSessionIDs:  []string{},
		CancelledJobIDs:    []string{},
		CancelledLeases:    []CancelledJobLease{},
		UnfoldedSessionIDs: []string{},
	}
	if len(sessionIDs) == 0 {
		return res, nil
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now.UTC())

	cleaned := make([]string, 0, len(sessionIDs))
	seen := make(map[string]bool, len(sessionIDs))
	for _, raw := range sessionIDs {
		sid := strings.TrimSpace(raw)
		if sid == "" || seen[sid] {
			continue
		}
		seen[sid] = true
		cleaned = append(cleaned, sid)
	}
	if len(cleaned) == 0 {
		return res, nil
	}
	slices.Sort(cleaned)

	existingIDs := make([]string, 0, len(cleaned))
	targetSet := make(map[string]bool, len(cleaned))
	for _, sid := range cleaned {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, sid).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return DeleteSlicedSessionsResult{}, fmt.Errorf("check sliced session %s: %w", sid, err)
		}
		existingIDs = append(existingIDs, sid)
		targetSet[sid] = true
	}
	if len(existingIDs) == 0 {
		return res, nil
	}

	cancelledSet := make(map[string]bool)
	cancelledLeaseByID := make(map[string]string)
	candidateUnfolded := make(map[string]bool)
	var metas []dedupSessionMeta

	for _, sid := range existingIDs {
		jRows, err := tx.QueryContext(ctx, `
			SELECT id, status, COALESCE(lease_token, '') FROM jobs
			WHERE session_id = ? AND status IN ('queued', 'processing')
		`, sid)
		if err != nil {
			return DeleteSlicedSessionsResult{}, fmt.Errorf("query active jobs for sliced session %s: %w", sid, err)
		}
		for jRows.Next() {
			var jid, jStatus, jLease string
			if err := jRows.Scan(&jid, &jStatus, &jLease); err != nil {
				_ = jRows.Close()
				return DeleteSlicedSessionsResult{}, fmt.Errorf("scan active job for sliced session %s: %w", sid, err)
			}
			cancelledSet[jid] = true
			if jStatus == "processing" && strings.TrimSpace(jLease) != "" {
				cancelledLeaseByID[jid] = strings.TrimSpace(jLease)
			}
		}
		if err := jRows.Err(); err != nil {
			_ = jRows.Close()
			return DeleteSlicedSessionsResult{}, fmt.Errorf("iterate active jobs for sliced session %s: %w", sid, err)
		}
		if err := jRows.Close(); err != nil {
			return DeleteSlicedSessionsResult{}, fmt.Errorf("close active jobs for sliced session %s: %w", sid, err)
		}

		if meta, hasMeta, err := loadDedupSessionMetaTx(ctx, tx, sid); err != nil {
			return DeleteSlicedSessionsResult{}, err
		} else if hasMeta {
			metas = append(metas, meta)
		}

		cRows, err := tx.QueryContext(ctx, `
			SELECT id FROM sessions WHERE duplicate_of_session_id = ?
		`, sid)
		if err != nil {
			return DeleteSlicedSessionsResult{}, fmt.Errorf("query direct duplicate children of sliced session %s: %w", sid, err)
		}
		for cRows.Next() {
			var cid string
			if err := cRows.Scan(&cid); err != nil {
				_ = cRows.Close()
				return DeleteSlicedSessionsResult{}, fmt.Errorf("scan direct duplicate child of sliced session %s: %w", sid, err)
			}
			if !targetSet[cid] {
				candidateUnfolded[cid] = true
			}
		}
		if err := cRows.Err(); err != nil {
			_ = cRows.Close()
			return DeleteSlicedSessionsResult{}, fmt.Errorf("iterate direct duplicate children of sliced session %s: %w", sid, err)
		}
		if err := cRows.Close(); err != nil {
			return DeleteSlicedSessionsResult{}, fmt.Errorf("close direct duplicate children of sliced session %s: %w", sid, err)
		}
	}

	for _, meta := range metas {
		winStart := FormatTimestamp(meta.startedAt.Add(-dedupCandidateMargin))
		winEnd := FormatTimestamp(meta.endedAt.Add(dedupCandidateMargin))
		fRows, err := tx.QueryContext(ctx, `
			SELECT id
			FROM sessions
			WHERE status = 'done'
			  AND duplicate_of_session_id != ''
			  AND unixepoch(ended_at, 'subsec') >= unixepoch(?, 'subsec')
			  AND unixepoch(started_at, 'subsec') <= unixepoch(?, 'subsec')
		`, winStart, winEnd)
		if err != nil {
			return DeleteSlicedSessionsResult{}, fmt.Errorf("query folded window sessions before sliced cleanup: %w", err)
		}
		for fRows.Next() {
			var fid string
			if err := fRows.Scan(&fid); err != nil {
				_ = fRows.Close()
				return DeleteSlicedSessionsResult{}, fmt.Errorf("scan folded window session: %w", err)
			}
			if !targetSet[fid] {
				candidateUnfolded[fid] = true
			}
		}
		if err := fRows.Err(); err != nil {
			_ = fRows.Close()
			return DeleteSlicedSessionsResult{}, fmt.Errorf("iterate folded window sessions: %w", err)
		}
		if err := fRows.Close(); err != nil {
			return DeleteSlicedSessionsResult{}, fmt.Errorf("close folded window sessions: %w", err)
		}
	}

	// Unbind duplicate pointers from surviving sessions before removing target rows.
	for _, sid := range existingIDs {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET duplicate_of_session_id = '', updated_at = ?
			WHERE duplicate_of_session_id = ?
		`, nowStr, sid); err != nil {
			return DeleteSlicedSessionsResult{}, fmt.Errorf("unbind duplicate sessions of sliced session %s: %w", sid, err)
		}
	}

	// Cascade-delete target child sessions and their ephemeral session-scoped rows.
	// Confirmed voiceprint library samples (verified=1 with speaker_id) are detached
	// from the deleted child session (session_id=NULL) before deleting the session row
	// so reslicing never erases confirmed cross-session voiceprints.
	for _, sid := range existingIDs {
		if _, err := tx.ExecContext(ctx, `
			UPDATE speaker_embeddings
			SET session_id = NULL,
			    sample_start_ms = 0,
			    sample_end_ms = 0
			WHERE session_id = ? AND verified = 1 AND speaker_id IS NOT NULL
		`, sid); err != nil {
			return DeleteSlicedSessionsResult{}, fmt.Errorf("detach verified speaker_embeddings for sliced session %s: %w", sid, err)
		}
		for _, stmt := range []string{
			`DELETE FROM transcript_segments WHERE session_id = ?`,
			`DELETE FROM raw_transcript_segments WHERE session_id = ?`,
			`DELETE FROM semantic_chunks WHERE session_id = ?`,
			`DELETE FROM edit_drafts WHERE session_id = ?`,
			`DELETE FROM speaker_embeddings WHERE session_id = ? AND (verified = 0 OR speaker_id IS NULL)`,
			`DELETE FROM voiceprint_revocations WHERE session_id = ?`,
			`DELETE FROM voiceprint_attempts WHERE session_id = ?`,
			`DELETE FROM correction_glossary_hits WHERE session_id = ?`,
			`DELETE FROM jobs WHERE session_id = ?`,
			`DELETE FROM session_speakers WHERE session_id = ?`,
			`DELETE FROM audio_assets WHERE session_id = ?`,
			`DELETE FROM sessions WHERE id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, stmt, sid); err != nil {
				return DeleteSlicedSessionsResult{}, fmt.Errorf("delete sliced session %s (%s): %w", sid, stmt, err)
			}
		}
	}

	for _, meta := range metas {
		if err := ReconcileWindowNonDualDuplicatesTx(ctx, tx, meta.startedAt, meta.endedAt, nowStr); err != nil {
			return DeleteSlicedSessionsResult{}, fmt.Errorf("reconcile duplicates after deleting sliced sessions: %w", err)
		}
	}

	if len(candidateUnfolded) > 0 {
		ids := make([]string, 0, len(candidateUnfolded))
		for id := range candidateUnfolded {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, uid := range ids {
			var (
				uStatus  string
				uKind    string
				uDupOf   string
				uAssetID sql.NullString
			)
			if err := tx.QueryRowContext(ctx, `
				SELECT status, kind, duplicate_of_session_id, primary_asset_id
				FROM sessions
				WHERE id = ?
			`, uid).Scan(&uStatus, &uKind, &uDupOf, &uAssetID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return DeleteSlicedSessionsResult{}, fmt.Errorf("inspect unfolded surviving session %s: %w", uid, err)
			}
			if uDupOf != "" {
				continue
			}
			res.UnfoldedSessionIDs = append(res.UnfoldedSessionIDs, uid)
			if err := ClearVoiceprintAttemptsTx(ctx, tx, uid); err != nil {
				return DeleteSlicedSessionsResult{}, err
			}
			if opts.EnqueueVoiceprintForUnfolded && uStatus == "done" && uKind != SessionKindMediaOrNoise {
				if _, _, err := EnqueueVoiceprintJobTx(ctx, tx, uid, uAssetID.String, "queued", nowStr); err != nil {
					return DeleteSlicedSessionsResult{}, fmt.Errorf("enqueue voiceprint job for unfolded session %s: %w", uid, err)
				}
			}
		}
	}

	res.DeletedSessionIDs = existingIDs
	for jid := range cancelledSet {
		res.CancelledJobIDs = append(res.CancelledJobIDs, jid)
	}
	slices.Sort(res.CancelledJobIDs)
	for _, jid := range res.CancelledJobIDs {
		if tok := cancelledLeaseByID[jid]; tok != "" {
			res.CancelledLeases = append(res.CancelledLeases, CancelledJobLease{
				JobID:      jid,
				LeaseToken: tok,
			})
		}
	}
	return res, nil
}

type ResliceRawRecordingOptions struct {
	CheckArchive                 func(raw RawRecording) error
	EnqueueVoiceprintForUnfolded bool
	Now                          time.Time
}

type ResliceRawRecordingResult struct {
	RawRecordingID     string
	DeletedSessionIDs  []string
	CancelledJobIDs    []string
	CancelledLeases    []CancelledJobLease
	UnfoldedSessionIDs []string
	SliceJob           Job
}

// ResliceRawRecording atomically verifies the raw recording archive is still
// present, purges all sliced child sessions and old slice jobs belonging ONLY
// to rawRecordingID (preserving raw_recordings, other dates' sessions, speakers,
// and cross-session voiceprint embeddings), resets raw_recordings.status='queued',
// and enqueues a single fresh 'slice' job.
func (s *Store) ResliceRawRecording(ctx context.Context, rawRecordingID string, opts ResliceRawRecordingOptions) (ResliceRawRecordingResult, error) {
	rawRecordingID = strings.TrimSpace(rawRecordingID)
	if rawRecordingID == "" {
		return ResliceRawRecordingResult{}, &ValidationError{Msg: "raw_recording_id is required"}
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now.UTC())

	out := ResliceRawRecordingResult{
		RawRecordingID:     rawRecordingID,
		DeletedSessionIDs:  []string{},
		CancelledJobIDs:    []string{},
		CancelledLeases:    []CancelledJobLease{},
		UnfoldedSessionIDs: []string{},
	}

	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		raw, err := scanRawRecording(tx.QueryRowContext(ctx, `
			SELECT id, sha256, archive_sha256, storage_path, byte_size, original_filename,
			       source_type, source_app, device_name, channel_layout, sample_rate_hz, codec,
			       started_at, ended_at, duration_ms, title_hint, tags_json, meta_json,
			       external_source, external_id, timestamp_trusted, status, episode_count, audio_pruned,
			       created_at, updated_at
			FROM raw_recordings
			WHERE id = ?
		`, rawRecordingID))
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return sql.ErrNoRows
			}
			return fmt.Errorf("load raw recording %s for reslice: %w", rawRecordingID, err)
		}

		if raw.AudioPruned {
			return fmt.Errorf("raw recording %q audio has been pruned: %w", rawRecordingID, ErrRawArchiveUnavailable)
		}
		if opts.CheckArchive != nil {
			if err := opts.CheckArchive(raw); err != nil {
				return err
			}
		}

		cancelledSet := make(map[string]bool)
		cancelledLeaseByID := make(map[string]string)
		sliceRows, err := tx.QueryContext(ctx, `
			SELECT id, status, COALESCE(lease_token, '') FROM jobs
			WHERE raw_recording_id = ? AND job_type = 'slice' AND status IN ('queued', 'processing')
		`, rawRecordingID)
		if err != nil {
			return fmt.Errorf("query active slice jobs for raw recording %s: %w", rawRecordingID, err)
		}
		for sliceRows.Next() {
			var jid, jStatus, jLease string
			if err := sliceRows.Scan(&jid, &jStatus, &jLease); err != nil {
				_ = sliceRows.Close()
				return fmt.Errorf("scan active slice job for raw recording %s: %w", rawRecordingID, err)
			}
			cancelledSet[jid] = true
			if jStatus == "processing" && strings.TrimSpace(jLease) != "" {
				cancelledLeaseByID[jid] = strings.TrimSpace(jLease)
			}
		}
		if err := sliceRows.Err(); err != nil {
			_ = sliceRows.Close()
			return fmt.Errorf("iterate active slice jobs for raw recording %s: %w", rawRecordingID, err)
		}
		if err := sliceRows.Close(); err != nil {
			return fmt.Errorf("close active slice jobs for raw recording %s: %w", rawRecordingID, err)
		}

		// Delete all prior slice jobs for this raw recording so neither concurrent
		// slice jobs nor stale failed slice jobs can race with the new slice run.
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM jobs WHERE raw_recording_id = ? AND job_type = 'slice'
		`, rawRecordingID); err != nil {
			return fmt.Errorf("clear prior slice jobs for raw recording %s: %w", rawRecordingID, err)
		}

		childIDs, err := ListRawRecordingChildSessionIDsTx(ctx, tx, rawRecordingID)
		if err != nil {
			return err
		}
		delRes, err := DeleteSlicedSessionsTx(ctx, tx, childIDs, DeleteSlicedSessionsOptions{
			EnqueueVoiceprintForUnfolded: opts.EnqueueVoiceprintForUnfolded,
			Now:                          now,
		})
		if err != nil {
			return err
		}
		for _, jid := range delRes.CancelledJobIDs {
			cancelledSet[jid] = true
		}
		for _, cl := range delRes.CancelledLeases {
			if cl.LeaseToken != "" {
				cancelledLeaseByID[cl.JobID] = cl.LeaseToken
			}
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE raw_recordings
			SET status = 'queued',
			    episode_count = 0,
			    updated_at = ?
			WHERE id = ?
		`, nowStr, rawRecordingID); err != nil {
			return fmt.Errorf("reset raw recording %s status to queued: %w", rawRecordingID, err)
		}

		jobID := uuid.NewV7().String()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (
				id, session_id, asset_id, raw_recording_id, job_type, status, stage,
				attempts, max_attempts, created_at, updated_at
			) VALUES (?, NULL, NULL, ?, 'slice', 'queued', 'queued', 0, 3, ?, ?)
		`, jobID, rawRecordingID, nowStr, nowStr); err != nil {
			return fmt.Errorf("insert reslice job for raw recording %s: %w", rawRecordingID, err)
		}

		out.DeletedSessionIDs = delRes.DeletedSessionIDs
		out.UnfoldedSessionIDs = delRes.UnfoldedSessionIDs
		for jid := range cancelledSet {
			out.CancelledJobIDs = append(out.CancelledJobIDs, jid)
		}
		slices.Sort(out.CancelledJobIDs)
		for _, jid := range out.CancelledJobIDs {
			if tok := cancelledLeaseByID[jid]; tok != "" {
				out.CancelledLeases = append(out.CancelledLeases, CancelledJobLease{
					JobID:      jid,
					LeaseToken: tok,
				})
			}
		}
		out.SliceJob = Job{
			ID:             jobID,
			RawRecordingID: rawRecordingID,
			JobType:        "slice",
			Status:         "queued",
			Stage:          "queued",
			Attempts:       0,
			MaxAttempts:    3,
			CreatedAt:      nowStr,
			UpdatedAt:      nowStr,
		}
		return nil
	})
	if err != nil {
		return ResliceRawRecordingResult{}, err
	}
	return out, nil
}
