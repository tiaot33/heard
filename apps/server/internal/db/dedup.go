package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/dedup"
)

const dedupCandidateMargin = 5 * time.Minute

type dedupSessionMeta struct {
	id               string
	kind             string
	startedAt        time.Time
	endedAt          time.Time
	status           string
	timestampTrusted bool
	duplicateOf      string
	dedupDismissed   bool
}

func ReconcileSessionDuplicatesTx(ctx context.Context, tx *sql.Tx, sessionID, nowStr string) error {
	target, ok, err := loadDedupSessionMetaTx(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	isDual, err := sessionIsDualTrackTx(ctx, tx, sessionID)
	if err != nil {
		return err
	}

	if !isDual {
		return reconcileExternalSessionTx(ctx, tx, target, nowStr)
	}

	canServePrimary := target.status == "done" && target.kind != SessionKindMediaOrNoise && target.timestampTrusted
	winStart := FormatTimestamp(target.startedAt.Add(-dedupCandidateMargin))
	winEnd := FormatTimestamp(target.endedAt.Add(dedupCandidateMargin))

	var rows *sql.Rows
	if canServePrimary {
		rows, err = tx.QueryContext(ctx, `
			SELECT s.id, s.kind, s.started_at, s.ended_at, s.duration_ms, s.status,
			       s.timestamp_trusted, s.duplicate_of_session_id, s.dedup_dismissed
			FROM sessions s
			WHERE s.id != ?
			  AND (
			      s.duplicate_of_session_id = ?
			      OR (
			          s.status = 'done'
			          AND s.timestamp_trusted = 1
			          AND s.kind != ?
			          AND s.dedup_dismissed = 0
			          AND NOT EXISTS (
			              SELECT 1 FROM audio_assets a
			              WHERE a.session_id = s.id AND a.role = 'primary' AND a.channel_layout = 'dual_me_remote'
			          )
			          AND unixepoch(s.ended_at, 'subsec') >= unixepoch(?, 'subsec')
			          AND unixepoch(s.started_at, 'subsec') <= unixepoch(?, 'subsec')
			      )
			  )
			ORDER BY unixepoch(s.started_at, 'subsec') ASC, s.id ASC
		`, sessionID, sessionID, SessionKindMediaOrNoise, winStart, winEnd)
	} else {
		rows, err = tx.QueryContext(ctx, `
			SELECT s.id, s.kind, s.started_at, s.ended_at, s.duration_ms, s.status,
			       s.timestamp_trusted, s.duplicate_of_session_id, s.dedup_dismissed
			FROM sessions s
			WHERE s.id != ?
			  AND (
			      s.duplicate_of_session_id = ?
			      OR (
			          s.status = 'done'
			          AND s.duplicate_of_session_id != ''
			          AND NOT EXISTS (
			              SELECT 1 FROM audio_assets a
			              WHERE a.session_id = s.id AND a.role = 'primary' AND a.channel_layout = 'dual_me_remote'
			          )
			          AND unixepoch(s.ended_at, 'subsec') >= unixepoch(?, 'subsec')
			          AND unixepoch(s.started_at, 'subsec') <= unixepoch(?, 'subsec')
			      )
			  )
			ORDER BY unixepoch(s.started_at, 'subsec') ASC, s.id ASC
		`, sessionID, sessionID, winStart, winEnd)
	}
	if err != nil {
		return fmt.Errorf("query candidate external sessions for dedup: %w", err)
	}

	externals, err := collectDedupSessionMetas(rows)
	if err != nil {
		return err
	}

	for _, ext := range externals {
		if err := reconcileExternalSessionTx(ctx, tx, ext, nowStr); err != nil {
			return err
		}
	}
	return nil
}

func collectDedupSessionMetas(rows *sql.Rows) ([]dedupSessionMeta, error) {
	var out []dedupSessionMeta
	for rows.Next() {
		meta, valid, scanErr := scanDedupSessionMeta(rows)
		if scanErr != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan candidate session: %w", scanErr)
		}
		if valid {
			out = append(out, meta)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate candidate sessions: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close candidate sessions: %w", err)
	}
	return out, nil
}

func reconcileExternalSessionTx(ctx context.Context, tx *sql.Tx, ext dedupSessionMeta, nowStr string) error {
	if ext.status != "done" || ext.kind == SessionKindMediaOrNoise || ext.dedupDismissed || !ext.timestampTrusted {
		if ext.duplicateOf != "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions SET duplicate_of_session_id = '', updated_at = ? WHERE id = ?
			`, nowStr, ext.id); err != nil {
				return fmt.Errorf("clear duplicate_of_session_id for %s: %w", ext.id, err)
			}
		}
		return nil
	}

	winStart := FormatTimestamp(ext.startedAt.Add(-dedupCandidateMargin))
	winEnd := FormatTimestamp(ext.endedAt.Add(dedupCandidateMargin))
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
	`, ext.id, SessionKindMediaOrNoise, winStart, winEnd)
	if err != nil {
		return fmt.Errorf("query candidate dual sessions for %s: %w", ext.id, err)
	}

	var dualMetas []dedupSessionMeta
	for rows.Next() {
		meta, valid, scanErr := scanDedupSessionMeta(rows)
		if scanErr != nil {
			_ = rows.Close()
			return fmt.Errorf("scan candidate dual session: %w", scanErr)
		}
		if valid {
			dualMetas = append(dualMetas, meta)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate candidate dual sessions: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close candidate dual sessions: %w", err)
	}

	var newDupOf string
	if len(dualMetas) > 0 {
		extSegs, err := loadDedupSegmentsTx(ctx, tx, ext.id)
		if err != nil {
			return err
		}
		if len(extSegs) > 0 {
			dualInputs := make([]dedup.SessionInput, 0, len(dualMetas))
			for _, dm := range dualMetas {
				dSegs, err := loadDedupSegmentsTx(ctx, tx, dm.id)
				if err != nil {
					return err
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
			if len(dualInputs) > 0 {
				res := dedup.Analyze(dedup.SessionInput{
					SessionID: ext.id,
					StartedAt: ext.startedAt,
					EndedAt:   ext.endedAt,
					Segments:  extSegs,
				}, dualInputs, dedup.DefaultOptions())
				if res.IsDuplicate {
					newDupOf = res.PrimaryDualSessionID
				}
			}
		}
	}

	if newDupOf != ext.duplicateOf {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET duplicate_of_session_id = ?, updated_at = ?
			WHERE id = ?
		`, newDupOf, nowStr, ext.id); err != nil {
			return fmt.Errorf("update duplicate_of_session_id for %s: %w", ext.id, err)
		}
	}
	return nil
}

func sessionIsDualTrackTx(ctx context.Context, tx *sql.Tx, sessionID string) (bool, error) {
	var isDual bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM audio_assets
			WHERE session_id = ? AND role = 'primary' AND channel_layout = 'dual_me_remote'
		)
	`, sessionID).Scan(&isDual); err != nil {
		return false, fmt.Errorf("check dual-track session %s: %w", sessionID, err)
	}
	return isDual, nil
}

func loadDedupSessionMetaTx(ctx context.Context, tx *sql.Tx, sessionID string) (dedupSessionMeta, bool, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT id, kind, started_at, ended_at, duration_ms, status,
		       timestamp_trusted, duplicate_of_session_id, dedup_dismissed
		FROM sessions
		WHERE id = ?
	`, sessionID)
	meta, valid, err := scanDedupSessionMeta(row)
	if errors.Is(err, sql.ErrNoRows) {
		return dedupSessionMeta{}, false, nil
	}
	if err != nil {
		return dedupSessionMeta{}, false, fmt.Errorf("load dedup session meta %s: %w", sessionID, err)
	}
	return meta, valid, nil
}

func scanDedupSessionMeta(scanner interface{ Scan(...any) error }) (dedupSessionMeta, bool, error) {
	var (
		meta            dedupSessionMeta
		startedRaw      string
		endedRaw        string
		durationMs      int64
		tsTrustedInt    int
		dedupDismissInt int
	)
	if err := scanner.Scan(
		&meta.id, &meta.kind, &startedRaw, &endedRaw, &durationMs, &meta.status,
		&tsTrustedInt, &meta.duplicateOf, &dedupDismissInt,
	); err != nil {
		return dedupSessionMeta{}, false, err
	}
	st, ok := parseTimestamp(startedRaw)
	if !ok {
		return dedupSessionMeta{}, false, nil
	}
	et, etOK := parseTimestamp(endedRaw)
	if !etOK || et.Before(st) {
		if durationMs > 0 {
			et = st.Add(time.Duration(durationMs) * time.Millisecond)
		} else {
			et = st
		}
	}
	meta.startedAt = st
	meta.endedAt = et
	meta.timestampTrusted = tsTrustedInt != 0
	meta.dedupDismissed = dedupDismissInt != 0
	return meta, true, nil
}

func loadDedupSegmentsTx(ctx context.Context, tx *sql.Tx, sessionID string) ([]dedup.Segment, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, speaker_label, channel, start_ms, end_ms, COALESCE(NULLIF(corrected_text, ''), text)
		FROM transcript_segments
		WHERE session_id = ?
		ORDER BY start_ms ASC, end_ms ASC, id ASC
	`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("load dedup segments for %s: %w", sessionID, err)
	}
	defer rows.Close()

	var segs []dedup.Segment
	for rows.Next() {
		var seg dedup.Segment
		if err := rows.Scan(&seg.ID, &seg.SpeakerLabel, &seg.Channel, &seg.StartMs, &seg.EndMs, &seg.Text); err != nil {
			return nil, fmt.Errorf("scan dedup segment for %s: %w", sessionID, err)
		}
		segs = append(segs, seg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate dedup segments for %s: %w", sessionID, err)
	}
	return segs, nil
}
