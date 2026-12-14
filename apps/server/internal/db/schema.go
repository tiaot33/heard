package db

import (
	"context"
	"database/sql"
	"fmt"
)

const schemaTablesSQL = `
CREATE TABLE IF NOT EXISTS sessions (
	id TEXT PRIMARY KEY,
	session_client_id TEXT,
	title TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL DEFAULT 'meeting' CHECK (kind IN ('meeting', 'conversation', 'voice_note', 'media_or_noise')),
	source_recording_id TEXT NOT NULL DEFAULT '',
	source_type TEXT NOT NULL,
	source_app TEXT NOT NULL DEFAULT '',
	device_name TEXT NOT NULL DEFAULT '',
	started_at TEXT NOT NULL,
	ended_at TEXT NOT NULL,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	primary_asset_id TEXT,
	status TEXT NOT NULL DEFAULT 'queued',
	summary TEXT NOT NULL DEFAULT '',
	key_conclusions_json TEXT NOT NULL DEFAULT '[]',
	tags_json TEXT NOT NULL DEFAULT '[]',
	stats_json TEXT NOT NULL DEFAULT '{}',
	timestamp_trusted INTEGER NOT NULL DEFAULT 1,
	duplicate_of_session_id TEXT NOT NULL DEFAULT '',
	dedup_dismissed INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS raw_recordings (
	id TEXT PRIMARY KEY,
	sha256 TEXT NOT NULL UNIQUE,
	storage_path TEXT NOT NULL,
	byte_size INTEGER NOT NULL,
	original_filename TEXT NOT NULL DEFAULT '',
	source_type TEXT NOT NULL,
	source_app TEXT NOT NULL DEFAULT '',
	device_name TEXT NOT NULL DEFAULT '',
	channel_layout TEXT NOT NULL,
	sample_rate_hz INTEGER NOT NULL DEFAULT 0,
	codec TEXT NOT NULL DEFAULT '',
	started_at TEXT NOT NULL,
	ended_at TEXT NOT NULL,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	title_hint TEXT NOT NULL DEFAULT '',
	tags_json TEXT NOT NULL DEFAULT '[]',
	meta_json TEXT NOT NULL,
	external_source TEXT NOT NULL DEFAULT '',
	external_id TEXT NOT NULL DEFAULT '',
	timestamp_trusted INTEGER NOT NULL DEFAULT 1,
	status TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'processing', 'done', 'failed')),
	episode_count INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS audio_assets (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	session_client_id TEXT,
	chunk_index INTEGER NOT NULL DEFAULT 0,
	is_final_chunk INTEGER NOT NULL DEFAULT 1,
	role TEXT NOT NULL CHECK (role IN ('primary', 'backup')),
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
	speech_map_json TEXT NOT NULL DEFAULT '',
	active_spans_json TEXT NOT NULL DEFAULT '',
	raw_recording_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS transcript_segments (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	asset_id TEXT NOT NULL DEFAULT '',
	seq INTEGER NOT NULL,
	speaker_label TEXT NOT NULL DEFAULT '',
	channel TEXT NOT NULL DEFAULT '',
	start_ms INTEGER NOT NULL,
	end_ms INTEGER NOT NULL,
	text TEXT NOT NULL,
	corrected_text TEXT NOT NULL DEFAULT '',
	confidence REAL NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);

CREATE VIEW IF NOT EXISTS transcript_segments_fts_source AS
SELECT id, COALESCE(NULLIF(corrected_text, ''), text) AS text, session_id, speaker_label
FROM transcript_segments;

CREATE VIRTUAL TABLE IF NOT EXISTS transcript_segments_fts USING fts5(
	text,
	session_id UNINDEXED,
	speaker_label UNINDEXED,
	content='transcript_segments_fts_source',
	content_rowid='id',
	tokenize='trigram'
);

CREATE TRIGGER IF NOT EXISTS transcript_segments_ai AFTER INSERT ON transcript_segments BEGIN
	INSERT INTO transcript_segments_fts(rowid, text, session_id, speaker_label)
	VALUES (new.id, COALESCE(NULLIF(new.corrected_text, ''), new.text), new.session_id, new.speaker_label);
END;

CREATE TRIGGER IF NOT EXISTS transcript_segments_ad AFTER DELETE ON transcript_segments BEGIN
	INSERT INTO transcript_segments_fts(transcript_segments_fts, rowid, text, session_id, speaker_label)
	VALUES ('delete', old.id, COALESCE(NULLIF(old.corrected_text, ''), old.text), old.session_id, old.speaker_label);
END;

CREATE TRIGGER IF NOT EXISTS transcript_segments_au AFTER UPDATE ON transcript_segments BEGIN
	INSERT INTO transcript_segments_fts(transcript_segments_fts, rowid, text, session_id, speaker_label)
	VALUES ('delete', old.id, COALESCE(NULLIF(old.corrected_text, ''), old.text), old.session_id, old.speaker_label);
	INSERT INTO transcript_segments_fts(rowid, text, session_id, speaker_label)
	VALUES (new.id, COALESCE(NULLIF(new.corrected_text, ''), new.text), new.session_id, new.speaker_label);
END;

CREATE TABLE IF NOT EXISTS semantic_chunks (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	chunk_index INTEGER NOT NULL,
	start_ms INTEGER NOT NULL,
	end_ms INTEGER NOT NULL,
	speaker_labels_json TEXT NOT NULL DEFAULT '[]',
	text TEXT NOT NULL,
	embedding_model TEXT NOT NULL DEFAULT '',
	embedding_dim INTEGER NOT NULL DEFAULT 0,
	embedding_blob BLOB,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS jobs (
	id TEXT PRIMARY KEY,
	session_id TEXT REFERENCES sessions(id) ON DELETE CASCADE,
	asset_id TEXT REFERENCES audio_assets(id) ON DELETE CASCADE,
	raw_recording_id TEXT REFERENCES raw_recordings(id) ON DELETE CASCADE,
	job_type TEXT NOT NULL,
	status TEXT NOT NULL CHECK (status IN ('queued', 'processing', 'done', 'failed')),
	stage TEXT NOT NULL DEFAULT '',
	attempts INTEGER NOT NULL DEFAULT 0,
	max_attempts INTEGER NOT NULL DEFAULT 3,
	lease_until TEXT,
	lease_token TEXT NOT NULL DEFAULT '',
	last_error TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	CHECK ((job_type = 'slice' AND raw_recording_id IS NOT NULL) OR (job_type != 'slice' AND session_id IS NOT NULL AND asset_id IS NOT NULL))
);

CREATE TABLE IF NOT EXISTS speakers (
	id TEXT PRIMARY KEY,
	display_name TEXT NOT NULL,
	is_self INTEGER NOT NULL DEFAULT 0,
	notes TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS session_speakers (
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	speaker_label TEXT NOT NULL,
	speaker_id TEXT REFERENCES speakers(id) ON DELETE SET NULL,
	display_name TEXT NOT NULL DEFAULT '',
	talk_duration_ms INTEGER NOT NULL DEFAULT 0,
	turn_count INTEGER NOT NULL DEFAULT 0,
	talk_ratio REAL NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (session_id, speaker_label)
);

CREATE TABLE IF NOT EXISTS edit_drafts (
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

CREATE TABLE IF NOT EXISTS search_index_state (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	chunk_version INTEGER NOT NULL DEFAULT 1,
	meta_version INTEGER NOT NULL DEFAULT 1
);
INSERT OR IGNORE INTO search_index_state (id, chunk_version, meta_version) VALUES (1, 1, 1);

CREATE TRIGGER IF NOT EXISTS search_idx_chunks_ai AFTER INSERT ON semantic_chunks BEGIN
	UPDATE search_index_state SET chunk_version = chunk_version + 1 WHERE id = 1;
END;
CREATE TRIGGER IF NOT EXISTS search_idx_chunks_au AFTER UPDATE ON semantic_chunks BEGIN
	UPDATE search_index_state SET chunk_version = chunk_version + 1 WHERE id = 1;
END;
CREATE TRIGGER IF NOT EXISTS search_idx_chunks_ad AFTER DELETE ON semantic_chunks BEGIN
	UPDATE search_index_state SET chunk_version = chunk_version + 1 WHERE id = 1;
END;

CREATE TRIGGER IF NOT EXISTS search_idx_sessions_ai AFTER INSERT ON sessions BEGIN
	UPDATE search_index_state SET meta_version = meta_version + 1 WHERE id = 1;
END;
CREATE TRIGGER IF NOT EXISTS search_idx_sessions_au AFTER UPDATE ON sessions BEGIN
	UPDATE search_index_state SET meta_version = meta_version + 1 WHERE id = 1;
END;
CREATE TRIGGER IF NOT EXISTS search_idx_sessions_ad AFTER DELETE ON sessions BEGIN
	UPDATE search_index_state SET meta_version = meta_version + 1 WHERE id = 1;
END;

CREATE TRIGGER IF NOT EXISTS search_idx_session_speakers_ai AFTER INSERT ON session_speakers BEGIN
	UPDATE search_index_state SET meta_version = meta_version + 1 WHERE id = 1;
END;
CREATE TRIGGER IF NOT EXISTS search_idx_session_speakers_au AFTER UPDATE ON session_speakers BEGIN
	UPDATE search_index_state SET meta_version = meta_version + 1 WHERE id = 1;
END;
CREATE TRIGGER IF NOT EXISTS search_idx_session_speakers_ad AFTER DELETE ON session_speakers BEGIN
	UPDATE search_index_state SET meta_version = meta_version + 1 WHERE id = 1;
END;

CREATE TRIGGER IF NOT EXISTS search_idx_speakers_ai AFTER INSERT ON speakers BEGIN
	UPDATE search_index_state SET meta_version = meta_version + 1 WHERE id = 1;
END;
CREATE TRIGGER IF NOT EXISTS search_idx_speakers_au AFTER UPDATE ON speakers BEGIN
	UPDATE search_index_state SET meta_version = meta_version + 1 WHERE id = 1;
END;
CREATE TRIGGER IF NOT EXISTS search_idx_speakers_ad AFTER DELETE ON speakers BEGIN
	UPDATE search_index_state SET meta_version = meta_version + 1 WHERE id = 1;
END;

CREATE TABLE IF NOT EXISTS hotwords (
	term TEXT PRIMARY KEY,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS pull_sync_cursors (
	source_name TEXT PRIMARY KEY,
	cursor TEXT NOT NULL DEFAULT '',
	last_synced_at TEXT NOT NULL DEFAULT '',
	last_error TEXT NOT NULL DEFAULT '',
	version INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS pull_sync_items (
	source_name TEXT NOT NULL,
	external_id TEXT NOT NULL,
	asset_id TEXT NOT NULL DEFAULT '',
	session_id TEXT NOT NULL DEFAULT '',
	raw_recording_id TEXT NOT NULL DEFAULT '',
	sha256 TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'synced' CHECK (status IN ('synced', 'deleted')),
	created_at TEXT NOT NULL,
	PRIMARY KEY (source_name, external_id)
);

`

