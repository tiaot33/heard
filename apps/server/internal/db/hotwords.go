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
			stmt, err := tx.PrepareContext(ctx, `DELETE FROM hotwords WHERE term = ? OR `+sqlNormHotwordExpr("term")+` = ?`)
			if err != nil {
				return fmt.Errorf("prepare delete hotword: %w", err)
			}
			defer stmt.Close()

			for _, term := range cleanedDelete {
				res, err := stmt.ExecContext(ctx, term, NormalizeHotwordKey(term))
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
			if err := markHotwordSuggestionsAcceptedTx(ctx, tx, cleanedAdd, ts); err != nil {
				return err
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
		term = CollapseHotwordWhitespace(term)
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
