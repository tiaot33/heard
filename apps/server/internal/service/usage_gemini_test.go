package service

import (
	"math"
	"path/filepath"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

func TestGeminiUsageOfflineFallbackAndModelsDevPricing(t *testing.T) {
	// 1. Offline fallback (no models.dev catalog synced yet) MUST price Provider: "gemini" accurately!
	settings := DefaultUsagePricingSettings()
	ev := db.UsageEvent{
		Stage:            db.UsageStageAudioRefine,
		Provider:         "gemini",
		Model:            "gemini-2.5-flash",
		Status:           db.UsageStatusOK,
		InputTokens:      1_000_000, // 700k uncached @ $0.30 + 300k cached @ $0.075 = $0.2325
		CachedTokens:     300_000,
		AudioInputTokens: 1_000_000, // $1.00
		OutputTokens:     500_000,   // $1.25
		ReasoningTokens:  500_000,   // $1.25
	}
	gotUSD := EstimateUsageEventCostUSD(settings, ev)
	wantUSD := (0.7 * 0.30) + (0.3 * 0.075) + 1.00 + (0.5 * 2.50) + (0.5 * 2.50)
	if math.Abs(gotUSD-wantUSD) > 1e-6 {
		t.Fatalf("offline fallback Gemini 2.5 Flash cost = %.6f, want %.6f", gotUSD, wantUSD)
	}

	evPro := db.UsageEvent{
		Stage:        db.UsageStageSummarize,
		Provider:     "gemini",
		Model:        "gemini-2.5-pro-preview",
		Status:       db.UsageStatusOK,
		InputTokens:  1_000_000,
		OutputTokens: 1_000_000,
	}
	if cost := EstimateUsageEventCostUSD(settings, evPro); math.Abs(cost-11.25) > 1e-6 {
		t.Fatalf("offline fallback Gemini 2.5 Pro cost = %.6f, want 11.25", cost)
	}

	// 2. models.dev MatchModelsDevEntry returns provider-agnostic rule (Provider == "")
	//    and UsageReport.UnpricedModels SuggestedRule preserves the actual event provider ("gemini").
	catalog := map[string]db.ModelsDevPriceEntry{
		"gemini-2.5-flash": {
			Provider:   "google",
			Input:      0.30,
			CacheRead:  0.075,
			InputAudio: 1.00,
			Output:     2.50,
		},
	}
	rule, upstreamProv, ok := MatchModelsDevEntry(catalog, "gemini-2.5-flash")
	if !ok || upstreamProv != "google" || rule.Provider != "" {
		t.Fatalf("MatchModelsDevEntry = (rule=%+v, prov=%q, ok=%v), want rule.Provider==\"\"", rule, upstreamProv, ok)
	}

	// Verify UsageReport with a zero-rate custom override marks unpriced and carries Provider: "gemini" on SuggestedRule.
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "usage-gemini.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	svc, err := New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	if err := store.SaveModelsDevPricingCache(ctx, db.ModelsDevPricingCache{
		SourceURL:  "https://models.dev/api.json",
		SyncedAt:   "2026-12-31T00:00:00Z",
		ModelCount: len(catalog),
		Models:     catalog,
	}, svc.now()); err != nil {
		t.Fatalf("SaveModelsDevPricingCache: %v", err)
	}
	// Save a custom zero-rate rule for gemini/gemini-2.5-flash so it surfaces as unpriced in report while matching catalog.
	if _, err := svc.UpdateUsagePricing(ctx, UpdateUsagePricingRequest{
		USDToCNY:        DefaultUSDToCNY,
		DisplayCurrency: "CNY",
		Models: []db.ModelPricingRule{
			{Provider: "gemini", Model: "gemini-2.5-flash"},
		},
	}); err != nil {
		t.Fatalf("UpdateUsagePricing: %v", err)
	}
	svc.RecordUsageEvent(ctx, db.UsageEvent{
		Stage:       db.UsageStageSummarize,
		Provider:    "gemini",
		Model:       "gemini-2.5-flash",
		Status:      db.UsageStatusOK,
		InputTokens: 1000,
	})
	report, err := svc.GetOpsUsage(ctx, "7d")
	if err != nil {
		t.Fatalf("GetOpsUsage: %v", err)
	}
	if len(report.UnpricedModels) != 1 || report.UnpricedModels[0].SuggestedRule == nil {
		t.Fatalf("expected 1 unpriced model with SuggestedRule, got %+v", report.UnpricedModels)
	}
	if report.UnpricedModels[0].SuggestedRule.Provider != "gemini" {
		t.Fatalf("SuggestedRule.Provider = %q, want gemini", report.UnpricedModels[0].SuggestedRule.Provider)
	}
}
