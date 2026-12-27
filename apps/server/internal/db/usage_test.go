package db

import (
	"math"
	"path/filepath"
	"testing"
	"time"
)

func TestUsageEventsSchemaIndexesAndRetention(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	// Verify all three required indexes exist on usage_events.
	for _, idxName := range []string{
		"idx_usage_events_created_at",
		"idx_usage_events_stage_created_at",
		"idx_usage_events_session_id",
	} {
		var exists int
		if err := store.Reader().QueryRowContext(ctx, `
			SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = ?)
		`, idxName).Scan(&exists); err != nil {
			t.Fatalf("check index %s: %v", idxName, err)
		}
		if exists != 1 {
			t.Fatalf("expected index %s to exist", idxName)
		}
	}

	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	// Insert all supported stages including future #92 stages (relisten, digest) and nullable session/job IDs.
	for i, stage := range []string{
		UsageStageASR,
		UsageStageAudioRefine,
		UsageStageTextCorrect,
		UsageStageSummarize,
		UsageStageEmbedding,
		UsageStageRelisten,
		UsageStageDigest,
	} {
		ev, err := store.InsertUsageEvent(ctx, UsageEvent{
			CreatedAt:        FormatTimestamp(now.Add(-time.Duration(i) * time.Hour)),
			Stage:            stage,
			Provider:         "openai_compat",
			Model:            "gemini-2.5-flash",
			InputTokens:      100,
			OutputTokens:     50,
			LatencyMs:        250,
			Status:           UsageStatusOK,
			EstimatedCostUSD: 0.001,
		})
		if err != nil {
			t.Fatalf("InsertUsageEvent(%s): %v", stage, err)
		}
		if ev.ID == "" {
			t.Fatalf("expected generated ID for stage %s", stage)
		}
	}

	// Reject unknown stage.
	if _, err := store.InsertUsageEvent(ctx, UsageEvent{
		Stage:    "invalid_stage",
		Provider: "openai_compat",
		Status:   UsageStatusOK,
	}); err == nil {
		t.Fatal("expected invalid stage to fail")
	}

	// Insert an old event (> 180 days) and verify rolling cleanup removes only expired rows.
	if _, err := store.InsertUsageEvent(ctx, UsageEvent{
		CreatedAt:        FormatTimestamp(now.AddDate(0, 0, -181)),
		Stage:            UsageStageSummarize,
		Provider:         "openai_compat",
		Model:            "old-model",
		Status:           UsageStatusOK,
		EstimatedCostUSD: 0.5,
	}); err != nil {
		t.Fatalf("insert old usage event: %v", err)
	}

	pruned, err := store.PruneOldUsageEvents(ctx, 0, now)
	if err != nil {
		t.Fatalf("PruneOldUsageEvents: %v", err)
	}
	if pruned != 1 {
		t.Fatalf("expected 1 pruned event, got %d", pruned)
	}

	sum, err := store.SummarizeUsage(ctx, "", "")
	if err != nil {
		t.Fatalf("SummarizeUsage: %v", err)
	}
	if sum.Calls != 7 {
		t.Fatalf("expected 7 remaining events, got %d", sum.Calls)
	}
}

