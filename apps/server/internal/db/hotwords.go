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

func (s *Store) ListHotwords(ctx context.Context) ([]Hotword, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT term, created_at
		FROM hotwords
		ORDER BY created_at ASC, term ASC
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

func (s *Store) AddHotwords(ctx context.Context, terms []string, now time.Time) (int, error) {
	if len(terms) == 0 {
		return 0, nil
	}
	cleaned, err := normalizeAndValidateHotwords(terms)
	if err != nil {
		return 0, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := FormatTimestamp(now)

	var added int
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO hotwords (term, created_at) VALUES (?, ?)`)
		if err != nil {
			return fmt.Errorf("prepare insert hotword: %w", err)
		}
		defer stmt.Close()

		for _, term := range cleaned {
			res, err := stmt.ExecContext(ctx, term, ts)
			if err != nil {
				return fmt.Errorf("insert hotword %q: %w", term, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("rows affected for hotword %q: %w", term, err)
			}
			added += int(n)
		}

		var total int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM hotwords`).Scan(&total); err != nil {
			return fmt.Errorf("count hotwords: %w", err)
		}
		if total > MaxHotwordsCount {
			return &ValidationError{
				Msg: fmt.Sprintf("hotwords limit exceeded: max %d hotwords allowed (got %d)", MaxHotwordsCount, total),
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return added, nil
}

func (s *Store) DeleteHotwords(ctx context.Context, terms []string) (int, error) {
	if len(terms) == 0 {
		return 0, nil
	}
	seen := make(map[string]struct{}, len(terms))
	cleaned := make([]string, 0, len(terms))
	for _, raw := range terms {
		term := strings.TrimSpace(raw)
		if term == "" {
			continue
		}
		if _, ok := seen[term]; ok {
			continue
		}
		seen[term] = struct{}{}
		cleaned = append(cleaned, term)
	}
	if len(cleaned) == 0 {
		return 0, nil
	}

	var deleted int
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `DELETE FROM hotwords WHERE term = ?`)
		if err != nil {
			return fmt.Errorf("prepare delete hotword: %w", err)
		}
		defer stmt.Close()

		for _, term := range cleaned {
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
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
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
