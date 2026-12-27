package service

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

func TestUsagePricingSnapshotImmutability(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	svc, err := New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	svc.now = func() time.Time { return now }

	// Record a 1-hour Seed-ASR call at default pricing (¥0.80/h @ 7.20 -> $0.111111).
	svc.RecordUsageEvent(ctx, db.UsageEvent{
		SessionID:       "sess-1",
		Stage:           db.UsageStageASR,
		Provider:        "seed_asr",
		Model:           "volc.seedasr.auc",
		AudioDurationMs: 3_600_000,
		LatencyMs:       5000,
		Status:          db.UsageStatusOK,
	})

	rep1, err := svc.GetOpsUsage(ctx, "today")
	if err != nil {
		t.Fatalf("GetOpsUsage before price edit: %v", err)
	}
	wantInitial := round6(0.80 / DefaultUSDToCNY)
	if math.Abs(rep1.KPI.TodayCostUSD-wantInitial) > 1e-6 {
		t.Fatalf("expected initial Seed-ASR cost %.6f, got %.6f", wantInitial, rep1.KPI.TodayCostUSD)
	}

	// Update Seed-ASR price to 10x ($1.11/h).
	if _, err := svc.UpdateUsagePricing(ctx, UpdateUsagePricingRequest{
		USDToCNY:        7.20,
		DisplayCurrency: "CNY",
		Models: []db.ModelPricingRule{
			{Provider: "seed_asr", Model: "*", AudioPerHourUSD: 1.11},
		},
	}); err != nil {
		t.Fatalf("UpdateUsagePricing: %v", err)
	}

	// Historical call cost MUST remain unchanged (frozen snapshot).
	rep2, err := svc.GetOpsUsage(ctx, "today")
	if err != nil {
		t.Fatalf("GetOpsUsage after price edit: %v", err)
	}
	if math.Abs(rep2.KPI.TodayCostUSD-wantInitial) > 1e-6 {
		t.Fatalf("historical cost mutated after price change: got %.6f want %.6f", rep2.KPI.TodayCostUSD, wantInitial)
	}

	// New call after price edit uses the new price ($1.11/h).
	svc.RecordUsageEvent(ctx, db.UsageEvent{
		SessionID:       "sess-2",
		Stage:           db.UsageStageASR,
		Provider:        "seed_asr",
		Model:           "volc.seedasr.auc",
		AudioDurationMs: 3_600_000,
		LatencyMs:       4500,
		Status:          db.UsageStatusOK,
	})
	rep3, err := svc.GetOpsUsage(ctx, "today")
	if err != nil {
		t.Fatalf("GetOpsUsage after second call: %v", err)
	}
	wantTotal := wantInitial + 1.11
	if math.Abs(rep3.KPI.TodayCostUSD-wantTotal) > 1e-6 {
		t.Fatalf("expected combined cost %.6f, got %.6f", wantTotal, rep3.KPI.TodayCostUSD)
	}
}

