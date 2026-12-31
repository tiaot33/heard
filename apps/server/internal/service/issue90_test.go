package service

import (
	"context"
	"database/sql"
	json "encoding/json/v2"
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

type termAwareTestEmbedder struct{}

func (termAwareTestEmbedder) Embed(_ context.Context, texts []string) (provider.EmbeddingResult, error) {
	vecs := make([][]float32, len(texts))
	for i, txt := range texts {
		if containsSubstr(txt, "Tauri") {
			vecs[i] = []float32{0, 1, 0, 0}
		} else {
			vecs[i] = []float32{1, 0, 0, 0}
		}
	}
	return provider.EmbeddingResult{Model: "test-emb", Vectors: vecs}, nil
}

func containsSubstr(s, sub string) bool {
	return len(sub) > 0 && len(s) >= len(sub) && indexString(s, sub) >= 0
}

func indexString(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestIssue90ManualEditUpdatesSemanticChunksAndSelfGalleryRemovalRestoresFoldedMono(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "service-issue90-r1.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	nowStr := db.FormatTimestamp(now)

	svc, err := New(store, termAwareTestEmbedder{}, WithVoiceprint(VoiceprintConfig{
		Enabled:              true,
		Mode:                 "local",
		ModelID:              "wespeaker-v1",
		Thresholds:           voiceprint.DefaultMatchThresholds(),
		MaxSamplesPerSpeaker: 20,
	}))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	// Seed:
	// - s-self: provides the ONLY verified [我] embedding for wespeaker-v1
	// - s-mono-folded: mono session folded (self_participated=0) with voiceprint_attempts.stage='done'
	// - s-dual-folded: dual-track silent-left session folded (self_participated=0) — must stay 0 even when self gallery removed!
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		selfSpk, err := db.EnsureSelfSpeakerTx(ctx, tx, nowStr)
		if err != nil {
			return err
		}
		rows := []struct {
			id, layout string
			selfPart   int
		}{
			{"s-self", "mono_mixed", 1},
			{"s-mono-folded", "mono_mixed", 0},
			{"s-dual-folded", "dual_me_remote", 0},
		}
		for _, r := range rows {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, self_participated, created_at, updated_at)
				VALUES (?, ?, 'meeting', 'offline_bean', ?, ?, 15000, ?, 'done', ?, ?, ?)
			`, r.id, r.id, nowStr, nowStr, "a-"+r.id, r.selfPart, nowStr, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
				VALUES (?, ?, 'primary', 'offline_bean', ?, ?, ?, 15000, ?, 100, 'archive/a.ogg', '{}', ?)
			`, "a-"+r.id, r.id, r.layout, nowStr, nowStr, "sha-"+r.id, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, created_at)
				VALUES (?, ?, 0, 'spk_0', 'mixed', 0, 5000, '太瑞是桌面工具。', '', ?)
			`, r.id, "a-"+r.id, nowStr); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, speaker_id, display_name, talk_duration_ms, turn_count, talk_ratio, resolution_source, confirmed_at, updated_at)
			VALUES ('s-self', 'spk_0', ?, '我', 5000, 1, 1.0, 'manual', ?, ?),
			       ('s-mono-folded', 'spk_0', NULL, '', 5000, 1, 1.0, '', '', ?),
			       ('s-dual-folded', 'spk_0', NULL, '', 5000, 1, 1.0, '', '', ?)
		`, selfSpk.ID, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
			VALUES ('ch-self', 's-self', 0, 0, 5000, '["spk_0"]', '我: 太瑞是桌面工具。', 'test-emb', 4, ?, ?)
		`, voiceprint.EncodeVectorBlob([]float32{1, 0, 0, 0}), nowStr); err != nil {
			return err
		}
		if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
			ID: "emb-only-self", SpeakerID: selfSpk.ID, SessionID: "s-self",
			SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "wespeaker-v1",
			Dim: 4, VectorBlob: voiceprint.EncodeVectorBlob([]float32{1, 0, 0, 0}),
			SpeechMs: 10000, QualityScore: 0.95, Verified: true, CreatedAt: nowStr,
		}, 10); err != nil {
			return err
		}
		if err := db.RecordVoiceprintAttemptTx(ctx, tx, "s-mono-folded", "wespeaker-v1", "done", nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed data: %v", err)
	}

	// Regression 1 (P2 #2): Manual transcript edit updates semantic_chunks text + embedding_blob while raw text stays immutable.
	if _, err := svc.EditTranscriptSegment(ctx, "s-self", 0, "Tauri是桌面工具。"); err != nil {
		t.Fatalf("EditTranscriptSegment: %v", err)
	}
	var rawSeg, chunkText string
	if err := store.Reader().QueryRowContext(ctx, `SELECT text FROM transcript_segments WHERE session_id = 's-self' AND seq = 0`).Scan(&rawSeg); err != nil {
		t.Fatalf("read raw segment: %v", err)
	}
	if rawSeg != "太瑞是桌面工具。" {
		t.Fatalf("raw transcript_segments.text mutated: %q", rawSeg)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT text FROM semantic_chunks WHERE session_id = 's-self' LIMIT 1`).Scan(&chunkText); err != nil {
		t.Fatalf("read semantic chunk: %v", err)
	}
	if !containsSubstr(chunkText, "Tauri是桌面工具。") || containsSubstr(chunkText, "太瑞") {
		t.Fatalf("semantic_chunks.text not updated after manual edit: %q", chunkText)
	}
	sr, err := svc.SearchMemories(ctx, SearchMemoriesInput{Query: "Tauri", Limit: 5})
	if err != nil {
		t.Fatalf("SearchMemories(Tauri): %v", err)
	}
	if len(sr.Results) == 0 || !containsSubstr(sr.Results[0].Snippet, "Tauri") || sr.Results[0].MatchType != "hybrid" {
		t.Fatalf("expected hybrid search hit with re-embedded Tauri snippet, got %+v", sr.Results)
	}

	// Regression 2 (P2 #3): Unbinding [我] on s-self drops the last verified [我] sample -> s-mono-folded restores to self_participated=true,
	// while dual-track s-dual-folded stays false!
	if _, err := svc.AssignSessionSpeaker(ctx, "s-self", "spk_0", AssignSpeakerInput{Unbind: true}); err != nil {
		t.Fatalf("AssignSessionSpeaker unbind: %v", err)
	}
	monoAfterUnbind, err := svc.GetSessionOverview(ctx, "s-mono-folded")
	if err != nil {
		t.Fatalf("GetSessionOverview(s-mono-folded): %v", err)
	}
	if !monoAfterUnbind.SelfParticipated {
		t.Fatal("s-mono-folded must restore to self_participated=true when last verified [我] sample is unbound")
	}
	dualAfterUnbind, err := svc.GetSessionOverview(ctx, "s-dual-folded")
	if err != nil {
		t.Fatalf("GetSessionOverview(s-dual-folded): %v", err)
	}
	if dualAfterUnbind.SelfParticipated {
		t.Fatal("dual-track s-dual-folded must remain self_participated=false even when mono [我] gallery is empty")
	}

	// Re-enroll [我] sample and re-fold s-mono-folded, then test DeleteVoiceprintEmbedding path too!
	if _, err := svc.AssignSessionSpeaker(ctx, "s-self", "spk_0", AssignSpeakerInput{MarkSelf: true}); err != nil {
		t.Fatalf("AssignSessionSpeaker mark_self: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET self_participated = 0 WHERE id = 's-mono-folded'`); err != nil {
		t.Fatalf("refold s-mono-folded: %v", err)
	}
	if _, err := svc.DeleteVoiceprintEmbedding(ctx, "emb-only-self"); err != nil {
		t.Fatalf("DeleteVoiceprintEmbedding: %v", err)
	}
	monoAfterDel, err := svc.GetSessionOverview(ctx, "s-mono-folded")
	if err != nil {
		t.Fatalf("GetSessionOverview(s-mono-folded) after delete: %v", err)
	}
	if !monoAfterDel.SelfParticipated {
		t.Fatal("s-mono-folded must restore to self_participated=true when last verified [我] embedding is deleted")
	}
}

func TestIssue90ManualEditRepeatedUtteranceAndMultiChunkLongSegment(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "service-issue90-r2.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 23, 14, 0, 0, 0, time.UTC)
	nowStr := db.FormatTimestamp(now)

	svc, err := New(store, termAwareTestEmbedder{})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	// Case A: Same chunk has spk_0 and spk_1 both saying "对的。" -> editing seq 0 must NOT alter spk_1's line!
	// Case B: Long segment (> DefaultMaxChunkRunes=500) split across 2 semantic chunks.
	longPrefix := ""
	for range 520 {
		longPrefix += "测"
	}
	longSegRaw := longPrefix + "，接下来详细讨论太瑞桌面端架构设计。"
	longSegFixed := longPrefix + "，接下来详细讨论Tauri桌面端架构设计。"

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, sid := range []string{"s-repeat", "s-long"} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
				VALUES (?, ?, 'meeting', 'offline_bean', ?, ?, 20000, ?, 'done', ?, ?)
			`, sid, sid, nowStr, nowStr, "a-"+sid, nowStr, nowStr); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, created_at)
			VALUES ('s-repeat', 'a-s-repeat', 0, 'spk_0', 'mixed', 0, 2000, '对的。', '', ?),
			       ('s-repeat', 'a-s-repeat', 1, 'spk_1', 'mixed', 2000, 4000, '对的。', '', ?),
			       ('s-long', 'a-s-long', 0, 'spk_0', 'mixed', 0, 15000, ?, '', ?)
		`, nowStr, nowStr, longSegRaw, nowStr); err != nil {
			return err
		}
		// Seed canonical semantic_chunks for both sessions.
		repSegs := []db.TranscriptSegment{
			{SessionID: "s-repeat", Seq: 0, SpeakerLabel: "spk_0", StartMs: 0, EndMs: 2000, Text: "对的。"},
			{SessionID: "s-repeat", Seq: 1, SpeakerLabel: "spk_1", StartMs: 2000, EndMs: 4000, Text: "对的。"},
		}
		longSegs := []db.TranscriptSegment{
			{SessionID: "s-long", Seq: 0, SpeakerLabel: "spk_0", StartMs: 0, EndMs: 15000, Text: longSegRaw},
		}
		for _, ch := range append(
			db.BuildSemanticChunksWithDisplayNames("s-repeat", repSegs, nil, db.DefaultMinChunkRunes, db.DefaultMaxChunkRunes, nowStr),
			db.BuildSemanticChunksWithDisplayNames("s-long", longSegs, nil, db.DefaultMinChunkRunes, db.DefaultMaxChunkRunes, nowStr)...,
		) {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, 'test-emb', 4, ?, ?)
			`, ch.ID, ch.SessionID, ch.ChunkIndex, ch.StartMs, ch.EndMs, ch.SpeakerLabelsJSON, ch.Text, voiceprint.EncodeVectorBlob([]float32{1, 0, 0, 0}), nowStr); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed r2 test: %v", err)
	}

	// Verify Case A: editing seq 0 to "不对。" keeps spk_1 as "对的。".
	if _, err := svc.EditTranscriptSegment(ctx, "s-repeat", 0, "不对。"); err != nil {
		t.Fatalf("EditTranscriptSegment s-repeat: %v", err)
	}
	var repChunkText string
	if err := store.Reader().QueryRowContext(ctx, `SELECT text FROM semantic_chunks WHERE session_id = 's-repeat'`).Scan(&repChunkText); err != nil {
		t.Fatalf("read s-repeat chunk: %v", err)
	}
	wantRep := "spk_0: 不对。\nspk_1: 对的。"
	if repChunkText != wantRep {
		t.Fatalf("s-repeat chunk text = %q, want %q (must not alter spk_1)", repChunkText, wantRep)
	}

	// Verify Case B: editing long segment split across 2 chunks updates the second chunk and re-embeds it!
	if _, err := svc.EditTranscriptSegment(ctx, "s-long", 0, longSegFixed); err != nil {
		t.Fatalf("EditTranscriptSegment s-long: %v", err)
	}
	rows, err := store.Reader().QueryContext(ctx, `SELECT text, embedding_blob FROM semantic_chunks WHERE session_id = 's-long' ORDER BY chunk_index ASC`)
	if err != nil {
		t.Fatalf("query s-long chunks: %v", err)
	}
	defer rows.Close()
	var chunkTexts []string
	var sawTauriChunk bool
	for rows.Next() {
		var txt string
		var blob []byte
		if err := rows.Scan(&txt, &blob); err != nil {
			t.Fatalf("scan s-long chunk: %v", err)
		}
		chunkTexts = append(chunkTexts, txt)
		if containsSubstr(txt, "太瑞") {
			t.Fatalf("stale uncorrected term left in rebuilt multi-chunk segment: %q", txt)
		}
		if containsSubstr(txt, "Tauri") {
			sawTauriChunk = true
			vec, decErr := voiceprint.DecodeVectorBlob(blob, 4)
			if decErr != nil || vec[1] < 0.9 {
				t.Fatalf("expected changed split chunk to be re-embedded for Tauri ([0,1,0,0]), got %v (err=%v)", vec, decErr)
			}
		}
	}
	if len(chunkTexts) < 2 || !sawTauriChunk {
		t.Fatalf("expected >= 2 rebuilt chunks with updated Tauri chunk, got %d chunks (sawTauri=%v)", len(chunkTexts), sawTauriChunk)
	}
}

func TestEditTranscriptSegmentSetsManualEditedSnapshotsRawAndUpdatesSummary(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "service-manual-edit.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()
	svc, err := New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	nowStr := db.FormatTimestamp(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))

	// Case 1: Legacy session without raw snapshot yet -> EditTranscriptSegment must lazily
	// snapshot pure raw text, set manual_edited=1, and recompute refinement_summary_json.
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES ('s-man-1', '人工改字会话', 'meeting', 'desktop_macos', ?, ?, 5000, 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, created_at)
			VALUES ('s-man-1', 'a-man-1', 0, 'spk_0', 'right', 0, 5000, '今天讨论飞数妙计', '', 0.9, ?)
		`, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed s-man-1: %v", err)
	}

	if _, err := svc.EditTranscriptSegment(ctx, "s-man-1", 0, "今天讨论飞书妙记"); err != nil {
		t.Fatalf("EditTranscriptSegment s-man-1: %v", err)
	}

	raws, err := store.ListRawAssetTranscriptSegments(ctx, "s-man-1", "a-man-1")
	if err != nil || len(raws) != 1 || raws[0].Text != "今天讨论飞数妙计" {
		t.Fatalf("expected lazy pure raw snapshot, got %+v err=%v", raws, err)
	}
	segs, err := store.ListTranscriptSegments(ctx, "s-man-1")
	if err != nil || len(segs) != 1 {
		t.Fatalf("ListTranscriptSegments s-man-1 = (%+v, %v)", segs, err)
	}
	if !segs[0].ManualEdited || segs[0].SourceRawID != raws[0].ID || segs[0].CorrectedText != "今天讨论飞书妙记" {
		t.Fatalf("unexpected segment metadata after manual edit: %+v", segs[0])
	}
	sess, err := store.GetSession(ctx, "s-man-1")
	if err != nil {
		t.Fatalf("GetSession s-man-1: %v", err)
	}
	var sum db.RefinementSummary
	if err := json.Unmarshal([]byte(sess.RefinementSummaryJSON), &sum); err != nil {
		t.Fatalf("unmarshal refinement_summary_json %q: %v", sess.RefinementSummaryJSON, err)
	}
	if sum.Rewritten != 1 || sum.Dropped != 0 {
		t.Fatalf("refinement_summary after manual edit = %+v, want rewritten=1 dropped=0", sum)
	}

	// Case 2: Editing a split child segment MUST preserve refinement_kind='split' while setting manual_edited=1.
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES ('s-man-split', '拆分后手改', 'meeting', 'desktop_macos', ?, ?, 5000, 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO raw_transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, words_json, created_at)
			VALUES ('s-man-split', 'a-sp', 0, 'spk_0', 'right', 0, 5000, '前半句后半句', 0.9, '', ?)
		`, nowStr)
		if err != nil {
			return err
		}
		rawID, _ := res.LastInsertId()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, source_raw_id, refinement_kind, manual_edited, created_at)
			VALUES
				('s-man-split', 'a-sp', 0, 'spk_0', 'right', 0, 2500, '前半句', '', 0.9, ?, 'split', 0, ?),
				('s-man-split', 'a-sp', 1, 'spk_1', 'right', 2500, 5000, '后半句', '', 0.9, ?, 'split', 0, ?)
		`, rawID, nowStr, rawID, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed s-man-split: %v", err)
	}

	if _, err := svc.EditTranscriptSegment(ctx, "s-man-split", 0, "前半句修正"); err != nil {
		t.Fatalf("EditTranscriptSegment s-man-split: %v", err)
	}
	spSegs, err := store.ListTranscriptSegments(ctx, "s-man-split")
	if err != nil || len(spSegs) != 2 {
		t.Fatalf("ListTranscriptSegments s-man-split = (%+v, %v)", spSegs, err)
	}
	if spSegs[0].RefinementKind != db.RefinementKindSplit || !spSegs[0].ManualEdited || spSegs[0].CorrectedText != "前半句修正" {
		t.Fatalf("split badge must be preserved alongside manual_edited=true: %+v", spSegs[0])
	}
}
