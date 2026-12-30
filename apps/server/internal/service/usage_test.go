package service

import (
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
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

func TestUsageCloudLocalSeparationUnpricedAndRecalculate(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	// Mock models.dev/api.json with ETag support + a reseller provider that sorts
	// earlier alphabetically to verify first-party "openai" takes precedence.
	var fetchHits atomic.Int32
	const mockETag = `"models-dev-v1"`
	const mockCatalogJSON = `{
		"aaa-reseller": {
			"models": {
				"openai/gpt-6.1-terra": {"cost": {"input": 99.0, "output": 99.0}}
			}
		},
		"openai": {
			"models": {
				"gpt-6.1-terra": {"cost": {"input": 1.0, "cache_read": 0.05, "output": 5.0}},
				"text-embedding-3-small": {"cost": {"input": 0.02}}
			}
		},
		"google": {
			"models": {
				"gemini-3-flash-preview": {"cost": {"input": 0.5, "cache_read": 0.05, "input_audio": 1.0, "output": 3.0}}
			}
		}
	}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetchHits.Add(1)
		if r.Header.Get("If-None-Match") == mockETag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", mockETag)
		_, _ = w.Write([]byte(mockCatalogJSON))
	}))
	defer ts.Close()

	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	svc, err := New(store, nil, WithModelsDevPricing(ts.URL, ts.Client()))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	svc.now = func() time.Time { return now }

	// Seed a legacy $0 gpt-6.1-terra event (not hardcoded in DefaultUsagePricingSettings),
	// a genuinely unpriced custom cloud model, and a slow local_infer call.
	if _, err := store.InsertUsageEvent(ctx, db.UsageEvent{
		CreatedAt:        db.FormatTimestamp(now),
		Stage:            db.UsageStageTextCorrect,
		Provider:         "openai_compat",
		Model:            "gpt-6.1-terra",
		InputTokens:      100_000,
		OutputTokens:     4_000,
		ReasoningTokens:  2_000,
		LatencyMs:        4_200,
		Status:           db.UsageStatusOK,
		EstimatedCostUSD: 0,
	}); err != nil {
		t.Fatalf("insert legacy gpt-6.1-terra event: %v", err)
	}
	svc.RecordUsageEvent(ctx, db.UsageEvent{
		Stage:        db.UsageStageSummarize,
		Provider:     "openai_compat",
		Model:        "my-private-gateway-llm",
		InputTokens:  50_000,
		OutputTokens: 2_000,
		LatencyMs:    3_000,
		Status:       db.UsageStatusOK,
	})
	svc.RecordUsageEvent(ctx, db.UsageEvent{
		Stage:           db.UsageStageASR,
		Provider:        "local_infer",
		Model:           "heard-local-infer",
		AudioDurationMs: 600_000,
		LatencyMs:       120_000,
		Status:          db.UsageStatusOK,
	})

	// Before models.dev sync: cloud/local separation works and gpt-6.1-terra is NOT hardcoded.
	repBefore, err := svc.GetOpsUsage(ctx, "7d")
	if err != nil {
		t.Fatalf("GetOpsUsage before sync: %v", err)
	}
	if repBefore.CloudKPI.Calls != 2 || repBefore.LocalKPI.Calls != 1 {
		t.Fatalf("expected cloud=2 local=1, got cloud=%+v local=%+v", repBefore.CloudKPI, repBefore.LocalKPI)
	}
	if repBefore.CloudKPI.AvgLatencyMs != 3600 {
		t.Fatalf("expected pure cloud avg latency 3600ms (unpolluted by 120s local_infer), got %d", repBefore.CloudKPI.AvgLatencyMs)
	}
	if repBefore.LocalKPI.AudioDurationMs != 600_000 || repBefore.LocalKPI.AvgLatencyMs != 120_000 {
		t.Fatalf("unexpected local KPI: %+v", repBefore.LocalKPI)
	}
	if len(repBefore.RecentCloudCalls) != 2 {
		t.Fatalf("expected 2 recent cloud calls (excluding local_infer), got %d", len(repBefore.RecentCloudCalls))
	}
	for _, ev := range repBefore.RecentCloudCalls {
		if ev.Provider == "local_infer" {
			t.Fatalf("local_infer leaked into RecentCloudCalls: %+v", ev)
		}
	}
	if len(repBefore.CloudSlowestCalls) != 2 {
		t.Fatalf("expected 2 cloud slowest calls, got %d", len(repBefore.CloudSlowestCalls))
	}
	if len(repBefore.ByModel) != 3 || repBefore.ByModel[2].Provider != "local_infer" {
		t.Fatalf("expected local_infer sorted after cloud models, got %+v", repBefore.ByModel)
	}
	if len(repBefore.UnpricedModels) != 2 {
		t.Fatalf("expected both gpt-6.1-terra and my-private-gateway-llm unpriced before models.dev sync, got %+v", repBefore.UnpricedModels)
	}
	if repBefore.Pricing.Catalog.Synced {
		t.Fatalf("expected catalog not synced yet")
	}

	// Sync live pricing from models.dev with recalculate_unpriced=true:
	// canonical "openai" wins ($1/1M in + $5/1M out => $0.10 + $0.03 = $0.13), NOT aaa-reseller ($99).
	syncRes, err := svc.SyncModelsDevPricing(ctx, true)
	if err != nil {
		t.Fatalf("SyncModelsDevPricing: %v", err)
	}
	if !syncRes.Catalog.Synced || syncRes.Catalog.ModelCount != 3 || syncRes.NotModified {
		t.Fatalf("unexpected first sync result: %+v", syncRes)
	}
	if syncRes.RecalculatedCount != 1 || math.Abs(syncRes.RecalculatedTotalUSD-0.13) > 1e-6 {
		t.Fatalf("expected gpt-6.1-terra backfilled to $0.13 via models.dev, got %+v", syncRes)
	}

	// Verify second sync hits ETag 304 Not Modified.
	syncRes2, err := svc.SyncModelsDevPricing(ctx, false)
	if err != nil {
		t.Fatalf("SyncModelsDevPricing (304): %v", err)
	}
	if !syncRes2.NotModified || syncRes2.Catalog.ModelCount != 3 || fetchHits.Load() != 2 {
		t.Fatalf("expected ETag 304 on second sync, got res=%+v hits=%d", syncRes2, fetchHits.Load())
	}

	// Verify alias/prefix matching in models.dev catalog (preview alias + dated snapshot).
	cache := svc.loadModelsDevCache(ctx)
	if cache == nil {
		t.Fatalf("expected non-nil models.dev cache")
	}
	if r, prov, ok := MatchModelsDevEntry(cache.Models, "google/gemini-3-flash"); !ok || prov != "google" || r.InputPer1MUSD != 0.5 || r.AudioInputPer1MUSD != 1.0 {
		t.Fatalf("expected preview alias match for google/gemini-3-flash, got rule=%+v prov=%q ok=%v", r, prov, ok)
	}
	if r, prov, ok := MatchModelsDevEntry(cache.Models, "gpt-6.1-terra-2026-08-01"); !ok || prov != "openai" || r.OutputPer1MUSD != 5.0 {
		t.Fatalf("expected prefix match for dated gpt-6.1-terra, got rule=%+v prov=%q ok=%v", r, prov, ok)
	}

	repSynced, err := svc.GetOpsUsage(ctx, "7d")
	if err != nil {
		t.Fatalf("GetOpsUsage after models.dev sync: %v", err)
	}
	if len(repSynced.UnpricedModels) != 1 || repSynced.UnpricedModels[0].Model != "my-private-gateway-llm" {
		t.Fatalf("expected only my-private-gateway-llm unpriced after models.dev sync, got %+v", repSynced.UnpricedModels)
	}
	var foundTerra bool
	for _, m := range repSynced.ByModel {
		if m.Model == "gpt-6.1-terra" {
			foundTerra = true
			if m.PricingStatus != "priced" || m.PricingSource != "models.dev" {
				t.Fatalf("expected gpt-6.1-terra pricing_source=models.dev, got %+v", m)
			}
		}
	}
	if !foundTerra {
		t.Fatalf("gpt-6.1-terra missing from ByModel: %+v", repSynced.ByModel)
	}

	// Custom user override takes precedence over models.dev, while preserving already-billed historical snapshot ($0.13)
	// and backfilling only previously $0 my-private-gateway-llm ($0.14).
	updatedView, err := svc.UpdateUsagePricing(ctx, UpdateUsagePricingRequest{
		USDToCNY:            7.20,
		DisplayCurrency:     "USD",
		RecalculateUnpriced: true,
		Models: []db.ModelPricingRule{
			{Provider: "openai_compat", Model: "gpt-6.1-terra", InputPer1MUSD: 9.0, OutputPer1MUSD: 25.0},
			{Provider: "openai_compat", Model: "my-private-gateway-llm", InputPer1MUSD: 2.0, OutputPer1MUSD: 20.0},
		},
	})
	if err != nil {
		t.Fatalf("UpdateUsagePricing(recalculate_unpriced): %v", err)
	}
	if updatedView.RecalculatedCount != 1 {
		t.Fatalf("expected RecalculatedCount=1 (only previously $0 custom model), got %d", updatedView.RecalculatedCount)
	}
	repAfter, err := svc.GetOpsUsage(ctx, "7d")
	if err != nil {
		t.Fatalf("GetOpsUsage after custom override: %v", err)
	}
	// $0.13 (preserved gpt-6.1-terra) + $0.10 (50k*$2) + $0.04 (2k*$20) = $0.27
	if math.Abs(repAfter.CloudKPI.RangeCostUSD-0.27) > 1e-6 {
		t.Fatalf("expected RangeCostUSD=$0.27 (immutability preserved for already-billed row), got %.6f", repAfter.CloudKPI.RangeCostUSD)
	}
	if len(repAfter.UnpricedModels) != 0 || repAfter.RecalculableZeroCost.Count != 0 {
		t.Fatalf("expected zero unpriced/recalculable after backfill, got unpriced=%+v recalc=%+v", repAfter.UnpricedModels, repAfter.RecalculableZeroCost)
	}
	for _, m := range repAfter.ByModel {
		if m.Model == "gpt-6.1-terra" && m.PricingSource != "custom" {
			t.Fatalf("expected custom override to take priority over models.dev, got %+v", m)
		}
	}

	// New call to gpt-6.1-terra now uses custom override ($9/1M in -> $0.90 for 100k in), not models.dev ($1/1M).
	svc.RecordUsageEvent(ctx, db.UsageEvent{
		Stage:       db.UsageStageSummarize,
		Provider:    "openai_compat",
		Model:       "gpt-6.1-terra",
		InputTokens: 100_000,
		Status:      db.UsageStatusOK,
	})
	repCustomCall, err := svc.GetOpsUsage(ctx, "7d")
	if err != nil {
		t.Fatalf("GetOpsUsage after custom call: %v", err)
	}
	if math.Abs(repCustomCall.CloudKPI.RangeCostUSD-1.17) > 1e-6 {
		t.Fatalf("expected new call billed at custom rate (+$0.90 => $1.17), got %.6f", repCustomCall.CloudKPI.RangeCostUSD)
	}
}
