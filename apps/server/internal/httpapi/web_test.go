package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/service"
	"github.com/tiaot33/heard/apps/server/internal/web"
)

func TestWebUIIntegrationWithHTTPAPIAndDraftApprovalImmutability(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	archiveDir := filepath.Join(dataDir, "archive")

	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, archiveDir, logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	appSvc, err := service.New(store, ingestSvc, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	now := time.Now().UTC()
	st := now.Add(-90 * time.Minute).Format(time.RFC3339)
	et := now.Add(-30 * time.Minute).Format(time.RFC3339)

	audioPayload := []byte("RIFF-FAKE-WAV-AUDIO-BYTES-0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	if err := os.MkdirAll(filepath.Join(archiveDir, "2026", "12"), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	if err := os.WriteFile(filepath.Join(archiveDir, "2026", "12", "demo.wav"), audioPayload, 0o600); err != nil {
		t.Fatalf("write audio: %v", err)
	}
	sum := sha256.Sum256(audioPayload)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, primary_asset_id, status, summary, tags_json, created_at, updated_at)
		VALUES ('sess-web-e2e', '产品复盘', 'desktop_macos', 'tencent_meeting', ?, ?, 3600000, 'asset-e2e', 'done', '复盘交付进度。', '["复盘"]', ?, ?)
	`, st, et, et, et); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, chunk_index, is_final_chunk, role, source_type, source_app, channel_layout, sample_rate_hz, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, original_filename, meta_json, created_at)
		VALUES ('asset-e2e', 'sess-web-e2e', 0, 1, 'primary', 'desktop_macos', 'tencent_meeting', 'dual_me_remote', 48000, 'wav', ?, ?, 3600000, ?, ?, 'archive/2026/12/demo.wav', 'demo.wav', '{}', ?)
	`, st, et, hex.EncodeToString(sum[:]), len(audioPayload), et); err != nil {
		t.Fatalf("seed audio asset: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES
			('sess-web-e2e', '[我]', '我', 1800000, 2, 0.5, ?),
			('sess-web-e2e', 'spk_1', '', 1800000, 2, 0.5, ?)
	`, et, et); err != nil {
		t.Fatalf("seed speakers: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES
			('sess-web-e2e', 0, '[我]', 'left', 0, 3000, '请汇报本周交付情况。', 0.98, ?),
			('sess-web-e2e', 1, 'spk_1', 'right', 4000, 8000, '我是王五，本周交付已全部完成。', 0.97, ?)
	`, et, et); err != nil {
		t.Fatalf("seed segments: %v", err)
	}

	draftOut, err := appSvc.ProposeEditRawPayload(ctx, "sess-web-e2e", "rename_speaker", []byte(`{"speaker_label":"spk_1","display_name":"王五"}`), "自我介绍")
	if err != nil {
		t.Fatalf("ProposeEditRawPayload: %v", err)
	}

	hashSegments := func() string {
		rows, err := store.Reader().QueryContext(ctx, `
			SELECT id, session_id, seq, speaker_label, channel, start_ms, end_ms, text
			FROM transcript_segments ORDER BY id ASC
		`)
		if err != nil {
			t.Fatalf("query segments: %v", err)
		}
		defer rows.Close()
		h := sha256.New()
		for rows.Next() {
			var id, startMs, endMs int64
			var seq int
			var sid, lbl, ch, txt string
			if err := rows.Scan(&id, &sid, &seq, &lbl, &ch, &startMs, &endMs, &txt); err != nil {
				t.Fatalf("scan segment: %v", err)
			}
			fmt.Fprintf(h, "%d|%s|%d|%s|%s|%d|%d|%s\n", id, sid, seq, lbl, ch, startMs, endMs, txt)
		}
		return hex.EncodeToString(h.Sum(nil))
	}
	beforeHash := hashSegments()

	const token = "e2e-web-secret"
	handler := NewHandler(ingestSvc, token, 10<<20, logger, WithService(appSvc), WithWebUI(archiveDir))
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	healthResp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	_ = healthResp.Body.Close()
	if healthResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200", healthResp.StatusCode)
	}

	uiResp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	_ = uiResp.Body.Close()
	if uiResp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", uiResp.StatusCode)
	}

	unauthMCP, err := http.Post(ts.URL+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	_ = unauthMCP.Body.Close()
	if unauthMCP.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth POST /mcp status = %d, want 401", unauthMCP.StatusCode)
	}

	bearerClient := &http.Client{Transport: bearerRoundTripper{token: token}}
	mintResp, err := bearerClient.Post(ts.URL+"/api/v1/web/audio-session", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST audio-session: %v", err)
	}
	_ = mintResp.Body.Close()
	if mintResp.StatusCode != http.StatusOK {
		t.Fatalf("POST audio-session status = %d, want 200", mintResp.StatusCode)
	}
	var audioCookie *http.Cookie
	for _, c := range mintResp.Cookies() {
		if c.Name == web.AudioSessionCookieName {
			audioCookie = c
			break
		}
	}
	if audioCookie == nil {
		t.Fatalf("missing audio cookie")
	}

	cookieBlocked := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/stats"},
		{http.MethodGet, "/api/v1/drafts"},
		{http.MethodPost, "/api/v1/drafts/" + draftOut.DraftID + "/approve"},
		{http.MethodPost, "/api/v1/drafts/" + draftOut.DraftID + "/reject"},
		{http.MethodPost, "/api/v1/ingest/upload"},
	}
	for _, tc := range cookieBlocked {
		req, _ := http.NewRequestWithContext(ctx, tc.method, ts.URL+tc.path, nil)
		req.AddCookie(audioCookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("cookie %s %s: %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("cookie %s %s status = %d, want 401", tc.method, tc.path, resp.StatusCode)
		}
	}

	rangeReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/sessions/sess-web-e2e/audio", nil)
	rangeReq.AddCookie(audioCookie)
	rangeReq.Header.Set("Range", "bytes=0-15")
	rangeResp, err := http.DefaultClient.Do(rangeReq)
	if err != nil {
		t.Fatalf("cookie range audio: %v", err)
	}
	rangeBody, _ := io.ReadAll(rangeResp.Body)
	_ = rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent || !bytes.Equal(rangeBody, audioPayload[:16]) {
		t.Fatalf("cookie range audio status=%d body=%q", rangeResp.StatusCode, rangeBody)
	}

	approveResp, err := bearerClient.Post(ts.URL+"/api/v1/drafts/"+draftOut.DraftID+"/approve", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("approve draft: %v", err)
	}
	_ = approveResp.Body.Close()
	if approveResp.StatusCode != http.StatusOK {
		t.Fatalf("approve draft status = %d, want 200", approveResp.StatusCode)
	}

	detailResp, err := bearerClient.Get(ts.URL + "/api/v1/sessions/sess-web-e2e")
	if err != nil {
		t.Fatalf("GET session detail: %v", err)
	}
	detailRaw, _ := io.ReadAll(detailResp.Body)
	_ = detailResp.Body.Close()
	if detailResp.StatusCode != http.StatusOK {
		t.Fatalf("GET session detail status = %d, want 200; body=%s", detailResp.StatusCode, detailRaw)
	}
	var detail web.SessionDetailResponse
	if err := json.Unmarshal(detailRaw, &detail); err != nil {
		t.Fatalf("unmarshal detail: %v", err)
	}
	foundWangWu := false
	for _, sp := range detail.Speakers {
		if sp.SpeakerLabel == "spk_1" && sp.DisplayName == "王五" {
			foundWangWu = true
		}
	}
	if !foundWangWu {
		t.Fatalf("expected spk_1 display_name=王五 in session detail, got %+v", detail.Speakers)
	}

	if afterHash := hashSegments(); beforeHash != afterHash {
		t.Fatalf("transcript_segments mutated after draft approval: before=%s after=%s", beforeHash, afterHash)
	}
}
