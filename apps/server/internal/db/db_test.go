package db

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"
)

func TestOpenSchemaIdempotentAndComplete(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "heard.db")

	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	var journalMode string
	if err := store.Writer().QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatalf("query journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("journal_mode = %q, want wal", journalMode)
	}

	var fk int
	if err := store.Writer().QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatalf("query foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Fatalf("foreign_keys = %d, want 1", fk)
	}

	if err := InitSchema(ctx, store.Writer()); err != nil {
		t.Fatalf("second InitSchema failed: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	store, err = Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("second Open failed: %v", err)
	}
	defer store.Close()

	requiredTables := []string{
		"sessions",
		"sessions_fts",
		"raw_recordings",
		"audio_assets",
		"transcript_segments",
		"raw_transcript_segments",
		"transcript_segments_fts",
		"semantic_chunks",
		"jobs",
		"speakers",
		"session_speakers",
		"edit_drafts",
		"search_index_state",
		"hotwords",
		"pull_sync_cursors",
		"pull_sync_items",
	}
	for _, tbl := range requiredTables {
		var name string
		err := store.Reader().QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, tbl).Scan(&name)
		if err != nil {
			t.Errorf("expected table %q to exist: %v", tbl, err)
		}
	}

	requiredIndexes := []string{
		"idx_sessions_time",
		"idx_sessions_client_id",
		"idx_sessions_kind",
		"idx_raw_recordings_status",
		"idx_raw_recordings_external",
		"idx_audio_assets_session_id",
		"idx_audio_assets_external",
		"idx_audio_assets_raw_recording_id",
		"idx_jobs_status_lease",
		"idx_jobs_asset_id",
		"idx_jobs_raw_recording_id",
		"idx_transcript_segments_session_start",
		"idx_transcript_segments_session_asset",
		"idx_raw_transcript_segments_session_asset",
		"idx_semantic_chunks_session_id",
		"idx_edit_drafts_session_status",
		"idx_pull_sync_items_session_id",
		"idx_pull_sync_items_raw_recording_id",
	}
	for _, idx := range requiredIndexes {
		var name string
		err := store.Reader().QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&name)
		if err != nil {
			t.Errorf("expected index %q to exist: %v", idx, err)
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, source_type, started_at, ended_at, created_at, updated_at)
		VALUES ('sess-check', 'desktop_macos', ?, ?, ?, ?)
	`, now, now, now, now); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, status, created_at)
		VALUES ('draft-bad', 'sess-check', 'update_todos', '{}', 'pending_review', ?)
	`, now); err == nil {
		t.Fatal("expected CHECK constraint to reject update_todos edit_type")
	}
}

