package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	MaxHotwordRunes  = 64
	MaxHotwordsCount = 500
)

type ValidationError struct {
	Msg string
}

func (e *ValidationError) Error() string {
	return e.Msg
}

type Hotword struct {
	Term      string `json:"term"`
	CreatedAt string `json:"created_at"`
}

type hotwordQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func listHotwordsQuery(ctx context.Context, q hotwordQuerier) ([]Hotword, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT term, created_at
		FROM hotwords
		ORDER BY created_at DESC, rowid DESC, term ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list hotwords: %w", err)
	}
	defer rows.Close()

	out := []Hotword{}
	for rows.Next() {
		var hw Hotword
		if err := rows.Scan(&hw.Term, &hw.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan hotword: %w", err)
		}
		out = append(out, hw)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate hotwords: %w", err)
	}
	return out, nil
}

func (s *Store) ListHotwords(ctx context.Context) ([]Hotword, error) {
	return listHotwordsQuery(ctx, s.reader)
}

func (s *Store) ManageHotwords(ctx context.Context, addTerms, deleteTerms []string, now time.Time) (added int, deleted int, items []Hotword, err error) {
	var cleanedAdd, cleanedDelete []string
	if len(addTerms) > 0 {
		cleanedAdd, err = normalizeAndValidateHotwords(addTerms)
		if err != nil {
			return 0, 0, nil, err
		}
	}
	if len(deleteTerms) > 0 {
		cleanedDelete, err = normalizeAndValidateHotwords(deleteTerms)
		if err != nil {
			return 0, 0, nil, err
		}
	}
	if len(cleanedAdd) == 0 && len(cleanedDelete) == 0 {
		items, err = s.ListHotwords(ctx)
		if err != nil {
			return 0, 0, nil, err
		}
		return 0, 0, items, nil
	}

	var ts string
	if len(cleanedAdd) > 0 {
		if now.IsZero() {
			now = time.Now().UTC()
		}
		ts = FormatTimestamp(now)
	}

	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		if len(cleanedDelete) > 0 {
			stmt, err := tx.PrepareContext(ctx, `DELETE FROM hotwords WHERE term = ?`)
			if err != nil {
				return fmt.Errorf("prepare delete hotword: %w", err)
			}
			defer stmt.Close()

			for _, term := range cleanedDelete {
				res, err := stmt.ExecContext(ctx, term)
				if err != nil {
					return fmt.Errorf("delete hotword %q: %w", term, err)
				}
				n, err := res.RowsAffected()
				if err != nil {
					return fmt.Errorf("rows affected deleting hotword %q: %w", term, err)
				}
				deleted += int(n)
			}
		}

		if len(cleanedAdd) > 0 {
			stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO hotwords (term, created_at) VALUES (?, ?)`)
			if err != nil {
				return fmt.Errorf("prepare insert hotword: %w", err)
			}
			defer stmt.Close()

			dismissStmt, err := tx.PrepareContext(ctx, `DELETE FROM dismissed_hotword_suggestions WHERE term = ?`)
			if err != nil {
				return fmt.Errorf("prepare clear dismissed hotword suggestion: %w", err)
			}
			defer dismissStmt.Close()

			for _, term := range cleanedAdd {
				res, err := stmt.ExecContext(ctx, term, ts)
				if err != nil {
					return fmt.Errorf("insert hotword %q: %w", term, err)
				}
				n, err := res.RowsAffected()
				if err != nil {
					return fmt.Errorf("rows affected for hotword %q: %w", term, err)
				}
				added += int(n)
				if _, err := dismissStmt.ExecContext(ctx, term); err != nil {
					return fmt.Errorf("clear dismissed suggestion %q: %w", term, err)
				}
			}
		}

		items, err = listHotwordsQuery(ctx, tx)
		if err != nil {
			return err
		}
		if len(cleanedAdd) > 0 && len(items) > MaxHotwordsCount {
			return &ValidationError{
				Msg: fmt.Sprintf("hotwords limit exceeded: max %d hotwords allowed (got %d)", MaxHotwordsCount, len(items)),
			}
		}
		return nil
	})
	if err != nil {
		return 0, 0, nil, err
	}
	return added, deleted, items, nil
}

func (s *Store) AddHotwords(ctx context.Context, terms []string, now time.Time) (int, []Hotword, error) {
	added, _, items, err := s.ManageHotwords(ctx, terms, nil, now)
	return added, items, err
}

func (s *Store) DeleteHotwords(ctx context.Context, terms []string) (int, []Hotword, error) {
	_, deleted, items, err := s.ManageHotwords(ctx, nil, terms, time.Time{})
	return deleted, items, err
}

func normalizeAndValidateHotwords(terms []string) ([]string, error) {
	seen := make(map[string]struct{}, len(terms))
	out := make([]string, 0, len(terms))
	for _, raw := range terms {
		if !utf8.ValidString(raw) {
			return nil, &ValidationError{Msg: "hotword term must be valid UTF-8"}
		}
		term := strings.TrimSpace(raw)
		if term == "" {
			return nil, &ValidationError{Msg: "hotword term must not be empty"}
		}
		for _, r := range term {
			if unicode.IsControl(r) {
				return nil, &ValidationError{Msg: fmt.Sprintf("hotword %q must not contain control characters", term)}
			}
		}
		if utf8.RuneCountInString(term) > MaxHotwordRunes {
			return nil, &ValidationError{Msg: fmt.Sprintf("hotword exceeds %d-rune limit", MaxHotwordRunes)}
		}
		if _, ok := seen[term]; ok {
			continue
		}
		seen[term] = struct{}{}
		out = append(out, term)
	}
	return out, nil
}

// ListSpeakerDirectoryNames returns distinct known speaker display names from the
// speakers directory (excluding the generic pronoun "我" / "[我]"), ordered most-recently updated first.
func (s *Store) ListSpeakerDirectoryNames(ctx context.Context) ([]string, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT display_name
		FROM speakers
		WHERE TRIM(display_name) != ''
		ORDER BY updated_at DESC, created_at DESC, id DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("list speaker directory names: %w", err)
	}
	defer rows.Close()

	var (
		out  []string
		seen = make(map[string]struct{})
	)
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("scan speaker directory name: %w", err)
		}
		name := strings.TrimSpace(raw)
		if name == "" || name == SelfDisplayName || name == SelfSpeakerLabel {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate speaker directory names: %w", err)
	}
	return out, nil
}

type CorrectionGlossaryHit struct {
	From        string
	To          string
	Occurrences int
}

type HotwordSuggestion struct {
	Term         string   `json:"term"`
	FromTerms    []string `json:"from_terms"`
	SessionCount int      `json:"session_count"`
	Occurrences  int      `json:"occurrences"`
	LastSeenAt   string   `json:"last_seen_at"`
}

func (s *Store) RecordCorrectionGlossaryHits(ctx context.Context, sessionID string, hits []CorrectionGlossaryHit, now time.Time) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || len(hits) == 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now)

	type pairKey struct {
		from string
		to   string
	}
	agg := make(map[pairKey]int, len(hits))
	for _, h := range hits {
		from := strings.TrimSpace(h.From)
		to := strings.TrimSpace(h.To)
		if from == "" || to == "" || from == to {
			continue
		}
		if utf8.RuneCountInString(to) > MaxHotwordRunes || utf8.RuneCountInString(from) > MaxHotwordRunes {
			continue
		}
		cnt := max(1, h.Occurrences)
		agg[pairKey{from: from, to: to}] += cnt
	}
	if len(agg) == 0 {
		return nil
	}

	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO correction_glossary_hits (session_id, from_term, to_term, occurrences, created_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (session_id, from_term, to_term) DO UPDATE SET
				occurrences = excluded.occurrences,
				created_at = excluded.created_at
		`)
		if err != nil {
			return fmt.Errorf("prepare record correction glossary hit: %w", err)
		}
		defer stmt.Close()

		for k, cnt := range agg {
			if _, err := stmt.ExecContext(ctx, sessionID, k.from, k.to, cnt, nowStr); err != nil {
				return fmt.Errorf("record correction glossary hit (%s -> %s): %w", k.from, k.to, err)
			}
		}
		return nil
	})
}

