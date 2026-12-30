package service

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

const (
	DefaultModelsDevAPIURL       = "https://models.dev/api.json"
	DefaultModelsDevSyncInterval = 24 * time.Hour
	modelsDevFetchTimeout        = 20 * time.Second
	maxModelsDevBodyBytes        = 32 << 20
)

// canonicalModelsDevProviders determines provider precedence when multiple
// providers in models.dev/api.json list the same model ID: first-party official
// providers always win over third-party resellers/gateways.
var canonicalModelsDevProviders = []string{
	"openai",
	"google",
	"anthropic",
	"deepseek",
	"alibaba",
	"alibaba-cn",
	"zhipuai",
	"volcengine",
	"xai",
	"mistral",
	"cohere",
	"moonshotai",
	"minimax",
	"groq",
	"fireworks-ai",
	"togetherai",
	"openrouter",
}

type ModelsDevCatalogStatus struct {
	SourceURL     string `json:"source_url"`
	Synced        bool   `json:"synced"`
	SyncedAt      string `json:"synced_at,omitempty"`
	LastCheckedAt string `json:"last_checked_at,omitempty"`
	ModelCount    int    `json:"model_count"`
	LastError     string `json:"last_error,omitempty"`
}

type SyncUsagePricingRequest struct {
	RecalculateUnpriced bool `json:"recalculate_unpriced,omitzero"`
}

type SyncUsagePricingResult struct {
	Catalog              ModelsDevCatalogStatus `json:"catalog"`
	NotModified          bool                   `json:"not_modified,omitzero"`
	RecalculatedCount    int64                  `json:"recalculated_count,omitzero"`
	RecalculatedDeltaUSD float64                `json:"recalculated_delta_usd,omitzero"`
	RecalculatedTotalUSD float64                `json:"recalculated_total_usd,omitzero"`
}

// WithModelsDevPricing overrides the models.dev API URL and HTTP client
// (primarily for deterministic offline tests).
func WithModelsDevPricing(apiURL string, client *http.Client) Option {
	return func(s *Service) {
		if trimmed := strings.TrimSpace(apiURL); trimmed != "" {
			s.modelsDevURL = trimmed
		}
		if client != nil {
			s.modelsDevClient = client
		}
	}
}

func (s *Service) effectiveModelsDevURL() string {
	if s != nil && strings.TrimSpace(s.modelsDevURL) != "" {
		return strings.TrimSpace(s.modelsDevURL)
	}
	return DefaultModelsDevAPIURL
}

func (s *Service) effectiveModelsDevClient() *http.Client {
	if s != nil && s.modelsDevClient != nil {
		return s.modelsDevClient
	}
	return &http.Client{Timeout: modelsDevFetchTimeout}
}

func (s *Service) loadModelsDevCache(ctx context.Context) *db.ModelsDevPricingCache {
	if s == nil || s.store == nil {
		return nil
	}
	s.modelsDevMu.RLock()
	if s.modelsDevLoaded {
		cached := s.modelsDevCache
		s.modelsDevMu.RUnlock()
		return cached
	}
	s.modelsDevMu.RUnlock()

	cache, ok, err := s.store.GetModelsDevPricingCache(ctx)
	s.modelsDevMu.Lock()
	defer s.modelsDevMu.Unlock()
	if s.modelsDevLoaded {
		return s.modelsDevCache
	}
	if err != nil {
		return nil
	}
	s.modelsDevLoaded = true
	if ok && len(cache.Models) > 0 {
		cp := cache
		s.modelsDevCache = &cp
	}
	return s.modelsDevCache
}

func (s *Service) ModelsDevCatalogStatus(ctx context.Context) ModelsDevCatalogStatus {
	cache := s.loadModelsDevCache(ctx)
	s.modelsDevMu.RLock()
	lastErr := s.modelsDevLastErr
	s.modelsDevMu.RUnlock()

	st := ModelsDevCatalogStatus{
		SourceURL: s.effectiveModelsDevURL(),
		LastError: lastErr,
	}
	if cache != nil && len(cache.Models) > 0 {
		st.Synced = true
		st.SourceURL = cmp.Or(strings.TrimSpace(cache.SourceURL), st.SourceURL)
		st.SyncedAt = cache.SyncedAt
		st.LastCheckedAt = cache.LastCheckedAt
		st.ModelCount = len(cache.Models)
	}
	return st
}

type modelsDevRawProvider struct {
	Models map[string]modelsDevRawModel `json:"models"`
}

type modelsDevRawModel struct {
	Cost *struct {
		Input      float64 `json:"input"`
		Output     float64 `json:"output"`
		CacheRead  float64 `json:"cache_read"`
		InputAudio float64 `json:"input_audio"`
		Reasoning  float64 `json:"reasoning"`
	} `json:"cost"`
}

func cleanPositiveFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	return v
}