func TestFTS5ChineseSearchAndTriggerSync(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "fts.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer store.Close()

	now := time.Now().UTC().Format(time.RFC3339)
	sessID := uuid.NewV7().String()

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, source_type, started_at, ended_at, created_at, updated_at)
		VALUES (?, 'desktop_macos', ?, ?, ?, ?)
	`, sessID, now, now, now, now); err != nil {
		t.Fatalf("insert session: %v", err)
	}

	segments := []struct {
		seq  int
		spk  string
		text string
	}{
		{0, "me", "今天的架构评审会讨论了腾讯云语音转写和声纹识别方案。"},
		{1, "spk_1", "我们决定在低配服务器上部署 Go 单体服务并启用 SQLite WAL 模式。"},
	}
	for _, seg := range segments {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES (?, ?, ?, 'left', ?, ?, ?, 0.98, ?)
		`, sessID, seg.seq, seg.spk, seg.seq*1000, (seg.seq+1)*1000, seg.text, now); err != nil {
			t.Fatalf("insert segment %d: %v", seg.seq, err)
		}
	}

	for _, query := range []string{"架构评审", "腾讯云语音", "声纹识别", "SQLite"} {
		var matchedSession, matchedText string
		err := store.Reader().QueryRowContext(ctx, `
			SELECT session_id, text
			FROM transcript_segments_fts
			WHERE transcript_segments_fts MATCH ?
		`, query).Scan(&matchedSession, &matchedText)
		if err != nil {
			t.Fatalf("FTS5 query %q failed: %v", query, err)
		}
		if matchedSession != sessID {
			t.Fatalf("FTS5 query %q matched session %q, want %q", query, matchedSession, sessID)
		}
	}

	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE transcript_segments SET text = '改用飞书会议纪要导出功能。' WHERE session_id = ? AND seq = 0
	`, sessID); err != nil {
		t.Fatalf("update segment: %v", err)
	}
	var count int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM transcript_segments_fts WHERE transcript_segments_fts MATCH '声纹识别'`).Scan(&count); err != nil {
		t.Fatalf("query old term: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected 0 hits for replaced term, got %d", count)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM transcript_segments_fts WHERE transcript_segments_fts MATCH '飞书会议'`).Scan(&count); err != nil {
		t.Fatalf("query new term: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 hit for updated term, got %d", count)
	}
}

func TestSQLiteWALConcurrentReadWriteStress(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "stress.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer store.Close()

	const (
		writers     = 8
		writesEach  = 25
		readers     = 8
		readsEach   = 50
	)

	errCh := make(chan error, writers*writesEach+readers*readsEach)
	var wg sync.WaitGroup

	for w := range writers {
		wg.Go(func() {
			for i := range writesEach {
				now := time.Now().UTC().Format(time.RFC3339Nano)
				id := fmt.Sprintf("sess-%d-%d-%s", w, i, uuid.NewV7().String())
				if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `
						INSERT INTO sessions (id, title, source_type, started_at, ended_at, created_at, updated_at)
						VALUES (?, ?, 'desktop_macos', ?, ?, ?, ?)
					`, id, fmt.Sprintf("Meeting %d-%d", w, i), now, now, now, now)
					return err
				}); err != nil {
					errCh <- fmt.Errorf("writer %d iter %d: %w", w, i, err)
					return
				}
			}
		})
	}

	for r := range readers {
		wg.Go(func() {
			for i := range readsEach {
				var count int
				if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&count); err != nil {
					errCh <- fmt.Errorf("reader %d iter %d: %w", r, i, err)
					return
				}
			}
		})
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Errorf("concurrent stress error: %v", err)
	}

	var total int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&total); err != nil {
		t.Fatalf("final count: %v", err)
	}
	if total != writers*writesEach {
		t.Fatalf("sessions count = %d, want %d", total, writers*writesEach)
	}
}

func TestConcurrentColdOpenInitSchema(t *testing.T) {
	ctx := t.Context()
	const (
		trials       = 20
		simultaneous = 8
	)

	for trial := range trials {
		dbPath := filepath.Join(t.TempDir(), fmt.Sprintf("cold-%d.db", trial))
		start := make(chan struct{})
		stores := make([]*Store, simultaneous)
		errs := make([]error, simultaneous)

		var wg sync.WaitGroup
		for i := range simultaneous {
			wg.Go(func() {
				<-start
				stores[i], errs[i] = Open(ctx, dbPath)
			})
		}
		close(start)
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				for _, s := range stores {
					if s != nil {
						_ = s.Close()
					}
				}
				t.Fatalf("trial %d opener %d failed: %v", trial, i, err)
			}
		}

		var stateCount int
		if err := stores[0].Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM search_index_state`).Scan(&stateCount); err != nil {
			t.Fatalf("trial %d count search_index_state: %v", trial, err)
		}
		for _, s := range stores {
			_ = s.Close()
		}
		if stateCount != 1 {
			t.Fatalf("trial %d search_index_state count = %d, want 1", trial, stateCount)
		}
	}
}

