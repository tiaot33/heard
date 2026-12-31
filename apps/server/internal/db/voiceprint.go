package db

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/tiaot33/heard/apps/server/internal/dedup"
)

const (
	SelfSpeakerLabel = "[我]"
	SelfDisplayName  = "我"
)

type Speaker struct {
	ID          string
	DisplayName string
	IsSelf      bool
	Notes       string
	CreatedAt   string
	UpdatedAt   string
}

type SpeakerEmbedding struct {
	ID               string
	SpeakerID        string
	DisplayName      string
	IsSelf           bool
	SessionID        string
	SessionTitle     string
	SessionStartedAt string
	SpeakerLabel     string
	SourceType       string
	ModelID          string
	Dim              int
	VectorBlob       []byte
	SpeechMs         int64
	QualityScore     float64
	Verified         bool
	SampleStartMs    int64
	SampleEndMs      int64
	CreatedAt        string
}

type VoiceprintCounts struct {
	VerifiedEmbeddings      int
	UnmatchedEmbeddings     int
	PendingBackfillSessions int
	ActiveJobs              int
	FailedJobs              int
}

func EnsureSelfSpeakerTx(ctx context.Context, tx *sql.Tx, nowStr string) (Speaker, error) {
	var (
		spk       Speaker
		isSelfInt int
	)
	err := tx.QueryRowContext(ctx, `
		SELECT id, display_name, is_self, notes, created_at, updated_at
		FROM speakers
		WHERE is_self = 1
		ORDER BY created_at ASC, id ASC
		LIMIT 1
	`).Scan(&spk.ID, &spk.DisplayName, &isSelfInt, &spk.Notes, &spk.CreatedAt, &spk.UpdatedAt)
	if err == nil {
		spk.IsSelf = isSelfInt != 0
		if strings.TrimSpace(spk.DisplayName) == "" {
			spk.DisplayName = SelfDisplayName
		}
		return spk, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Speaker{}, fmt.Errorf("query canonical self speaker: %w", err)
	}

	if strings.TrimSpace(nowStr) == "" {
		nowStr = FormatTimestamp(time.Now().UTC())
	}
	spk = Speaker{
		ID:          uuid.NewV7().String(),
		DisplayName: SelfDisplayName,
		IsSelf:      true,
		Notes:       "",
		CreatedAt:   nowStr,
		UpdatedAt:   nowStr,
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
		VALUES (?, ?, 1, '', ?, ?)
	`, spk.ID, spk.DisplayName, spk.CreatedAt, spk.UpdatedAt); err != nil {
		return Speaker{}, fmt.Errorf("insert canonical self speaker: %w", err)
	}
	return spk, nil
}

func EnqueueVoiceprintJobTx(ctx context.Context, tx *sql.Tx, sessionID, assetID, stage, nowStr string) (string, bool, error) {
	sessionID = strings.TrimSpace(sessionID)
	assetID = strings.TrimSpace(assetID)
	if sessionID == "" {
		return "", false, nil
	}
	var hasActive bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM jobs
			WHERE session_id = ?
			  AND job_type = 'voiceprint'
			  AND status IN ('queued', 'processing')
		)
	`, sessionID).Scan(&hasActive); err != nil {
		return "", false, fmt.Errorf("check active voiceprint job for %s: %w", sessionID, err)
	}
	if hasActive {
		return "", false, nil
	}

	if assetID == "" {
		var primaryAsset sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT primary_asset_id FROM sessions WHERE id = ?`, sessionID).Scan(&primaryAsset); err == nil && primaryAsset.Valid {
			assetID = strings.TrimSpace(primaryAsset.String)
		}
	}
	if assetID == "" {
		var fallbackAsset string
		err := tx.QueryRowContext(ctx, `
			SELECT id FROM audio_assets
			WHERE session_id = ?
			ORDER BY CASE WHEN role = 'primary' THEN 0 ELSE 1 END, chunk_index ASC, id ASC
			LIMIT 1
		`, sessionID).Scan(&fallbackAsset)
		if err == nil {
			assetID = strings.TrimSpace(fallbackAsset)
		}
	}
	if assetID == "" {
		return "", false, nil
	}

	if strings.TrimSpace(nowStr) == "" {
		nowStr = FormatTimestamp(time.Now().UTC())
	}
	stage = cmp.Or(strings.TrimSpace(stage), "queued")
	jobID := uuid.NewV7().String()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO jobs (
			id, session_id, asset_id, raw_recording_id, job_type, status, stage,
			attempts, max_attempts, created_at, updated_at
		) VALUES (?, ?, ?, NULL, 'voiceprint', 'queued', ?, 0, 3, ?, ?)
	`, jobID, sessionID, assetID, stage, nowStr, nowStr); err != nil {
		return "", false, fmt.Errorf("enqueue voiceprint job for session %s: %w", sessionID, err)
	}
	return jobID, true, nil
}

func (s *Store) EnqueueVoiceprintJob(ctx context.Context, sessionID, assetID, stage string, now time.Time) (string, bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now)
	var (
		jobID   string
		created bool
	)
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		jobID, created, err = EnqueueVoiceprintJobTx(ctx, tx, sessionID, assetID, stage, nowStr)
		return err
	})
	return jobID, created, err
}

type VoiceprintCommitFunc func(tx *sql.Tx, sess Session, nowStr string) (doneStage string, requeueStage string, err error)

func hashVoiceprintSegment(h io.Writer, id int64, assetID string, seq int, speakerLabel, channel string, startMs, endMs int64, wordsJSON string) {
	fmt.Fprintf(h, "%d\x00%s\x00%d\x00%s\x00%s\x00%d\x00%d\x00%s\n",
		id, assetID, seq, speakerLabel, channel, startMs, endMs, wordsJSON)
}

