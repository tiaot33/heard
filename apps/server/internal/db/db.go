package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct {
	writer *sql.DB
	reader *sql.DB
	path   string
}

func Open(ctx context.Context, path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("database path must not be empty")
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve db path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		return nil, fmt.Errorf("create db directory: %w", err)
	}

	writerDSN := buildDSN(absPath, true)
	writer, err := sql.Open("sqlite", writerDSN)
	if err != nil {
		return nil, fmt.Errorf("open sqlite writer: %w", err)
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)

	if err := configureWriter(ctx, writer); err != nil {
		_ = writer.Close()
		return nil, err
	}

	if err := InitSchema(ctx, writer); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("initialize schema: %w", err)
	}

	readerDSN := buildDSN(absPath, false)
	reader, err := sql.Open("sqlite", readerDSN)
	if err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("open sqlite reader: %w", err)
	}
	maxReaders := max(4, runtime.NumCPU())
	reader.SetMaxOpenConns(maxReaders)
	reader.SetMaxIdleConns(maxReaders)

	if err := reader.PingContext(ctx); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return nil, fmt.Errorf("ping sqlite reader: %w", err)
	}

	return &Store{
		writer: writer,
		reader: reader,
		path:   absPath,
	}, nil
}

func buildDSN(absPath string, write bool) string {
	q := url.Values{}
	q.Add("_pragma", "foreign_keys(ON)")
	q.Add("_pragma", "busy_timeout(5000)")
	if write {
		q.Add("_pragma", "synchronous(NORMAL)")
		q.Set("_txlock", "immediate")
	} else {
		q.Add("_pragma", "query_only(ON)")
	}
	u := url.URL{
		Scheme:   "file",
		Path:     sqliteURIPath(absPath),
		RawQuery: q.Encode(),
	}
	return u.String()
}