// ParseModelsDevCatalog compacts a raw models.dev/api.json document into a
// deduplicated model-tail lookup map prioritized by first-party providers.
func ParseModelsDevCatalog(raw []byte) (map[string]db.ModelsDevPriceEntry, error) {
	var parsed map[string]modelsDevRawProvider
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode models.dev api.json: %w", err)
	}

	seenProv := make(map[string]bool, len(canonicalModelsDevProviders))
	orderedProvs := make([]string, 0, len(parsed))
	for _, p := range canonicalModelsDevProviders {
		if _, ok := parsed[p]; ok {
			orderedProvs = append(orderedProvs, p)
			seenProv[p] = true
		}
	}
	extraProvs := make([]string, 0, len(parsed))
	for p := range parsed {
		if !seenProv[p] {
			extraProvs = append(extraProvs, p)
		}
	}
	slices.Sort(extraProvs)
	orderedProvs = append(orderedProvs, extraProvs...)

	catalog := make(map[string]db.ModelsDevPriceEntry, 2048)
	for _, provKey := range orderedProvs {
		prov := parsed[provKey]
		if len(prov.Models) == 0 {
			continue
		}
		modelKeys := make([]string, 0, len(prov.Models))
		for mk := range prov.Models {
			modelKeys = append(modelKeys, mk)
		}
		slices.Sort(modelKeys)

		for _, mk := range modelKeys {
			mv := prov.Models[mk]
			if mv.Cost == nil {
				continue
			}
			entry := db.ModelsDevPriceEntry{
				Provider:   provKey,
				Input:      cleanPositiveFloat(mv.Cost.Input),
				CacheRead:  cleanPositiveFloat(mv.Cost.CacheRead),
				InputAudio: cleanPositiveFloat(mv.Cost.InputAudio),
				Output:     cleanPositiveFloat(mv.Cost.Output),
				Reasoning:  cleanPositiveFloat(mv.Cost.Reasoning),
			}
			if entry.Input <= 0 && entry.CacheRead <= 0 && entry.InputAudio <= 0 && entry.Output <= 0 && entry.Reasoning <= 0 {
				continue
			}
			tail := normalizeModelTail(mk)
			if tail == "" {
				continue
			}
			if _, exists := catalog[tail]; !exists {
				catalog[tail] = entry
			}
		}
	}
	return catalog, nil
}

// MatchModelsDevEntry looks up modelName against a synced models.dev catalog.
// Priority: exact tail > preview/latest alias > longest prefix (- / . / :).
func MatchModelsDevEntry(catalog map[string]db.ModelsDevPriceEntry, modelName string) (db.ModelPricingRule, string, bool) {
	if len(catalog) == 0 {
		return db.ModelPricingRule{}, "", false
	}
	tail := normalizeModelTail(modelName)
	if tail == "" {
		return db.ModelPricingRule{}, "", false
	}

	toRule := func(matchedModel string, e db.ModelsDevPriceEntry) db.ModelPricingRule {
		return db.ModelPricingRule{
			Provider:            "openai_compat",
			Model:               matchedModel,
			InputPer1MUSD:       e.Input,
			CachedInputPer1MUSD: e.CacheRead,
			AudioInputPer1MUSD:  e.InputAudio,
			OutputPer1MUSD:      e.Output,
			ReasoningPer1MUSD:   e.Reasoning,
		}
	}

	if e, ok := catalog[tail]; ok {
		return toRule(tail, e), e.Provider, true
	}
	for _, suffix := range []string{"-preview", "-latest"} {
		cand := tail + suffix
		if e, ok := catalog[cand]; ok {
			return toRule(cand, e), e.Provider, true
		}
	}

	var (
		bestKey   string
		bestEntry db.ModelsDevPriceEntry
		bestLen   int
	)
	for k, e := range catalog {
		if len(k) <= bestLen || len(k) >= len(tail) {
			continue
		}
		if strings.HasPrefix(tail, k+"-") ||
			strings.HasPrefix(tail, k+".") ||
			strings.HasPrefix(tail, k+":") {
			bestKey = k
			bestEntry = e
			bestLen = len(k)
		}
	}
	if bestLen > 0 {
		return toRule(bestKey, bestEntry), bestEntry.Provider, true
	}
	return db.ModelPricingRule{}, "", false
}