// ComputeVoiceprintTranscriptHashFromSegments hashes only the structural fields
// of active transcript_segments (id, asset_id, seq, speaker_label, channel,
// start_ms, end_ms, words_json) — intentionally excluding corrected_text and
// correction_done so pure typo fixes never interrupt in-flight voiceprint jobs.
func ComputeVoiceprintTranscriptHashFromSegments(segments []TranscriptSegment) string {
	h := sha256.New()
	for _, seg := range segments {
		hashVoiceprintSegment(h, seg.ID, seg.AssetID, seg.Seq, seg.SpeakerLabel, seg.Channel, seg.StartMs, seg.EndMs, seg.WordsJSON)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func ComputeVoiceprintTranscriptHashTx(ctx context.Context, tx *sql.Tx, sessionID string) (string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, asset_id, seq, speaker_label, channel, start_ms, end_ms, COALESCE(words_json, '')
		FROM transcript_segments
		WHERE session_id = ?
		ORDER BY seq ASC, id ASC
	`, sessionID)
	if err != nil {
		return "", fmt.Errorf("query transcript segments for voiceprint hash (%s): %w", sessionID, err)
	}
	defer rows.Close()

	h := sha256.New()
	for rows.Next() {
		var (
			id           int64
			assetID      string
			seq          int
			speakerLabel string
			channel      string
			startMs      int64
			endMs        int64
			wordsJSON    string
		)
		if err := rows.Scan(&id, &assetID, &seq, &speakerLabel, &channel, &startMs, &endMs, &wordsJSON); err != nil {
			return "", fmt.Errorf("scan transcript segment for voiceprint hash: %w", err)
		}
		hashVoiceprintSegment(h, id, assetID, seq, speakerLabel, channel, startMs, endMs, wordsJSON)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate transcript segments for voiceprint hash: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *Store) VoiceprintTranscriptHash(ctx context.Context, sessionID string) (string, error) {
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", fmt.Errorf("begin read tx for voiceprint transcript hash: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return ComputeVoiceprintTranscriptHashTx(ctx, tx, sessionID)
}

func (s *Store) CommitVoiceprintJob(ctx context.Context, jobID, leaseToken string, now time.Time, fn VoiceprintCommitFunc) error {
	return s.CommitVoiceprintJobWithSnapshot(ctx, jobID, leaseToken, "", now, fn)
}

// CommitVoiceprintJobWithSnapshot commits a voiceprint job atomically while
// verifying that the active transcript's structural hash still matches
// expectedTranscriptHash (when non-empty). If the structure changed while
// extraction was in flight, fn (including RecordVoiceprintAttemptTx) is skipped
// and the job settles cleanly as status='done', stage='stale_transcript'.
func (s *Store) CommitVoiceprintJobWithSnapshot(
	ctx context.Context,
	jobID, leaseToken, expectedTranscriptHash string,
	now time.Time,
	fn VoiceprintCommitFunc,
) error {
	enteredAt := time.Now()
	nowUTC := now.UTC()
	expectedTranscriptHash = strings.TrimSpace(expectedTranscriptHash)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		curNow := txNow(nowUTC, enteredAt)
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, curNow)
		if err != nil {
			return err
		}
		if owned.jobType != "voiceprint" {
			return ErrLeaseLost
		}
		nowStr := FormatTimestamp(curNow)

		var (
			sess                Session
			clientID            sql.NullString
			primaryAssetID      sql.NullString
			dedupDismissedInt   int
			selfParticipatedInt int
		)
		err = tx.QueryRowContext(ctx, `
			SELECT id, session_client_id, title, kind, source_recording_id, source_type, source_app, device_name,
			       started_at, ended_at, duration_ms, primary_asset_id, status, summary, key_conclusions_json,
			       tags_json, stats_json, duplicate_of_session_id, dedup_dismissed, self_participated, created_at, updated_at
			FROM sessions
			WHERE id = ?
		`, owned.sessionID).Scan(
			&sess.ID, &clientID, &sess.Title, &sess.Kind, &sess.SourceRecordingID, &sess.SourceType, &sess.SourceApp, &sess.DeviceName,
			&sess.StartedAt, &sess.EndedAt, &sess.DurationMs, &primaryAssetID, &sess.Status, &sess.Summary, &sess.KeyConclusionsJSON,
			&sess.TagsJSON, &sess.StatsJSON, &sess.DuplicateOfSessionID, &dedupDismissedInt, &selfParticipatedInt, &sess.CreatedAt, &sess.UpdatedAt,
		)
		var (
			doneStage    = "done"
			requeueStage = ""
		)
		if errors.Is(err, sql.ErrNoRows) {
			doneStage = "skipped_deleted"
		} else if err != nil {
			return fmt.Errorf("reload session %s inside voiceprint commit: %w", owned.sessionID, err)
		} else {
			if clientID.Valid {
				sess.SessionClientID = clientID.String
			}
			if primaryAssetID.Valid {
				sess.PrimaryAssetID = primaryAssetID.String
			}
			sess.DedupDismissed = dedupDismissedInt != 0
			sess.SelfParticipated = selfParticipatedInt != 0

			stale := false
			if expectedTranscriptHash != "" {
				curHash, hashErr := ComputeVoiceprintTranscriptHashTx(ctx, tx, sess.ID)
				if hashErr != nil {
					return hashErr
				}
				if curHash != expectedTranscriptHash {
					stale = true
					doneStage = "stale_transcript"
					requeueStage = ""
				}
			}
			if !stale && fn != nil {
				doneStage, requeueStage, err = fn(tx, sess, nowStr)
				if err != nil {
					return err
				}
			}
		}

		doneStage = cmp.Or(strings.TrimSpace(doneStage), "done")
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'done',
			    stage = ?,
			    lease_until = NULL,
			    lease_token = '',
			    last_error = '',
			    updated_at = ?
			WHERE id = ? AND status = 'processing' AND lease_token = ?
		`, doneStage, nowStr, jobID, leaseToken)
		if err != nil {
			return fmt.Errorf("complete voiceprint job %s: %w", jobID, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		if strings.TrimSpace(requeueStage) != "" && sess.ID != "" {
			if _, _, err := EnqueueVoiceprintJobTx(ctx, tx, sess.ID, sess.PrimaryAssetID, requeueStage, nowStr); err != nil {
				return err
			}
		}
		return nil
	})
}

// ResetSessionVoiceprintOptions controls voiceprint re-enqueue behavior after
// a structural transcript change (audio ops refinement, manual split/relabel,
// or raw transcript restore).
type ResetSessionVoiceprintOptions struct {
	EnqueueNew bool
}

// ResetSessionVoiceprintResult summarizes the voiceprint cleanup and re-enqueue
// actions performed inside a structural-change transaction.
type ResetSessionVoiceprintResult struct {
	CancelledLeases       []CancelledJobLease
	SupersededJobs        int
	DetachedVerifiedCount int
	EnqueuedJobID         string
	Enqueued              bool
}

// SupersedeActiveVoiceprintJobsTx settles any queued or processing voiceprint
// jobs for sessionID as status='done', stage='superseded' (strictly conforming
// to schema.go CHECK constraints), releases idx_jobs_active_voiceprint_session,
// and returns in-flight leases for the caller to cancel via CancelJobLeases.
func SupersedeActiveVoiceprintJobsTx(ctx context.Context, tx *sql.Tx, sessionID, nowStr string) ([]CancelledJobLease, int, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, 0, nil
	}
	if strings.TrimSpace(nowStr) == "" {
		nowStr = FormatTimestamp(time.Now().UTC())
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, status, COALESCE(lease_token, '')
		FROM jobs
		WHERE session_id = ?
		  AND job_type = 'voiceprint'
		  AND status IN ('queued', 'processing')
	`, sessionID)
	if err != nil {
		return nil, 0, fmt.Errorf("query active voiceprint jobs for %s: %w", sessionID, err)
	}
	type activeVPJob struct {
		id         string
		status     string
		leaseToken string
	}
	var active []activeVPJob
	for rows.Next() {
		var j activeVPJob
		if err := rows.Scan(&j.id, &j.status, &j.leaseToken); err != nil {
			_ = rows.Close()
			return nil, 0, fmt.Errorf("scan active voiceprint job for %s: %w", sessionID, err)
		}
		active = append(active, j)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, 0, fmt.Errorf("iterate active voiceprint jobs for %s: %w", sessionID, err)
	}
	if err := rows.Close(); err != nil {
		return nil, 0, fmt.Errorf("close active voiceprint jobs for %s: %w", sessionID, err)
	}

	var (
		cancelled []CancelledJobLease
		count     int
	)
	for _, j := range active {
		if j.status == "processing" && strings.TrimSpace(j.leaseToken) != "" {
			if err := settleSupersededJobTx(ctx, tx, j.id, j.leaseToken, nowStr); err != nil {
				return nil, 0, err
			}
			cancelled = append(cancelled, CancelledJobLease{
				JobID:      j.id,
				LeaseToken: j.leaseToken,
			})
			count++
			continue
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'done',
			    stage = 'superseded',
			    lease_until = NULL,
			    lease_token = '',
			    last_error = '',
			    updated_at = ?
			WHERE id = ? AND status IN ('queued', 'processing')
		`, nowStr, j.id)
		if err != nil {
			return nil, 0, fmt.Errorf("supersede queued voiceprint job %s: %w", j.id, err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			count++
		}
	}
	return cancelled, count, nil
}