func TestBuildDSN(t *testing.T) {
	tests := []struct {
		name       string
		absPath    string
		wantPrefix string
	}{
		{
			name:       "unix absolute",
			absPath:    "/tmp/heard.db",
			wantPrefix: "file:///tmp/heard.db",
		},
		{
			name:       "unix spaces and chinese",
			absPath:    "/tmp/dir with space/中文/heard.db",
			wantPrefix: "file:///tmp/dir%20with%20space/%E4%B8%AD%E6%96%87/heard.db",
		},
		{
			name:       "windows uppercase drive backslash",
			absPath:    `C:\dir\heard.db`,
			wantPrefix: "file:///C:/dir/heard.db",
		},
		{
			name:       "windows lowercase drive backslash spaces chinese",
			absPath:    `c:\dir with space\中文\heard.db`,
			wantPrefix: "file:///c:/dir%20with%20space/%E4%B8%AD%E6%96%87/heard.db",
		},
		{
			name:       "windows uppercase drive forward slash spaces chinese",
			absPath:    "C:/dir with space/中文/heard.db",
			wantPrefix: "file:///C:/dir%20with%20space/%E4%B8%AD%E6%96%87/heard.db",
		},
		{
			name:       "windows unc backslash",
			absPath:    `\\server\share\heard.db`,
			wantPrefix: "file:////server/share/heard.db",
		},
		{
			name:       "windows unc spaces chinese",
			absPath:    `\\server\share with space\中文\heard.db`,
			wantPrefix: "file:////server/share%20with%20space/%E4%B8%AD%E6%96%87/heard.db",
		},
		{
			name:       "windows unc forward slash",
			absPath:    "//server/share/heard.db",
			wantPrefix: "file:////server/share/heard.db",
		},
		{
			name:       "windows verbatim long path",
			absPath:    `\\?\C:\dir\heard.db`,
			wantPrefix: "file:///%5C%5C%3F%5CC:%5Cdir%5Cheard.db",
		},
	}

	for _, tc := range tests {
		for _, write := range []bool{true, false} {
			mode := "read"
			if write {
				mode = "write"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				dsn := buildDSN(tc.absPath, write)
				prefix, rawQuery, ok := strings.Cut(dsn, "?")
				if !ok {
					t.Fatalf("buildDSN(%q, %v) = %q, missing query", tc.absPath, write, dsn)
				}
				if prefix != tc.wantPrefix {
					t.Fatalf("buildDSN(%q, %v) prefix = %q, want %q", tc.absPath, write, prefix, tc.wantPrefix)
				}

				parsed, err := url.Parse(dsn)
				if err != nil {
					t.Fatalf("url.Parse(%q) failed: %v", dsn, err)
				}
				if parsed.Scheme != "file" {
					t.Fatalf("scheme = %q, want file", parsed.Scheme)
				}
				if parsed.Host != "" {
					t.Fatalf("host = %q, want empty authority for SQLite URI", parsed.Host)
				}

				q, err := url.ParseQuery(rawQuery)
				if err != nil {
					t.Fatalf("url.ParseQuery(%q) failed: %v", rawQuery, err)
				}
				pragmas := q["_pragma"]
				wantPragmas := []string{"foreign_keys(ON)", "busy_timeout(5000)"}
				if write {
					wantPragmas = append(wantPragmas, "synchronous(NORMAL)")
					if got := q.Get("_txlock"); got != "immediate" {
						t.Fatalf("_txlock = %q, want immediate", got)
					}
				} else {
					wantPragmas = append(wantPragmas, "query_only(ON)")
					if got := q.Get("_txlock"); got != "" {
						t.Fatalf("_txlock = %q, want empty for reader", got)
					}
				}
				if !slices.Equal(pragmas, wantPragmas) {
					t.Fatalf("_pragma = %v, want %v", pragmas, wantPragmas)
				}
			})
		}
	}
}

func TestBuildDSNSQLiteURIValidation(t *testing.T) {
	ctx := t.Context()

	brokenDB, err := sql.Open("sqlite", "file://C:/nonexistent-heard-dir/heard.db?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open broken URI: %v", err)
	}
	err = brokenDB.PingContext(ctx)
	_ = brokenDB.Close()
	if err == nil || !strings.Contains(err.Error(), "invalid uri authority") {
		t.Fatalf("expected broken authority URI to fail with invalid uri authority, got: %v", err)
	}

	paths := []struct {
		name      string
		path      string
		isNetwork bool
	}{
		{name: "windows drive uppercase", path: `C:\nonexistent-heard-dir\sub\heard.db`},
		{name: "windows drive lowercase spaces chinese", path: `c:\nonexistent heard\中文\heard.db`},
		{name: "windows drive forward slash", path: "C:/nonexistent heard/中文/heard.db"},
		{name: "windows verbatim long path", path: `\\?\C:\nonexistent-heard-dir\sub\heard.db`},
		{name: "windows unc", path: `\\nonexistent-heard-host\share\heard.db`, isNetwork: true},
	}

	for _, tc := range paths {
		t.Run(tc.name, func(t *testing.T) {
			if tc.isNetwork && runtime.GOOS == "windows" {
				t.Skip("skip live UNC open on Windows to avoid SMB network timeout")
			}
			for _, write := range []bool{true, false} {
				dsn := buildDSN(tc.path, write) + "&mode=ro"
				conn, err := sql.Open("sqlite", dsn)
				if err != nil {
					t.Fatalf("sql.Open(%q): %v", dsn, err)
				}
				err = conn.PingContext(ctx)
				_ = conn.Close()
				if err != nil && strings.Contains(err.Error(), "invalid uri authority") {
					t.Fatalf("SQLite rejected URI authority for %q: %v", dsn, err)
				}
			}
		})
	}
}

