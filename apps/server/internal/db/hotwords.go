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

func (s *Store) ListHotwords(ctx context.Context) ([]Hotword, error) {
	return listHotwordsQuery(ctx, s.reader)
}

func (s *Store) AddHotwords(ctx context.Context, terms []string, now time.Time) (int, []Hotword, error) {
	if len(terms) == 0 {
		items, err := s.ListHotwords(ctx)
		if err != nil {
			return 0, nil, err
		}
		return 0, items, nil
	}
	cleaned, err := normalizeAndValidateHotwords(terms)
	if err != nil {
		return 0, nil, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := FormatTimestamp(now)

	var (
		added int
		items []Hotword
	)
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

		items, err = listHotwordsQuery(ctx, tx)
		if err != nil {
			return err
		}
		if len(items) > MaxHotwordsCount {
			return &ValidationError{
				Msg: fmt.Sprintf("hotwords limit exceeded: max %d hotwords allowed (got %d)", MaxHotwordsCount, len(items)),
			}
		}
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	return added, items, nil
}

func (s *Store) DeleteHotwords(ctx context.Context, terms []string) (int, []Hotword, error) {
	if len(terms) == 0 {
		items, err := s.ListHotwords(ctx)
		if err != nil {
			return 0, nil, err
		}
		return 0, items, nil
	}
	cleaned, err := normalizeAndValidateHotwords(terms)
	if err != nil {
		return 0, nil, err
	}

	var (
		deleted int
		items   []Hotword
	)
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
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

		items, err = listHotwordsQuery(ctx, tx)
		if err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	return deleted, items, nil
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