// ClearUnconfirmedVoiceprintStateTx clears unconfirmed automatic voiceprint
// speaker bindings (resolution_source='voiceprint' AND confirmed_at='') and
// deletes pending voiceprint/hybrid rename drafts for sessionID.
func ClearUnconfirmedVoiceprintStateTx(ctx context.Context, tx *sql.Tx, sessionID, nowStr string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	if strings.TrimSpace(nowStr) == "" {
		nowStr = FormatTimestamp(time.Now().UTC())
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE session_speakers
		SET speaker_id = NULL,
		    display_name = '',
		    resolution_source = '',
		    confidence = 0,
		    updated_at = ?
		WHERE session_id = ?
		  AND resolution_source = 'voiceprint'
		  AND confirmed_at = ''
	`, nowStr, sessionID); err != nil {
		return fmt.Errorf("clear unconfirmed voiceprint bindings for %s: %w", sessionID, err)
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM edit_drafts
		WHERE session_id = ?
		  AND edit_type = 'rename_speaker'
		  AND status = 'pending_review'
		  AND source IN ('voiceprint', 'hybrid')
	`, sessionID); err != nil {
		return fmt.Errorf("delete pending voiceprint rename drafts for %s: %w", sessionID, err)
	}
	return nil
}

// ClearUnconfirmedVoiceprintState clears stale unconfirmed voiceprint bindings
// and pending voiceprint/hybrid drafts in a standalone transaction (used before
// pre-summarize matching, chunking, and summarizing after structural refinement).
func (s *Store) ClearUnconfirmedVoiceprintState(ctx context.Context, sessionID string, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now.UTC())
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return ClearUnconfirmedVoiceprintStateTx(ctx, tx, sessionID, nowStr)
	})
}

