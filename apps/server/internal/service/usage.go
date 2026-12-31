package service

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

const (
	DefaultUSDToCNY          = 7.20
	DefaultDisplayCurrency   = "CNY"
	maxUsageIssueRows        = 15
	maxRecentCloudUsageRows  = 25
	maxPricingModelRules     = 100
)

func round6(v float64) float64 {
	return math.Round(v*1e6) / 1e6
}

// DefaultUsagePricingSettings returns built-in non-LLM defaults (per-hour ASR
// providers not covered by models.dev plus zero-cost local_infer). Cloud LLM and
// embedding model prices are resolved dynamically from the synced models.dev
// catalog unless explicitly overridden in Models here.
func DefaultUsagePricingSettings() db.UsagePricingSettings {
	return db.UsagePricingSettings{
		USDToCNY:        DefaultUSDToCNY,
		DisplayCurrency: DefaultDisplayCurrency,
		Models: []db.ModelPricingRule{
			{
				Provider:        "seed_asr",
				Model:           "*",
				DisplayName:     "Seed-ASR 2.0 (火山引擎 ¥0.80/h)",
				AudioPerHourUSD: round6(0.80 / DefaultUSDToCNY),
			},
			{
				Provider:    "local_infer",
				Model:       "*",
				DisplayName: "本地推理 (local-infer)",
				Free:        true,
			},
			{
				Provider:        "deepgram",
				Model:           "nova-3",
				DisplayName:     "Deepgram Nova-3",
				AudioPerHourUSD: 0.258,
			},
			{
				Provider:        "openai_compat",
				Model:           "whisper-1",
				DisplayName:     "OpenAI Whisper-1",
				AudioPerHourUSD: 0.36,
			},
			{
				Provider:           "openai_compat",
				Model:              "gpt-4o-transcribe",
				DisplayName:        "OpenAI gpt-4o-transcribe",
				InputPer1MUSD:      2.50,
				AudioInputPer1MUSD: 6.00,
				OutputPer1MUSD:     10.00,
				AudioPerHourUSD:    0.36,
			},
		},
	}
}

// offlineFallbackPricingRules provides a tiny deterministic fallback ONLY when
// the live models.dev catalog has never been synced yet (e.g. air-gapped VPS or
// offline unit tests). Once models.dev has synced at least once, live catalog
// pricing replaces this fallback completely.
var offlineFallbackPricingRules = []db.ModelPricingRule{
	{
		Provider:            "",
		Model:               "gemini-2.5-flash",
		DisplayName:         "Gemini 2.5 Flash",
		InputPer1MUSD:       0.30,
		CachedInputPer1MUSD: 0.075,
		AudioInputPer1MUSD:  1.00,
		OutputPer1MUSD:      2.50,
	},
	{
		Provider:            "",
		Model:               "gemini-2.5-pro",
		DisplayName:         "Gemini 2.5 Pro",
		InputPer1MUSD:       1.25,
		CachedInputPer1MUSD: 0.3125,
		AudioInputPer1MUSD:  1.25,
		OutputPer1MUSD:      10.00,
	},
	{
		Provider:            "openai_compat",
		Model:               "gpt-4o-mini",
		DisplayName:         "GPT-4o mini",
		InputPer1MUSD:       0.15,
		CachedInputPer1MUSD: 0.075,
		AudioInputPer1MUSD:  10.00,
		OutputPer1MUSD:      0.60,
	},
	{
		Provider:            "openai_compat",
		Model:               "gpt-4o",
		DisplayName:         "GPT-4o",
		InputPer1MUSD:       2.50,
		CachedInputPer1MUSD: 1.25,
		AudioInputPer1MUSD:  40.00,
		OutputPer1MUSD:      10.00,
	},
	{
		Provider:      "openai_compat",
		Model:         "text-embedding-3-small",
		DisplayName:   "text-embedding-3-small",
		InputPer1MUSD: 0.02,
	},
	{
		Provider:      "openai_compat",
		Model:         "text-embedding-3-large",
		DisplayName:   "text-embedding-3-large",
		InputPer1MUSD: 0.13,
	},
}

func normalizeModelTail(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndexByte(m, '/'); idx >= 0 {
		return m[idx+1:]
	}
	return m
}

// MatchPricingRule resolves the best matching pricing rule for (provider, model).
// Priority: local_infer (always free) > exact (provider, model) > exact model >
// longest model prefix > provider wildcard ("*" or empty model).
func MatchPricingRule(rules []db.ModelPricingRule, providerName, modelName string) (db.ModelPricingRule, bool) {
	prov := strings.ToLower(strings.TrimSpace(providerName))
	if prov == "local_infer" {
		return db.ModelPricingRule{Provider: "local_infer", Model: "*", Free: true}, true
	}
	mod := strings.ToLower(strings.TrimSpace(modelName))
	modTail := normalizeModelTail(modelName)

	var (
		exactModelMatch *db.ModelPricingRule
		prefixMatch     *db.ModelPricingRule
		prefixLen       int
		providerMatch   *db.ModelPricingRule
	)

	for i := range rules {
		r := rules[i]
		rp := strings.ToLower(strings.TrimSpace(r.Provider))
		rm := strings.ToLower(strings.TrimSpace(r.Model))
		rmTail := normalizeModelTail(r.Model)

		if rp != "" && prov != "" && rp != prov {
			continue
		}

		if rm == "" || rm == "*" {
			if rp != "" && rp == prov && providerMatch == nil {
				cp := r
				providerMatch = &cp
			}
			continue
		}

		if mod != "" && (rm == mod || rmTail == modTail) {
			if rp != "" && rp == prov {
				return r, true
			}
			if exactModelMatch == nil {
				cp := r
				exactModelMatch = &cp
			}
			continue
		}

		if modTail != "" && len(rmTail) > prefixLen {
			if strings.HasPrefix(modTail, rmTail+"-") ||
				strings.HasPrefix(modTail, rmTail+".") ||
				strings.HasPrefix(modTail, rmTail+":") {
				cp := r
				prefixMatch = &cp
				prefixLen = len(rmTail)
			}
		}
	}

	if exactModelMatch != nil {
		return *exactModelMatch, true
	}
	if prefixMatch != nil {
		return *prefixMatch, true
	}
	if providerMatch != nil {
		return *providerMatch, true
	}
	return db.ModelPricingRule{}, false
}

