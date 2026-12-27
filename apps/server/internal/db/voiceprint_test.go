package db

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestLegacyMainDBUpgradeForVoiceprint(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "legacy.db")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy raw sqlite: %v", err)
	}
	legacyDDL := `
CREATE TABLE sessions (
	id TEXT PRIMARY KEY,
	session_client_id TEXT,
	title TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL DEFAULT 'meeting',
	source_recording_id TEXT NOT NULL DEFAULT '',
	source_type TEXT NOT NULL,
	source_app TEXT NOT NULL DEFAULT '',
	device_name TEXT NOT NULL DEFAULT '',
	started_at TEXT NOT NULL,
	ended_at TEXT NOT NULL,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	primary_asset_id TEXT,
	status TEXT NOT NULL DEFAULT 'done',
	summary TEXT NOT NULL DEFAULT '',
	key_conclusions_json TEXT NOT NULL DEFAULT '[]',
	tags_json TEXT NOT NULL DEFAULT '[]',
	stats_json TEXT NOT NULL DEFAULT '{}',
	timestamp_trusted INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE TABLE speakers (
	id TEXT PRIMARY KEY,
	display_name TEXT NOT NULL,
	is_self INTEGER NOT NULL DEFAULT 0,
	notes TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE TABLE session_speakers (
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
INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
VALUES ('s-legacy', 'Legacy Meeting', 'desktop_macos', '2026-12-01T10:00:00Z', '2026-12-01T10:10:00Z', 600000, 'done', '2026-12-01T10:00:00Z', '2026-12-01T10:10:00Z');
INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
VALUES ('s-legacy', '[我]', '我', 300000, 4, 0.5, '2026-12-01T10:10:00Z');
`
	if _, err := rawDB.ExecContext(ctx, legacyDDL); err != nil {
		t.Fatalf("exec legacy DDL: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close legacy raw sqlite: %v", err)
	}

	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open upgraded legacy DB: %v", err)
	}
	defer store.Close()

	if err := InitSchema(ctx, store.Writer()); err != nil {
		t.Fatalf("second InitSchema: %v", err)
	}

	speakers, err := store.ListSessionSpeakers(ctx, "s-legacy")
	if err != nil {
		t.Fatalf("ListSessionSpeakers on upgraded DB: %v", err)
	}
	if len(speakers) != 1 || speakers[0].SpeakerLabel != "[我]" || !speakers[0].IsSelf {
		t.Fatalf("unexpected upgraded speakers: %+v", speakers)
	}

	nowStr := FormatTimestamp(time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC))
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		selfSpk, err := EnsureSelfSpeakerTx(ctx, tx, nowStr)
		if err != nil {
			return err
		}
		selfSpk2, err := EnsureSelfSpeakerTx(ctx, tx, nowStr)
		if err != nil {
			return err
		}
		if selfSpk.ID != selfSpk2.ID {
			t.Fatalf("EnsureSelfSpeakerTx created duplicate self speaker: %s vs %s", selfSpk.ID, selfSpk2.ID)
		}
		return UpsertSpeakerEmbeddingTx(ctx, tx, SpeakerEmbedding{
			SpeakerID:    selfSpk.ID,
			SessionID:    "s-legacy",
			SpeakerLabel: "[我]",
			SourceType:   "desktop_macos",
			ModelID:      "campplus-v1",
			Dim:          2,
			VectorBlob:   []byte{0, 0, 128, 63, 0, 0, 0, 0},
			SpeechMs:     8000,
			QualityScore: 0.9,
			Verified:     true,
			CreatedAt:    nowStr,
		}, 20)
	}); err != nil {
		t.Fatalf("insert into upgraded speaker_embeddings: %v", err)
	}
}