// DetachZeroTurnVerifiedEmbeddingsTx preserves verified=1 voiceprint gallery
// prototypes whose speaker_label no longer has any active transcript segments
// in sessionID by detaching session_id = NULL instead of deleting them.
func DetachZeroTurnVerifiedEmbeddingsTx(ctx context.Context, tx *sql.Tx, sessionID string) (int, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return 0, nil
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE speaker_embeddings
		SET session_id = NULL,
		    sample_start_ms = 0,
		    sample_end_ms = 0
		WHERE session_id = ?
		  AND verified = 1
		  AND NOT EXISTS (
		      SELECT 1 FROM transcript_segments ts
		      WHERE ts.session_id = speaker_embeddings.session_id
		        AND ts.speaker_label = speaker_embeddings.speaker_label
		  )
	`, sessionID)
	if err != nil {
		return 0, fmt.Errorf("detach zero-turn verified embeddings for %s: %w", sessionID, err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ResetSessionVoiceprintAfterStructuralChangeTx atomically supersedes active
// voiceprint jobs, deletes verified=0 embeddings, clears voiceprint_attempts,
// clears unconfirmed voiceprint bindings and pending voiceprint/hybrid drafts,
// detaches zero-turn verified=1 gallery samples, and optionally enqueues a
// fresh voiceprint job when the session is done and not media_or_noise.
// Designed for reuse by audio ops rerun_correct (#120) and manual structural
// edits / raw transcript restore (#121).
func ResetSessionVoiceprintAfterStructuralChangeTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID, nowStr string,
	opts ResetSessionVoiceprintOptions,
) (ResetSessionVoiceprintResult, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ResetSessionVoiceprintResult{}, nil
	}
	if strings.TrimSpace(nowStr) == "" {
		nowStr = FormatTimestamp(time.Now().UTC())
	}

	var out ResetSessionVoiceprintResult
	leases, superseded, err := SupersedeActiveVoiceprintJobsTx(ctx, tx, sessionID, nowStr)
	if err != nil {
		return ResetSessionVoiceprintResult{}, err
	}
	out.CancelledLeases = leases
	out.SupersededJobs = superseded

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM speaker_embeddings
		WHERE session_id = ? AND verified = 0
	`, sessionID); err != nil {
		return ResetSessionVoiceprintResult{}, fmt.Errorf("delete unverified speaker embeddings for %s: %w", sessionID, err)
	}
	if err := ClearVoiceprintAttemptsTx(ctx, tx, sessionID); err != nil {
		return ResetSessionVoiceprintResult{}, err
	}
	if err := ClearUnconfirmedVoiceprintStateTx(ctx, tx, sessionID, nowStr); err != nil {
		return ResetSessionVoiceprintResult{}, err
	}
	detached, err := DetachZeroTurnVerifiedEmbeddingsTx(ctx, tx, sessionID)
	if err != nil {
		return ResetSessionVoiceprintResult{}, err
	}
	out.DetachedVerifiedCount = detached

	if opts.EnqueueNew {
		jobID, enqueued, err := enqueueEligibleVoiceprintForSessionTx(ctx, tx, sessionID, nowStr)
		if err != nil {
			return ResetSessionVoiceprintResult{}, err
		}
		out.EnqueuedJobID = jobID
		out.Enqueued = enqueued
	}
	return out, nil
}

// ReenqueueActiveVoiceprintAfterIDChurnTx supersedes any active (queued or
// processing) voiceprint job whose snapshot hash was invalidated by row-ID
// re-insertion during a text-only restore, and optionally enqueues a fresh
// replacement job without clearing existing embeddings or attempts.
// When no active voiceprint job exists, this is a no-op.
func ReenqueueActiveVoiceprintAfterIDChurnTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID, nowStr string,
	enqueueNew bool,
) (ResetSessionVoiceprintResult, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ResetSessionVoiceprintResult{}, nil
	}
	if strings.TrimSpace(nowStr) == "" {
		nowStr = FormatTimestamp(time.Now().UTC())
	}
	leases, superseded, err := SupersedeActiveVoiceprintJobsTx(ctx, tx, sessionID, nowStr)
	if err != nil {
		return ResetSessionVoiceprintResult{}, err
	}
	out := ResetSessionVoiceprintResult{
		CancelledLeases: leases,
		SupersededJobs:  superseded,
	}
	if superseded > 0 && enqueueNew {
		jobID, enqueued, err := enqueueEligibleVoiceprintForSessionTx(ctx, tx, sessionID, nowStr)
		if err != nil {
			return ResetSessionVoiceprintResult{}, err
		}
		out.EnqueuedJobID = jobID
		out.Enqueued = enqueued
	}
	return out, nil
}

func enqueueEligibleVoiceprintForSessionTx(ctx context.Context, tx *sql.Tx, sessionID, nowStr string) (string, bool, error) {
	var (
		status               string
		kind                 string
		primaryAssetID       sql.NullString
		duplicateOfSessionID string
	)
	err := tx.QueryRowContext(ctx, `
		SELECT status, kind, primary_asset_id, duplicate_of_session_id
		FROM sessions
		WHERE id = ?
	`, sessionID).Scan(&status, &kind, &primaryAssetID, &duplicateOfSessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("load session %s for voiceprint re-enqueue: %w", sessionID, err)
	}
	if status != "done" || kind == SessionKindMediaOrNoise {
		return "", false, nil
	}
	stage := "queued"
	if strings.TrimSpace(duplicateOfSessionID) != "" {
		stage = "cold_start_self"
	}
	return EnqueueVoiceprintJobTx(ctx, tx, sessionID, strings.TrimSpace(primaryAssetID.String), stage, nowStr)
}

// ResetSessionVoiceprintAfterStructuralChange executes
// ResetSessionVoiceprintAfterStructuralChangeTx inside a WriteTx.
func (s *Store) ResetSessionVoiceprintAfterStructuralChange(
	ctx context.Context,
	sessionID string,
	now time.Time,
	opts ResetSessionVoiceprintOptions,
) (ResetSessionVoiceprintResult, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now.UTC())
	var out ResetSessionVoiceprintResult
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = ResetSessionVoiceprintAfterStructuralChangeTx(ctx, tx, sessionID, nowStr, opts)
		return err
	})
	return out, err
}

func HasVerifiedEmbeddingTx(ctx context.Context, tx *sql.Tx, sessionID, speakerLabel, modelID string) (bool, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM speaker_embeddings
			WHERE session_id = ? AND speaker_label = ? AND model_id = ? AND verified = 1
		)
	`, sessionID, speakerLabel, modelID).Scan(&exists); err != nil {
		return false, fmt.Errorf("check verified embedding (%s/%s/%s): %w", sessionID, speakerLabel, modelID, err)
	}
	return exists, nil
}

func IsVoiceprintRevokedTx(ctx context.Context, tx *sql.Tx, sessionID, speakerLabel, modelID string) (bool, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM voiceprint_revocations
			WHERE session_id = ? AND speaker_label = ? AND model_id = ?
		)
	`, sessionID, speakerLabel, modelID).Scan(&exists); err != nil {
		return false, fmt.Errorf("check voiceprint revocation (%s/%s/%s): %w", sessionID, speakerLabel, modelID, err)
	}
	return exists, nil
}

