package web

import (
	"io/fs"
	"strings"
	"testing"
)

func TestRetentionOpsEmbeddedAssets(t *testing.T) {
	htmlRaw, err := fs.ReadFile(staticEmbedFS, "static/index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	html := string(htmlRaw)
	for _, needle := range []string{
		`id="retention-ops-card"`,
		`id="retention-schedule-form"`,
		`id="retention-enabled-toggle"`,
		`id="retention-cron-input"`,
		`id="retention-dry-run-btn"`,
		`id="retention-run-now-btn"`,
		`id="retention-run-confirm"`,
		`id="retention-dry-run-panel"`,
		`id="retention-presets-list"`,
		`id="retention-custom-rules-list"`,
		`id="retention-rule-form"`,
		`id="retention-expr-details"`,
		`id="retention-rule-expr"`,
		`id="retention-expr-status"`,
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
		"/api/v1/ops/retention/rules",
		"/api/v1/ops/retention/dry-run",
		"/api/v1/ops/retention/run",
		"loadRetentionRules",
		"renderRetentionPanel",
		"validateRetentionExprLive",
		"handleConfirmRetentionRun",
	} {
		if !strings.Contains(js, needle) {
			t.Fatalf("app.js missing %q", needle)
		}
	}
}
