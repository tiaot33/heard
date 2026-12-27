package service

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/pipeline"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

type stubServiceExtractor struct {
	health voiceprint.HealthStatus
}

func (s *stubServiceExtractor) Extract(context.Context, []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
	return voiceprint.ExtractResponse{}, nil
}

func (s *stubServiceExtractor) Health(context.Context) voiceprint.HealthStatus {
	return s.health
}

func TestSingleTrackSelfStatsSearchUnificationAndRetroactiveMatching(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "svc-vp.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	svc, err := New(store, nil, WithVoiceprint(VoiceprintConfig{
		Enabled:              true,
		Mode:                 "cli",
		ModelID:              "campplus-v1",
		Extractor:            &stubServiceExtractor{health: voiceprint.HealthStatus{OK: true, Mode: "cli", ModelID: "campplus-v1", Message: "ready"}},
		Thresholds:           voiceprint.DefaultMatchThresholds(),
		MaxSamplesPerSpeaker: 20,
	}))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	nowStr := db.FormatTimestamp(now)

	aliceBlob := voiceprint.EncodeVectorBlob([]float32{0, 1, 0, 0})
	aliceNearBlob := voiceprint.EncodeVectorBlob([]float32{0.05, 0.99, 0, 0})
	selfBlob := voiceprint.EncodeVectorBlob([]float32{1, 0, 0, 0})

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, s := range []struct {
			id, title, kind, dupOf string
		}{
			{"s-bean-1", "Bean 1", "conversation", ""},
			{"s-bean-2", "Bean 2", "conversation", ""},
			{"s-dup", "Bean Dup", "conversation", "s-bean-1"},
		} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, duplicate_of_session_id, created_at, updated_at)
				VALUES (?, ?, ?, 'offline_bean', ?, ?, 60000, ?, 'done', ?, ?, ?)
			`, s.id, s.title, s.kind, nowStr, db.FormatTimestamp(now.Add(time.Minute)), "a-"+s.id, s.dupOf, nowStr, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
				VALUES (?, ?, 'primary', 'offline_bean', 'mono_mixed', ?, ?, 60000, ?, 100, 'archive/x.wav', '{}', ?)
			`, "a-"+s.id, s.id, nowStr, db.FormatTimestamp(now.Add(time.Minute)), "sha-"+s.id, nowStr); err != nil {
				return err
			}
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
			VALUES
				('s-bean-1', 'a-s-bean-1', 0, 'spk_0', 'mixed', 0, 20000, '单轨录音豆本人发言测试量子加密方案。', ?),
				('s-bean-1', 'a-s-bean-1', 1, 'spk_1', 'mixed', 21000, 40000, '同事张三负责推进接口联调。', ?),
				('s-bean-2', 'a-s-bean-2', 0, 'spk_0', 'mixed', 0, 15000, '历史会议里张三也提到过接口联调。', ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
			VALUES
				('s-bean-1', 'spk_0', '', 20000, 1, 0.5, ?),
				('s-bean-1', 'spk_1', '', 20000, 1, 0.5, ?),
				('s-bean-2', 'spk_0', '', 15000, 1, 1.0, ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}

		for _, e := range []db.SpeakerEmbedding{
			{SessionID: "s-bean-1", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "campplus-v1", Dim: 4, VectorBlob: selfBlob, SpeechMs: 9000, QualityScore: 0.9, SampleStartMs: 0, SampleEndMs: 9000, CreatedAt: nowStr},
			{SessionID: "s-bean-1", SpeakerLabel: "spk_1", SourceType: "offline_bean", ModelID: "campplus-v1", Dim: 4, VectorBlob: aliceBlob, SpeechMs: 9000, QualityScore: 0.9, SampleStartMs: 21000, SampleEndMs: 30000, CreatedAt: nowStr},
			{SessionID: "s-bean-2", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "campplus-v1", Dim: 4, VectorBlob: aliceNearBlob, SpeechMs: 8000, QualityScore: 0.85, SampleStartMs: 1000, SampleEndMs: 9000, CreatedAt: nowStr},
			{SessionID: "s-dup", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "campplus-v1", Dim: 4, VectorBlob: aliceNearBlob, SpeechMs: 8000, QualityScore: 0.85, CreatedAt: nowStr},
		} {
			if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, e, 0); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed service test: %v", err)
	}

	selfOut, err := svc.AssignSessionSpeaker(ctx, "s-bean-1", "spk_0", AssignSpeakerInput{MarkSelf: true})
	if err != nil {
		t.Fatalf("AssignSessionSpeaker mark_self: %v", err)
	}
	if !selfOut.IsSelf || selfOut.DisplayName != "我" || selfOut.ResolutionSource != "manual" {
		t.Fatalf("unexpected mark_self output: %+v", selfOut)
	}

	vst, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{Period: "day"})
	if err != nil {
		t.Fatalf("GetVoiceStats: %v", err)
	}
	if vst.SelfTalkDurationMs != 20000 || vst.RemoteTalkDuration != 35000 || vst.SelfTalkRatio <= 0.3 {
		t.Fatalf("unexpected voice stats with single-track self: %+v", vst)
	}

	for _, spkFilter := range []string{"我", "[我]"} {
		sr, err := svc.SearchMemories(ctx, SearchMemoriesInput{Query: "量子加密", Speaker: spkFilter})
		if err != nil {
			t.Fatalf("SearchMemories(%q): %v", spkFilter, err)
		}
		if len(sr.Results) != 1 || sr.Results[0].SessionID != "s-bean-1" || sr.Results[0].SpeakerLabel != "spk_0" {
			t.Fatalf("SearchMemories(%q) = %+v, want s-bean-1 spk_0", spkFilter, sr.Results)
		}
	}

	if _, err := svc.AssignSessionSpeaker(ctx, "s-bean-1", "spk_0", AssignSpeakerInput{Unbind: true}); err != nil {
		t.Fatalf("unbind single-track self failed: %v", err)
	}
	if _, err := svc.AssignSessionSpeaker(ctx, "s-bean-1", "spk_0", AssignSpeakerInput{MarkSelf: true}); err != nil {
		t.Fatalf("re-mark single-track self failed: %v", err)
	}

	aliceOut, err := svc.RenameSessionSpeaker(ctx, "s-bean-1", "spk_1", "张三")
	if err != nil {
		t.Fatalf("RenameSessionSpeaker Alice: %v", err)
	}
	if aliceOut.RetroactiveDraftsCreated != 1 {
		t.Fatalf("RetroactiveDraftsCreated = %d, want 1", aliceOut.RetroactiveDraftsCreated)
	}

	drafts, err := svc.ListDrafts(ctx, ListDraftsInput{Status: "pending_review"})
	if err != nil {
		t.Fatalf("ListDrafts: %v", err)
	}
	if len(drafts) != 1 || drafts[0].SessionID != "s-bean-2" || drafts[0].Voiceprint == nil || drafts[0].Voiceprint.SampleStartMs != 1000 {
		t.Fatalf("unexpected retroactive draft: %+v", drafts)
	}

	batchOut, err := svc.BatchReviewDrafts(ctx, BatchReviewDraftsInput{
		DraftIDs: []string{drafts[0].DraftID},
		Action:   "approve",
	})
	if err != nil {
		t.Fatalf("BatchReviewDrafts: %v", err)
	}
	if batchOut.Processed != 1 || len(batchOut.Failed) != 0 {
		t.Fatalf("unexpected batch output: %+v", batchOut)
	}

	dir, err := svc.ListSpeakers(ctx)
	if err != nil {
		t.Fatalf("ListSpeakers: %v", err)
	}
	if len(dir) != 2 || !dir[0].IsSelf || dir[1].DisplayName != "张三" || dir[1].VerifiedEmbeddingCount != 2 {
		t.Fatalf("unexpected speaker directory: %+v", dir)
	}

	dupSpkOut, err := svc.RenameSessionSpeaker(ctx, "s-bean-2", "spk_0", "张总")
	if err != nil {
		t.Fatalf("rename to duplicate speaker: %v", err)
	}
	if _, err := svc.MergeSpeakers(ctx, aliceOut.SpeakerID, selfOut.SpeakerID); err == nil {
		t.Fatal("expected error merging self speaker into non-self")
	}
	merged, err := svc.MergeSpeakers(ctx, aliceOut.SpeakerID, dupSpkOut.SpeakerID)
	if err != nil {
		t.Fatalf("MergeSpeakers: %v", err)
	}
	if merged.ReboundSessions != 1 || merged.ReboundEmbeddings != 1 {
		t.Fatalf("unexpected merge result: %+v", merged)
	}

	embs, err := svc.ListSpeakerEmbeddings(ctx, aliceOut.SpeakerID)
	if err != nil || len(embs) != 2 {
		t.Fatalf("ListSpeakerEmbeddings = (%d, %v), want 2", len(embs), err)
	}
	if _, err := svc.DeleteVoiceprintEmbedding(ctx, embs[0].ID); err != nil {
		t.Fatalf("DeleteVoiceprintEmbedding: %v", err)
	}
	embsAfter, _ := svc.ListSpeakerEmbeddings(ctx, aliceOut.SpeakerID)
	if len(embsAfter) != 1 {
		t.Fatalf("embeddings after delete = %d, want 1", len(embsAfter))
	}

	if _, err := svc.UpdateSession(ctx, "s-dup", UpdateSessionInput{Undeduplicate: new(true)}); err != nil {
		t.Fatalf("UpdateSession undeduplicate: %v", err)
	}
	jobs, err := svc.ListJobs(ctx, ListJobsInput{Status: "queued"})
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	foundUndedupVP := false
	for _, j := range jobs {
		if j.JobType == "voiceprint" && j.SessionID == "s-dup" {
			foundUndedupVP = true
		}
	}
	if !foundUndedupVP {
		t.Fatalf("expected voiceprint job enqueued on undeduplicate, got jobs: %+v", jobs)
	}

	st, err := svc.GetVoiceprintStatus(ctx)
	if err != nil {
		t.Fatalf("GetVoiceprintStatus: %v", err)
	}
	if !st.Enabled || !st.Health.OK || st.ModelID != "campplus-v1" {
		t.Fatalf("unexpected voiceprint status: %+v", st)
	}
	bf, err := svc.TriggerVoiceprintBackfill(ctx, true)
	if err != nil {
		t.Fatalf("TriggerVoiceprintBackfill: %v", err)
	}
	if bf.EnqueuedCount < 2 {
		t.Fatalf("expected >= 2 sessions enqueued on force backfill, got %+v", bf)
	}

	disabledSvc, _ := New(store, nil)
	if _, err := disabledSvc.TriggerVoiceprintBackfill(ctx, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for disabled backfill, got %v", err)
	}
}