func TestUsageEventsAggregationsAndDailyPaidUsage(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	// 2026-12-28 00:30 CST == 2026-12-27 16:30 UTC (tests timezone day bucketing!)
	todayMorning := time.Date(2026, 12, 28, 0, 30, 0, 0, shanghai)
	yesterdayEvening := time.Date(2026, 12, 27, 23, 0, 0, 0, shanghai)

	seed := []UsageEvent{
		{
			CreatedAt:        FormatTimestamp(todayMorning),
			SessionID:        "sess-1",
			JobID:            "job-1",
			Stage:            UsageStageASR,
			Provider:         "seed_asr",
			Model:            "volc.seedasr.auc",
			AudioDurationMs:  1_800_000, // 30 min
			LatencyMs:        4200,
			Status:           UsageStatusOK,
			EstimatedCostUSD: 0.055556,
		},
		{
			CreatedAt:        FormatTimestamp(todayMorning.Add(5 * time.Minute)),
			SessionID:        "sess-1",
			Stage:            UsageStageASR,
			Provider:         "local_infer",
			Model:            "vibevoice-asr",
			AudioDurationMs:  3_600_000, // local should not count toward paid cloud ASR!
			LatencyMs:        15000,
			Status:           UsageStatusOK,
			EstimatedCostUSD: 0,
		},
		{
			CreatedAt:        FormatTimestamp(todayMorning.Add(10 * time.Minute)),
			SessionID:        "sess-1",
			Stage:            UsageStageAudioRefine,
			Provider:         "openai_compat",
			Model:            "gemini-2.5-flash",
			AudioDurationMs:  240_000,
			InputTokens:      800,
			AudioInputTokens: 3200,
			OutputTokens:     400,
			ReasoningTokens:  150,
			CachedTokens:     200,
			LatencyMs:        6500,
			Status:           UsageStatusOK,
			EstimatedCostUSD: 0.0048,
		},
		{
			CreatedAt:        FormatTimestamp(todayMorning.Add(12 * time.Minute)),
			SessionID:        "sess-1",
			Stage:            UsageStageSummarize,
			Provider:         "openai_compat",
			Model:            "gemini-2.5-flash",
			LatencyMs:        9000,
			Status:           UsageStatusRateLimited,
			ErrorCode:        "http_429",
			EstimatedCostUSD: 0,
		},
		{
			CreatedAt:        FormatTimestamp(yesterdayEvening),
			SessionID:        "sess-0",
			Stage:            UsageStageEmbedding,
			Provider:         "openai_compat",
			Model:            "text-embedding-3-small",
			InputTokens:      5000,
			LatencyMs:        300,
			Status:           UsageStatusOK,
			EstimatedCostUSD: 0.0001,
		},
	}
	for _, ev := range seed {
		if _, err := store.InsertUsageEvent(ctx, ev); err != nil {
			t.Fatalf("InsertUsageEvent: %v", err)
		}
	}

	// Daily paid usage for 2026-12-28 in Asia/Shanghai should include todayMorning events
	// and exclude yesterdayEvening and local_infer.
	dayStart := time.Date(2026, 12, 28, 0, 0, 0, 0, shanghai)
	dayEnd := dayStart.AddDate(0, 0, 1)
	dailyPaid, err := store.GetDailyPaidUsage(ctx, dayStart, dayEnd)
	if err != nil {
		t.Fatalf("GetDailyPaidUsage: %v", err)
	}
	if dailyPaid.CloudASRMs != 1_800_000 {
		t.Fatalf("expected CloudASRMs=1800000, got %d", dailyPaid.CloudASRMs)
	}
	wantCost := 0.055556 + 0.0048
	if math.Abs(dailyPaid.EstimatedCostUSD-wantCost) > 1e-9 {
		t.Fatalf("expected EstimatedCostUSD=%.6f, got %.6f", wantCost, dailyPaid.EstimatedCostUSD)
	}

	// Stage breakdown
	stages, err := store.AggregateUsageByStage(ctx, "", "")
	if err != nil {
		t.Fatalf("AggregateUsageByStage: %v", err)
	}
	if len(stages) != 4 {
		t.Fatalf("expected 4 stages, got %d", len(stages))
	}

	// Model breakdown
	models, err := store.AggregateUsageByModel(ctx, "", "")
	if err != nil {
		t.Fatalf("AggregateUsageByModel: %v", err)
	}
	if len(models) != 4 {
		t.Fatalf("expected 4 models, got %d", len(models))
	}

	// Daily trend in Asia/Shanghai should have 2 local days: 2026-12-27 and 2026-12-28.
	daily, err := store.AggregateUsageDaily(ctx, "", "", shanghai)
	if err != nil {
		t.Fatalf("AggregateUsageDaily: %v", err)
	}
	if len(daily) != 2 || daily[0].Date != "2026-12-27" || daily[1].Date != "2026-12-28" {
		t.Fatalf("unexpected daily buckets: %+v", daily)
	}
	if daily[1].Calls != 4 || daily[1].ErrorCalls != 1 {
		t.Fatalf("unexpected 2026-12-28 counts: %+v", daily[1])
	}

	// Failures & slowest
	failures, err := store.ListRecentUsageFailures(ctx, "", "", 10)
	if err != nil {
		t.Fatalf("ListRecentUsageFailures: %v", err)
	}
	if len(failures) != 1 || failures[0].Status != UsageStatusRateLimited || failures[0].ErrorCode != "http_429" {
		t.Fatalf("unexpected failures: %+v", failures)
	}

	slowest, err := store.ListSlowestUsageEvents(ctx, "", "", 2)
	if err != nil {
		t.Fatalf("ListSlowestUsageEvents: %v", err)
	}
	if len(slowest) != 2 || slowest[0].LatencyMs != 15000 || slowest[1].LatencyMs != 9000 {
		t.Fatalf("unexpected slowest: %+v", slowest)
	}
}

func TestUsageRuntimeSettingsPersistence(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	_, _, ok, err := store.GetUsagePricingSettings(ctx)
	if err != nil || ok {
		t.Fatalf("expected no pricing row initially, ok=%v err=%v", ok, err)
	}

	now := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
	pricing := UsagePricingSettings{
		USDToCNY:        7.25,
		DisplayCurrency: "USD",
		Models: []ModelPricingRule{
			{Provider: "seed_asr", Model: "*", AudioPerHourUSD: 0.12},
		},
	}
	if _, err := store.SaveUsagePricingSettings(ctx, pricing, now); err != nil {
		t.Fatalf("SaveUsagePricingSettings: %v", err)
	}
	loadedP, updatedAt, ok, err := store.GetUsagePricingSettings(ctx)
	if err != nil || !ok || updatedAt == "" {
		t.Fatalf("GetUsagePricingSettings: ok=%v updatedAt=%q err=%v", ok, updatedAt, err)
	}
	if loadedP.USDToCNY != 7.25 || loadedP.DisplayCurrency != "USD" || len(loadedP.Models) != 1 {
		t.Fatalf("unexpected pricing loaded: %+v", loadedP)
	}

	budget := UsageBudgetSettings{
		DailyCostLimitUSD:    2.5,
		DailyCloudASRMinutes: 120,
		OverrideDate:         "2026-12-28",
	}
	if _, err := store.SaveUsageBudgetSettings(ctx, budget, now); err != nil {
		t.Fatalf("SaveUsageBudgetSettings: %v", err)
	}
	loadedB, _, ok, err := store.GetUsageBudgetSettings(ctx)
	if err != nil || !ok {
		t.Fatalf("GetUsageBudgetSettings: ok=%v err=%v", ok, err)
	}
	if loadedB != budget {
		t.Fatalf("unexpected budget loaded: got %+v want %+v", loadedB, budget)
	}
}