func resolvePricingRuleWithCatalog(
	customRules []db.ModelPricingRule,
	catalog map[string]db.ModelsDevPriceEntry,
	providerName, modelName string,
) (rule db.ModelPricingRule, source string, ok bool) {
	if strings.EqualFold(strings.TrimSpace(providerName), "local_infer") {
		return db.ModelPricingRule{Provider: "local_infer", Model: "*", Free: true}, "local", true
	}
	if r, matched := MatchPricingRule(customRules, providerName, modelName); matched {
		if r.Free {
			return r, "custom", true
		}
		return r, "custom", true
	}
	if len(catalog) > 0 {
		if r, _, matched := MatchModelsDevEntry(catalog, modelName); matched {
			return r, "models.dev", true
		}
		return db.ModelPricingRule{}, "", false
	}
	if r, matched := MatchPricingRule(offlineFallbackPricingRules, providerName, modelName); matched {
		return r, "fallback", true
	}
	return db.ModelPricingRule{}, "", false
}

// EstimateUsageEventCostUSD calculates the point-in-time USD cost snapshot for a
// usage event using the provided pricing settings (plus offline fallback rules).
func EstimateUsageEventCostUSD(settings db.UsagePricingSettings, ev db.UsageEvent) float64 {
	return EstimateUsageEventCostUSDWithCatalog(settings, nil, ev)
}

// EstimateUsageEventCostUSDWithCatalog calculates the USD cost snapshot for a
// usage event, checking custom/ASR rules first and then the synced models.dev
// catalog. Local inference always estimates to $0. Non-ok events still account
// for any real upstream tokens already consumed, while duration-billed audio is
// only charged on status="ok" so rejected 429/5xx ASR attempts remain $0.
func EstimateUsageEventCostUSDWithCatalog(
	settings db.UsagePricingSettings,
	catalog map[string]db.ModelsDevPriceEntry,
	ev db.UsageEvent,
) float64 {
	if strings.EqualFold(strings.TrimSpace(ev.Provider), "local_infer") {
		return 0
	}
	rule, _, ok := resolvePricingRuleWithCatalog(settings.Models, catalog, ev.Provider, ev.Model)
	if !ok || rule.Free {
		return 0
	}

	isOK := db.NormalizeUsageStatus(ev.Status) == db.UsageStatusOK
	hasTokenUsage := ev.InputTokens > 0 || ev.AudioInputTokens > 0 || ev.OutputTokens > 0 || ev.ReasoningTokens > 0
	hasTokenPricing := rule.InputPer1MUSD > 0 || rule.AudioInputPer1MUSD > 0 || rule.OutputPer1MUSD > 0 || rule.ReasoningPer1MUSD > 0 || rule.CachedInputPer1MUSD > 0

	var cost float64
	if hasTokenUsage && hasTokenPricing {
		cost = computeTokenCostUSD(rule, ev)
	} else if isOK && rule.AudioPerHourUSD > 0 && ev.AudioDurationMs > 0 {
		cost = (float64(ev.AudioDurationMs) / 3_600_000.0) * rule.AudioPerHourUSD
	}
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
		return 0
	}
	return cost
}

func computeTokenCostUSD(rule db.ModelPricingRule, ev db.UsageEvent) float64 {
	cached := min(max(int64(0), ev.InputTokens), max(int64(0), ev.CachedTokens))
	uncached := max(int64(0), ev.InputTokens-cached)
	cachedRate := rule.CachedInputPer1MUSD
	if cachedRate <= 0 {
		cachedRate = rule.InputPer1MUSD
	}
	audioRate := rule.AudioInputPer1MUSD
	if audioRate <= 0 {
		audioRate = rule.InputPer1MUSD
	}
	reasoningRate := rule.ReasoningPer1MUSD
	if reasoningRate <= 0 {
		reasoningRate = rule.OutputPer1MUSD
	}
	return (float64(uncached)/1e6)*rule.InputPer1MUSD +
		(float64(cached)/1e6)*cachedRate +
		(float64(max(int64(0), ev.AudioInputTokens))/1e6)*audioRate +
		(float64(max(int64(0), ev.OutputTokens))/1e6)*rule.OutputPer1MUSD +
		(float64(max(int64(0), ev.ReasoningTokens))/1e6)*reasoningRate
}

func (s *Service) effectiveUsagePricing(ctx context.Context) (db.UsagePricingSettings, string, error) {
	saved, updatedAt, ok, err := s.store.GetUsagePricingSettings(ctx)
	if err != nil {
		return DefaultUsagePricingSettings(), "", err
	}
	if !ok {
		return DefaultUsagePricingSettings(), "", nil
	}
	if saved.USDToCNY <= 0 || math.IsNaN(saved.USDToCNY) || math.IsInf(saved.USDToCNY, 0) {
		saved.USDToCNY = DefaultUSDToCNY
	}
	cur := strings.ToUpper(strings.TrimSpace(saved.DisplayCurrency))
	if cur != "USD" && cur != "CNY" {
		cur = DefaultDisplayCurrency
	}
	saved.DisplayCurrency = cur
	if saved.Models == nil {
		saved.Models = []db.ModelPricingRule{}
	}
	return saved, updatedAt, nil
}

func (s *Service) effectiveUsageBudget(ctx context.Context) (db.UsageBudgetSettings, string, error) {
	saved, updatedAt, ok, err := s.store.GetUsageBudgetSettings(ctx)
	if err != nil {
		return db.UsageBudgetSettings{}, "", err
	}
	if !ok {
		return db.UsageBudgetSettings{}, "", nil
	}
	if math.IsNaN(saved.DailyCostLimitUSD) || math.IsInf(saved.DailyCostLimitUSD, 0) || saved.DailyCostLimitUSD < 0 {
		saved.DailyCostLimitUSD = 0
	}
	if math.IsNaN(saved.DailyCloudASRMinutes) || math.IsInf(saved.DailyCloudASRMinutes, 0) || saved.DailyCloudASRMinutes < 0 {
		saved.DailyCloudASRMinutes = 0
	}
	saved.OverrideDate = strings.TrimSpace(saved.OverrideDate)
	return saved, updatedAt, nil
}

func (s *Service) localDayBounds(now time.Time) (dayStart, dayEnd time.Time, localDate string) {
	loc := s.defaultLocation()
	localNow := now.In(loc)
	dayStart = time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc)
	dayEnd = dayStart.AddDate(0, 0, 1)
	return dayStart, dayEnd, dayStart.Format("2006-01-02")
}

// RecordUsageEvent writes one usage event into SQLite using the active pricing
// snapshot to freeze estimated_cost_usd. Failures are logged and never block or
// fail the calling pipeline or feature (#92 relisten/digest can call this directly).
func (s *Service) RecordUsageEvent(ctx context.Context, ev db.UsageEvent) {
	if s == nil || s.store == nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()

	if strings.TrimSpace(ev.CreatedAt) == "" {
		ev.CreatedAt = db.FormatTimestamp(s.now())
	}
	ev.Status = db.NormalizeUsageStatus(ev.Status)
	if ev.EstimatedCostUSD <= 0 {
		pricing, _, err := s.effectiveUsagePricing(writeCtx)
		if err != nil {
			pricing = DefaultUsagePricingSettings()
		}
		var catalog map[string]db.ModelsDevPriceEntry
		if c := s.loadModelsDevCache(writeCtx); c != nil {
			catalog = c.Models
		}
		ev.EstimatedCostUSD = EstimateUsageEventCostUSDWithCatalog(pricing, catalog, ev)
	}
	if _, err := s.store.InsertUsageEvent(writeCtx, ev); err != nil {
		slog.Warn("record usage event failed (non-blocking)",
			"stage", ev.Stage,
			"provider", ev.Provider,
			"model", ev.Model,
			"err", err,
		)
	}
}

