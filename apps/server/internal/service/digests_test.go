package service

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

type stubDigestLLM struct {
	calls atomic.Int32
	fn    func(ctx context.Context, req provider.DigestRequest) (provider.DigestResult, error)
}

func (s *stubDigestLLM) ProviderName() string { return "openai_compat" }
func (s *stubDigestLLM) ModelName() string    { return "gpt-4o-mini" }

func (s *stubDigestLLM) GenerateDigest(ctx context.Context, req provider.DigestRequest) (provider.DigestResult, error) {
	s.calls.Add(1)
	if s.fn != nil {
		return s.fn(ctx, req)
	}
	var ids []string
	for _, sess := range req.Sessions {
		ids = append(ids, sess.SessionID)
	}
	return provider.DigestResult{
		Overview: "今日聚焦报价与架构评审。",
		MainConclusions: []provider.DigestItem{
			{Text: "确认采用纯 Go 服务端方案", SessionIDs: append([]string{}, ids[0], "hallucinated-id")},
		},
		FollowUps: []provider.DigestItem{
			{Text: "周五前由张三发出最终报价单", SessionIDs: []string{ids[0]}},
		},
		VoiceNotes: []provider.DigestItem{
			{Text: "下周补做多端离线测试", SessionIDs: ids[len(ids)-1:]},
		},
		Usage: provider.UsageMetadata{
			Provider:     "openai_compat",
			Model:        "gpt-4o-mini",
			InputTokens:  1200,
			OutputTokens: 320,
			LatencyMs:    410,
		},
	}, nil
}