func TestVoiceprintJobIsolationAndPruning(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "vp.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(now)

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s1', 'Done Session', 'meeting', 'offline_bean', ?, ?, 60000, 'a1', 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES ('a1', 's1', 'primary', 'offline_bean', 'mono_mixed', ?, ?, 60000, 'sha-1', 100, 'archive/a1.wav', '{}', ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	jobID, created, err := store.EnqueueVoiceprintJob(ctx, "s1", "a1", "queued", now)
	if err != nil || !created || jobID == "" {
		t.Fatalf("EnqueueVoiceprintJob = (%q, %v, %v)", jobID, created, err)
	}
	if _, created2, err := store.EnqueueVoiceprintJob(ctx, "s1", "a1", "queued", now); err != nil || created2 {
		t.Fatalf("duplicate EnqueueVoiceprintJob = (%v, %v), want false", created2, err)
	}

	if _, ok, err := store.ClaimNextSliceJob(ctx, now, time.Minute); err != nil || ok {
		t.Fatalf("ClaimNextSliceJob claimed voiceprint job: ok=%v err=%v", ok, err)
	}

	job, ok, err := store.ClaimNextJob(ctx, now, time.Minute)
	if err != nil || !ok || job.ID != jobID || job.JobType != "voiceprint" {
		t.Fatalf("ClaimNextJob = (%+v, %v, %v)", job, ok, err)
	}

	if err := store.FailJob(ctx, job.ID, job.LeaseToken, "helper crashed", now.Add(time.Second)); err != nil {
		t.Fatalf("FailJob voiceprint: %v", err)
	}
	sess, err := store.GetSession(ctx, "s1")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.Status != "done" {
		t.Fatalf("session status = %q after voiceprint job failure, want done", sess.Status)
	}

	retried, err := store.RetryFailedJob(ctx, job.ID, now.Add(2*time.Second))
	if err != nil || retried.Status != "queued" {
		t.Fatalf("RetryFailedJob = (%+v, %v)", retried, err)
	}
	sess, _ = store.GetSession(ctx, "s1")
	if sess.Status != "done" {
		t.Fatalf("session status = %q after retrying voiceprint job, want done", sess.Status)
	}

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		selfSpk, err := EnsureSelfSpeakerTx(ctx, tx, nowStr)
		if err != nil {
			return err
		}
		for i, item := range []struct {
			lbl string
			src string
			q   float64
		}{
			{"d1", "desktop_macos", 0.50},
			{"d2", "desktop_macos", 0.90},
			{"d3", "desktop_macos", 0.80},
			{"b1", "offline_bean", 0.60},
		} {
			if err := UpsertSpeakerEmbeddingTx(ctx, tx, SpeakerEmbedding{
				SpeakerID:    selfSpk.ID,
				SessionID:    "s1",
				SpeakerLabel: item.lbl,
				SourceType:   item.src,
				ModelID:      "m1",
				Dim:          1,
				VectorBlob:   []byte{0, 0, 128, 63},
				SpeechMs:     5000,
				QualityScore: item.q,
				Verified:     true,
				CreatedAt:    FormatTimestamp(now.Add(time.Duration(i) * time.Second)),
			}, 3); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("prune test upserts: %v", err)
	}

	embs, err := store.ListVerifiedEmbeddings(ctx, "m1")
	if err != nil {
		t.Fatalf("ListVerifiedEmbeddings: %v", err)
	}
	if len(embs) != 3 {
		t.Fatalf("verified embeddings count = %d, want 3", len(embs))
	}
	hasBean := false
	hasLowDesktop := false
	for _, e := range embs {
		if e.SpeakerLabel == "b1" {
			hasBean = true
		}
		if e.SpeakerLabel == "d1" {
			hasLowDesktop = true
		}
	}
	if !hasBean || hasLowDesktop {
		t.Fatalf("expected bean sample preserved and lowest desktop pruned, got %+v", embs)
	}
}