// CheckPaidCloudBudget evaluates whether a paid cloud call for (stage, providerName)
// should be paused by the daily soft-limit circuit breaker. Local inference
// ("local_infer") is never blocked. Reusable by both pipeline workers and #92
// on-demand features (relisten / digest).
func (s *Service) CheckPaidCloudBudget(ctx context.Context, stage, providerName string) db.BudgetDecision {
	if s == nil || s.store == nil {
		return db.BudgetDecision{}
	}
	if strings.EqualFold(strings.TrimSpace(providerName), "local_infer") {
		return db.BudgetDecision{}
	}

	budget, _, err := s.effectiveUsageBudget(ctx)
	if err != nil {
		slog.Warn("load usage budget failed; allowing call", "err", err)
		return db.BudgetDecision{}
	}
	if budget.DailyCostLimitUSD <= 0 && budget.DailyCloudASRMinutes <= 0 {
		return db.BudgetDecision{}
	}

	dayStart, dayEnd, localDate := s.localDayBounds(s.now())
	if budget.OverrideDate == localDate {
		return db.BudgetDecision{
			DailyCostLimitUSD:    budget.DailyCostLimitUSD,
			DailyCloudASRMinutes: budget.DailyCloudASRMinutes,
		}
	}

	paid, err := s.store.GetDailyPaidUsage(ctx, dayStart, dayEnd)
	if err != nil {
		slog.Warn("query daily paid usage failed; allowing call", "err", err)
		return db.BudgetDecision{}
	}

	dec := db.BudgetDecision{
		ResumeAt:             dayEnd.UTC(),
		TodayPaidCostUSD:     paid.EstimatedCostUSD,
		DailyCostLimitUSD:    budget.DailyCostLimitUSD,
		TodayCloudASRMs:      paid.CloudASRMs,
		DailyCloudASRMinutes: budget.DailyCloudASRMinutes,
	}

	if budget.DailyCostLimitUSD > 0 && paid.EstimatedCostUSD >= budget.DailyCostLimitUSD {
		dec.Blocked = true
		dec.Reason = "daily_cost_limit"
		dec.Message = fmt.Sprintf(
			"今日估算云端费用已达软上限（$%.4f / $%.2f），已暂停新的付费云端作业派发；录音归档与本地 local-infer 推理不受影响。",
			paid.EstimatedCostUSD, budget.DailyCostLimitUSD,
		)
		return dec
	}

	if strings.EqualFold(strings.TrimSpace(stage), db.UsageStageASR) &&
		budget.DailyCloudASRMinutes > 0 &&
		float64(paid.CloudASRMs)/60000.0 >= budget.DailyCloudASRMinutes {
		dec.Blocked = true
		dec.Reason = "daily_cloud_asr_limit"
		dec.Message = fmt.Sprintf(
			"今日云端转写时长已达软上限（%.1f 分钟 / %.1f 分钟），已暂停新的云端转写派发；录音归档与本地 local-infer 推理不受影响。",
			float64(paid.CloudASRMs)/60000.0, budget.DailyCloudASRMinutes,
		)
		return dec
	}

	return dec
}

type UsagePricingView struct {
	USDToCNY          float64                `json:"usd_to_cny"`
	DisplayCurrency   string                 `json:"display_currency"`
	Models            []db.ModelPricingRule  `json:"models"`
	UpdatedAt         string                 `json:"updated_at,omitempty"`
	RecalculatedCount int64                  `json:"recalculated_count,omitzero"`
	Catalog           ModelsDevCatalogStatus `json:"catalog"`
}

type UpdateUsagePricingRequest struct {
	USDToCNY            float64               `json:"usd_to_cny"`
	DisplayCurrency     string                `json:"display_currency"`
	Models              []db.ModelPricingRule `json:"models"`
	RecalculateUnpriced bool                  `json:"recalculate_unpriced,omitzero"`
}

type RecalculateUsageRequest struct {
	Scope string `json:"scope,omitempty"` // "unpriced" (default) or "all"
}

type RecalculateUsageResult struct {
	Scope    string  `json:"scope"`
	Scanned  int64   `json:"scanned"`
	Updated  int64   `json:"updated"`
	DeltaUSD float64 `json:"delta_usd"`
	TotalUSD float64 `json:"total_usd"`
}

func pricingStatusForModel(
	rules []db.ModelPricingRule,
	catalog map[string]db.ModelsDevPriceEntry,
	providerName, modelName string,
) (status, source string) {
	if strings.EqualFold(strings.TrimSpace(providerName), "local_infer") {
		return "free", "local"
	}
	rule, src, ok := resolvePricingRuleWithCatalog(rules, catalog, providerName, modelName)
	if !ok {
		return "unpriced", ""
	}
	if rule.Free {
		return "free", src
	}
	hasRate := rule.InputPer1MUSD > 0 ||
		rule.CachedInputPer1MUSD > 0 ||
		rule.AudioInputPer1MUSD > 0 ||
		rule.OutputPer1MUSD > 0 ||
		rule.ReasoningPer1MUSD > 0 ||
		rule.AudioPerHourUSD > 0
	if !hasRate {
		return "unpriced", ""
	}
	return "priced", src
}

func (s *Service) GetUsagePricing(ctx context.Context) (UsagePricingView, error) {
	pricing, updatedAt, err := s.effectiveUsagePricing(ctx)
	if err != nil {
		return UsagePricingView{}, err
	}
	return UsagePricingView{
		USDToCNY:        pricing.USDToCNY,
		DisplayCurrency: pricing.DisplayCurrency,
		Models:          pricing.Models,
		UpdatedAt:       updatedAt,
		Catalog:         s.ModelsDevCatalogStatus(ctx),
	}, nil
}

func validateNonNegFinite(label string, v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return validationErrorf("%s must be a non-negative finite number", label)
	}
	return nil
}