func RecordVoiceprintRevocationTx(ctx context.Context, tx *sql.Tx, sessionID, speakerLabel, modelID, nowStr string) error {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(speakerLabel) == "" || strings.TrimSpace(modelID) == "" {
		return nil
	}
	if strings.TrimSpace(nowStr) == "" {
		nowStr = FormatTimestamp(time.Now().UTC())
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO voiceprint_revocations (session_id, speaker_label, model_id, created_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (session_id, speaker_label, model_id) DO UPDATE SET created_at = excluded.created_at
	`, sessionID, speakerLabel, modelID, nowStr); err != nil {
		return fmt.Errorf("record voiceprint revocation (%s/%s/%s): %w", sessionID, speakerLabel, modelID, err)
	}
	return nil
}

func ClearVoiceprintRevocationTx(ctx context.Context, tx *sql.Tx, sessionID, speakerLabel, modelID string) error {
	if strings.TrimSpace(modelID) == "" {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM voiceprint_revocations
			WHERE session_id = ? AND speaker_label = ?
		`, sessionID, speakerLabel); err != nil {
			return fmt.Errorf("clear voiceprint revocations (%s/%s): %w", sessionID, speakerLabel, err)
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM voiceprint_revocations
		WHERE session_id = ? AND speaker_label = ? AND model_id = ?
	`, sessionID, speakerLabel, modelID); err != nil {
		return fmt.Errorf("clear voiceprint revocation (%s/%s/%s): %w", sessionID, speakerLabel, modelID, err)
	}
	return nil
}

func RecordVoiceprintAttemptTx(ctx context.Context, tx *sql.Tx, sessionID, modelID, stage, nowStr string) error {
	sessionID = strings.TrimSpace(sessionID)
	modelID = strings.TrimSpace(modelID)
	if sessionID == "" || modelID == "" {
		return nil
	}
	if strings.TrimSpace(nowStr) == "" {
		nowStr = FormatTimestamp(time.Now().UTC())
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO voiceprint_attempts (session_id, model_id, stage, attempted_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (session_id, model_id) DO UPDATE SET
			stage = excluded.stage,
			attempted_at = excluded.attempted_at
	`, sessionID, modelID, strings.TrimSpace(stage), nowStr); err != nil {
		return fmt.Errorf("record voiceprint attempt (%s/%s): %w", sessionID, modelID, err)
	}
	return nil
}

func ClearVoiceprintAttemptsTx(ctx context.Context, tx *sql.Tx, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM voiceprint_attempts WHERE session_id = ?`, sessionID); err != nil {
		return fmt.Errorf("clear voiceprint attempts (%s): %w", sessionID, err)
	}
	return nil
}

func (s *Store) CompleteVoiceprintJob(ctx context.Context, jobID, leaseToken, stage string, now time.Time) error {
	return s.CommitVoiceprintJob(ctx, jobID, leaseToken, now, func(_ *sql.Tx, _ Session, _ string) (string, string, error) {
		return stage, "", nil
	})
}

func UpsertSpeakerEmbeddingTx(ctx context.Context, tx *sql.Tx, emb SpeakerEmbedding, maxPerSpeaker int) error {
	if strings.TrimSpace(emb.ID) == "" {
		emb.ID = uuid.NewV7().String()
	}
	if strings.TrimSpace(emb.CreatedAt) == "" {
		emb.CreatedAt = FormatTimestamp(time.Now().UTC())
	}
	var spkID any
	if strings.TrimSpace(emb.SpeakerID) != "" {
		spkID = strings.TrimSpace(emb.SpeakerID)
	}
	verifiedInt := 0
	if emb.Verified {
		verifiedInt = 1
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO speaker_embeddings (
			id, speaker_id, session_id, speaker_label, source_type, model_id,
			dim, vector_blob, speech_ms, quality_score, verified,
			sample_start_ms, sample_end_ms, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (session_id, speaker_label, model_id) DO UPDATE SET
			speaker_id = excluded.speaker_id,
			source_type = excluded.source_type,
			dim = excluded.dim,
			vector_blob = excluded.vector_blob,
			speech_ms = excluded.speech_ms,
			quality_score = excluded.quality_score,
			verified = excluded.verified,
			sample_start_ms = excluded.sample_start_ms,
			sample_end_ms = excluded.sample_end_ms,
			created_at = excluded.created_at
		WHERE speaker_embeddings.verified = 0
	`,
		emb.ID, spkID, emb.SessionID, emb.SpeakerLabel, emb.SourceType, emb.ModelID,
		emb.Dim, emb.VectorBlob, emb.SpeechMs, emb.QualityScore, verifiedInt,
		emb.SampleStartMs, emb.SampleEndMs, emb.CreatedAt,
	); err != nil {
		return fmt.Errorf("upsert speaker embedding (%s/%s/%s): %w", emb.SessionID, emb.SpeakerLabel, emb.ModelID, err)
	}

	if emb.Verified && emb.SpeakerID != "" && maxPerSpeaker > 0 {
		var keepID string
		_ = tx.QueryRowContext(ctx, `
			SELECT id FROM speaker_embeddings
			WHERE session_id = ? AND speaker_label = ? AND model_id = ?
		`, emb.SessionID, emb.SpeakerLabel, emb.ModelID).Scan(&keepID)
		if err := PruneSpeakerEmbeddingsTx(ctx, tx, emb.SpeakerID, emb.ModelID, maxPerSpeaker, keepID); err != nil {
			return err
		}
	}
	return nil
}

