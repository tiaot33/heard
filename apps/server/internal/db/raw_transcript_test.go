package db

import (
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"
	"uuid"
)

func TestLegacyMigrationLazyRawSnapshotAndRestore(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "legacy-raw.db")

	// Simulate a pre-#119 database without raw_transcript_segments or provenance columns.
	legacyDB, err := sql.Open("sqlite", buildDSN(dbPath, true))
	if err != nil {
		t.Fatalf("open legacy sqlite: %v", err)
	}
	nowStr := FormatTimestamp(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC))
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
		CREATE TABLE audio_assets (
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
			byte_size INTEGER NOT NULL,
			storage_path TEXT NOT NULL,
			original_filename TEXT NOT NULL DEFAULT '',
			meta_json TEXT NOT NULL,
			asr_done INTEGER NOT NULL DEFAULT 1,
			correction_done INTEGER NOT NULL DEFAULT 1,
			external_source TEXT NOT NULL DEFAULT '',
			external_id TEXT NOT NULL DEFAULT '',
			source_offset_ms INTEGER NOT NULL DEFAULT 0,
			source_end_ms INTEGER NOT NULL DEFAULT 0,
			active_spans_json TEXT NOT NULL DEFAULT '',
			raw_recording_id TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		);
		CREATE TABLE transcript_segments (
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
			created_at TEXT NOT NULL
		);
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
	`
	if _, err := legacyDB.ExecContext(ctx, legacyDDL); err != nil {
		_ = legacyDB.Close()
		t.Fatalf("seed legacy schema: %v", err)
	}
	words0 := `[{"text":"飞数","start_ms":100,"end_ms":500},{"text":"妙计","start_ms":550,"end_ms":1000}]`
	if _, err := legacyDB.ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
		VALUES ('s-leg', '旧会话', 'offline_bean', ?, ?, 10000, 'a-leg', 'done', ?, ?)
	`, nowStr, nowStr, nowStr, nowStr); err != nil {
		_ = legacyDB.Close()
		t.Fatalf("seed legacy session: %v", err)
	}
	if _, err := legacyDB.ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('a-leg', 's-leg', 'primary', 'offline_bean', 'mono_mixed', ?, ?, 10000, 'sha-leg', 512, 'archive/leg.ogg', '{}', ?)
	`, nowStr, nowStr, nowStr); err != nil {
		_ = legacyDB.Close()
		t.Fatalf("seed legacy asset: %v", err)
	}
	if _, err := legacyDB.ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, words_json, created_at)
		VALUES
			('s-leg', 'a-leg', 0, 'spk_0', 'mixed', 0, 1200, '飞数妙计原始', '飞书妙记旧改', 0.92, ?, ?),
			('s-leg', 'a-leg', 1, 'spk_1', 'mixed', 1500, 4000, '第二句原始文本', '', 0.95, '', ?)
	`, words0, nowStr, nowStr); err != nil {
		_ = legacyDB.Close()
		t.Fatalf("seed legacy segments: %v", err)
	}
	if err := legacyDB.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open migrated db: %v", err)
	}
	defer store.Close()

	// Migrated rows default to source_raw_id=0, refinement_kind='', manual_edited=false.
	beforeSegs, err := store.ListTranscriptSegmentsWithWords(ctx, "s-leg")
	if err != nil || len(beforeSegs) != 2 {
		t.Fatalf("ListTranscriptSegmentsWithWords before = (%+v, %v)", beforeSegs, err)
	}
	if beforeSegs[0].SourceRawID != 0 || beforeSegs[0].RefinementKind != "" || beforeSegs[0].ManualEdited {
		t.Fatalf("unexpected migrated defaults: %+v", beforeSegs[0])
	}

	// Enqueue rerun_correct job and perform first structural replacement (triggers lazy raw snapshot).
	t1 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	rerunJob, err := store.EnqueueSessionStageRerun(ctx, "s-leg", "correct", t1)
	if err != nil {
		t.Fatalf("EnqueueSessionStageRerun: %v", err)
	}
	claimed, ok, err := store.ClaimNextJob(ctx, t1, time.Minute)
	if err != nil || !ok || claimed.ID != rerunJob.ID {
		t.Fatalf("ClaimNextJob = (%+v, %v, %v)", claimed, ok, err)
	}

	// Pass legacy segment IDs with SourceRawID=0: ReplaceAssetRefinedSegments must
	// lazily snapshot pure original text (ignoring legacy corrected_text) and backfill SourceRawID.
	snap, err := store.ReplaceAssetRefinedSegments(ctx, claimed.ID, claimed.LeaseToken, "s-leg", "a-leg", []TranscriptSegment{
		{
			ID:             beforeSegs[0].ID,
			Seq:            0,
			SpeakerLabel:   "spk_0",
			Channel:        "mixed",
			StartMs:        0,
			EndMs:          1200,
			Text:           "飞数妙计原始",
			CorrectedText:  "飞书妙记精校",
			Confidence:     0.92,
			RefinementKind: RefinementKindRewrite,
			ManualEdited:   true,
			CreatedAt:      nowStr,
		},
		{
			ID:             beforeSegs[1].ID,
			Seq:            1,
			SpeakerLabel:   "spk_1",
			Channel:        "mixed",
			StartMs:        1500,
			EndMs:          2600,
			Text:           "第二句前半",
			CorrectedText:  "should be cleared on split",
			Confidence:     0.95,
			RefinementKind: RefinementKindSplit,
			CreatedAt:      nowStr,
		},
		{
			ID:             beforeSegs[1].ID,
			Seq:            2,
			SpeakerLabel:   "spk_2",
			Channel:        "mixed",
			StartMs:        2700,
			EndMs:          4000,
			Text:           "第二句后半",
			Confidence:     0.95,
			RefinementKind: RefinementKindSplit,
			CreatedAt:      nowStr,
		},
	}, true, t1.Add(time.Second))
	if err != nil {
		t.Fatalf("ReplaceAssetRefinedSegments: %v", err)
	}
	if len(snap.Segments) != 3 {
		t.Fatalf("len(snap.Segments) = %d, want 3", len(snap.Segments))
	}

	// Verify raw_transcript_segments captured PURE original text (not legacy corrected_text) + words_json.
	raws, err := store.ListRawAssetTranscriptSegments(ctx, "s-leg", "a-leg")
	if err != nil || len(raws) != 2 {
		t.Fatalf("ListRawAssetTranscriptSegments = (%+v, %v)", raws, err)
	}
	if raws[0].Text != "飞数妙计原始" || raws[0].WordsJSON != words0 || raws[0].CorrectedText != "" {
		t.Fatalf("raw[0] polluted or missing words_json: %+v", raws[0])
	}
	if raws[1].Text != "第二句原始文本" {
		t.Fatalf("raw[1] unexpected: %+v", raws[1])
	}

	// Verify active segments point to raw IDs and split cleared corrected_text.
	if snap.Segments[0].SourceRawID != raws[0].ID || snap.Segments[0].CorrectedText != "飞书妙记精校" || !snap.Segments[0].ManualEdited {
		t.Fatalf("active[0] unexpected: %+v", snap.Segments[0])
	}
	if snap.Segments[1].SourceRawID != raws[1].ID || snap.Segments[1].CorrectedText != "" || snap.Segments[2].SourceRawID != raws[1].ID {
		t.Fatalf("active split segments unexpected: %+v %+v", snap.Segments[1], snap.Segments[2])
	}

	// Verify refinement_summary_json counts.
	var summary RefinementSummary
	if err := json.Unmarshal([]byte(snap.Session.RefinementSummaryJSON), &summary); err != nil {
		t.Fatalf("unmarshal refinement_summary_json %q: %v", snap.Session.RefinementSummaryJSON, err)
	}
	wantSummary := RefinementSummary{Rewritten: 1, SplitSources: 1, SplitSegments: 2, SpeakerFixed: 1, Dropped: 0}
	if summary != wantSummary {
		t.Fatalf("refinement summary = %+v, want %+v", summary, wantSummary)
	}

	// Restore raw transcript and verify 100% lossless recovery.
	restoreRes, err := store.RestoreSessionRawTranscript(ctx, "s-leg", func(durationMs int64, segs []TranscriptSegment) (string, []SessionSpeaker, error) {
		return `{"segment_count":2}`, []SessionSpeaker{
			{SessionID: "s-leg", SpeakerLabel: "spk_0", TalkDurationMs: 1200, TurnCount: 1, TalkRatio: 0.32},
			{SessionID: "s-leg", SpeakerLabel: "spk_1", TalkDurationMs: 2500, TurnCount: 1, TalkRatio: 0.68},
		}, nil
	}, t1.Add(2*time.Second))
	if err != nil {
		t.Fatalf("RestoreSessionRawTranscript: %v", err)
	}
	if !restoreRes.RestoredFromRaw || restoreRes.SegmentCount != 2 {
		t.Fatalf("unexpected restoreRes: %+v", restoreRes)
	}

	restoredSegs, err := store.ListTranscriptSegmentsWithWords(ctx, "s-leg")
	if err != nil || len(restoredSegs) != 2 {
		t.Fatalf("restored segments = (%+v, %v)", restoredSegs, err)
	}
	if restoredSegs[0].Text != "飞数妙计原始" || restoredSegs[0].CorrectedText != "" || restoredSegs[0].WordsJSON != words0 ||
		restoredSegs[0].SourceRawID != raws[0].ID || restoredSegs[0].RefinementKind != "" || restoredSegs[0].ManualEdited {
		t.Fatalf("restored[0] mismatch: %+v", restoredSegs[0])
	}
	if restoredSegs[1].Text != "第二句原始文本" || restoredSegs[1].StartMs != 1500 || restoredSegs[1].EndMs != 4000 ||
		restoredSegs[1].SourceRawID != raws[1].ID || restoredSegs[1].RefinementKind != "" || restoredSegs[1].ManualEdited {
		t.Fatalf("restored[1] mismatch: %+v", restoredSegs[1])
	}

	sessAfter, err := store.GetSession(ctx, "s-leg")
	if err != nil {
		t.Fatalf("GetSession after restore: %v", err)
	}
	if sessAfter.RefinementSummaryJSON != "" {
		t.Fatalf("refinement_summary_json after restore = %q, want empty", sessAfter.RefinementSummaryJSON)
	}
}