func (s *Service) UpdateUsagePricing(ctx context.Context, req UpdateUsagePricingRequest) (UsagePricingView, error) {
	if math.IsNaN(req.USDToCNY) || math.IsInf(req.USDToCNY, 0) || req.USDToCNY <= 0 || req.USDToCNY > 1000 {
		return UsagePricingView{}, validationErrorf("usd_to_cny must be between 0 and 1000")
	}
	cur := strings.ToUpper(strings.TrimSpace(req.DisplayCurrency))
	if cur == "" {
		cur = DefaultDisplayCurrency
	}
	if cur != "CNY" && cur != "USD" {
		return UsagePricingView{}, validationErrorf("display_currency must be CNY or USD")
	}
	if len(req.Models) > maxPricingModelRules {
		return UsagePricingView{}, validationErrorf("models count exceeds limit (%d)", maxPricingModelRules)
	}

	cleaned := make([]db.ModelPricingRule, 0, len(req.Models))
	seen := make(map[string]bool, len(req.Models))
	for i, m := range req.Models {
		prov := strings.ToLower(strings.TrimSpace(m.Provider))
		mod := strings.TrimSpace(m.Model)
		if mod == "" && prov == "" {
			return UsagePricingView{}, validationErrorf("models[%d] requires model or provider", i)
		}
		if mod == "" {
			mod = "*"
		}
		key := prov + "\x00" + strings.ToLower(mod)
		if seen[key] {
			return UsagePricingView{}, validationErrorf("duplicate pricing rule for provider=%q model=%q", prov, mod)
		}
		seen[key] = true

		for label, val := range map[string]float64{
			"input_per_1m_usd":        m.InputPer1MUSD,
			"cached_input_per_1m_usd": m.CachedInputPer1MUSD,
			"audio_input_per_1m_usd":  m.AudioInputPer1MUSD,
			"output_per_1m_usd":       m.OutputPer1MUSD,
			"reasoning_per_1m_usd":    m.ReasoningPer1MUSD,
			"audio_per_hour_usd":      m.AudioPerHourUSD,
		} {
			if err := validateNonNegFinite(fmt.Sprintf("models[%d].%s", i, label), val); err != nil {
				return UsagePricingView{}, err
			}
		}

		cleaned = append(cleaned, db.ModelPricingRule{
			Provider:            prov,
			Model:               mod,
			DisplayName:         strings.TrimSpace(m.DisplayName),
			InputPer1MUSD:       m.InputPer1MUSD,
			CachedInputPer1MUSD: m.CachedInputPer1MUSD,
			AudioInputPer1MUSD:  m.AudioInputPer1MUSD,
			OutputPer1MUSD:      m.OutputPer1MUSD,
			ReasoningPer1MUSD:   m.ReasoningPer1MUSD,
			AudioPerHourUSD:     m.AudioPerHourUSD,
			Free:                m.Free || prov == "local_infer",
		})
	}

	settings := db.UsagePricingSettings{
		USDToCNY:        req.USDToCNY,
		DisplayCurrency: cur,
		Models:          cleaned,
	}
	updatedAt, err := s.store.SaveUsagePricingSettings(ctx, settings, s.now())
	if err != nil {
		return UsagePricingView{}, err
	}
	var recalcCount int64
	if req.RecalculateUnpriced {
		if res, recalcErr := s.recalculateUsageCostsWithSettings(ctx, "unpriced", settings); recalcErr == nil {
			recalcCount = res.Updated
		}
	}
	return UsagePricingView{
		USDToCNY:          settings.USDToCNY,
		DisplayCurrency:   settings.DisplayCurrency,
		Models:            settings.Models,
		UpdatedAt:         updatedAt,
		RecalculatedCount: recalcCount,
		Catalog:           s.ModelsDevCatalogStatus(ctx),
	}, nil
}

// RecalculateUsageCosts re-evaluates historical usage_events against the active
// pricing table and synced models.dev catalog. Scope "unpriced" (default) only
// backfills previously $0 paid cloud rows so already-billed historical snapshots
// remain untouched; scope "all" restates every row using current rates.
func (s *Service) RecalculateUsageCosts(ctx context.Context, scope string) (RecalculateUsageResult, error) {
	pricing, _, err := s.effectiveUsagePricing(ctx)
	if err != nil {
		return RecalculateUsageResult{}, err
	}
	return s.recalculateUsageCostsWithSettings(ctx, scope, pricing)
}

func (s *Service) recalculateUsageCostsWithSettings(ctx context.Context, scope string, pricing db.UsagePricingSettings) (RecalculateUsageResult, error) {
	normScope := strings.ToLower(strings.TrimSpace(scope))
	if normScope == "" {
		normScope = "unpriced"
	}
	if normScope != "unpriced" && normScope != "all" {
		return RecalculateUsageResult{}, validationErrorf("invalid scope %q (expected unpriced or all)", scope)
	}
	onlyZero := normScope == "unpriced"
	events, err := s.store.ListUsageEventsForRecalc(ctx, onlyZero)
	if err != nil {
		return RecalculateUsageResult{}, err
	}
	var catalog map[string]db.ModelsDevPriceEntry
	if c := s.loadModelsDevCache(ctx); c != nil {
		catalog = c.Models
	}
	updates := make(map[string]float64)
	var deltaUSD, totalUSD float64
	for _, ev := range events {
		nextCost := EstimateUsageEventCostUSDWithCatalog(pricing, catalog, ev)
		if onlyZero && nextCost <= 0 {
			continue
		}
		if math.Abs(nextCost-ev.EstimatedCostUSD) <= 1e-9 {
			totalUSD += ev.EstimatedCostUSD
			continue
		}
		updates[ev.ID] = nextCost
		deltaUSD += nextCost - ev.EstimatedCostUSD
		totalUSD += nextCost
	}
	updated, err := s.store.UpdateUsageEventCostsBatch(ctx, updates)
	if err != nil {
		return RecalculateUsageResult{}, err
	}
	return RecalculateUsageResult{
		Scope:    normScope,
		Scanned:  int64(len(events)),
		Updated:  updated,
		DeltaUSD: deltaUSD,
		TotalUSD: totalUSD,
	}, nil
}

type UsageBudgetStatus struct {
	DailyCostLimitUSD    float64 `json:"daily_cost_limit_usd"`
	DailyCloudASRMinutes float64 `json:"daily_cloud_asr_minutes"`
	TodayPaidCostUSD     float64 `json:"today_paid_cost_usd"`
	TodayCloudASRMs      int64   `json:"today_cloud_asr_ms"`
	TodayCloudASRMinutes float64 `json:"today_cloud_asr_minutes"`
	CostRatio            float64 `json:"cost_ratio"`
	ASRRatio             float64 `json:"asr_ratio"`
	Tripped              bool    `json:"tripped"`
	TripReason           string  `json:"trip_reason,omitempty"`
	Message              string  `json:"message,omitempty"`
	OverrideActive       bool    `json:"override_active"`
	OverrideDate         string  `json:"override_date,omitempty"`
	LocalDate            string  `json:"local_date"`
	ResumesAt            string  `json:"resumes_at"`
	UpdatedAt            string  `json:"updated_at,omitempty"`
	WokenJobs            int64   `json:"woken_jobs,omitzero"`
}

