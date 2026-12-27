package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	DigestPeriodDaily  = "daily"
	DigestPeriodWeekly = "weekly"
)

func IsValidDigestPeriod(period string) bool {
	switch strings.ToLower(strings.TrimSpace(period)) {
	case DigestPeriodDaily, DigestPeriodWeekly:
		return true
	default:
		return false
	}
}

type DigestRecord struct {
	PeriodType         string
	PeriodKey          string
	ContentJSON        string
	SessionCount       int
	GeneratedAt        string
	SourceMaxUpdatedAt string
}

type DigestSourceSession struct {
	ID                 string
	Title              string
	Kind               string
	SourceType         string
	SourceApp          string
	StartedAt          string
	EndedAt            string
	DurationMs         int64
	Summary            string
	KeyConclusionsJSON string
	TagsJSON           string
	UpdatedAt          string
	Speakers           []DigestSourceSpeaker
}

type DigestSourceSpeaker struct {
	SpeakerLabel   string
	SpeakerID      string
	DisplayName    string
	IsSelf         bool
	TalkDurationMs int64
	TurnCount      int
}

func (s *Store) GetDigest(ctx context.Context, periodType, periodKey string) (DigestRecord, bool, error) {
	pt := strings.ToLower(strings.TrimSpace(periodType))
	pk := strings.TrimSpace(periodKey)
	if !IsValidDigestPeriod(pt) {
		return DigestRecord{}, false, &ValidationError{Msg: fmt.Sprintf("invalid digest period_type %q", periodType)}
	}
	if pk == "" {
		return DigestRecord{}, false, &ValidationError{Msg: "digest period_key is required"}
	}

	var rec DigestRecord
	err := s.reader.QueryRowContext(ctx, `
		SELECT period_type, period_key, content_json, session_count, generated_at, source_max_updated_at
		FROM digests
		WHERE period_type = ? AND period_key = ?
	`, pt, pk).Scan(
		&rec.PeriodType,
		&rec.PeriodKey,
		&rec.ContentJSON,
		&rec.SessionCount,
		&rec.GeneratedAt,
		&rec.SourceMaxUpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return DigestRecord{}, false, nil
		}
		return DigestRecord{}, false, fmt.Errorf("get digest (%s, %s): %w", pt, pk, err)
	}
	return rec, true, nil
}

func (s *Store) UpsertDigest(ctx context.Context, rec DigestRecord) (DigestRecord, error) {
	pt := strings.ToLower(strings.TrimSpace(rec.PeriodType))
	pk := strings.TrimSpace(rec.PeriodKey)
	if !IsValidDigestPeriod(pt) {
		return DigestRecord{}, &ValidationError{Msg: fmt.Sprintf("invalid digest period_type %q", rec.PeriodType)}
	}
	if pk == "" {
		return DigestRecord{}, &ValidationError{Msg: "digest period_key is required"}
	}
	if strings.TrimSpace(rec.ContentJSON) == "" {
		return DigestRecord{}, &ValidationError{Msg: "digest content_json is required"}
	}
	rec.PeriodType = pt
	rec.PeriodKey = pk
	rec.SessionCount = max(0, rec.SessionCount)
	if ts, ok := parseTimestamp(rec.GeneratedAt); ok {
		rec.GeneratedAt = FormatTimestamp(ts)
	} else {
		rec.GeneratedAt = FormatTimestamp(time.Now().UTC())
	}
	if strings.TrimSpace(rec.SourceMaxUpdatedAt) != "" {
		if ts, ok := parseTimestamp(rec.SourceMaxUpdatedAt); ok {
			rec.SourceMaxUpdatedAt = FormatTimestamp(ts)
		}
	}

	if err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO digests (
				period_type, period_key, content_json, session_count, generated_at, source_max_updated_at
			) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(period_type, period_key) DO UPDATE SET
				content_json = excluded.content_json,
				session_count = excluded.session_count,
				generated_at = excluded.generated_at,
				source_max_updated_at = excluded.source_max_updated_at
		`,
			rec.PeriodType,
			rec.PeriodKey,
			rec.ContentJSON,
			rec.SessionCount,
			rec.GeneratedAt,
			rec.SourceMaxUpdatedAt,
		)
		return err
	}); err != nil {
		return DigestRecord{}, fmt.Errorf("upsert digest (%s, %s): %w", pt, pk, err)
	}
	return rec, nil
}

func (s *Store) DeleteDigest(ctx context.Context, periodType, periodKey string) error {
	pt := strings.ToLower(strings.TrimSpace(periodType))
	pk := strings.TrimSpace(periodKey)
	if !IsValidDigestPeriod(pt) || pk == "" {
		return nil
	}
	if err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM digests WHERE period_type = ? AND period_key = ?`, pt, pk)
		return err
	}); err != nil {
		return fmt.Errorf("delete digest (%s, %s): %w", pt, pk, err)
	}
	return nil
}

