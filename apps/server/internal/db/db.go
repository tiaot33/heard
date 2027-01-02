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
	ID                  string  `json:"job_id"`
	SessionID           string  `json:"session_id"`
	SessionTitle        string  `json:"session_title,omitempty"`
	AssetID             string  `json:"asset_id"`
	RawRecordingID      string  `json:"raw_recording_id,omitempty"`
	JobType             string  `json:"job_type"`
	Status              string  `json:"status"`
	Stage               string  `json:"stage"`
	FailedStage         string  `json:"failed_stage,omitempty"`
	Attempts            int     `json:"attempts"`
	MaxAttempts         int     `json:"max_attempts"`
	LeaseUntil          string  `json:"lease_until,omitempty"`
	LeaseToken          string  `json:"-"`
	LastError           string  `json:"last_error,omitempty"`
	EchoDetected        bool    `json:"echo_detected,omitzero"`
	EchoSegmentsRemoved int     `json:"echo_segments_removed,omitzero"`
	EchoBleedRatio      float64 `json:"echo_bleed_ratio,omitzero"`
	CreatedAt           string  `json:"created_at"`
	UpdatedAt           string  `json:"updated_at"`
}

func (s *Store) GetJob(ctx context.Context, jobID string) (Job, error) {
	var (
		j               Job
		leaseUntil      sql.NullString
		echoDetectedInt int
	)
	err := s.reader.QueryRowContext(ctx, `
		SELECT j.id, COALESCE(j.session_id, ''), COALESCE(s.title, ''), COALESCE(j.asset_id, ''), COALESCE(j.raw_recording_id, ''),
		       j.job_type, j.status, j.stage, j.failed_stage,
		       j.attempts, j.max_attempts, j.lease_until, j.lease_token, j.last_error,
		       COALESCE(s.echo_detected, 0), COALESCE(s.echo_segments_removed, 0), COALESCE(s.echo_bleed_ratio, 0),
		       j.created_at, j.updated_at
		FROM jobs j
		LEFT JOIN sessions s ON s.id = j.session_id
		WHERE j.id = ?
	`, jobID).Scan(
		&j.ID, &j.SessionID, &j.SessionTitle, &j.AssetID, &j.RawRecordingID,
		&j.JobType, &j.Status, &j.Stage, &j.FailedStage,
		&j.Attempts, &j.MaxAttempts, &leaseUntil, &j.LeaseToken, &j.LastError,
		&echoDetectedInt, &j.EchoSegmentsRemoved, &j.EchoBleedRatio,
		&j.CreatedAt, &j.UpdatedAt,
	)
	if err != nil {
		return Job{}, err
	}
	if leaseUntil.Valid {
		j.LeaseUntil = leaseUntil.String
	}
	j.EchoDetected = echoDetectedInt != 0
	return j, nil
}

type SessionQualityFlags struct {
	EchoDetected        bool
	EchoSegmentsRemoved int
	EchoBleedRatio      float64
	AudioPruned         bool
}

type AssetEchoMetrics struct {
	EchoDetected        bool
	EchoSegmentsRemoved int
	EchoBleedRatio      float64
}