type UpdateUsageBudgetRequest struct {
	DailyCostLimitUSD    float64 `json:"daily_cost_limit_usd"`
	DailyCloudASRMinutes float64 `json:"daily_cloud_asr_minutes"`
	ClearOverride        bool    `json:"clear_override,omitzero"`
}

func (s *Service) GetUsageBudgetStatus(ctx context.Context) (UsageBudgetStatus, error) {
	budget, updatedAt, err := s.effectiveUsageBudget(ctx)
	if err != nil {
		return UsageBudgetStatus{}, err
	}
	return s.evaluateBudgetStatus(ctx, budget, updatedAt)
}

func (s *Service) evaluateBudgetStatus(ctx context.Context, budget db.UsageBudgetSettings, updatedAt string) (UsageBudgetStatus, error) {
	dayStart, dayEnd, localDate := s.localDayBounds(s.now())
	paid, err := s.store.GetDailyPaidUsage(ctx, dayStart, dayEnd)
	if err != nil {
		return UsageBudgetStatus{}, err
	}
	todayASRMin := float64(paid.CloudASRMs) / 60000.0
	var costRatio, asrRatio float64
	if budget.DailyCostLimitUSD > 0 {
		costRatio = paid.EstimatedCostUSD / budget.DailyCostLimitUSD
	}
	if budget.DailyCloudASRMinutes > 0 {
		asrRatio = todayASRMin / budget.DailyCloudASRMinutes
	}

	costExceeded := budget.DailyCostLimitUSD > 0 && paid.EstimatedCostUSD >= budget.DailyCostLimitUSD
	asrExceeded := budget.DailyCloudASRMinutes > 0 && todayASRMin >= budget.DailyCloudASRMinutes
	overrideActive := budget.OverrideDate == localDate

	st := UsageBudgetStatus{
		DailyCostLimitUSD:    budget.DailyCostLimitUSD,
		DailyCloudASRMinutes: budget.DailyCloudASRMinutes,
		TodayPaidCostUSD:     paid.EstimatedCostUSD,
		TodayCloudASRMs:      paid.CloudASRMs,
		TodayCloudASRMinutes: todayASRMin,
		CostRatio:            costRatio,
		ASRRatio:             asrRatio,
		OverrideActive:       overrideActive,
		OverrideDate:         budget.OverrideDate,
		LocalDate:            localDate,
		ResumesAt:            dayEnd.UTC().Format(time.RFC3339),
		UpdatedAt:            updatedAt,
	}

	if !overrideActive {
		if costExceeded {
			st.Tripped = true
			st.TripReason = "daily_cost_limit"
			st.Message = fmt.Sprintf(
				"今日估算云端费用已达软上限（$%.4f / $%.2f），已暂停新的付费云端作业派发；录音归档与本地 local-infer 推理不受影响。",
				paid.EstimatedCostUSD, budget.DailyCostLimitUSD,
			)
		} else if asrExceeded {
			st.Tripped = true
			st.TripReason = "daily_cloud_asr_limit"
			st.Message = fmt.Sprintf(
				"今日云端转写时长已达软上限（%.1f 分钟 / %.1f 分钟），已暂停新的云端转写派发；录音归档与本地 local-infer 推理不受影响。",
				todayASRMin, budget.DailyCloudASRMinutes,
			)
		}
	}
	return st, nil
}

func (s *Service) UpdateUsageBudget(ctx context.Context, req UpdateUsageBudgetRequest) (UsageBudgetStatus, error) {
	if err := validateNonNegFinite("daily_cost_limit_usd", req.DailyCostLimitUSD); err != nil {
		return UsageBudgetStatus{}, err
	}
	if err := validateNonNegFinite("daily_cloud_asr_minutes", req.DailyCloudASRMinutes); err != nil {
		return UsageBudgetStatus{}, err
	}

	existing, _, err := s.effectiveUsageBudget(ctx)
	if err != nil {
		return UsageBudgetStatus{}, err
	}
	next := db.UsageBudgetSettings{
		DailyCostLimitUSD:    req.DailyCostLimitUSD,
		DailyCloudASRMinutes: req.DailyCloudASRMinutes,
		OverrideDate:         existing.OverrideDate,
	}

	_, _, localDate := s.localDayBounds(s.now())
	if req.ClearOverride || (next.OverrideDate != "" && next.OverrideDate != localDate) {
		next.OverrideDate = ""
	}
	// If the user clears both limits, clear any leftover override date too.
	if next.DailyCostLimitUSD == 0 && next.DailyCloudASRMinutes == 0 {
		next.OverrideDate = ""
	}

	now := s.now()
	updatedAt, err := s.store.SaveUsageBudgetSettings(ctx, next, now)
	if err != nil {
		return UsageBudgetStatus{}, err
	}
	st, err := s.evaluateBudgetStatus(ctx, next, updatedAt)
	if err != nil {
		return UsageBudgetStatus{}, err
	}
	// Wake deferred jobs whenever the overall breaker is clear OR either cap was
	// relaxed (raised or disabled): e.g. raising daily_cost_limit_usd while
	// daily_cloud_asr_minutes stays tripped must still wake deferred summarize/embed jobs.
	costRelaxed := existing.DailyCostLimitUSD > 0 && (next.DailyCostLimitUSD == 0 || next.DailyCostLimitUSD > existing.DailyCostLimitUSD)
	asrRelaxed := existing.DailyCloudASRMinutes > 0 && (next.DailyCloudASRMinutes == 0 || next.DailyCloudASRMinutes > existing.DailyCloudASRMinutes)
	if !st.Tripped || costRelaxed || asrRelaxed {
		if woken, wakeErr := s.store.WakeDeferredJobs(ctx, now); wakeErr == nil {
			st.WokenJobs = woken
		}
	}
	return st, nil
}

// ResumeUsageBudgetToday manually overrides today's budget soft limit until the
// next server-local calendar day and wakes deferred jobs immediately.
func (s *Service) ResumeUsageBudgetToday(ctx context.Context) (UsageBudgetStatus, error) {
	existing, _, err := s.effectiveUsageBudget(ctx)
	if err != nil {
		return UsageBudgetStatus{}, err
	}
	now := s.now()
	_, _, localDate := s.localDayBounds(now)
	existing.OverrideDate = localDate

	updatedAt, err := s.store.SaveUsageBudgetSettings(ctx, existing, now)
	if err != nil {
		return UsageBudgetStatus{}, err
	}
	st, err := s.evaluateBudgetStatus(ctx, existing, updatedAt)
	if err != nil {
		return UsageBudgetStatus{}, err
	}
	if woken, wakeErr := s.store.WakeDeferredJobs(ctx, now); wakeErr == nil {
		st.WokenJobs = woken
	}
	return st, nil
}

