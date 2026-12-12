package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

type PullSyncCursor struct {
	SourceName   string `json:"source_name"`
	Cursor       string `json:"cursor"`
	LastSyncedAt string `json:"last_synced_at,omitempty"`
	LastError    string `json:"last_error,omitempty"`
	UpdatedAt    string `json:"updated_at"`
}

type PullSyncItem struct {
	SourceName string `json:"source_name"`
	ExternalID string `json:"external_id"`
	AssetID    string `json:"asset_id,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	CreatedAt  string `json:"created_at"`
}

func (s *Store) GetPullSyncCursor(ctx context.Context, sourceName string) (PullSyncCursor, bool, error) {
	sourceName = strings.TrimSpace(sourceName)
	if sourceName == "" {
		return PullSyncCursor{}, false, &ValidationError{Msg: "source_name must not be empty"}
	}
	var c PullSyncCursor
	err := s.reader.QueryRowContext(ctx, `
		SELECT source_name, cursor, last_synced_at, last_error, updated_at
		FROM pull_sync_cursors
		WHERE source_name = ?
	`, sourceName).Scan(&c.SourceName, &c.Cursor, &c.LastSyncedAt, &c.LastError, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PullSyncCursor{}, false, nil
	}
	if err != nil {
		return PullSyncCursor{}, false, fmt.Errorf("get pull sync cursor %q: %w", sourceName, err)
	}
	return c, true, nil
}

func (s *Store) ListPullSyncCursors(ctx context.Context) ([]PullSyncCursor, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT source_name, cursor, last_synced_at, last_error, updated_at
		FROM pull_sync_cursors
		ORDER BY source_name ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list pull sync cursors: %w", err)
	}
	defer rows.Close()

	out := []PullSyncCursor{}
	for rows.Next() {
		var c PullSyncCursor
		if err := rows.Scan(&c.SourceName, &c.Cursor, &c.LastSyncedAt, &c.LastError, &c.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan pull sync cursor: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pull sync cursors: %w", err)
	}
	return out, nil
}

func (s *Store) SavePullSyncCursorSuccess(ctx context.Context, sourceName, nextCursor string, syncedAt time.Time) error {
	sourceName = strings.TrimSpace(sourceName)
	if sourceName == "" {
		return &ValidationError{Msg: "source_name must not be empty"}
	}
	if syncedAt.IsZero() {
		syncedAt = time.Now().UTC()
	}
	ts := FormatTimestamp(syncedAt)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO pull_sync_cursors (source_name, cursor, last_synced_at, last_error, updated_at)
			VALUES (?, ?, ?, '', ?)
			ON CONFLICT(source_name) DO UPDATE SET
				cursor = excluded.cursor,
				last_synced_at = excluded.last_synced_at,
				last_error = '',
				updated_at = excluded.updated_at
		`, sourceName, nextCursor, ts, ts)
		if err != nil {
			return fmt.Errorf("save pull sync cursor %q: %w", sourceName, err)
		}
		return nil
	})
}

func (s *Store) RecordPullSyncError(ctx context.Context, sourceName, errMsg string, at time.Time) error {
	sourceName = strings.TrimSpace(sourceName)
	if sourceName == "" {
		return &ValidationError{Msg: "source_name must not be empty"}
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	ts := FormatTimestamp(at)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		// Intentionally preserves existing cursor and last_synced_at on conflict.
		_, err := tx.ExecContext(ctx, `
			INSERT INTO pull_sync_cursors (source_name, cursor, last_synced_at, last_error, updated_at)
			VALUES (?, '', '', ?, ?)
			ON CONFLICT(source_name) DO UPDATE SET
				last_error = excluded.last_error,
				updated_at = excluded.updated_at
		`, sourceName, errMsg, ts)
		if err != nil {
			return fmt.Errorf("record pull sync error %q: %w", sourceName, err)
		}
		return nil
	})
}

func (s *Store) HasPullSyncItem(ctx context.Context, sourceName, externalID string) (bool, error) {
	sourceName = strings.TrimSpace(sourceName)
	externalID = strings.TrimSpace(externalID)
	if sourceName == "" || externalID == "" {
		return false, &ValidationError{Msg: "source_name and external_id must not be empty"}
	}
	var exists bool
	err := s.reader.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM pull_sync_items
			WHERE source_name = ? AND external_id = ?
		)
	`, sourceName, externalID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check pull sync item (%q, %q): %w", sourceName, externalID, err)
	}
	return exists, nil
}

func (s *Store) GetPullSyncItem(ctx context.Context, sourceName, externalID string) (PullSyncItem, bool, error) {
	sourceName = strings.TrimSpace(sourceName)
	externalID = strings.TrimSpace(externalID)
	if sourceName == "" || externalID == "" {
		return PullSyncItem{}, false, &ValidationError{Msg: "source_name and external_id must not be empty"}
	}
	var item PullSyncItem
	err := s.reader.QueryRowContext(ctx, `
		SELECT source_name, external_id, asset_id, session_id, sha256, created_at
		FROM pull_sync_items
		WHERE source_name = ? AND external_id = ?
	`, sourceName, externalID).Scan(
		&item.SourceName, &item.ExternalID, &item.AssetID, &item.SessionID, &item.SHA256, &item.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return PullSyncItem{}, false, nil
	}
	if err != nil {
		return PullSyncItem{}, false, fmt.Errorf("get pull sync item (%q, %q): %w", sourceName, externalID, err)
	}
	return item, true, nil
}

func (s *Store) RecordPullSyncItem(ctx context.Context, item PullSyncItem) error {
	item.SourceName = strings.TrimSpace(item.SourceName)
	item.ExternalID = strings.TrimSpace(item.ExternalID)
	if item.SourceName == "" || item.ExternalID == "" {
		return &ValidationError{Msg: "source_name and external_id must not be empty"}
	}
	createdAt := strings.TrimSpace(item.CreatedAt)
	if createdAt == "" {
		createdAt = FormatTimestamp(time.Now().UTC())
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO pull_sync_items (source_name, external_id, asset_id, session_id, sha256, created_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(source_name, external_id) DO NOTHING
		`, item.SourceName, item.ExternalID, item.AssetID, item.SessionID, item.SHA256, createdAt)
		if err != nil {
			return fmt.Errorf("record pull sync item (%q, %q): %w", item.SourceName, item.ExternalID, err)
		}
		return nil
	})
}
