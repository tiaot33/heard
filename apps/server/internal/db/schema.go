package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"uuid"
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
	echo_detected INTEGER NOT NULL DEFAULT 0,
	echo_segments_removed INTEGER NOT NULL DEFAULT 0,
	echo_bleed_ratio REAL NOT NULL DEFAULT 0,
	audio_pruned INTEGER NOT NULL DEFAULT 0,
	asr_provider TEXT NOT NULL DEFAULT '',
	correction_mode TEXT NOT NULL DEFAULT '',
	refinement_summary_json TEXT NOT NULL DEFAULT '',
	self_participated INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS raw_recordings (
	id TEXT PRIMARY KEY,
	sha256 TEXT NOT NULL UNIQUE,
	archive_sha256 TEXT NOT NULL DEFAULT '',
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
	audio_pruned INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS audio_assets (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	session_client_id TEXT,
	chunk_index INTEGER NOT NULL DEFAULT 0,
	is_final_chunk INTEGER NOT NULL DEFAULT 1,
	role TEXT NOT NULL CHECK (role IN ('primary')),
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
	asr_tracks_done TEXT NOT NULL DEFAULT '',
	correction_done INTEGER NOT NULL DEFAULT 0,
	external_source TEXT NOT NULL DEFAULT '',
	external_id TEXT NOT NULL DEFAULT '',
	source_offset_ms INTEGER NOT NULL DEFAULT 0,
	source_end_ms INTEGER NOT NULL DEFAULT 0,
	active_spans_json TEXT NOT NULL DEFAULT '',
	raw_recording_id TEXT NOT NULL DEFAULT '',
	audio_pruned INTEGER NOT NULL DEFAULT 0,
	echo_detected INTEGER NOT NULL DEFAULT 0,
	echo_segments_removed INTEGER NOT NULL DEFAULT 0,
	echo_bleed_ratio REAL NOT NULL DEFAULT 0,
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
	words_json TEXT NOT NULL DEFAULT '',
	source_raw_id INTEGER NOT NULL DEFAULT 0,
	refinement_kind TEXT NOT NULL DEFAULT '',
	manual_edited INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS raw_transcript_segments (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	asset_id TEXT NOT NULL DEFAULT '',
	seq INTEGER NOT NULL,
	speaker_label TEXT NOT NULL DEFAULT '',
	channel TEXT NOT NULL DEFAULT '',
	start_ms INTEGER NOT NULL,
	end_ms INTEGER NOT NULL,
	text TEXT NOT NULL,
	confidence REAL NOT NULL DEFAULT 0,
	words_json TEXT NOT NULL DEFAULT '',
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

CREATE VIRTUAL TABLE IF NOT EXISTS sessions_fts USING fts5(
	title,
	summary,
	key_conclusions_json,
	content='sessions',
	content_rowid='rowid',
	tokenize='trigram'
);

CREATE TRIGGER IF NOT EXISTS sessions_fts_ai AFTER INSERT ON sessions BEGIN
	INSERT INTO sessions_fts(rowid, title, summary, key_conclusions_json)
	VALUES (new.rowid, new.title, new.summary, new.key_conclusions_json);
END;

CREATE TRIGGER IF NOT EXISTS sessions_fts_ad AFTER DELETE ON sessions BEGIN
	INSERT INTO sessions_fts(sessions_fts, rowid, title, summary, key_conclusions_json)
	VALUES ('delete', old.rowid, old.title, old.summary, old.key_conclusions_json);
END;

CREATE TRIGGER IF NOT EXISTS sessions_fts_au AFTER UPDATE OF title, summary, key_conclusions_json ON sessions BEGIN
	INSERT INTO sessions_fts(sessions_fts, rowid, title, summary, key_conclusions_json)
	VALUES ('delete', old.rowid, old.title, old.summary, old.key_conclusions_json);
	INSERT INTO sessions_fts(rowid, title, summary, key_conclusions_json)
	VALUES (new.rowid, new.title, new.summary, new.key_conclusions_json);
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
	failed_stage TEXT NOT NULL DEFAULT '',
	attempts INTEGER NOT NULL DEFAULT 0,
	max_attempts INTEGER NOT NULL DEFAULT 3,
	defer_count INTEGER NOT NULL DEFAULT 0,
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
	resolution_source TEXT NOT NULL DEFAULT '',
	confidence REAL NOT NULL DEFAULT 0,
	confirmed_at TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL,
	PRIMARY KEY (session_id, speaker_label)
);

CREATE TABLE IF NOT EXISTS speaker_embeddings (
	id TEXT PRIMARY KEY,
	speaker_id TEXT REFERENCES speakers(id) ON DELETE SET NULL,
	session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
	speaker_label TEXT NOT NULL,
	source_type TEXT NOT NULL,
	model_id TEXT NOT NULL,
	dim INTEGER NOT NULL,
	vector_blob BLOB NOT NULL,
	speech_ms INTEGER NOT NULL,
	quality_score REAL NOT NULL,
	verified INTEGER NOT NULL DEFAULT 0,
	sample_start_ms INTEGER NOT NULL DEFAULT 0,
	sample_end_ms INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	UNIQUE (session_id, speaker_label, model_id)
);

CREATE TABLE IF NOT EXISTS voiceprint_revocations (
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	speaker_label TEXT NOT NULL,
	model_id TEXT NOT NULL,
	created_at TEXT NOT NULL,
	PRIMARY KEY (session_id, speaker_label, model_id)
);

CREATE TABLE IF NOT EXISTS voiceprint_attempts (
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	model_id TEXT NOT NULL,
	stage TEXT NOT NULL DEFAULT '',
	attempted_at TEXT NOT NULL,
	PRIMARY KEY (session_id, model_id)
);

CREATE TABLE IF NOT EXISTS edit_drafts (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	edit_type TEXT NOT NULL CHECK (edit_type IN ('rename_speaker', 'update_summary', 'update_title', 'update_kind', 'update_tags')),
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

CREATE TABLE IF NOT EXISTS correction_glossary_hits (
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	from_term TEXT NOT NULL,
	to_term TEXT NOT NULL,
	occurrences INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL,
	PRIMARY KEY (session_id, from_term, to_term)
);

CREATE TABLE IF NOT EXISTS dismissed_hotword_suggestions (
	term TEXT PRIMARY KEY,
	dismissed_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS hotword_suggestions (
	normalized_key TEXT PRIMARY KEY,
	term TEXT NOT NULL,
	source_variants_json TEXT NOT NULL DEFAULT '[]',
	occurrence_count INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'accepted', 'ignored')),
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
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
	status TEXT NOT NULL DEFAULT 'synced' CHECK (status IN ('synced', 'deleted', 'failed')),
	last_error TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (source_name, external_id)
);

CREATE TABLE IF NOT EXISTS runtime_settings (
	key TEXT PRIMARY KEY,
	value_json TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS usage_events (
	id TEXT PRIMARY KEY,
	created_at TEXT NOT NULL,
	session_id TEXT,
	job_id TEXT,
	stage TEXT NOT NULL CHECK (stage IN ('asr', 'audio_refine', 'text_correct', 'summarize', 'embedding', 'relisten', 'digest')),
	provider TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	audio_duration_ms INTEGER NOT NULL DEFAULT 0,
	input_tokens INTEGER NOT NULL DEFAULT 0,
	audio_input_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	reasoning_tokens INTEGER NOT NULL DEFAULT 0,
	cached_tokens INTEGER NOT NULL DEFAULT 0,
	latency_ms INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL DEFAULT 'ok' CHECK (status IN ('ok', 'error', 'rate_limited', 'timeout')),
	error_code TEXT NOT NULL DEFAULT '',
	estimated_cost_usd REAL NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS digests (
	period_type TEXT NOT NULL CHECK (period_type IN ('daily', 'weekly')),
	period_key TEXT NOT NULL,
	content_json TEXT NOT NULL,
	session_count INTEGER NOT NULL DEFAULT 0,
	generated_at TEXT NOT NULL,
	source_max_updated_at TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (period_type, period_key)
);

CREATE TABLE IF NOT EXISTS audio_retention_rules (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	enabled INTEGER NOT NULL DEFAULT 0,
	priority INTEGER NOT NULL DEFAULT 100,
	older_than_days INTEGER NOT NULL DEFAULT 90,
	kinds_json TEXT NOT NULL DEFAULT '[]',
	source_types_json TEXT NOT NULL DEFAULT '[]',
	only_self_not_participated INTEGER NOT NULL DEFAULT 0,
	exclude_tags_json TEXT NOT NULL DEFAULT '["keep_audio"]',
	expr TEXT NOT NULL DEFAULT '',
	is_preset INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

`

const schemaIndexesSQL = `
CREATE INDEX IF NOT EXISTS idx_sessions_time ON sessions(started_at, ended_at);
CREATE INDEX IF NOT EXISTS idx_sessions_client_id ON sessions(session_client_id);
CREATE INDEX IF NOT EXISTS idx_sessions_kind ON sessions(kind);
CREATE INDEX IF NOT EXISTS idx_sessions_duplicate_of ON sessions(duplicate_of_session_id);
CREATE INDEX IF NOT EXISTS idx_sessions_self_participated ON sessions(self_participated);
CREATE INDEX IF NOT EXISTS idx_raw_recordings_status ON raw_recordings(status);
CREATE INDEX IF NOT EXISTS idx_raw_recordings_external ON raw_recordings(external_source, external_id);
CREATE INDEX IF NOT EXISTS idx_audio_assets_session_id ON audio_assets(session_id);
CREATE INDEX IF NOT EXISTS idx_audio_assets_client_id ON audio_assets(session_client_id);
CREATE INDEX IF NOT EXISTS idx_audio_assets_external ON audio_assets(external_source, external_id);
CREATE INDEX IF NOT EXISTS idx_audio_assets_raw_recording_id ON audio_assets(raw_recording_id);
CREATE INDEX IF NOT EXISTS idx_transcript_segments_session_start ON transcript_segments(session_id, start_ms);
CREATE INDEX IF NOT EXISTS idx_transcript_segments_session_asset ON transcript_segments(session_id, asset_id);
CREATE INDEX IF NOT EXISTS idx_raw_transcript_segments_session_asset ON raw_transcript_segments(session_id, asset_id, seq);
CREATE INDEX IF NOT EXISTS idx_semantic_chunks_session_id ON semantic_chunks(session_id);
CREATE INDEX IF NOT EXISTS idx_jobs_status_lease ON jobs(status, lease_until);
CREATE INDEX IF NOT EXISTS idx_jobs_asset_id ON jobs(asset_id);
CREATE INDEX IF NOT EXISTS idx_jobs_raw_recording_id ON jobs(raw_recording_id);
CREATE INDEX IF NOT EXISTS idx_edit_drafts_session_status ON edit_drafts(session_id, status);
CREATE INDEX IF NOT EXISTS idx_pull_sync_items_session_id ON pull_sync_items(session_id);
CREATE INDEX IF NOT EXISTS idx_pull_sync_items_raw_recording_id ON pull_sync_items(raw_recording_id);
CREATE INDEX IF NOT EXISTS idx_speaker_embeddings_match ON speaker_embeddings(model_id, verified, speaker_id);
CREATE INDEX IF NOT EXISTS idx_speaker_embeddings_unmatched ON speaker_embeddings(model_id, verified, session_id) WHERE speaker_id IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_speakers_single_self ON speakers(is_self) WHERE is_self = 1;
CREATE UNIQUE INDEX IF NOT EXISTS idx_jobs_active_voiceprint_session ON jobs(session_id) WHERE job_type = 'voiceprint' AND status IN ('queued', 'processing');
CREATE INDEX IF NOT EXISTS idx_correction_glossary_to ON correction_glossary_hits(to_term, session_id);
CREATE INDEX IF NOT EXISTS idx_hotword_suggestions_status_count ON hotword_suggestions(status, occurrence_count DESC, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_usage_events_created_at ON usage_events(created_at);
CREATE INDEX IF NOT EXISTS idx_usage_events_stage_created_at ON usage_events(stage, created_at);
CREATE INDEX IF NOT EXISTS idx_usage_events_session_id ON usage_events(session_id);
CREATE INDEX IF NOT EXISTS idx_audio_retention_rules_priority ON audio_retention_rules(priority ASC, created_at ASC, id ASC);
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

	var hadSessionsFTS bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='sessions_fts')`).Scan(&hadSessionsFTS); err != nil {
		return fmt.Errorf("check sessions_fts existence: %w", err)
	}

	if _, err := conn.ExecContext(ctx, schemaTablesSQL); err != nil {
		return fmt.Errorf("exec schema tables: %w", err)
	}

	if err := ensureSessionsColumns(ctx, conn); err != nil {
		return err
	}
	if err := ensureSessionsFTS(ctx, conn, hadSessionsFTS); err != nil {
		return err
	}
	if err := ensureEditDraftsSchema(ctx, conn); err != nil {
		return err
	}
	if err := ensureRawRecordingsColumns(ctx, conn); err != nil {
		return err
	}
	if err := ensureAudioAssetsColumns(ctx, conn); err != nil {
		return err
	}
	if err := ensureTranscriptSegmentsColumns(ctx, conn); err != nil {
		return err
	}
	if err := ensureJobsColumns(ctx, conn); err != nil {
		return err
	}
	if err := ensureSessionSpeakersColumns(ctx, conn); err != nil {
		return err
	}
	if err := ensureSpeakerEmbeddingsColumns(ctx, conn); err != nil {
		return err
	}
	if err := ensureSpeakerEmbeddingsSchema(ctx, conn); err != nil {
		return err
	}
	if err := ensurePullSyncItemsSchema(ctx, conn); err != nil {
		return err
	}
	if err := migrateLegacyVoiceprintData(ctx, conn); err != nil {
		return err
	}
	if _, err := reconcileFoldedMonoSessionsWithPendingSelfDrafts(ctx, conn); err != nil {
		return err
	}
	if err := migrateLegacyHotwordSuggestions(ctx, conn); err != nil {
		return err
	}

	if _, err := conn.ExecContext(ctx, `DELETE FROM audio_assets WHERE role != 'primary'`); err != nil {
		return fmt.Errorf("cleanup non-primary legacy audio assets: %w", err)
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
		{
			name: "echo_detected",
			ddl:  `ALTER TABLE sessions ADD COLUMN echo_detected INTEGER NOT NULL DEFAULT 0`,
		},
		{
			name: "echo_segments_removed",
			ddl:  `ALTER TABLE sessions ADD COLUMN echo_segments_removed INTEGER NOT NULL DEFAULT 0`,
		},
		{
			name: "echo_bleed_ratio",
			ddl:  `ALTER TABLE sessions ADD COLUMN echo_bleed_ratio REAL NOT NULL DEFAULT 0`,
		},
		{
			name: "audio_pruned",
			ddl:  `ALTER TABLE sessions ADD COLUMN audio_pruned INTEGER NOT NULL DEFAULT 0`,
		},
		{
			name: "asr_provider",
			ddl:  `ALTER TABLE sessions ADD COLUMN asr_provider TEXT NOT NULL DEFAULT ''`,
		},
		{
			name: "correction_mode",
			ddl:  `ALTER TABLE sessions ADD COLUMN correction_mode TEXT NOT NULL DEFAULT ''`,
		},
		{
			name: "refinement_summary_json",
			ddl:  `ALTER TABLE sessions ADD COLUMN refinement_summary_json TEXT NOT NULL DEFAULT ''`,
		},
		{
			name: "self_participated",
			ddl:  `ALTER TABLE sessions ADD COLUMN self_participated INTEGER NOT NULL DEFAULT 1`,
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

func ensureTableColumns(ctx context.Context, conn *sql.Conn, table string, additions []struct {
	name string
	ddl  string
}) error {
	rows, err := conn.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return fmt.Errorf("inspect %s table_info: %w", table, err)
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
			return fmt.Errorf("scan %s table_info: %w", table, err)
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate %s table_info: %w", table, err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close %s table_info: %w", table, err)
	}

	for _, col := range additions {
		if existing[col.name] {
			continue
		}
		if _, err := conn.ExecContext(ctx, col.ddl); err != nil {
			return fmt.Errorf("add %s column %s: %w", table, col.name, err)
		}
	}
	return nil
}

func ensureRawRecordingsColumns(ctx context.Context, conn *sql.Conn) error {
	return ensureTableColumns(ctx, conn, "raw_recordings", []struct {
		name string
		ddl  string
	}{
		{
			name: "archive_sha256",
			ddl:  `ALTER TABLE raw_recordings ADD COLUMN archive_sha256 TEXT NOT NULL DEFAULT ''`,
		},
		{
			name: "audio_pruned",
			ddl:  `ALTER TABLE raw_recordings ADD COLUMN audio_pruned INTEGER NOT NULL DEFAULT 0`,
		},
	})
}

func ensureAudioAssetsColumns(ctx context.Context, conn *sql.Conn) error {
	return ensureTableColumns(ctx, conn, "audio_assets", []struct {
		name string
		ddl  string
	}{
		{
			name: "archive_sha256",
			ddl:  `ALTER TABLE audio_assets ADD COLUMN archive_sha256 TEXT NOT NULL DEFAULT ''`,
		},
		{
			name: "asr_tracks_done",
			ddl:  `ALTER TABLE audio_assets ADD COLUMN asr_tracks_done TEXT NOT NULL DEFAULT ''`,
		},
		{
			name: "audio_pruned",
			ddl:  `ALTER TABLE audio_assets ADD COLUMN audio_pruned INTEGER NOT NULL DEFAULT 0`,
		},
		{
			name: "echo_detected",
			ddl:  `ALTER TABLE audio_assets ADD COLUMN echo_detected INTEGER NOT NULL DEFAULT 0`,
		},
		{
			name: "echo_segments_removed",
			ddl:  `ALTER TABLE audio_assets ADD COLUMN echo_segments_removed INTEGER NOT NULL DEFAULT 0`,
		},
		{
			name: "echo_bleed_ratio",
			ddl:  `ALTER TABLE audio_assets ADD COLUMN echo_bleed_ratio REAL NOT NULL DEFAULT 0`,
		},
	})
}

func ensureTranscriptSegmentsColumns(ctx context.Context, conn *sql.Conn) error {
	return ensureTableColumns(ctx, conn, "transcript_segments", []struct {
		name string
		ddl  string
	}{
		{
			name: "words_json",
			ddl:  `ALTER TABLE transcript_segments ADD COLUMN words_json TEXT NOT NULL DEFAULT ''`,
		},
		{
			name: "source_raw_id",
			ddl:  `ALTER TABLE transcript_segments ADD COLUMN source_raw_id INTEGER NOT NULL DEFAULT 0`,
		},
		{
			name: "refinement_kind",
			ddl:  `ALTER TABLE transcript_segments ADD COLUMN refinement_kind TEXT NOT NULL DEFAULT ''`,
		},
		{
			name: "manual_edited",
			ddl:  `ALTER TABLE transcript_segments ADD COLUMN manual_edited INTEGER NOT NULL DEFAULT 0`,
		},
	})
}

func ensureJobsColumns(ctx context.Context, conn *sql.Conn) error {
	return ensureTableColumns(ctx, conn, "jobs", []struct {
		name string
		ddl  string
	}{
		{
			name: "defer_count",
			ddl:  `ALTER TABLE jobs ADD COLUMN defer_count INTEGER NOT NULL DEFAULT 0`,
		},
		{
			name: "failed_stage",
			ddl:  `ALTER TABLE jobs ADD COLUMN failed_stage TEXT NOT NULL DEFAULT ''`,
		},
	})
}

func ensureSessionSpeakersColumns(ctx context.Context, conn *sql.Conn) error {
	return ensureTableColumns(ctx, conn, "session_speakers", []struct {
		name string
		ddl  string
	}{
		{
			name: "resolution_source",
			ddl:  `ALTER TABLE session_speakers ADD COLUMN resolution_source TEXT NOT NULL DEFAULT ''`,
		},
		{
			name: "confidence",
			ddl:  `ALTER TABLE session_speakers ADD COLUMN confidence REAL NOT NULL DEFAULT 0`,
		},
		{
			name: "confirmed_at",
			ddl:  `ALTER TABLE session_speakers ADD COLUMN confirmed_at TEXT NOT NULL DEFAULT ''`,
		},
	})
}

func ensureSpeakerEmbeddingsColumns(ctx context.Context, conn *sql.Conn) error {
	return ensureTableColumns(ctx, conn, "speaker_embeddings", []struct {
		name string
		ddl  string
	}{
		{
			name: "sample_start_ms",
			ddl:  `ALTER TABLE speaker_embeddings ADD COLUMN sample_start_ms INTEGER NOT NULL DEFAULT 0`,
		},
		{
			name: "sample_end_ms",
			ddl:  `ALTER TABLE speaker_embeddings ADD COLUMN sample_end_ms INTEGER NOT NULL DEFAULT 0`,
		},
	})
}

func ensureSpeakerEmbeddingsSchema(ctx context.Context, conn *sql.Conn) error {
	var ddl string
	if err := conn.QueryRowContext(ctx, `
		SELECT COALESCE(sql, '') FROM sqlite_master WHERE type = 'table' AND name = 'speaker_embeddings'
	`).Scan(&ddl); err != nil {
		return fmt.Errorf("inspect speaker_embeddings schema: %w", err)
	}
	if ddl == "" || (!strings.Contains(ddl, "session_id TEXT NOT NULL") && !strings.Contains(ddl, "REFERENCES sessions(id) ON DELETE CASCADE")) {
		return nil
	}
	const migrateSQL = `
CREATE TABLE speaker_embeddings_migrated (
	id TEXT PRIMARY KEY,
	speaker_id TEXT REFERENCES speakers(id) ON DELETE SET NULL,
	session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
	speaker_label TEXT NOT NULL,
	source_type TEXT NOT NULL,
	model_id TEXT NOT NULL,
	dim INTEGER NOT NULL,
	vector_blob BLOB NOT NULL,
	speech_ms INTEGER NOT NULL,
	quality_score REAL NOT NULL,
	verified INTEGER NOT NULL DEFAULT 0,
	sample_start_ms INTEGER NOT NULL DEFAULT 0,
	sample_end_ms INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	UNIQUE (session_id, speaker_label, model_id)
);
INSERT INTO speaker_embeddings_migrated (
	id, speaker_id, session_id, speaker_label, source_type, model_id,
	dim, vector_blob, speech_ms, quality_score, verified,
	sample_start_ms, sample_end_ms, created_at
)
SELECT
	id, speaker_id, session_id, speaker_label, source_type, model_id,
	dim, vector_blob, speech_ms, quality_score, verified,
	sample_start_ms, sample_end_ms, created_at
FROM speaker_embeddings;
DROP TABLE speaker_embeddings;
ALTER TABLE speaker_embeddings_migrated RENAME TO speaker_embeddings;
`
	if _, err := conn.ExecContext(ctx, migrateSQL); err != nil {
		return fmt.Errorf("migrate speaker_embeddings nullable session_id schema: %w", err)
	}
	return nil
}

func ensurePullSyncItemsSchema(ctx context.Context, conn *sql.Conn) error {
	var ddl string
	if err := conn.QueryRowContext(ctx, `
		SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'pull_sync_items'
	`).Scan(&ddl); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("inspect pull_sync_items schema: %w", err)
	}
	hasFailedCheck := strings.Contains(ddl, "'failed'")
	hasLastError := strings.Contains(ddl, "last_error")
	hasUpdatedAt := strings.Contains(ddl, "updated_at")
	if hasFailedCheck && hasLastError && hasUpdatedAt {
		return nil
	}

	lastErrorExpr := "''"
	if hasLastError {
		lastErrorExpr = "last_error"
	}
	updatedAtExpr := "created_at"
	if hasUpdatedAt {
		updatedAtExpr = "COALESCE(NULLIF(updated_at, ''), created_at)"
	}

	if _, err := conn.ExecContext(ctx, `
		CREATE TABLE pull_sync_items_migrated (
			source_name TEXT NOT NULL,
			external_id TEXT NOT NULL,
			asset_id TEXT NOT NULL DEFAULT '',
			session_id TEXT NOT NULL DEFAULT '',
			raw_recording_id TEXT NOT NULL DEFAULT '',
			sha256 TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'synced' CHECK (status IN ('synced', 'deleted', 'failed')),
			last_error TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (source_name, external_id)
		)
	`); err != nil {
		return fmt.Errorf("create migrated pull_sync_items table: %w", err)
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`
		INSERT INTO pull_sync_items_migrated (
			source_name, external_id, asset_id, session_id, raw_recording_id, sha256, status, last_error, created_at, updated_at
		)
		SELECT source_name, external_id, asset_id, session_id, raw_recording_id, sha256, status, %s, created_at, %s
		FROM pull_sync_items
	`, lastErrorExpr, updatedAtExpr)); err != nil {
		return fmt.Errorf("copy pull_sync_items rows during migration: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `DROP TABLE pull_sync_items`); err != nil {
		return fmt.Errorf("drop legacy pull_sync_items table: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `ALTER TABLE pull_sync_items_migrated RENAME TO pull_sync_items`); err != nil {
		return fmt.Errorf("rename migrated pull_sync_items table: %w", err)
	}
	return nil
}

func migrateLegacyVoiceprintData(ctx context.Context, conn *sql.Conn) error {
	nowStr := FormatTimestamp(time.Now().UTC())

	if _, err := conn.ExecContext(ctx, `
		UPDATE session_speakers
		SET resolution_source = 'manual',
		    confidence = CASE WHEN confidence = 0 THEN 1.0 ELSE confidence END,
		    confirmed_at = COALESCE(NULLIF(updated_at, ''), ?)
		WHERE speaker_id IS NOT NULL
		  AND speaker_id != ''
		  AND resolution_source = ''
		  AND confirmed_at = ''
	`, nowStr); err != nil {
		return fmt.Errorf("backfill legacy manual session_speakers: %w", err)
	}

	selfRows, err := conn.QueryContext(ctx, `
		SELECT id FROM speakers
		WHERE is_self = 1
		ORDER BY created_at ASC, id ASC
	`)
	if err != nil {
		return fmt.Errorf("query is_self speakers for migration: %w", err)
	}
	var selfIDs []string
	for selfRows.Next() {
		var id string
		if err := selfRows.Scan(&id); err != nil {
			_ = selfRows.Close()
			return fmt.Errorf("scan is_self speaker id: %w", err)
		}
		selfIDs = append(selfIDs, id)
	}
	if err := selfRows.Err(); err != nil {
		_ = selfRows.Close()
		return fmt.Errorf("iterate is_self speakers: %w", err)
	}
	if err := selfRows.Close(); err != nil {
		return fmt.Errorf("close is_self speakers: %w", err)
	}

	canonicalSelfID := ""
	if len(selfIDs) > 0 {
		canonicalSelfID = selfIDs[0]
		for _, extraID := range selfIDs[1:] {
			if _, err := conn.ExecContext(ctx, `
				UPDATE session_speakers SET speaker_id = ? WHERE speaker_id = ?
			`, canonicalSelfID, extraID); err != nil {
				return fmt.Errorf("re-parent session_speakers from duplicate self %s: %w", extraID, err)
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE speaker_embeddings SET speaker_id = ? WHERE speaker_id = ?
			`, canonicalSelfID, extraID); err != nil {
				return fmt.Errorf("re-parent speaker_embeddings from duplicate self %s: %w", extraID, err)
			}
			if _, err := conn.ExecContext(ctx, `DELETE FROM speakers WHERE id = ?`, extraID); err != nil {
				return fmt.Errorf("delete duplicate self speaker %s: %w", extraID, err)
			}
		}
	} else {
		nameRows, err := conn.QueryContext(ctx, `
			SELECT id FROM speakers
			WHERE is_self = 0 AND display_name = ?
			ORDER BY created_at ASC, id ASC
		`, SelfDisplayName)
		if err != nil {
			return fmt.Errorf("query legacy self-named speakers: %w", err)
		}
		var namedIDs []string
		for nameRows.Next() {
			var id string
			if err := nameRows.Scan(&id); err != nil {
				_ = nameRows.Close()
				return fmt.Errorf("scan legacy self-named speaker: %w", err)
			}
			namedIDs = append(namedIDs, id)
		}
		if err := nameRows.Err(); err != nil {
			_ = nameRows.Close()
			return fmt.Errorf("iterate legacy self-named speakers: %w", err)
		}
		if err := nameRows.Close(); err != nil {
			return fmt.Errorf("close legacy self-named speakers: %w", err)
		}
		if len(namedIDs) == 1 {
			if _, err := conn.ExecContext(ctx, `
				UPDATE speakers SET is_self = 1, updated_at = ? WHERE id = ?
			`, nowStr, namedIDs[0]); err != nil {
				return fmt.Errorf("promote unambiguous legacy self speaker %s: %w", namedIDs[0], err)
			}
			canonicalSelfID = namedIDs[0]
		}
	}

	var hasUnboundDualSelf bool
	if err := conn.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM session_speakers
			WHERE speaker_label = ? AND (speaker_id IS NULL OR speaker_id = '')
		)
	`, SelfSpeakerLabel).Scan(&hasUnboundDualSelf); err != nil {
		return fmt.Errorf("check unbound dual-track self session_speakers: %w", err)
	}
	if hasUnboundDualSelf {
		if canonicalSelfID == "" {
			var existingSelf string
			err := conn.QueryRowContext(ctx, `
				SELECT id FROM speakers WHERE is_self = 1 ORDER BY created_at ASC, id ASC LIMIT 1
			`).Scan(&existingSelf)
			if err == nil {
				canonicalSelfID = existingSelf
			} else if errors.Is(err, sql.ErrNoRows) {
				canonicalSelfID = uuid.NewV7().String()
				if _, err := conn.ExecContext(ctx, `
					INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
					VALUES (?, ?, 1, '', ?, ?)
				`, canonicalSelfID, SelfDisplayName, nowStr, nowStr); err != nil {
					return fmt.Errorf("insert canonical self speaker during migration: %w", err)
				}
			} else {
				return fmt.Errorf("lookup canonical self speaker during migration: %w", err)
			}
		}
		var selfDisplayName string
		if err := conn.QueryRowContext(ctx, `SELECT display_name FROM speakers WHERE id = ?`, canonicalSelfID).Scan(&selfDisplayName); err != nil {
			return fmt.Errorf("load canonical self display_name: %w", err)
		}
		selfDisplayName = strings.TrimSpace(selfDisplayName)
		if selfDisplayName == "" {
			selfDisplayName = SelfDisplayName
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE session_speakers
			SET speaker_id = ?,
			    display_name = COALESCE(NULLIF(display_name, ''), ?),
			    resolution_source = CASE WHEN resolution_source = '' THEN 'dual_track' ELSE resolution_source END,
			    confidence = CASE WHEN confidence = 0 THEN 1.0 ELSE confidence END,
			    confirmed_at = CASE WHEN confirmed_at = '' THEN COALESCE(NULLIF(updated_at, ''), ?) ELSE confirmed_at END
			WHERE speaker_label = ? AND (speaker_id IS NULL OR speaker_id = '')
		`, canonicalSelfID, selfDisplayName, nowStr, SelfSpeakerLabel); err != nil {
			return fmt.Errorf("bind legacy dual-track self session_speakers: %w", err)
		}
	}

	dupJobRows, err := conn.QueryContext(ctx, `
		SELECT id, session_id
		FROM jobs
		WHERE job_type = 'voiceprint' AND status IN ('queued', 'processing') AND session_id IS NOT NULL
		ORDER BY CASE WHEN status = 'processing' THEN 0 ELSE 1 END, created_at ASC, id ASC
	`)
	if err != nil {
		return fmt.Errorf("query active voiceprint jobs for dedup: %w", err)
	}
	seenSession := make(map[string]bool)
	var extraJobIDs []string
	for dupJobRows.Next() {
		var jid, sid string
		if err := dupJobRows.Scan(&jid, &sid); err != nil {
			_ = dupJobRows.Close()
			return fmt.Errorf("scan active voiceprint job for dedup: %w", err)
		}
		if seenSession[sid] {
			extraJobIDs = append(extraJobIDs, jid)
		} else {
			seenSession[sid] = true
		}
	}
	if err := dupJobRows.Err(); err != nil {
		_ = dupJobRows.Close()
		return fmt.Errorf("iterate active voiceprint jobs for dedup: %w", err)
	}
	if err := dupJobRows.Close(); err != nil {
		return fmt.Errorf("close active voiceprint jobs for dedup: %w", err)
	}
	for _, jid := range extraJobIDs {
		if _, err := conn.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'done', stage = 'superseded', lease_until = NULL, lease_token = '', updated_at = ?
			WHERE id = ?
		`, nowStr, jid); err != nil {
			return fmt.Errorf("settle duplicate active voiceprint job %s: %w", jid, err)
		}
	}

	if err := migrateLegacyWeSpeakerModelID(ctx, conn); err != nil {
		return err
	}

	return nil
}

const (
	canonicalWeSpeakerModelID      = "wespeaker-cnceleb-resnet34-lm-v1"
	legacyWeSpeakerModelIDFilename = "cnceleb_resnet34_LM"
	legacyWeSpeakerModelIDHelper   = "wespeaker-cnceleb-resnet34-lm"
	canonicalWeSpeakerDim          = 256
)

// migrateLegacyWeSpeakerModelID idempotently normalizes historical WeSpeaker CN-Celeb
// ResNet34-LM model IDs ("cnceleb_resnet34_LM" from pre-consolidation Go filename derivation
// and "wespeaker-cnceleb-resnet34-lm" from older onnx-helper defaults) to the unified
// canonical ID "wespeaker-cnceleb-resnet34-lm-v1" so existing verified speaker libraries
// keep matching seamlessly after upgrade.
func migrateLegacyWeSpeakerModelID(ctx context.Context, conn *sql.Conn) error {
	// 1. Merge legacy revocations into the canonical model_id first so revoked samples
	//    cannot be revived when normalizing embeddings below. Skip rows explicitly paired
	//    with a non-256-dim embedding for the same (session_id, speaker_label, model_id).
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO voiceprint_revocations (session_id, speaker_label, model_id, created_at)
		SELECT r.session_id, r.speaker_label, ?, MAX(r.created_at)
		FROM voiceprint_revocations r
		WHERE r.model_id IN (?, ?)
		  AND NOT EXISTS (
			SELECT 1 FROM speaker_embeddings e
			WHERE e.session_id = r.session_id
			  AND e.speaker_label = r.speaker_label
			  AND e.model_id = r.model_id
			  AND e.dim != ?
		  )
		GROUP BY r.session_id, r.speaker_label
		ON CONFLICT (session_id, speaker_label, model_id) DO UPDATE SET
			created_at = CASE
				WHEN excluded.created_at > voiceprint_revocations.created_at THEN excluded.created_at
				ELSE voiceprint_revocations.created_at
			END
	`, canonicalWeSpeakerModelID, legacyWeSpeakerModelIDFilename, legacyWeSpeakerModelIDHelper, canonicalWeSpeakerDim); err != nil {
		return fmt.Errorf("migrate legacy WeSpeaker voiceprint_revocations: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
		DELETE FROM voiceprint_revocations
		WHERE model_id IN (?, ?)
		  AND NOT EXISTS (
			SELECT 1 FROM speaker_embeddings e
			WHERE e.session_id = voiceprint_revocations.session_id
			  AND e.speaker_label = voiceprint_revocations.speaker_label
			  AND e.model_id = voiceprint_revocations.model_id
			  AND e.dim != ?
		  )
	`, legacyWeSpeakerModelIDFilename, legacyWeSpeakerModelIDHelper, canonicalWeSpeakerDim); err != nil {
		return fmt.Errorf("delete migrated legacy WeSpeaker voiceprint_revocations: %w", err)
	}

	// 2. Drop legacy 256-dim embeddings whose (session_id, speaker_label) is already revoked
	//    under the canonical model_id.
	if _, err := conn.ExecContext(ctx, `
		DELETE FROM speaker_embeddings
		WHERE model_id IN (?, ?)
		  AND dim = ?
		  AND EXISTS (
			SELECT 1 FROM voiceprint_revocations r
			WHERE r.session_id = speaker_embeddings.session_id
			  AND r.speaker_label = speaker_embeddings.speaker_label
			  AND r.model_id = ?
		  )
	`, legacyWeSpeakerModelIDFilename, legacyWeSpeakerModelIDHelper, canonicalWeSpeakerDim, canonicalWeSpeakerModelID); err != nil {
		return fmt.Errorf("prune revoked legacy WeSpeaker embeddings: %w", err)
	}

	// 3. Normalize remaining legacy 256-dim embeddings best-first while resolving
	//    UNIQUE (session_id, speaker_label, model_id) conflicts without losing verified rows.
	type legacyEmbRow struct {
		id           string
		sessionID    string
		speakerLabel string
		verified     bool
		hasSpeaker   bool
	}
	rows, err := conn.QueryContext(ctx, `
		SELECT id, COALESCE(session_id, ''), speaker_label, verified, speaker_id IS NOT NULL
		FROM speaker_embeddings
		WHERE model_id IN (?, ?) AND dim = ?
		ORDER BY verified DESC,
		         CASE WHEN speaker_id IS NOT NULL THEN 0 ELSE 1 END,
		         quality_score DESC,
		         created_at DESC,
		         id DESC
	`, legacyWeSpeakerModelIDFilename, legacyWeSpeakerModelIDHelper, canonicalWeSpeakerDim)
	if err != nil {
		return fmt.Errorf("query legacy WeSpeaker embeddings: %w", err)
	}
	var legacyRows []legacyEmbRow
	for rows.Next() {
		var (
			r             legacyEmbRow
			verifiedInt   int
			hasSpeakerInt int
		)
		if err := rows.Scan(&r.id, &r.sessionID, &r.speakerLabel, &verifiedInt, &hasSpeakerInt); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan legacy WeSpeaker embedding: %w", err)
		}
		r.verified = verifiedInt != 0
		r.hasSpeaker = hasSpeakerInt != 0
		legacyRows = append(legacyRows, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate legacy WeSpeaker embeddings: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close legacy WeSpeaker embeddings: %w", err)
	}

	for _, r := range legacyRows {
		// Detached verified samples (session_id IS NULL) cannot conflict on SQLite's
		// UNIQUE(session_id, speaker_label, model_id), so normalize their model_id directly.
		if r.sessionID == "" {
			if _, err := conn.ExecContext(ctx, `
				UPDATE speaker_embeddings SET model_id = ? WHERE id = ?
			`, canonicalWeSpeakerModelID, r.id); err != nil {
				return fmt.Errorf("normalize detached legacy WeSpeaker embedding %s: %w", r.id, err)
			}
			continue
		}
		var (
			canonID         string
			canonVerified   int
			canonHasSpeaker int
		)
		err := conn.QueryRowContext(ctx, `
			SELECT id, verified, speaker_id IS NOT NULL
			FROM speaker_embeddings
			WHERE session_id = ? AND speaker_label = ? AND model_id = ?
			LIMIT 1
		`, r.sessionID, r.speakerLabel, canonicalWeSpeakerModelID).Scan(&canonID, &canonVerified, &canonHasSpeaker)
		if errors.Is(err, sql.ErrNoRows) {
			if _, err := conn.ExecContext(ctx, `
				UPDATE speaker_embeddings SET model_id = ? WHERE id = ?
			`, canonicalWeSpeakerModelID, r.id); err != nil {
				return fmt.Errorf("normalize legacy WeSpeaker embedding %s: %w", r.id, err)
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("check canonical WeSpeaker embedding (%s/%s): %w", r.sessionID, r.speakerLabel, err)
		}

		// Canonical row already exists: prefer a verified+bound legacy row over an unverified/unbound canonical row.
		if r.verified && r.hasSpeaker && (canonVerified == 0 || canonHasSpeaker == 0) {
			if _, err := conn.ExecContext(ctx, `DELETE FROM speaker_embeddings WHERE id = ?`, canonID); err != nil {
				return fmt.Errorf("replace unverified canonical WeSpeaker embedding %s: %w", canonID, err)
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE speaker_embeddings SET model_id = ? WHERE id = ?
			`, canonicalWeSpeakerModelID, r.id); err != nil {
				return fmt.Errorf("promote verified legacy WeSpeaker embedding %s: %w", r.id, err)
			}
			continue
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM speaker_embeddings WHERE id = ?`, r.id); err != nil {
			return fmt.Errorf("delete duplicate legacy WeSpeaker embedding %s: %w", r.id, err)
		}
	}

	// 4. Merge legacy voiceprint_attempts keeping the latest attempted_at + stage per session,
	//    skipping sessions that carry non-256-dim embeddings under the legacy model_id.
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO voiceprint_attempts (session_id, model_id, stage, attempted_at)
		SELECT session_id, ?, stage, attempted_at
		FROM (
			SELECT a.session_id, a.stage, a.attempted_at,
			       ROW_NUMBER() OVER (PARTITION BY a.session_id ORDER BY a.attempted_at DESC, a.model_id ASC) AS rn
			FROM voiceprint_attempts a
			WHERE a.model_id IN (?, ?)
			  AND NOT EXISTS (
				SELECT 1 FROM speaker_embeddings e
				WHERE e.session_id = a.session_id
				  AND e.model_id = a.model_id
				  AND e.dim != ?
			  )
		)
		WHERE rn = 1
		ON CONFLICT (session_id, model_id) DO UPDATE SET
			stage = CASE
				WHEN excluded.attempted_at > voiceprint_attempts.attempted_at THEN excluded.stage
				ELSE voiceprint_attempts.stage
			END,
			attempted_at = CASE
				WHEN excluded.attempted_at > voiceprint_attempts.attempted_at THEN excluded.attempted_at
				ELSE voiceprint_attempts.attempted_at
			END
	`, canonicalWeSpeakerModelID, legacyWeSpeakerModelIDFilename, legacyWeSpeakerModelIDHelper, canonicalWeSpeakerDim); err != nil {
		return fmt.Errorf("migrate legacy WeSpeaker voiceprint_attempts: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
		DELETE FROM voiceprint_attempts
		WHERE model_id IN (?, ?)
		  AND NOT EXISTS (
			SELECT 1 FROM speaker_embeddings e
			WHERE e.session_id = voiceprint_attempts.session_id
			  AND e.model_id = voiceprint_attempts.model_id
			  AND e.dim != ?
		  )
	`, legacyWeSpeakerModelIDFilename, legacyWeSpeakerModelIDHelper, canonicalWeSpeakerDim); err != nil {
		return fmt.Errorf("delete migrated legacy WeSpeaker voiceprint_attempts: %w", err)
	}

	return nil
}

func ensureSessionsFTS(ctx context.Context, conn *sql.Conn, hadSessionsFTS bool) error {
	needRebuild := !hadSessionsFTS
	if !needRebuild {
		var sessCount, ftsCount int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessCount); err != nil {
			return fmt.Errorf("count sessions for sessions_fts check: %w", err)
		}
		if sessCount > 0 {
			if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions_fts_docsize`).Scan(&ftsCount); err != nil {
				return fmt.Errorf("count sessions_fts_docsize: %w", err)
			}
			needRebuild = ftsCount == 0
		}
	}
	if !needRebuild {
		return nil
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO sessions_fts(sessions_fts) VALUES('rebuild')`); err != nil {
		return fmt.Errorf("rebuild sessions_fts: %w", err)
	}
	return nil
}

func ensureEditDraftsSchema(ctx context.Context, conn *sql.Conn) error {
	var ddl string
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type = 'table' AND name = 'edit_drafts'`).Scan(&ddl); err != nil {
		return fmt.Errorf("inspect edit_drafts schema: %w", err)
	}
	if strings.Contains(ddl, "'update_kind'") && strings.Contains(ddl, "'update_tags'") {
		return nil
	}
	const migrateSQL = `
CREATE TABLE edit_drafts_migrated (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	edit_type TEXT NOT NULL CHECK (edit_type IN ('rename_speaker', 'update_summary', 'update_title', 'update_kind', 'update_tags')),
	payload_json TEXT NOT NULL,
	diff_preview TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL CHECK (status IN ('pending_review', 'approved', 'rejected')),
	source TEXT NOT NULL DEFAULT 'external',
	base_snapshot TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	reviewed_at TEXT
);
INSERT INTO edit_drafts_migrated (
	id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at, reviewed_at
)
SELECT
	id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at, reviewed_at
FROM edit_drafts;
DROP TABLE edit_drafts;
ALTER TABLE edit_drafts_migrated RENAME TO edit_drafts;
`
	if _, err := conn.ExecContext(ctx, migrateSQL); err != nil {
		return fmt.Errorf("migrate edit_drafts edit_type constraint: %w", err)
	}
	return nil
}
