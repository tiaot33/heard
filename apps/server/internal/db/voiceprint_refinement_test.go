package db

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestVoiceprintTranscriptHashIgnoresPureTextCorrections(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(now)

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s-hash', 'Hash Test', 'meeting', 'offline_bean', ?, ?, 10000, 'a-hash', 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, asr_done, correction_done, created_at)
			VALUES ('a-hash', 's-hash', 'primary', 'offline_bean', 'mono_mixed', 'sha-hash', 100, 'archive/a.ogg', '{}', ?, ?, 10000, 1, 0, ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, words_json, created_at)
			VALUES ('s-hash', 'a-hash', 0, 'spk_0', 'mixed', 0, 5000, '原文飞数', '', '[{"text":"原文","start_ms":0,"end_ms":2000}]', ?)
		`, nowStr)
		return err
	}); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	h1, err := store.VoiceprintTranscriptHash(ctx, "s-hash")
	if err != nil || h1 == "" {
		t.Fatalf("VoiceprintTranscriptHash = (%q, %v)", h1, err)
	}
	segs, err := store.ListTranscriptSegmentsWithWords(ctx, "s-hash")
	if err != nil {
		t.Fatalf("ListTranscriptSegmentsWithWords: %v", err)
	}
	if got := ComputeVoiceprintTranscriptHashFromSegments(segs); got != h1 {
		t.Fatalf("ComputeVoiceprintTranscriptHashFromSegments = %q, want %q", got, h1)
	}

	// Updating corrected_text and audio_assets.correction_done MUST NOT change the structural voiceprint hash.
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE transcript_segments SET corrected_text = '原文飞书' WHERE session_id = 's-hash'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE audio_assets SET correction_done = 1 WHERE id = 'a-hash'`)
		return err
	}); err != nil {
		t.Fatalf("update pure-text correction: %v", err)
	}
	h2, err := store.VoiceprintTranscriptHash(ctx, "s-hash")
	if err != nil {
		t.Fatalf("VoiceprintTranscriptHash after text edit: %v", err)
	}
	if h2 != h1 {
		t.Fatalf("pure-text correction changed voiceprint structural hash: %q -> %q", h1, h2)
	}

	// Changing speaker_label MUST change the structural hash.
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE transcript_segments SET speaker_label = 'spk_1' WHERE session_id = 's-hash'`)
		return err
	}); err != nil {
		t.Fatalf("update speaker_label: %v", err)
	}
	h3, err := store.VoiceprintTranscriptHash(ctx, "s-hash")
	if err != nil {
		t.Fatalf("VoiceprintTranscriptHash after relabel: %v", err)
	}
	if h3 == h1 {
		t.Fatal("speaker_label change did not invalidate voiceprint structural hash")
	}

	// CommitVoiceprintJobWithSnapshot must skip fn (including RecordVoiceprintAttemptTx) and settle as done/stale_transcript.
	jobID, created, err := store.EnqueueVoiceprintJob(ctx, "s-hash", "a-hash", "queued", now)
	if err != nil || !created {
		t.Fatalf("EnqueueVoiceprintJob = (%q, %v, %v)", jobID, created, err)
	}
	claimed, ok, err := store.ClaimNextJobOfTypes(ctx, now, 5*time.Minute, []string{"voiceprint"})
	if err != nil || !ok || claimed.ID != jobID {
		t.Fatalf("ClaimNextJobOfTypes = (%+v, %v, %v)", claimed, ok, err)
	}

	fnCalled := false
	if err := store.CommitVoiceprintJobWithSnapshot(ctx, claimed.ID, claimed.LeaseToken, h1, now, func(tx *sql.Tx, sess Session, nowStr string) (string, string, error) {
		fnCalled = true
		return "done", "", RecordVoiceprintAttemptTx(ctx, tx, sess.ID, "m1", "done", nowStr)
	}); err != nil {
		t.Fatalf("CommitVoiceprintJobWithSnapshot: %v", err)
	}
	if fnCalled {
		t.Fatal("expected voiceprint commit callback to be skipped on stale transcript hash")
	}

	var (
		jobStatus    string
		jobStage     string
		attemptCount int
	)
	if err := store.Reader().QueryRowContext(ctx, `SELECT status, stage FROM jobs WHERE id = ?`, jobID).Scan(&jobStatus, &jobStage); err != nil {
		t.Fatalf("query voiceprint job: %v", err)
	}
	if jobStatus != "done" || jobStage != "stale_transcript" {
		t.Fatalf("stale voiceprint job = (%q, %q), want (done, stale_transcript)", jobStatus, jobStage)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM voiceprint_attempts WHERE session_id = 's-hash'`).Scan(&attemptCount); err != nil {
		t.Fatalf("count voiceprint_attempts: %v", err)
	}
	if attemptCount != 0 {
		t.Fatalf("expected 0 voiceprint_attempts when skipped due to stale_transcript, got %d", attemptCount)
	}
}

