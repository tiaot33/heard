package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
	"uuid"
)

type EmbeddingIndexCounts struct {
	TotalDoneSessions       int
	IndexedSessions         int
	MissingVectorSessions   int
	StaleModelSessions      int
	PendingBackfillSessions int
	IndexedChunks           int
	TotalChunks             int
	ActiveJobs              int
	FailedJobs              int
}

const eligibleEmbeddingSessionFilterSQL = `
	s.status = 'done'
	AND EXISTS (
		SELECT 1 FROM transcript_segments ts
		WHERE ts.session_id = s.id
		  AND TRIM(COALESCE(NULLIF(ts.corrected_text, ''), ts.text)) != ''
	)
	AND EXISTS (
		SELECT 1 FROM audio_assets a
		WHERE a.session_id = s.id
	)
`

func (s *Store) CountEmbeddingStats(ctx context.Context, currentModel string) (EmbeddingIndexCounts, error) {
	currentModel = strings.TrimSpace(currentModel)
	var c EmbeddingIndexCounts

	if err := s.reader.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM sessions s
		WHERE `+eligibleEmbeddingSessionFilterSQL,
	).Scan(&c.TotalDoneSessions); err != nil {
		return EmbeddingIndexCounts{}, fmt.Errorf("count eligible embedding sessions: %w", err)
	}

	if err := s.reader.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM sessions s
		WHERE `+eligibleEmbeddingSessionFilterSQL+`
		  AND (
			NOT EXISTS (SELECT 1 FROM semantic_chunks sc WHERE sc.session_id = s.id)
			OR EXISTS (SELECT 1 FROM semantic_chunks sc WHERE sc.session_id = s.id AND sc.embedding_blob IS NULL)
		  )
	`).Scan(&c.MissingVectorSessions); err != nil {
		return EmbeddingIndexCounts{}, fmt.Errorf("count missing-vector sessions: %w", err)
	}

	if currentModel != "" {
		if err := s.reader.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM sessions s
			WHERE `+eligibleEmbeddingSessionFilterSQL+`
			  AND EXISTS (SELECT 1 FROM semantic_chunks sc WHERE sc.session_id = s.id)
			  AND NOT EXISTS (SELECT 1 FROM semantic_chunks sc WHERE sc.session_id = s.id AND sc.embedding_blob IS NULL)
			  AND EXISTS (
				SELECT 1 FROM semantic_chunks sc
				WHERE sc.session_id = s.id
				  AND sc.embedding_blob IS NOT NULL
				  AND sc.embedding_model != ?
			  )
		`, currentModel).Scan(&c.StaleModelSessions); err != nil {
			return EmbeddingIndexCounts{}, fmt.Errorf("count stale-model embedding sessions: %w", err)
		}
	}

	c.PendingBackfillSessions = c.MissingVectorSessions + c.StaleModelSessions
	c.IndexedSessions = max(0, c.TotalDoneSessions-c.PendingBackfillSessions)

	if err := s.reader.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM semantic_chunks sc
		JOIN sessions s ON s.id = sc.session_id
		WHERE s.status = 'done'
	`).Scan(&c.TotalChunks); err != nil {
		return EmbeddingIndexCounts{}, fmt.Errorf("count total semantic chunks: %w", err)
	}

	if currentModel != "" {
		if err := s.reader.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM semantic_chunks sc
			JOIN sessions s ON s.id = sc.session_id
			WHERE s.status = 'done'
			  AND sc.embedding_blob IS NOT NULL
			  AND sc.embedding_model = ?
		`, currentModel).Scan(&c.IndexedChunks); err != nil {
			return EmbeddingIndexCounts{}, fmt.Errorf("count indexed semantic chunks for model: %w", err)
		}
	} else {
		if err := s.reader.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM semantic_chunks sc
			JOIN sessions s ON s.id = sc.session_id
			WHERE s.status = 'done'
			  AND sc.embedding_blob IS NOT NULL
		`).Scan(&c.IndexedChunks); err != nil {
			return EmbeddingIndexCounts{}, fmt.Errorf("count indexed semantic chunks: %w", err)
		}
	}

	if err := s.reader.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM jobs WHERE job_type = 'rerun_embed' AND status IN ('queued', 'processing')
	`).Scan(&c.ActiveJobs); err != nil {
		return EmbeddingIndexCounts{}, fmt.Errorf("count active rerun_embed jobs: %w", err)
	}
	if err := s.reader.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM jobs WHERE job_type = 'rerun_embed' AND status = 'failed'
	`).Scan(&c.FailedJobs); err != nil {
		return EmbeddingIndexCounts{}, fmt.Errorf("count failed rerun_embed jobs: %w", err)
	}

	return c, nil
}

