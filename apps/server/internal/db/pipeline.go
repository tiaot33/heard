package db

import (
	"context"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"time"
)

const leaseTimeLayout = "2006-01-02T15:04:05.000Z"

var ErrLeaseLost = errors.New("job lease lost")

type AudioAsset struct {
	ID               string
	SessionID        string
	SessionClientID  string
	ChunkIndex       int
	IsFinalChunk     bool
	Role             string
	SourceType       string
	SourceApp        string
	DeviceName       string
	ChannelLayout    string
	SampleRateHz     int
	Codec            string
	StartedAt        string
	EndedAt          string
	DurationMs       int64
	SHA256           string
	ByteSize         int64
	StoragePath      string
	OriginalFilename string
	MetaJSON         string
	CreatedAt        string
}

type Session struct {
	ID                 string
	SessionClientID    string
	Title              string
	SourceType         string
	SourceApp          string
	DeviceName         string
	StartedAt          string
	EndedAt            string
	DurationMs         int64
	PrimaryAssetID     string
	Status             string
	Summary            string
	KeyConclusionsJSON string
	ActionItemsJSON    string
	TagsJSON           string
	StatsJSON          string
	CreatedAt          string
	UpdatedAt          string
}

type TranscriptSegment struct {
	ID           int64
	SessionID    string
	Seq          int
	SpeakerLabel string
	Channel      string
	StartMs      int64
	EndMs        int64
	Text         string
	Confidence   float64
	CreatedAt    string
}

type SemanticChunk struct {
	ID                string
	SessionID         string
	ChunkIndex        int
	StartMs           int64
	EndMs             int64
	SpeakerLabelsJSON string
	Text              string
	EmbeddingModel    string
	EmbeddingDim      int
	EmbeddingBlob     []byte
	CreatedAt         string
}

type SessionSpeaker struct {
	SessionID      string
	SpeakerLabel   string
	SpeakerID      string
	DisplayName    string
	TalkDurationMs int64
	TurnCount      int
	TalkRatio      float64
	UpdatedAt      string
}

type EditDraft struct {
	ID          string
	SessionID   string
	EditType    string
	PayloadJSON string
	DiffPreview string
	Reason      string
	Status      string
	CreatedAt   string
	ReviewedAt  string
}

type PipelineCompletion struct {
	JobID              string
	Attempts           int
	SessionID          string
	Chunks             []SemanticChunk
	Speakers           []SessionSpeaker
	Drafts             []EditDraft
	Summary            string
	KeyConclusionsJSON string
	ActionItemsJSON    string
	TagsJSON           string
	StatsJSON          string
	Now                time.Time
}

func FormatTimestamp(t time.Time) string {
	return t.UTC().Format(leaseTimeLayout)
}

func (s *Store) ClaimNextJob(ctx context.Context, now time.Time, leaseTTL time.Duration) (Job, bool, error) {
	nowStr := FormatTimestamp(now)
	leaseUntilStr := FormatTimestamp(now.Add(leaseTTL))

	var (
		job     Job
		claimed bool
	)

	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := failExhaustedExpiredJobs(ctx, tx, nowStr); err != nil {
			return err
		}

		var leaseUntil sql.NullString
		err := tx.QueryRowContext(ctx, `
			SELECT id, session_id, asset_id, job_type, status, stage,
			       attempts, max_attempts, lease_until, last_error, created_at, updated_at
			FROM jobs
			WHERE job_type = 'transcribe'
			  AND (
			      (status = 'queued' AND (lease_until IS NULL OR unixepoch(lease_until, 'subsec') <= unixepoch(?, 'subsec')))
			      OR
			      (status = 'processing' AND lease_until IS NOT NULL AND unixepoch(lease_until, 'subsec') <= unixepoch(?, 'subsec'))
			  )
			ORDER BY created_at ASC, id ASC
			LIMIT 1
		`, nowStr, nowStr).Scan(
			&job.ID, &job.SessionID, &job.AssetID, &job.JobType, &job.Status, &job.Stage,
			&job.Attempts, &job.MaxAttempts, &leaseUntil, &job.LastError, &job.CreatedAt, &job.UpdatedAt,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("select runnable job: %w", err)
		}

		job.Attempts++
		job.Status = "processing"
		job.LeaseUntil = leaseUntilStr
		job.UpdatedAt = nowStr

		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'processing',
			    attempts = ?,
			    lease_until = ?,
			    updated_at = ?
			WHERE id = ?
		`, job.Attempts, leaseUntilStr, nowStr, job.ID)
		if err != nil {
			return fmt.Errorf("claim job %s: %w", job.ID, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET status = 'processing', updated_at = ?
			WHERE id = ? AND status != 'done'
		`, nowStr, job.SessionID); err != nil {
			return fmt.Errorf("mark session %s processing: %w", job.SessionID, err)
		}

		claimed = true
		return nil
	})
	if err != nil {
		return Job{}, false, err
	}
	return job, claimed, nil
}

