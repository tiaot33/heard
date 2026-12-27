package service

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

type staticTestEmbedder struct {
	vec []float32
}

func (e staticTestEmbedder) Embed(_ context.Context, texts []string) (provider.EmbeddingResult, error) {
	vecs := make([][]float32, len(texts))
	for i := range texts {
		vecs[i] = append([]float32(nil), e.vec...)
	}
	return provider.EmbeddingResult{Model: "test-emb", Vectors: vecs}, nil
}

func TestIssue90ManualTranscriptMiningSelfParticipationAndClusterHints(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "service-issue90.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	nowStr := db.FormatTimestamp(now)

	svc, err := New(store, staticTestEmbedder{vec: []float32{1, 0, 0, 0}}, WithVoiceprint(VoiceprintConfig{
		Enabled:              true,
		Mode:                 "local",
		ModelID:              "wespeaker-v1",
		Thresholds:           voiceprint.DefaultMatchThresholds(),
		MaxSamplesPerSpeaker: 20,
	}))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	// Seed 3 sessions:
	// - s-part: self_participated = 1 (normal)
	// - s-unpart: dual-track silent left channel -> self_participated = 0
	// - s-c3: third session sharing recurring speaker voiceprint with s-part & s-unpart
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		sessions := []struct {
			id, title, layout string
			selfPart          int
			startedAt         string
		}{
			{"s-part", "我参与的评审", "mono_mixed", 1, db.FormatTimestamp(now)},
			{"s-unpart", "同事旁听讨论", "dual_me_remote", 0, db.FormatTimestamp(now.Add(time.Hour))},
			{"s-c3", "产品周会", "mono_mixed", 1, db.FormatTimestamp(now.Add(2 * time.Hour))},
		}
		for i, s := range sessions {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, self_participated, created_at, updated_at)
				VALUES (?, ?, 'meeting', 'offline_bean', ?, ?, 20000, ?, 'done', ?, ?, ?)
			`, s.id, s.title, s.startedAt, s.startedAt, "a-"+s.id, s.selfPart, nowStr, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
				VALUES (?, ?, 'primary', 'offline_bean', ?, ?, ?, 20000, ?, 100, 'archive/a.ogg', '{}', ?)
			`, "a-"+s.id, s.id, s.layout, s.startedAt, s.startedAt, "sha-"+s.id, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, created_at)
				VALUES (?, ?, 0, 'spk_0', 'mixed', 0, 8000, '今天重点对齐一下太瑞的量子网关方案。', '', ?)
			`, s.id, "a-"+s.id, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
				VALUES (?, 'spk_0', '', 8000, 1, 1.0, ?)
			`, s.id, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
				VALUES (?, ?, 0, 0, 8000, '["spk_0"]', 'spk_0: 今天重点对齐一下太瑞的量子网关方案。', 'test-emb', 4, ?, ?)
			`, "ch-"+s.id, s.id, voiceprint.EncodeVectorBlob([]float32{1, 0, 0, 0}), nowStr); err != nil {
				return err
			}
			// Recurring unnamed voiceprint across all 3 sessions.
			if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
				ID: "emb-" + s.id, SessionID: s.id, SpeakerLabel: "spk_0", SourceType: "offline_bean",
				ModelID: "wespeaker-v1", Dim: 4, VectorBlob: voiceprint.EncodeVectorBlob([]float32{0.99, float32(i) * 0.02, 0, 0}),
				SpeechMs: 12000, QualityScore: 0.90 + float64(i)*0.02, SampleStartMs: 1000, SampleEndMs: 6000, CreatedAt: nowStr,
			}, 20); err != nil {
				return err
			}
		}
		// Seed 3 pipeline speaker_hints drafts for "萌姐" across the 3 sessions + 1 rejected draft.
		for idx, sid := range []string{"s-part", "s-unpart", "s-c3"} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
				VALUES (?, ?, 'rename_speaker', '{"speaker_label":"spk_0","display_name":"萌姐","confidence":0.88}', 'spk_0 -> 萌姐', 'LLM hint', 'pending_review', 'pipeline', '{"display_name":""}', ?)
			`, "d-hint-"+string(rune('a'+idx)), sid, nowStr); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
			VALUES ('d-rej', 's-part', 'rename_speaker', '{"speaker_label":"spk_0","display_name":"误猜名","confidence":0.95}', 'spk_0 -> 误猜名', 'bad', 'rejected', 'pipeline', '{"display_name":""}', ?)
		`, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed data: %v", err)
	}

	// 1. Manual transcript edit across 2 sessions mines "Tauri" without touching raw text!
	ed1, err := svc.EditTranscriptSegment(ctx, "s-part", 0, "今天重点对齐一下Tauri的量子网关方案。")
	if err != nil {
		t.Fatalf("EditTranscriptSegment 1: %v", err)
	}
	if ed1.RawText != "今天重点对齐一下太瑞的量子网关方案。" || ed1.Text != "今天重点对齐一下Tauri的量子网关方案。" {
		t.Fatalf("unexpected edit result 1: %+v", ed1)
	}
	if _, err := svc.EditTranscriptSegment(ctx, "s-c3", 0, "今天重点对齐一下Tauri的量子网关方案。"); err != nil {
		t.Fatalf("EditTranscriptSegment 2: %v", err)
	}
	sugs, err := svc.ListHotwordSuggestions(ctx)
	if err != nil {
		t.Fatalf("ListHotwordSuggestions: %v", err)
	}
	if len(sugs) != 1 || sugs[0].Term != "Tauri" || sugs[0].OccurrenceCount != 2 {
		t.Fatalf("expected Tauri suggestion after 2 manual edits, got %+v", sugs)
	}
	acc, err := svc.AcceptHotwordSuggestion(ctx, "Tauri")
	if err != nil || !acc.Accepted || acc.Added != 1 {
		t.Fatalf("AcceptHotwordSuggestion = (%+v, %v)", acc, err)
	}

	// 2. ListSessions hides self_participated=false by default and expands with IncludeNotParticipated=true.
	defList, err := svc.ListSessions(ctx, ListSessionsInput{})
	if err != nil {
		t.Fatalf("ListSessions default: %v", err)
	}
	if len(defList.Sessions) != 2 || defList.HiddenNotParticipatedCount != 1 {
		t.Fatalf("default list = (len=%d, hidden_np=%d), want (2, 1)", len(defList.Sessions), defList.HiddenNotParticipatedCount)
	}
	expList, err := svc.ListSessions(ctx, ListSessionsInput{IncludeNotParticipated: true})
	if err != nil {
		t.Fatalf("ListSessions expanded: %v", err)
	}
	if len(expList.Sessions) != 3 || expList.HiddenNotParticipatedCount != 0 {
		t.Fatalf("expanded list = (len=%d, hidden_np=%d), want (3, 0)", len(expList.Sessions), expList.HiddenNotParticipatedCount)
	}
	onlyUnpart, err := svc.ListSessions(ctx, ListSessionsInput{SelfParticipated: new(false)})
	if err != nil {
		t.Fatalf("ListSessions self_participated=false: %v", err)
	}
	if len(onlyUnpart.Sessions) != 1 || onlyUnpart.Sessions[0].SessionID != "s-unpart" || onlyUnpart.Sessions[0].SelfParticipated {
		t.Fatalf("self_participated=false list = %+v", onlyUnpart.Sessions)
	}

	// 3. SearchMemories (FTS + semantic) STILL finds s-unpart and exposes self_participated=false!
	sr, err := svc.SearchMemories(ctx, SearchMemoriesInput{Query: "量子网关", Limit: 10})
	if err != nil {
		t.Fatalf("SearchMemories: %v", err)
	}
	foundUnpart := false
	for _, h := range sr.Results {
		if h.SessionID == "s-unpart" {
			foundUnpart = true
			if h.SelfParticipated {
				t.Fatalf("expected s-unpart search hit to have self_participated=false, got %+v", h)
			}
		}
	}
	if !foundUnpart {
		t.Fatalf("expected SearchMemories to still return self_participated=false session s-unpart, got %+v", sr.Results)
	}

	// 4. Cluster aggregation surfaces "萌姐" (3 sessions, avg conf 0.88) from pipeline speaker_hints!
	clOut, err := svc.ListUnmatchedVoiceprintClusters(ctx)
	if err != nil {
		t.Fatalf("ListUnmatchedVoiceprintClusters: %v", err)
	}
	if len(clOut.Clusters) != 1 || clOut.Clusters[0].SessionCount != 3 {
		t.Fatalf("expected 1 cluster with 3 sessions, got %+v", clOut)
	}
	sug := clOut.Clusters[0].SuggestedName
	if sug == nil || sug.DisplayName != "萌姐" || sug.HitSessions != 3 || sug.AvgConfidence != 0.88 {
		t.Fatalf("unexpected cluster SuggestedName: %+v", sug)
	}

	// 5. One-click naming representative as "萌姐" resolves cluster and generates 2 retroactive drafts without regression!
	rep := clOut.Clusters[0].Representative
	assignOut, err := svc.RenameSessionSpeaker(ctx, rep.SessionID, rep.SpeakerLabel, sug.DisplayName)
	if err != nil {
		t.Fatalf("RenameSessionSpeaker cluster rep: %v", err)
	}
	if assignOut.RetroactiveDraftsCreated != 2 {
		t.Fatalf("retroactive_drafts_created = %d, want 2", assignOut.RetroactiveDraftsCreated)
	}
	clAfter, err := svc.ListUnmatchedVoiceprintClusters(ctx)
	if err != nil {
		t.Fatalf("ListUnmatchedVoiceprintClusters after rename: %v", err)
	}
	if len(clAfter.Clusters) != 0 || clAfter.PendingDraftSamples != 2 {
		t.Fatalf("expected 0 remaining clusters and 2 pending draft samples, got %+v", clAfter)
	}

	// 6. Manually binding spk_0 in s-unpart to [我] restores self_participated=true; unbinding flips back to false!
	if _, err := svc.AssignSessionSpeaker(ctx, "s-unpart", "spk_0", AssignSpeakerInput{MarkSelf: true}); err != nil {
		t.Fatalf("AssignSessionSpeaker mark_self: %v", err)
	}
	ovAfterBind, err := svc.GetSessionOverview(ctx, "s-unpart")
	if err != nil {
		t.Fatalf("GetSessionOverview after mark_self: %v", err)
	}
	if !ovAfterBind.SelfParticipated {
		t.Fatal("expected s-unpart self_participated=true after binding spk_0 to [我]")
	}
	if _, err := svc.AssignSessionSpeaker(ctx, "s-unpart", "spk_0", AssignSpeakerInput{Unbind: true}); err != nil {
		t.Fatalf("AssignSessionSpeaker unbind: %v", err)
	}
	ovAfterUnbind, err := svc.GetSessionOverview(ctx, "s-unpart")
	if err != nil {
		t.Fatalf("GetSessionOverview after unbind: %v", err)
	}
	if ovAfterUnbind.SelfParticipated {
		t.Fatal("expected dual-track s-unpart self_participated=false after unbinding [我]")
	}
}