func TestOpenPathWithSpacesAndChinese(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "dir with space", "中文目录", "heard.db")

	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, created_at, updated_at)
		VALUES ('sess-unicode', '中文会议记录', 'desktop_windows', ?, ?, ?, ?)
	`, now, now, now, now); err != nil {
		_ = store.Close()
		t.Fatalf("insert session: %v", err)
	}

	if _, err := store.Reader().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, created_at, updated_at)
		VALUES ('sess-ro-fail', 'should fail', 'desktop_windows', ?, ?, ?, ?)
	`, now, now, now, now); err == nil {
		_ = store.Close()
		t.Fatal("expected reader connection to reject writes")
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	reopened, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer reopened.Close()

	var title string
	if err := reopened.Reader().QueryRowContext(ctx, `SELECT title FROM sessions WHERE id = 'sess-unicode'`).Scan(&title); err != nil {
		t.Fatalf("read persisted session after reopen: %v", err)
	}
	if title != "中文会议记录" {
		t.Fatalf("title = %q, want %q", title, "中文会议记录")
	}
}

func TestInitSchemaCleansNonPrimaryLegacyAudioAssets(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "legacy-role.db")

	// Start from a full schema, then simulate a pre-PR-06 DB whose audio_assets had a non-primary role row.
	initStore, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("initial Open: %v", err)
	}
	legacyRole := strings.Join([]string{"back", "up"}, "")
	if _, err := initStore.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, created_at, updated_at)
		VALUES ('s-legacy', 'Legacy', 'manual_import', '2026-12-01T10:00:00Z', '2026-12-01T10:01:00Z', '2026-12-01T10:01:00Z', '2026-12-01T10:01:00Z');
		DROP TABLE audio_assets;
		CREATE TABLE audio_assets (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			session_client_id TEXT,
			chunk_index INTEGER NOT NULL DEFAULT 0,
			is_final_chunk INTEGER NOT NULL DEFAULT 1,
			role TEXT NOT NULL,
			source_type TEXT NOT NULL,
			source_app TEXT NOT NULL DEFAULT '',
			device_name TEXT NOT NULL DEFAULT '',
			channel_layout TEXT NOT NULL,
			sample_rate_hz INTEGER NOT NULL DEFAULT 0,
			codec TEXT NOT NULL DEFAULT '',
			started_at TEXT NOT NULL,
			ended_at TEXT NOT NULL,
			duration_ms INTEGER NOT NULL DEFAULT 0,
			sha256 TEXT NOT NULL UNIQUE,
			archive_sha256 TEXT NOT NULL DEFAULT '',
			byte_size INTEGER NOT NULL,
			storage_path TEXT NOT NULL,
			original_filename TEXT NOT NULL DEFAULT '',
			meta_json TEXT NOT NULL,
			asr_done INTEGER NOT NULL DEFAULT 0,
			correction_done INTEGER NOT NULL DEFAULT 0,
			external_source TEXT NOT NULL DEFAULT '',
			external_id TEXT NOT NULL DEFAULT '',
			source_offset_ms INTEGER NOT NULL DEFAULT 0,
			source_end_ms INTEGER NOT NULL DEFAULT 0,
			active_spans_json TEXT NOT NULL DEFAULT '',
			raw_recording_id TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		);
	`); err != nil {
		_ = initStore.Close()
		t.Fatalf("seed legacy audio_assets table: %v", err)
	}
	if _, err := initStore.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES
			('a-primary', 's-legacy', 'primary', 'manual_import', 'mono_mixed', '2026-12-01T10:00:00Z', '2026-12-01T10:01:00Z', 'sha-p', 100, 'archive/2026/12/p.ogg', '{}', '2026-12-01T10:01:00Z'),
			('a-legacy', 's-legacy', ?, 'manual_import', 'mono_mixed', '2026-12-01T10:00:00Z', '2026-12-01T10:01:00Z', 'sha-b', 100, 'archive/2026/12/b.ogg', '{}', '2026-12-01T10:01:00Z')
	`, legacyRole); err != nil {
		_ = initStore.Close()
		t.Fatalf("seed legacy audio_assets rows: %v", err)
	}
	if err := initStore.Close(); err != nil {
		t.Fatalf("close initial store: %v", err)
	}

	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open migrated db: %v", err)
	}
	defer store.Close()

	var primaryCount, nonPrimaryCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets WHERE role = 'primary'`).Scan(&primaryCount); err != nil {
		t.Fatalf("count primary: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets WHERE role != 'primary'`).Scan(&nonPrimaryCount); err != nil {
		t.Fatalf("count non-primary: %v", err)
	}
	if primaryCount != 1 || nonPrimaryCount != 0 {
		t.Fatalf("got primary=%d nonPrimary=%d, want (1, 0)", primaryCount, nonPrimaryCount)
	}
}