func TestRestoreSessionRawTranscriptLegacyIdempotentAndSpeakerVoiceprintLifecycle(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "restore-speakers.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(now)

	// Part 1: Legacy session without raw_transcript_segments but with legacy corrected_text + manual_edited=1.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, refinement_summary_json, created_at, updated_at)
		VALUES ('s-noraw', '无快照旧会话', 'offline_bean', ?, ?, 5000, 'done', '{"rewritten":1}', ?, ?)
	`, nowStr, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("seed s-noraw session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, manual_edited, created_at)
		VALUES ('s-noraw', '', 0, 'spk_0', 'mixed', 0, 3000, '原文', '旧改', 1, ?)
	`, nowStr); err != nil {
		t.Fatalf("seed s-noraw segment: %v", err)
	}

	for attempt := range 2 {
		res, err := store.RestoreSessionRawTranscript(ctx, "s-noraw", nil, now.Add(time.Duration(attempt)*time.Second))
		if err != nil {
			t.Fatalf("RestoreSessionRawTranscript attempt %d: %v", attempt, err)
		}
		if res.RestoredFromRaw || res.SegmentCount != 1 {
			t.Fatalf("attempt %d res = %+v", attempt, res)
		}
	}
	segsNoRaw, err := store.ListTranscriptSegments(ctx, "s-noraw")
	if err != nil || len(segsNoRaw) != 1 || segsNoRaw[0].CorrectedText != "" || segsNoRaw[0].ManualEdited {
		t.Fatalf("s-noraw after idempotent restore = %+v err=%v", segsNoRaw, err)
	}
	sessNoRaw, err := store.GetSession(ctx, "s-noraw")
	if err != nil || sessNoRaw.RefinementSummaryJSON != "" {
		t.Fatalf("s-noraw refinement_summary_json = %q err=%v", sessNoRaw.RefinementSummaryJSON, err)
	}

	// Part 2: Confirmed zero-turn speaker + verified=1 voiceprint detach + unconfirmed zero-turn cleanup + self_participated refresh.
	sessID, assetID, jobID := seedTestJob(t, store, 3)
	job, ok, err := store.ClaimNextJob(ctx, now, time.Minute)
	if err != nil || !ok || job.ID != jobID {
		t.Fatalf("ClaimNextJob = (%+v, %v, %v)", job, ok, err)
	}
	// Dual-track session whose raw ASR only has right-track spk_0 (no [我] speech!).
	snap, err := store.SaveAssetTranscript(ctx, jobID, job.LeaseToken, sessID, assetID, []TranscriptSegment{
		{Seq: 0, SpeakerLabel: "spk_0", Channel: "right", StartMs: 0, EndMs: 5000, Text: "远端发言", CreatedAt: nowStr},
	}, now)
	if err != nil {
		t.Fatalf("SaveAssetTranscript: %v", err)
	}
	// Simulate refinement introducing spk_unconf (unconfirmed), spk_conf (confirmed with verified=1 embedding), and [我].
	if _, err := store.ReplaceAssetRefinedSegments(ctx, jobID, job.LeaseToken, sessID, assetID, []TranscriptSegment{
		{Seq: 0, SpeakerLabel: "spk_0", Channel: "right", StartMs: 0, EndMs: 1500, Text: "远端第一段", SourceRawID: snap.Segments[0].SourceRawID, RefinementKind: RefinementKindSplit, CreatedAt: nowStr},
		{Seq: 1, SpeakerLabel: "spk_unconf", Channel: "right", StartMs: 1600, EndMs: 3000, Text: "未确认新说话人", SourceRawID: snap.Segments[0].SourceRawID, RefinementKind: RefinementKindSplit, CreatedAt: nowStr},
		{Seq: 2, SpeakerLabel: "spk_conf", Channel: "right", StartMs: 3100, EndMs: 4200, Text: "已确认新说话人", SourceRawID: snap.Segments[0].SourceRawID, RefinementKind: RefinementKindSplit, CreatedAt: nowStr},
		{Seq: 3, SpeakerLabel: SelfSpeakerLabel, Channel: "left", StartMs: 4300, EndMs: 5000, Text: "临时本人", SourceRawID: snap.Segments[0].SourceRawID, RefinementKind: RefinementKindSplit, CreatedAt: nowStr},
	}, true, now.Add(time.Second)); err != nil {
		t.Fatalf("ReplaceAssetRefinedSegments: %v", err)
	}

	// Seed speakers, session_speakers, verified=1 embedding for spk_conf, unverified embedding for spk_unconf, and pending rename drafts.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
		VALUES ('p-alice', 'Alice', 0, '', ?, ?), ('p-bob', 'Bob', 0, '', ?, ?)
	`, nowStr, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("seed speakers: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, speaker_id, display_name, talk_duration_ms, turn_count, talk_ratio, resolution_source, confidence, confirmed_at, updated_at)
		VALUES
			(?, 'spk_0', 'p-alice', 'Alice', 1500, 1, 0.3, 'manual', 1.0, ?, ?),
			(?, 'spk_unconf', NULL, '', 1400, 1, 0.3, '', 0.0, '', ?),
			(?, 'spk_conf', 'p-bob', 'Bob', 1100, 1, 0.25, 'manual', 1.0, ?, ?)
	`, sessID, nowStr, nowStr, sessID, nowStr, sessID, nowStr, nowStr); err != nil {
		t.Fatalf("seed session_speakers: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO speaker_embeddings (id, speaker_id, session_id, speaker_label, source_type, model_id, dim, vector_blob, speech_ms, quality_score, verified, sample_start_ms, sample_end_ms, created_at)
		VALUES
			('emb-conf', 'p-bob', ?, 'spk_conf', 'desktop_macos', 'm1', 2, X'0000803f00000000', 4000, 0.9, 1, 3100, 4200, ?),
			('emb-unconf', NULL, ?, 'spk_unconf', 'desktop_macos', 'm1', 2, X'000000000000803f', 2500, 0.8, 0, 1600, 3000, ?)
	`, sessID, nowStr, sessID, nowStr); err != nil {
		t.Fatalf("seed speaker_embeddings: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, status, source, created_at)
		VALUES
			('draft-unconf', ?, 'rename_speaker', '{"speaker_label":"spk_unconf","display_name":"Charlie"}', 'pending_review', 'pipeline', ?),
			('draft-keep', ?, 'rename_speaker', '{"speaker_label":"spk_0","display_name":"Alice2"}', 'pending_review', 'pipeline', ?)
	`, sessID, nowStr, sessID, nowStr); err != nil {
		t.Fatalf("seed edit_drafts: %v", err)
	}

	restoreRes, err := store.RestoreSessionRawTranscript(ctx, sessID, func(durationMs int64, segs []TranscriptSegment) (string, []SessionSpeaker, error) {
		return `{"speaker_count":1,"turn_count":1}`, []SessionSpeaker{
			{SessionID: sessID, SpeakerLabel: "spk_0", TalkDurationMs: 5000, TurnCount: 1, TalkRatio: 1.0},
		}, nil
	}, now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("RestoreSessionRawTranscript: %v", err)
	}
	if !restoreRes.RestoredFromRaw || restoreRes.DetachedVerifiedCount != 1 {
		t.Fatalf("unexpected restoreRes: %+v", restoreRes)
	}
	if !slices.Equal(restoreRes.RemovedUnconfirmedTags, []string{"spk_unconf"}) {
		t.Fatalf("RemovedUnconfirmedTags = %v, want [spk_unconf]", restoreRes.RemovedUnconfirmedTags)
	}
	// Dual-track session with only right-track spk_0 must now have self_participated = false!
	if restoreRes.SelfParticipated {
		t.Fatal("expected dual-track session with zero [我] turns to have self_participated=false after restore")
	}
	sessReloaded, err := store.GetSession(ctx, sessID)
	if err != nil || sessReloaded.SelfParticipated {
		t.Fatalf("reloaded session self_participated = %v (err=%v), want false", sessReloaded.SelfParticipated, err)
	}

	// Verify session_speakers: spk_0 active with preserved Alice, spk_conf preserved with 0 turns, spk_unconf deleted.
	speakers, err := store.ListSessionSpeakers(ctx, sessID)
	if err != nil {
		t.Fatalf("ListSessionSpeakers: %v", err)
	}
	byLabel := make(map[string]SessionSpeaker, len(speakers))
	for _, sp := range speakers {
		byLabel[sp.SpeakerLabel] = sp
	}
	if _, exists := byLabel["spk_unconf"]; exists {
		t.Fatalf("unconfirmed zero-turn spk_unconf should have been removed: %+v", byLabel["spk_unconf"])
	}
	if sp0, ok := byLabel["spk_0"]; !ok || sp0.DisplayName != "Alice" || sp0.TurnCount != 1 || sp0.TalkDurationMs != 5000 {
		t.Fatalf("spk_0 unexpected: %+v", sp0)
	}
	if spConf, ok := byLabel["spk_conf"]; !ok || spConf.DisplayName != "Bob" || spConf.ConfirmedAt == "" ||
		spConf.TurnCount != 0 || spConf.TalkDurationMs != 0 || spConf.TalkRatio != 0 {
		t.Fatalf("confirmed zero-turn spk_conf not preserved with zeroed stats: %+v", spConf)
	}

	// Verify verified=1 embedding for spk_conf was detached (session_id IS NULL) and NOT deleted.
	var (
		embSessionID sql.NullString
		embVerified  int
		embSpeakerID sql.NullString
	)
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT session_id, verified, speaker_id FROM speaker_embeddings WHERE id = 'emb-conf'
	`).Scan(&embSessionID, &embVerified, &embSpeakerID); err != nil {
		t.Fatalf("query detached verified embedding: %v", err)
	}
	if embSessionID.Valid || embVerified != 1 || embSpeakerID.String != "p-bob" {
		t.Fatalf("emb-conf unexpected state: session_id=%+v verified=%d speaker_id=%+v", embSessionID, embVerified, embSpeakerID)
	}

	// Verify pending rename draft for spk_unconf was deleted while spk_0 draft survived.
	drafts, err := store.ListEditDrafts(ctx, sessID)
	if err != nil {
		t.Fatalf("ListEditDrafts: %v", err)
	}
	if len(drafts) != 1 || drafts[0].ID != "draft-keep" {
		t.Fatalf("edit_drafts after restore = %+v, want only draft-keep", drafts)
	}
}

func TestDualTrackIntermediateFinalizationAndMultiAssetIsolation(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "multi-asset.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(now)

	// Session with 2 primary assets (asset1 uses SaveAssetTrackTranscript markASRDone=false -> true;
	// asset2 uses SaveAssetTrackTranscript false + false -> FinalizeAssetTracksDone).
	sessID, asset1ID, job1ID := seedTestJob(t, store, 3)
	asset2ID := uuid.NewV7().String()
	job2ID := uuid.NewV7().String()
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (
			id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout,
			started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at
		) VALUES (?, ?, 1, 1, 'primary', 'desktop_macos', 'dual_me_remote', ?, ?, 60000, ?, 1024, 'archive/2026/12/test2.wav', '{}', ?)
	`, asset2ID, sessID, nowStr, nowStr, uuid.NewV7().String(), nowStr); err != nil {
		t.Fatalf("insert second asset: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
		VALUES (?, ?, ?, 'transcribe', 'queued', 'ingested', 0, 3, ?, ?)
	`, job2ID, sessID, asset2ID, nowStr, nowStr); err != nil {
		t.Fatalf("insert second job: %v", err)
	}

	j1, ok, err := store.ClaimNextJob(ctx, now, time.Minute)
	if err != nil || !ok || j1.ID != job1ID {
		t.Fatalf("claim job1 = (%+v, %v, %v)", j1, ok, err)
	}
	j2, ok, err := store.ClaimNextJob(ctx, now, time.Minute)
	if err != nil || !ok || j2.ID != job2ID {
		t.Fatalf("claim job2 = (%+v, %v, %v)", j2, ok, err)
	}

	// Step 1: Intermediate dual-track checkpoint (markASRDone=false) MUST NOT freeze raw_transcript_segments.
	if _, err := store.SaveAssetTrackTranscript(ctx, j1.ID, j1.LeaseToken, sessID, asset1ID, "left", []TranscriptSegment{
		{Seq: 0, SpeakerLabel: SelfSpeakerLabel, StartMs: 1000, EndMs: 2000, Text: "资产一左轨", CreatedAt: nowStr},
	}, false, now); err != nil {
		t.Fatalf("SaveAssetTrackTranscript asset1 left false: %v", err)
	}
	rawsA1, err := store.ListRawAssetTranscriptSegments(ctx, sessID, asset1ID)
	if err != nil || len(rawsA1) != 0 {
		t.Fatalf("markASRDone=false must NOT freeze raw_transcript_segments, got %+v err=%v", rawsA1, err)
	}

	// Step 2: Finalize asset1 via SaveAssetTrackTranscript(..., markASRDone=true).
	if _, err := store.SaveAssetTrackTranscript(ctx, j1.ID, j1.LeaseToken, sessID, asset1ID, "right", []TranscriptSegment{
		{Seq: 1, SpeakerLabel: "spk_0", StartMs: 5000, EndMs: 6000, Text: "资产一右轨", CreatedAt: nowStr},
	}, true, now.Add(time.Second)); err != nil {
		t.Fatalf("SaveAssetTrackTranscript asset1 right true: %v", err)
	}
	rawsA1, err = store.ListRawAssetTranscriptSegments(ctx, sessID, asset1ID)
	if err != nil || len(rawsA1) != 2 {
		t.Fatalf("asset1 raw after markASRDone=true = (%+v, %v), want 2", rawsA1, err)
	}

	// Step 3: Asset2 checkpoints BOTH tracks with markASRDone=false (with timestamps interleaved between asset1's 1000ms and 5000ms!).
	if _, err := store.SaveAssetTrackTranscript(ctx, j2.ID, j2.LeaseToken, sessID, asset2ID, "left", []TranscriptSegment{
		{Seq: 0, SpeakerLabel: SelfSpeakerLabel, StartMs: 2500, EndMs: 3000, Text: "资产二左轨", CreatedAt: nowStr},
	}, false, now.Add(2*time.Second)); err != nil {
		t.Fatalf("SaveAssetTrackTranscript asset2 left false: %v", err)
	}
	if _, err := store.SaveAssetTrackTranscript(ctx, j2.ID, j2.LeaseToken, sessID, asset2ID, "right", []TranscriptSegment{
		{Seq: 1, SpeakerLabel: "spk_1", StartMs: 3500, EndMs: 4000, Text: "资产二右轨", CreatedAt: nowStr},
	}, false, now.Add(3*time.Second)); err != nil {
		t.Fatalf("SaveAssetTrackTranscript asset2 right false: %v", err)
	}
	rawsA2Before, err := store.ListRawAssetTranscriptSegments(ctx, sessID, asset2ID)
	if err != nil || len(rawsA2Before) != 0 {
		t.Fatalf("asset2 must have 0 raw rows before FinalizeAssetTracksDone, got %+v err=%v", rawsA2Before, err)
	}

	// Step 4: FinalizeAssetTracksDone freezes asset2 raw without touching asset1's raw rows or source_raw_id.
	snapAfterA2, err := store.FinalizeAssetTracksDone(ctx, j2.ID, j2.LeaseToken, sessID, asset2ID, now.Add(4*time.Second))
	if err != nil {
		t.Fatalf("FinalizeAssetTracksDone: %v", err)
	}
	if len(snapAfterA2.Segments) != 4 {
		t.Fatalf("expected 4 interleaved session segments, got %d", len(snapAfterA2.Segments))
	}
	// Verify chronological reindex order: a1-left(1000), a2-left(2500), a2-right(3500), a1-right(5000).
	wantTexts := []string{"资产一左轨", "资产二左轨", "资产二右轨", "资产一右轨"}
	for i, want := range wantTexts {
		if snapAfterA2.Segments[i].Seq != i || snapAfterA2.Segments[i].Text != want {
			t.Fatalf("seg[%d] = (seq=%d text=%q), want (seq=%d text=%q)", i, snapAfterA2.Segments[i].Seq, snapAfterA2.Segments[i].Text, i, want)
		}
	}

	// Verify asset1 raw rows are untouched and active rows trace back via source_raw_id with zero seq collision!
	rawsA1After, err := store.ListRawAssetTranscriptSegments(ctx, sessID, asset1ID)
	if err != nil || len(rawsA1After) != 2 || rawsA1After[0].ID != rawsA1[0].ID || rawsA1After[1].ID != rawsA1[1].ID {
		t.Fatalf("asset1 raw rows mutated after asset2 finalize: before=%+v after=%+v err=%v", rawsA1, rawsA1After, err)
	}
	rawsA2, err := store.ListRawAssetTranscriptSegments(ctx, sessID, asset2ID)
	if err != nil || len(rawsA2) != 2 {
		t.Fatalf("asset2 raw rows = (%+v, %v), want 2", rawsA2, err)
	}

	allRaws, err := store.ListRawSessionTranscriptSegments(ctx, sessID)
	if err != nil || len(allRaws) != 4 {
		t.Fatalf("ListRawSessionTranscriptSegments = (%+v, %v), want 4", allRaws, err)
	}
	byID, err := store.GetRawSegmentsByIDs(ctx, sessID, []int64{
		snapAfterA2.Segments[0].SourceRawID,
		snapAfterA2.Segments[1].SourceRawID,
		snapAfterA2.Segments[2].SourceRawID,
		snapAfterA2.Segments[3].SourceRawID,
		snapAfterA2.Segments[0].SourceRawID, // duplicate ID ignored
		0,                                   // zero ignored
	})
	if err != nil || len(byID) != 4 {
		t.Fatalf("GetRawSegmentsByIDs = (%+v, %v), want 4", byID, err)
	}
	for _, seg := range snapAfterA2.Segments {
		rawSeg, ok := byID[seg.SourceRawID]
		if !ok || rawSeg.Text != seg.Text || rawSeg.AssetID != seg.AssetID {
			t.Fatalf("source_raw_id traceability broken for seg %+v -> raw %+v", seg, rawSeg)
		}
	}

	// Cross-asset source_raw_id must be rejected cleanly on replacement.
	if _, err := store.ReplaceAssetRefinedSegments(ctx, j1.ID, j1.LeaseToken, sessID, asset1ID, []TranscriptSegment{
		{Seq: 0, SpeakerLabel: "spk_0", Channel: "right", StartMs: 5000, EndMs: 6000, Text: "资产二右轨", SourceRawID: rawsA2[1].ID, CreatedAt: nowStr},
	}, true, now.Add(5*time.Second)); err == nil {
		t.Fatal("expected ValidationError when referencing another asset's source_raw_id")
	}

	// Multi-asset atomic rollback test: rerun_correct replaces asset1 + asset2; invalid op in asset2 rolls back asset1 too.
	if err := store.CompleteAssetASROnly(ctx, j1.ID, j1.LeaseToken, sessID, now.Add(5*time.Second)); err != nil {
		t.Fatalf("complete j1: %v", err)
	}
	if err := store.CompletePipelineJob(ctx, PipelineCompletion{
		JobID: j2.ID, LeaseToken: j2.LeaseToken, SessionID: sessID, StatsJSON: "{}", Now: now.Add(5 * time.Second),
	}); err != nil {
		t.Fatalf("complete j2: %v", err)
	}
	rerunJob, err := store.EnqueueSessionStageRerun(ctx, sessID, "correct", now.Add(6*time.Second))
	if err != nil {
		t.Fatalf("EnqueueSessionStageRerun: %v", err)
	}
	rc, ok, err := store.ClaimNextJob(ctx, now.Add(6*time.Second), time.Minute)
	if err != nil || !ok || rc.ID != rerunJob.ID {
		t.Fatalf("claim rerun_correct = (%+v, %v, %v)", rc, ok, err)
	}

	_, err = store.ReplaceSessionAssetsRefinedSegments(ctx, rc.ID, rc.LeaseToken, sessID, []AssetRefinedSegments{
		{
			AssetID: asset1ID,
			Segments: []TranscriptSegment{
				{Seq: 0, SpeakerLabel: SelfSpeakerLabel, Channel: "left", StartMs: 1000, EndMs: 2000, Text: "资产一左轨", CorrectedText: "会被回滚的改写", SourceRawID: rawsA1[0].ID, RefinementKind: RefinementKindRewrite, CreatedAt: nowStr},
			},
			MarkDone: true,
		},
		{
			AssetID: asset2ID,
			Segments: []TranscriptSegment{
				{Seq: 0, SpeakerLabel: "spk_1", Channel: "right", StartMs: 3500, EndMs: 4000, Text: "资产二右轨", RefinementKind: "bogus_kind", SourceRawID: rawsA2[1].ID, CreatedAt: nowStr},
			},
			MarkDone: true,
		},
	}, now.Add(7*time.Second))
	if err == nil {
		t.Fatal("expected atomic batch replacement to fail on invalid refinement_kind in asset2")
	}
	// Asset1 must remain untouched after rollback.
	a1SegsAfterFail, err := store.ListAssetTranscriptSegments(ctx, sessID, asset1ID)
	if err != nil || len(a1SegsAfterFail) != 2 || a1SegsAfterFail[0].CorrectedText != "" {
		t.Fatalf("asset1 was not rolled back cleanly: %+v err=%v", a1SegsAfterFail, err)
	}
}

func TestReplaceRefinedSegmentsFTS5MarkDoneAndSummaryAndCleanup(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "fts-markdone.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(now)
	sessID, assetID, jobID := seedTestJob(t, store, 3)

	job, ok, err := store.ClaimNextJob(ctx, now, time.Minute)
	if err != nil || !ok || job.ID != jobID {
		t.Fatalf("ClaimNextJob = (%+v, %v, %v)", job, ok, err)
	}

	snap0, err := store.SaveAssetTranscript(ctx, job.ID, job.LeaseToken, sessID, assetID, []TranscriptSegment{
		{Seq: 0, SpeakerLabel: "spk_0", Channel: "right", StartMs: 0, EndMs: 3000, Text: "旧词阿法将被重写", CreatedAt: nowStr},
		{Seq: 1, SpeakerLabel: "spk_0", Channel: "right", StartMs: 3100, EndMs: 6000, Text: "旧词贝塔将被拆分", CreatedAt: nowStr},
		{Seq: 2, SpeakerLabel: "spk_1", Channel: "right", StartMs: 6100, EndMs: 8000, Text: "旧词伽马仅改说话人", CreatedAt: nowStr},
		{Seq: 3, SpeakerLabel: "spk_1", Channel: "right", StartMs: 8100, EndMs: 9000, Text: "旧词德尔塔将被丢弃", CreatedAt: nowStr},
	}, now)
	if err != nil {
		t.Fatalf("SaveAssetTranscript: %v", err)
	}

	countFTS := func(q string) int {
		t.Helper()
		var n int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM transcript_segments_fts WHERE transcript_segments_fts MATCH ?`, q).Scan(&n); err != nil {
			t.Fatalf("FTS match %q: %v", q, err)
		}
		return n
	}

	// Replace with markDone = false (simulating partial window failure retryable state in auto mode).
	snap1, err := store.ReplaceAssetRefinedSegments(ctx, job.ID, job.LeaseToken, sessID, assetID, []TranscriptSegment{
		// rewrite_speaker -> counts in BOTH rewritten and speaker_fixed.
		{
			Seq:            0,
			SpeakerLabel:   "spk_2",
			Channel:        "right",
			StartMs:        0,
			EndMs:          3000,
			Text:           "旧词阿法将被重写",
			CorrectedText:  "新词量子重写完成",
			SourceRawID:    snap0.Segments[0].SourceRawID,
			RefinementKind: RefinementKindRewriteSpeaker,
			CreatedAt:      nowStr,
		},
		// split -> 1 split_source, 2 split_segments, second child changes speaker -> +1 speaker_fixed.
		{
			Seq:            1,
			SpeakerLabel:   "spk_0",
			Channel:        "right",
			StartMs:        3100,
			EndMs:          4500,
			Text:           "拆分前半银河",
			SourceRawID:    snap0.Segments[1].SourceRawID,
			RefinementKind: RefinementKindSplit,
			CreatedAt:      nowStr,
		},
		{
			Seq:            2,
			SpeakerLabel:   "spk_3",
			Channel:        "right",
			StartMs:        4600,
			EndMs:          6000,
			Text:           "拆分后半星辰",
			SourceRawID:    snap0.Segments[1].SourceRawID,
			RefinementKind: RefinementKindSplit,
			CreatedAt:      nowStr,
		},
		// speaker_fixed -> keeps text unchanged, +1 speaker_fixed.
		{
			Seq:            3,
			SpeakerLabel:   "spk_0",
			Channel:        "right",
			StartMs:        6100,
			EndMs:          8000,
			Text:           "旧词伽马仅改说话人",
			SourceRawID:    snap0.Segments[2].SourceRawID,
			RefinementKind: RefinementKindSpeakerFixed,
			CreatedAt:      nowStr,
		},
		// seg 3 omitted -> dropped = 1.
	}, false, now.Add(time.Second))
	if err != nil {
		t.Fatalf("ReplaceAssetRefinedSegments(markDone=false): %v", err)
	}

	assetAfterPartial, err := store.GetAudioAsset(ctx, assetID)
	if err != nil {
		t.Fatalf("GetAudioAsset: %v", err)
	}
	if assetAfterPartial.CorrectionDone {
		t.Fatal("markDone=false must keep audio_assets.correction_done = 0")
	}

	// Verify FTS5: deleted/dropped/old-split rows unsearchable; new split & rewritten rows searchable; integrity check passes.
	if countFTS(`"旧词阿法"`) != 0 || countFTS(`"旧词贝塔"`) != 0 || countFTS(`"旧词德尔塔"`) != 0 {
		t.Fatalf("stale/dropped terms leaked into FTS5: 阿法=%d 贝塔=%d 德尔塔=%d",
			countFTS(`"旧词阿法"`), countFTS(`"旧词贝塔"`), countFTS(`"旧词德尔塔"`))
	}
	if countFTS(`"新词量子"`) != 1 || countFTS(`"拆分前半银河"`) != 1 || countFTS(`"拆分后半星辰"`) != 1 || countFTS(`"旧词伽马"`) != 1 {
		t.Fatalf("active refined terms missing from FTS5: 量子=%d 银河=%d 星辰=%d 伽马=%d",
			countFTS(`"新词量子"`), countFTS(`"拆分前半银河"`), countFTS(`"拆分后半星辰"`), countFTS(`"旧词伽马"`))
	}
	if _, err := store.Writer().ExecContext(ctx, `INSERT INTO transcript_segments_fts(transcript_segments_fts, rank) VALUES('integrity-check', 1)`); err != nil {
		t.Fatalf("FTS5 integrity-check failed: %v", err)
	}

	// Verify exact refinement_summary_json formula.
	var summary RefinementSummary
	if err := json.Unmarshal([]byte(snap1.Session.RefinementSummaryJSON), &summary); err != nil {
		t.Fatalf("unmarshal refinement summary %q: %v", snap1.Session.RefinementSummaryJSON, err)
	}
	wantSummary := RefinementSummary{
		Rewritten:     1, // seg 0 (rewrite_speaker)
		SplitSources:  1, // seg 1
		SplitSegments: 2, // 2 children of seg 1
		SpeakerFixed:  3, // seg 0 (spk_0->spk_2) + seg 1 child2 (spk_0->spk_3) + seg 2 (spk_1->spk_0)
		Dropped:       1, // seg 3
	}
	if summary != wantSummary {
		t.Fatalf("refinement_summary = %+v, want %+v", summary, wantSummary)
	}

	// Verify DeleteSessionWithOptions cleans up raw_transcript_segments too.
	if _, err := store.DeleteSessionWithOptions(ctx, sessID, false, now.Add(2*time.Second)); err != nil {
		t.Fatalf("DeleteSessionWithOptions: %v", err)
	}
	var rawLeft int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM raw_transcript_segments WHERE session_id = ?`, sessID).Scan(&rawLeft); err != nil {
		t.Fatalf("count raw_transcript_segments after delete: %v", err)
	}
	if rawLeft != 0 {
		t.Fatalf("raw_transcript_segments left after DeleteSessionWithOptions = %d, want 0", rawLeft)
	}

	// Verify DeleteSlicedSessionsTx and deleteEmptySessionRowsTx also purge raw_transcript_segments.
	s2, a2, j2 := seedTestJob(t, store, 3)
	jc2, ok, err := store.ClaimNextJob(ctx, now.Add(3*time.Second), time.Minute)
	if err != nil || !ok || jc2.ID != j2 {
		t.Fatalf("claim j2 = (%+v, %v, %v)", jc2, ok, err)
	}
	if _, err := store.SaveAssetTranscript(ctx, jc2.ID, jc2.LeaseToken, s2, a2, []TranscriptSegment{
		{Seq: 0, SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 0, EndMs: 1000, Text: "待清理切片", CreatedAt: nowStr},
	}, now.Add(3*time.Second)); err != nil {
		t.Fatalf("SaveAssetTranscript s2: %v", err)
	}
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := DeleteSlicedSessionsTx(ctx, tx, []string{s2}, DeleteSlicedSessionsOptions{Now: now.Add(4 * time.Second)})
		return err
	}); err != nil {
		t.Fatalf("DeleteSlicedSessionsTx: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM raw_transcript_segments WHERE session_id = ?`, s2).Scan(&rawLeft); err != nil || rawLeft != 0 {
		t.Fatalf("raw_transcript_segments left after DeleteSlicedSessionsTx = %d err=%v", rawLeft, err)
	}

	s3, a3, j3 := seedTestJob(t, store, 3)
	jc3, ok, err := store.ClaimNextJob(ctx, now.Add(5*time.Second), time.Minute)
	if err != nil || !ok || jc3.ID != j3 {
		t.Fatalf("claim j3 = (%+v, %v, %v)", jc3, ok, err)
	}
	if _, err := store.SaveAssetTranscript(ctx, jc3.ID, jc3.LeaseToken, s3, a3, []TranscriptSegment{
		{Seq: 0, SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 0, EndMs: 1000, Text: "待清理空会话", CreatedAt: nowStr},
	}, now.Add(5*time.Second)); err != nil {
		t.Fatalf("SaveAssetTranscript s3: %v", err)
	}
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		return deleteEmptySessionRowsTx(ctx, tx, s3)
	}); err != nil {
		t.Fatalf("deleteEmptySessionRowsTx: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM raw_transcript_segments WHERE session_id = ?`, s3).Scan(&rawLeft); err != nil || rawLeft != 0 {
		t.Fatalf("raw_transcript_segments left after deleteEmptySessionRowsTx = %d err=%v", rawLeft, err)
	}
}

