package service

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/pipeline"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

func TestDuplicateFoldingListSearchStatsOverviewUndeduplicateAndDelete(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "dedup_service.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	blob := pipeline.EncodeFloat32Blob([]float32{1, 0, 0, 0})
	seed := []struct {
		id, title, kind, dupOf, srcType, st, et string
		durMs                                   int64
		text, tag                               string
		selfMs, remoteMs                        int64
		turns                                   int
	}{
		{
			id: "sess-dual", title: "产品架构评审", kind: db.SessionKindMeeting, dupOf: "",
			srcType: "desktop_macos", st: "2026-12-14T02:00:00Z", et: "2026-12-14T02:30:00Z",
			durMs: 1800000, text: "我们确认采用离线文本锚点去重方案并支持一键取消折叠功能", tag: "架构",
			selfMs: 600000, remoteMs: 900000, turns: 10,
		},
		{
			id: "sess-bean-dup", title: "录音豆副本", kind: db.SessionKindMeeting, dupOf: "sess-dual",
			srcType: "offline_bean", st: "2026-12-14T02:01:00Z", et: "2026-12-14T02:31:00Z",
			durMs: 1800000, text: "我们确认采用离线文本锚点去重方案并支持一键取消折叠功能", tag: "重复标签",
			selfMs: 500000, remoteMs: 800000, turns: 8,
		},
		{
			id: "sess-noise", title: "背景播客", kind: db.SessionKindMediaOrNoise, dupOf: "",
			srcType: "offline_bean", st: "2026-12-14T04:00:00Z", et: "2026-12-14T04:10:00Z",
			durMs: 600000, text: "背景视频提到离线文本锚点去重方案", tag: "播客",
			selfMs: 0, remoteMs: 300000, turns: 4,
		},
	}

	for _, it := range seed {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, duplicate_of_session_id, source_type, source_app, started_at, ended_at, duration_ms, status, summary, tags_json, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, '', ?, ?, ?, 'done', ?, ?, ?, ?)
		`, it.id, it.title, it.kind, it.dupOf, it.srcType, it.st, it.et, it.durMs, it.text, `["`+it.tag+`"]`, it.st, it.et); err != nil {
			t.Fatalf("seed session %s: %v", it.id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES (?, 0, '[我]', 'left', 1000, 9000, ?, 0.96, ?)
		`, it.id, it.text, it.st); err != nil {
			t.Fatalf("seed segment %s: %v", it.id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
			VALUES (?, ?, 0, 1000, 9000, '["[我]"]', ?, 'test-emb', 4, ?, ?)
		`, "ch-"+it.id, it.id, it.text, blob, it.st); err != nil {
			t.Fatalf("seed chunk %s: %v", it.id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
			VALUES
				(?, '[我]', '我', ?, ?, 0.4, ?),
				(?, 'spk_1', '王五', ?, ?, 0.6, ?)
		`, it.id, it.selfMs, it.turns/2, it.et, it.id, it.remoteMs, it.turns-it.turns/2, it.et); err != nil {
			t.Fatalf("seed speakers %s: %v", it.id, err)
		}
	}

	svc, err := New(store, fixedVecEmbedder{})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	listDef, err := svc.ListSessions(ctx, ListSessionsInput{Date: "2026-12-14", Timezone: "UTC"})
	if err != nil {
		t.Fatalf("ListSessions default: %v", err)
	}
	if len(listDef.Sessions) != 1 || listDef.Sessions[0].SessionID != "sess-dual" || listDef.HiddenNoiseCount != 1 || listDef.HiddenDuplicateCount != 1 {
		t.Fatalf("ListSessions default = %+v, want 1 session, hiddenNoise=1, hiddenDup=1", listDef)
	}

	listWithDup, err := svc.ListSessions(ctx, ListSessionsInput{Date: "2026-12-14", Timezone: "UTC", IncludeDuplicates: true})
	if err != nil {
		t.Fatalf("ListSessions include_duplicates: %v", err)
	}
	if len(listWithDup.Sessions) != 2 || listWithDup.HiddenDuplicateCount != 0 || listWithDup.HiddenNoiseCount != 1 {
		t.Fatalf("ListSessions include_duplicates = %+v, want 2 sessions, hiddenDup=0, hiddenNoise=1", listWithDup)
	}
	if listWithDup.Sessions[1].SessionID != "sess-bean-dup" || listWithDup.Sessions[1].DuplicateOfSessionID != "sess-dual" {
		t.Fatalf("duplicate summary missing duplicate_of_session_id: %+v", listWithDup.Sessions[1])
	}

	for _, q := range []string{"离线文本锚点去重", "semantic_only_dedup_probe"} {
		srDef, err := svc.SearchMemories(ctx, SearchMemoriesInput{Query: q, Date: "2026-12-14", Timezone: "UTC"})
		if err != nil {
			t.Fatalf("SearchMemories(%q) default: %v", q, err)
		}
		if srDef.Total != 1 || srDef.HiddenNoiseCount != 1 || srDef.HiddenDuplicateCount != 1 {
			t.Fatalf("SearchMemories(%q) default = (total=%d noise=%d dup=%d), want (1, 1, 1)", q, srDef.Total, srDef.HiddenNoiseCount, srDef.HiddenDuplicateCount)
		}

		srDup, err := svc.SearchMemories(ctx, SearchMemoriesInput{Query: q, Date: "2026-12-14", Timezone: "UTC", IncludeDuplicates: true})
		if err != nil {
			t.Fatalf("SearchMemories(%q) include_duplicates: %v", q, err)
		}
		if srDup.Total != 2 || srDup.HiddenNoiseCount != 1 || srDup.HiddenDuplicateCount != 0 {
			t.Fatalf("SearchMemories(%q) include_duplicates = (total=%d noise=%d dup=%d), want (2, 1, 0)", q, srDup.Total, srDup.HiddenNoiseCount, srDup.HiddenDuplicateCount)
		}
	}

	stDef, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{
		Period: "custom",
		From:   "2026-12-14T00:00:00Z",
		To:     "2026-12-14T23:59:59Z",
	})
	if err != nil {
		t.Fatalf("GetVoiceStats default: %v", err)
	}
	if stDef.SessionCount != 1 || stDef.TotalDurationMs != 1800000 || stDef.HiddenNoiseCount != 1 || stDef.HiddenDuplicateCount != 1 ||
		stDef.SelfTalkDurationMs != 600000 || stDef.RemoteTalkDuration != 900000 || stDef.TotalTurns != 10 {
		t.Fatalf("GetVoiceStats default unexpected: %+v", stDef)
	}

	stWithDup, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{
		Period:            "custom",
		From:              "2026-12-14T00:00:00Z",
		To:                "2026-12-14T23:59:59Z",
		IncludeDuplicates: true,
	})
	if err != nil {
		t.Fatalf("GetVoiceStats include_duplicates: %v", err)
	}
	if stWithDup.SessionCount != 2 || stWithDup.TotalDurationMs != 3600000 || stWithDup.HiddenDuplicateCount != 0 ||
		stWithDup.SelfTalkDurationMs != 1100000 || stWithDup.RemoteTalkDuration != 1700000 || stWithDup.TotalTurns != 18 {
		t.Fatalf("GetVoiceStats include_duplicates unexpected: %+v", stWithDup)
	}

	primaryOv, err := svc.GetSessionOverview(ctx, "sess-dual")
	if err != nil {
		t.Fatalf("GetSessionOverview primary: %v", err)
	}
	if primaryOv.DuplicateOfSessionID != "" || len(primaryOv.DuplicateSessions) != 1 || primaryOv.DuplicateSessions[0].SessionID != "sess-bean-dup" {
		t.Fatalf("primary overview duplicate links unexpected: %+v", primaryOv)
	}
	dupOv, err := svc.GetSessionOverview(ctx, "sess-bean-dup")
	if err != nil {
		t.Fatalf("GetSessionOverview dup: %v", err)
	}
	if dupOv.DuplicateOfSessionID != "sess-dual" || dupOv.DedupDismissed {
		t.Fatalf("dup overview unexpected: %+v", dupOv)
	}

	if _, err := svc.UpdateSession(ctx, "sess-bean-dup", UpdateSessionInput{Undeduplicate: new(false)}); err == nil {
		t.Fatal("expected error for undeduplicate=false")
	}
	unfolded, err := svc.UpdateSession(ctx, "sess-bean-dup", UpdateSessionInput{Undeduplicate: new(true)})
	if err != nil {
		t.Fatalf("UpdateSession undeduplicate=true: %v", err)
	}
	if unfolded.DuplicateOfSessionID != "" || !unfolded.DedupDismissed {
		t.Fatalf("unfolded overview = %+v, want duplicate_of='' and dedup_dismissed=true", unfolded)
	}

	listAfter, err := svc.ListSessions(ctx, ListSessionsInput{Date: "2026-12-14", Timezone: "UTC"})
	if err != nil || len(listAfter.Sessions) != 2 || listAfter.HiddenDuplicateCount != 0 {
		t.Fatalf("ListSessions after undeduplicate = (%+v, %v)", listAfter, err)
	}
	srAfter, err := svc.SearchMemories(ctx, SearchMemoriesInput{Query: "离线文本锚点去重", Date: "2026-12-14", Timezone: "UTC"})
	if err != nil || srAfter.Total != 2 || srAfter.HiddenDuplicateCount != 0 {
		t.Fatalf("SearchMemories after undeduplicate = (%+v, %v)", srAfter, err)
	}
	stAfter, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{Period: "custom", From: "2026-12-14T00:00:00Z", To: "2026-12-14T23:59:59Z"})
	if err != nil || stAfter.SessionCount != 2 || stAfter.HiddenDuplicateCount != 0 {
		t.Fatalf("GetVoiceStats after undeduplicate = (%+v, %v)", stAfter, err)
	}

	now := time.Date(2026, 12, 14, 2, 32, 0, 0, time.UTC)
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, timestamp_trusted, created_at, updated_at)
		VALUES ('sess-dual-2', '第二场双轨', 'meeting', 'desktop_macos', '2026-12-14T02:00:30Z', '2026-12-14T02:30:30Z', 1800000, 'asset-dual-2', 'processing', 1, '2026-12-14T02:00:30Z', '2026-12-14T02:00:30Z')
	`); err != nil {
		t.Fatalf("seed sess-dual-2: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, asr_done, correction_done, created_at)
		VALUES ('asset-dual-2', 'sess-dual-2', 'primary', 'desktop_macos', 'dual_me_remote', 'wav', '2026-12-14T02:00:30Z', '2026-12-14T02:30:30Z', 1800000, 'sha-dual-2', 128, 'archive/2026/12/d2.wav', '{}', 1, 1, '2026-12-14T02:00:30Z')
	`); err != nil {
		t.Fatalf("seed asset-dual-2: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, lease_until, lease_token, created_at, updated_at)
		VALUES ('job-dual-2', 'sess-dual-2', 'asset-dual-2', 'transcribe', 'processing', 'summarizing', 1, 3, '2026-12-14T03:00:00Z', 'lease-dual-2', '2026-12-14T02:00:30Z', '2026-12-14T02:00:30Z')
	`); err != nil {
		t.Fatalf("seed job-dual-2: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES ('sess-dual-2', 'asset-dual-2', 0, '[我]', 'left', 1000, 9000, '我们确认采用离线文本锚点去重方案并支持一键取消折叠功能', 0.96, '2026-12-14T02:00:30Z')
	`); err != nil {
		t.Fatalf("seed seg sess-dual-2: %v", err)
	}
	if err := store.CompletePipelineJob(ctx, db.PipelineCompletion{
		JobID:      "job-dual-2",
		LeaseToken: "lease-dual-2",
		SessionID:  "sess-dual-2",
		Summary:    "重复测试",
		StatsJSON:  "{}",
		Now:        now,
	}); err != nil {
		t.Fatalf("CompletePipelineJob sess-dual-2: %v", err)
	}
	stillUnfolded, err := svc.GetSessionOverview(ctx, "sess-bean-dup")
	if err != nil {
		t.Fatalf("GetSessionOverview after dual-2: %v", err)
	}
	if stillUnfolded.DuplicateOfSessionID != "" || !stillUnfolded.DedupDismissed {
		t.Fatalf("dedup_dismissed session was re-folded: %+v", stillUnfolded)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, duplicate_of_session_id, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('sess-dup-to-noise', '待改杂音', 'meeting', 'sess-dual', 'offline_bean', '2026-12-14T02:02:00Z', '2026-12-14T02:10:00Z', 480000, 'done', '2026-12-14T02:10:00Z', '2026-12-14T02:10:00Z')
	`); err != nil {
		t.Fatalf("seed sess-dup-to-noise: %v", err)
	}
	toNoise, err := svc.UpdateSession(ctx, "sess-dup-to-noise", UpdateSessionInput{Kind: new(db.SessionKindMediaOrNoise)})
	if err != nil {
		t.Fatalf("UpdateSession kind=media_or_noise: %v", err)
	}
	if toNoise.Kind != db.SessionKindMediaOrNoise || toNoise.DuplicateOfSessionID != "" {
		t.Fatalf("expected duplicate_of_session_id cleared on media_or_noise update, got %+v", toNoise)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, duplicate_of_session_id, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('sess-bound-child', '绑定的副本', 'meeting', 'sess-dual', 'offline_bean', '2026-12-14T02:02:00Z', '2026-12-14T02:12:00Z', 600000, 'done', '2026-12-14T02:12:00Z', '2026-12-14T02:12:00Z')
	`); err != nil {
		t.Fatalf("seed sess-bound-child: %v", err)
	}
	if _, err := svc.DeleteSession(ctx, "sess-dual", ""); err != nil {
		t.Fatalf("DeleteSession primary: %v", err)
	}
	unboundOv, err := svc.GetSessionOverview(ctx, "sess-bound-child")
	if err != nil {
		t.Fatalf("GetSessionOverview unbound child: %v", err)
	}
	if unboundOv.DuplicateOfSessionID != "" {
		t.Fatalf("child still bound to deleted primary: %+v", unboundOv)
	}
}

