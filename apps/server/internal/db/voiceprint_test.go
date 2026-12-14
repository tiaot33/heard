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