type OpsUsageKPI struct {
	TodayCostUSD      float64 `json:"today_cost_usd"`
	WeekCostUSD       float64 `json:"week_cost_usd"`
	MonthCostUSD      float64 `json:"month_cost_usd"`
	RangeCostUSD      float64 `json:"range_cost_usd"`
	TotalCalls        int64   `json:"total_calls"`
	OKCalls           int64   `json:"ok_calls"`
	ErrorCalls        int64   `json:"error_calls"`
	SuccessRate       float64 `json:"success_rate"`
	AudioDurationMs   int64   `json:"audio_duration_ms"`
	CloudASRMs        int64   `json:"cloud_asr_duration_ms"`
	TotalTokens       int64   `json:"total_tokens"`
	InputTokens       int64   `json:"input_tokens"`
	AudioInputTokens  int64   `json:"audio_input_tokens"`
	OutputTokens      int64   `json:"output_tokens"`
	ReasoningTokens   int64   `json:"reasoning_tokens"`
	CachedTokens      int64   `json:"cached_tokens"`
	AvgLatencyMs      int64   `json:"avg_latency_ms"`
}

type CloudUsageKPI struct {
	TodayCostUSD          float64 `json:"today_cost_usd"`
	WeekCostUSD           float64 `json:"week_cost_usd"`
	MonthCostUSD          float64 `json:"month_cost_usd"`
	RangeCostUSD          float64 `json:"range_cost_usd"`
	Calls                 int64   `json:"calls"`
	OKCalls               int64   `json:"ok_calls"`
	ErrorCalls            int64   `json:"error_calls"`
	SuccessRate           float64 `json:"success_rate"`
	AvgLatencyMs          int64   `json:"avg_latency_ms"`
	TotalTokens           int64   `json:"total_tokens"`
	InputTokens           int64   `json:"input_tokens"`
	AudioInputTokens      int64   `json:"audio_input_tokens"`
	OutputTokens          int64   `json:"output_tokens"`
	ReasoningTokens       int64   `json:"reasoning_tokens"`
	CachedTokens          int64   `json:"cached_tokens"`
	CloudASRDurationMs    int64   `json:"cloud_asr_duration_ms"`
	AudioRefineDurationMs int64   `json:"audio_refine_duration_ms"`
	UnpricedCalls         int64   `json:"unpriced_calls"`
	UnpricedTokens        int64   `json:"unpriced_tokens"`
}

type LocalUsageKPI struct {
	Calls           int64   `json:"calls"`
	OKCalls         int64   `json:"ok_calls"`
	ErrorCalls      int64   `json:"error_calls"`
	SuccessRate     float64 `json:"success_rate"`
	AvgLatencyMs    int64   `json:"avg_latency_ms"`
	AudioDurationMs int64   `json:"audio_duration_ms"`
}

type UnpricedModelSummary struct {
	Provider        string               `json:"provider"`
	Model           string               `json:"model"`
	Calls           int64                `json:"calls"`
	TotalTokens     int64                `json:"total_tokens"`
	AudioDurationMs int64                `json:"audio_duration_ms"`
	SuggestedRule   *db.ModelPricingRule `json:"suggested_rule,omitempty"`
}

type RecalculableZeroCostInfo struct {
	Count        int64   `json:"count"`
	EstimatedUSD float64 `json:"estimated_usd"`
}

type UsageBreakdownItem struct {
	Stage              string  `json:"stage,omitempty"`
	Provider           string  `json:"provider,omitempty"`
	Model              string  `json:"model,omitempty"`
	IsLocal            bool    `json:"is_local,omitzero"`
	CloudCalls         int64   `json:"cloud_calls,omitzero"`
	LocalCalls         int64   `json:"local_calls,omitzero"`
	PricingStatus      string  `json:"pricing_status,omitempty"`
	PricingSource      string  `json:"pricing_source,omitempty"`
	ZeroCostCloudCalls int64   `json:"zero_cost_cloud_calls,omitzero"`
	Calls              int64   `json:"calls"`
	OKCalls            int64   `json:"ok_calls"`
	ErrorCalls         int64   `json:"error_calls"`
	ErrorRate          float64 `json:"error_rate"`
	AudioDurationMs    int64   `json:"audio_duration_ms"`
	InputTokens        int64   `json:"input_tokens"`
	AudioInputTokens   int64   `json:"audio_input_tokens"`
	OutputTokens       int64   `json:"output_tokens"`
	ReasoningTokens    int64   `json:"reasoning_tokens"`
	CachedTokens       int64   `json:"cached_tokens"`
	TotalTokens        int64   `json:"total_tokens"`
	AvgLatencyMs       int64   `json:"avg_latency_ms"`
	EstimatedCostUSD   float64 `json:"estimated_cost_usd"`
}

type OpsUsageReport struct {
	Range                string                   `json:"range"`
	Timezone             string                   `json:"timezone"`
	From                 string                   `json:"from,omitempty"`
	To                   string                   `json:"to,omitempty"`
	Currency             string                   `json:"currency"`
	USDToCNY             float64                  `json:"usd_to_cny"`
	KPI                  OpsUsageKPI              `json:"kpi"`
	CloudKPI             CloudUsageKPI            `json:"cloud_kpi"`
	LocalKPI             LocalUsageKPI            `json:"local_kpi"`
	ByStage              []UsageBreakdownItem     `json:"by_stage"`
	ByModel              []UsageBreakdownItem     `json:"by_model"`
	UnpricedModels       []UnpricedModelSummary   `json:"unpriced_models"`
	RecalculableZeroCost RecalculableZeroCostInfo `json:"recalculable_zero_cost"`
	Daily                []db.UsageDailyPoint     `json:"daily"`
	RecentCloudCalls     []db.UsageEvent          `json:"recent_cloud_calls"`
	RecentFailures       []db.UsageEvent          `json:"recent_failures"`
	SlowestCalls         []db.UsageEvent          `json:"slowest_calls"`
	CloudSlowestCalls    []db.UsageEvent          `json:"cloud_slowest_calls"`
	Budget               UsageBudgetStatus        `json:"budget"`
	Pricing              UsagePricingView         `json:"pricing"`
}