func TestReplaceAssetRefinedSegmentsLeaseFencingAndValidation(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "fencing-replace.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(now)
	sessID, assetID, jobID := seedTestJob(t, store, 3)
	job, ok, err := store.ClaimNextJob(ctx, now, time.Minute)
	if err != nil || !ok || job.ID != jobID {
		t.Fatalf("ClaimNextJob = (%+v, %v, %v)", job, ok, err)
	}
	snap, err := store.SaveAssetTranscript(ctx, job.ID, job.LeaseToken, sessID, assetID, []TranscriptSegment{
		{Seq: 0, SpeakerLabel: "spk_0", Channel: "right", StartMs: 0, EndMs: 2000, Text: "原句", CreatedAt: nowStr},
	}, now)
	if err != nil {
		t.Fatalf("SaveAssetTranscript: %v", err)
	}

	// Wrong lease token -> ErrLeaseLost.
	if _, err := store.ReplaceAssetRefinedSegments(ctx, job.ID, "bad-token", sessID, assetID, snap.Segments, true, now.Add(time.Second)); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("bad token err = %v, want ErrLeaseLost", err)
	}

	// Rewrite attempting to mutate raw text -> ValidationError.
	var valErr *ValidationError
	_, err = store.ReplaceAssetRefinedSegments(ctx, job.ID, job.LeaseToken, sessID, assetID, []TranscriptSegment{
		{Seq: 0, SpeakerLabel: "spk_0", Channel: "right", StartMs: 0, EndMs: 2000, Text: "篡改后的原句", CorrectedText: "改写", SourceRawID: snap.Segments[0].SourceRawID, RefinementKind: RefinementKindRewrite, CreatedAt: nowStr},
	}, true, now.Add(time.Second))
	if !errors.As(err, &valErr) {
		t.Fatalf("rewrite mutating raw text err = %v, want *ValidationError", err)
	}
}