func TestLegacyMainDBUpgradePreservesManualBindingsAndUnifiesSelf(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "legacy-manual.db")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy raw sqlite: %v", err)
	}
	legacyDDL := `
CREATE TABLE sessions (
	id TEXT PRIMARY KEY,
	session_client_id TEXT,
	title TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL DEFAULT 'meeting',
	source_recording_id TEXT NOT NULL DEFAULT '',
	source_type TEXT NOT NULL,
	source_app TEXT NOT NULL DEFAULT '',
	device_name TEXT NOT NULL DEFAULT '',
	started_at TEXT NOT NULL,
	ended_at TEXT NOT NULL,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	primary_asset_id TEXT,
	status TEXT NOT NULL DEFAULT 'done',
	summary TEXT NOT NULL DEFAULT '',
	key_conclusions_json TEXT NOT NULL DEFAULT '[]',
	tags_json TEXT NOT NULL DEFAULT '[]',
	stats_json TEXT NOT NULL DEFAULT '{}',
	timestamp_trusted INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE TABLE speakers (
	id TEXT PRIMARY KEY,
	display_name TEXT NOT NULL,
	is_self INTEGER NOT NULL DEFAULT 0,
	notes TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE TABLE session_speakers (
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
INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
VALUES ('s1', 'Legacy', 'offline_bean', '2026-12-01T10:00:00Z', '2026-12-01T10:10:00Z', 600000, 'done', '2026-12-01T10:00:00Z', '2026-12-01T10:10:00Z');
INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at) VALUES
	('self-old', '我', 1, '', '2026-11-01T00:00:00Z', '2026-11-01T00:00:00Z'),
	('self-dup', '我', 1, '', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z'),
	('spk-alice', '张三', 0, '', '2026-11-15T00:00:00Z', '2026-11-15T00:00:00Z');
INSERT INTO session_speakers (session_id, speaker_label, speaker_id, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at) VALUES
	('s1', 'spk_0', 'spk-alice', '张三', 20000, 2, 0.5, '2026-12-01T10:05:00Z'),
	('s1', 'spk_1', 'self-dup', '我', 20000, 2, 0.5, '2026-12-01T10:05:00Z'),
	('s1', '[我]', NULL, '我', 10000, 1, 0.2, '2026-12-01T10:05:00Z');
`
	if _, err := rawDB.ExecContext(ctx, legacyDDL); err != nil {
		t.Fatalf("exec legacy DDL: %v", err)
	}
	_ = rawDB.Close()

	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open upgraded legacy DB: %v", err)
	}
	defer store.Close()

	speakers, err := store.ListSessionSpeakers(ctx, "s1")
	if err != nil {
		t.Fatalf("ListSessionSpeakers: %v", err)
	}
	byLabel := make(map[string]SessionSpeaker, len(speakers))
	for _, sp := range speakers {
		byLabel[sp.SpeakerLabel] = sp
	}
	if byLabel["spk_0"].SpeakerID != "spk-alice" || byLabel["spk_0"].ResolutionSource != "manual" || byLabel["spk_0"].ConfirmedAt == "" {
		t.Fatalf("legacy manual binding not preserved: %+v", byLabel["spk_0"])
	}
	if byLabel["spk_1"].SpeakerID != "self-old" || !byLabel["spk_1"].IsSelf {
		t.Fatalf("duplicate is_self=1 speaker was not unified into earliest self-old: %+v", byLabel["spk_1"])
	}
	if byLabel["[我]"].SpeakerID != "self-old" || byLabel["[我]"].ResolutionSource != "dual_track" {
		t.Fatalf("unbound dual-track [我] not bound to canonical self-old: %+v", byLabel["[我]"])
	}

	var selfCount int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speakers WHERE is_self = 1`).Scan(&selfCount)
	if selfCount != 1 {
		t.Fatalf("is_self=1 speaker count = %d, want 1", selfCount)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
		VALUES ('self-extra', '我', 1, '', '2026-12-14T00:00:00Z', '2026-12-14T00:00:00Z')
	`); err == nil {
		t.Fatal("expected idx_speakers_single_self to reject second is_self=1 row")
	}
}