func TestSessionsFTSBackfillAndTriggers(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "sessions-fts-migrate.db")

	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("initial Open: %v", err)
	}
	now := "2026-12-15T10:00:00Z"
	// Simulate a pre-migration DB without sessions_fts or its triggers.
	if _, err := store.Writer().ExecContext(ctx, `
		DROP TRIGGER IF EXISTS sessions_fts_ai;
		DROP TRIGGER IF EXISTS sessions_fts_ad;
		DROP TRIGGER IF EXISTS sessions_fts_au;
		DROP TABLE IF EXISTS sessions_fts;
		INSERT INTO sessions (id, title, summary, key_conclusions_json, source_type, started_at, ended_at, status, created_at, updated_at)
		VALUES ('s-legacy-fts', '年度战略复盘', '探讨了海外市场渠道拓展计划', '["确立东南亚试点预算"]', 'desktop_macos', ?, ?, 'done', ?, ?);
	`, now, now, now, now); err != nil {
		_ = store.Close()
		t.Fatalf("seed legacy db without sessions_fts: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	// Reopen should create sessions_fts, install triggers, and backfill existing rows idempotently.
	migrated, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open migrated db: %v", err)
	}
	defer migrated.Close()

	for _, term := range []string{"战略复盘", "海外市场", "东南亚试点"} {
		var cnt int
		if err := migrated.Reader().QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM sessions_fts
			JOIN sessions s ON s.rowid = sessions_fts.rowid
			WHERE sessions_fts MATCH ? AND s.id = 's-legacy-fts'
		`, `"`+term+`"`).Scan(&cnt); err != nil {
			t.Fatalf("query backfilled sessions_fts %q: %v", term, err)
		}
		if cnt != 1 {
			t.Fatalf("backfilled sessions_fts %q count = %d, want 1", term, cnt)
		}
	}

	// Idempotent second InitSchema must not duplicate FTS entries.
	if err := InitSchema(ctx, migrated.Writer()); err != nil {
		t.Fatalf("second InitSchema: %v", err)
	}
	var docCount int
	if err := migrated.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions_fts WHERE sessions_fts MATCH '"战略复盘"'`).Scan(&docCount); err != nil {
		t.Fatalf("query after idempotent init: %v", err)
	}
	if docCount != 1 {
		t.Fatalf("docCount after idempotent InitSchema = %d, want 1", docCount)
	}

	// Verify UPDATE trigger replaces old terms with new terms.
	if _, err := migrated.Writer().ExecContext(ctx, `
		UPDATE sessions
		SET title = '新季度供应链复盘', summary = '聚焦芯片备货周期', key_conclusions_json = '["锁定主芯片产能"]'
		WHERE id = 's-legacy-fts'
	`); err != nil {
		t.Fatalf("update session metadata: %v", err)
	}
	for _, oldTerm := range []string{"战略复盘", "海外市场", "东南亚试点"} {
		var cnt int
		if err := migrated.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions_fts WHERE sessions_fts MATCH ?`, `"`+oldTerm+`"`).Scan(&cnt); err != nil {
			t.Fatalf("query stale term %q: %v", oldTerm, err)
		}
		if cnt != 0 {
			t.Fatalf("stale term %q count = %d, want 0", oldTerm, cnt)
		}
	}
	for _, newTerm := range []string{"供应链复盘", "芯片备货", "主芯片产能"} {
		var cnt int
		if err := migrated.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions_fts WHERE sessions_fts MATCH ?`, `"`+newTerm+`"`).Scan(&cnt); err != nil {
			t.Fatalf("query updated term %q: %v", newTerm, err)
		}
		if cnt != 1 {
			t.Fatalf("updated term %q count = %d, want 1", newTerm, cnt)
		}
	}

	// Verify DELETE trigger removes FTS entry.
	if _, err := migrated.Writer().ExecContext(ctx, `DELETE FROM sessions WHERE id = 's-legacy-fts'`); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	var afterDel int
	if err := migrated.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions_fts WHERE sessions_fts MATCH '"供应链复盘"'`).Scan(&afterDel); err != nil {
		t.Fatalf("query after delete: %v", err)
	}
	if afterDel != 0 {
		t.Fatalf("after delete count = %d, want 0", afterDel)
	}
}

func TestEditDraftsSchemaMigrationAddsKindAndTags(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "edit-drafts-migrate.db")

	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("initial Open: %v", err)
	}
	now := "2026-12-15T10:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, status, created_at, updated_at)
		VALUES ('s-draft-mig', 'Draft Mig', 'desktop_macos', ?, ?, 'done', ?, ?);
		DROP TABLE edit_drafts;
		CREATE TABLE edit_drafts (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			edit_type TEXT NOT NULL CHECK (edit_type IN ('rename_speaker', 'update_summary', 'update_title')),
			payload_json TEXT NOT NULL,
			diff_preview TEXT NOT NULL DEFAULT '',
			reason TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL CHECK (status IN ('pending_review', 'approved', 'rejected')),
			source TEXT NOT NULL DEFAULT 'external',
			base_snapshot TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			reviewed_at TEXT
		);
		INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
		VALUES ('d-old-1', 's-draft-mig', 'update_title', '{"title":"Old"}', 'a -> b', 'keep', 'pending_review', 'external', '', ?);
	`, now, now, now, now, now); err != nil {
		_ = store.Close()
		t.Fatalf("seed legacy edit_drafts: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	migrated, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open migrated db: %v", err)
	}
	defer migrated.Close()

	var preserved int
	if err := migrated.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM edit_drafts WHERE id = 'd-old-1'`).Scan(&preserved); err != nil {
		t.Fatalf("count preserved draft: %v", err)
	}
	if preserved != 1 {
		t.Fatalf("preserved draft count = %d, want 1", preserved)
	}

	for _, et := range []string{"update_kind", "update_tags"} {
		if _, err := migrated.Writer().ExecContext(ctx, `
			INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, status, created_at)
			VALUES (?, 's-draft-mig', ?, '{}', 'pending_review', ?)
		`, "d-"+et, et, now); err != nil {
			t.Fatalf("insert migrated edit_type %s failed: %v", et, err)
		}
	}
	if _, err := migrated.Writer().ExecContext(ctx, `
		INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, status, created_at)
		VALUES ('d-invalid', 's-draft-mig', 'update_todos', '{}', 'pending_review', ?)
	`, now); err == nil {
		t.Fatal("expected CHECK constraint to still reject invalid edit_type")
	}
}

func TestStoreBackupToIntegrityPermissionsAndGuards(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "heard.db")
	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := FormatTimestamp(time.Now().UTC())
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, status, created_at, updated_at)
		VALUES ('sess-bak-1', '热备份校验会话', 'manual_import', ?, ?, 'done', ?, ?)
	`, now, now, now, now); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	if err := store.BackupTo(ctx, dbPath); err == nil {
		t.Fatal("expected BackupTo to reject overwriting live database")
	}

	if runtime.GOOS != "windows" {
		linkTarget := filepath.Join(dir, "outside.db")
		linkPath := filepath.Join(dir, "link.db")
		if err := os.Symlink(linkTarget, linkPath); err == nil {
			if err := store.BackupTo(ctx, linkPath); err == nil {
				t.Fatal("expected BackupTo to reject symlink destination")
			}
		}
	}

	destPath := filepath.Join(dir, "backups", "heard-backup-test.db")
	if err := store.BackupTo(ctx, destPath); err != nil {
		t.Fatalf("BackupTo: %v", err)
	}

	info, err := os.Stat(destPath)
	if err != nil {
		t.Fatalf("stat backup: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("backup file mode = %04o, want 0600", info.Mode().Perm())
	}

	checkDB, err := sql.Open("sqlite", buildDSN(destPath, false))
	if err != nil {
		t.Fatalf("open backup db: %v", err)
	}
	defer checkDB.Close()

	var integrity string
	if err := checkDB.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil {
		t.Fatalf("PRAGMA integrity_check: %v", err)
	}
	if !strings.EqualFold(integrity, "ok") {
		t.Fatalf("PRAGMA integrity_check = %q, want ok", integrity)
	}

	var title string
	if err := checkDB.QueryRowContext(ctx, `SELECT title FROM sessions WHERE id = 'sess-bak-1'`).Scan(&title); err != nil {
		t.Fatalf("read backed-up session: %v", err)
	}
	if title != "热备份校验会话" {
		t.Fatalf("backed-up title = %q, want 热备份校验会话", title)
	}
}