const schemaIndexesSQL = `
CREATE INDEX IF NOT EXISTS idx_sessions_time ON sessions(started_at, ended_at);
CREATE INDEX IF NOT EXISTS idx_sessions_client_id ON sessions(session_client_id);
CREATE INDEX IF NOT EXISTS idx_sessions_kind ON sessions(kind);
CREATE INDEX IF NOT EXISTS idx_sessions_duplicate_of ON sessions(duplicate_of_session_id);
CREATE INDEX IF NOT EXISTS idx_raw_recordings_status ON raw_recordings(status);
CREATE INDEX IF NOT EXISTS idx_raw_recordings_external ON raw_recordings(external_source, external_id);
CREATE INDEX IF NOT EXISTS idx_audio_assets_session_id ON audio_assets(session_id);
CREATE INDEX IF NOT EXISTS idx_audio_assets_client_id ON audio_assets(session_client_id);
CREATE INDEX IF NOT EXISTS idx_audio_assets_external ON audio_assets(external_source, external_id);
CREATE INDEX IF NOT EXISTS idx_audio_assets_raw_recording_id ON audio_assets(raw_recording_id);
CREATE INDEX IF NOT EXISTS idx_transcript_segments_session_start ON transcript_segments(session_id, start_ms);
CREATE INDEX IF NOT EXISTS idx_transcript_segments_session_asset ON transcript_segments(session_id, asset_id);
CREATE INDEX IF NOT EXISTS idx_semantic_chunks_session_id ON semantic_chunks(session_id);
CREATE INDEX IF NOT EXISTS idx_jobs_status_lease ON jobs(status, lease_until);
CREATE INDEX IF NOT EXISTS idx_jobs_asset_id ON jobs(asset_id);
CREATE INDEX IF NOT EXISTS idx_jobs_raw_recording_id ON jobs(raw_recording_id);
CREATE INDEX IF NOT EXISTS idx_edit_drafts_session_status ON edit_drafts(session_id, status);
CREATE INDEX IF NOT EXISTS idx_pull_sync_items_session_id ON pull_sync_items(session_id);
CREATE INDEX IF NOT EXISTS idx_pull_sync_items_raw_recording_id ON pull_sync_items(raw_recording_id);
`