func TestUpsertSpeakerEmbeddingPreservesVerifiedRow(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "verified-guard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	nowStr := FormatTimestamp(time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC))
	origVec := []byte{0, 0, 128, 63, 0, 0, 0, 0}
	newVec := []byte{0, 0, 0, 0, 0, 0, 128, 63}

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES ('s1', 'MultiChunk', 'meeting', 'offline_bean', ?, ?, 60000, 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
			VALUES ('spk-alice', '张三', 0, '', ?, ?), ('spk-bob', '李四', 0, '', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if err := UpsertSpeakerEmbeddingTx(ctx, tx, SpeakerEmbedding{
			SpeakerID: "spk-alice", SessionID: "s1", SpeakerLabel: "spk_0", SourceType: "offline_bean",
			ModelID: "m1", Dim: 2, VectorBlob: origVec, SpeechMs: 8000, QualityScore: 0.9,
			Verified: true, SampleStartMs: 0, SampleEndMs: 8000, CreatedAt: nowStr,
		}, 20); err != nil {
			return err
		}
		return UpsertSpeakerEmbeddingTx(ctx, tx, SpeakerEmbedding{
			SpeakerID: "spk-bob", SessionID: "s1", SpeakerLabel: "spk_0", SourceType: "offline_bean",
			ModelID: "m1", Dim: 2, VectorBlob: newVec, SpeechMs: 12000, QualityScore: 0.95,
			Verified: true, SampleStartMs: 60000, SampleEndMs: 72000, CreatedAt: nowStr,
		}, 20)
	}); err != nil {
		t.Fatalf("upsert verified guard: %v", err)
	}

	embs, err := store.ListVerifiedEmbeddings(ctx, "m1")
	if err != nil || len(embs) != 1 {
		t.Fatalf("ListVerifiedEmbeddings = (%+v, %v)", embs, err)
	}
	if embs[0].SpeakerID != "spk-alice" || embs[0].SampleStartMs != 0 || string(embs[0].VectorBlob) != string(origVec) {
		t.Fatalf("existing verified=1 embedding was silently overwritten: %+v", embs[0])
	}
}

func TestClaimNextJobOfTypesPriorityAndRetryDuplicateGuard(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "priority.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	t0Str := FormatTimestamp(t0)
	t1Str := FormatTimestamp(t0.Add(10 * time.Second))

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s1', 'S1', 'meeting', 'offline_bean', ?, ?, 60000, 'a1', 'done', ?, ?)
		`, t0Str, t0Str, t0Str, t0Str); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES ('a1', 's1', 'primary', 'offline_bean', 'mono_mixed', ?, ?, 60000, 'sha-p1', 100, 'archive/p1.wav', '{}', ?)
		`, t0Str, t0Str, t0Str); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
			VALUES
				('j-vp-old', 's1', 'a1', 'voiceprint', 'queued', 'queued', 0, 3, ?, ?),
				('j-tr-new', 's1', 'a1', 'transcribe', 'queued', 'queued', 0, 3, ?, ?)
		`, t0Str, t0Str, t1Str, t1Str); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed priority jobs: %v", err)
	}

	job, ok, err := store.ClaimNextJobOfTypes(ctx, t0.Add(20*time.Second), time.Minute, []string{"slice", "transcribe", "voiceprint"})
	if err != nil || !ok || job.ID != "j-tr-new" {
		t.Fatalf("expected transcribe job to preempt older voiceprint job, got (%+v, %v, %v)", job, ok, err)
	}

	if _, ok, err := store.ClaimNextJobOfTypes(ctx, t0.Add(21*time.Second), time.Minute, []string{"slice", "transcribe"}); err != nil || ok {
		t.Fatalf("non-voiceprint worker must not claim queued voiceprint job: ok=%v err=%v", ok, err)
	}

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
			VALUES ('j-vp-failed', 's1', 'a1', 'voiceprint', 'failed', 'failed', 3, 3, ?, ?)
		`, t0Str, t0Str)
		return err
	}); err != nil {
		t.Fatalf("seed failed voiceprint job: %v", err)
	}
	if _, err := store.RetryFailedJob(ctx, "j-vp-failed", t0.Add(25*time.Second)); err == nil {
		t.Fatal("expected RetryFailedJob to reject retrying failed voiceprint job while an active voiceprint job exists for s1")
	}
}

