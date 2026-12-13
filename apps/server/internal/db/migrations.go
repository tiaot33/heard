package db

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

type migration struct {
	version int
	name    string
	sql     string
}

var migrations = []migration{
	{
		version: 1,
		name:    "initial_core_schema",
		sql: `
CREATE TABLE IF NOT EXISTS sessions (
	id TEXT PRIMARY KEY,
	session_client_id TEXT,
	title TEXT NOT NULL DEFAULT '',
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
	action_items_json TEXT NOT NULL DEFAULT '[]',
	tags_json TEXT NOT NULL DEFAULT '[]',
	stats_json TEXT NOT NULL DEFAULT '{}',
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
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS transcript_segments (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	seq INTEGER NOT NULL,
	speaker_label TEXT NOT NULL DEFAULT '',
	channel TEXT NOT NULL DEFAULT '',
	start_ms INTEGER NOT NULL,
	end_ms INTEGER NOT NULL,
	text TEXT NOT NULL,
	confidence REAL NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);

CREATE VIRTUAL TABLE IF NOT EXISTS transcript_segments_fts USING fts5(
	text,
	session_id UNINDEXED,
	speaker_label UNINDEXED,
	content='transcript_segments',
	content_rowid='id',
	tokenize='trigram'
);

CREATE TRIGGER IF NOT EXISTS transcript_segments_ai AFTER INSERT ON transcript_segments BEGIN
	INSERT INTO transcript_segments_fts(rowid, text, session_id, speaker_label)
	VALUES (new.id, new.text, new.session_id, new.speaker_label);
END;

CREATE TRIGGER IF NOT EXISTS transcript_segments_ad AFTER DELETE ON transcript_segments BEGIN
	INSERT INTO transcript_segments_fts(transcript_segments_fts, rowid, text, session_id, speaker_label)
	VALUES ('delete', old.id, old.text, old.session_id, old.speaker_label);
END;

CREATE TRIGGER IF NOT EXISTS transcript_segments_au AFTER UPDATE ON transcript_segments BEGIN
	INSERT INTO transcript_segments_fts(transcript_segments_fts, rowid, text, session_id, speaker_label)
	VALUES ('delete', old.id, old.text, old.session_id, old.speaker_label);
	INSERT INTO transcript_segments_fts(rowid, text, session_id, speaker_label)
	VALUES (new.id, new.text, new.session_id, new.speaker_label);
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
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	asset_id TEXT NOT NULL REFERENCES audio_assets(id) ON DELETE CASCADE,
	job_type TEXT NOT NULL,
	status TEXT NOT NULL CHECK (status IN ('queued', 'processing', 'done', 'failed')),
	stage TEXT NOT NULL DEFAULT '',
	attempts INTEGER NOT NULL DEFAULT 0,
	max_attempts INTEGER NOT NULL DEFAULT 3,
	lease_until TEXT,
	last_error TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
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
	edit_type TEXT NOT NULL CHECK (edit_type IN ('rename_speaker', 'update_summary', 'update_title', 'update_todos')),
	payload_json TEXT NOT NULL,
	diff_preview TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL CHECK (status IN ('pending_review', 'approved', 'rejected')),
	created_at TEXT NOT NULL,
	reviewed_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_sessions_time ON sessions(started_at, ended_at);
CREATE INDEX IF NOT EXISTS idx_sessions_client_id ON sessions(session_client_id);
CREATE INDEX IF NOT EXISTS idx_audio_assets_session_id ON audio_assets(session_id);
CREATE INDEX IF NOT EXISTS idx_audio_assets_client_id ON audio_assets(session_client_id);
CREATE INDEX IF NOT EXISTS idx_jobs_status_lease ON jobs(status, lease_until);
CREATE INDEX IF NOT EXISTS idx_jobs_asset_id ON jobs(asset_id);
CREATE INDEX IF NOT EXISTS idx_transcript_segments_session_start ON transcript_segments(session_id, start_ms);
CREATE INDEX IF NOT EXISTS idx_semantic_chunks_session_id ON semantic_chunks(session_id);
CREATE INDEX IF NOT EXISTS idx_edit_drafts_session_status ON edit_drafts(session_id, status);
`,
	},
	{
		version: 2,
		name:    "pipeline_hardening_columns",
		sql: `
ALTER TABLE audio_assets ADD COLUMN asr_done INTEGER NOT NULL DEFAULT 0;
ALTER TABLE transcript_segments ADD COLUMN asset_id TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN lease_token TEXT NOT NULL DEFAULT '';
ALTER TABLE edit_drafts ADD COLUMN source TEXT NOT NULL DEFAULT 'external';
CREATE INDEX IF NOT EXISTS idx_transcript_segments_session_asset ON transcript_segments(session_id, asset_id);
`,
	},
	{
		version: 3,
		name:    "search_index_state_and_draft_base_snapshot",
		sql: `
ALTER TABLE edit_drafts ADD COLUMN base_snapshot TEXT NOT NULL DEFAULT '';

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
`,
	},
	{
		version: 4,
		name:    "personal_hotwords",
		sql: `
CREATE TABLE IF NOT EXISTS hotwords (
	term TEXT PRIMARY KEY,
	created_at TEXT NOT NULL
);
`,
	},
	{
		version: 5,
		name:    "transcript_correction_two_layer",
		sql: `
ALTER TABLE transcript_segments ADD COLUMN corrected_text TEXT NOT NULL DEFAULT '';
ALTER TABLE audio_assets ADD COLUMN correction_done INTEGER NOT NULL DEFAULT 0;

DROP TRIGGER IF EXISTS transcript_segments_ai;
DROP TRIGGER IF EXISTS transcript_segments_ad;
DROP TRIGGER IF EXISTS transcript_segments_au;
DROP TABLE IF EXISTS transcript_segments_fts;
DROP VIEW IF EXISTS transcript_segments_fts_source;

CREATE VIEW transcript_segments_fts_source AS
SELECT id, COALESCE(NULLIF(corrected_text, ''), text) AS text, session_id, speaker_label
FROM transcript_segments;

CREATE VIRTUAL TABLE transcript_segments_fts USING fts5(
	text,
	session_id UNINDEXED,
	speaker_label UNINDEXED,
	content='transcript_segments_fts_source',
	content_rowid='id',
	tokenize='trigram'
);

CREATE TRIGGER transcript_segments_ai AFTER INSERT ON transcript_segments BEGIN
	INSERT INTO transcript_segments_fts(rowid, text, session_id, speaker_label)
	VALUES (new.id, COALESCE(NULLIF(new.corrected_text, ''), new.text), new.session_id, new.speaker_label);
END;

CREATE TRIGGER transcript_segments_ad AFTER DELETE ON transcript_segments BEGIN
	INSERT INTO transcript_segments_fts(transcript_segments_fts, rowid, text, session_id, speaker_label)
	VALUES ('delete', old.id, COALESCE(NULLIF(old.corrected_text, ''), old.text), old.session_id, old.speaker_label);
END;

CREATE TRIGGER transcript_segments_au AFTER UPDATE ON transcript_segments BEGIN
	INSERT INTO transcript_segments_fts(transcript_segments_fts, rowid, text, session_id, speaker_label)
	VALUES ('delete', old.id, COALESCE(NULLIF(old.corrected_text, ''), old.text), old.session_id, old.speaker_label);
	INSERT INTO transcript_segments_fts(rowid, text, session_id, speaker_label)
	VALUES (new.id, COALESCE(NULLIF(new.corrected_text, ''), new.text), new.session_id, new.speaker_label);
END;

INSERT INTO transcript_segments_fts(transcript_segments_fts) VALUES('rebuild');
`,
	},
	{
		version: 6,
		name:    "pull_sync_state_and_external_source",
		sql: `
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
	sha256 TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	PRIMARY KEY (source_name, external_id)
);

ALTER TABLE audio_assets ADD COLUMN external_source TEXT NOT NULL DEFAULT '';
ALTER TABLE audio_assets ADD COLUMN external_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN timestamp_trusted INTEGER NOT NULL DEFAULT 1;
CREATE INDEX IF NOT EXISTS idx_audio_assets_external ON audio_assets(external_source, external_id);
`,
	},
	{
		version: 7,
		name:    "pull_sync_items_status",
		sql: `
ALTER TABLE pull_sync_items ADD COLUMN status TEXT NOT NULL DEFAULT 'synced' CHECK (status IN ('synced', 'deleted'));
CREATE INDEX IF NOT EXISTS idx_pull_sync_items_session_id ON pull_sync_items(session_id);
`,
	},
	{
		version: 8,
		name:    "retire_update_todos_drafts",
		sql: `
UPDATE edit_drafts
SET status = 'rejected',
    reviewed_at = COALESCE(NULLIF(reviewed_at, ''), strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
WHERE edit_type = 'update_todos' AND status = 'pending_review';

CREATE TRIGGER IF NOT EXISTS reject_update_todos_drafts_insert
BEFORE INSERT ON edit_drafts
WHEN NEW.edit_type = 'update_todos'
BEGIN
	SELECT RAISE(ABORT, 'update_todos drafts are no longer supported');
END;

CREATE TRIGGER IF NOT EXISTS reject_update_todos_drafts_update
BEFORE UPDATE ON edit_drafts
WHEN NEW.edit_type = 'update_todos'
  AND (OLD.edit_type != 'update_todos' OR (NEW.status = 'pending_review' AND OLD.status != 'pending_review'))
BEGIN
	SELECT RAISE(ABORT, 'update_todos drafts are no longer supported');
END;
`,
	},
	{
		version: 9,
		name:    "lifelog_vad_kind_timeline",
		sql: `
ALTER TABLE sessions ADD COLUMN kind TEXT NOT NULL DEFAULT 'meeting' CHECK (kind IN ('meeting', 'conversation', 'voice_note', 'media_or_noise'));
ALTER TABLE sessions ADD COLUMN source_recording_id TEXT NOT NULL DEFAULT '';

ALTER TABLE audio_assets ADD COLUMN source_offset_ms INTEGER NOT NULL DEFAULT 0;
ALTER TABLE audio_assets ADD COLUMN source_end_ms INTEGER NOT NULL DEFAULT 0;
ALTER TABLE audio_assets ADD COLUMN speech_map_json TEXT NOT NULL DEFAULT '';
ALTER TABLE audio_assets ADD COLUMN active_spans_json TEXT NOT NULL DEFAULT '';
ALTER TABLE audio_assets ADD COLUMN raw_recording_id TEXT NOT NULL DEFAULT '';

ALTER TABLE pull_sync_items ADD COLUMN raw_recording_id TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_pull_sync_items_raw_recording_id ON pull_sync_items(raw_recording_id);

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

CREATE INDEX IF NOT EXISTS idx_raw_recordings_status ON raw_recordings(status);
CREATE INDEX IF NOT EXISTS idx_raw_recordings_external ON raw_recordings(external_source, external_id);
CREATE INDEX IF NOT EXISTS idx_sessions_kind ON sessions(kind);
CREATE INDEX IF NOT EXISTS idx_audio_assets_raw_recording_id ON audio_assets(raw_recording_id);

CREATE TABLE jobs_v9 (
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

INSERT INTO jobs_v9 (
	id, session_id, asset_id, raw_recording_id, job_type, status, stage,
	attempts, max_attempts, lease_until, lease_token, last_error, created_at, updated_at
)
SELECT id, session_id, asset_id, NULL, job_type, status, stage,
       attempts, max_attempts, lease_until, lease_token, last_error, created_at, updated_at
FROM jobs;

DROP TABLE jobs;
ALTER TABLE jobs_v9 RENAME TO jobs;

CREATE INDEX IF NOT EXISTS idx_jobs_status_lease ON jobs(status, lease_until);
CREATE INDEX IF NOT EXISTS idx_jobs_asset_id ON jobs(asset_id);
CREATE INDEX IF NOT EXISTS idx_jobs_raw_recording_id ON jobs(raw_recording_id);
`,
	},
}

func Migrate(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin immediate migration tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if _, err := conn.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			applied_at TEXT NOT NULL
		)
	`); err != nil {
		return fmt.Errorf("create schema_migrations table: %w", err)
	}

	applied := make(map[int]bool)
	rows, err := conn.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("query applied migrations: %w", err)
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan migration version: %w", err)
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate applied migrations: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close migration rows: %w", err)
	}

	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		if _, err := conn.ExecContext(ctx, m.sql); err != nil {
			return fmt.Errorf("exec migration %d (%s): %w", m.version, m.name, err)
		}
		now := time.Now().UTC().Format(time.RFC3339)
		if _, err := conn.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)`, m.version, m.name, now); err != nil {
			return fmt.Errorf("record migration %d (%s): %w", m.version, m.name, err)
		}
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit migrations: %w", err)
	}
	committed = true
	return nil
}