// ListDigestEligibleSessions returns completed ('done') sessions of kind
// meeting/conversation/voice_note overlapping [from, to) while strictly skipping
// folded duplicates (duplicate_of_session_id != '') and non-self-participated
// noise (self_participated = 0). Sessions are ordered chronologically.
func (s *Store) ListDigestEligibleSessions(ctx context.Context, from, to time.Time) ([]DigestSourceSession, string, error) {
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, "", fmt.Errorf("begin digest source read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	fromSec, fromFrac := SplitTimestampSecFrac(from)
	toSec, toFrac := SplitTimestampSecFrac(to)

	startSub := SQLSubsecExpr("started_at")
	endSub := SQLSubsecExpr("ended_at")
	timeWhere := `((unixepoch(ended_at), ` + endSub + `) > (?, ?) OR ((unixepoch(ended_at), ` + endSub + `) = (unixepoch(started_at), ` + startSub + `) AND (unixepoch(started_at), ` + startSub + `) >= (?, ?)))` +
		` AND (unixepoch(started_at), ` + startSub + `) < (?, ?)`

	rows, err := tx.QueryContext(ctx, `
		SELECT id, title, kind, source_type, source_app, started_at, ended_at, duration_ms,
		       summary, key_conclusions_json, tags_json, updated_at
		FROM sessions
		WHERE status = 'done'
		  AND kind IN ('meeting', 'conversation', 'voice_note')
		  AND duplicate_of_session_id = ''
		  AND self_participated = 1
		  AND `+timeWhere+`
		ORDER BY unixepoch(started_at) ASC, `+startSub+` ASC, id ASC
	`, fromSec, fromFrac, fromSec, fromFrac, toSec, toFrac)
	if err != nil {
		return nil, "", fmt.Errorf("query digest eligible sessions: %w", err)
	}

	var (
		sessions     []DigestSourceSession
		maxUpdated   time.Time
		hasMaxUpdate bool
	)
	indexByID := make(map[string]int)
	for rows.Next() {
		var sess DigestSourceSession
		if err := rows.Scan(
			&sess.ID,
			&sess.Title,
			&sess.Kind,
			&sess.SourceType,
			&sess.SourceApp,
			&sess.StartedAt,
			&sess.EndedAt,
			&sess.DurationMs,
			&sess.Summary,
			&sess.KeyConclusionsJSON,
			&sess.TagsJSON,
			&sess.UpdatedAt,
		); err != nil {
			_ = rows.Close()
			return nil, "", fmt.Errorf("scan digest eligible session: %w", err)
		}
		if ts, ok := parseTimestamp(sess.UpdatedAt); ok {
			if !hasMaxUpdate || ts.After(maxUpdated) {
				maxUpdated = ts
				hasMaxUpdate = true
			}
		}
		indexByID[sess.ID] = len(sessions)
		sessions = append(sessions, sess)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, "", fmt.Errorf("iterate digest eligible sessions: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, "", fmt.Errorf("close digest eligible sessions: %w", err)
	}

	if len(sessions) > 0 {
		placeholders := make([]string, len(sessions))
		args := make([]any, len(sessions))
		for i, sess := range sessions {
			placeholders[i] = "?"
			args[i] = sess.ID
		}
		spkRows, err := tx.QueryContext(ctx, `
			SELECT ss.session_id,
			       ss.speaker_label,
			       COALESCE(ss.speaker_id, ''),
			       COALESCE(NULLIF(spk.display_name, ''), ss.display_name, ''),
			       COALESCE(spk.is_self, 0),
			       ss.talk_duration_ms,
			       ss.turn_count,
			       COALESCE(ss.updated_at, ''),
			       COALESCE(spk.updated_at, '')
			FROM session_speakers ss
			LEFT JOIN speakers spk ON spk.id = ss.speaker_id
			WHERE ss.session_id IN (`+strings.Join(placeholders, ",")+`)
			ORDER BY ss.session_id ASC, ss.talk_duration_ms DESC, ss.speaker_label ASC
		`, args...)
		if err != nil {
			return nil, "", fmt.Errorf("query digest session speakers: %w", err)
		}
		for spkRows.Next() {
			var (
				sessionID     string
				sp            DigestSourceSpeaker
				isSelfInt     int
				ssUpdatedAt   string
				spkUpdatedAt  string
			)
			if err := spkRows.Scan(
				&sessionID,
				&sp.SpeakerLabel,
				&sp.SpeakerID,
				&sp.DisplayName,
				&isSelfInt,
				&sp.TalkDurationMs,
				&sp.TurnCount,
				&ssUpdatedAt,
				&spkUpdatedAt,
			); err != nil {
				_ = spkRows.Close()
				return nil, "", fmt.Errorf("scan digest session speaker: %w", err)
			}
			sp.IsSelf = isSelfInt != 0 || sp.SpeakerLabel == SelfSpeakerLabel
			if idx, ok := indexByID[sessionID]; ok {
				sessions[idx].Speakers = append(sessions[idx].Speakers, sp)
			}
			// Speaker renames also invalidate cached digests so names stay fresh.
			for _, tsRaw := range []string{ssUpdatedAt, spkUpdatedAt} {
				if ts, ok := parseTimestamp(tsRaw); ok {
					if !hasMaxUpdate || ts.After(maxUpdated) {
						maxUpdated = ts
						hasMaxUpdate = true
					}
				}
			}
		}
		if err := spkRows.Err(); err != nil {
			_ = spkRows.Close()
			return nil, "", fmt.Errorf("iterate digest session speakers: %w", err)
		}
		if err := spkRows.Close(); err != nil {
			return nil, "", fmt.Errorf("close digest session speakers: %w", err)
		}
	}

	var maxUpdatedStr string
	if hasMaxUpdate {
		maxUpdatedStr = FormatTimestamp(maxUpdated)
	}
	return sessions, maxUpdatedStr, nil
}