func saveAssetEchoMetricsTx(ctx context.Context, tx *sql.Tx, sessionID, assetID string, metrics AssetEchoMetrics, nowStr string) error {
	detInt := 0
	if metrics.EchoDetected {
		detInt = 1
	}
	removed := max(0, metrics.EchoSegmentsRemoved)
	bleedRatio := min(1.0, max(0.0, metrics.EchoBleedRatio))

	if _, err := tx.ExecContext(ctx, `
		UPDATE audio_assets
		SET echo_detected = ?,
		    echo_segments_removed = ?,
		    echo_bleed_ratio = ?
		WHERE id = ? AND session_id = ?
	`, detInt, removed, bleedRatio, assetID, sessionID); err != nil {
		return fmt.Errorf("update asset echo metrics %s: %w", assetID, err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET echo_detected = COALESCE((SELECT MAX(echo_detected) FROM audio_assets WHERE session_id = ? AND role = 'primary'), 0),
		    echo_segments_removed = COALESCE((SELECT SUM(echo_segments_removed) FROM audio_assets WHERE session_id = ? AND role = 'primary'), 0),
		    echo_bleed_ratio = COALESCE((SELECT MAX(echo_bleed_ratio) FROM audio_assets WHERE session_id = ? AND role = 'primary'), 0),
		    updated_at = ?
		WHERE id = ?
	`, sessionID, sessionID, sessionID, nowStr, sessionID); err != nil {
		return fmt.Errorf("rollup session echo metrics %s: %w", sessionID, err)
	}
	return nil
}

func (s *Store) SaveAssetEchoMetrics(ctx context.Context, sessionID, assetID string, metrics AssetEchoMetrics, now time.Time) error {
	sessionID = strings.TrimSpace(sessionID)
	assetID = strings.TrimSpace(assetID)
	if sessionID == "" || assetID == "" {
		return &ValidationError{Msg: "session_id and asset_id are required"}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return saveAssetEchoMetricsTx(ctx, tx, sessionID, assetID, metrics, nowStr)
	})
}

func (s *Store) GetSessionQualityFlags(ctx context.Context, sessionID string) (SessionQualityFlags, error) {
	var (
		out         SessionQualityFlags
		echoDetInt  int
		prunedInt   int
	)
	err := s.reader.QueryRowContext(ctx, `
		SELECT echo_detected, echo_segments_removed, echo_bleed_ratio, audio_pruned
		FROM sessions
		WHERE id = ?
	`, sessionID).Scan(&echoDetInt, &out.EchoSegmentsRemoved, &out.EchoBleedRatio, &prunedInt)
	if err != nil {
		return SessionQualityFlags{}, err
	}
	out.EchoDetected = echoDetInt != 0
	out.AudioPruned = prunedInt != 0
	return out, nil
}

func (s *Store) GetAudioAssetPrunedMap(ctx context.Context, sessionID string) (map[string]bool, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, audio_pruned FROM audio_assets WHERE session_id = ?
	`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("query audio_assets pruned map: %w", err)
	}
	defer rows.Close()

	out := make(map[string]bool)
	for rows.Next() {
		var (
			id        string
			prunedInt int
		)
		if err := rows.Scan(&id, &prunedInt); err != nil {
			return nil, fmt.Errorf("scan audio_asset pruned flag: %w", err)
		}
		out[id] = prunedInt != 0
	}
	return out, rows.Err()
}

func (s *Store) IsAudioAssetPruned(ctx context.Context, assetID string) (bool, error) {
	var prunedInt int
	err := s.reader.QueryRowContext(ctx, `
		SELECT audio_pruned FROM audio_assets WHERE id = ?
	`, assetID).Scan(&prunedInt)
	if err != nil {
		return false, err
	}
	return prunedInt != 0, nil
}

// BackupTo creates a consistent online SQLite hot backup at destPath using VACUUM INTO.
// Safe under WAL mode with zero downtime: uses a dedicated SQLite read-snapshot connection
// so concurrent readers on s.reader and writers on s.writer are not starved, writes to a
// sibling temp path first, enforces 0600 permissions, verifies PRAGMA integrity_check == "ok",
// and atomically renames into destPath.
func (s *Store) BackupTo(ctx context.Context, destPath string) error {
	trimmed := strings.TrimSpace(destPath)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') {
		return &ValidationError{Msg: "backup destination path must not be empty"}
	}
	absDest, err := filepath.Abs(trimmed)
	if err != nil {
		return fmt.Errorf("resolve backup path: %w", err)
	}
	cleanDest := filepath.Clean(absDest)
	if cleanDest == filepath.Clean(s.path) {
		return &ValidationError{Msg: "backup destination must not overwrite the live database"}
	}

	destDir := filepath.Dir(cleanDest)
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return fmt.Errorf("create backup directory: %w", err)
	}
	if linfo, err := os.Lstat(cleanDest); err == nil {
		if linfo.Mode()&os.ModeSymlink != 0 {
			return &ValidationError{Msg: "backup destination must not be a symlink"}
		}
		if linfo.IsDir() {
			return &ValidationError{Msg: "backup destination must not be a directory"}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect backup destination: %w", err)
	}

	// Stage VACUUM INTO inside a private 0700 subdirectory of destDir so the temporary
	// database file is never readable by other local users even when destDir itself is 0755,
	// while keeping the final atomic os.Rename on the same filesystem.
	stageDir, err := os.MkdirTemp(destDir, ".heard-backup-stage-*")
	if err != nil {
		return fmt.Errorf("create private backup staging directory: %w", err)
	}
	defer os.RemoveAll(stageDir)
	if err := os.Chmod(stageDir, 0o700); err != nil {
		return fmt.Errorf("chmod backup staging directory: %w", err)
	}
	tmpPath := filepath.Join(stageDir, "snapshot.db")

	// Open a dedicated connection to the live DB without query_only so SQLite VACUUM INTO
	// takes an online WAL read snapshot without contending for s.writer's single pool slot
	// or blocking concurrent readers on s.reader.
	snapDSN := buildBackupSourceDSN(s.path)
	snapDB, err := sql.Open("sqlite", snapDSN)
	if err != nil {
		return fmt.Errorf("open sqlite backup connection: %w", err)
	}
	snapDB.SetMaxOpenConns(1)
	defer snapDB.Close()

	if _, err := snapDB.ExecContext(ctx, `VACUUM INTO ?`, tmpPath); err != nil {
		return fmt.Errorf("sqlite VACUUM INTO backup: %w", err)
	}

	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return fmt.Errorf("chmod backup temp file: %w", err)
	}

	if err := verifySQLiteIntegrity(ctx, tmpPath); err != nil {
		return fmt.Errorf("verify backup integrity: %w", err)
	}

	if err := os.Rename(tmpPath, cleanDest); err != nil {
		return fmt.Errorf("finalize backup file: %w", err)
	}
	if err := os.Chmod(cleanDest, 0o600); err != nil {
		return fmt.Errorf("chmod backup file: %w", err)
	}
	return nil
}

func buildBackupSourceDSN(absPath string) string {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(10000)")
	u := url.URL{
		Scheme:   "file",
		Path:     sqliteURIPath(absPath),
		RawQuery: q.Encode(),
	}
	return u.String()
}

func verifySQLiteIntegrity(ctx context.Context, dbPath string) error {
	dsn := buildDSN(dbPath, false)
	checkDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open backup for verification: %w", err)
	}
	checkDB.SetMaxOpenConns(1)
	defer checkDB.Close()

	var result string
	if err := checkDB.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&result); err != nil {
		return fmt.Errorf("run PRAGMA integrity_check: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(result), "ok") {
		return fmt.Errorf("unexpected integrity_check result %q", result)
	}
	return nil
}