func TestDigestsCacheStaleFilteringUsageAndBudgetCircuitBreaker(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	fixedNow := time.Date(2026, 12, 26, 12, 0, 0, 0, shanghai)

	llm := &stubDigestLLM{}
	svc, err := New(store, nil,
		WithLocation(shanghai),
		WithLLM(llm, nil),
	)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	svc.now = func() time.Time { return fixedNow.UTC() }

	// 1. Empty period returns clear empty state and does NOT call LLM.
	emptyResp, err := svc.GenerateDigest(ctx, GenerateDigestInput{Period: "daily", Date: "2026-12-26"})
	if err != nil {
		t.Fatalf("GenerateDigest empty: %v", err)
	}
	if emptyResp.Cached || emptyResp.EligibleSessionCount != 0 || emptyResp.EmptyReason == "" {
		t.Fatalf("unexpected empty digest response: %+v", emptyResp)
	}
	if llm.calls.Load() != 0 {
		t.Fatalf("expected 0 LLM calls on empty period, got %d", llm.calls.Load())
	}

	// Seed eligible + excluded sessions on 2026-12-26 (Asia/Shanghai).
	insertSess := func(id, title, kind, dupOf string, selfPart int, startISO, endISO, updatedISO string) {
		t.Helper()
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (
				id, title, kind, source_type, source_app, started_at, ended_at, duration_ms,
				status, summary, key_conclusions_json, tags_json, duplicate_of_session_id,
				self_participated, created_at, updated_at
			) VALUES (?, ?, ?, 'desktop_macos', 'tencent_meeting', ?, ?, 900000, 'done', '摘要正文', '["结论A"]', '["架构"]', ?, ?, ?, ?)
		`, id, title, kind, startISO, endISO, dupOf, selfPart, startISO, updatedISO); err != nil {
			t.Fatalf("seed session %s: %v", id, err)
		}
	}

	insertSess("sess-1", "Q4 报价评审会", db.SessionKindMeeting, "", 1, "2026-12-26T02:00:00Z", "2026-12-26T02:30:00Z", "2026-12-26T02:35:00Z")
	insertSess("sess-2", "午后闪念", db.SessionKindVoiceNote, "", 1, "2026-12-26T06:00:00Z", "2026-12-26T06:05:00Z", "2026-12-26T06:06:00Z")
	insertSess("sess-dup", "录音豆重复副本", db.SessionKindMeeting, "sess-1", 1, "2026-12-26T02:00:00Z", "2026-12-26T02:30:00Z", "2026-12-26T02:40:00Z")
	insertSess("sess-nonself", "非本人参与旁听", db.SessionKindConversation, "", 0, "2026-12-26T04:00:00Z", "2026-12-26T04:20:00Z", "2026-12-26T04:25:00Z")
	insertSess("sess-noise", "环境杂音", db.SessionKindMediaOrNoise, "", 1, "2026-12-26T03:00:00Z", "2026-12-26T03:10:00Z", "2026-12-26T03:15:00Z")

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES
			('sess-1', '[我]', '我', 300000, 4, 0.4, '2026-12-26T02:35:00Z'),
			('sess-1', 'spk_1', '张三', 450000, 6, 0.6, '2026-12-26T02:35:00Z'),
			('sess-2', '[我]', '我', 180000, 2, 1.0, '2026-12-26T06:06:00Z')
	`); err != nil {
		t.Fatalf("seed speakers: %v", err)
	}

	// Capture exact sessions sent to LLM.
	var seenIDs []string
	llm.fn = func(ctx context.Context, req provider.DigestRequest) (provider.DigestResult, error) {
		seenIDs = nil
		for _, s := range req.Sessions {
			seenIDs = append(seenIDs, s.SessionID)
		}
		return provider.DigestResult{
			Overview: "今日完成报价评审并记录一条产品闪念。",
			MainConclusions: []provider.DigestItem{
				{Text: "采用纯 Go 架构", SessionIDs: []string{"sess-1", "fake-session-id"}},
			},
			FollowUps: []provider.DigestItem{
				{Text: "张三周五发出报价单", SessionIDs: []string{"sess-1"}},
			},
			VoiceNotes: []provider.DigestItem{
				{Text: "补充离线回放测试", SessionIDs: []string{"sess-2"}},
			},
			Usage: provider.UsageMetadata{
				Provider:     "openai_compat",
				Model:        "gpt-4o-mini",
				InputTokens:  1500,
				OutputTokens: 350,
				LatencyMs:    220,
			},
		}, nil
	}

	// 2. Generate daily digest -> calls LLM once, filters hallucinated IDs, caches, records usage_events(stage='digest').
	genResp, err := svc.GenerateDigest(ctx, GenerateDigestInput{Period: "daily", Date: "2026-12-26"})
	if err != nil {
		t.Fatalf("GenerateDigest: %v", err)
	}
	if llm.calls.Load() != 1 {
		t.Fatalf("LLM calls = %d, want 1", llm.calls.Load())
	}
	if len(seenIDs) != 2 || seenIDs[0] != "sess-1" || seenIDs[1] != "sess-2" {
		t.Fatalf("LLM saw session IDs = %v, want [sess-1 sess-2] (must skip dup, non-self, noise)", seenIDs)
	}
	if !genResp.Cached || genResp.FromCache || genResp.Stale || genResp.SessionCount != 2 {
		t.Fatalf("unexpected generated response: %+v", genResp)
	}
	if genResp.Digest == nil || len(genResp.Digest.MainConclusions) != 1 || len(genResp.Digest.MainConclusions[0].SessionIDs) != 1 || genResp.Digest.MainConclusions[0].SessionIDs[0] != "sess-1" {
		t.Fatalf("expected hallucinated session_id to be stripped, got %+v", genResp.Digest)
	}
	if len(genResp.Digest.TopSpeakers) != 2 {
		t.Fatalf("top_speakers len = %d, want 2", len(genResp.Digest.TopSpeakers))
	}

	// Verify usage_events recorded stage='digest'.
	byStage, err := store.AggregateUsageByStage(ctx, "", "")
	if err != nil {
		t.Fatalf("AggregateUsageByStage: %v", err)
	}
	foundDigestStage := false
	for _, row := range byStage {
		if row.Stage == db.UsageStageDigest && row.Calls == 1 && row.InputTokens == 1500 && row.OutputTokens == 350 {
			foundDigestStage = true
		}
	}
	if !foundDigestStage {
		t.Fatalf("expected usage_events row with stage=digest, got %+v", byStage)
	}

	// 3. Cache hit: GenerateDigest(force=false) and GetDigest must NOT call LLM again.
	hitResp, err := svc.GenerateDigest(ctx, GenerateDigestInput{Period: "daily", Date: "2026-12-26", Force: false})
	if err != nil {
		t.Fatalf("GenerateDigest cache hit: %v", err)
	}
	if llm.calls.Load() != 1 || !hitResp.FromCache || hitResp.Stale {
		t.Fatalf("expected cache hit without LLM call, calls=%d resp=%+v", llm.calls.Load(), hitResp)
	}

	getResp, err := svc.GetDigest(ctx, "daily", "2026-12-26")
	if err != nil {
		t.Fatalf("GetDigest: %v", err)
	}
	if !getResp.Cached || getResp.Stale || getResp.EligibleSessionCount != 2 {
		t.Fatalf("unexpected GetDigest cached fresh state: %+v", getResp)
	}

	// 4. Updating a source session flips stale=true.
	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE sessions SET summary = '修订后的摘要', updated_at = '2026-12-26T09:00:00Z' WHERE id = 'sess-1'
	`); err != nil {
		t.Fatalf("update session: %v", err)
	}
	staleResp, err := svc.GetDigest(ctx, "daily", "2026-12-26")
	if err != nil {
		t.Fatalf("GetDigest after update: %v", err)
	}
	if !staleResp.Cached || !staleResp.Stale {
		t.Fatalf("expected stale=true after source session update, got %+v", staleResp)
	}

	// 5. Weekly digest resolves ISO week 2026-W52 and caches independently.
	weekResp, err := svc.GenerateDigest(ctx, GenerateDigestInput{Period: "weekly", Date: "2026-12-26"})
	if err != nil {
		t.Fatalf("GenerateDigest weekly: %v", err)
	}
	if weekResp.PeriodKey != "2026-W52" || !weekResp.Cached || weekResp.Stale {
		t.Fatalf("unexpected weekly digest response: %+v", weekResp)
	}
	if llm.calls.Load() != 2 {
		t.Fatalf("expected 2 LLM calls after weekly generation, got %d", llm.calls.Load())
	}

	// 6. Budget circuit breaker blocks LLM call when daily cost limit is exceeded.
	if _, err := store.InsertUsageEvent(ctx, db.UsageEvent{
		CreatedAt:        db.FormatTimestamp(fixedNow.UTC()),
		Stage:            db.UsageStageSummarize,
		Provider:         "openai_compat",
		Model:            "gpt-4o",
		InputTokens:      10000,
		OutputTokens:     5000,
		Status:           db.UsageStatusOK,
		EstimatedCostUSD: 5.00,
	}); err != nil {
		t.Fatalf("seed spend: %v", err)
	}
	if _, err := svc.UpdateUsageBudget(ctx, UpdateUsageBudgetRequest{
		DailyCostLimitUSD: 1.00,
	}); err != nil {
		t.Fatalf("UpdateUsageBudget: %v", err)
	}

	callsBeforeBudget := llm.calls.Load()
	_, err = svc.GenerateDigest(ctx, GenerateDigestInput{Period: "daily", Date: "2026-12-26", Force: true})
	var coded *CodedError
	if !errors.As(err, &coded) || coded.Code != ErrCodeBudgetExceeded {
		t.Fatalf("expected budget_exceeded CodedError, got %v", err)
	}
	if llm.calls.Load() != callsBeforeBudget {
		t.Fatalf("LLM must not be invoked when budget is tripped (calls %d -> %d)", callsBeforeBudget, llm.calls.Load())
	}
}