func sqliteURIPath(absPath string) string {
	if strings.HasPrefix(absPath, `\\?\`) {
		return "/" + absPath
	}
	p := filepath.ToSlash(absPath)
	if isWindowsDrivePath(p) {
		return "/" + strings.ReplaceAll(p, `\`, "/")
	}
	if strings.HasPrefix(p, `\\`) {
		return strings.ReplaceAll(p, `\`, "/")
	}
	if !strings.HasPrefix(p, "/") {
		return "/" + p
	}
	return p
}

func isWindowsDrivePath(p string) bool {
	return len(p) >= 3 &&
		((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z')) &&
		p[1] == ':' &&
		(p[2] == '/' || p[2] == '\\')
}

func configureWriter(ctx context.Context, db *sql.DB) error {
	for _, stmt := range []string{
		"PRAGMA busy_timeout=5000",
		"PRAGMA foreign_keys=ON",
		"PRAGMA synchronous=NORMAL",
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("exec %s: %w", stmt, err)
		}
	}

	// PRAGMA journal_mode=WAL can return SQLITE_BUSY on concurrent cold DB init.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var journalMode string
		err := db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&journalMode)
		if err == nil {
			if !strings.EqualFold(journalMode, "wal") {
				return fmt.Errorf("expected WAL journal mode, got %q", journalMode)
			}
			return nil
		}
		if !isSQLiteBusy(err) || time.Now().After(deadline) {
			return fmt.Errorf("enable WAL mode: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("enable WAL mode: %w", ctx.Err())
		case <-time.After(15 * time.Millisecond):
		}
	}
}

func isSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "database is locked")
}

func (s *Store) Writer() *sql.DB { return s.writer }
func (s *Store) Reader() *sql.DB { return s.reader }
func (s *Store) Path() string    { return s.path }

func (s *Store) Close() error {
	return errors.Join(s.reader.Close(), s.writer.Close())
}

func (s *Store) WriteTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin write tx: %w", err)
	}
	if err := fn(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit write tx: %w", err)
	}
	return nil
}

const (
	SessionKindMeeting      = "meeting"
	SessionKindConversation = "conversation"
	SessionKindVoiceNote    = "voice_note"
	SessionKindMediaOrNoise = "media_or_noise"
)

func IsValidSessionKind(kind string) bool {
	switch kind {
	case SessionKindMeeting, SessionKindConversation, SessionKindVoiceNote, SessionKindMediaOrNoise:
		return true
	default:
		return false
	}
}

func IsMeetingSourceApp(sourceApp string) bool {
	switch strings.ToLower(strings.TrimSpace(sourceApp)) {
	case "tencent_meeting", "feishu", "dingtalk", "wechat", "zoom", "teams", "browser", "meet", "webex":
		return true
	default:
		return false
	}
}

type SpeechSegment struct {
	StartMs int64 `json:"start_ms"`
	EndMs   int64 `json:"end_ms"`
}

type SpeechSpanMap struct {
	OrigStartMs int64 `json:"orig_start_ms"`
	OrigEndMs   int64 `json:"orig_end_ms"`
	ClipStartMs int64 `json:"clip_start_ms"`
	ClipEndMs   int64 `json:"clip_end_ms"`
}

func SQLSubsecExpr(col string) string {
	afterDot := "substr(" + col + ", instr(" + col + ", '.') + 1)"
	return "CASE WHEN instr(" + col + ", '.') > 0 THEN rtrim(substr(" + afterDot + ", 1, " +
		"CASE WHEN instr(" + afterDot + ", '+') > 0 THEN instr(" + afterDot + ", '+') - 1 " +
		"WHEN instr(" + afterDot + ", '-') > 0 THEN instr(" + afterDot + ", '-') - 1 " +
		"WHEN instr(" + afterDot + ", 'Z') > 0 THEN instr(" + afterDot + ", 'Z') - 1 " +
		"ELSE length(" + afterDot + ") END), '0') ELSE '' END"
}

func SplitTimestampSecFrac(t time.Time) (int64, string) {
	u := t.UTC()
	ns := u.Nanosecond()
	if ns == 0 {
		return u.Unix(), ""
	}
	return u.Unix(), strings.TrimRight(fmt.Sprintf("%09d", ns), "0")
}

func ComputeWallClockRFC3339(sessionStartedAt string, offsetMs int64) string {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(sessionStartedAt))
	if err != nil {
		return ""
	}
	if offsetMs < 0 {
		offsetMs = 0
	}
	return t.UTC().Add(time.Duration(offsetMs) * time.Millisecond).Format(time.RFC3339Nano)
}

type Job struct {
	ID             string `json:"id"`
	SessionID      string `json:"session_id"`
	AssetID        string `json:"asset_id"`
	RawRecordingID string `json:"raw_recording_id,omitempty"`
	JobType        string `json:"job_type"`
	Status         string `json:"status"`
	Stage          string `json:"stage"`
	Attempts       int    `json:"attempts"`
	MaxAttempts    int    `json:"max_attempts"`
	LeaseUntil     string `json:"lease_until,omitempty"`
	LeaseToken     string `json:"-"`
	LastError      string `json:"last_error,omitempty"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
}

func (s *Store) GetJob(ctx context.Context, jobID string) (Job, error) {
	var (
		j          Job
		leaseUntil sql.NullString
	)
	err := s.reader.QueryRowContext(ctx, `
		SELECT id, COALESCE(session_id, ''), COALESCE(asset_id, ''), COALESCE(raw_recording_id, ''),
		       job_type, status, stage,
		       attempts, max_attempts, lease_until, lease_token, last_error, created_at, updated_at
		FROM jobs
		WHERE id = ?
	`, jobID).Scan(
		&j.ID, &j.SessionID, &j.AssetID, &j.RawRecordingID,
		&j.JobType, &j.Status, &j.Stage,
		&j.Attempts, &j.MaxAttempts, &leaseUntil, &j.LeaseToken, &j.LastError, &j.CreatedAt, &j.UpdatedAt,
	)
	if err != nil {
		return Job{}, err
	}
	if leaseUntil.Valid {
		j.LeaseUntil = leaseUntil.String
	}
	return j, nil
}