func TestResetSessionVoiceprintAfterStructuralChangeAndCompletePipelineJobPreservation(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(now)

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
			VALUES
				('spk-id-confirmed', '确认嘉宾', 0, '', ?, ?),
				('spk-id-wrong', '旧错人名', 0, '', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s-vp', 'VP Reset Test', 'meeting', 'offline_bean', ?, ?, 20000, 'a-vp', 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, asr_done, correction_done, created_at)
			VALUES ('a-vp', 's-vp', 'primary', 'offline_bean', 'mono_mixed', 'sha-vp', 100, 'archive/a.ogg', '{}', ?, ?, 20000, 1, 1, ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		// Active segments after structural change: only spk_0 and spk_1 exist (spk_vanish has 0 turns!).
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
			VALUES
				('s-vp', 'a-vp', 0, 'spk_0', 'mixed', 0, 5000, '前半句', ?),
				('s-vp', 'a-vp', 1, 'spk_1', 'mixed', 5000, 10000, '后半句', ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		// Existing session_speakers: spk_0 has unconfirmed voiceprint binding; spk_vanish is confirmed_at != '' with prior metrics.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, speaker_id, display_name, talk_duration_ms, turn_count, talk_ratio, resolution_source, confidence, confirmed_at, updated_at)
			VALUES
				('s-vp', 'spk_0', 'spk-id-wrong', '旧错人名', 8000, 2, 0.8, 'voiceprint', 0.88, '', ?),
				('s-vp', 'spk_vanish', 'spk-id-confirmed', '确认嘉宾', 2000, 1, 0.2, 'manual', 1.0, ?, ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		// Embeddings: verified=0 for spk_0 (must be deleted); verified=1 for spk_vanish (must be detached, NOT deleted); verified=1 for spk_0 (kept).
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO speaker_embeddings (id, speaker_id, session_id, speaker_label, source_type, model_id, dim, vector_blob, speech_ms, quality_score, verified, sample_start_ms, sample_end_ms, created_at)
			VALUES
				('emb-unver', NULL, 's-vp', 'spk_0', 'offline_bean', 'm1', 2, X'0000803F00000000', 4000, 0.9, 0, 0, 4000, ?),
				('emb-ver-vanish', 'spk-id-confirmed', 's-vp', 'spk_vanish', 'offline_bean', 'm1', 2, X'0000803F00000000', 4000, 0.9, 1, 1000, 5000, ?),
				('emb-ver-keep', 'spk-id-confirmed', 's-vp', 'spk_0', 'offline_bean', 'm2', 2, X'0000803F00000000', 4000, 0.9, 1, 0, 4000, ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if err := RecordVoiceprintAttemptTx(ctx, tx, "s-vp", "m1", "done", nowStr); err != nil {
			return err
		}
		// Pending rename drafts: voiceprint & hybrid must be deleted; manual/pipeline drafts left for normal draft handling.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
			VALUES
				('d-vp', 's-vp', 'rename_speaker', '{"speaker_label":"spk_0","display_name":"旧错人名"}', 'diff', 'vp', 'pending_review', 'voiceprint', '{}', ?),
				('d-hyb', 's-vp', 'rename_speaker', '{"speaker_label":"spk_0","display_name":"旧错人名"}', 'diff', 'hyb', 'pending_review', 'hybrid', '{}', ?),
				('d-agent', 's-vp', 'rename_speaker', '{"speaker_label":"spk_0","display_name":"外部建议"}', 'diff', 'agent', 'pending_review', 'agent', '{}', ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed reset test: %v", err)
	}

	// Enqueue and claim an in-flight processing voiceprint job, plus enqueue and claim a rerun_correct job.
	oldVPJobID, created, err := store.EnqueueVoiceprintJob(ctx, "s-vp", "a-vp", "queued", now)
	if err != nil || !created {
		t.Fatalf("EnqueueVoiceprintJob = (%q, %v, %v)", oldVPJobID, created, err)
	}
	oldVPJob, ok, err := store.ClaimNextJobOfTypes(ctx, now, 5*time.Minute, []string{"voiceprint"})
	if err != nil || !ok || oldVPJob.ID != oldVPJobID {
		t.Fatalf("claim old voiceprint job = (%+v, %v, %v)", oldVPJob, ok, err)
	}

	rerunJob, err := store.EnqueueSessionStageRerun(ctx, "s-vp", "correct", now)
	if err != nil {
		t.Fatalf("EnqueueSessionStageRerun: %v", err)
	}
	claimedRerun, ok, err := store.ClaimNextJobOfTypes(ctx, now, 5*time.Minute, []string{"rerun_correct"})
	if err != nil || !ok || claimedRerun.ID != rerunJob.ID {
		t.Fatalf("claim rerun_correct = (%+v, %v, %v)", claimedRerun, ok, err)
	}

	compRes, err := store.CompletePipelineJobWithResult(ctx, PipelineCompletion{
		JobID:      claimedRerun.ID,
		LeaseToken: claimedRerun.LeaseToken,
		SessionID:  "s-vp",
		Speakers: []SessionSpeaker{
			{SessionID: "s-vp", SpeakerLabel: "spk_0", TalkDurationMs: 5000, TurnCount: 1, TalkRatio: 0.5},
			{SessionID: "s-vp", SpeakerLabel: "spk_1", TalkDurationMs: 5000, TurnCount: 1, TalkRatio: 0.5},
		},
		StatsJSON:         `{}`,
		ResetVoiceprint:   true,
		EnqueueVoiceprint: true,
		Now:               now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CompletePipelineJobWithResult: %v", err)
	}

	// 1. Old processing voiceprint job settled as done/superseded and returned in CancelledLeases.
	if compRes.VoiceprintReset.SupersededJobs != 1 || len(compRes.VoiceprintReset.CancelledLeases) != 1 ||
		compRes.VoiceprintReset.CancelledLeases[0] != (CancelledJobLease{JobID: oldVPJob.ID, LeaseToken: oldVPJob.LeaseToken}) {
		t.Fatalf("unexpected voiceprint supersede result: %+v", compRes.VoiceprintReset)
	}
	var oldStatus, oldStage, oldLease string
	if err := store.Reader().QueryRowContext(ctx, `SELECT status, stage, COALESCE(lease_token, '') FROM jobs WHERE id = ?`, oldVPJob.ID).Scan(&oldStatus, &oldStage, &oldLease); err != nil {
		t.Fatalf("query old voiceprint job: %v", err)
	}
	if oldStatus != "done" || oldStage != "superseded" || oldLease != "" {
		t.Fatalf("old voiceprint job = (%q, %q, %q), want (done, superseded, '')", oldStatus, oldStage, oldLease)
	}

	// 2. Fresh voiceprint job enqueued in same transaction.
	if !compRes.VoiceprintReset.Enqueued || compRes.VoiceprintReset.EnqueuedJobID == "" || compRes.VoiceprintReset.EnqueuedJobID == oldVPJob.ID {
		t.Fatalf("expected fresh voiceprint job enqueued: %+v", compRes.VoiceprintReset)
	}

	// 3. verified=0 deleted; verified=1 for vanished label detached (session_id IS NULL); verified=1 for surviving label intact.
	var unverCount int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speaker_embeddings WHERE id = 'emb-unver'`).Scan(&unverCount)
	if unverCount != 0 {
		t.Fatalf("verified=0 embedding was not deleted")
	}
	var vanishSess sql.NullString
	var vanishVer int
	if err := store.Reader().QueryRowContext(ctx, `SELECT session_id, verified FROM speaker_embeddings WHERE id = 'emb-ver-vanish'`).Scan(&vanishSess, &vanishVer); err != nil {
		t.Fatalf("verified=1 vanished embedding unexpectedly deleted: %v", err)
	}
	if vanishSess.Valid || vanishVer != 1 {
		t.Fatalf("verified=1 vanished embedding = (session_id=%v, verified=%d), want (NULL, 1)", vanishSess, vanishVer)
	}
	var keepSess sql.NullString
	if err := store.Reader().QueryRowContext(ctx, `SELECT session_id FROM speaker_embeddings WHERE id = 'emb-ver-keep'`).Scan(&keepSess); err != nil || !keepSess.Valid || keepSess.String != "s-vp" {
		t.Fatalf("surviving verified=1 embedding unexpectedly altered: (%v, %v)", keepSess, err)
	}

	// 4. session_speakers: spk_0 unconfirmed voiceprint binding NOT resurrected; spk_vanish confirmed metadata preserved with 0 metrics!
	speakers, err := store.ListSessionSpeakers(ctx, "s-vp")
	if err != nil {
		t.Fatalf("ListSessionSpeakers: %v", err)
	}
	byLabel := make(map[string]SessionSpeaker, len(speakers))
	for _, sp := range speakers {
		byLabel[sp.SpeakerLabel] = sp
	}
	if byLabel["spk_0"].DisplayName != "" || byLabel["spk_0"].ResolutionSource != "" || byLabel["spk_0"].SpeakerID != "" {
		t.Fatalf("spk_0 unconfirmed voiceprint binding was resurrected: %+v", byLabel["spk_0"])
	}
	vanishSpk, ok := byLabel["spk_vanish"]
	if !ok {
		t.Fatalf("confirmed zero-turn speaker spk_vanish was dropped from session_speakers: %+v", speakers)
	}
	if vanishSpk.ConfirmedAt == "" || vanishSpk.DisplayName != "确认嘉宾" || vanishSpk.SpeakerID != "spk-id-confirmed" ||
		vanishSpk.TurnCount != 0 || vanishSpk.TalkDurationMs != 0 || vanishSpk.TalkRatio != 0 {
		t.Fatalf("confirmed zero-turn speaker metadata/metrics wrong: %+v", vanishSpk)
	}

	// 5. Pending voiceprint/hybrid rename drafts deleted; unrelated agent draft preserved.
	drafts, err := store.ListEditDrafts(ctx, "s-vp")
	if err != nil {
		t.Fatalf("ListEditDrafts: %v", err)
	}
	if len(drafts) != 1 || drafts[0].ID != "d-agent" {
		t.Fatalf("unexpected remaining drafts after voiceprint reset: %+v", drafts)
	}

	// 6. voiceprint_attempts cleared.
	var attCnt int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM voiceprint_attempts WHERE session_id = 's-vp'`).Scan(&attCnt)
	if attCnt != 0 {
		t.Fatalf("voiceprint_attempts not cleared: %d", attCnt)
	}

	// 7. media_or_noise session MUST NOT enqueue a fresh voiceprint job.
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET kind = ? WHERE id = 's-vp'`, SessionKindMediaOrNoise)
		return err
	}); err != nil {
		t.Fatalf("mark session media_or_noise: %v", err)
	}
	noiseRes, err := store.ResetSessionVoiceprintAfterStructuralChange(ctx, "s-vp", now.Add(2*time.Second), ResetSessionVoiceprintOptions{EnqueueNew: true})
	if err != nil {
		t.Fatalf("ResetSessionVoiceprintAfterStructuralChange(media_or_noise): %v", err)
	}
	if noiseRes.SupersededJobs != 1 || noiseRes.Enqueued {
		t.Fatalf("media_or_noise session should supersede old job and skip re-enqueue: %+v", noiseRes)
	}
}

func TestReplaceSessionAssetsRefinedSegmentsRemapsConcurrentConfirmedChunkLabel(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(now)

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s-chunk-remap', 'Chunk Remap', 'meeting', 'desktop_macos', ?, ?, 10000, 'a-c1', 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, chunk_index, role, source_type, channel_layout, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, asr_done, correction_done, created_at)
			VALUES ('a-c1', 's-chunk-remap', 1, 'primary', 'desktop_macos', 'mono_mixed', 'sha-c1', 100, 'archive/c1.ogg', '{}', ?, ?, 10000, 1, 1, ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
			VALUES ('s-chunk-remap', 'a-c1', 0, 'c1_spk_0', 'mixed', 0, 6000, '原始一句', ?)
		`, nowStr); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, resolution_source, confidence, confirmed_at, updated_at)
			VALUES ('s-chunk-remap', 'c1_spk_1', '并发确认嘉宾', 0, 0, 0, 'manual', 1.0, ?, ?)
		`, nowStr, nowStr)
		return err
	}); err != nil {
		t.Fatalf("seed chunk remap: %v", err)
	}

	if err := store.EnsureAssetRawSnapshot(ctx, "s-chunk-remap", "a-c1"); err != nil {
		t.Fatalf("EnsureAssetRawSnapshot: %v", err)
	}
	raws, err := store.ListRawAssetTranscriptSegments(ctx, "s-chunk-remap", "a-c1")
	if err != nil || len(raws) != 1 {
		t.Fatalf("ListRawAssetTranscriptSegments = (%+v, %v)", raws, err)
	}

	job, err := store.EnqueueSessionStageRerun(ctx, "s-chunk-remap", "correct", now)
	if err != nil {
		t.Fatalf("EnqueueSessionStageRerun: %v", err)
	}
	claimed, ok, err := store.ClaimNextJobOfTypes(ctx, now, 5*time.Minute, []string{"rerun_correct"})
	if err != nil || !ok || claimed.ID != job.ID {
		t.Fatalf("claim rerun_correct = (%+v, %v, %v)", claimed, ok, err)
	}

	callerSegs := []TranscriptSegment{
		{SessionID: "s-chunk-remap", AssetID: "a-c1", Seq: 0, SpeakerLabel: "c1_spk_0", Channel: "mixed", StartMs: 0, EndMs: 2000, Text: "第一句", SourceRawID: raws[0].ID, RefinementKind: RefinementKindSplit},
		{SessionID: "s-chunk-remap", AssetID: "a-c1", Seq: 1, SpeakerLabel: "c1_spk_1", Channel: "mixed", StartMs: 2000, EndMs: 4000, Text: "新嘉宾乙", SourceRawID: raws[0].ID, RefinementKind: RefinementKindSplit},
		{SessionID: "s-chunk-remap", AssetID: "a-c1", Seq: 2, SpeakerLabel: "c1_spk_2", Channel: "mixed", StartMs: 4000, EndMs: 6000, Text: "嘉宾甲", SourceRawID: raws[0].ID, RefinementKind: RefinementKindSplit},
	}
	snap, err := store.ReplaceSessionAssetsRefinedSegments(ctx, claimed.ID, claimed.LeaseToken, "s-chunk-remap", []AssetRefinedSegments{
		{
			AssetID:            "a-c1",
			Segments:           callerSegs,
			MarkDone:           true,
			AllocatedNewLabels: []string{"c1_spk_1", "c1_spk_2"},
		},
	}, now.Add(time.Second))
	if err != nil {
		t.Fatalf("ReplaceSessionAssetsRefinedSegments: %v", err)
	}
	if callerSegs[1].SpeakerLabel != "c1_spk_1" {
		t.Fatalf("ReplaceSessionAssetsRefinedSegments mutated caller's slice: %+v", callerSegs)
	}
	if len(snap.Segments) != 3 || snap.Segments[0].SpeakerLabel != "c1_spk_0" || snap.Segments[1].SpeakerLabel != "c1_spk_3" || snap.Segments[2].SpeakerLabel != "c1_spk_2" {
		t.Fatalf("expected c1_spk_1 atomically remapped to c1_spk_3 while preserving chunk prefix, got %+v", snap.Segments)
	}
}