func TestReplaceAssetRefinedSegmentsRetainsProvenanceAfterExplicitEnsureAndRejectsUnresolved(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "provenance-ensure.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(now)
	sessID, assetID, jobID := seedTestJob(t, store, 3)

	// Seed a legacy active row with source_raw_id = 0 and no raw_transcript_segments yet.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES (?, ?, 0, 'spk_0', 'right', 0, 3000, '原始听写句', 0.9, ?)
	`, sessID, assetID, nowStr); err != nil {
		t.Fatalf("seed legacy active segment: %v", err)
	}

	// Caller reads active segments BEFORE EnsureAssetRawSnapshot (so beforeSegs[0].SourceRawID == 0).
	beforeSegs, err := store.ListAssetTranscriptSegments(ctx, sessID, assetID)
	if err != nil || len(beforeSegs) != 1 || beforeSegs[0].SourceRawID != 0 {
		t.Fatalf("unexpected pre-ensure segment: %+v err=%v", beforeSegs, err)
	}

	// Caller explicitly calls EnsureAssetRawSnapshot, which creates raw row and backfills DB.
	if err := store.EnsureAssetRawSnapshot(ctx, sessID, assetID); err != nil {
		t.Fatalf("EnsureAssetRawSnapshot: %v", err)
	}
	raws, err := store.ListRawAssetTranscriptSegments(ctx, sessID, assetID)
	if err != nil || len(raws) != 1 {
		t.Fatalf("ListRawAssetTranscriptSegments = (%+v, %v), want 1", raws, err)
	}

	job, ok, err := store.ClaimNextJob(ctx, now, time.Minute)
	if err != nil || !ok || job.ID != jobID {
		t.Fatalf("ClaimNextJob = (%+v, %v, %v)", job, ok, err)
	}

	// Unresolved replacement (ID=0, SourceRawID=0) or negative SourceRawID MUST fail validation and roll back.
	var valErr *ValidationError
	if _, err := store.ReplaceAssetRefinedSegments(ctx, job.ID, job.LeaseToken, sessID, assetID, []TranscriptSegment{
		{Seq: 0, SpeakerLabel: "spk_0", Channel: "right", StartMs: 0, EndMs: 3000, Text: "原始听写句", CorrectedText: "改写", RefinementKind: RefinementKindRewrite, CreatedAt: nowStr},
	}, true, now.Add(time.Second)); !errors.As(err, &valErr) {
		t.Fatalf("unresolved source_raw_id=0 err = %v, want *ValidationError", err)
	}
	if _, err := store.ReplaceAssetRefinedSegments(ctx, job.ID, job.LeaseToken, sessID, assetID, []TranscriptSegment{
		{ID: beforeSegs[0].ID, SourceRawID: -1, Seq: 0, SpeakerLabel: "spk_0", Channel: "right", StartMs: 0, EndMs: 3000, Text: "原始听写句", CorrectedText: "改写", RefinementKind: RefinementKindRewrite, CreatedAt: nowStr},
	}, true, now.Add(time.Second)); !errors.As(err, &valErr) {
		t.Fatalf("negative source_raw_id err = %v, want *ValidationError", err)
	}

	// Passing the previously-read active row (ID = beforeSegs[0].ID, SourceRawID = 0)
	// MUST resolve its already-backfilled source_raw_id from DB instead of storing 0.
	snap, err := store.ReplaceAssetRefinedSegments(ctx, job.ID, job.LeaseToken, sessID, assetID, []TranscriptSegment{
		{
			ID:             beforeSegs[0].ID,
			Seq:            0,
			SpeakerLabel:   "spk_0",
			Channel:        "right",
			StartMs:        0,
			EndMs:          3000,
			Text:           "原始听写句",
			CorrectedText:  "精校改写句",
			RefinementKind: RefinementKindRewrite,
			CreatedAt:      nowStr,
		},
	}, true, now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("ReplaceAssetRefinedSegments with pre-ensure row ID: %v", err)
	}
	if len(snap.Segments) != 1 || snap.Segments[0].SourceRawID != raws[0].ID {
		t.Fatalf("expected source_raw_id=%d, got %+v", raws[0].ID, snap.Segments)
	}
	var sum RefinementSummary
	if err := json.Unmarshal([]byte(snap.Session.RefinementSummaryJSON), &sum); err != nil {
		t.Fatalf("unmarshal refinement summary %q: %v", snap.Session.RefinementSummaryJSON, err)
	}
	wantSum := RefinementSummary{Rewritten: 1, Dropped: 0}
	if sum != wantSum {
		t.Fatalf("refinement summary = %+v, want %+v", sum, wantSum)
	}
}

func TestReplaceAssetRefinedSegmentsRefreshesSelfParticipatedOnLeftDrop(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "self-part-drop.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(now)

	// Sub-case A: Initial transcribe flow (session_speakers empty) dropping sole left [我] segment.
	sessID, assetID, jobID := seedTestJob(t, store, 3)
	job, ok, err := store.ClaimNextJob(ctx, now, time.Minute)
	if err != nil || !ok || job.ID != jobID {
		t.Fatalf("ClaimNextJob = (%+v, %v, %v)", job, ok, err)
	}
	snap0, err := store.SaveAssetTranscript(ctx, job.ID, job.LeaseToken, sessID, assetID, []TranscriptSegment{
		{Seq: 0, SpeakerLabel: SelfSpeakerLabel, Channel: "left", StartMs: 0, EndMs: 1000, Text: "咳了一声", CreatedAt: nowStr},
		{Seq: 1, SpeakerLabel: "spk_0", Channel: "right", StartMs: 1200, EndMs: 5000, Text: "远端正式发言", CreatedAt: nowStr},
	}, now)
	if err != nil {
		t.Fatalf("SaveAssetTranscript: %v", err)
	}
	if !snap0.Session.SelfParticipated {
		t.Fatal("expected initial session self_participated=true")
	}

	// Drop the sole left-track [我] segment, keeping only right-track spk_0.
	snap1, err := store.ReplaceAssetRefinedSegments(ctx, job.ID, job.LeaseToken, sessID, assetID, []TranscriptSegment{
		{
			Seq:          0,
			SpeakerLabel: "spk_0",
			Channel:      "right",
			StartMs:      1200,
			EndMs:        5000,
			Text:         "远端正式发言",
			SourceRawID:  snap0.Segments[1].SourceRawID,
			CreatedAt:    nowStr,
		},
	}, true, now.Add(time.Second))
	if err != nil {
		t.Fatalf("ReplaceAssetRefinedSegments: %v", err)
	}
	if snap1.Session.SelfParticipated {
		t.Fatal("expected self_participated=false immediately after dropping sole [我] left-track segment")
	}

	// Sub-case B: Completed session with stale session_speakers row for [我] during rerun_correct.
	if err := store.CompletePipelineJob(ctx, PipelineCompletion{
		JobID:      job.ID,
		LeaseToken: job.LeaseToken,
		SessionID:  sessID,
		StatsJSON:  "{}",
		Speakers: []SessionSpeaker{
			{SessionID: sessID, SpeakerLabel: SelfSpeakerLabel, TalkDurationMs: 1000, TurnCount: 1, TalkRatio: 0.2},
			{SessionID: sessID, SpeakerLabel: "spk_0", TalkDurationMs: 3800, TurnCount: 1, TalkRatio: 0.8},
		},
		Now: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("CompletePipelineJob: %v", err)
	}
	sessDone, err := store.GetSession(ctx, sessID)
	if err != nil || !sessDone.SelfParticipated {
		t.Fatalf("expected self_participated=true with [我] session_speaker row, got %v err=%v", sessDone.SelfParticipated, err)
	}
	rerunJob, err := store.EnqueueSessionStageRerun(ctx, sessID, "correct", now.Add(3*time.Second))
	if err != nil {
		t.Fatalf("EnqueueSessionStageRerun: %v", err)
	}
	rc, ok, err := store.ClaimNextJob(ctx, now.Add(3*time.Second), time.Minute)
	if err != nil || !ok || rc.ID != rerunJob.ID {
		t.Fatalf("ClaimNextJob rerun = (%+v, %v, %v)", rc, ok, err)
	}
	snap2, err := store.ReplaceAssetRefinedSegments(ctx, rc.ID, rc.LeaseToken, sessID, assetID, []TranscriptSegment{
		{
			Seq:          0,
			SpeakerLabel: "spk_0",
			Channel:      "right",
			StartMs:      1200,
			EndMs:        5000,
			Text:         "远端正式发言",
			SourceRawID:  snap0.Segments[1].SourceRawID,
			CreatedAt:    nowStr,
		},
	}, true, now.Add(4*time.Second))
	if err != nil {
		t.Fatalf("ReplaceAssetRefinedSegments rerun: %v", err)
	}
	if snap2.Session.SelfParticipated {
		t.Fatal("expected self_participated=false after rerun_correct drops sole [我] even when stale session_speakers existed")
	}
}

func TestReplaceAssetRefinedSegmentsRemoteRelabelPreservesNonParticipation(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "remote-relabel-self-part.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(now)
	sessID, assetID, jobID := seedTestJob(t, store, 3)

	job, ok, err := store.ClaimNextJob(ctx, now, time.Minute)
	if err != nil || !ok || job.ID != jobID {
		t.Fatalf("ClaimNextJob = (%+v, %v, %v)", job, ok, err)
	}
	// Dual-track session with ONLY right-track remote speech (no [我] left-track segment).
	snap0, err := store.SaveAssetTranscript(ctx, job.ID, job.LeaseToken, sessID, assetID, []TranscriptSegment{
		{Seq: 0, SpeakerLabel: "spk_0", Channel: "right", StartMs: 1000, EndMs: 4000, Text: "纯远端发言", CreatedAt: nowStr},
	}, now)
	if err != nil {
		t.Fatalf("SaveAssetTranscript: %v", err)
	}
	if err := store.CompletePipelineJob(ctx, PipelineCompletion{
		JobID:      job.ID,
		LeaseToken: job.LeaseToken,
		SessionID:  sessID,
		StatsJSON:  "{}",
		Speakers: []SessionSpeaker{
			{SessionID: sessID, SpeakerLabel: "spk_0", TalkDurationMs: 3000, TurnCount: 1, TalkRatio: 1.0},
		},
		Now: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("CompletePipelineJob: %v", err)
	}

	sessBefore, err := store.GetSession(ctx, sessID)
	if err != nil || sessBefore.SelfParticipated {
		t.Fatalf("expected remote-only dual-track session self_participated=false before relabel, got %v err=%v", sessBefore.SelfParticipated, err)
	}

	// Enqueue rerun_correct and relabel spk_0 -> spk_1 (still pure remote speech, zero [我]).
	rerunJob, err := store.EnqueueSessionStageRerun(ctx, sessID, "correct", now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("EnqueueSessionStageRerun: %v", err)
	}
	rc, ok, err := store.ClaimNextJob(ctx, now.Add(2*time.Second), time.Minute)
	if err != nil || !ok || rc.ID != rerunJob.ID {
		t.Fatalf("ClaimNextJob rerun = (%+v, %v, %v)", rc, ok, err)
	}

	snap1, err := store.ReplaceAssetRefinedSegments(ctx, rc.ID, rc.LeaseToken, sessID, assetID, []TranscriptSegment{
		{
			Seq:            0,
			SpeakerLabel:   "spk_1",
			Channel:        "right",
			StartMs:        1000,
			EndMs:          4000,
			Text:           "纯远端发言",
			SourceRawID:    snap0.Segments[0].SourceRawID,
			RefinementKind: RefinementKindSpeakerFixed,
			CreatedAt:      nowStr,
		},
	}, true, now.Add(3*time.Second))
	if err != nil {
		t.Fatalf("ReplaceAssetRefinedSegments remote relabel: %v", err)
	}
	if snap1.Session.SelfParticipated {
		t.Fatal("relabeling spk_0 -> spk_1 in a remote-only dual-track session must preserve self_participated=false")
	}
	sessAfter, err := store.GetSession(ctx, sessID)
	if err != nil || sessAfter.SelfParticipated {
		t.Fatalf("persisted self_participated after remote relabel = %v (err=%v), want false", sessAfter.SelfParticipated, err)
	}
}