func PruneSpeakerEmbeddingsTx(ctx context.Context, tx *sql.Tx, speakerID, modelID string, maxPerSpeaker int, keepID string) error {
	if strings.TrimSpace(speakerID) == "" || strings.TrimSpace(modelID) == "" || maxPerSpeaker <= 0 {
		return nil
	}
	type rowItem struct {
		id         string
		sourceType string
		quality    float64
		createdAt  string
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, source_type, quality_score, created_at
		FROM speaker_embeddings
		WHERE speaker_id = ? AND model_id = ? AND verified = 1
	`, speakerID, modelID)
	if err != nil {
		return fmt.Errorf("query verified embeddings for prune: %w", err)
	}
	var items []rowItem
	for rows.Next() {
		var it rowItem
		if err := rows.Scan(&it.id, &it.sourceType, &it.quality, &it.createdAt); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan verified embedding for prune: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate verified embeddings for prune: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close verified embeddings for prune: %w", err)
	}

	if len(items) <= maxPerSpeaker {
		return nil
	}

	bySource := make(map[string][]rowItem)
	for _, it := range items {
		bySource[it.sourceType] = append(bySource[it.sourceType], it)
	}
	for st, list := range bySource {
		slices.SortFunc(list, func(a, b rowItem) int {
			if c := cmp.Compare(a.quality, b.quality); c != 0 {
				return c
			}
			if c := cmp.Compare(a.createdAt, b.createdAt); c != 0 {
				return c
			}
			return cmp.Compare(a.id, b.id)
		})
		bySource[st] = list
	}

	toDelete := len(items) - maxPerSpeaker
	var deleteIDs []string
	for toDelete > 0 {
		var (
			victimSource string
			victimIdx    = -1
			bestCount    = -1
			bestQuality  = 2.0
		)
		for st, list := range bySource {
			idx := -1
			for i, it := range list {
				if it.id != keepID {
					idx = i
					break
				}
			}
			if idx < 0 {
				continue
			}
			if len(list) > bestCount || (len(list) == bestCount && list[idx].quality < bestQuality) {
				bestCount = len(list)
				bestQuality = list[idx].quality
				victimSource = st
				victimIdx = idx
			}
		}
		if victimIdx < 0 {
			break
		}
		list := bySource[victimSource]
		deleteIDs = append(deleteIDs, list[victimIdx].id)
		bySource[victimSource] = append(list[:victimIdx], list[victimIdx+1:]...)
		toDelete--
	}

	for _, id := range deleteIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM speaker_embeddings WHERE id = ?`, id); err != nil {
			return fmt.Errorf("prune speaker embedding %s: %w", id, err)
		}
	}
	return nil
}

func DemoteConflictingSpeakerEmbeddingsTx(ctx context.Context, tx *sql.Tx, sessionID, speakerLabel, newSpeakerID string) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE speaker_embeddings
		SET speaker_id = NULL, verified = 0
		WHERE session_id = ? AND speaker_label = ? AND speaker_id IS NOT NULL AND speaker_id != ?
	`, sessionID, speakerLabel, newSpeakerID); err != nil {
		return fmt.Errorf("demote conflicting speaker embeddings (%s/%s): %w", sessionID, speakerLabel, err)
	}
	return nil
}

func PromoteSpeakerEmbeddingTx(ctx context.Context, tx *sql.Tx, sessionID, speakerLabel, speakerID, modelID string, maxPerSpeaker int) ([]string, error) {
	modelID = strings.TrimSpace(modelID)
	if err := ClearVoiceprintRevocationTx(ctx, tx, sessionID, speakerLabel, modelID); err != nil {
		return nil, err
	}

	var (
		rows *sql.Rows
		err  error
	)
	if modelID != "" {
		rows, err = tx.QueryContext(ctx, `
			SELECT id, model_id
			FROM speaker_embeddings
			WHERE session_id = ? AND speaker_label = ? AND model_id = ?
		`, sessionID, speakerLabel, modelID)
	} else {
		rows, err = tx.QueryContext(ctx, `
			SELECT id, model_id
			FROM speaker_embeddings
			WHERE session_id = ? AND speaker_label = ?
		`, sessionID, speakerLabel)
	}
	if err != nil {
		return nil, fmt.Errorf("query speaker embeddings to promote: %w", err)
	}
	type embRef struct {
		id      string
		modelID string
	}
	var refs []embRef
	for rows.Next() {
		var r embRef
		if err := rows.Scan(&r.id, &r.modelID); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan speaker embedding to promote: %w", err)
		}
		refs = append(refs, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate speaker embeddings to promote: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close speaker embeddings to promote: %w", err)
	}
	if len(refs) == 0 {
		return nil, nil
	}

	models := make([]string, 0, len(refs))
	for _, r := range refs {
		if _, err := tx.ExecContext(ctx, `
			UPDATE speaker_embeddings
			SET speaker_id = ?, verified = 1
			WHERE id = ?
		`, speakerID, r.id); err != nil {
			return nil, fmt.Errorf("promote speaker embedding %s: %w", r.id, err)
		}
		if maxPerSpeaker > 0 {
			if err := PruneSpeakerEmbeddingsTx(ctx, tx, speakerID, r.modelID, maxPerSpeaker, r.id); err != nil {
				return nil, err
			}
		}
		if !slices.Contains(models, r.modelID) {
			models = append(models, r.modelID)
		}
	}
	return models, nil
}

func ListVerifiedEmbeddingsTx(ctx context.Context, tx *sql.Tx, modelID string) ([]SpeakerEmbedding, error) {
	return queryVerifiedEmbeddings(ctx, tx, modelID)
}

func (s *Store) ListVerifiedEmbeddings(ctx context.Context, modelID string) ([]SpeakerEmbedding, error) {
	return queryVerifiedEmbeddings(ctx, s.reader, modelID)
}

type queryContexter interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func queryVerifiedEmbeddings(ctx context.Context, q queryContexter, modelID string) ([]SpeakerEmbedding, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT e.id, e.speaker_id, spk.display_name, spk.is_self,
		       COALESCE(e.session_id, ''), e.speaker_label, e.source_type, e.model_id,
		       e.dim, e.vector_blob, e.speech_ms, e.quality_score,
		       e.sample_start_ms, e.sample_end_ms, e.created_at
		FROM speaker_embeddings e
		JOIN speakers spk ON spk.id = e.speaker_id
		WHERE e.model_id = ? AND e.verified = 1 AND e.speaker_id IS NOT NULL
		ORDER BY e.speaker_id ASC, e.quality_score DESC, e.created_at DESC
	`, modelID)
	if err != nil {
		return nil, fmt.Errorf("list verified embeddings for model %q: %w", modelID, err)
	}
	defer rows.Close()

	var out []SpeakerEmbedding
	for rows.Next() {
		var (
			e         SpeakerEmbedding
			isSelfInt int
		)
		if err := rows.Scan(
			&e.ID, &e.SpeakerID, &e.DisplayName, &isSelfInt,
			&e.SessionID, &e.SpeakerLabel, &e.SourceType, &e.ModelID,
			&e.Dim, &e.VectorBlob, &e.SpeechMs, &e.QualityScore,
			&e.SampleStartMs, &e.SampleEndMs, &e.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan verified embedding: %w", err)
		}
		e.IsSelf = isSelfInt != 0
		e.Verified = true
		out = append(out, e)
	}
	return out, rows.Err()
}