type EmbeddingBackfillResult struct {
	EnqueuedCount int
	SkippedCount  int
}

// EnqueueEmbeddingBackfill atomically enqueues rerun_embed jobs for eligible completed
// sessions. When force is false, only sessions missing vectors or indexed with a model
// different from currentModel are targeted; when force is true, all eligible done
// sessions are targeted. Sessions with an active non-voiceprint job are skipped safely.
func (s *Store) EnqueueEmbeddingBackfill(ctx context.Context, currentModel string, force bool, now time.Time) (EmbeddingBackfillResult, error) {
	currentModel = strings.TrimSpace(currentModel)
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now.UTC())

	var out EmbeddingBackfillResult
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		query := `
			SELECT
				s.id,
				COALESCE(
					NULLIF(s.primary_asset_id, ''),
					(
						SELECT a.id FROM audio_assets a
						WHERE a.session_id = s.id
						ORDER BY CASE WHEN a.role = 'primary' THEN 0 ELSE 1 END, a.chunk_index ASC, a.id ASC
						LIMIT 1
					)
				)
			FROM sessions s
			WHERE ` + eligibleEmbeddingSessionFilterSQL

		var args []any
		if !force {
			if currentModel != "" {
				query += `
				  AND (
					NOT EXISTS (SELECT 1 FROM semantic_chunks sc WHERE sc.session_id = s.id)
					OR EXISTS (SELECT 1 FROM semantic_chunks sc WHERE sc.session_id = s.id AND sc.embedding_blob IS NULL)
					OR EXISTS (
						SELECT 1 FROM semantic_chunks sc
						WHERE sc.session_id = s.id
						  AND sc.embedding_blob IS NOT NULL
						  AND sc.embedding_model != ?
					)
				  )
				`
				args = append(args, currentModel)
			} else {
				query += `
				  AND (
					NOT EXISTS (SELECT 1 FROM semantic_chunks sc WHERE sc.session_id = s.id)
					OR EXISTS (SELECT 1 FROM semantic_chunks sc WHERE sc.session_id = s.id AND sc.embedding_blob IS NULL)
				  )
				`
			}
		}
		query += ` ORDER BY unixepoch(s.started_at, 'subsec') DESC, s.id DESC`

		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("query sessions for embedding backfill: %w", err)
		}
		type target struct {
			sessionID string
			assetID   string
		}
		var targets []target
		for rows.Next() {
			var (
				sid     string
				assetID sql.NullString
			)
			if err := rows.Scan(&sid, &assetID); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan embedding backfill session: %w", err)
			}
			if aid := strings.TrimSpace(assetID.String); aid != "" {
				targets = append(targets, target{sessionID: sid, assetID: aid})
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate embedding backfill sessions: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close embedding backfill sessions: %w", err)
		}

		for _, t := range targets {
			var hasActive bool
			if err := tx.QueryRowContext(ctx, `
				SELECT EXISTS(
					SELECT 1 FROM jobs
					WHERE session_id = ?
					  AND job_type != 'voiceprint'
					  AND status IN ('queued', 'processing')
				)
			`, t.sessionID).Scan(&hasActive); err != nil {
				return fmt.Errorf("check active jobs for embedding backfill %s: %w", t.sessionID, err)
			}
			if hasActive {
				out.SkippedCount++
				continue
			}

			if _, err := tx.ExecContext(ctx, `
				INSERT INTO jobs (
					id, session_id, asset_id, raw_recording_id, job_type, status, stage,
					failed_stage, attempts, max_attempts, lease_until, lease_token, last_error, created_at, updated_at
				) VALUES (?, ?, ?, NULL, 'rerun_embed', 'queued', 'embed', '', 0, 3, NULL, '', '', ?, ?)
			`, uuid.NewV7().String(), t.sessionID, t.assetID, nowStr, nowStr); err != nil {
				return fmt.Errorf("enqueue rerun_embed backfill job for %s: %w", t.sessionID, err)
			}
			out.EnqueuedCount++
		}
		return nil
	})
	return out, err
}