func TestPerfBackupToConcurrentReadersP95LatencyAndIntegrity(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := Open(ctx, filepath.Join(dir, "perf-backup.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := FormatTimestamp(time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC))
	blob := make([]byte, 512*4)
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		for s := range 80 {
			sid := fmt.Sprintf("perf-s-%03d", s)
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, summary, created_at, updated_at)
				VALUES (?, ?, 'desktop_macos', ?, ?, 1800000, 'done', '性能压测摘要内容', ?, ?)
			`, sid, fmt.Sprintf("周会 #%d", s), now, now, now, now); err != nil {
				return err
			}
			for i := range 40 {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
					VALUES (?, '', ?, 'spk_0', 'mixed', ?, ?, '讨论低配小盘服务端在线热备份与并发读延迟优化方案。', 0.95, ?)
				`, sid, i, i*5000, (i+1)*5000, now); err != nil {
					return err
				}
			}
			for c := range 4 {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
					VALUES (?, ?, ?, ?, ?, '["spk_0"]', '并发热备份压测语义块', 'emb-test', 512, ?, ?)
				`, fmt.Sprintf("ch-%03d-%d", s, c), sid, c, c*30000, (c+1)*30000, blob, now); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed perf db: %v", err)
	}

	stopLoad := make(chan struct{})
	var (
		latMu     sync.Mutex
		latencies []time.Duration
		readErrs  atomic.Int64
		wg        sync.WaitGroup
	)

	for r := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stopLoad:
					return
				default:
				}
				sid := fmt.Sprintf("perf-s-%03d", (worker*17+i)%80)
				start := time.Now()
				var cnt int
				err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM transcript_segments WHERE session_id = ?`, sid).Scan(&cnt)
				d := time.Since(start)
				if err != nil {
					readErrs.Add(1)
					continue
				}
				latMu.Lock()
				latencies = append(latencies, d)
				latMu.Unlock()
			}
		}(r)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopLoad:
				return
			default:
			}
			_ = store.WriteTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = 'perf-s-000'`, FormatTimestamp(time.Now().UTC()))
				return err
			})
			time.Sleep(5 * time.Millisecond)
		}
	}()

	time.Sleep(20 * time.Millisecond)
	backupPath := filepath.Join(dir, "backups", "perf-hot-backup.db")
	backupStart := time.Now()
	backupErr := store.BackupTo(ctx, backupPath)
	backupElapsed := time.Since(backupStart)

	close(stopLoad)
	wg.Wait()

	if backupErr != nil {
		t.Fatalf("BackupTo under concurrent load failed: %v", backupErr)
	}
	if errs := readErrs.Load(); errs > 0 {
		t.Fatalf("concurrent reader encountered %d errors during BackupTo", errs)
	}
	if len(latencies) == 0 {
		t.Fatal("expected concurrent reader latency samples")
	}

	slices.Sort(latencies)
	p95Idx := min(len(latencies)-1, int(float64(len(latencies))*0.95))
	p95 := latencies[p95Idx]
	t.Logf("VACUUM INTO hot backup: backup_elapsed=%v, reader_samples=%d, concurrent_read_p95=%v (gate < 50ms)",
		backupElapsed, len(latencies), p95)

	if p95 >= 50*time.Millisecond {
		t.Fatalf("concurrent reader p95 latency %v >= 50ms during VACUUM INTO", p95)
	}

	if err := verifySQLiteIntegrity(context.Background(), backupPath); err != nil {
		t.Fatalf("backup integrity check failed: %v", err)
	}
}

func TestStoreBackupToStagesInPrivate0700DirEvenIn0755Parent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits are not enforced on Windows")
	}
	ctx := t.Context()
	dir := t.TempDir()
	store, err := Open(ctx, filepath.Join(dir, "heard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := FormatTimestamp(time.Now().UTC())
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, status, created_at, updated_at)
		VALUES ('s-priv', '私密会议', 'desktop_macos', ?, ?, 'done', ?, ?)
	`, now, now, now, now); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	parentDir := filepath.Join(dir, "shared-0755-backups")
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		t.Fatalf("mkdir parent: %v", err)
	}
	if err := os.Chmod(parentDir, 0o755); err != nil {
		t.Fatalf("chmod parent 0755: %v", err)
	}

	destPath := filepath.Join(parentDir, "heard-backup-20261220T120000.000Z.db")
	stopScan := make(chan struct{})
	var leakedPerm atomic.Uint32
	var scanWg sync.WaitGroup
	scanWg.Go(func() {
		for {
			select {
			case <-stopScan:
				return
			default:
			}
			entries, err := os.ReadDir(parentDir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				info, err := os.Lstat(filepath.Join(parentDir, e.Name()))
				if err != nil {
					continue
				}
				if perm := uint32(info.Mode().Perm()); perm&0o077 != 0 {
					leakedPerm.Store(perm)
				}
			}
		}
	})

	backupErr := store.BackupTo(ctx, destPath)
	close(stopScan)
	scanWg.Wait()

	if backupErr != nil {
		t.Fatalf("BackupTo: %v", backupErr)
	}
	if got := leakedPerm.Load(); got != 0 {
		t.Fatalf("observed world/group-accessible entry in parent backup dir during VACUUM INTO: %04o", got)
	}
	entries, err := os.ReadDir(parentDir)
	if err != nil {
		t.Fatalf("readdir parent: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(destPath) {
		t.Fatalf("expected only final backup file left in parentDir, got %d entries", len(entries))
	}
	info, err := os.Stat(destPath)
	if err != nil {
		t.Fatalf("stat final backup: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("final backup mode = %04o, want 0600", info.Mode().Perm())
	}
}

func TestSaveAssetEchoMetricsIsOrderIndependentAndIdempotent(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "echo-rollup.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	ts := FormatTimestamp(now)
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, status, created_at, updated_at)
		VALUES ('s-multi', '多片会话', 'desktop_macos', ?, ?, 'processing', ?, ?)
	`, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, chunk_index, role, source_type, channel_layout, started_at, ended_at, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES
			('a-chunk0', 's-multi', 0, 'primary', 'desktop_macos', 'dual_me_remote', ?, ?, 'sha-c0', 100, '', '{}', ?),
			('a-chunk1', 's-multi', 1, 'primary', 'desktop_macos', 'dual_me_remote', ?, ?, 'sha-c1', 100, '', '{}', ?)
	`, ts, ts, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed assets: %v", err)
	}

	// Chunk 1 finishes first with severe echo.
	if err := store.SaveAssetEchoMetrics(ctx, "s-multi", "a-chunk1", AssetEchoMetrics{
		EchoDetected:        true,
		EchoSegmentsRemoved: 3,
		EchoBleedRatio:      0.75,
	}, now); err != nil {
		t.Fatalf("SaveAssetEchoMetrics chunk1: %v", err)
	}

	// Chunk 0 finishes second with zero echo: MUST NOT overwrite chunk 1's echo metrics!
	if err := store.SaveAssetEchoMetrics(ctx, "s-multi", "a-chunk0", AssetEchoMetrics{
		EchoDetected:        false,
		EchoSegmentsRemoved: 0,
		EchoBleedRatio:      0,
	}, now.Add(time.Second)); err != nil {
		t.Fatalf("SaveAssetEchoMetrics chunk0: %v", err)
	}

	// Retrying chunk 1 with the same metrics MUST be idempotent (no double-counting).
	if err := store.SaveAssetEchoMetrics(ctx, "s-multi", "a-chunk1", AssetEchoMetrics{
		EchoDetected:        true,
		EchoSegmentsRemoved: 3,
		EchoBleedRatio:      0.75,
	}, now.Add(2*time.Second)); err != nil {
		t.Fatalf("retry SaveAssetEchoMetrics chunk1: %v", err)
	}

	flags, err := store.GetSessionQualityFlags(ctx, "s-multi")
	if err != nil {
		t.Fatalf("GetSessionQualityFlags: %v", err)
	}
	if !flags.EchoDetected || flags.EchoSegmentsRemoved != 3 || flags.EchoBleedRatio != 0.75 {
		t.Fatalf("unexpected rolled-up session echo flags: %+v", flags)
	}
}