func TestManualConfirmRespectsEnabledFlagModelIDAndMergeDraftInvalidation(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "svc-policy.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	nowStr := db.FormatTimestamp(now)
	vecA := voiceprint.EncodeVectorBlob([]float32{0, 1, 0, 0})
	vecANear := voiceprint.EncodeVectorBlob([]float32{0.02, 0.99, 0, 0})

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, sid := range []string{"s1", "s2", "s3"} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
				VALUES (?, ?, 'conversation', 'offline_bean', ?, ?, 30000, ?, 'done', ?, ?)
			`, sid, sid, nowStr, nowStr, "a-"+sid, nowStr, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
				VALUES (?, ?, 'primary', 'offline_bean', 'mono_mixed', ?, ?, 30000, ?, 100, 'archive/x.wav', '{}', ?)
			`, "a-"+sid, sid, nowStr, nowStr, "sha-"+sid, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
				VALUES (?, ?, 0, 'spk_0', 'mixed', 0, 10000, '测试语音内容。', ?)
			`, sid, "a-"+sid, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
				VALUES (?, 'spk_0', '', 10000, 1, 1.0, ?)
			`, sid, nowStr); err != nil {
				return err
			}
		}

		for _, e := range []db.SpeakerEmbedding{
			{ID: "e-s1-old", SessionID: "s1", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "old-model", Dim: 4, VectorBlob: vecA, SpeechMs: 8000, QualityScore: 0.9, CreatedAt: nowStr},
			{ID: "e-s1-cur", SessionID: "s1", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "cur-model", Dim: 4, VectorBlob: vecA, SpeechMs: 8000, QualityScore: 0.9, CreatedAt: nowStr},
			{ID: "e-s2-old", SessionID: "s2", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "old-model", Dim: 4, VectorBlob: vecANear, SpeechMs: 8000, QualityScore: 0.9, CreatedAt: nowStr},
			{ID: "e-s2-cur", SessionID: "s2", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "cur-model", Dim: 4, VectorBlob: vecANear, SpeechMs: 8000, QualityScore: 0.9, CreatedAt: nowStr},
			{ID: "e-s3-cur", SessionID: "s3", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "cur-model", Dim: 4, VectorBlob: vecANear, SpeechMs: 8000, QualityScore: 0.9, CreatedAt: nowStr},
		} {
			if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, e, 0); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
			VALUES
				('d-s2-llm', 's2', 'rename_speaker', '{"speaker_label":"spk_0","display_name":"王五"}', 'spk_0 -> 王五', 'LLM hint', 'pending_review', 'pipeline', '{"display_name":""}', ?),
				('d-s3-ext', 's3', 'rename_speaker', '{"speaker_label":"spk_0","display_name":"赵六"}', 'spk_0 -> 赵六', 'external user', 'pending_review', 'external', '{"display_name":""}', ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed policy test: %v", err)
	}

	disabledSvc, err := New(store, nil)
	if err != nil {
		t.Fatalf("New disabledSvc: %v", err)
	}
	resDis, err := disabledSvc.RenameSessionSpeaker(ctx, "s1", "spk_0", "张三")
	if err != nil {
		t.Fatalf("disabled RenameSessionSpeaker: %v", err)
	}
	if resDis.RetroactiveDraftsCreated != 0 {
		t.Fatalf("disabled voiceprint must not create retroactive drafts, got %d", resDis.RetroactiveDraftsCreated)
	}
	var verifiedCnt int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speaker_embeddings WHERE verified = 1`).Scan(&verifiedCnt)
	if verifiedCnt != 0 {
		t.Fatalf("disabled voiceprint must not promote embeddings, got %d verified", verifiedCnt)
	}

	enabledSvc, err := New(store, nil, WithVoiceprint(VoiceprintConfig{
		Enabled:              true,
		Mode:                 "cli",
		ModelID:              "cur-model",
		Extractor:            &stubServiceExtractor{health: voiceprint.HealthStatus{OK: true, Mode: "cli", ModelID: "cur-model"}},
		Thresholds:           voiceprint.DefaultMatchThresholds(),
		MaxSamplesPerSpeaker: 20,
	}))
	if err != nil {
		t.Fatalf("New enabledSvc: %v", err)
	}
	enabledSvc.now = func() time.Time { return now }

	resEn, err := enabledSvc.RenameSessionSpeaker(ctx, "s1", "spk_0", "张三")
	if err != nil {
		t.Fatalf("enabled RenameSessionSpeaker: %v", err)
	}
	if resEn.RetroactiveDraftsCreated != 1 {
		t.Fatalf("expected 1 retroactive conflict draft on s2 (preserving external draft on s3), got %d", resEn.RetroactiveDraftsCreated)
	}

	var oldModelVerified, curModelVerified int
	_ = store.Reader().QueryRowContext(ctx, `SELECT verified FROM speaker_embeddings WHERE id = 'e-s1-old'`).Scan(&oldModelVerified)
	_ = store.Reader().QueryRowContext(ctx, `SELECT verified FROM speaker_embeddings WHERE id = 'e-s1-cur'`).Scan(&curModelVerified)
	if oldModelVerified != 0 || curModelVerified != 1 {
		t.Fatalf("expected only cur-model promoted: old=%d cur=%d", oldModelVerified, curModelVerified)
	}

	s2Drafts, err := enabledSvc.ListDrafts(ctx, ListDraftsInput{SessionID: "s2", Status: "pending_review"})
	if err != nil || len(s2Drafts) != 2 {
		t.Fatalf("expected s2 to preserve pipeline LLM draft alongside conflict-annotated retroactive voiceprint draft, got %+v (err=%v)", s2Drafts, err)
	}
	var sawS2LLM, sawS2VP bool
	for _, d := range s2Drafts {
		switch d.Source {
		case "pipeline":
			sawS2LLM = true
		case "voiceprint":
			sawS2VP = true
			if d.Voiceprint == nil || !d.Voiceprint.Conflict || d.Voiceprint.LLMHint != "王五" {
				t.Fatalf("unexpected voiceprint conflict draft: %+v", d)
			}
		}
	}
	if !sawS2LLM || !sawS2VP {
		t.Fatalf("expected both pipeline and voiceprint drafts on s2, got %+v", s2Drafts)
	}
	s3Drafts, err := enabledSvc.ListDrafts(ctx, ListDraftsInput{SessionID: "s3", Status: "pending_review"})
	if err != nil || len(s3Drafts) != 1 || s3Drafts[0].DraftID != "d-s3-ext" {
		t.Fatalf("expected external user draft on s3 preserved, got %+v (err=%v)", s3Drafts, err)
	}

	srcOut, err := enabledSvc.RenameSessionSpeaker(ctx, "s3", "spk_0", "张总")
	if err != nil {
		t.Fatalf("create source speaker: %v", err)
	}
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
			VALUES
				('d-merge-stale', 's2', 'rename_speaker', ?, 'spk_0 -> 张总', 'vp', 'pending_review', 'voiceprint', '{"display_name":""}', ?),
				('d-deleted-spk', 's2', 'rename_speaker', '{"speaker_label":"spk_0","display_name":"已删人物","speaker_id":"spk-gone"}', 'spk_0 -> 已删人物', 'vp', 'pending_review', 'voiceprint', '{"display_name":""}', ?)
		`, `{"speaker_label":"spk_0","display_name":"张总","speaker_id":"`+srcOut.SpeakerID+`"}`, nowStr, nowStr)
		return err
	}); err != nil {
		t.Fatalf("seed merge/deleted drafts: %v", err)
	}

	if _, err := enabledSvc.MergeSpeakers(ctx, resEn.SpeakerID, srcOut.SpeakerID); err != nil {
		t.Fatalf("MergeSpeakers: %v", err)
	}
	var staleDraftCnt int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM edit_drafts WHERE id = 'd-merge-stale'`).Scan(&staleDraftCnt)
	if staleDraftCnt != 0 {
		t.Fatalf("draft referencing merged source speaker must be deleted instead of poisoning rejected history, found %d", staleDraftCnt)
	}

	if _, err := enabledSvc.ApproveDraft(ctx, "d-deleted-spk"); !errors.Is(err, ErrConflict) {
		t.Fatalf("ApproveDraft referencing deleted speaker = %v, want ErrConflict", err)
	}
	var resurrectedCount int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speakers WHERE display_name = '已删人物'`).Scan(&resurrectedCount)
	if resurrectedCount != 0 {
		t.Fatalf("ApproveDraft resurrected deleted speaker! count=%d", resurrectedCount)
	}
}