// SyncModelsDevPricing fetches the latest model unit pricing from models.dev/api.json
// using conditional ETag caching, persists the compacted catalog in SQLite, and
// optionally backfills historical $0 paid cloud events.
func (s *Service) SyncModelsDevPricing(ctx context.Context, recalculateUnpriced bool) (SyncUsagePricingResult, error) {
	if s == nil || s.store == nil {
		return SyncUsagePricingResult{}, fmt.Errorf("service store is required")
	}

	existing := s.loadModelsDevCache(ctx)
	apiURL := s.effectiveModelsDevURL()
	reqCtx, cancel := context.WithTimeout(ctx, modelsDevFetchTimeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, apiURL, nil)
	if err != nil {
		return SyncUsagePricingResult{}, fmt.Errorf("build models.dev request: %w", err)
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("User-Agent", "heard-server")
	if existing != nil && existing.SourceURL == apiURL && strings.TrimSpace(existing.ETag) != "" {
		httpReq.Header.Set("If-None-Match", strings.TrimSpace(existing.ETag))
	}

	resp, err := s.effectiveModelsDevClient().Do(httpReq)
	if err != nil {
		s.setModelsDevLastError(err.Error())
		return SyncUsagePricingResult{}, fmt.Errorf("fetch models.dev pricing: %w", err)
	}
	defer resp.Body.Close()

	now := s.now().UTC()
	nowStr := db.FormatTimestamp(now)

	var notModified bool
	switch resp.StatusCode {
	case http.StatusNotModified:
		notModified = true
		if existing != nil {
			updated := *existing
			updated.LastCheckedAt = nowStr
			_ = s.store.SaveModelsDevPricingCache(ctx, updated, now)
			s.setModelsDevCache(&updated)
		}
	case http.StatusOK:
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxModelsDevBodyBytes+1))
		if readErr != nil {
			s.setModelsDevLastError(readErr.Error())
			return SyncUsagePricingResult{}, fmt.Errorf("read models.dev response: %w", readErr)
		}
		if int64(len(raw)) > maxModelsDevBodyBytes {
			err := fmt.Errorf("models.dev response exceeds %d byte limit", maxModelsDevBodyBytes)
			s.setModelsDevLastError(err.Error())
			return SyncUsagePricingResult{}, err
		}
		catalog, parseErr := ParseModelsDevCatalog(raw)
		if parseErr != nil {
			s.setModelsDevLastError(parseErr.Error())
			return SyncUsagePricingResult{}, parseErr
		}
		if len(catalog) == 0 {
			err := fmt.Errorf("models.dev response contained zero priced models")
			s.setModelsDevLastError(err.Error())
			return SyncUsagePricingResult{}, err
		}
		nextCache := db.ModelsDevPricingCache{
			SourceURL:     apiURL,
			ETag:          strings.TrimSpace(resp.Header.Get("ETag")),
			SyncedAt:      nowStr,
			LastCheckedAt: nowStr,
			ModelCount:    len(catalog),
			Models:        catalog,
		}
		if saveErr := s.store.SaveModelsDevPricingCache(ctx, nextCache, now); saveErr != nil {
			s.setModelsDevLastError(saveErr.Error())
			return SyncUsagePricingResult{}, saveErr
		}
		s.setModelsDevCache(&nextCache)
	default:
		err := fmt.Errorf("models.dev returned HTTP %d", resp.StatusCode)
		s.setModelsDevLastError(err.Error())
		return SyncUsagePricingResult{}, err
	}

	out := SyncUsagePricingResult{
		Catalog:     s.ModelsDevCatalogStatus(ctx),
		NotModified: notModified,
	}
	if recalculateUnpriced {
		if recalcRes, recalcErr := s.RecalculateUsageCosts(ctx, "unpriced"); recalcErr == nil {
			out.RecalculatedCount = recalcRes.Updated
			out.RecalculatedDeltaUSD = recalcRes.DeltaUSD
			out.RecalculatedTotalUSD = recalcRes.TotalUSD
		}
	}
	return out, nil
}

func (s *Service) setModelsDevCache(cache *db.ModelsDevPricingCache) {
	s.modelsDevMu.Lock()
	s.modelsDevLoaded = true
	s.modelsDevCache = cache
	s.modelsDevLastErr = ""
	s.modelsDevMu.Unlock()
}

func (s *Service) setModelsDevLastError(msg string) {
	s.modelsDevMu.Lock()
	s.modelsDevLastErr = strings.TrimSpace(msg)
	s.modelsDevMu.Unlock()
}

// RunModelsDevPricingSync keeps the local SQLite models.dev pricing cache fresh
// in the background without blocking startup or failing offline deployments.
func (s *Service) RunModelsDevPricingSync(ctx context.Context, interval time.Duration, logger *slog.Logger) {
	if s == nil || s.store == nil {
		return
	}
	if interval <= 0 {
		interval = DefaultModelsDevSyncInterval
	}
	if logger == nil {
		logger = slog.Default()
	}

	shouldSyncNow := func() bool {
		cache := s.loadModelsDevCache(ctx)
		if cache == nil || len(cache.Models) == 0 {
			return true
		}
		tsRaw := cmp.Or(strings.TrimSpace(cache.LastCheckedAt), strings.TrimSpace(cache.SyncedAt))
		if tsRaw == "" {
			return true
		}
		parsed, err := time.Parse(time.RFC3339Nano, tsRaw)
		if err != nil {
			return true
		}
		return s.now().UTC().Sub(parsed.UTC()) >= interval
	}

	syncOnce := func() {
		res, err := s.SyncModelsDevPricing(ctx, false)
		if err != nil {
			if ctx.Err() == nil {
				logger.Warn("models.dev pricing catalog sync failed (using cached/fallback pricing)", "err", err)
			}
			return
		}
		logger.Info("models.dev pricing catalog ready",
			"models", res.Catalog.ModelCount,
			"not_modified", res.NotModified,
		)
	}

	if shouldSyncNow() {
		syncOnce()
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			syncOnce()
		}
	}
}