func failExhaustedExpiredJobs(ctx context.Context, tx *sql.Tx, nowStr string) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, session_id
		FROM jobs
		WHERE job_type = 'transcribe'
		  AND status = 'processing'
		  AND lease_until IS NOT NULL
		  AND unixepoch(lease_until, 'subsec') <= unixepoch(?, 'subsec')
		  AND attempts >= max_attempts
	`, nowStr)
	if err != nil {
		return fmt.Errorf("query exhausted expired jobs: %w", err)
	}
	type expiredJob struct {
		id        string
		sessionID string
	}
	var expired []expiredJob
	for rows.Next() {
		var ej expiredJob
		if err := rows.Scan(&ej.id, &ej.sessionID); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan exhausted expired job: %w", err)
		}
		expired = append(expired, ej)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate exhausted expired jobs: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close exhausted expired jobs: %w", err)
	}

	for _, ej := range expired {
		if _, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'failed',
			    stage = 'failed',
			    lease_until = NULL,
			    last_error = CASE WHEN last_error != '' THEN last_error ELSE 'lease expired after max attempts' END,
			    updated_at = ?
			WHERE id = ?
		`, nowStr, ej.id); err != nil {
			return fmt.Errorf("fail exhausted job %s: %w", ej.id, err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET status = 'failed', updated_at = ?
			WHERE id = ? AND status != 'done'
		`, nowStr, ej.sessionID); err != nil {
			return fmt.Errorf("fail session %s for exhausted job: %w", ej.sessionID, err)
		}
	}
	return nil
}

func (s *Store) RenewJobLease(ctx context.Context, jobID string, attempts int, now time.Time, leaseTTL time.Duration) error {
	nowStr := FormatTimestamp(now)
	leaseUntilStr := FormatTimestamp(now.Add(leaseTTL))
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET lease_until = ?, updated_at = ?
			WHERE id = ? AND status = 'processing' AND attempts = ?
		`, leaseUntilStr, nowStr, jobID, attempts)
		if err != nil {
			return fmt.Errorf("renew job lease: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		return nil
	})
}