func TestBackfillIncludesFoldedDuplicatesAndSkipsRevoked(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "svc-backfill.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	nowStr := db.FormatTimestamp(now)

	svc, err := New(store, nil, WithVoiceprint(VoiceprintConfig{
		Enabled:              true,
		Mode:                 "cli",
		ModelID:              "m1",
		Extractor:            &stubServiceExtractor{health: voiceprint.HealthStatus{OK: true, Mode: "cli", ModelID: "m1"}},
		Thresholds:           voiceprint.DefaultMatchThresholds(),
		MaxSamplesPerSpeaker: 20,
	}))
	if err != nil {
		t.Fatalf("New svc: %v", err)
	}
	svc.now = func() time.Time { return now }

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, s := range []struct{ id, dupOf string }{
			{"s-dual", ""},
			{"s-dup", "s-dual"},
			{"s-revoked", ""},
		} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, duplicate_of_session_id, created_at, updated_at)
				VALUES (?, ?, 'conversation', 'offline_bean', ?, ?, 30000, ?, 'done', ?, ?, ?)
			`, s.id, s.id, nowStr, nowStr, "a-"+s.id, s.dupOf, nowStr, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
				VALUES (?, ?, 'primary', 'offline_bean', 'mono_mixed', ?, ?, 30000, ?, 100, 'archive/x.wav', '{}', ?)
			`, "a-"+s.id, s.id, nowStr, nowStr, "sha-"+s.id, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
				VALUES (?, ?, 0, 'spk_0', 'mixed', 0, 10000, 'hello world', ?)
			`, s.id, "a-"+s.id, nowStr); err != nil {
				return err
			}
		}
		if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
			ID: "e-dual", SessionID: "s-dual", SpeakerLabel: "spk_0", SourceType: "offline_bean",
			ModelID: "m1", Dim: 4, VectorBlob: voiceprint.EncodeVectorBlob([]float32{1, 0, 0, 0}),
			SpeechMs: 8000, QualityScore: 0.9, Verified: true, CreatedAt: nowStr,
		}, 20); err != nil {
			return err
		}
		if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
			ID: "e-rev", SessionID: "s-revoked", SpeakerLabel: "spk_0", SourceType: "offline_bean",
			ModelID: "m1", Dim: 4, VectorBlob: voiceprint.EncodeVectorBlob([]float32{0, 1, 0, 0}),
			SpeechMs: 8000, QualityScore: 0.9, Verified: true, CreatedAt: nowStr,
		}, 20); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed backfill test: %v", err)
	}

	if _, err := svc.DeleteVoiceprintEmbedding(ctx, "e-rev"); err != nil {
		t.Fatalf("DeleteVoiceprintEmbedding: %v", err)
	}

	st, err := svc.GetVoiceprintStatus(ctx)
	if err != nil {
		t.Fatalf("GetVoiceprintStatus: %v", err)
	}
	if st.PendingBackfillSessions != 1 {
		t.Fatalf("PendingBackfillSessions = %d, want 1 (folded duplicate s-dup only; s-revoked excluded)", st.PendingBackfillSessions)
	}

	bf, err := svc.TriggerVoiceprintBackfill(ctx, false)
	if err != nil {
		t.Fatalf("TriggerVoiceprintBackfill: %v", err)
	}
	if bf.EnqueuedCount != 1 {
		t.Fatalf("EnqueuedCount = %d, want 1 (s-dup only)", bf.EnqueuedCount)
	}
	jobs, _ := svc.ListJobs(ctx, ListJobsInput{Status: "queued"})
	if len(jobs) != 1 || jobs[0].SessionID != "s-dup" || jobs[0].Stage != "cold_start_self" {
		t.Fatalf("unexpected enqueued backfill jobs: %+v", jobs)
	}
}

func TestMergeSpeakersDoesNotPoisonRejectionAndReassignDemotesStaleEmbeddings(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "svc-demote.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 14, 13, 0, 0, 0, time.UTC)
	nowStr := db.FormatTimestamp(now)
	aliceVec := voiceprint.EncodeVectorBlob([]float32{0, 1, 0, 0})
	aliceNearVec := voiceprint.EncodeVectorBlob([]float32{0.02, 0.99, 0, 0})

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, sp := range []struct{ id, name string }{
			{"spk-alice", "张三"},
			{"spk-alice-dup", "张三"},
			{"spk-bob", "李四"},
		} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
				VALUES (?, ?, 0, '', ?, ?)
			`, sp.id, sp.name, nowStr, nowStr); err != nil {
				return err
			}
		}

		for _, sid := range []string{"s-dis", "s-draft", "s-switch", "s-retro"} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
				VALUES (?, ?, 'conversation', 'offline_bean', ?, ?, 30000, ?, 'done', ?, ?)
			`, sid, sid, nowStr, nowStr, "a-"+sid, nowStr, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
				VALUES (?, ?, 'primary', 'offline_bean', 'mono_mixed', ?, ?, 30000, ?, 100, 'archive/x.wav', '{}', ?)
			`, "a-"+sid, sid, nowStr, nowStr, "sha-"+sid, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
				VALUES (?, ?, 0, 'spk_0', 'mixed', 0, 10000, '测试音频发言。', ?)
			`, sid, "a-"+sid, nowStr); err != nil {
				return err
			}
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, speaker_id, display_name, talk_duration_ms, turn_count, talk_ratio, resolution_source, confidence, confirmed_at, updated_at)
			VALUES
				('s-dis', 'spk_0', 'spk-alice', '张三', 10000, 1, 1.0, 'manual', 1.0, ?, ?),
				('s-draft', 'spk_0', 'spk-alice', '张三', 10000, 1, 1.0, 'manual', 1.0, ?, ?),
				('s-switch', 'spk_0', 'spk-alice', '张三', 10000, 1, 1.0, 'manual', 1.0, ?, ?),
				('s-retro', 'spk_0', NULL, '', 10000, 1, 1.0, '', 0, '', ?)
		`, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}

		for _, e := range []db.SpeakerEmbedding{
			{ID: "e-dis-v1", SessionID: "s-dis", SpeakerID: "spk-alice", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "v1", Dim: 4, VectorBlob: aliceVec, SpeechMs: 8000, QualityScore: 0.9, Verified: true, CreatedAt: nowStr},
			{ID: "e-draft-v1", SessionID: "s-draft", SpeakerID: "spk-alice", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "v1", Dim: 4, VectorBlob: aliceVec, SpeechMs: 8000, QualityScore: 0.9, Verified: true, CreatedAt: nowStr},
			{ID: "e-switch-v1", SessionID: "s-switch", SpeakerID: "spk-alice", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "v1", Dim: 4, VectorBlob: aliceVec, SpeechMs: 8000, QualityScore: 0.9, Verified: true, CreatedAt: nowStr},
			{ID: "e-switch-v2", SessionID: "s-switch", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "v2", Dim: 4, VectorBlob: aliceVec, SpeechMs: 8000, QualityScore: 0.9, Verified: false, CreatedAt: nowStr},
			{ID: "e-retro-v2", SessionID: "s-retro", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "v2", Dim: 4, VectorBlob: aliceNearVec, SpeechMs: 8000, QualityScore: 0.9, Verified: false, CreatedAt: nowStr},
			{ID: "e-src-v2", SessionID: "s-dis", SpeakerID: "spk-alice-dup", SpeakerLabel: "spk_9", SourceType: "offline_bean", ModelID: "v2", Dim: 4, VectorBlob: aliceVec, SpeechMs: 8000, QualityScore: 0.9, Verified: true, CreatedAt: nowStr},
		} {
			if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, e, 0); err != nil {
				return err
			}
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
			VALUES
				('d-reassign-bob', 's-draft', 'rename_speaker', '{"speaker_label":"spk_0","display_name":"李四","speaker_id":"spk-bob"}', 'spk_0 -> 李四', 'fix', 'pending_review', 'external', '{"display_name":"张三"}', ?),
				('d-merge-same-name', 's-retro', 'rename_speaker', '{"speaker_label":"spk_0","display_name":"张三","speaker_id":"spk-alice-dup"}', 'spk_0 -> 张三', 'vp', 'pending_review', 'voiceprint', '{"display_name":""}', ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed demote/merge test: %v", err)
	}

	disabledSvc, err := New(store, nil)
	if err != nil {
		t.Fatalf("New disabledSvc: %v", err)
	}
	disabledSvc.now = func() time.Time { return now }

	if _, err := disabledSvc.AssignSessionSpeaker(ctx, "s-dis", "spk_0", AssignSpeakerInput{SpeakerID: "spk-bob"}); err != nil {
		t.Fatalf("AssignSessionSpeaker while disabled: %v", err)
	}
	if _, err := disabledSvc.ApproveDraft(ctx, "d-reassign-bob"); err != nil {
		t.Fatalf("ApproveDraft while disabled: %v", err)
	}

	for _, embID := range []string{"e-dis-v1", "e-draft-v1"} {
		var (
			spkID    sql.NullString
			verified int
		)
		if err := store.Reader().QueryRowContext(ctx, `SELECT speaker_id, verified FROM speaker_embeddings WHERE id = ?`, embID).Scan(&spkID, &verified); err != nil {
			t.Fatalf("query %s: %v", embID, err)
		}
		if spkID.Valid || verified != 0 {
			t.Fatalf("embedding %s must be demoted on disabled reassignment, got speaker_id=%v verified=%d", embID, spkID, verified)
		}
	}

	v2Svc, err := New(store, nil, WithVoiceprint(VoiceprintConfig{
		Enabled:              true,
		Mode:                 "cli",
		ModelID:              "v2",
		Extractor:            &stubServiceExtractor{health: voiceprint.HealthStatus{OK: true, Mode: "cli", ModelID: "v2"}},
		Thresholds:           voiceprint.DefaultMatchThresholds(),
		MaxSamplesPerSpeaker: 20,
	}))
	if err != nil {
		t.Fatalf("New v2Svc: %v", err)
	}
	v2Svc.now = func() time.Time { return now }

	if _, err := v2Svc.AssignSessionSpeaker(ctx, "s-switch", "spk_0", AssignSpeakerInput{SpeakerID: "spk-bob"}); err != nil {
		t.Fatalf("AssignSessionSpeaker on model switch: %v", err)
	}
	var (
		v1SpkID, v2SpkID sql.NullString
		v1Ver, v2Ver     int
	)
	_ = store.Reader().QueryRowContext(ctx, `SELECT speaker_id, verified FROM speaker_embeddings WHERE id = 'e-switch-v1'`).Scan(&v1SpkID, &v1Ver)
	_ = store.Reader().QueryRowContext(ctx, `SELECT speaker_id, verified FROM speaker_embeddings WHERE id = 'e-switch-v2'`).Scan(&v2SpkID, &v2Ver)
	if v1SpkID.Valid || v1Ver != 0 {
		t.Fatalf("stale v1 embedding must be demoted on v2 reassignment, got speaker_id=%v verified=%d", v1SpkID, v1Ver)
	}
	if !v2SpkID.Valid || v2SpkID.String != "spk-bob" || v2Ver != 1 {
		t.Fatalf("active v2 embedding must be promoted to spk-bob, got speaker_id=%v verified=%d", v2SpkID, v2Ver)
	}

	mergeOut, err := v2Svc.MergeSpeakers(ctx, "spk-alice", "spk-alice-dup")
	if err != nil {
		t.Fatalf("MergeSpeakers same-name duplicate: %v", err)
	}
	if mergeOut.RetroactiveDraftsCreated != 1 {
		t.Fatalf("merge must trigger retroactive matching without poisoning same-name history, got RetroactiveDraftsCreated=%d want 1", mergeOut.RetroactiveDraftsCreated)
	}
	sRetroDrafts, err := v2Svc.ListDrafts(ctx, ListDraftsInput{SessionID: "s-retro", Status: "pending_review"})
	if err != nil || len(sRetroDrafts) != 1 {
		t.Fatalf("expected 1 retroactive draft on s-retro after merge, got %+v (err=%v)", sRetroDrafts, err)
	}
}