const (
	DefaultHotwordSuggestionMinSessions = 2
	DefaultHotwordSuggestionsLimit      = 50
)

func (s *Store) ListHotwordSuggestions(ctx context.Context, minSessions, limit int) ([]HotwordSuggestion, error) {
	if minSessions <= 0 {
		minSessions = DefaultHotwordSuggestionMinSessions
	}
	if limit <= 0 {
		limit = DefaultHotwordSuggestionsLimit
	}
	rows, err := s.reader.QueryContext(ctx, `
		SELECT g.to_term,
		       COUNT(DISTINCT g.session_id) AS session_count,
		       SUM(g.occurrences) AS total_occurrences,
		       MAX(g.created_at) AS last_seen_at
		FROM correction_glossary_hits g
		WHERE NOT EXISTS (SELECT 1 FROM hotwords h WHERE h.term = g.to_term)
		  AND NOT EXISTS (SELECT 1 FROM dismissed_hotword_suggestions d WHERE d.term = g.to_term)
		GROUP BY g.to_term
		HAVING COUNT(DISTINCT g.session_id) >= ?
		ORDER BY session_count DESC, total_occurrences DESC, last_seen_at DESC, g.to_term ASC
		LIMIT ?
	`, minSessions, limit)
	if err != nil {
		return nil, fmt.Errorf("list hotword suggestions: %w", err)
	}
	out := []HotwordSuggestion{}
	for rows.Next() {
		var item HotwordSuggestion
		if err := rows.Scan(&item.Term, &item.SessionCount, &item.Occurrences, &item.LastSeenAt); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan hotword suggestion: %w", err)
		}
		item.FromTerms = []string{}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate hotword suggestions: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close hotword suggestions: %w", err)
	}

	for i := range out {
		fRows, err := s.reader.QueryContext(ctx, `
			SELECT from_term
			FROM correction_glossary_hits
			WHERE to_term = ?
			GROUP BY from_term
			ORDER BY SUM(occurrences) DESC, from_term ASC
			LIMIT 5
		`, out[i].Term)
		if err != nil {
			return nil, fmt.Errorf("query from_terms for hotword suggestion %q: %w", out[i].Term, err)
		}
		for fRows.Next() {
			var from string
			if err := fRows.Scan(&from); err != nil {
				_ = fRows.Close()
				return nil, fmt.Errorf("scan from_term for %q: %w", out[i].Term, err)
			}
			out[i].FromTerms = append(out[i].FromTerms, from)
		}
		if err := fRows.Err(); err != nil {
			_ = fRows.Close()
			return nil, err
		}
		if err := fRows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) DismissHotwordSuggestion(ctx context.Context, term string, now time.Time) error {
	cleaned, err := normalizeAndValidateHotwords([]string{term})
	if err != nil {
		return err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO dismissed_hotword_suggestions (term, dismissed_at)
			VALUES (?, ?)
			ON CONFLICT (term) DO UPDATE SET dismissed_at = excluded.dismissed_at
		`, cleaned[0], nowStr); err != nil {
			return fmt.Errorf("dismiss hotword suggestion %q: %w", cleaned[0], err)
		}
		return nil
	})
}
