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
	PullSyncItemStatusSynced  = "synced"
	PullSyncItemStatusDeleted = "deleted"
)

var ErrPullSyncCursorConflict = errors.New("pull sync cursor updated concurrently")

type PullSyncCursor struct {
	SourceName   string `json:"source_name"`
	Cursor       string `json:"cursor"`
	LastSyncedAt string `json:"last_synced_at,omitempty"`
	LastError    string `json:"last_error,omitempty"`
	Version      int64  `json:"version"`
	UpdatedAt    string `json:"updated_at"`
}

type PullSyncItem struct {
	SourceName     string `json:"source_name"`
	ExternalID     string `json:"external_id"`
	AssetID        string `json:"asset_id,omitempty"`
	SessionID      string `json:"session_id,omitempty"`
	RawRecordingID string `json:"raw_recording_id,omitempty"`
	SHA256         string `json:"sha256,omitempty"`
	Status         string `json:"status,omitempty"`
	CreatedAt      string `json:"created_at"`
}

func (s *Store) GetPullSyncCursor(ctx context.Context, sourceName string) (PullSyncCursor, bool, error) {
	sourceName = strings.TrimSpace(sourceName)
	if sourceName == "" {
		return PullSyncCursor{}, false, &ValidationError{Msg: "source_name must not be empty"}
	}
	var c PullSyncCursor
	err := s.reader.QueryRowContext(ctx, `
		SELECT source_name, cursor, last_synced_at, last_error, version, updated_at
		FROM pull_sync_cursors
		WHERE source_name = ?
	`, sourceName).Scan(&c.SourceName, &c.Cursor, &c.LastSyncedAt, &c.LastError, &c.Version, &c.UpdatedAt)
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
		SELECT source_name, cursor, last_synced_at, last_error, version, updated_at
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
		if err := rows.Scan(&c.SourceName, &c.Cursor, &c.LastSyncedAt, &c.LastError, &c.Version, &c.UpdatedAt); err != nil {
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
			INSERT INTO pull_sync_cursors (source_name, cursor, last_synced_at, last_error, version, updated_at)
			VALUES (?, ?, ?, '', 1, ?)
			ON CONFLICT(source_name) DO UPDATE SET
				cursor = excluded.cursor,
				last_synced_at = excluded.last_synced_at,
				last_error = '',
				version = pull_sync_cursors.version + 1,
				updated_at = excluded.updated_at
		`, sourceName, nextCursor, ts, ts)
		if err != nil {
			return fmt.Errorf("save pull sync cursor %q: %w", sourceName, err)
		}
		return nil
	})
}

func (s *Store) CompareAndSwapPullSyncCursor(ctx context.Context, sourceName string, expectedVersion int64, nextCursor string, syncedAt time.Time) (int64, error) {
	sourceName = strings.TrimSpace(sourceName)
	if sourceName == "" {
		return 0, &ValidationError{Msg: "source_name must not be empty"}
	}
	if expectedVersion < 0 {
		return 0, &ValidationError{Msg: "expectedVersion must be >= 0"}
	}
	if syncedAt.IsZero() {
		syncedAt = time.Now().UTC()
	}
	ts := FormatTimestamp(syncedAt)

	var newVersion int64
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var (
			res sql.Result
			err error
		)
		if expectedVersion == 0 {
			res, err = tx.ExecContext(ctx, `
				INSERT INTO pull_sync_cursors (source_name, cursor, last_synced_at, last_error, version, updated_at)
				VALUES (?, ?, ?, '', 1, ?)
				ON CONFLICT(source_name) DO UPDATE SET
					cursor = excluded.cursor,
					last_synced_at = excluded.last_synced_at,
					last_error = '',
					version = pull_sync_cursors.version + 1,
					updated_at = excluded.updated_at
				WHERE pull_sync_cursors.version = 0
			`, sourceName, nextCursor, ts, ts)
		} else {
			res, err = tx.ExecContext(ctx, `
				UPDATE pull_sync_cursors
				SET cursor = ?, last_synced_at = ?, last_error = '', version = version + 1, updated_at = ?
				WHERE source_name = ? AND version = ?
			`, nextCursor, ts, ts, sourceName, expectedVersion)
		}
		if err != nil {
			return fmt.Errorf("compare-and-swap pull sync cursor %q: %w", sourceName, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("rows affected for pull sync cursor %q: %w", sourceName, err)
		}
		if affected == 0 {
			return ErrPullSyncCursorConflict
		}
		newVersion = expectedVersion + 1
		return nil
	})
	if err != nil {
		return 0, err
	}
	return newVersion, nil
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
		_, err := tx.ExecContext(ctx, `
			INSERT INTO pull_sync_cursors (source_name, cursor, last_synced_at, last_error, version, updated_at)
			VALUES (?, '', '', ?, 0, ?)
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

func (s *Store) RecordPullSyncErrorIfVersion(ctx context.Context, sourceName string, expectedVersion int64, errMsg string, at time.Time) error {
	sourceName = strings.TrimSpace(sourceName)
	if sourceName == "" {
		return &ValidationError{Msg: "source_name must not be empty"}
	}
	if expectedVersion < 0 {
		return &ValidationError{Msg: "expectedVersion must be >= 0"}
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	ts := FormatTimestamp(at)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		if expectedVersion == 0 {
			_, err = tx.ExecContext(ctx, `
				INSERT INTO pull_sync_cursors (source_name, cursor, last_synced_at, last_error, version, updated_at)
				VALUES (?, '', '', ?, 0, ?)
				ON CONFLICT(source_name) DO UPDATE SET
					last_error = excluded.last_error,
					updated_at = excluded.updated_at
				WHERE pull_sync_cursors.version = 0
			`, sourceName, errMsg, ts)
		} else {
			_, err = tx.ExecContext(ctx, `
				UPDATE pull_sync_cursors
				SET last_error = ?, updated_at = ?
				WHERE source_name = ? AND version = ?
			`, errMsg, ts, sourceName, expectedVersion)
		}
		if err != nil {
			return fmt.Errorf("record pull sync error %q: %w", sourceName, err)
		}
		return nil
	})
}

func (s *Store) HasPullSyncItem(ctx context.Context, sourceName, externalID string) (bool, error) {
	sourceName = strings.TrimSpace(sourceName)
	if sourceName == "" || strings.TrimSpace(externalID) == "" {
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
		return false, fmt.Errorf("check pull sync item for %q: %w", sourceName, err)
	}
	return exists, nil
}

func (s *Store) GetPullSyncItem(ctx context.Context, sourceName, externalID string) (PullSyncItem, bool, error) {
	sourceName = strings.TrimSpace(sourceName)
	if sourceName == "" || strings.TrimSpace(externalID) == "" {
		return PullSyncItem{}, false, &ValidationError{Msg: "source_name and external_id must not be empty"}
	}
	var item PullSyncItem
	err := s.reader.QueryRowContext(ctx, `
		SELECT source_name, external_id, asset_id, session_id, raw_recording_id, sha256, status, created_at
		FROM pull_sync_items
		WHERE source_name = ? AND external_id = ?
	`, sourceName, externalID).Scan(
		&item.SourceName, &item.ExternalID, &item.AssetID, &item.SessionID, &item.RawRecordingID, &item.SHA256, &item.Status, &item.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return PullSyncItem{}, false, nil
	}
	if err != nil {
		return PullSyncItem{}, false, fmt.Errorf("get pull sync item for %q: %w", sourceName, err)
	}
	return item, true, nil
}

func (s *Store) RecordPullSyncItem(ctx context.Context, item PullSyncItem) error {
	item.SourceName = strings.TrimSpace(item.SourceName)
	if item.SourceName == "" || strings.TrimSpace(item.ExternalID) == "" {
		return &ValidationError{Msg: "source_name and external_id must not be empty"}
	}
	createdAt := strings.TrimSpace(item.CreatedAt)
	if createdAt == "" {
		createdAt = FormatTimestamp(time.Now().UTC())
	}
	status := strings.TrimSpace(item.Status)
	if status == "" {
		status = PullSyncItemStatusSynced
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO pull_sync_items (source_name, external_id, asset_id, session_id, raw_recording_id, sha256, status, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(source_name, external_id) DO NOTHING
		`, item.SourceName, item.ExternalID, item.AssetID, item.SessionID, item.RawRecordingID, item.SHA256, status, createdAt)
		if err != nil {
			return fmt.Errorf("record pull sync item for %q: %w", item.SourceName, err)
		}
		return nil
	})
}