func TestSpeakerRenameApprovalMergeRefreshChunksCleanupDraftsAndCustomSelf(t *testing.T) {
	ctx := t.Context()
	_, store, _ := setupServiceTest(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	svc, err := New(store, nil, WithVoiceprint(VoiceprintConfig{
		Enabled:              true,
		ModelID:              "m1",
		Extractor:            &stubServiceExtractor{health: voiceprint.HealthStatus{OK: true, Mode: "cli", ModelID: "m1"}},
		Thresholds:           voiceprint.DefaultMatchThresholds(),
		MaxSamplesPerSpeaker: 20,
	}))
	if err != nil {
		t.Fatalf("New svc: %v", err)
	}
	svc.now = func() time.Time { return now }

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO speakers (id, display_name, is_self, created_at, updated_at)
			VALUES
				('spk-self', '我', 1, ?, ?),
				('spk-alice', '张三', 0, ?, ?),
				('spk-alice-alias', '张总', 0, ?, ?)
		`, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES
				('s-self-custom', '自定义自己名', 'offline_bean', ?, ?, 60000, 'done', ?, ?),
				('s-approve', '审批刷新chunk', 'offline_bean', ?, ?, 60000, 'done', ?, ?),
				('s-merge', '合并刷新chunk', 'offline_bean', ?, ?, 60000, 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, speaker_id, display_name, talk_duration_ms, turn_count, talk_ratio, resolution_source, confidence, confirmed_at, updated_at)
			VALUES
				('s-self-custom', '[我]', 'spk-self', '我', 10000, 1, 0.5, 'hardware', 1.0, ?, ?),
				('s-self-custom', 'spk_0', NULL, '', 10000, 1, 0.5, '', 0, '', ?),
				('s-approve', 'spk_0', NULL, '', 10000, 1, 1.0, '', 0, '', ?),
				('s-merge', 'spk_0', 'spk-alice-alias', '张总', 10000, 1, 1.0, 'manual', 1.0, ?, ?)
		`, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES
				('s-self-custom', 0, '[我]', 'left', 0, 5000, '我来负责接口联调。', 0.99, ?),
				('s-approve', 0, 'spk_0', 'mixed', 0, 5000, '下周三上线新版本。', 0.99, ?),
				('s-merge', 0, 'spk_0', 'mixed', 0, 5000, '这个指标需要优化。', 0.99, ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, created_at)
			VALUES
				('c-self', 's-self-custom', 0, 0, 5000, '["[我]"]', '[00:00] 我: 我来负责接口联调。', ?),
				('c-approve', 's-approve', 0, 0, 5000, '["spk_0"]', '[00:00] spk_0: 下周三上线新版本。', ?),
				('c-merge', 's-merge', 0, 0, 5000, '["spk_0"]', '[00:00] 张总: 这个指标需要优化。', ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
			VALUES
				('d-llm', 's-approve', 'rename_speaker', '{"speaker_label":"spk_0","display_name":"王五"}', 'spk_0 -> 王五', 'llm', 'pending_review', 'pipeline', '{"display_name":""}', ?),
				('d-vp-conflict', 's-approve', 'rename_speaker', '{"speaker_label":"spk_0","display_name":"张三","speaker_id":"spk-alice","conflict":true,"llm_hint":"王五"}', 'spk_0 -> 张三', 'vp', 'pending_review', 'voiceprint', '{"display_name":""}', ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed chunk refresh test: %v", err)
	}

	// 1. Rename self speaker from "我" to custom name "大明" -> refreshes semantic_chunks.text!
	if _, err := svc.UpdateSpeaker(ctx, "spk-self", UpdateSpeakerInput{DisplayName: new("大明")}); err != nil {
		t.Fatalf("UpdateSpeaker self -> 大明: %v", err)
	}
	var selfChunkText string
	_ = store.Reader().QueryRowContext(ctx, `SELECT text FROM semantic_chunks WHERE id = 'c-self'`).Scan(&selfChunkText)
	if !strings.Contains(selfChunkText, "大明:") {
		t.Fatalf("UpdateSpeaker did not refresh semantic_chunks.text: %q", selfChunkText)
	}

	// Assigning spk_0 by custom self name "大明" MUST bind to existing spk-self (is_self=1), NOT create a duplicate non-self speaker!
	assignSelf, err := svc.AssignSessionSpeaker(ctx, "s-self-custom", "spk_0", AssignSpeakerInput{DisplayName: "大明"})
	if err != nil {
		t.Fatalf("AssignSessionSpeaker custom self name: %v", err)
	}
	if assignSelf.SpeakerID != "spk-self" || !assignSelf.IsSelf {
		t.Fatalf("expected custom self name to bind spk-self (is_self=true), got %+v", assignSelf)
	}
	var damingCnt int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speakers WHERE display_name = '大明'`).Scan(&damingCnt)
	if damingCnt != 1 {
		t.Fatalf("duplicate speaker created for custom self name: count=%d", damingCnt)
	}

	// 2. Rejecting the conflicting voiceprint draft leaves preserved LLM draft approvable,
	// and approving the LLM draft refreshes semantic_chunks.text cleanly!
	if _, err := svc.RejectDraft(ctx, "d-vp-conflict"); err != nil {
		t.Fatalf("RejectDraft d-vp-conflict: %v", err)
	}
	if _, err := svc.ApproveDraft(ctx, "d-llm"); err != nil {
		t.Fatalf("ApproveDraft preserved LLM draft after rejecting vp conflict: %v", err)
	}
	var approveChunkText string
	_ = store.Reader().QueryRowContext(ctx, `SELECT text FROM semantic_chunks WHERE id = 'c-approve'`).Scan(&approveChunkText)
	if !strings.Contains(approveChunkText, "王五:") {
		t.Fatalf("ApproveDraft did not synchronously refresh semantic_chunks.text: %q", approveChunkText)
	}

	// 3. MergeSpeakers synchronously refreshes semantic_chunks.text on rebound sessions.
	if _, err := svc.MergeSpeakers(ctx, "spk-alice", "spk-alice-alias"); err != nil {
		t.Fatalf("MergeSpeakers: %v", err)
	}
	var mergeChunkText string
	_ = store.Reader().QueryRowContext(ctx, `SELECT text FROM semantic_chunks WHERE id = 'c-merge'`).Scan(&mergeChunkText)
	if !strings.Contains(mergeChunkText, "张三:") {
		t.Fatalf("MergeSpeakers did not synchronously refresh semantic_chunks.text: %q", mergeChunkText)
	}
}

func TestRenameSpeakerRefreshesSplitLongPrematchedChunks(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "split-prematch.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	svc, err := New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	nowStr := "2026-12-15T10:00:00Z"
	// Build a >500-rune segment for spk_0 so BuildSemanticChunksWithDisplayNames splits it across
	// chunk 0 (only spk_0) and chunk 1 (tail of spk_0 + spk_1).
	longText := strings.Repeat("这是项目复盘与架构演进的详细说明内容，", 35) + "尾部收束结论。"
	otherText := "收到，我来跟进下半周的联调排期。"

	segs := []db.TranscriptSegment{
		{SessionID: "s-split", AssetID: "a-split", Seq: 0, SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 0, EndMs: 60000, Text: longText, CreatedAt: nowStr},
		{SessionID: "s-split", AssetID: "a-split", Seq: 1, SpeakerLabel: "spk_1", Channel: "mixed", StartMs: 60000, EndMs: 65000, Text: otherText, CreatedAt: nowStr},
	}
	chunks := pipeline.BuildSemanticChunksWithDisplayNames(
		"s-split",
		segs,
		map[string]string{"spk_0": "Alice"},
		pipeline.DefaultMinChunkRunes,
		pipeline.DefaultMaxChunkRunes,
		nowStr,
	)
	if len(chunks) < 2 {
		t.Fatalf("expected long segment to split into >=2 chunks, got %d", len(chunks))
	}

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES ('s-split', '长发言切块测试', 'offline_bean', ?, ?, 65000, 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, created_at)
			VALUES ('a-split', 's-split', 'primary', 'offline_bean', 'mono_mixed', 'sha-split', 1024, 'archive/a.ogg', '{}', ?, ?, 65000, ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		for _, seg := range segs {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1.0, ?)
			`, seg.SessionID, seg.AssetID, seg.Seq, seg.SpeakerLabel, seg.Channel, seg.StartMs, seg.EndMs, seg.Text, seg.CreatedAt); err != nil {
				return err
			}
		}
		// Pre-match wrote "Alice: " into semantic_chunks while session_speakers.display_name is still empty.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
			VALUES
				('s-split', 'spk_0', '', 60000, 1, 0.92, ?),
				('s-split', 'spk_1', '', 5000, 1, 0.08, ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		for _, ch := range chunks {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			`, ch.ID, ch.SessionID, ch.ChunkIndex, ch.StartMs, ch.EndMs, ch.SpeakerLabelsJSON, ch.Text, ch.CreatedAt); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed split chunk test: %v", err)
	}

	if _, err := svc.RenameSessionSpeaker(ctx, "s-split", "spk_0", "Bob"); err != nil {
		t.Fatalf("RenameSessionSpeaker spk_0 -> Bob: %v", err)
	}

	rows, err := store.Reader().QueryContext(ctx, `
		SELECT chunk_index, text FROM semantic_chunks WHERE session_id = 's-split' ORDER BY chunk_index ASC
	`)
	if err != nil {
		t.Fatalf("query chunks after rename: %v", err)
	}
	defer rows.Close()

	var sawMixedTail bool
	for rows.Next() {
		var idx int
		var txt string
		if err := rows.Scan(&idx, &txt); err != nil {
			t.Fatalf("scan chunk: %v", err)
		}
		if strings.Contains(txt, "Alice:") {
			t.Fatalf("chunk %d retained stale pre-matched prefix Alice after rename to Bob: %q", idx, txt)
		}
		if strings.Contains(txt, "尾部收束结论") {
			sawMixedTail = true
			if !strings.Contains(txt, "Bob: ") || !strings.Contains(txt, "spk_1: "+otherText) {
				t.Fatalf("mixed tail chunk %d unexpected text: %q", idx, txt)
			}
		}
	}
	if !sawMixedTail {
		t.Fatal("expected to inspect mixed tail chunk containing 尾部收束结论")
	}
}

func TestVoiceprintSnapshotPreventsHotSwapTOCTOU(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "svc-vp-toctou.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	nowStr := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, sid := range []string{"sess-attempted", "sess-revoked"} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, kind, started_at, ended_at, duration_ms, source_type, source_app, status, primary_asset_id, created_at, updated_at)
				VALUES (?, ?, 'meeting', ?, ?, 60000, 'desktop_macos', 'zoom', 'done', ?, ?, ?)
			`, sid, sid, nowStr, nowStr, "asset-"+sid, nowStr, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
				VALUES (?, ?, 'primary', 'desktop_macos', 'mono_mixed', ?, ?, 60000, ?, 1024, 'archive/a.ogg', '{}', ?)
			`, "asset-"+sid, sid, nowStr, nowStr, "sha-"+sid, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
				VALUES (?, ?, 0, 'spk_0', 'mixed', 0, 10000, 'hello world', ?)
			`, sid, "asset-"+sid, nowStr); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO voiceprint_attempts (session_id, model_id, stage, attempted_at)
			VALUES ('sess-attempted', 'wespeaker-a', 'done', ?)
		`, nowStr); err != nil {
			return err
		}
		if err := db.RecordVoiceprintRevocationTx(ctx, tx, "sess-revoked", "spk_0", "wespeaker-a", nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}

	nodeA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"service":"heard-local-infer","status":"ok","voiceprint_model_id":"wespeaker-a","voiceprint_dim":256}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(nodeA.Close)

	makeMonitor := func() *provider.LocalInferMonitor {
		mon := provider.NewLocalInferMonitor(provider.LocalInferMonitorConfig{
			URL:        nodeA.URL,
			Configured: true,
			HTTPClient: nodeA.Client(),
			Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		st := mon.ProbeOnce(ctx)
		if !st.Online || st.VoiceprintModelID != "wespeaker-a" {
			t.Fatalf("expected nodeA online with wespeaker-a, got %+v", st)
		}
		return mon
	}

	t.Run("reconfigure_during_enabled_check_never_runs_sql_with_empty_model_id", func(t *testing.T) {
		mon := makeMonitor()
		var swapOnce atomic.Bool
		swapOnce.Store(true)
		svc, err := New(store, nil, WithVoiceprint(VoiceprintConfig{
			Enabled: false,
			Mode:    "http",
			ModelID: "",
			EnabledFunc: func() bool {
				cur := mon.Status()
				ok := cur.Active && cur.URL == nodeA.URL && strings.TrimSpace(cur.VoiceprintModelID) != ""
				if ok && swapOnce.CompareAndSwap(true, false) {
					mon.Reconfigure("http://127.0.0.1:19999", true)
				}
				return ok
			},
			ModelIDFunc: func() string {
				cur := mon.Status()
				if cur.URL != nodeA.URL {
					return ""
				}
				return strings.TrimSpace(cur.VoiceprintModelID)
			},
		}))
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		out, err := svc.TriggerVoiceprintBackfill(ctx, false)
		if err != nil {
			t.Fatalf("TriggerVoiceprintBackfill unexpected error: %v", err)
		}
		if out.ModelID != "wespeaker-a" || out.EnqueuedCount != 0 {
			t.Fatalf("expected ModelID=wespeaker-a EnqueuedCount=0, got %+v", out)
		}
	})

	t.Run("reconfigure_between_model_and_enabled_checks_returns_conflict", func(t *testing.T) {
		mon := makeMonitor()
		var swapOnce atomic.Bool
		swapOnce.Store(true)
		svc, err := New(store, nil, WithVoiceprint(VoiceprintConfig{
			Enabled: false,
			Mode:    "http",
			ModelID: "",
			EnabledFunc: func() bool {
				cur := mon.Status()
				return cur.Active && cur.URL == nodeA.URL && strings.TrimSpace(cur.VoiceprintModelID) != ""
			},
			ModelIDFunc: func() string {
				cur := mon.Status()
				if cur.URL != nodeA.URL {
					return ""
				}
				id := strings.TrimSpace(cur.VoiceprintModelID)
				if id != "" && swapOnce.CompareAndSwap(true, false) {
					mon.Reconfigure("http://127.0.0.1:19999", true)
				}
				return id
			},
		}))
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		out, err := svc.TriggerVoiceprintBackfill(ctx, false)
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("expected ErrConflict when reconfigure invalidates snapshot, got out=%+v err=%v", out, err)
		}
		var jobCnt int
		_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE job_type = 'voiceprint'`).Scan(&jobCnt)
		if jobCnt != 0 {
			t.Fatalf("expected 0 voiceprint jobs enqueued, got %d", jobCnt)
		}
	})

	t.Run("concurrent_hot_swap_race_never_backfills_empty_model_id", func(t *testing.T) {
		mon := makeMonitor()
		makeCfg := func(targetURL string) VoiceprintConfig {
			return VoiceprintConfig{
				Enabled: false,
				Mode:    "http",
				ModelID: "",
				EnabledFunc: func() bool {
					cur := mon.Status()
					return cur.Active && cur.URL == targetURL && strings.TrimSpace(cur.VoiceprintModelID) != ""
				},
				ModelIDFunc: func() string {
					cur := mon.Status()
					if cur.URL != targetURL {
						return ""
					}
					return strings.TrimSpace(cur.VoiceprintModelID)
				},
			}
		}

		svc, err := New(store, nil, WithVoiceprint(makeCfg(nodeA.URL)))
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		stopCh := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
					mon.Reconfigure("http://127.0.0.1:19999", true)
					svc.UpdateVoiceprint(makeCfg("http://127.0.0.1:19999"))
					mon.Reconfigure(nodeA.URL, true)
					_ = mon.ProbeOnce(ctx)
					svc.UpdateVoiceprint(makeCfg(nodeA.URL))
				}
			}
		}()

		for range 40 {
			out, bfErr := svc.TriggerVoiceprintBackfill(ctx, false)
			if bfErr == nil {
				if out.ModelID == "" {
					close(stopCh)
					wg.Wait()
					t.Fatalf("TriggerVoiceprintBackfill succeeded with empty model_id: %+v", out)
				}
				if out.EnqueuedCount != 0 {
					close(stopCh)
					wg.Wait()
					t.Fatalf("TriggerVoiceprintBackfill erroneously re-enqueued already-attempted/revoked sessions: %+v", out)
				}
			} else if !errors.Is(bfErr, ErrConflict) {
				close(stopCh)
				wg.Wait()
				t.Fatalf("unexpected backfill error: %v", bfErr)
			}

			clusters, clErr := svc.ListUnmatchedVoiceprintClusters(ctx)
			if clErr != nil {
				close(stopCh)
				wg.Wait()
				t.Fatalf("ListUnmatchedVoiceprintClusters: %v", clErr)
			}
			if clusters.Enabled && clusters.ModelID == "" {
				close(stopCh)
				wg.Wait()
				t.Fatalf("ListUnmatchedVoiceprintClusters returned Enabled=true with empty ModelID: %+v", clusters)
			}

			st, stErr := svc.GetVoiceprintStatus(ctx)
			if stErr != nil {
				close(stopCh)
				wg.Wait()
				t.Fatalf("GetVoiceprintStatus: %v", stErr)
			}
			if st.Enabled && st.ModelID == "" {
				close(stopCh)
				wg.Wait()
				t.Fatalf("GetVoiceprintStatus returned Enabled=true with empty ModelID: %+v", st)
			}
		}

		close(stopCh)
		wg.Wait()
	})

	t.Run("status_func_holds_vpMu_blocking_disable_until_snapshot_completes", func(t *testing.T) {
		var currentModel atomic.Value
		currentModel.Store("wespeaker-a")

		swapNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"service":"heard-local-infer","status":"ok","voiceprint_model_id":"` + currentModel.Load().(string) + `","voiceprint_dim":256}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(swapNode.Close)

		mon := provider.NewLocalInferMonitor(provider.LocalInferMonitorConfig{
			URL:        swapNode.URL,
			Configured: true,
			HTTPClient: swapNode.Client(),
			Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if st := mon.ProbeOnce(ctx); !st.Online || st.VoiceprintModelID != "wespeaker-a" {
			t.Fatalf("initial probe = %+v", st)
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		var statusReads atomic.Int32
		svc, err := New(store, nil, WithVoiceprint(VoiceprintConfig{
			Enabled: false,
			Mode:    "http",
			ModelID: "",
			StatusFunc: func() (bool, string) {
				if statusReads.Add(1) == 1 {
					close(entered)
					<-release
				}
				st := mon.Status()
				if !st.Active || st.URL != swapNode.URL {
					return false, ""
				}
				id := strings.TrimSpace(st.VoiceprintModelID)
				return id != "", id
			},
		}))
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		var (
			bfOut VoiceprintBackfillOutput
			bfErr error
			bfWG  sync.WaitGroup
		)
		bfWG.Add(1)
		go func() {
			defer bfWG.Done()
			bfOut, bfErr = svc.TriggerVoiceprintBackfill(ctx, false)
		}()

		<-entered

		updateDone := make(chan struct{})
		go func() {
			svc.UpdateVoiceprint(VoiceprintConfig{Enabled: false, Mode: "disabled"})
			close(updateDone)
		}()

		// UpdateVoiceprint must wait for the in-flight snapshot under vpMu.RLock() so
		// it cannot publish disabled and race with a subsequent model-b probe.
		select {
		case <-updateDone:
			close(release)
			bfWG.Wait()
			t.Fatal("UpdateVoiceprint completed while voiceprintSnapshot StatusFunc was still executing")
		case <-time.After(30 * time.Millisecond):
		}

		close(release)
		bfWG.Wait()
		<-updateDone

		if bfErr != nil {
			t.Fatalf("in-flight backfill before disable failed: %v", bfErr)
		}
		if bfOut.ModelID != "wespeaker-a" || bfOut.EnqueuedCount != 0 {
			t.Fatalf("in-flight backfill = %+v, want ModelID=wespeaker-a EnqueuedCount=0", bfOut)
		}
		if statusReads.Load() != 1 {
			t.Fatalf("expected exactly 1 StatusFunc call per TriggerVoiceprintBackfill, got %d", statusReads.Load())
		}

		// After disable completes, same URL probing a new model-b must NOT trigger backfill.
		currentModel.Store("wespeaker-b")
		if st := mon.ProbeOnce(ctx); !st.Online || st.VoiceprintModelID != "wespeaker-b" {
			t.Fatalf("second probe = %+v", st)
		}
		if out, err := svc.TriggerVoiceprintBackfill(ctx, false); !errors.Is(err, ErrConflict) {
			t.Fatalf("backfill after disable + model-b probe = (%+v, %v), want ErrConflict", out, err)
		}
		var jobCnt int
		_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE job_type = 'voiceprint'`).Scan(&jobCnt)
		if jobCnt != 0 {
			t.Fatalf("expected 0 voiceprint jobs enqueued after disable, got %d", jobCnt)
		}
	})
}