type countingVecEmbedder struct {
	calls atomic.Int64
}

func (e *countingVecEmbedder) Embed(_ context.Context, texts []string) (provider.EmbeddingResult, error) {
	e.calls.Add(1)
	vecs := make([][]float32, len(texts))
	for i := range texts {
		vecs[i] = []float32{1, 0, 0, 0}
	}
	return provider.EmbeddingResult{Model: "test-emb", Dim: 4, Vectors: vecs}, nil
}

func TestUpdateSessionKindTransitionsReconcileDuplicatesAndSingleEmbedSearch(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "kind_reconcile.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	blob := pipeline.EncodeFloat32Blob([]float32{1, 0, 0, 0})
	seedDone := func(id, layout, kind, srcType string) {
		t.Helper()
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, timestamp_trusted, created_at, updated_at)
			VALUES (?, ?, ?, ?, '2026-12-14T05:00:00Z', '2026-12-14T05:10:00Z', 600000, ?, 'processing', 1, '2026-12-14T05:00:00Z', '2026-12-14T05:00:00Z')
		`, id, id, kind, srcType, "a-"+id); err != nil {
			t.Fatalf("seed session %s: %v", id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, asr_done, correction_done, created_at)
			VALUES (?, ?, 'primary', ?, ?, 'wav', '2026-12-14T05:00:00Z', '2026-12-14T05:10:00Z', 600000, ?, 128, 'archive/2026/12/k.wav', '{}', 1, 1, '2026-12-14T05:00:00Z')
		`, "a-"+id, id, srcType, layout, "sha-"+id); err != nil {
			t.Fatalf("seed asset %s: %v", id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, lease_until, lease_token, created_at, updated_at)
			VALUES (?, ?, ?, 'transcribe', 'processing', 'summarizing', 1, 3, '2026-12-14T06:00:00Z', ?, '2026-12-14T05:00:00Z', '2026-12-14T05:00:00Z')
		`, "j-"+id, id, "a-"+id, "lease-"+id); err != nil {
			t.Fatalf("seed job %s: %v", id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES
				(?, ?, 0, '[我]', 'left', 5000, 15000, '我们今天验证会话类型变更后的自动折叠与解绑状态机收敛逻辑。', 0.96, '2026-12-14T05:00:00Z'),
				(?, ?, 1, 'spk_0', 'right', 18000, 28000, '双轨改为杂音时外部会话必须立刻解绑，恢复为会议时重新折叠。', 0.96, '2026-12-14T05:00:00Z')
		`, id, "a-"+id, id, "a-"+id); err != nil {
			t.Fatalf("seed segs %s: %v", id, err)
		}
		if err := store.CompletePipelineJob(ctx, db.PipelineCompletion{
			JobID:      "j-" + id,
			LeaseToken: "lease-" + id,
			SessionID:  id,
			Kind:       kind,
			StatsJSON:  "{}",
			Now:        time.Date(2026, 12, 14, 5, 11, 0, 0, time.UTC),
		}); err != nil {
			t.Fatalf("CompletePipelineJob %s: %v", id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
			VALUES (?, ?, 0, 5000, 28000, '["[我]","spk_0"]', '我们今天验证会话类型变更后的自动折叠与解绑状态机收敛逻辑。', 'test-emb', 4, ?, '2026-12-14T05:00:00Z')
		`, "ch-"+id, id, blob); err != nil {
			t.Fatalf("seed chunk %s: %v", id, err)
		}
	}

	seedDone("dual-k", "dual_me_remote", db.SessionKindMeeting, "desktop_macos")
	seedDone("bean-k", "mono_mixed", db.SessionKindConversation, "offline_bean")
	seedDone("bean-noise-k", "mono_mixed", db.SessionKindMediaOrNoise, "offline_bean")

	emb := &countingVecEmbedder{}
	svc, err := New(store, emb)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	ovBean, err := svc.GetSessionOverview(ctx, "bean-k")
	if err != nil || ovBean.DuplicateOfSessionID != "dual-k" {
		t.Fatalf("expected bean-k folded to dual-k, got (%+v, %v)", ovBean, err)
	}

	beforeCalls := emb.calls.Load()
	sr, err := svc.SearchMemories(ctx, SearchMemoriesInput{Query: "自动折叠与解绑状态机"})
	if err != nil {
		t.Fatalf("SearchMemories: %v", err)
	}
	if emb.calls.Load()-beforeCalls != 1 {
		t.Fatalf("SearchMemories called Embed %d times, want 1", emb.calls.Load()-beforeCalls)
	}
	if sr.Total != 1 || sr.HiddenDuplicateCount != 1 || sr.HiddenNoiseCount != 1 {
		t.Fatalf("SearchMemories = (total=%d dup=%d noise=%d), want (1, 1, 1)", sr.Total, sr.HiddenDuplicateCount, sr.HiddenNoiseCount)
	}

	if _, err := svc.UpdateSession(ctx, "dual-k", UpdateSessionInput{Kind: new(db.SessionKindMediaOrNoise)}); err != nil {
		t.Fatalf("UpdateSession dual-k -> noise: %v", err)
	}
	ovAfterDualNoise, err := svc.GetSessionOverview(ctx, "bean-k")
	if err != nil || ovAfterDualNoise.DuplicateOfSessionID != "" {
		t.Fatalf("bean-k should unbind when dual-k becomes media_or_noise, got (%+v, %v)", ovAfterDualNoise, err)
	}

	if _, err := svc.UpdateSession(ctx, "dual-k", UpdateSessionInput{Kind: new(db.SessionKindMeeting)}); err != nil {
		t.Fatalf("UpdateSession dual-k -> meeting: %v", err)
	}
	ovAfterDualRestore, err := svc.GetSessionOverview(ctx, "bean-k")
	if err != nil || ovAfterDualRestore.DuplicateOfSessionID != "dual-k" {
		t.Fatalf("bean-k should re-fold when dual-k restores to meeting, got (%+v, %v)", ovAfterDualRestore, err)
	}

	ovExtFromNoise, err := svc.UpdateSession(ctx, "bean-noise-k", UpdateSessionInput{Kind: new(db.SessionKindConversation)})
	if err != nil || ovExtFromNoise.DuplicateOfSessionID != "dual-k" {
		t.Fatalf("bean-noise-k should fold to dual-k after restoring from media_or_noise, got (%+v, %v)", ovExtFromNoise, err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE sessions SET status = 'failed' WHERE id = 'dual-k'
	`); err != nil {
		t.Fatalf("set dual-k failed: %v", err)
	}
	if _, err := svc.UpdateSession(ctx, "dual-k", UpdateSessionInput{Kind: new(db.SessionKindMediaOrNoise)}); err != nil {
		t.Fatalf("UpdateSession failed dual-k -> media_or_noise: %v", err)
	}
	// With non-dual cross-source dedup enabled, once dual-k is marked media_or_noise,
	// bean-k resurfaces as the elected non-dual primary and its identical sibling
	// bean-noise-k re-folds into bean-k rather than pointing at dual-k or duplicating.
	ovBeanAfter, err := svc.GetSessionOverview(ctx, "bean-k")
	if err != nil || ovBeanAfter.DuplicateOfSessionID != "" {
		t.Fatalf("bean-k must resurface as primary when failed dual-k is marked media_or_noise, got (%+v, %v)", ovBeanAfter, err)
	}
	ovBeanNoiseAfter, err := svc.GetSessionOverview(ctx, "bean-noise-k")
	if err != nil || ovBeanNoiseAfter.DuplicateOfSessionID != "bean-k" {
		t.Fatalf("bean-noise-k must re-fold into bean-k when failed dual-k is marked media_or_noise, got (%+v, %v)", ovBeanNoiseAfter, err)
	}
}