func TestMigrateLegacyWeSpeakerModelIDOnUpgrade(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "legacy-wespeaker-upgrade.db")

	// 1. Initialize a database and seed pre-#103 legacy rows before simulating an upgrade reopen.
	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("initial Open: %v", err)
	}

	t0 := "2026-12-01T10:00:00Z"
	t1 := "2026-12-02T10:00:00Z"
	t2 := "2026-12-03T10:00:00Z"
	vec256A := make([]byte, 256*4)
	vec256A[0] = 0xAA
	vec256B := make([]byte, 256*4)
	vec256B[0] = 0xBB
	vec256C := make([]byte, 256*4)
	vec256C[0] = 0xCC
	vec192 := make([]byte, 192*4)
	vec192[0] = 0xDD

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		stmts := []struct {
			query string
			args  []any
		}{
			{
				`INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
				 VALUES
				   ('s-cli', 'CLI Legacy', 'meeting', 'offline_bean', ?, ?, 60000, 'done', ?, ?),
				   ('s-helper', 'Helper Legacy', 'meeting', 'offline_bean', ?, ?, 60000, 'done', ?, ?),
				   ('s-conflict', 'Conflict Cases', 'meeting', 'desktop_macos', ?, ?, 60000, 'done', ?, ?),
				   ('s-revoked', 'Revoked Cases', 'meeting', 'offline_bean', ?, ?, 60000, 'done', ?, ?),
				   ('s-otherdim', 'Non-256 Guard', 'meeting', 'offline_bean', ?, ?, 60000, 'done', ?, ?)`,
				[]any{t0, t0, t0, t0, t0, t0, t0, t0, t0, t0, t0, t0, t0, t0, t0, t0, t0, t0, t0, t0},
			},
			{
				`INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
				 VALUES
				   ('spk-alice', 'Alice', 0, '', ?, ?),
				   ('spk-bob', 'Bob', 0, '', ?, ?)`,
				[]any{t0, t0, t0, t0},
			},
			// Case 1: Legacy Go filename-derived ID ("cnceleb_resnet34_LM") verified=1 -> must survive under canonical ID.
			{
				`INSERT INTO speaker_embeddings (id, speaker_id, session_id, speaker_label, source_type, model_id, dim, vector_blob, speech_ms, quality_score, verified, sample_start_ms, sample_end_ms, created_at)
				 VALUES ('emb-cli-alice', 'spk-alice', 's-cli', 'spk_0', 'offline_bean', 'cnceleb_resnet34_LM', 256, ?, 12000, 0.92, 1, 1000, 13000, ?)`,
				[]any{vec256A, t0},
			},
			// Case 2: Legacy helper default ID ("wespeaker-cnceleb-resnet34-lm") verified=1 -> must survive under canonical ID.
			{
				`INSERT INTO speaker_embeddings (id, speaker_id, session_id, speaker_label, source_type, model_id, dim, vector_blob, speech_ms, quality_score, verified, sample_start_ms, sample_end_ms, created_at)
				 VALUES ('emb-helper-bob', 'spk-bob', 's-helper', 'spk_0', 'offline_bean', 'wespeaker-cnceleb-resnet34-lm', 256, ?, 15000, 0.88, 1, 500, 15500, ?)`,
				[]any{vec256B, t0},
			},
			// Case 3: Conflict on (s-conflict, spk_0): legacy is verified=1, canonical is verified=0 -> legacy verified row wins!
			{
				`INSERT INTO speaker_embeddings (id, speaker_id, session_id, speaker_label, source_type, model_id, dim, vector_blob, speech_ms, quality_score, verified, sample_start_ms, sample_end_ms, created_at)
				 VALUES
				   ('emb-conf-unverified', NULL, 's-conflict', 'spk_0', 'desktop_macos', 'wespeaker-cnceleb-resnet34-lm-v1', 256, ?, 8000, 0.70, 0, 0, 8000, ?),
				   ('emb-conf-verified-legacy', 'spk-alice', 's-conflict', 'spk_0', 'desktop_macos', 'cnceleb_resnet34_LM', 256, ?, 10000, 0.91, 1, 2000, 12000, ?)`,
				[]any{vec256B, t1, vec256A, t0},
			},
			// Case 4: Conflict on (s-conflict, spk_1): canonical is already verified=1 -> canonical row wins, duplicate legacy row dropped!
			{
				`INSERT INTO speaker_embeddings (id, speaker_id, session_id, speaker_label, source_type, model_id, dim, vector_blob, speech_ms, quality_score, verified, sample_start_ms, sample_end_ms, created_at)
				 VALUES
				   ('emb-conf-canon-keep', 'spk-bob', 's-conflict', 'spk_1', 'desktop_macos', 'wespeaker-cnceleb-resnet34-lm-v1', 256, ?, 11000, 0.95, 1, 0, 11000, ?),
				   ('emb-conf-legacy-drop', 'spk-bob', 's-conflict', 'spk_1', 'desktop_macos', 'cnceleb_resnet34_LM', 256, ?, 9000, 0.85, 1, 0, 9000, ?)`,
				[]any{vec256C, t1, vec256B, t0},
			},
			// Case 5: Revocations + no-revival guard:
			//   - (s-revoked, spk_0) revoked under legacy ID -> migrated to canonical ID.
			//   - (s-revoked, spk_1) revoked under canonical ID AND has stale legacy embedding -> legacy embedding must be deleted, NOT revived!
			{
				`INSERT INTO voiceprint_revocations (session_id, speaker_label, model_id, created_at)
				 VALUES
				   ('s-revoked', 'spk_0', 'cnceleb_resnet34_LM', ?),
				   ('s-revoked', 'spk_1', 'wespeaker-cnceleb-resnet34-lm-v1', ?)`,
				[]any{t1, t2},
			},
			{
				`INSERT INTO speaker_embeddings (id, speaker_id, session_id, speaker_label, source_type, model_id, dim, vector_blob, speech_ms, quality_score, verified, sample_start_ms, sample_end_ms, created_at)
				 VALUES ('emb-revoked-stale', 'spk-alice', 's-revoked', 'spk_1', 'offline_bean', 'cnceleb_resnet34_LM', 256, ?, 10000, 0.90, 1, 0, 10000, ?)`,
				[]any{vec256A, t0},
			},
			// Case 6: Non-256-dim embedding under legacy ID -> neither embedding nor its session metadata is migrated.
			{
				`INSERT INTO speaker_embeddings (id, speaker_id, session_id, speaker_label, source_type, model_id, dim, vector_blob, speech_ms, quality_score, verified, sample_start_ms, sample_end_ms, created_at)
				 VALUES ('emb-other-dim', 'spk-alice', 's-otherdim', 'spk_0', 'offline_bean', 'cnceleb_resnet34_LM', 192, ?, 10000, 0.90, 1, 0, 10000, ?)`,
				[]any{vec192, t0},
			},
			// Case 7: Legacy voiceprint_attempts rows (including conflict with newer canonical attempt + non-256-dim session guard).
			{
				`INSERT INTO voiceprint_attempts (session_id, model_id, stage, attempted_at)
				 VALUES
				   ('s-cli', 'cnceleb_resnet34_LM', 'done', ?),
				   ('s-conflict', 'cnceleb_resnet34_LM', 'done_old', ?),
				   ('s-conflict', 'wespeaker-cnceleb-resnet34-lm-v1', 'done_new', ?),
				   ('s-otherdim', 'cnceleb_resnet34_LM', 'done_otherdim', ?)`,
				[]any{t1, t0, t2, t1},
			},
		}
		for _, st := range stmts {
			if _, err := tx.ExecContext(ctx, st.query, st.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed legacy voiceprint rows: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close seeded DB: %v", err)
	}

	// 2. Reopen twice to verify migration + idempotency.
	for pass := 1; pass <= 2; pass++ {
		upgraded, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("pass %d Open upgraded DB: %v", pass, err)
		}

		verified, err := upgraded.ListVerifiedEmbeddings(ctx, canonicalWeSpeakerModelID)
		if err != nil {
			_ = upgraded.Close()
			t.Fatalf("pass %d ListVerifiedEmbeddings: %v", pass, err)
		}
		byID := make(map[string]SpeakerEmbedding, len(verified))
		for _, e := range verified {
			byID[e.ID] = e
		}
		if len(verified) != 4 {
			_ = upgraded.Close()
			t.Fatalf("pass %d verified embeddings count = %d, want 4 (%+v)", pass, len(verified), verified)
		}
		if got, ok := byID["emb-cli-alice"]; !ok || got.SpeakerID != "spk-alice" || got.ModelID != canonicalWeSpeakerModelID || got.VectorBlob[0] != 0xAA {
			_ = upgraded.Close()
			t.Fatalf("pass %d missing/corrupt migrated CLI embedding: %+v", pass, got)
		}
		if got, ok := byID["emb-helper-bob"]; !ok || got.SpeakerID != "spk-bob" || got.ModelID != canonicalWeSpeakerModelID || got.VectorBlob[0] != 0xBB {
			_ = upgraded.Close()
			t.Fatalf("pass %d missing/corrupt migrated helper embedding: %+v", pass, got)
		}
		if got, ok := byID["emb-conf-verified-legacy"]; !ok || got.SpeakerID != "spk-alice" || got.ModelID != canonicalWeSpeakerModelID {
			_ = upgraded.Close()
			t.Fatalf("pass %d verified legacy row did not win over unverified canonical row: %+v", pass, verified)
		}
		if got, ok := byID["emb-conf-canon-keep"]; !ok || got.SpeakerID != "spk-bob" || got.VectorBlob[0] != 0xCC {
			_ = upgraded.Close()
			t.Fatalf("pass %d verified canonical row was not preserved: %+v", pass, verified)
		}
		if _, revived := byID["emb-revoked-stale"]; revived {
			_ = upgraded.Close()
			t.Fatalf("pass %d revoked legacy embedding was revived!", pass)
		}

		// Verify non-256-dim row remained untouched under its original model_id.
		otherDim, err := upgraded.ListVerifiedEmbeddings(ctx, legacyWeSpeakerModelIDFilename)
		if err != nil || len(otherDim) != 1 || otherDim[0].ID != "emb-other-dim" || otherDim[0].Dim != 192 {
			_ = upgraded.Close()
			t.Fatalf("pass %d non-256-dim embedding unexpectedly changed: %+v, err=%v", pass, otherDim, err)
		}

		// Verify revocations migrated cleanly and zero legacy revocations remain.
		var revCanonCount, revLegacyCount int
		_ = upgraded.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM voiceprint_revocations WHERE model_id = ?`, canonicalWeSpeakerModelID).Scan(&revCanonCount)
		_ = upgraded.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM voiceprint_revocations WHERE model_id IN (?, ?)`, legacyWeSpeakerModelIDFilename, legacyWeSpeakerModelIDHelper).Scan(&revLegacyCount)
		if revCanonCount != 2 || revLegacyCount != 0 {
			_ = upgraded.Close()
			t.Fatalf("pass %d revocations canon=%d legacy=%d, want 2 / 0", pass, revCanonCount, revLegacyCount)
		}

		// Verify voiceprint_attempts migrated cleanly, preserving newer canonical conflict row and non-256-dim session attempt.
		var cliStage, confStage, otherDimStage string
		var attemptLegacyCount int
		_ = upgraded.Reader().QueryRowContext(ctx, `SELECT stage FROM voiceprint_attempts WHERE session_id = 's-cli' AND model_id = ?`, canonicalWeSpeakerModelID).Scan(&cliStage)
		_ = upgraded.Reader().QueryRowContext(ctx, `SELECT stage FROM voiceprint_attempts WHERE session_id = 's-conflict' AND model_id = ?`, canonicalWeSpeakerModelID).Scan(&confStage)
		_ = upgraded.Reader().QueryRowContext(ctx, `SELECT stage FROM voiceprint_attempts WHERE session_id = 's-otherdim' AND model_id = ?`, legacyWeSpeakerModelIDFilename).Scan(&otherDimStage)
		_ = upgraded.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM voiceprint_attempts WHERE model_id IN (?, ?)`, legacyWeSpeakerModelIDFilename, legacyWeSpeakerModelIDHelper).Scan(&attemptLegacyCount)
		if cliStage != "done" || confStage != "done_new" || otherDimStage != "done_otherdim" || attemptLegacyCount != 1 {
			_ = upgraded.Close()
			t.Fatalf("pass %d attempts cli=%q conf=%q otherDim=%q legacy=%d, want done / done_new / done_otherdim / 1", pass, cliStage, confStage, otherDimStage, attemptLegacyCount)
		}

		if err := upgraded.Close(); err != nil {
			t.Fatalf("pass %d Close: %v", pass, err)
		}
	}
}
