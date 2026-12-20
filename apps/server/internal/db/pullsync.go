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
	PullSyncItemStatusFailed  = "failed"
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
	LastError      string `json:"last_error,omitempty"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at,omitempty"`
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
		SELECT source_name, external_id, asset_id, session_id, raw_recording_id, sha256, status, last_error, created_at, updated_at
		FROM pull_sync_items
		WHERE source_name = ? AND external_id = ?
	`, sourceName, externalID).Scan(
		&item.SourceName, &item.ExternalID, &item.AssetID, &item.SessionID, &item.RawRecordingID, &item.SHA256, &item.Status, &item.LastError, &item.CreatedAt, &item.UpdatedAt,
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
	updatedAt := strings.TrimSpace(item.UpdatedAt)
	if updatedAt == "" {
		updatedAt = createdAt
	}
	status := strings.TrimSpace(item.Status)
	if status == "" {
		status = PullSyncItemStatusSynced
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO pull_sync_items (source_name, external_id, asset_id, session_id, raw_recording_id, sha256, status, last_error, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(source_name, external_id) DO NOTHING
		`, item.SourceName, item.ExternalID, item.AssetID, item.SessionID, item.RawRecordingID, item.SHA256, status, item.LastError, createdAt, updatedAt)
		if err != nil {
			return fmt.Errorf("record pull sync item for %q: %w", item.SourceName, err)
		}
		return nil
	})
}

func (s *Store) RecordPullSyncFailedItem(ctx context.Context, sourceName, externalID, sha256Hex, errMsg string, at time.Time) error {
	sourceName = strings.TrimSpace(sourceName)
	if sourceName == "" || strings.TrimSpace(externalID) == "" {
		return &ValidationError{Msg: "source_name and external_id must not be empty"}
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	ts := FormatTimestamp(at)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO pull_sync_items (source_name, external_id, asset_id, session_id, raw_recording_id, sha256, status, last_error, created_at, updated_at)
			VALUES (?, ?, '', '', '', ?, ?, ?, ?, ?)
			ON CONFLICT(source_name, external_id) DO UPDATE SET
				sha256 = CASE WHEN excluded.sha256 != '' THEN excluded.sha256 ELSE pull_sync_items.sha256 END,
				status = excluded.status,
				last_error = excluded.last_error,
				updated_at = excluded.updated_at
			WHERE pull_sync_items.status = ?
		`, sourceName, externalID, sha256Hex, PullSyncItemStatusFailed, errMsg, ts, ts, PullSyncItemStatusFailed)
		if err != nil {
			return fmt.Errorf("record failed pull sync item for %q: %w", sourceName, err)
		}
		return nil
	})
}

func (s *Store) ListPullSyncItems(ctx context.Context, sourceName, status string, limit int) ([]PullSyncItem, error) {
	sourceName = strings.TrimSpace(sourceName)
	status = strings.TrimSpace(status)
	if status != "" && status != PullSyncItemStatusSynced && status != PullSyncItemStatusDeleted && status != PullSyncItemStatusFailed {
		return nil, &ValidationError{Msg: fmt.Sprintf("invalid pull sync item status %q (expected synced, deleted, or failed)", status)}
	}
	if limit <= 0 {
		limit = DefaultJobsListLimit
	}
	limit = min(limit, MaxJobsListLimit)

	var (
		sqlBuf strings.Builder
		args   []any
	)
	sqlBuf.WriteString(`
		SELECT source_name, external_id, asset_id, session_id, raw_recording_id, sha256, status, last_error, created_at, updated_at
		FROM pull_sync_items
		WHERE 1 = 1
	`)
	if sourceName != "" {
		sqlBuf.WriteString(` AND source_name = ?`)
		args = append(args, sourceName)
	}
	if status != "" {
		sqlBuf.WriteString(` AND status = ?`)
		args = append(args, status)
	}
	sqlBuf.WriteString(` ORDER BY COALESCE(NULLIF(updated_at, ''), created_at) DESC, external_id ASC LIMIT ?`)
	args = append(args, limit)

	rows, err := s.reader.QueryContext(ctx, sqlBuf.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list pull sync items: %w", err)
	}
	defer rows.Close()

	out := []PullSyncItem{}
	for rows.Next() {
		var item PullSyncItem
		if err := rows.Scan(
			&item.SourceName, &item.ExternalID, &item.AssetID, &item.SessionID, &item.RawRecordingID,
			&item.SHA256, &item.Status, &item.LastError, &item.CreatedAt, &item.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan pull sync item: %w", err)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pull sync items: %w", err)
	}
	return out, nil
}

func (s *Store) CountPullSyncItemsByStatus(ctx context.Context, sourceName string) (deletedCount int, failedCount int, err error) {
	sourceName = strings.TrimSpace(sourceName)
	if sourceName == "" {
		return 0, 0, &ValidationError{Msg: "source_name must not be empty"}
	}
	err = s.reader.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN status = ? THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = ? THEN 1 ELSE 0 END), 0)
		FROM pull_sync_items
		WHERE source_name = ?
	`, PullSyncItemStatusDeleted, PullSyncItemStatusFailed, sourceName).Scan(&deletedCount, &failedCount)
	if err != nil {
		return 0, 0, fmt.Errorf("count pull sync items for %q: %w", sourceName, err)
	}
	return deletedCount, failedCount, nil
}

// ClearPullSyncItems removes tombstones (status='deleted') or quarantined items (status='failed')
// for sourceName (optionally scoped to a single externalID) so they can be re-pulled on demand.
func (s *Store) ClearPullSyncItems(ctx context.Context, sourceName, externalID, status string) (int64, error) {
	sourceName = strings.TrimSpace(sourceName)
	if sourceName == "" {
		return 0, &ValidationError{Msg: "source_name must not be empty"}
	}
	status = strings.TrimSpace(status)
	if status == "" {
		status = PullSyncItemStatusDeleted
	}
	if status != PullSyncItemStatusDeleted && status != PullSyncItemStatusFailed {
		return 0, &ValidationError{Msg: fmt.Sprintf("invalid clear status %q (expected deleted or failed)", status)}
	}

	var cleared int64
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var (
			res sql.Result
			err error
		)
		if externalID != "" {
			res, err = tx.ExecContext(ctx, `
				DELETE FROM pull_sync_items
				WHERE source_name = ? AND external_id = ? AND status = ?
			`, sourceName, externalID, status)
		} else {
			res, err = tx.ExecContext(ctx, `
				DELETE FROM pull_sync_items
				WHERE source_name = ? AND status = ?
			`, sourceName, status)
		}
		if err != nil {
			return fmt.Errorf("clear pull sync %s items for %q: %w", status, sourceName, err)
		}
		cleared, err = res.RowsAffected()
		return err
	})
	if err != nil {
		return 0, err
	}
	return cleared, nil
}