func TestUsageBudgetCircuitBreakerAndLocalInferBypass(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	curNow := time.Date(2026, 12, 28, 22, 0, 0, 0, shanghai)
	svc, err := New(store, nil, WithLocation(shanghai))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	svc.now = func() time.Time { return curNow }

	// Configure soft limits: $0.10/day cost, 30 min/day cloud ASR.
	if _, err := svc.UpdateUsageBudget(ctx, UpdateUsageBudgetRequest{
		DailyCostLimitUSD:    0.10,
		DailyCloudASRMinutes: 30,
	}); err != nil {
		t.Fatalf("UpdateUsageBudget: %v", err)
	}

	// Initially allowed.
	if dec := svc.CheckPaidCloudBudget(ctx, db.UsageStageASR, "seed_asr"); dec.Blocked {
		t.Fatalf("expected budget open initially, got %+v", dec)
	}

	// Record 35 min of Seed-ASR (exceeds 30 min cloud ASR cap, cost ~$0.0648 < $0.10).
	svc.RecordUsageEvent(ctx, db.UsageEvent{
		Stage:           db.UsageStageASR,
		Provider:        "seed_asr",
		Model:           "volc.seedasr.auc",
		AudioDurationMs: 35 * 60 * 1000,
		Status:          db.UsageStatusOK,
	})

	// Cloud ASR is blocked, local_infer is NEVER blocked, non-ASR LLM still under $0.10.
	if dec := svc.CheckPaidCloudBudget(ctx, db.UsageStageASR, "seed_asr"); !dec.Blocked || dec.Reason != "daily_cloud_asr_limit" {
		t.Fatalf("expected cloud ASR blocked by daily_cloud_asr_limit, got %+v", dec)
	}
	if dec := svc.CheckPaidCloudBudget(ctx, db.UsageStageASR, "local_infer"); dec.Blocked {
		t.Fatalf("expected local_infer never blocked, got %+v", dec)
	}
	if dec := svc.CheckPaidCloudBudget(ctx, db.UsageStageSummarize, "openai_compat"); dec.Blocked {
		t.Fatalf("expected summarize still allowed under cost cap, got %+v", dec)
	}

	// Add paid LLM spend pushing total cost over $0.10 -> blocks all paid stages (#92 relisten/digest too).
	svc.RecordUsageEvent(ctx, db.UsageEvent{
		Stage:            db.UsageStageDigest,
		Provider:         "openai_compat",
		Model:            "gemini-2.5-flash",
		InputTokens:      100_000,
		OutputTokens:     20_000,
		Status:           db.UsageStatusOK,
		EstimatedCostUSD: 0.08,
	})
	if dec := svc.CheckPaidCloudBudget(ctx, db.UsageStageRelisten, "openai_compat"); !dec.Blocked || dec.Reason != "daily_cost_limit" {
		t.Fatalf("expected relisten blocked by daily_cost_limit, got %+v", dec)
	}
	if dec := svc.CheckPaidCloudBudget(ctx, db.UsageStageASR, "local_infer"); dec.Blocked {
		t.Fatalf("expected local_infer never blocked even when cost cap hit, got %+v", dec)
	}

	// Manual resume overrides today.
	resumed, err := svc.ResumeUsageBudgetToday(ctx)
	if err != nil {
		t.Fatalf("ResumeUsageBudgetToday: %v", err)
	}
	if resumed.Tripped || !resumed.OverrideActive {
		t.Fatalf("expected override active and not tripped, got %+v", resumed)
	}
	if dec := svc.CheckPaidCloudBudget(ctx, db.UsageStageASR, "seed_asr"); dec.Blocked {
		t.Fatalf("expected budget open after today override, got %+v", dec)
	}

	// Advance clock across local midnight (2026-12-29 00:05 CST): override expires, fresh day spend is 0.
	curNow = time.Date(2026, 12, 29, 0, 5, 0, 0, shanghai)
	nextDayStatus, err := svc.GetUsageBudgetStatus(ctx)
	if err != nil {
		t.Fatalf("GetUsageBudgetStatus next day: %v", err)
	}
	if nextDayStatus.Tripped || nextDayStatus.OverrideActive || nextDayStatus.TodayPaidCostUSD != 0 {
		t.Fatalf("expected clean next-day reset, got %+v", nextDayStatus)
	}
}

func TestRecordUsageEventFailureDoesNotBlock(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	svc, err := New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	// Close DB to force SQLite write failure.
	_ = store.Close()

	// Must not panic or block.
	svc.RecordUsageEvent(ctx, db.UsageEvent{
		Stage:        db.UsageStageSummarize,
		Provider:     "openai_compat",
		Model:        "gpt-4o-mini",
		InputTokens:  500,
		OutputTokens: 100,
		Status:       db.UsageStatusOK,
	})
}