func (s *Store) UpdateJobStage(ctx context.Context, jobID string, attempts int, stage string, now time.Time) error {
	nowStr := FormatTimestamp(now)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET stage = ?, updated_at = ?
			WHERE id = ? AND status = 'processing' AND attempts = ?
		`, stage, nowStr, jobID, attempts)
		if err != nil {
			return fmt.Errorf("update job stage %q: %w", stage, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		return nil
	})
}

func (s *Store) RequeueJob(ctx context.Context, jobID string, attempts int, retryAt time.Time, lastErr string, now time.Time) error {
	nowStr := FormatTimestamp(now)
	retryAtStr := FormatTimestamp(retryAt)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'queued',
			    lease_until = ?,
			    last_error = ?,
			    updated_at = ?
			WHERE id = ? AND status = 'processing' AND attempts = ?
		`, retryAtStr, lastErr, nowStr, jobID, attempts)
		if err != nil {
			return fmt.Errorf("requeue job: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET status = 'queued', updated_at = ?
			WHERE id = (SELECT session_id FROM jobs WHERE id = ?) AND status != 'done'
		`, nowStr, jobID); err != nil {
			return fmt.Errorf("requeue session: %w", err)
		}
		return nil
	})
}

func (s *Store) ReleaseJobOnShutdown(ctx context.Context, jobID string, attempts int, now time.Time) error {
	nowStr := FormatTimestamp(now)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'queued',
			    lease_until = NULL,
			    attempts = MAX(0, attempts - 1),
			    updated_at = ?
			WHERE id = ? AND status = 'processing' AND attempts = ?
		`, nowStr, jobID, attempts)
		if err != nil {
			return fmt.Errorf("release job on shutdown: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET status = 'queued', updated_at = ?
			WHERE id = (SELECT session_id FROM jobs WHERE id = ?) AND status != 'done'
		`, nowStr, jobID); err != nil {
			return fmt.Errorf("release session on shutdown: %w", err)
		}
		return nil
	})
}

func (s *Store) FailJob(ctx context.Context, jobID string, attempts int, lastErr string, now time.Time) error {
	nowStr := FormatTimestamp(now)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'failed',
			    stage = 'failed',
			    lease_until = NULL,
			    last_error = ?,
			    updated_at = ?
			WHERE id = ? AND status = 'processing' AND attempts = ?
		`, lastErr, nowStr, jobID, attempts)
		if err != nil {
			return fmt.Errorf("fail job: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET status = 'failed', updated_at = ?
			WHERE id = (SELECT session_id FROM jobs WHERE id = ?) AND status != 'done'
		`, nowStr, jobID); err != nil {
			return fmt.Errorf("fail session: %w", err)
		}
		return nil
	})
}

func (s *Store) GetAudioAsset(ctx context.Context, assetID string) (AudioAsset, error) {
	var (
		a          AudioAsset
		clientID   sql.NullString
		isFinalInt int
	)
	err := s.reader.QueryRowContext(ctx, `
		SELECT id, session_id, session_client_id, chunk_index, is_final_chunk, role,
		       source_type, source_app, device_name, channel_layout, sample_rate_hz, codec,
		       started_at, ended_at, duration_ms, sha256, byte_size, storage_path,
		       original_filename, meta_json, created_at
		FROM audio_assets
		WHERE id = ?
	`, assetID).Scan(
		&a.ID, &a.SessionID, &clientID, &a.ChunkIndex, &isFinalInt, &a.Role,
		&a.SourceType, &a.SourceApp, &a.DeviceName, &a.ChannelLayout, &a.SampleRateHz, &a.Codec,
		&a.StartedAt, &a.EndedAt, &a.DurationMs, &a.SHA256, &a.ByteSize, &a.StoragePath,
		&a.OriginalFilename, &a.MetaJSON, &a.CreatedAt,
	)
	if err != nil {
		return AudioAsset{}, err
	}
	if clientID.Valid {
		a.SessionClientID = clientID.String
	}
	a.IsFinalChunk = isFinalInt != 0
	return a, nil
}

func (s *Store) GetSession(ctx context.Context, sessionID string) (Session, error) {
	var (
		sess           Session
		clientID       sql.NullString
		primaryAssetID sql.NullString
	)
	err := s.reader.QueryRowContext(ctx, `
		SELECT id, session_client_id, title, source_type, source_app, device_name,
		       started_at, ended_at, duration_ms, primary_asset_id, status,
		       summary, key_conclusions_json, action_items_json, tags_json, stats_json,
		       created_at, updated_at
		FROM sessions
		WHERE id = ?
	`, sessionID).Scan(
		&sess.ID, &clientID, &sess.Title, &sess.SourceType, &sess.SourceApp, &sess.DeviceName,
		&sess.StartedAt, &sess.EndedAt, &sess.DurationMs, &primaryAssetID, &sess.Status,
		&sess.Summary, &sess.KeyConclusionsJSON, &sess.ActionItemsJSON, &sess.TagsJSON, &sess.StatsJSON,
		&sess.CreatedAt, &sess.UpdatedAt,
	)
	if err != nil {
		return Session{}, err
	}
	if clientID.Valid {
		sess.SessionClientID = clientID.String
	}
	if primaryAssetID.Valid {
		sess.PrimaryAssetID = primaryAssetID.String
	}
	return sess, nil
}

func assertJobOwnedTx(ctx context.Context, tx *sql.Tx, jobID string, attempts int) error {
	var ok int
	err := tx.QueryRowContext(ctx, `
		SELECT 1 FROM jobs WHERE id = ? AND status = 'processing' AND attempts = ?
	`, jobID, attempts).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrLeaseLost
	}
	return err
}

func (s *Store) ReplaceTranscriptSegments(ctx context.Context, jobID string, attempts int, sessionID string, segments []TranscriptSegment) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := assertJobOwnedTx(ctx, tx, jobID, attempts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM transcript_segments WHERE session_id = ?`, sessionID); err != nil {
			return fmt.Errorf("delete existing transcript segments: %w", err)
		}
		if len(segments) == 0 {
			return nil
		}
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO transcript_segments (
				session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`)
		if err != nil {
			return fmt.Errorf("prepare transcript segment insert: %w", err)
		}
		defer stmt.Close()

		for _, seg := range segments {
			if _, err := stmt.ExecContext(ctx,
				sessionID, seg.Seq, seg.SpeakerLabel, seg.Channel,
				seg.StartMs, seg.EndMs, seg.Text, seg.Confidence, seg.CreatedAt,
			); err != nil {
				return fmt.Errorf("insert transcript segment %d: %w", seg.Seq, err)
			}
		}
		return nil
	})
}

func (s *Store) CompletePipelineJob(ctx context.Context, p PipelineCompletion) error {
	nowStr := FormatTimestamp(p.Now)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := assertJobOwnedTx(ctx, tx, p.JobID, p.Attempts); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM semantic_chunks WHERE session_id = ?`, p.SessionID); err != nil {
			return fmt.Errorf("delete existing semantic chunks: %w", err)
		}
		if len(p.Chunks) > 0 {
			stmt, err := tx.PrepareContext(ctx, `
				INSERT INTO semantic_chunks (
					id, session_id, chunk_index, start_ms, end_ms,
					speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`)
			if err != nil {
				return fmt.Errorf("prepare semantic chunk insert: %w", err)
			}
			defer stmt.Close()

			for _, ch := range p.Chunks {
				var blob any
				if len(ch.EmbeddingBlob) > 0 {
					blob = ch.EmbeddingBlob
				}
				if _, err := stmt.ExecContext(ctx,
					ch.ID, p.SessionID, ch.ChunkIndex, ch.StartMs, ch.EndMs,
					ch.SpeakerLabelsJSON, ch.Text, ch.EmbeddingModel, ch.EmbeddingDim, blob, ch.CreatedAt,
				); err != nil {
					return fmt.Errorf("insert semantic chunk %d: %w", ch.ChunkIndex, err)
				}
			}
		}

		type preservedSpeaker struct {
			speakerID   sql.NullString
			displayName string
		}
		existingSpeakers := make(map[string]preservedSpeaker)
		spRows, err := tx.QueryContext(ctx, `
			SELECT speaker_label, speaker_id, display_name
			FROM session_speakers
			WHERE session_id = ?
		`, p.SessionID)
		if err != nil {
			return fmt.Errorf("query existing session speakers: %w", err)
		}
		for spRows.Next() {
			var (
				label string
				ps    preservedSpeaker
			)
			if err := spRows.Scan(&label, &ps.speakerID, &ps.displayName); err != nil {
				_ = spRows.Close()
				return fmt.Errorf("scan existing session speaker: %w", err)
			}
			existingSpeakers[label] = ps
		}
		if err := spRows.Err(); err != nil {
			_ = spRows.Close()
			return fmt.Errorf("iterate existing session speakers: %w", err)
		}
		if err := spRows.Close(); err != nil {
			return fmt.Errorf("close existing session speakers: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM session_speakers WHERE session_id = ?`, p.SessionID); err != nil {
			return fmt.Errorf("delete existing session speakers: %w", err)
		}
		if len(p.Speakers) > 0 {
			stmt, err := tx.PrepareContext(ctx, `
				INSERT INTO session_speakers (
					session_id, speaker_label, speaker_id, display_name,
					talk_duration_ms, turn_count, talk_ratio, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			`)
			if err != nil {
				return fmt.Errorf("prepare session speaker insert: %w", err)
			}
			defer stmt.Close()

			for _, sp := range p.Speakers {
				displayName := sp.DisplayName
				var speakerID any
				if sp.SpeakerID != "" {
					speakerID = sp.SpeakerID
				}
				if prev, ok := existingSpeakers[sp.SpeakerLabel]; ok {
					if prev.displayName != "" {
						displayName = prev.displayName
					}
					if prev.speakerID.Valid && speakerID == nil {
						speakerID = prev.speakerID.String
					}
				}
				if _, err := stmt.ExecContext(ctx,
					p.SessionID, sp.SpeakerLabel, speakerID, displayName,
					sp.TalkDurationMs, sp.TurnCount, sp.TalkRatio, nowStr,
				); err != nil {
					return fmt.Errorf("insert session speaker %q: %w", sp.SpeakerLabel, err)
				}
			}
		}

		// Preserve already reviewed drafts and avoid re-creating identical drafts on retry.
		type draftKey struct {
			editType string
			payload  string
		}
		reviewedDrafts := make(map[draftKey]bool)
		drRows, err := tx.QueryContext(ctx, `
			SELECT edit_type, payload_json
			FROM edit_drafts
			WHERE session_id = ? AND status IN ('approved', 'rejected')
		`, p.SessionID)
		if err != nil {
			return fmt.Errorf("query reviewed drafts: %w", err)
		}
		for drRows.Next() {
			var k draftKey
			if err := drRows.Scan(&k.editType, &k.payload); err != nil {
				_ = drRows.Close()
				return fmt.Errorf("scan reviewed draft: %w", err)
			}
			reviewedDrafts[k] = true
		}
		if err := drRows.Err(); err != nil {
			_ = drRows.Close()
			return fmt.Errorf("iterate reviewed drafts: %w", err)
		}
		if err := drRows.Close(); err != nil {
			return fmt.Errorf("close reviewed drafts: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `
			DELETE FROM edit_drafts
			WHERE session_id = ? AND status = 'pending_review' AND edit_type IN ('rename_speaker', 'update_title')
		`, p.SessionID); err != nil {
			return fmt.Errorf("delete prior pending pipeline drafts: %w", err)
		}

		if len(p.Drafts) > 0 {
			stmt, err := tx.PrepareContext(ctx, `
				INSERT INTO edit_drafts (
					id, session_id, edit_type, payload_json, diff_preview, reason, status, created_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			`)
			if err != nil {
				return fmt.Errorf("prepare edit draft insert: %w", err)
			}
			defer stmt.Close()

			for _, d := range p.Drafts {
				if reviewedDrafts[draftKey{editType: d.EditType, payload: d.PayloadJSON}] {
					continue
				}
				if d.EditType == "rename_speaker" {
					var payload struct {
						SpeakerLabel string `json:"speaker_label"`
					}
					if err := json.Unmarshal([]byte(d.PayloadJSON), &payload); err == nil {
						if prev, ok := existingSpeakers[payload.SpeakerLabel]; ok && prev.displayName != "" {
							continue
						}
					}
				}
				status := d.Status
				if status == "" {
					status = "pending_review"
				}
				if _, err := stmt.ExecContext(ctx,
					d.ID, p.SessionID, d.EditType, d.PayloadJSON, d.DiffPreview, d.Reason, status, d.CreatedAt,
				); err != nil {
					return fmt.Errorf("insert edit draft %s: %w", d.ID, err)
				}
			}
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET summary = ?,
			    key_conclusions_json = ?,
			    action_items_json = ?,
			    tags_json = ?,
			    stats_json = ?,
			    status = 'done',
			    updated_at = ?
			WHERE id = ?
		`,
			p.Summary, p.KeyConclusionsJSON, p.ActionItemsJSON, p.TagsJSON, p.StatsJSON,
			nowStr, p.SessionID,
		); err != nil {
			return fmt.Errorf("update completed session: %w", err)
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'done',
			    stage = 'done',
			    lease_until = NULL,
			    last_error = '',
			    updated_at = ?
			WHERE id = ? AND status = 'processing' AND attempts = ?
		`, nowStr, p.JobID, p.Attempts)
		if err != nil {
			return fmt.Errorf("complete job: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		return nil
	})
}

func (s *Store) ListTranscriptSegments(ctx context.Context, sessionID string) ([]TranscriptSegment, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at
		FROM transcript_segments
		WHERE session_id = ?
		ORDER BY seq ASC, id ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []TranscriptSegment
	for rows.Next() {
		var seg TranscriptSegment
		if err := rows.Scan(
			&seg.ID, &seg.SessionID, &seg.Seq, &seg.SpeakerLabel, &seg.Channel,
			&seg.StartMs, &seg.EndMs, &seg.Text, &seg.Confidence, &seg.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, seg)
	}
	return out, rows.Err()
}

func (s *Store) ListSemanticChunks(ctx context.Context, sessionID string) ([]SemanticChunk, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, session_id, chunk_index, start_ms, end_ms,
		       speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at
		FROM semantic_chunks
		WHERE session_id = ?
		ORDER BY chunk_index ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SemanticChunk
	for rows.Next() {
		var ch SemanticChunk
		if err := rows.Scan(
			&ch.ID, &ch.SessionID, &ch.ChunkIndex, &ch.StartMs, &ch.EndMs,
			&ch.SpeakerLabelsJSON, &ch.Text, &ch.EmbeddingModel, &ch.EmbeddingDim, &ch.EmbeddingBlob, &ch.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, ch)
	}
	return out, rows.Err()
}

func (s *Store) ListSessionSpeakers(ctx context.Context, sessionID string) ([]SessionSpeaker, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT session_id, speaker_label, speaker_id, display_name,
		       talk_duration_ms, turn_count, talk_ratio, updated_at
		FROM session_speakers
		WHERE session_id = ?
		ORDER BY talk_duration_ms DESC, speaker_label ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SessionSpeaker
	for rows.Next() {
		var (
			sp        SessionSpeaker
			speakerID sql.NullString
		)
		if err := rows.Scan(
			&sp.SessionID, &sp.SpeakerLabel, &speakerID, &sp.DisplayName,
			&sp.TalkDurationMs, &sp.TurnCount, &sp.TalkRatio, &sp.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if speakerID.Valid {
			sp.SpeakerID = speakerID.String
		}
		out = append(out, sp)
	}
	return out, rows.Err()
}

func (s *Store) ListEditDrafts(ctx context.Context, sessionID string) ([]EditDraft, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, session_id, edit_type, payload_json, diff_preview, reason, status, created_at, reviewed_at
		FROM edit_drafts
		WHERE session_id = ?
		ORDER BY created_at ASC, id ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []EditDraft
	for rows.Next() {
		var (
			d          EditDraft
			reviewedAt sql.NullString
		)
		if err := rows.Scan(
			&d.ID, &d.SessionID, &d.EditType, &d.PayloadJSON, &d.DiffPreview,
			&d.Reason, &d.Status, &d.CreatedAt, &reviewedAt,
		); err != nil {
			return nil, err
		}
		if reviewedAt.Valid {
			d.ReviewedAt = reviewedAt.String
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