func toBreakdownItems(
	rows []db.UsageBreakdownRow,
	pricingRules []db.ModelPricingRule,
	catalog map[string]db.ModelsDevPriceEntry,
	isModelTable bool,
) []UsageBreakdownItem {
	out := make([]UsageBreakdownItem, len(rows))
	for i, r := range rows {
		var errRate float64
		if r.Calls > 0 {
			errRate = float64(r.ErrorCalls) / float64(r.Calls)
		}
		isLocal := isModelTable && strings.EqualFold(strings.TrimSpace(r.Provider), "local_infer")
		if !isModelTable && r.LocalCalls > 0 && r.CloudCalls == 0 {
			isLocal = true
		}
		var pStatus, pSource string
		if isModelTable {
			pStatus, pSource = pricingStatusForModel(pricingRules, catalog, r.Provider, r.Model)
		} else if isLocal {
			pStatus, pSource = "free", "local"
		}
		out[i] = UsageBreakdownItem{
			Stage:              r.Stage,
			Provider:           r.Provider,
			Model:              r.Model,
			IsLocal:            isLocal,
			CloudCalls:         r.CloudCalls,
			LocalCalls:         r.LocalCalls,
			PricingStatus:      pStatus,
			PricingSource:      pSource,
			ZeroCostCloudCalls: r.ZeroCostCloudCalls,
			Calls:              r.Calls,
			OKCalls:            r.OKCalls,
			ErrorCalls:         r.ErrorCalls,
			ErrorRate:          errRate,
			AudioDurationMs:    r.AudioDurationMs,
			InputTokens:        r.InputTokens,
			AudioInputTokens:   r.AudioInputTokens,
			OutputTokens:       r.OutputTokens,
			ReasoningTokens:    r.ReasoningTokens,
			CachedTokens:       r.CachedTokens,
			TotalTokens:        r.InputTokens + r.AudioInputTokens + r.OutputTokens + r.ReasoningTokens,
			AvgLatencyMs:       r.AvgLatencyMs,
			EstimatedCostUSD:   r.EstimatedCostUSD,
		}
	}
	return out
}