func TestFailedEventsWithConsumedTokensRecordCostWhileRejectedASRStaysZero(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 28, 11, 0, 0, 0, time.UTC)
	svc, err := New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	svc.now = func() time.Time { return now }

	// Partial embedding failure: batch 1 consumed 42,000 tokens before batch 2 hit 429.
	svc.RecordUsageEvent(ctx, db.UsageEvent{
		Stage:       db.UsageStageEmbedding,
		Provider:    "openai_compat",
		Model:       "text-embedding-3-small",
		InputTokens: 42_000,
		Status:      db.UsageStatusRateLimited,
		ErrorCode:   "http_429",
	})
	// LLM HTTP 200 business-validation failure with real consumed tokens.
	svc.RecordUsageEvent(ctx, db.UsageEvent{
		Stage:        db.UsageStageSummarize,
		Provider:     "openai_compat",
		Model:        "gemini-2.5-flash",
		InputTokens:  500_000,
		OutputTokens: 100_000,
		Status:       db.UsageStatusError,
		ErrorCode:    "provider_error",
	})
	// Rejected cloud ASR (429 before billing): audio_duration_ms is diagnostic only -> cost MUST be 0.
	svc.RecordUsageEvent(ctx, db.UsageEvent{
		Stage:           db.UsageStageASR,
		Provider:        "seed_asr",
		Model:           "volc.seedasr.auc",
		AudioDurationMs: 1_800_000,
		Status:          db.UsageStatusRateLimited,
		ErrorCode:       "http_429",
	})

	rep, err := svc.GetOpsUsage(ctx, "today")
	if err != nil {
		t.Fatalf("GetOpsUsage: %v", err)
	}
	// text-embedding-3-small: 42k/1M * 0.02 = 0.00084
	// gemini-2.5-flash: 500k/1M * 0.30 + 100k/1M * 2.50 = 0.15 + 0.25 = 0.40
	// seed_asr failed: 0
	wantCost := 0.00084 + 0.40
	if math.Abs(rep.KPI.TodayCostUSD-wantCost) > 1e-6 {
		t.Fatalf("expected TodayCostUSD=%.6f, got %.6f", wantCost, rep.KPI.TodayCostUSD)
	}
	if rep.KPI.ErrorCalls != 3 || rep.KPI.CloudASRMs != 0 {
		t.Fatalf("unexpected error/cloudASR counts: %+v", rep.KPI)
	}
}

func TestUpdateUsageBudgetWakesDeferredJobsWhenOneLimitRelaxed(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	svc, err := New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	svc.now = func() time.Time { return now }

	// Set both limits tight and exceed both first.
	if _, err := svc.UpdateUsageBudget(ctx, UpdateUsageBudgetRequest{
		DailyCostLimitUSD:    0.10,
		DailyCloudASRMinutes: 30,
	}); err != nil {
		t.Fatalf("UpdateUsageBudget initial: %v", err)
	}
	svc.RecordUsageEvent(ctx, db.UsageEvent{
		Stage:            db.UsageStageASR,
		Provider:         "seed_asr",
		Model:            "volc.seedasr.auc",
		AudioDurationMs:  45 * 60 * 1000, // 45 min > 30 min cap
		Status:           db.UsageStatusOK,
		EstimatedCostUSD: 0.15, // > $0.10 cap
	})

	// Seed a session + audio asset + deferred rerun_summarize job with future lease_until.
	nowStr := db.FormatTimestamp(now)
	futureLease := db.FormatTimestamp(now.Add(12 * time.Hour))
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s1', 'test', 'manual_import', ?, ?, 60000, 'done', ?, ?);
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('a1', 's1', 'primary', 'manual_import', 'mono_mixed', ?, ?, 60000, 'sha-1', 100, 'archive/a1.ogg', '{}', ?);
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, defer_count, lease_until, last_error, created_at, updated_at)
		VALUES ('j1', 's1', 'a1', 'rerun_summarize', 'queued', 'queued', 0, 3, 1, ?, 'daily_cost_limit', ?, ?);
	`, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, futureLease, nowStr, nowStr); err != nil {
		t.Fatalf("seed deferred job: %v", err)
	}

	// Raise ONLY DailyCostLimitUSD to $1.00 while DailyCloudASRMinutes remains 30 (still exceeded!).
	st, err := svc.UpdateUsageBudget(ctx, UpdateUsageBudgetRequest{
		DailyCostLimitUSD:    1.00,
		DailyCloudASRMinutes: 30,
	})
	if err != nil {
		t.Fatalf("UpdateUsageBudget raise cost: %v", err)
	}
	if !st.Tripped || st.TripReason != "daily_cloud_asr_limit" {
		t.Fatalf("expected global status still tripped by ASR minutes, got %+v", st)
	}
	if st.WokenJobs != 1 {
		t.Fatalf("expected deferred summarize job to be woken even though ASR limit stays tripped, got woken=%d", st.WokenJobs)
	}
	if dec := svc.CheckPaidCloudBudget(ctx, db.UsageStageSummarize, "openai_compat"); dec.Blocked {
		t.Fatalf("expected summarize unblocked after raising cost limit, got %+v", dec)
	}
	job, err := store.GetJob(ctx, "j1")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.LeaseUntil != "" {
		t.Fatalf("expected deferred job lease_until cleared, got %q", job.LeaseUntil)
	}
}
