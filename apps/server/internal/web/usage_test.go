package web

import (
	"io/fs"
	"strings"
	"testing"
)

func TestUsageDashboardEmbeddedAssets(t *testing.T) {
	htmlRaw, err := fs.ReadFile(staticEmbedFS, "static/index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	html := string(htmlRaw)
	for _, needle := range []string{
		`id="budget-tripped-banner"`,
		`data-tab="usage"`,
		`id="panel-usage"`,
		`id="usage-ops-section"`,
		`id="usage-pricing-alert-banner"`,
		`id="usage-trend-chart"`,
		`id="usage-by-stage"`,
		`id="usage-by-model"`,
		`id="usage-recent-cloud"`,
		`id="usage-recent-failures"`,
		`id="usage-slowest-calls"`,
		`id="usage-budget-form"`,
		`id="usage-pricing-form"`,
		`id="usage-pricing-sync-btn"`,
		`id="usage-catalog-status"`,
		`id="usage-catalog-pill"`,
		`data-usage-range="today"`,
		`data-usage-currency="CNY"`,
		`data-usage-currency="USD"`,
	} {
		if !strings.Contains(html, needle) {
			t.Fatalf("index.html missing %q", needle)
		}
	}

	jsRaw, err := fs.ReadFile(staticEmbedFS, "static/app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	js := string(jsRaw)
	for _, needle := range []string{
		"/api/v1/ops/usage",
		"/api/v1/ops/usage/pricing",
		"/api/v1/ops/usage/pricing/sync",
		"/api/v1/ops/usage/recalculate",
		"/api/v1/ops/usage/budget",
		"/api/v1/ops/usage/budget/resume",
		"handleSyncUsagePricing",
		"renderUsageTrendChart",
		"renderRecentCloudCallsTable",
		"renderBudgetBanner",
		"createElementNS",
	} {
		if !strings.Contains(js, needle) {
			t.Fatalf("app.js missing %q", needle)
		}
	}
}
