package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"
)

func TestOpenMigrationsIdempotentAndSchemaComplete(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "heard.db")

	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	// Verify WAL mode and pragmas.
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

	// Re-running Migrate and reopening must be idempotent.
	if err := Migrate(ctx, store.Writer()); err != nil {
		t.Fatalf("second Migrate failed: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	store, err = Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("second Open failed: %v", err)
	}
	defer store.Close()

	var migCount int
	if err := store.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&migCount); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if migCount != len(migrations) {
		t.Fatalf("schema_migrations count = %d, want %d", migCount, len(migrations))
	}

	// Verify all 8 core tables + FTS5 virtual table exist.
	requiredTables := []string{
		"sessions",
		"audio_assets",
		"transcript_segments",
		"transcript_segments_fts",
		"semantic_chunks",
		"jobs",
		"speakers",
		"session_speakers",
		"edit_drafts",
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
		"idx_audio_assets_session_id",
		"idx_jobs_status_lease",
		"idx_transcript_segments_session_start",
		"idx_semantic_chunks_session_id",
		"idx_edit_drafts_session_status",
	}
	for _, idx := range requiredIndexes {
		var name string
		err := store.Reader().QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&name)
		if err != nil {
			t.Errorf("expected index %q to exist: %v", idx, err)
		}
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

	// Verify CJK trigram search matches Chinese substrings.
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

	// Verify UPDATE trigger updates FTS5 index.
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

func TestConcurrentColdOpenMigrations(t *testing.T) {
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

		var migCount int
		if err := stores[0].Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&migCount); err != nil {
			t.Fatalf("trial %d count schema_migrations: %v", trial, err)
		}
		for _, s := range stores {
			_ = s.Close()
		}
		if migCount != len(migrations) {
			t.Fatalf("trial %d schema_migrations count = %d, want %d", trial, migCount, len(migrations))
		}
	}
}
