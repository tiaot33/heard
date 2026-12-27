package httpapi

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/service"
)

type httpStubDigestLLM struct {
	calls atomic.Int32
}

func (s *httpStubDigestLLM) ProviderName() string { return "openai_compat" }
func (s *httpStubDigestLLM) ModelName() string    { return "gpt-4o-mini" }

func (s *httpStubDigestLLM) GenerateDigest(_ context.Context, req provider.DigestRequest) (provider.DigestResult, error) {
	s.calls.Add(1)
	var ids []string
	for _, sess := range req.Sessions {
		ids = append(ids, sess.SessionID)
	}
	return provider.DigestResult{
		Overview: "HTTP 测试简报总览",
		MainConclusions: []provider.DigestItem{
			{Text: "完成阶段评审", SessionIDs: ids},
		},
		FollowUps:  []provider.DigestItem{},
		VoiceNotes: []provider.DigestItem{},
		Usage: provider.UsageMetadata{
			Provider:     "openai_compat",
			Model:        "gpt-4o-mini",
			InputTokens:  500,
			OutputTokens: 120,
			LatencyMs:    100,
		},
	}, nil
}

func TestDigestsHTTPAPIAuthCacheAndBudget(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	llm := &httpStubDigestLLM{}
	appSvc, err := service.New(store, nil,
		service.WithLocation(time.UTC),
		service.WithLLM(llm, nil),
	)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	const tok = "test-digest-token"
	h := NewHandler(ingestSvc, tok, 10<<20, logger, WithService(appSvc))

	// 1. Auth required.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/digests?period=daily&date=2026-12-26", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/v1/digests status = %d, want 401", rec.Code)
	}

	// 2. Seed one eligible session.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (
			id, title, kind, source_type, started_at, ended_at, duration_ms, status,
			summary, key_conclusions_json, tags_json, created_at, updated_at
		) VALUES (
			'sess-http-1', '研发周会', 'meeting', 'desktop_macos',
			'2026-12-26T09:00:00Z', '2026-12-26T09:30:00Z', 1800000, 'done',
			'同步了本周交付进度。', '["按期上线"]', '["研发"]',
			'2026-12-26T09:35:00Z', '2026-12-26T09:35:00Z'
		)
	`); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	authReq := func(method, target string, body string) *http.Request {
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, target, bytes.NewBufferString(body))
			r.Header.Set("Content-Type", "application/json")
		} else {
			r = httptest.NewRequest(method, target, nil)
		}
		r.Header.Set("Authorization", "Bearer "+tok)
		return r
	}

	// 3. GET before generate -> cached=false, eligible_session_count=1.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authReq(http.MethodGet, "/api/v1/digests?period=daily&date=2026-12-26", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET uncached status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp service.DigestResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode GET response: %v", err)
	}
	if resp.Cached || resp.EligibleSessionCount != 1 {
		t.Fatalf("unexpected uncached GET response: %+v", resp)
	}

	// 4. POST /api/v1/digests/generate -> generates and caches.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authReq(http.MethodPost, "/api/v1/digests/generate", `{"period":"daily","date":"2026-12-26"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST generate status = %d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode POST response: %v", err)
	}
	if !resp.Cached || resp.Stale || resp.Digest == nil || resp.Digest.Overview != "HTTP 测试简报总览" {
		t.Fatalf("unexpected POST response: %+v", resp)
	}

	// 5. Budget tripped -> returns 429 with code="budget_exceeded".
	if _, err := store.InsertUsageEvent(ctx, db.UsageEvent{
		Stage:            db.UsageStageSummarize,
		Provider:         "openai_compat",
		Model:            "gpt-4o",
		Status:           db.UsageStatusOK,
		EstimatedCostUSD: 3.0,
	}); err != nil {
		t.Fatalf("seed spend: %v", err)
	}
	if _, err := appSvc.UpdateUsageBudget(ctx, service.UpdateUsageBudgetRequest{DailyCostLimitUSD: 1.0}); err != nil {
		t.Fatalf("UpdateUsageBudget: %v", err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authReq(http.MethodPost, "/api/v1/digests/generate", `{"period":"daily","date":"2026-12-26","force":true}`))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("budget exceeded status = %d, want 429, body=%s", rec.Code, rec.Body.String())
	}
	var errPayload map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &errPayload); err != nil || errPayload["code"] != "budget_exceeded" {
		t.Fatalf("expected code=budget_exceeded, got %s", rec.Body.String())
	}
}