func ListUnmatchedEmbeddingsTx(ctx context.Context, tx *sql.Tx, modelID string) ([]SpeakerEmbedding, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT e.id, e.session_id, s.title, s.started_at, e.speaker_label, e.source_type, e.model_id,
		       e.dim, e.vector_blob, e.speech_ms, e.quality_score,
		       e.sample_start_ms, e.sample_end_ms, e.created_at
		FROM speaker_embeddings e
		JOIN sessions s ON s.id = e.session_id
		WHERE e.model_id = ?
		  AND e.verified = 0
		  AND e.speaker_id IS NULL
		  AND s.status = 'done'
		  AND s.kind != ?
		  AND s.duplicate_of_session_id = ''
		ORDER BY e.created_at DESC, e.id DESC
	`, modelID, SessionKindMediaOrNoise)
	if err != nil {
		return nil, fmt.Errorf("list unmatched embeddings for model %q: %w", modelID, err)
	}
	defer rows.Close()

	var out []SpeakerEmbedding
	for rows.Next() {
		var e SpeakerEmbedding
		if err := rows.Scan(
			&e.ID, &e.SessionID, &e.SessionTitle, &e.SessionStartedAt, &e.SpeakerLabel, &e.SourceType, &e.ModelID,
			&e.Dim, &e.VectorBlob, &e.SpeechMs, &e.QualityScore,
			&e.SampleStartMs, &e.SampleEndMs, &e.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan unmatched embedding: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) ListUnmatchedEmbeddingsForClustering(ctx context.Context, modelID string) ([]SpeakerEmbedding, error) {
	if strings.TrimSpace(modelID) == "" {
		return nil, nil
	}
	rows, err := s.reader.QueryContext(ctx, `
		SELECT e.id, e.session_id, s.title, s.started_at, e.speaker_label, e.source_type, e.model_id,
		       e.dim, e.vector_blob, e.speech_ms, e.quality_score,
		       e.sample_start_ms, e.sample_end_ms, e.created_at
		FROM speaker_embeddings e
		JOIN sessions s ON s.id = e.session_id
		LEFT JOIN session_speakers ss
		       ON ss.session_id = e.session_id AND ss.speaker_label = e.speaker_label
		WHERE e.model_id = ?
		  AND e.verified = 0
		  AND e.speaker_id IS NULL
		  AND e.speaker_label != ?
		  AND s.status = 'done'
		  AND s.kind != ?
		  AND s.duplicate_of_session_id = ''
		  AND COALESCE(ss.speaker_id, '') = ''
		  AND COALESCE(ss.confirmed_at, '') = ''
		  AND COALESCE(ss.resolution_source, '') != 'dismissed'
		ORDER BY e.created_at DESC, e.id DESC
	`, modelID, SelfSpeakerLabel, SessionKindMediaOrNoise)
	if err != nil {
		return nil, fmt.Errorf("list unmatched embeddings for clustering (%q): %w", modelID, err)
	}
	defer rows.Close()

	var out []SpeakerEmbedding
	for rows.Next() {
		var e SpeakerEmbedding
		if err := rows.Scan(
			&e.ID, &e.SessionID, &e.SessionTitle, &e.SessionStartedAt, &e.SpeakerLabel, &e.SourceType, &e.ModelID,
			&e.Dim, &e.VectorBlob, &e.SpeechMs, &e.QualityScore,
			&e.SampleStartMs, &e.SampleEndMs, &e.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan unmatched embedding for clustering: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) ListSessionSpeakerSampleSpans(ctx context.Context, sessionID, preferredModelID string) (map[string][2]int64, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT speaker_label, sample_start_ms, sample_end_ms
		FROM speaker_embeddings
		WHERE session_id = ? AND sample_end_ms > sample_start_ms
		ORDER BY CASE WHEN model_id = ? THEN 0 ELSE 1 END, verified DESC, quality_score DESC, created_at DESC, id DESC
	`, sessionID, strings.TrimSpace(preferredModelID))
	if err != nil {
		return nil, fmt.Errorf("list session speaker sample spans (%s): %w", sessionID, err)
	}
	defer rows.Close()

	spans := make(map[string][2]int64)
	for rows.Next() {
		var (
			label          string
			startMs, endMs int64
		)
		if err := rows.Scan(&label, &startMs, &endMs); err != nil {
			return nil, fmt.Errorf("scan session speaker sample span: %w", err)
		}
		if _, exists := spans[label]; !exists && endMs > startMs {
			spans[label] = [2]int64{startMs, endMs}
		}
	}
	return spans, rows.Err()
}

