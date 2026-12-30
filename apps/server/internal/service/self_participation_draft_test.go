package service

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

func TestSelfParticipatedPendingSelfDraftLifecycle(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "svc-self-part.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	nowStr := db.FormatTimestamp(now)

	vecSelf, _ := voiceprint.NormalizeL2([]float32{1, 0, 0, 0})
	// Vector with cosine similarity ~0.62 to vecSelf (triggers pending draft -> [我], below 0.72 auto-bind).
	vecNearSelf, _ := voiceprint.NormalizeL2([]float32{0.62, 0.7846, 0, 0})
	// Vector orthogonal to vecSelf initially, but matching vecNearSelf strongly once promoted!
	vecRetroSelf, _ := voiceprint.NormalizeL2([]float32{0.40, 0.9165, 0, 0})

	var selfID, otherID string
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-self-gallery', 'self gallery', 'offline_bean', ?, ?, 20000, 'done', ?, ?)
	`, nowStr, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("seed s-self-gallery: %v", err)
	}
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		selfSpk, err := db.EnsureSelfSpeakerTx(ctx, tx, nowStr)
		if err != nil {
			return err
		}
		selfID = selfSpk.ID
		otherID = "spk-colleague"
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
			VALUES (?, '蔺心所', 0, '', ?, ?)
		`, otherID, nowStr, nowStr); err != nil {
			return err
		}
		return db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
			ID: "emb-self-seed", SpeakerID: selfID, SessionID: "s-self-gallery",
			SpeakerLabel: db.SelfSpeakerLabel, SourceType: "offline_bean", ModelID: "wespeaker-v1",
			Dim: 4, VectorBlob: voiceprint.EncodeVectorBlob(vecSelf),
			SpeechMs: 20000, QualityScore: 0.95, Verified: true, CreatedAt: nowStr,
		}, 10)
	}); err != nil {
		t.Fatalf("seed speakers/gallery: %v", err)
	}

	seedMonoSession := func(id string, selfPart int) {
		t.Helper()
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, self_participated, created_at, updated_at)
			VALUES (?, ?, 'offline_bean', ?, ?, 60000, ?, 'done', ?, ?, ?)
		`, id, id, nowStr, nowStr, "a-"+id, selfPart, nowStr, nowStr); err != nil {
			t.Fatalf("seed session %s: %v", id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES (?, ?, 'primary', 'offline_bean', 'mono_mixed', ?, ?, 60000, ?, 100, 'archive/a.ogg', '{}', ?)
		`, "a-"+id, id, nowStr, nowStr, "sha-"+id, nowStr); err != nil {
			t.Fatalf("seed asset %s: %v", id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, resolution_source, updated_at)
			VALUES (?, 'spk_0', '', 30000, 10, 1.0, '', ?)
		`, id, nowStr); err != nil {
			t.Fatalf("seed speaker %s: %v", id, err)
		}
		if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
			return db.RecordVoiceprintAttemptTx(ctx, tx, id, "wespeaker-v1", "done", nowStr)
		}); err != nil {
			t.Fatalf("seed vp attempt %s: %v", id, err)
		}
	}

	svc, err := New(store, nil,
		WithVoiceprint(VoiceprintConfig{
			Enabled:    true,
			ModelID:    "wespeaker-v1",
			Thresholds: voiceprint.DefaultMatchThresholds(),
		}),
	)
	if err != nil {
		t.Fatalf("New service: %v", err)
	}
	svc.now = func() time.Time { return now }

	// Case A: Rejecting a pending [我] draft flips self_participated from true -> false.
	seedMonoSession("s-reject-self", 1)
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
		VALUES ('d-reject-self', 's-reject-self', 'rename_speaker', ?, 'spk_0: spk_0 -> 我', 'vp', 'pending_review', 'voiceprint', '{"display_name":""}', ?)
	`, `{"speaker_label":"spk_0","display_name":"我","speaker_id":"`+selfID+`","confidence":0.62,"margin":0.1}`, nowStr); err != nil {
		t.Fatalf("seed d-reject-self: %v", err)
	}
	if _, err := svc.RejectDraft(ctx, "d-reject-self"); err != nil {
		t.Fatalf("RejectDraft: %v", err)
	}
	sess, err := store.GetSession(ctx, "s-reject-self")
	if err != nil {
		t.Fatalf("GetSession(s-reject-self): %v", err)
	}
	if sess.SelfParticipated {
		t.Fatal("rejecting the only pending [我] draft must fold mono session to self_participated=false")
	}

	// Case B: Approving a contested non-self draft (蔺心所 0.55 vs 我 0.53) must mark draft approved BEFORE recomputing,
	// so the session immediately folds to self_participated=false instead of seeing the just-approved draft as pending.
	seedMonoSession("s-approve-contested-other", 1)
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
		VALUES ('d-contested-other', 's-approve-contested-other', 'rename_speaker', ?, 'spk_0: spk_0 -> 蔺心所', 'vp', 'pending_review', 'voiceprint', '{"display_name":""}', ?)
	`, `{"speaker_label":"spk_0","display_name":"蔺心所","speaker_id":"`+otherID+`","confidence":0.5509,"margin":0.024,"candidates":[{"speaker_id":"`+otherID+`","display_name":"蔺心所","score":0.5509},{"speaker_id":"`+selfID+`","display_name":"我","is_self":true,"score":0.5269}]}`, nowStr); err != nil {
		t.Fatalf("seed d-contested-other: %v", err)
	}
	if _, err := svc.ApproveDraft(ctx, "d-contested-other"); err != nil {
		t.Fatalf("ApproveDraft(d-contested-other): %v", err)
	}
	sess, err = store.GetSession(ctx, "s-approve-contested-other")
	if err != nil {
		t.Fatalf("GetSession(s-approve-contested-other): %v", err)
	}
	if sess.SelfParticipated {
		t.Fatal("approving contested non-self draft (confirming speaker is not [我]) must fold mono session to self_participated=false")
	}

	// Case C: BatchReviewDrafts(reject) also recomputes self_participated -> false.
	seedMonoSession("s-batch-reject", 1)
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
		VALUES ('d-batch-reject', 's-batch-reject', 'rename_speaker', ?, 'spk_0: spk_0 -> 我', 'vp', 'pending_review', 'voiceprint', '{"display_name":""}', ?)
	`, `{"speaker_label":"spk_0","display_name":"我","speaker_id":"`+selfID+`","confidence":0.61}`, nowStr); err != nil {
		t.Fatalf("seed d-batch-reject: %v", err)
	}
	batchRes, err := svc.BatchReviewDrafts(ctx, BatchReviewDraftsInput{
		Action:   "reject",
		DraftIDs: []string{"d-batch-reject"},
	})
	if err != nil || batchRes.Processed != 1 {
		t.Fatalf("BatchReviewDrafts(reject) = (%+v, %v), want processed=1", batchRes, err)
	}
	sess, err = store.GetSession(ctx, "s-batch-reject")
	if err != nil {
		t.Fatalf("GetSession(s-batch-reject): %v", err)
	}
	if sess.SelfParticipated {
		t.Fatal("batch rejecting pending [我] draft must fold mono session to self_participated=false")
	}

	// Case D: ProposeEditRawPayload proposing spk_0 -> 我 on a folded mono session unfolds it to true,
	// and rejecting it re-folds back to false.
	seedMonoSession("s-propose-self", 0)
	propOut, err := svc.ProposeEditRawPayload(ctx, "s-propose-self", "rename_speaker", []byte(`{"speaker_label":"spk_0","display_name":"我"}`), "agent hint")
	if err != nil {
		t.Fatalf("ProposeEditRawPayload: %v", err)
	}
	sess, err = store.GetSession(ctx, "s-propose-self")
	if err != nil {
		t.Fatalf("GetSession(s-propose-self after propose): %v", err)
	}
	if !sess.SelfParticipated {
		t.Fatal("proposing rename_speaker -> 我 on folded mono session must unfold self_participated=true")
	}
	if _, err := svc.RejectDraft(ctx, propOut.DraftID); err != nil {
		t.Fatalf("RejectDraft(proposed): %v", err)
	}
	sess, err = store.GetSession(ctx, "s-propose-self")
	if err != nil {
		t.Fatalf("GetSession(s-propose-self after reject): %v", err)
	}
	if sess.SelfParticipated {
		t.Fatal("rejecting proposed rename_speaker -> 我 must re-fold mono session to self_participated=false")
	}

	// Case E: Approving [我] draft in s-approve-self promotes its embedding and triggers RunRetroactiveMatchTx,
	// which creates a new -> [我] draft on previously folded s-retro-folded and automatically unfolds it to true!
	seedMonoSession("s-approve-self", 1)
	seedMonoSession("s-retro-folded", 0)
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
			ID: "emb-near-self", SpeakerID: "", SessionID: "s-approve-self",
			SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "wespeaker-v1",
			Dim: 4, VectorBlob: voiceprint.EncodeVectorBlob(vecNearSelf),
			SpeechMs: 25000, QualityScore: 0.9, Verified: false, CreatedAt: nowStr,
		}, 0); err != nil {
			return err
		}
		return db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
			ID: "emb-retro-self", SpeakerID: "", SessionID: "s-retro-folded",
			SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "wespeaker-v1",
			Dim: 4, VectorBlob: voiceprint.EncodeVectorBlob(vecRetroSelf),
			SpeechMs: 25000, QualityScore: 0.9, Verified: false, CreatedAt: nowStr,
		}, 0)
	}); err != nil {
		t.Fatalf("seed unmatched embeddings: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
		VALUES ('d-approve-self', 's-approve-self', 'rename_speaker', ?, 'spk_0: spk_0 -> 我', 'vp', 'pending_review', 'voiceprint', '{"display_name":""}', ?)
	`, `{"speaker_label":"spk_0","display_name":"我","speaker_id":"`+selfID+`","confidence":0.62,"margin":0.1}`, nowStr); err != nil {
		t.Fatalf("seed d-approve-self: %v", err)
	}
	approved, err := svc.ApproveDraft(ctx, "d-approve-self")
	if err != nil {
		t.Fatalf("ApproveDraft(d-approve-self): %v", err)
	}
	if approved.RetroactiveDraftsCreated < 1 {
		t.Fatalf("expected retroactive draft created on s-retro-folded, got %d", approved.RetroactiveDraftsCreated)
	}
	sessApproved, err := store.GetSession(ctx, "s-approve-self")
	if err != nil || !sessApproved.SelfParticipated {
		t.Fatalf("s-approve-self should stay self_participated=true, got (%+v, %v)", sessApproved, err)
	}
	sessRetro, err := store.GetSession(ctx, "s-retro-folded")
	if err != nil {
		t.Fatalf("GetSession(s-retro-folded): %v", err)
	}
	if !sessRetro.SelfParticipated {
		t.Fatal("retroactive -> [我] draft creation must automatically unfold previously folded s-retro-folded to self_participated=true")
	}
}