func InitSchema(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire schema connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin immediate schema tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if _, err := conn.ExecContext(ctx, schemaTablesSQL); err != nil {
		return fmt.Errorf("exec schema tables: %w", err)
	}

	if err := ensureSessionsColumns(ctx, conn); err != nil {
		return err
	}

	if _, err := conn.ExecContext(ctx, schemaIndexesSQL); err != nil {
		return fmt.Errorf("exec schema indexes: %w", err)
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit schema: %w", err)
	}
	committed = true
	return nil
}

func ensureSessionsColumns(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(sessions)`)
	if err != nil {
		return fmt.Errorf("inspect sessions table_info: %w", err)
	}
	existing := make(map[string]bool)
	for rows.Next() {
		var (
			cid        int
			name       string
			colType    string
			notNull    int
			dfltValue  sql.NullString
			primaryKey int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &primaryKey); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan sessions table_info: %w", err)
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate sessions table_info: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close sessions table_info: %w", err)
	}

	additions := []struct {
		name string
		ddl  string
	}{
		{
			name: "duplicate_of_session_id",
			ddl:  `ALTER TABLE sessions ADD COLUMN duplicate_of_session_id TEXT NOT NULL DEFAULT ''`,
		},
		{
			name: "dedup_dismissed",
			ddl:  `ALTER TABLE sessions ADD COLUMN dedup_dismissed INTEGER NOT NULL DEFAULT 0`,
		},
	}
	for _, col := range additions {
		if existing[col.name] {
			continue
		}
		if _, err := conn.ExecContext(ctx, col.ddl); err != nil {
			return fmt.Errorf("add sessions column %s: %w", col.name, err)
		}
	}
	return nil
}