func (s *Store) CountVoiceprintStats(ctx context.Context, modelID string) (VoiceprintCounts, error) {
	var c VoiceprintCounts
	if strings.TrimSpace(modelID) != "" {
		if err := s.reader.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM speaker_embeddings WHERE model_id = ? AND verified = 1 AND speaker_id IS NOT NULL
		`, modelID).Scan(&c.VerifiedEmbeddings); err != nil {
			return VoiceprintCounts{}, fmt.Errorf("count verified embeddings: %w", err)
		}
		if err := s.reader.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM speaker_embeddings WHERE model_id = ? AND verified = 0 AND speaker_id IS NULL
		`, modelID).Scan(&c.UnmatchedEmbeddings); err != nil {
			return VoiceprintCounts{}, fmt.Errorf("count unmatched embeddings: %w", err)
		}
		if err := s.reader.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM sessions s
			WHERE s.status = 'done'
			  AND s.kind != ?
			  AND COALESCE(s.primary_asset_id, '') != ''
			  AND EXISTS (SELECT 1 FROM transcript_segments ts WHERE ts.session_id = s.id)
			  AND NOT EXISTS (
			      SELECT 1 FROM voiceprint_attempts va
			      WHERE va.session_id = s.id AND va.model_id = ?
			  )
			  AND (
			      (
			          s.duplicate_of_session_id = ''
			          AND NOT EXISTS (
			              SELECT 1 FROM speaker_embeddings e
			              WHERE e.session_id = s.id AND e.model_id = ?
			          )
			          AND EXISTS (
			              SELECT 1 FROM transcript_segments ts
			              WHERE ts.session_id = s.id
			                AND ts.speaker_label != ''
			                AND NOT EXISTS (
			                    SELECT 1 FROM voiceprint_revocations r
			                    WHERE r.session_id = s.id
			                      AND r.speaker_label = ts.speaker_label
			                      AND r.model_id = ?
			                )
			          )
			      )
			      OR (
			          s.duplicate_of_session_id != ''
			          AND EXISTS (
			              SELECT 1 FROM sessions p
			              WHERE p.id = s.duplicate_of_session_id
			                AND p.status = 'done'
			                AND p.kind != ?
			          )
			          AND NOT EXISTS (
			              SELECT 1 FROM voiceprint_revocations r
			              WHERE r.session_id = s.id AND r.model_id = ?
			          )
			          AND NOT EXISTS (
			              SELECT 1 FROM speaker_embeddings e
			              JOIN speakers spk ON spk.id = e.speaker_id
			              WHERE e.session_id = s.id
			                AND e.model_id = ?
			                AND e.verified = 1
			                AND spk.is_self = 1
			          )
			      )
			  )
		`, SessionKindMediaOrNoise, modelID, modelID, modelID, SessionKindMediaOrNoise, modelID, modelID).Scan(&c.PendingBackfillSessions); err != nil {
			return VoiceprintCounts{}, fmt.Errorf("count pending backfill sessions: %w", err)
		}
	}
	if err := s.reader.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM jobs WHERE job_type = 'voiceprint' AND status IN ('queued', 'processing')
	`).Scan(&c.ActiveJobs); err != nil {
		return VoiceprintCounts{}, fmt.Errorf("count active voiceprint jobs: %w", err)
	}
	if err := s.reader.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM jobs WHERE job_type = 'voiceprint' AND status = 'failed'
	`).Scan(&c.FailedJobs); err != nil {
		return VoiceprintCounts{}, fmt.Errorf("count failed voiceprint jobs: %w", err)
	}
	return c, nil
}

func (s *Store) LoadDedupAnalysisInputs(ctx context.Context, extSessionID, specificDualSessionID string) (dedup.SessionInput, []dedup.SessionInput, error) {
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return dedup.SessionInput{}, nil, fmt.Errorf("begin read tx for dedup inputs: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	extMeta, ok, err := loadDedupSessionMetaTx(ctx, tx, extSessionID)
	if err != nil || !ok {
		return dedup.SessionInput{}, nil, err
	}
	extSegs, err := loadDedupSegmentsTx(ctx, tx, extSessionID)
	if err != nil || len(extSegs) == 0 {
		return dedup.SessionInput{}, nil, err
	}
	extIn := dedup.SessionInput{
		SessionID: extMeta.id,
		StartedAt: extMeta.startedAt,
		EndedAt:   extMeta.endedAt,
		Segments:  extSegs,
	}

	var dualMetas []dedupSessionMeta
	if strings.TrimSpace(specificDualSessionID) != "" {
		dm, dmOK, err := loadDedupSessionMetaTx(ctx, tx, specificDualSessionID)
		if err != nil {
			return dedup.SessionInput{}, nil, err
		}
		if dmOK && dm.status == "done" && dm.kind != SessionKindMediaOrNoise {
			dualMetas = append(dualMetas, dm)
		}
	} else {
		if !extMeta.timestampTrusted {
			return extIn, nil, nil
		}
		winStart := FormatTimestamp(extMeta.startedAt.Add(-dedupCandidateMargin))
		winEnd := FormatTimestamp(extMeta.endedAt.Add(dedupCandidateMargin))
		rows, err := tx.QueryContext(ctx, `
			SELECT s.id, s.kind, s.started_at, s.ended_at, s.duration_ms, s.status,
			       s.timestamp_trusted, s.duplicate_of_session_id, s.dedup_dismissed
			FROM sessions s
			WHERE s.id != ?
			  AND s.status = 'done'
			  AND s.timestamp_trusted = 1
			  AND s.kind != ?
			  AND EXISTS (
			      SELECT 1 FROM audio_assets a
			      WHERE a.session_id = s.id AND a.role = 'primary' AND a.channel_layout = 'dual_me_remote'
			  )
			  AND unixepoch(s.ended_at, 'subsec') >= unixepoch(?, 'subsec')
			  AND unixepoch(s.started_at, 'subsec') <= unixepoch(?, 'subsec')
			ORDER BY unixepoch(s.started_at, 'subsec') ASC, s.id ASC
		`, extSessionID, SessionKindMediaOrNoise, winStart, winEnd)
		if err != nil {
			return dedup.SessionInput{}, nil, fmt.Errorf("query overlapping dual sessions: %w", err)
		}
		dualMetas, err = collectDedupSessionMetas(rows)
		if err != nil {
			return dedup.SessionInput{}, nil, err
		}
	}

	dualInputs := make([]dedup.SessionInput, 0, len(dualMetas))
	for _, dm := range dualMetas {
		dSegs, err := loadDedupSegmentsTx(ctx, tx, dm.id)
		if err != nil {
			return dedup.SessionInput{}, nil, err
		}
		if len(dSegs) == 0 {
			continue
		}
		dualInputs = append(dualInputs, dedup.SessionInput{
			SessionID: dm.id,
			StartedAt: dm.startedAt,
			EndedAt:   dm.endedAt,
			Segments:  dSegs,
		})
	}
	return extIn, dualInputs, nil
}
