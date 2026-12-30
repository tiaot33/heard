package httpapi

import (
	"bytes"
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/service"
)

func TestOpsUsageAndBudgetEndpoints(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	modelsDevServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const etag = `"httpapi-test-v1"`
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", etag)
		_, _ = w.Write([]byte(`{"openai":{"models":{"gpt-6.1-terra":{"cost":{"input":1.0,"cache_read":0.05,"output":5.0}}}}}`))
	}))
	defer modelsDevServer.Close()

	appSvc, err := service.New(store, nil, service.WithModelsDevPricing(modelsDevServer.URL, modelsDevServer.Client()))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	// Seed usage events today.
	appSvc.RecordUsageEvent(ctx, db.UsageEvent{
		SessionID:       "sess-1",
		Stage:           db.UsageStageASR,
		Provider:        "seed_asr",
		Model:           "volc.seedasr.auc",
		AudioDurationMs: 3_600_000, // 60 min -> ~$0.111111
		LatencyMs:       3200,
		Status:          db.UsageStatusOK,
	})
	appSvc.RecordUsageEvent(ctx, db.UsageEvent{
		SessionID:        "sess-1",
		Stage:            db.UsageStageAudioRefine,
		Provider:         "openai_compat",
		Model:            "gemini-2.5-flash",
		AudioDurationMs:  240_000,
		InputTokens:      1000,
		AudioInputTokens: 4000,
		OutputTokens:     300,
		ReasoningTokens:  120,
		CachedTokens:     200,
		LatencyMs:        5400,
		Status:           db.UsageStatusOK,
	})
	appSvc.RecordUsageEvent(ctx, db.UsageEvent{
		SessionID: "sess-1",
		Stage:     db.UsageStageSummarize,
		Provider:  "openai_compat",
		Model:     "gemini-2.5-flash",
		LatencyMs: 8800,
		Status:    db.UsageStatusTimeout,
		ErrorCode: "deadline_exceeded",
	})

	var wakes atomic.Int32
	const token = "ops-usage-secret"
	h := NewHandler(
		ingestSvc,
		token,
		10<<20,
		nil,
		WithService(appSvc),
		WithJobsWake(func() { wakes.Add(1) }),
	)

	doReq := func(method, target string, body any, auth bool) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			buf.Write(b)
		}
		req := httptest.NewRequest(method, target, &buf)
		if auth {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Auth gate check.
	if rec := doReq(http.MethodGet, "/api/v1/ops/usage?range=7d", nil, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", rec.Code)
	}

	// Invalid range returns 400.
	if rec := doReq(http.MethodGet, "/api/v1/ops/usage?range=999d", nil, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid range, got %d", rec.Code)
	}

	// Valid usage report.
	rec := doReq(http.MethodGet, "/api/v1/ops/usage?range=7d", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/ops/usage: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var report service.OpsUsageReport
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	if report.KPI.TotalCalls != 3 || report.KPI.OKCalls != 2 || report.KPI.ErrorCalls != 1 {
		t.Fatalf("unexpected KPI counts: %+v", report.KPI)
	}
	if len(report.Daily) != 7 {
		t.Fatalf("expected 7 daily points for 7d, got %d", len(report.Daily))
	}
	if len(report.RecentFailures) != 1 || len(report.SlowestCalls) != 3 {
		t.Fatalf("unexpected issues lists: failures=%d slowest=%d", len(report.RecentFailures), len(report.SlowestCalls))
	}

	// Update pricing table and verify persistence.
	rec = doReq(http.MethodPut, "/api/v1/ops/usage/pricing", service.UpdateUsagePricingRequest{
		USDToCNY:        7.30,
		DisplayCurrency: "USD",
		Models: []db.ModelPricingRule{
			{Provider: "seed_asr", Model: "*", DisplayName: "Seed-ASR", AudioPerHourUSD: 0.12},
			{Provider: "openai_compat", Model: "custom-model", InputPer1MUSD: 0.5, OutputPer1MUSD: 1.5},
		},
	}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT pricing: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(http.MethodGet, "/api/v1/ops/usage/pricing", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET pricing: status=%d", rec.Code)
	}
	var pricing service.UsagePricingView
	if err := json.Unmarshal(rec.Body.Bytes(), &pricing); err != nil {
		t.Fatalf("unmarshal pricing: %v", err)
	}
	if pricing.USDToCNY != 7.30 || pricing.DisplayCurrency != "USD" || len(pricing.Models) != 2 {
		t.Fatalf("unexpected persisted pricing: %+v", pricing)
	}

	// Set budget lower than today's spend -> trips circuit breaker and surfaces in /api/v1/capabilities.
	rec = doReq(http.MethodPut, "/api/v1/ops/usage/budget", service.UpdateUsageBudgetRequest{
		DailyCostLimitUSD:    0.05,
		DailyCloudASRMinutes: 30,
	}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT budget: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var budgetSt service.UsageBudgetStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &budgetSt); err != nil {
		t.Fatalf("unmarshal budget: %v", err)
	}
	if !budgetSt.Tripped || budgetSt.TripReason != "daily_cost_limit" {
		t.Fatalf("expected budget tripped by daily_cost_limit, got %+v", budgetSt)
	}

	capRec := doReq(http.MethodGet, "/api/v1/capabilities", nil, true)
	if capRec.Code != http.StatusOK {
		t.Fatalf("GET capabilities: status=%d", capRec.Code)
	}
	var caps Capabilities
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("unmarshal capabilities: %v", err)
	}
	if caps.Budget == nil || !caps.Budget.Tripped {
		t.Fatalf("expected capabilities.budget.tripped=true, got %+v", caps.Budget)
	}

	// Resume budget for today -> clears tripped state and triggers jobsWakeFn.
	prevWakes := wakes.Load()
	rec = doReq(http.MethodPost, "/api/v1/ops/usage/budget/resume", map[string]any{}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST budget resume: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resumed service.UsageBudgetStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &resumed); err != nil {
		t.Fatalf("unmarshal resumed: %v", err)
	}
	if resumed.Tripped || !resumed.OverrideActive {
		t.Fatalf("expected resumed override active, got %+v", resumed)
	}
	if wakes.Load() != prevWakes+1 {
		t.Fatalf("expected jobsWakeFn to be called on resume, wakes=%d", wakes.Load())
	}

	// Also confirm timestamp parse sanity.
	if _, err := time.Parse(time.RFC3339, resumed.ResumesAt); err != nil {
		t.Fatalf("expected valid RFC3339 resumes_at, got %q: %v", resumed.ResumesAt, err)
	}

	// Verify raising daily_cost_limit_usd while daily_cloud_asr_minutes stays tripped still wakes deferred jobs.
	nowStr := db.FormatTimestamp(time.Now().UTC())
	futureLease := db.FormatTimestamp(time.Now().UTC().Add(12 * time.Hour))
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-wake', 'wake', 'manual_import', ?, ?, 60000, 'done', ?, ?);
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('a-wake', 's-wake', 'primary', 'manual_import', 'mono_mixed', ?, ?, 60000, 'sha-wake', 100, 'archive/wake.ogg', '{}', ?);
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, defer_count, lease_until, last_error, created_at, updated_at)
		VALUES ('j-wake', 's-wake', 'a-wake', 'rerun_summarize', 'queued', 'queued', 0, 3, 1, ?, 'daily_cost_limit', ?, ?);
	`, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, futureLease, nowStr, nowStr); err != nil {
		t.Fatalf("seed deferred job: %v", err)
	}
	// First clear override so both limits are active & tripped (cost > 0.05, ASR 60m > 30m).
	rec = doReq(http.MethodPut, "/api/v1/ops/usage/budget", service.UpdateUsageBudgetRequest{
		DailyCostLimitUSD:    0.05,
		DailyCloudASRMinutes: 30,
		ClearOverride:        true,
	}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT budget clear override: status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Now raise cost cap to $5.00 while ASR cap stays at 30m (still tripped by ASR).
	prevWakes = wakes.Load()
	rec = doReq(http.MethodPut, "/api/v1/ops/usage/budget", service.UpdateUsageBudgetRequest{
		DailyCostLimitUSD:    5.00,
		DailyCloudASRMinutes: 30,
	}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT budget relax cost: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var relaxed service.UsageBudgetStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &relaxed); err != nil {
		t.Fatalf("unmarshal relaxed: %v", err)
	}
	if !relaxed.Tripped || relaxed.WokenJobs != 1 || wakes.Load() != prevWakes+1 {
		t.Fatalf("expected partial relaxation to wake deferred job and trigger jobsWakeFn, got status=%+v wakes=%d", relaxed, wakes.Load())
	}

	// Recalculate endpoint: auth gate, invalid scope, and zero-cost backfill.
	if rec := doReq(http.MethodPost, "/api/v1/ops/usage/recalculate", map[string]any{}, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth on recalculate, got %d", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/api/v1/ops/usage/recalculate", map[string]any{"scope": "bogus"}, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid recalculate scope, got %d", rec.Code)
	}
	if _, err := store.InsertUsageEvent(ctx, db.UsageEvent{
		Stage:            db.UsageStageSummarize,
		Provider:         "openai_compat",
		Model:            "custom-model",
		InputTokens:      1_000_000,
		OutputTokens:     1_000_000,
		Status:           db.UsageStatusOK,
		EstimatedCostUSD: 0,
	}); err != nil {
		t.Fatalf("insert zero-cost custom-model event: %v", err)
	}
	rec = doReq(http.MethodPost, "/api/v1/ops/usage/recalculate", map[string]any{"scope": "unpriced"}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST recalculate: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var recalcRes service.RecalculateUsageResult
	if err := json.Unmarshal(rec.Body.Bytes(), &recalcRes); err != nil {
		t.Fatalf("unmarshal recalculate result: %v", err)
	}
	if recalcRes.Updated != 1 || recalcRes.TotalUSD < 1.99 {
		t.Fatalf("unexpected recalculate response: %+v", recalcRes)
	}

	// models.dev pricing sync endpoint: auth gate, live sync + zero-cost backfill, and ETag 304 on repeat.
	if rec := doReq(http.MethodPost, "/api/v1/ops/usage/pricing/sync", map[string]any{}, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth on pricing sync, got %d", rec.Code)
	}
	if _, err := store.InsertUsageEvent(ctx, db.UsageEvent{
		Stage:            db.UsageStageSummarize,
		Provider:         "openai_compat",
		Model:            "gpt-6.1-terra",
		InputTokens:      100_000,
		OutputTokens:     2_000,
		Status:           db.UsageStatusOK,
		EstimatedCostUSD: 0,
	}); err != nil {
		t.Fatalf("insert zero-cost gpt-6.1-terra event: %v", err)
	}
	rec = doReq(http.MethodPost, "/api/v1/ops/usage/pricing/sync", map[string]any{"recalculate_unpriced": true}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST pricing sync: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var syncRes service.SyncUsagePricingResult
	if err := json.Unmarshal(rec.Body.Bytes(), &syncRes); err != nil {
		t.Fatalf("unmarshal pricing sync result: %v", err)
	}
	if !syncRes.Catalog.Synced || syncRes.Catalog.ModelCount != 1 || syncRes.NotModified || syncRes.RecalculatedCount != 1 {
		t.Fatalf("unexpected pricing sync result: %+v", syncRes)
	}
	rec = doReq(http.MethodPost, "/api/v1/ops/usage/pricing/sync", map[string]any{}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST pricing sync (304): status=%d body=%s", rec.Code, rec.Body.String())
	}
	var syncRes2 service.SyncUsagePricingResult
	if err := json.Unmarshal(rec.Body.Bytes(), &syncRes2); err != nil {
		t.Fatalf("unmarshal pricing sync 304 result: %v", err)
	}
	if !syncRes2.NotModified || !syncRes2.Catalog.Synced {
		t.Fatalf("expected 304 not_modified on repeat sync, got %+v", syncRes2)
	}
}
