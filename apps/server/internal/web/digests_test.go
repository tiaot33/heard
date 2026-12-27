package web

import (
	"strings"
	"testing"
)

func TestEmbeddedWebIncludesDigestsTab(t *testing.T) {
	htmlBytes, err := staticEmbedFS.ReadFile("static/index.html")
	if err != nil {
		t.Fatalf("read embedded index.html: %v", err)
	}
	html := string(htmlBytes)
	for _, needle := range []string{
		`data-tab="digests"`,
		`id="panel-digests"`,
		`data-digest-period="daily"`,
		`data-digest-period="weekly"`,
		`id="digest-date-input"`,
		`id="digest-generate-btn"`,
		`id="digest-cache-badge"`,
		`id="digest-conclusions-list"`,
		`id="digest-followups-list"`,
		`id="digest-voicenotes-list"`,
		`id="digest-speakers-list"`,
	} {
		if !strings.Contains(html, needle) {
			t.Fatalf("embedded index.html missing %q", needle)
		}
	}

	jsBytes, err := staticEmbedFS.ReadFile("static/app.js")
	if err != nil {
		t.Fatalf("read embedded app.js: %v", err)
	}
	js := string(jsBytes)
	for _, needle := range []string{
		"/api/v1/digests",
		"/api/v1/digests/generate",
		"jumpToSession",
	} {
		if !strings.Contains(js, needle) {
			t.Fatalf("embedded app.js missing %q", needle)
		}
	}
}