func (s *Service) GetOpsUsage(ctx context.Context, rangeName string) (OpsUsageReport, error) {
	normRange := strings.ToLower(strings.TrimSpace(rangeName))
	if normRange == "" {
		normRange = "7d"
	}

	now := s.now()
	dayStart, dayEnd, _ := s.localDayBounds(now)
	weekStart := dayStart.AddDate(0, 0, -6)
	monthStart := dayStart.AddDate(0, 0, -29)

	var (
		fromStr   string
		toStr     string
		fillStart time.Time
		fillDays  int
	)
	switch normRange {
	case "today":
		fromStr = db.FormatTimestamp(dayStart.UTC())
		toStr = db.FormatTimestamp(dayEnd.UTC())
		fillStart = dayStart
		fillDays = 1
	case "7d":
		fromStr = db.FormatTimestamp(weekStart.UTC())
		toStr = db.FormatTimestamp(dayEnd.UTC())
		fillStart = weekStart
		fillDays = 7
	case "30d":
		fromStr = db.FormatTimestamp(monthStart.UTC())
		toStr = db.FormatTimestamp(dayEnd.UTC())
		fillStart = monthStart
		fillDays = 30
	case "all":
		fromStr = ""
		toStr = ""
	default:
		return OpsUsageReport{}, validationErrorf("invalid range %q (expected today, 7d, 30d, or all)", rangeName)
	}

	rangeAgg, err := s.store.SummarizeUsage(ctx, fromStr, toStr)
	if err != nil {
		return OpsUsageReport{}, err
	}
	todayAgg, err := s.store.SummarizeUsage(ctx, db.FormatTimestamp(dayStart.UTC()), db.FormatTimestamp(dayEnd.UTC()))
	if err != nil {
		return OpsUsageReport{}, err
	}
	weekAgg, err := s.store.SummarizeUsage(ctx, db.FormatTimestamp(weekStart.UTC()), db.FormatTimestamp(dayEnd.UTC()))
	if err != nil {
		return OpsUsageReport{}, err
	}
	monthAgg, err := s.store.SummarizeUsage(ctx, db.FormatTimestamp(monthStart.UTC()), db.FormatTimestamp(dayEnd.UTC()))
	if err != nil {
		return OpsUsageReport{}, err
	}

	byStageRows, err := s.store.AggregateUsageByStage(ctx, fromStr, toStr)
	if err != nil {
		return OpsUsageReport{}, err
	}
	byModelRows, err := s.store.AggregateUsageByModel(ctx, fromStr, toStr)
	if err != nil {
		return OpsUsageReport{}, err
	}
	dailyRaw, err := s.store.AggregateUsageDaily(ctx, fromStr, toStr, s.defaultLocation())
	if err != nil {
		return OpsUsageReport{}, err
	}

	dailySeries := dailyRaw
	if fillDays > 0 {
		byDate := make(map[string]db.UsageDailyPoint, len(dailyRaw))
		for _, pt := range dailyRaw {
			byDate[pt.Date] = pt
		}
		dailySeries = make([]db.UsageDailyPoint, fillDays)
		for i := range fillDays {
			d := fillStart.AddDate(0, 0, i).Format("2006-01-02")
			if pt, ok := byDate[d]; ok {
				dailySeries[i] = pt
			} else {
				dailySeries[i] = db.UsageDailyPoint{Date: d}
			}
		}
	}
	if dailySeries == nil {
		dailySeries = []db.UsageDailyPoint{}
	}

	failures, err := s.store.ListRecentUsageFailures(ctx, fromStr, toStr, maxUsageIssueRows)
	if err != nil {
		return OpsUsageReport{}, err
	}
	slowest, err := s.store.ListSlowestUsageEvents(ctx, fromStr, toStr, maxUsageIssueRows)
	if err != nil {
		return OpsUsageReport{}, err
	}
	cloudSlowest, err := s.store.ListSlowestCloudUsageEvents(ctx, fromStr, toStr, maxUsageIssueRows)
	if err != nil {
		return OpsUsageReport{}, err
	}
	recentCloud, err := s.store.ListRecentCloudUsageEvents(ctx, fromStr, toStr, maxRecentCloudUsageRows)
	if err != nil {
		return OpsUsageReport{}, err
	}

	pricingView, err := s.GetUsagePricing(ctx)
	if err != nil {
		return OpsUsageReport{}, err
	}
	budgetSt, err := s.GetUsageBudgetStatus(ctx)
	if err != nil {
		return OpsUsageReport{}, err
	}

	var catalog map[string]db.ModelsDevPriceEntry
	if c := s.loadModelsDevCache(ctx); c != nil {
		catalog = c.Models
	}

	byModelItems := toBreakdownItems(byModelRows, pricingView.Models, catalog, true)
	byStageItems := toBreakdownItems(byStageRows, pricingView.Models, catalog, false)

	unpricedModels := make([]UnpricedModelSummary, 0)
	var unpricedCalls, unpricedTokens int64
	for _, m := range byModelItems {
		if !m.IsLocal && m.PricingStatus == "unpriced" {
			item := UnpricedModelSummary{
				Provider:        m.Provider,
				Model:           m.Model,
				Calls:           m.Calls,
				TotalTokens:     m.TotalTokens,
				AudioDurationMs: m.AudioDurationMs,
			}
			if sug, _, ok := MatchModelsDevEntry(catalog, m.Model); ok {
				cp := sug
				cp.Provider = m.Provider
				item.SuggestedRule = &cp
			}
			unpricedModels = append(unpricedModels, item)
			unpricedCalls += m.Calls
			unpricedTokens += m.TotalTokens
		}
	}

	var recalcInfo RecalculableZeroCostInfo
	if zeroEvents, zErr := s.store.ListUsageEventsForRecalc(ctx, true); zErr == nil && len(zeroEvents) > 0 {
		pricingSettings := db.UsagePricingSettings{
			USDToCNY:        pricingView.USDToCNY,
			DisplayCurrency: pricingView.DisplayCurrency,
			Models:          pricingView.Models,
		}
		for _, ev := range zeroEvents {
			if est := EstimateUsageEventCostUSDWithCatalog(pricingSettings, catalog, ev); est > 0 {
				recalcInfo.Count++
				recalcInfo.EstimatedUSD += est
			}
		}
	}

	var successRate, cloudSuccessRate, localSuccessRate float64
	if rangeAgg.Calls > 0 {
		successRate = float64(rangeAgg.OKCalls) / float64(rangeAgg.Calls)
	}
	if rangeAgg.CloudCalls > 0 {
		cloudSuccessRate = float64(rangeAgg.CloudOKCalls) / float64(rangeAgg.CloudCalls)
	}
	if rangeAgg.LocalCalls > 0 {
		localSuccessRate = float64(rangeAgg.LocalOKCalls) / float64(rangeAgg.LocalCalls)
	}

	totalTokens := rangeAgg.InputTokens + rangeAgg.AudioInputTokens + rangeAgg.OutputTokens + rangeAgg.ReasoningTokens
	cloudTotalTokens := rangeAgg.CloudInputTokens + rangeAgg.CloudAudioInputTokens + rangeAgg.CloudOutputTokens + rangeAgg.CloudReasoningTokens
	return OpsUsageReport{
		Range:    normRange,
		Timezone: cmp.Or(s.defaultLocation().String(), "UTC"),
		From:     fromStr,
		To:       toStr,
		Currency: pricingView.DisplayCurrency,
		USDToCNY: pricingView.USDToCNY,
		KPI: OpsUsageKPI{
			TodayCostUSD:     todayAgg.EstimatedCostUSD,
			WeekCostUSD:      weekAgg.EstimatedCostUSD,
			MonthCostUSD:     monthAgg.EstimatedCostUSD,
			RangeCostUSD:     rangeAgg.EstimatedCostUSD,
			TotalCalls:       rangeAgg.Calls,
			OKCalls:          rangeAgg.OKCalls,
			ErrorCalls:       rangeAgg.ErrorCalls,
			SuccessRate:      successRate,
			AudioDurationMs:  rangeAgg.AudioDurationMs,
			CloudASRMs:       rangeAgg.CloudASRMs,
			TotalTokens:      totalTokens,
			InputTokens:      rangeAgg.InputTokens,
			AudioInputTokens: rangeAgg.AudioInputTokens,
			OutputTokens:     rangeAgg.OutputTokens,
			ReasoningTokens:  rangeAgg.ReasoningTokens,
			CachedTokens:     rangeAgg.CachedTokens,
			AvgLatencyMs:     rangeAgg.AvgLatencyMs,
		},
		CloudKPI: CloudUsageKPI{
			TodayCostUSD:          todayAgg.EstimatedCostUSD,
			WeekCostUSD:           weekAgg.EstimatedCostUSD,
			MonthCostUSD:          monthAgg.EstimatedCostUSD,
			RangeCostUSD:          rangeAgg.EstimatedCostUSD,
			Calls:                 rangeAgg.CloudCalls,
			OKCalls:               rangeAgg.CloudOKCalls,
			ErrorCalls:            rangeAgg.CloudErrorCalls,
			SuccessRate:           cloudSuccessRate,
			AvgLatencyMs:          rangeAgg.CloudAvgLatencyMs,
			TotalTokens:           cloudTotalTokens,
			InputTokens:           rangeAgg.CloudInputTokens,
			AudioInputTokens:      rangeAgg.CloudAudioInputTokens,
			OutputTokens:          rangeAgg.CloudOutputTokens,
			ReasoningTokens:       rangeAgg.CloudReasoningTokens,
			CachedTokens:          rangeAgg.CloudCachedTokens,
			CloudASRDurationMs:    rangeAgg.CloudASRMs,
			AudioRefineDurationMs: rangeAgg.CloudAudioRefineMs,
			UnpricedCalls:         unpricedCalls,
			UnpricedTokens:        unpricedTokens,
		},
		LocalKPI: LocalUsageKPI{
			Calls:           rangeAgg.LocalCalls,
			OKCalls:         rangeAgg.LocalOKCalls,
			ErrorCalls:      rangeAgg.LocalErrorCalls,
			SuccessRate:     localSuccessRate,
			AvgLatencyMs:    rangeAgg.LocalAvgLatencyMs,
			AudioDurationMs: rangeAgg.LocalAudioDurationMs,
		},
		ByStage:              byStageItems,
		ByModel:              byModelItems,
		UnpricedModels:       unpricedModels,
		RecalculableZeroCost: recalcInfo,
		Daily:                dailySeries,
		RecentCloudCalls:     recentCloud,
		RecentFailures:       failures,
		SlowestCalls:         slowest,
		CloudSlowestCalls:    cloudSlowest,
		Budget:               budgetSt,
		Pricing:              pricingView,
	}, nil
}

func (s *Service) PruneOldUsageEvents(ctx context.Context, retentionDays int) (int64, error) {
	return s.store.PruneOldUsageEvents(ctx, retentionDays, s.now())
}

// RunUsageRetention periodically prunes usage_events older than retentionDays (default 180).
func (s *Service) RunUsageRetention(ctx context.Context, retentionDays int, interval time.Duration, logger *slog.Logger) {
	if s == nil || s.store == nil {
		return
	}
	if retentionDays <= 0 {
		retentionDays = db.DefaultUsageRetentionDays
	}
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	if logger == nil {
		logger = slog.Default()
	}

	runOnce := func() {
		pruneCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		pruned, err := s.PruneOldUsageEvents(pruneCtx, retentionDays)
		if err != nil {
			if ctx.Err() == nil {
				logger.Warn("usage ledger retention prune failed", "err", err)
			}
			return
		}
		if pruned > 0 {
			logger.Info("pruned expired usage_events rows", "pruned", pruned, "retention_days", retentionDays)
		}
	}

	runOnce()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runOnce()
		}
	}
}
