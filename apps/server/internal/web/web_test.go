package web

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/service"
)

type testFixture struct {
	store       *db.Store
	appSvc      *service.Service
	archiveDir  string
	handler     *Handler
	ts          *httptest.Server
	token       string
	primaryData []byte
	backupData  []byte
}

func newTestFixture(t *testing.T) *testFixture {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()
	archiveDir := filepath.Join(dataDir, "archive")

	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	appSvc, err := service.New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	// Anchor the 1h fixture at now (not now-2h) so [st, et] always overlaps the
	// current UTC calendar day/week/month, including Monday 00:00-02:00 UTC and
	// midnight rollovers.
	now := time.Now().UTC().Truncate(time.Second)
	st := now.Format(time.RFC3339)
	et := now.Add(time.Hour).Format(time.RFC3339)

	primaryData := make([]byte, 256)
	for i := range len(primaryData) {
		primaryData[i] = byte(i)
	}
	backupData := []byte("BACKUP-M4A-AUDIO-STREAM-CONTENT-0123456789")

	primaryRel := filepath.Join("2026", "12", "primary.wav")
	backupRel := filepath.Join("2026", "12", "backup.m4a")
	otherRel := filepath.Join("2026", "12", "other.ogg")
	if err := os.MkdirAll(filepath.Join(archiveDir, "2026", "12"), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	if err := os.WriteFile(filepath.Join(archiveDir, primaryRel), primaryData, 0o600); err != nil {
		t.Fatalf("write primary audio: %v", err)
	}
	if err := os.WriteFile(filepath.Join(archiveDir, backupRel), backupData, 0o600); err != nil {
		t.Fatalf("write backup audio: %v", err)
	}
	if err := os.WriteFile(filepath.Join(archiveDir, otherRel), []byte("OTHER-SESSION-AUDIO"), 0o600); err != nil {
		t.Fatalf("write other audio: %v", err)
	}

	pHash := sha256.Sum256(primaryData)
	bHash := sha256.Sum256(backupData)
	oHash := sha256.Sum256([]byte("OTHER-SESSION-AUDIO"))

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, primary_asset_id, status, summary, key_conclusions_json, tags_json, created_at, updated_at)
		VALUES
			('sess-1', '架构评审', 'desktop_macos', 'feishu', ?, ?, 3600000, 'asset-primary', 'done', '讨论极薄 Web 管理台方案。', '["采用 embed.FS"]', '["架构","web"]', ?, ?),
			('sess-2', '客户沟通', 'phone_memo', '', ?, ?, 1800000, 'asset-other', 'done', '另一场会议。', '[]', '["客户"]', ?, ?)
	`, st, et, st, st, st, et, st, st); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, chunk_index, is_final_chunk, role, source_type, source_app, channel_layout, sample_rate_hz, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, original_filename, meta_json, created_at)
		VALUES
			('asset-secondary', 'sess-1', 1, 1, 'primary', 'offline_bean', '', 'mono_mixed', 16000, 'm4a', ?, ?, 3600000, ?, ?, 'archive/2026/12/backup.m4a', 'bean.m4a', '{}', ?),
			('asset-primary', 'sess-1', 0, 1, 'primary', 'desktop_macos', 'feishu', 'dual_me_remote', 48000, 'wav', ?, ?, 3600000, ?, ?, 'archive/2026/12/primary.wav', 'meeting.wav', '{}', ?),
			('asset-other', 'sess-2', 0, 1, 'primary', 'phone_memo', '', 'mono_mixed', 16000, 'ogg_opus', ?, ?, 1800000, ?, ?, 'archive/2026/12/other.ogg', 'memo.ogg', '{}', ?)
	`, st, et, hex.EncodeToString(bHash[:]), len(backupData), st,
		st, et, hex.EncodeToString(pHash[:]), len(primaryData), st,
		st, et, hex.EncodeToString(oHash[:]), len("OTHER-SESSION-AUDIO"), st); err != nil {
		t.Fatalf("seed audio_assets: %v", err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES
			('sess-1', '[我]', '我', 1800000, 4, 0.5, ?),
			('sess-1', 'spk_1', '', 1800000, 4, 0.5, ?)
	`, st, st); err != nil {
		t.Fatalf("seed speakers: %v", err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES
			('sess-1', 0, '[我]', 'left', 0, 4000, '我们先过一下极薄 Web 管理台的设计。', 0.98, ?),
			('sess-1', 1, 'spk_1', 'right', 5000, 9500, '我是李四，同意只保留四个核心页面。', 0.96, ?)
	`, st, st); err != nil {
		t.Fatalf("seed segments: %v", err)
	}

	const token = "web-test-secret-token"
	h, err := New(Config{
		Service:    appSvc,
		ArchiveDir: archiveDir,
		AuthToken:  token,
		Logger:     logger,
	})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)

	return &testFixture{
		store:       store,
		appSvc:      appSvc,
		archiveDir:  archiveDir,
		handler:     h,
		ts:          ts,
		token:       token,
		primaryData: primaryData,
		backupData:  backupData,
	}
}

func TestStaticUIAndSecurityHeaders(t *testing.T) {
	fx := newTestFixture(t)

	for _, tc := range []struct {
		path   string
		wantCT string
		substr string
	}{
		{path: "/", wantCT: "text/html", substr: "heard"},
		{path: "/assets/app.css", wantCT: "text/css", substr: ".topbar"},
		{path: "/assets/app.js", wantCT: "text/javascript", substr: "IncrementalSHA256"},
	} {
		resp, err := http.Get(fx.ts.URL + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", tc.path, resp.StatusCode)
		}
		if !strings.Contains(resp.Header.Get("Content-Type"), tc.wantCT) {
			t.Fatalf("GET %s Content-Type = %q, want %q", tc.path, resp.Header.Get("Content-Type"), tc.wantCT)
		}
		if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("GET %s X-Content-Type-Options = %q, want nosniff", tc.path, got)
		}
		if got := resp.Header.Get("Referrer-Policy"); got != "no-referrer" {
			t.Fatalf("GET %s Referrer-Policy = %q, want no-referrer", tc.path, got)
		}
		if got := resp.Header.Get("Content-Security-Policy"); got != uiContentSecurityPolicy {
			t.Fatalf("GET %s CSP = %q, want %q", tc.path, got, uiContentSecurityPolicy)
		}
		if !strings.Contains(string(body), tc.substr) {
			t.Fatalf("GET %s missing expected content %q", tc.path, tc.substr)
		}
	}

	for _, missing := range []string{"/assets/index.html", "/assets/missing.js", "/assets/../web.go", "/does-not-exist"} {
		resp, err := http.Get(fx.ts.URL + missing)
		if err != nil {
			t.Fatalf("GET %s: %v", missing, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", missing, resp.StatusCode)
		}
	}
}

func TestWebAPIAuthAndReadEndpoints(t *testing.T) {
	fx := newTestFixture(t)

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/stats"},
		{http.MethodGet, "/api/v1/sessions"},
		{http.MethodGet, "/api/v1/sessions/sess-1"},
		{http.MethodGet, "/api/v1/sessions/sess-1/transcript"},
		{http.MethodPost, "/api/v1/web/audio-session"},
		{http.MethodGet, "/api/v1/sessions/sess-1/audio"},
		{http.MethodHead, "/api/v1/sessions/sess-1/audio"},
	} {
		req, _ := http.NewRequestWithContext(t.Context(), tc.method, fx.ts.URL+tc.path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauth %s %s status = %d, want 401", tc.method, tc.path, resp.StatusCode)
		}
	}

	doAuthGet := func(path string) []byte {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, fx.ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+fx.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200; body=%s", path, resp.StatusCode, raw)
		}
		return raw
	}

	var statsOut service.VoiceStatsOutput
	if err := json.Unmarshal(doAuthGet("/api/v1/stats?granularity=week"), &statsOut); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	if statsOut.SessionCount != 2 || statsOut.Period != "week" {
		t.Fatalf("unexpected stats: %+v", statsOut)
	}

	var listOut service.ListSessionsOutput
	if err := json.Unmarshal(doAuthGet("/api/v1/sessions?limit=10&source_type=desktop_macos"), &listOut); err != nil {
		t.Fatalf("unmarshal sessions: %v", err)
	}
	if len(listOut.Sessions) != 1 || listOut.Sessions[0].SessionID != "sess-1" {
		t.Fatalf("unexpected sessions list: %+v", listOut)
	}

	detailRaw := doAuthGet("/api/v1/sessions/sess-1")
	if strings.Contains(string(detailRaw), "storage_path") || strings.Contains(string(detailRaw), "archive/2026") {
		t.Fatalf("session detail leaked storage_path: %s", detailRaw)
	}
	var detailOut SessionDetailResponse
	if err := json.Unmarshal(detailRaw, &detailOut); err != nil {
		t.Fatalf("unmarshal session detail: %v", err)
	}
	if detailOut.Title != "架构评审" || len(detailOut.AudioAssets) != 2 {
		t.Fatalf("unexpected detail: %+v", detailOut)
	}
	if detailOut.AudioAssets[0].AssetID != "asset-primary" || detailOut.AudioAssets[1].AssetID != "asset-secondary" {
		t.Fatalf("expected primary asset first, got %+v", detailOut.AudioAssets)
	}

	var transcriptOut service.TranscriptPageOutput
	if err := json.Unmarshal(doAuthGet("/api/v1/sessions/sess-1/transcript?page=1"), &transcriptOut); err != nil {
		t.Fatalf("unmarshal transcript: %v", err)
	}
	if len(transcriptOut.Entries) != 2 || transcriptOut.Entries[0].Speaker != "我" {
		t.Fatalf("unexpected transcript: %+v", transcriptOut)
	}
}

func TestScopedAudioCookieAndRangeStreaming(t *testing.T) {
	fx := newTestFixture(t)

	badReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, fx.ts.URL+"/api/v1/web/audio-session", strings.NewReader(`{"extra":1}`))
	badReq.Header.Set("Authorization", "Bearer "+fx.token)
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("bad audio-session req: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown field audio-session status = %d, want 400", badResp.StatusCode)
	}

	mintReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, fx.ts.URL+"/api/v1/web/audio-session", strings.NewReader(`{}`))
	mintReq.Header.Set("Authorization", "Bearer "+fx.token)
	mintReq.Header.Set("X-Forwarded-Proto", "https")
	mintResp, err := http.DefaultClient.Do(mintReq)
	if err != nil {
		t.Fatalf("POST audio-session: %v", err)
	}
	_ = mintResp.Body.Close()
	if mintResp.StatusCode != http.StatusOK {
		t.Fatalf("POST audio-session status = %d, want 200", mintResp.StatusCode)
	}
	var audioCookie *http.Cookie
	for _, c := range mintResp.Cookies() {
		if c.Name == AudioSessionCookieName {
			audioCookie = c
			break
		}
	}
	if audioCookie == nil || audioCookie.Value == "" {
		t.Fatalf("missing %s cookie", AudioSessionCookieName)
	}
	if !audioCookie.HttpOnly || audioCookie.SameSite != http.SameSiteStrictMode || audioCookie.Path != "/api/v1/" || !audioCookie.Secure {
		t.Fatalf("unexpected cookie attributes: %+v", audioCookie)
	}

	for _, path := range []string{"/api/v1/stats", "/api/v1/sessions", "/api/v1/sessions/sess-1", "/api/v1/sessions/sess-1/transcript"} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, fx.ts.URL+path, nil)
		req.AddCookie(audioCookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("cookie GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("cookie GET %s status = %d, want 401", path, resp.StatusCode)
		}
	}

	fullReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-1/audio", nil)
	fullReq.AddCookie(audioCookie)
	fullResp, err := http.DefaultClient.Do(fullReq)
	if err != nil {
		t.Fatalf("full GET audio: %v", err)
	}
	fullBody, _ := io.ReadAll(fullResp.Body)
	_ = fullResp.Body.Close()
	if fullResp.StatusCode != http.StatusOK {
		t.Fatalf("full GET audio status = %d, want 200", fullResp.StatusCode)
	}
	if fullResp.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("Accept-Ranges = %q, want bytes", fullResp.Header.Get("Accept-Ranges"))
	}
	if fullResp.Header.Get("Content-Type") != "audio/wav" {
		t.Fatalf("Content-Type = %q, want audio/wav", fullResp.Header.Get("Content-Type"))
	}
	if fullResp.Header.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("Cache-Control = %q, want private, no-store", fullResp.Header.Get("Cache-Control"))
	}
	if !bytes.Equal(fullBody, fx.primaryData) {
		t.Fatalf("full body mismatch: got %d bytes, want %d", len(fullBody), len(fx.primaryData))
	}

	rangeReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-1/audio", nil)
	rangeReq.AddCookie(audioCookie)
	rangeReq.Header.Set("Range", "bytes=10-29")
	rangeResp, err := http.DefaultClient.Do(rangeReq)
	if err != nil {
		t.Fatalf("range GET audio: %v", err)
	}
	rangeBody, _ := io.ReadAll(rangeResp.Body)
	_ = rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("range GET status = %d, want 206", rangeResp.StatusCode)
	}
	wantCR := fmt.Sprintf("bytes 10-29/%d", len(fx.primaryData))
	if rangeResp.Header.Get("Content-Range") != wantCR {
		t.Fatalf("Content-Range = %q, want %q", rangeResp.Header.Get("Content-Range"), wantCR)
	}
	if !bytes.Equal(rangeBody, fx.primaryData[10:30]) {
		t.Fatalf("range body mismatch: got %x, want %x", rangeBody, fx.primaryData[10:30])
	}

	headReq, _ := http.NewRequestWithContext(t.Context(), http.MethodHead, fx.ts.URL+"/api/v1/sessions/sess-1/audio", nil)
	headReq.AddCookie(audioCookie)
	headResp, err := http.DefaultClient.Do(headReq)
	if err != nil {
		t.Fatalf("HEAD audio: %v", err)
	}
	headBody, _ := io.ReadAll(headResp.Body)
	_ = headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK || len(headBody) != 0 {
		t.Fatalf("HEAD audio status=%d bodyLen=%d, want 200 and 0", headResp.StatusCode, len(headBody))
	}
	if headResp.ContentLength != int64(len(fx.primaryData)) {
		t.Fatalf("HEAD Content-Length = %d, want %d", headResp.ContentLength, len(fx.primaryData))
	}

	badRangeReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-1/audio", nil)
	badRangeReq.AddCookie(audioCookie)
	badRangeReq.Header.Set("Range", "bytes=99999-100000")
	badRangeResp, err := http.DefaultClient.Do(badRangeReq)
	if err != nil {
		t.Fatalf("invalid range GET: %v", err)
	}
	_ = badRangeResp.Body.Close()
	if badRangeResp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("invalid range status = %d, want 416", badRangeResp.StatusCode)
	}

	backupReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-1/audio?asset_id=asset-secondary", nil)
	backupReq.AddCookie(audioCookie)
	backupResp, err := http.DefaultClient.Do(backupReq)
	if err != nil {
		t.Fatalf("backup GET: %v", err)
	}
	backupBody, _ := io.ReadAll(backupResp.Body)
	_ = backupResp.Body.Close()
	if backupResp.StatusCode != http.StatusOK || backupResp.Header.Get("Content-Type") != "audio/mp4" || !bytes.Equal(backupBody, fx.backupData) {
		t.Fatalf("unexpected backup response: status=%d ct=%q body=%q", backupResp.StatusCode, backupResp.Header.Get("Content-Type"), backupBody)
	}

	crossReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-1/audio?asset_id=asset-other", nil)
	crossReq.AddCookie(audioCookie)
	crossResp, err := http.DefaultClient.Do(crossReq)
	if err != nil {
		t.Fatalf("cross-session asset GET: %v", err)
	}
	_ = crossResp.Body.Close()
	if crossResp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-session asset status = %d, want 404", crossResp.StatusCode)
	}

	delReq, _ := http.NewRequestWithContext(t.Context(), http.MethodDelete, fx.ts.URL+"/api/v1/web/audio-session", nil)
	delReq.AddCookie(audioCookie)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE audio-session: %v", err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE audio-session status = %d, want 200", delResp.StatusCode)
	}
	var cleared bool
	for _, c := range delResp.Cookies() {
		if c.Name == AudioSessionCookieName && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatalf("expected DELETE audio-session to clear cookie with MaxAge<0")
	}

	revokedReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-1/audio", nil)
	revokedReq.AddCookie(audioCookie)
	revokedResp, err := http.DefaultClient.Do(revokedReq)
	if err != nil {
		t.Fatalf("revoked cookie GET: %v", err)
	}
	_ = revokedResp.Body.Close()
	if revokedResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked cookie status = %d, want 401", revokedResp.StatusCode)
	}
}

func TestArchiveConfinementRejectsTraversalAbsoluteAndSymlinks(t *testing.T) {
	fx := newTestFixture(t)
	ctx := t.Context()

	outsideFile := filepath.Join(t.TempDir(), "secret.wav")
	if err := os.WriteFile(outsideFile, []byte("TOP-SECRET-OUTSIDE-ARCHIVE"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	outsideDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outsideDir, "leak.wav"), []byte("DIR-SYMLINK-LEAK"), 0o600); err != nil {
		t.Fatalf("write outside dir file: %v", err)
	}

	fileSymlink := filepath.Join(fx.archiveDir, "2026", "12", "link.wav")
	if err := os.Symlink(outsideFile, fileSymlink); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	dirSymlink := filepath.Join(fx.archiveDir, "2026", "escape_dir")
	if err := os.Symlink(outsideDir, dirSymlink); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	cases := []struct {
		name        string
		storagePath string
	}{
		{name: "dotdot_traversal", storagePath: "archive/2026/../../heard.db"},
		{name: "raw_dotdot", storagePath: "../heard.db"},
		{name: "absolute_path", storagePath: outsideFile},
		{name: "backslash", storagePath: `archive\2026\12\primary.wav`},
		{name: "outside_prefix", storagePath: "heard.db"},
		{name: "leaf_symlink_escape", storagePath: "archive/2026/12/link.wav"},
		{name: "dir_symlink_escape", storagePath: "archive/2026/escape_dir/leak.wav"},
	}

	for i, tc := range cases {
		assetID := fmt.Sprintf("asset-bad-%d", i)
		h := sha256.Sum256([]byte(assetID))
		if _, err := fx.store.Writer().ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, original_filename, meta_json, created_at)
			VALUES (?, 'sess-1', 0, 1, 'primary', 'manual_import', 'mono_mixed', 'wav', '2026-12-12T08:00:00Z', '2026-12-12T08:01:00Z', 60000, ?, 128, ?, 'bad.wav', '{}', '2026-12-12T08:01:00Z')
		`, assetID, hex.EncodeToString(h[:]), tc.storagePath); err != nil {
			t.Fatalf("insert bad asset %s: %v", tc.name, err)
		}

		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-1/audio?asset_id="+assetID, nil)
		req.Header.Set("Authorization", "Bearer "+fx.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.name, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s (%q) status = %d, want 403; body=%s", tc.name, tc.storagePath, resp.StatusCode, body)
		}
	}
}

func TestAudioSessionStoreBoundedEvictionAndTTL(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	store := NewAudioSessionStore(3, time.Hour)
	store.now = func() time.Time { return now }

	t1, _, _, err := store.Mint()
	if err != nil {
		t.Fatalf("mint 1: %v", err)
	}
	now = now.Add(time.Second)
	t2, id2, _, err := store.Mint()
	if err != nil {
		t.Fatalf("mint 2: %v", err)
	}
	now = now.Add(time.Second)
	t3, _, _, err := store.Mint()
	if err != nil {
		t.Fatalf("mint 3: %v", err)
	}
	now = now.Add(time.Second)
	t4, _, _, err := store.Mint()
	if err != nil {
		t.Fatalf("mint 4: %v", err)
	}

	if store.Count() != 3 {
		t.Fatalf("Count = %d, want 3", store.Count())
	}
	if store.Validate(t1) {
		t.Fatalf("expected oldest token t1 to be evicted")
	}
	if !store.Validate(t2) || !store.Validate(t3) || !store.Validate(t4) {
		t.Fatalf("expected t2, t3, t4 to remain valid")
	}

	store.RevokeByID(id2)
	if store.Validate(t2) {
		t.Fatalf("expected t2 to be revoked by session ID")
	}

	now = now.Add(2 * time.Hour)
	if store.Validate(t3) || store.Validate(t4) {
		t.Fatalf("expected expired tokens to be rejected")
	}
}

func TestMultiChunkAudioAssetsOrderingAndChunkIndex(t *testing.T) {
	fx := newTestFixture(t)
	ctx := t.Context()

	base := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	c0 := base.Format(time.RFC3339)
	c1 := base.Add(60 * time.Second).Format(time.RFC3339)
	c2 := base.Add(120 * time.Second).Format(time.RFC3339)
	c3 := base.Add(180 * time.Second).Format(time.RFC3339)

	if _, err := fx.store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, primary_asset_id, status, summary, key_conclusions_json, tags_json, created_at, updated_at)
		VALUES ('sess-multi', '长会议切片测试', 'desktop_macos', 'feishu', ?, ?, 180000, 'mc-p0', 'done', '', '[]', '[]', ?, ?)
	`, c0, c3, c3, c3); err != nil {
		t.Fatalf("insert multi-chunk session: %v", err)
	}

	for _, row := range []struct {
		id         string
		chunkIndex int
		role       string
		startedAt  string
		endedAt    string
		createdAt  string
	}{
		{"mc-p2", 2, "primary", c2, c3, c0},
		{"mc-p0", 0, "primary", c0, c1, c3},
		{"mc-p1", 1, "primary", c1, c2, c2},
	} {
		sum := sha256.Sum256([]byte(row.id))
		if _, err := fx.store.Writer().ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, original_filename, meta_json, created_at)
			VALUES (?, 'sess-multi', ?, 0, ?, 'desktop_macos', 'dual_me_remote', 'opus', ?, ?, 60000, ?, 128, 'archive/2026/12/primary.wav', ?, '{}', ?)
		`, row.id, row.chunkIndex, row.role, row.startedAt, row.endedAt, hex.EncodeToString(sum[:]), row.id+".opus", row.createdAt); err != nil {
			t.Fatalf("insert asset %s: %v", row.id, err)
		}
	}

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-multi", nil)
	req.Header.Set("Authorization", "Bearer "+fx.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET multi-chunk session: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, raw)
	}

	var detail SessionDetailResponse
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatalf("unmarshal detail: %v", err)
	}
	wantIDs := []string{"mc-p0", "mc-p1", "mc-p2"}
	wantIdx := []int{0, 1, 2}
	if len(detail.AudioAssets) != len(wantIDs) {
		t.Fatalf("len(audio_assets) = %d, want %d", len(detail.AudioAssets), len(wantIDs))
	}
	for i := range wantIDs {
		got := detail.AudioAssets[i]
		if got.AssetID != wantIDs[i] || got.ChunkIndex != wantIdx[i] {
			t.Fatalf("asset[%d] = (%s, chunk_index=%d), want (%s, chunk_index=%d)",
				i, got.AssetID, got.ChunkIndex, wantIDs[i], wantIdx[i])
		}
	}
}

func TestAudioSessionCookieJarLifecycleAndStrictQuery(t *testing.T) {
	fx := newTestFixture(t)
	ctx := t.Context()

	newJarClient := func() (*http.Client, *cookiejar.Jar) {
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatalf("cookiejar.New: %v", err)
		}
		return &http.Client{Jar: jar}, jar
	}

	baseURL, err := url.Parse(fx.ts.URL)
	if err != nil {
		t.Fatalf("parse ts URL: %v", err)
	}
	audioPathURL, _ := url.Parse(fx.ts.URL + "/api/v1/sessions/sess-1/audio")
	sessionPathURL, _ := url.Parse(fx.ts.URL + "/api/v1/web/audio-session")

	mintWithClient := func(client *http.Client) string {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, fx.ts.URL+"/api/v1/web/audio-session", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+fx.token)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("POST audio-session: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST audio-session status = %d, want 200; body=%s", resp.StatusCode, body)
		}
		var out struct {
			SessionID string `json:"session_id"`
		}
		if err := json.Unmarshal(body, &out); err != nil || out.SessionID == "" {
			t.Fatalf("invalid mint response: %s (err=%v)", body, err)
		}
		return out.SessionID
	}

	checkAudioStatus := func(client *http.Client, want int) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-1/audio", nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET audio: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("GET audio status = %d, want %d", resp.StatusCode, want)
		}
	}

	tabA, jarA := newJarClient()
	tabB, _ := newJarClient()

	mintWithClient(tabA)
	if len(jarA.Cookies(audioPathURL)) == 0 || len(jarA.Cookies(sessionPathURL)) == 0 {
		t.Fatalf("expected cookiejar to attach %s to both audio and audio-session paths (base=%s)", AudioSessionCookieName, baseURL)
	}
	firstCookieVal := jarA.Cookies(sessionPathURL)[0].Value
	checkAudioStatus(tabA, http.StatusOK)
	if got := fx.handler.audioSessions.Count(); got != 1 {
		t.Fatalf("store Count after first mint = %d, want 1", got)
	}

	mintWithClient(tabA)
	if got := fx.handler.audioSessions.Count(); got != 1 {
		t.Fatalf("store Count after reload rotation = %d, want 1 (no slot leak)", got)
	}
	if fx.handler.audioSessions.Validate(firstCookieVal) {
		t.Fatalf("expected previous cookie value to be revoked on rotation")
	}
	checkAudioStatus(tabA, http.StatusOK)

	mintWithClient(tabB)
	if got := fx.handler.audioSessions.Count(); got != 2 {
		t.Fatalf("store Count with two tabs = %d, want 2", got)
	}

	noopDel, _ := http.NewRequestWithContext(ctx, http.MethodDelete, fx.ts.URL+"/api/v1/web/audio-session", nil)
	noopDel.Header.Set("Authorization", "Bearer "+fx.token)
	noopResp, err := http.DefaultClient.Do(noopDel)
	if err != nil {
		t.Fatalf("Bearer-only DELETE without params: %v", err)
	}
	_ = noopResp.Body.Close()
	if noopResp.StatusCode != http.StatusOK {
		t.Fatalf("Bearer-only DELETE status = %d, want 200", noopResp.StatusCode)
	}
	if got := fx.handler.audioSessions.Count(); got != 2 {
		t.Fatalf("store Count after paramless Bearer DELETE = %d, want 2", got)
	}

	delA, _ := http.NewRequestWithContext(ctx, http.MethodDelete, fx.ts.URL+"/api/v1/web/audio-session", nil)
	delAResp, err := tabA.Do(delA)
	if err != nil {
		t.Fatalf("Tab A DELETE: %v", err)
	}
	_ = delAResp.Body.Close()
	if delAResp.StatusCode != http.StatusOK {
		t.Fatalf("Tab A DELETE status = %d, want 200", delAResp.StatusCode)
	}
	if got := fx.handler.audioSessions.Count(); got != 1 {
		t.Fatalf("store Count after Tab A DELETE = %d, want 1", got)
	}
	checkAudioStatus(tabA, http.StatusUnauthorized)
	checkAudioStatus(tabB, http.StatusOK)

	tabASID := mintWithClient(tabA)
	if got := fx.handler.audioSessions.Count(); got != 2 {
		t.Fatalf("store Count after Tab A re-mint = %d, want 2", got)
	}
	delByID, _ := http.NewRequestWithContext(ctx, http.MethodDelete, fx.ts.URL+"/api/v1/web/audio-session?session_id="+url.QueryEscape(tabASID), nil)
	delByID.Header.Set("Authorization", "Bearer "+fx.token)
	delByIDResp, err := http.DefaultClient.Do(delByID)
	if err != nil {
		t.Fatalf("DELETE by session_id: %v", err)
	}
	_ = delByIDResp.Body.Close()
	if delByIDResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE by session_id status = %d, want 200", delByIDResp.StatusCode)
	}
	if got := fx.handler.audioSessions.Count(); got != 1 {
		t.Fatalf("store Count after DELETE by session_id = %d, want 1", got)
	}
	checkAudioStatus(tabA, http.StatusUnauthorized)
	checkAudioStatus(tabB, http.StatusOK)

	mintWithClient(tabA)
	if got := fx.handler.audioSessions.Count(); got != 2 {
		t.Fatalf("store Count before all=true = %d, want 2", got)
	}
	delAll, _ := http.NewRequestWithContext(ctx, http.MethodDelete, fx.ts.URL+"/api/v1/web/audio-session?all=true", nil)
	delAll.Header.Set("Authorization", "Bearer "+fx.token)
	delAllResp, err := http.DefaultClient.Do(delAll)
	if err != nil {
		t.Fatalf("DELETE all=true: %v", err)
	}
	_ = delAllResp.Body.Close()
	if delAllResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE all=true status = %d, want 200", delAllResp.StatusCode)
	}
	if got := fx.handler.audioSessions.Count(); got != 0 {
		t.Fatalf("store Count after all=true = %d, want 0", got)
	}
	checkAudioStatus(tabA, http.StatusUnauthorized)
	checkAudioStatus(tabB, http.StatusUnauthorized)

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/sessions/sess-1/audio?asset_id=%ZZ"},
		{http.MethodDelete, "/api/v1/web/audio-session?session_id=%ZZ"},
		{http.MethodGet, "/api/v1/stats?granularity=%ZZ"},
		{http.MethodGet, "/api/v1/sessions?tag=%ZZ"},
		{http.MethodGet, "/api/v1/sessions/sess-1/transcript?page=%ZZ"},
	} {
		req, _ := http.NewRequestWithContext(ctx, tc.method, fx.ts.URL+tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+fx.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("malformed query %s %s status = %d, want 400", tc.method, tc.path, resp.StatusCode)
		}
	}
}

func TestIsHTTPSRequestProxyGating(t *testing.T) {
	cases := []struct {
		name       string
		remoteAddr string
		tls        bool
		xfp        []string
		want       bool
	}{
		{name: "direct_tls", remoteAddr: "203.0.113.10:443", tls: true, want: true},
		{name: "loopback_https", remoteAddr: "127.0.0.1:12345", xfp: []string{"https"}, want: true},
		{name: "ipv6_loopback_https", remoteAddr: "[::1]:12345", xfp: []string{"https"}, want: true},
		{name: "ipv4_mapped_loopback_https", remoteAddr: "[::ffff:127.0.0.1]:12345", xfp: []string{"https"}, want: true},
		{name: "private_proxy_https", remoteAddr: "10.0.0.5:8080", xfp: []string{"https"}, want: true},
		{name: "rightmost_entry_https", remoteAddr: "192.168.1.2:443", xfp: []string{"http, https"}, want: true},
		{name: "rightmost_entry_http_rejects_spoofed_left", remoteAddr: "127.0.0.1:12345", xfp: []string{"https, http"}, want: false},
		{name: "multiple_headers_rightmost_http", remoteAddr: "127.0.0.1:12345", xfp: []string{"https", "http"}, want: false},
		{name: "public_remote_ignores_xfp", remoteAddr: "203.0.113.10:5555", xfp: []string{"https"}, want: false},
		{name: "empty_remote_ignores_xfp", remoteAddr: "", xfp: []string{"https"}, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/web/audio-session", nil)
			req.RemoteAddr = tc.remoteAddr
			if tc.tls {
				req.TLS = &tls.ConnectionState{}
			}
			for _, v := range tc.xfp {
				req.Header.Add("X-Forwarded-Proto", v)
			}
			if got := isHTTPSRequest(req); got != tc.want {
				t.Fatalf("isHTTPSRequest() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAudioStreamingHardening(t *testing.T) {
	fx := newTestFixture(t)
	ctx := t.Context()

	opusData := []byte("OggS-fake-opus-stream-bytes-1234567890")
	opusRel := filepath.Join("2026", "12", "voice.opus")
	if err := os.WriteFile(filepath.Join(fx.archiveDir, opusRel), opusData, 0o600); err != nil {
		t.Fatalf("write opus file: %v", err)
	}
	sum := sha256.Sum256(opusData)
	if _, err := fx.store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, original_filename, meta_json, created_at)
		VALUES ('asset-opus', 'sess-1', 0, 1, 'primary', 'manual_import', 'mono_mixed', 'opus', '2026-12-12T08:00:00Z', '2026-12-12T08:01:00Z', 60000, ?, ?, 'archive/2026/12/voice.opus', ?, '{}', '2026-12-12T08:01:00Z')
	`, hex.EncodeToString(sum[:]), len(opusData), "..\\dir\\bad\r\nname.opus"); err != nil {
		t.Fatalf("insert opus asset: %v", err)
	}

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-1/audio?asset_id=asset-opus", nil)
	req.Header.Set("Authorization", "Bearer "+fx.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET opus audio: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET opus status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "audio/ogg" {
		t.Fatalf("Content-Type = %q, want audio/ogg", got)
	}
	disp := resp.Header.Get("Content-Disposition")
	mediaType, params, err := mime.ParseMediaType(disp)
	if err != nil || mediaType != "inline" || params["filename"] != "badname.opus" {
		t.Fatalf("Content-Disposition = %q (parsed=%q, %v, err=%v), want inline filename=badname.opus", disp, mediaType, params, err)
	}
	if !bytes.Equal(body, opusData) {
		t.Fatalf("opus body mismatch")
	}

	if got := audioContentType("", "clip.opus"); got != "audio/ogg" {
		t.Fatalf("audioContentType('', 'clip.opus') = %q, want audio/ogg", got)
	}
}

type deadlineTrackingResponseWriter struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (d *deadlineTrackingResponseWriter) SetWriteDeadline(t time.Time) error {
	d.deadlines = append(d.deadlines, t)
	return nil
}

func TestRollingDeadlineResponseWriterRefreshesDeadlineAndUnwraps(t *testing.T) {
	base := &deadlineTrackingResponseWriter{ResponseRecorder: httptest.NewRecorder()}
	rw := newRollingDeadlineResponseWriter(base, 30*time.Second)

	if rw.Unwrap() != base {
		t.Fatalf("Unwrap() did not return underlying ResponseWriter")
	}
	rw.WriteHeader(http.StatusOK)
	if _, err := rw.Write([]byte("chunk1")); err != nil {
		t.Fatalf("Write 1: %v", err)
	}
	if _, err := rw.Write([]byte("chunk2")); err != nil {
		t.Fatalf("Write 2: %v", err)
	}
	if len(base.deadlines) != 3 {
		t.Fatalf("SetWriteDeadline calls = %d, want 3 (WriteHeader + 2 Writes)", len(base.deadlines))
	}
	if base.Body.String() != "chunk1chunk2" {
		t.Fatalf("body = %q, want chunk1chunk2", base.Body.String())
	}
}

func TestTranscriptCorrectionDiffAPIAndOfflineAssets(t *testing.T) {
	fx := newTestFixture(t)
	ctx := t.Context()

	if _, err := fx.store.Writer().ExecContext(ctx, `
		UPDATE transcript_segments
		SET corrected_text = '我们先过一下极薄 Web 管理台的飞书妙记设计。'
		WHERE session_id = 'sess-1' AND seq = 0
	`); err != nil {
		t.Fatalf("seed corrected_text: %v", err)
	}

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-1/transcript?page=1", nil)
	req.Header.Set("Authorization", "Bearer "+fx.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET transcript: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET transcript status = %d, want 200; body=%s", resp.StatusCode, raw)
	}

	var out service.TranscriptPageOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal transcript: %v", err)
	}
	if len(out.Entries) != 2 {
		t.Fatalf("entries len = %d, want 2", len(out.Entries))
	}
	if out.Entries[0].Text != "我们先过一下极薄 Web 管理台的飞书妙记设计。" ||
		out.Entries[0].RawText != "我们先过一下极薄 Web 管理台的设计。" {
		t.Fatalf("corrected entry mismatch: %+v", out.Entries[0])
	}
	if out.Entries[1].RawText != "" {
		t.Fatalf("uncorrected entry should omit raw_text, got %q", out.Entries[1].RawText)
	}

	assetChecks := []struct {
		path      string
		mustHave  []string
		forbidStr []string
	}{
		{
			path: "/",
			mustHave: []string{
				"transcript-diff-toggle", "显示校对原文",
				"panel-hotwords", "hotwords-add-form", "hotwords-input",
				"panel-ops", "jobs-list", "pullsync-sources", "plaud-token-form",
				"detail-edit-form", "detail-delete-confirm", "detail-delete-confirm-text", "filter-speaker",
			},
			forbidStr: []string{"http://", "https://", "onclick=", "style="},
		},
		{
			path: "/assets/app.js",
			mustHave: []string{
				"computeInlineDiffOps", "renderTranscriptDiffBox", "badge-corrected", "已校对", "显示校对原文", "隐藏校对原文", "raw_text",
				"/api/v1/search", "openSessionAtMs", "from_ms=", "from_seq=", "segment_seq",
				"pendingDeleteSessionId", "pendingSessionTarget", "resetAudioPlayer", "detailLoadingSessionId", "clearVisibleSessionDetail", "sessionMutSeq", "speakerRenameReqSeq",
				"/api/v1/hotwords", "parseHotwordsInput",
				"handleSessionEditSubmit", "handleConfirmDeleteSession", "/speakers/",
				"/api/v1/jobs", "/retry",
				"/api/v1/pullsync/status", "/api/v1/pullsync/plaud/token", "triggerPullSync",
			},
			forbidStr: []string{"innerHTML", "http://", "https://"},
		},
		{
			path: "/assets/app.css",
			mustHave: []string{
				".badge-corrected", ".transcript-diff-box", ".diff-del", ".diff-ins",
				".search-mode-bar", ".transcript-row-highlight", ".hotword-chip",
				".data-table", ".pullsync-card", ".speaker-rename-btn", ".confirm-bar",
			},
			forbidStr: []string{"http://", "https://"},
		},
	}
	for _, tc := range assetChecks {
		assetResp, err := http.Get(fx.ts.URL + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		bodyBytes, _ := io.ReadAll(assetResp.Body)
		_ = assetResp.Body.Close()
		if assetResp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", tc.path, assetResp.StatusCode)
		}
		body := string(bodyBytes)
		for _, want := range tc.mustHave {
			if !strings.Contains(body, want) {
				t.Fatalf("GET %s missing %q", tc.path, want)
			}
		}
		for _, forbid := range tc.forbidStr {
			if strings.Contains(body, forbid) {
				t.Fatalf("GET %s unexpectedly contains forbidden %q", tc.path, forbid)
			}
		}
	}
}

func TestTranscriptFromSeqJumpOnSameMillisecondDualTrack(t *testing.T) {
	fx := newTestFixture(t)
	ctx := t.Context()

	const ts = "2026-12-12T10:00:00Z"
	if _, err := fx.store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('sess-dual-seq', '同毫秒双轨分页', 'desktop_macos', ?, ?, 60000, 'done', ?, ?)
	`, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	longLeft := strings.Repeat("这是第一页左声道长文本，确保第二段进入第二页。", 15)
	if _, err := fx.store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES
			('sess-dual-seq', 0, '[我]', 'left', 5000, 9000, ?, 0.99, ?),
			('sess-dual-seq', 1, 'spk_1', 'right', 5000, 9500, '第二页右声道同毫秒关键发言，必须通过精确序号定位到第二页。', 0.98, ?)
	`, longLeft, ts, ts); err != nil {
		t.Fatalf("seed dual segments: %v", err)
	}

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-dual-seq/transcript?from_seq=1", nil)
	req.Header.Set("Authorization", "Bearer "+fx.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET transcript from_seq=1: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, raw)
	}
	var out service.TranscriptPageOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal transcript page: %v", err)
	}
	if out.Page != 2 || len(out.Entries) != 1 || out.Entries[0].Seq != 1 {
		t.Fatalf("from_seq=1 output = %+v, want page=2 seq=1", out)
	}

	badReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-dual-seq/transcript?from_seq=1&from_ms=5000", nil)
	badReq.Header.Set("Authorization", "Bearer "+fx.token)
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("GET conflicting from_seq+from_ms: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("conflicting from_seq+from_ms status = %d, want 400", badResp.StatusCode)
	}
}

func TestAudioContentTypeIncludesWebM(t *testing.T) {
	if got := audioContentType("webm", "clip.bin"); got != "audio/webm" {
		t.Fatalf("audioContentType(webm) = %q, want audio/webm", got)
	}
	if got := audioContentType("", "clip.webm"); got != "audio/webm" {
		t.Fatalf("audioContentType(.webm) = %q, want audio/webm", got)
	}
	if got := audioContentType("ogg_opus", "clip.wav"); got != "audio/ogg" {
		t.Fatalf("audioContentType(ogg_opus) = %q, want audio/ogg", got)
	}
}

func makeLegacyTestWAV(sampleRate uint32, durationMs int, seed byte) []byte {
	const (
		channels      = uint16(1)
		bitsPerSample = uint16(16)
	)
	blockAlign := channels * (bitsPerSample / 8)
	byteRate := sampleRate * uint32(blockAlign)
	numSamples := max(1, int(uint64(sampleRate)*uint64(durationMs)/1000))
	dataSize := uint32(numSamples) * uint32(blockAlign)

	buf := new(bytes.Buffer)
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36)+dataSize)
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(buf, binary.LittleEndian, channels)
	_ = binary.Write(buf, binary.LittleEndian, sampleRate)
	_ = binary.Write(buf, binary.LittleEndian, byteRate)
	_ = binary.Write(buf, binary.LittleEndian, blockAlign)
	_ = binary.Write(buf, binary.LittleEndian, bitsPerSample)
	buf.WriteString("data")
	_ = binary.Write(buf, binary.LittleEndian, dataSize)
	payload := bytes.Repeat([]byte{seed, seed ^ 0x55}, int(dataSize)/2+1)
	buf.Write(payload[:dataSize])
	return buf.Bytes()
}

func TestLegacyWAVHealMigratesPathCodecAndWebServesAudioOgg(t *testing.T) {
	ctx := t.Context()
	fx := newTestFixture(t)

	ingestSvc, err := ingest.NewService(fx.store, fx.archiveDir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	wavBytes := makeLegacyTestWAV(16000, 1000, 0x33)
	origSum := sha256.Sum256(wavBytes)
	origSHA := hex.EncodeToString(origSum[:])
	legacyStoragePath := "archive/2026/12/" + origSHA + ".wav"
	legacyDiskPath := filepath.Join(fx.archiveDir, "2026", "12", origSHA+".wav")

	// Seed a legacy .wav row (archive_sha256 == "") with a stale corrupt .wav file on disk.
	if err := os.MkdirAll(filepath.Dir(legacyDiskPath), 0o755); err != nil {
		t.Fatalf("mkdir legacy dir: %v", err)
	}
	if err := os.WriteFile(legacyDiskPath, []byte("corrupt-legacy-wav"), 0o600); err != nil {
		t.Fatalf("write stale legacy wav: %v", err)
	}

	const ts = "2026-12-15T12:00:00Z"
	if _, err := fx.store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
		VALUES ('sess-legacy-wav', 'Legacy WAV Session', 'manual_import', ?, ?, 1000, 'asset-legacy-wav', 'done', ?, ?)
	`, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed legacy session: %v", err)
	}
	if _, err := fx.store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (
			id, session_id, chunk_index, is_final_chunk, role, source_type, channel_layout,
			sample_rate_hz, codec, started_at, ended_at, duration_ms,
			sha256, archive_sha256, byte_size, storage_path, original_filename, meta_json, created_at
		) VALUES ('asset-legacy-wav', 'sess-legacy-wav', 0, 1, 'primary', 'manual_import', 'mono_mixed',
			16000, 'wav', ?, ?, 1000, ?, '', ?, ?, 'legacy.wav', '{}', ?)
	`, ts, ts, origSHA, len(wavBytes), legacyStoragePath, ts); err != nil {
		t.Fatalf("seed legacy asset: %v", err)
	}

	// Re-upload the original WAV to trigger heal + atomic migration to .ogg.
	res, err := ingestSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "manual_import",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     ts,
		DurationMs:    new(int64(1000)),
		SHA256:        origSHA,
	}, "legacy.wav", bytes.NewReader(wavBytes))
	if err != nil {
		t.Fatalf("re-upload heal legacy WAV: %v", err)
	}
	if !res.Deduplicated || res.SessionID != "sess-legacy-wav" || res.AssetID != "asset-legacy-wav" {
		t.Fatalf("unexpected heal result: %+v", res)
	}

	asset, err := fx.store.GetAudioAsset(ctx, "asset-legacy-wav")
	if err != nil {
		t.Fatalf("GetAudioAsset: %v", err)
	}
	wantOggPath := "archive/2026/12/" + origSHA + ".ogg"
	if asset.StoragePath != wantOggPath {
		t.Fatalf("healed storage_path = %q, want %q", asset.StoragePath, wantOggPath)
	}
	if asset.Codec != "ogg_opus" {
		t.Fatalf("healed codec = %q, want ogg_opus", asset.Codec)
	}
	if _, err := os.Stat(legacyDiskPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale legacy .wav file was not removed: stat err = %v", err)
	}

	healedDiskPath := filepath.Join(fx.archiveDir, "2026", "12", origSHA+".ogg")
	healedBytes, err := os.ReadFile(healedDiskPath)
	if err != nil {
		t.Fatalf("read healed .ogg: %v", err)
	}
	healedSum := sha256.Sum256(healedBytes)
	healedSHA := hex.EncodeToString(healedSum[:])
	if asset.ArchiveSHA256 != healedSHA || asset.ByteSize != int64(len(healedBytes)) || asset.SHA256 != origSHA {
		t.Fatalf("healed asset metadata mismatch: sha=%q archive_sha=%q (want %q) bytes=%d (want %d)",
			asset.SHA256, asset.ArchiveSHA256, healedSHA, asset.ByteSize, len(healedBytes))
	}
	intact, err := ingestSvc.IsAssetArchiveIntact(ctx, "asset-legacy-wav")
	if err != nil || !intact {
		t.Fatalf("IsAssetArchiveIntact = (%v, %v), want (true, nil)", intact, err)
	}

	// Verify Web endpoint serves the migrated archive with audio/ogg and valid OggS bytes.
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-legacy-wav/audio", nil)
	req.Header.Set("Authorization", "Bearer "+fx.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET migrated session audio: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET audio status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "audio/ogg" {
		t.Fatalf("Content-Type = %q, want audio/ogg", ct)
	}
	if len(body) <= 28 || string(body[:4]) != "OggS" || !bytes.Equal(body, healedBytes) {
		t.Fatalf("web audio response does not match migrated Ogg Opus bytes (len=%d)", len(body))
	}
}

func TestEmbeddedAppJSNoLegacyPrimaryBackupRefs(t *testing.T) {
	raw, err := staticEmbedFS.ReadFile("static/app.js")
	if err != nil {
		t.Fatalf("read embedded static/app.js: %v", err)
	}
	src := string(raw)
	legacyProp := strings.Join([]string{"is", "Primary"}, "")
	if strings.Contains(src, legacyProp) {
		t.Fatalf("embedded app.js still contains broken %s references", legacyProp)
	}
	legacyRole := `role === "` + strings.Join([]string{"back", "up"}, "") + `"`
	if strings.Contains(src, legacyRole) {
		t.Fatalf("embedded app.js still contains legacy %s branch", legacyRole)
	}
}

func TestEmbeddedOpsContainsComputeNodeAndBulkRetryUI(t *testing.T) {
	htmlRaw, err := staticEmbedFS.ReadFile("static/index.html")
	if err != nil {
		t.Fatalf("read embedded static/index.html: %v", err)
	}
	html := string(htmlRaw)
	for _, needle := range []string{"compute-node-ops-card", "compute-node-refresh-btn", "jobs-retry-failed-btn"} {
		if !strings.Contains(html, needle) {
			t.Fatalf("embedded index.html missing expected Ops element %q", needle)
		}
	}

	jsRaw, err := staticEmbedFS.ReadFile("static/app.js")
	if err != nil {
		t.Fatalf("read embedded static/app.js: %v", err)
	}
	js := string(jsRaw)
	for _, needle := range []string{"/api/v1/ops/status", "/api/v1/jobs/retry-failed", "loadOpsStatus", "retryAllFailedJobs"} {
		if !strings.Contains(js, needle) {
			t.Fatalf("embedded app.js missing expected Ops wiring %q", needle)
		}
	}
}

func TestStreamAudioReturns410GoneWhenPrunedWhileTranscriptRemains200(t *testing.T) {
	ctx := t.Context()
	fx := newTestFixture(t)

	ts := "2026-12-20T10:00:00Z"
	if _, err := fx.store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, summary, audio_pruned, created_at, updated_at)
		VALUES ('sess-pruned', '已瘦身噪声会话', 'media_or_noise', 'offline_bean', ?, ?, 60000, 'asset-pruned', 'done', '摘要保留', 1, ?, ?)
	`, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed pruned session: %v", err)
	}
	if _, err := fx.store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, audio_pruned, created_at)
		VALUES ('asset-pruned', 'sess-pruned', 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', ?, ?, 60000, 'sha-pruned', 1024, 'archive/2026/12/pruned.ogg', '{}', 1, ?)
	`, ts, ts, ts); err != nil {
		t.Fatalf("seed pruned asset: %v", err)
	}
	if _, err := fx.store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES ('sess-pruned', 'asset-pruned', 0, 'spk_0', 'mixed', 0, 5000, '音频清理后逐字稿仍可正常查看。', 0.9, ?)
	`, ts); err != nil {
		t.Fatalf("seed transcript segment: %v", err)
	}

	// Audio streaming returns 410 Gone with clear JSON body.
	audioReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+"/api/v1/sessions/sess-pruned/audio", nil)
	audioReq.Header.Set("Authorization", "Bearer "+fx.token)
	audioResp, err := http.DefaultClient.Do(audioReq)
	if err != nil {
		t.Fatalf("GET pruned audio: %v", err)
	}
	audioBody, _ := io.ReadAll(audioResp.Body)
	_ = audioResp.Body.Close()
	if audioResp.StatusCode != http.StatusGone {
		t.Fatalf("GET pruned audio status = %d, want 410; body=%s", audioResp.StatusCode, audioBody)
	}
	if !strings.Contains(string(audioBody), "pruned") {
		t.Fatalf("expected 410 body to explain audio was pruned, got %s", audioBody)
	}

	// Session detail and transcript still return 200 OK.
	for _, path := range []string{"/api/v1/sessions/sess-pruned", "/api/v1/sessions/sess-pruned/transcript"} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fx.ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+fx.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200; body=%s", path, resp.StatusCode, body)
		}
	}
}

func TestRestoreRawResetsTranscriptDiffToggleAndTier3CopyMatchesOps(t *testing.T) {
	htmlBytes, err := staticEmbedFS.ReadFile("static/index.html")
	if err != nil {
		t.Fatalf("read static/index.html: %v", err)
	}
	html := string(htmlBytes)
	for _, want := range []string{"整句重写", "多人拆句", "说话人纠偏", "开启多模态带音频精校"} {
		if !strings.Contains(html, want) {
			t.Fatalf("index.html Tier 3 copy missing %q", want)
		}
	}
	for _, stale := range []string{"锁定前置 ASR 时间戳与说话人归属", "稀疏错词校准", "开启多模态带音频稀疏校准"} {
		if strings.Contains(html, stale) {
			t.Fatalf("index.html still contains outdated Tier 3 copy %q", stale)
		}
	}

	appJSBytes, err := staticEmbedFS.ReadFile("static/app.js")
	if err != nil {
		t.Fatalf("read static/app.js: %v", err)
	}
	if strings.Contains(string(appJSBytes), "多模态稀疏校准") {
		t.Fatal("app.js still contains outdated Tier 3 copy 多模态稀疏校准")
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found in PATH")
	}
	script := `
const fs = require("node:fs");
const vm = require("node:vm");
const assert = require("node:assert/strict");

const html = fs.readFileSync("static/index.html", "utf8");
const ids = new Set(Array.from(html.matchAll(/\bid="([^"]+)"/g), (m) => m[1]));
const classes = (node) => String(node.className || "").split(/\s+/).filter(Boolean);
const walk = (node) => [node, ...node.children.flatMap(walk)];
function makeNode(tag = "div", id = "") {
  const node = {
    tagName: tag.toUpperCase(), id, className: "", children: [], listeners: {},
    dataset: {}, attributes: {}, style: {}, disabled: false, value: "", textContent: "", isConnected: true,
    appendChild(ch) { this.children.push(ch); ch.parentNode = this; return ch; },
    replaceChildren(...nodes) { this.children = nodes; for (const ch of nodes) ch.parentNode = this; this.textContent = ""; },
    addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); },
    setAttribute(k, v) { this.attributes[k] = String(v); },
    getAttribute(k) { return this.attributes[k] || ""; },
    removeAttribute(k) { delete this.attributes[k]; },
    querySelectorAll(sel) {
      if (sel.startsWith(".")) return walk(this).slice(1).filter((n) => classes(n).includes(sel.slice(1)));
      return [];
    },
    querySelector(sel) { return this.querySelectorAll(sel)[0] || null; },
    load() {}, pause() {}, focus() {}, scrollIntoView() {},
  };
  node.classList = {
    add(...cs) { node.className = Array.from(new Set([...classes(node), ...cs])).join(" "); },
    remove(...cs) { node.className = classes(node).filter((c) => !cs.includes(c)).join(" "); },
    contains(c) { return classes(node).includes(c); },
    toggle(c, force) {
      const set = new Set(classes(node));
      const add = force === undefined ? !set.has(c) : Boolean(force);
      if (add) set.add(c); else set.delete(c);
      node.className = Array.from(set).join(" ");
      return add;
    },
  };
  return node;
}

const byId = new Map(Array.from(ids, (id) => [id, makeNode("div", id)]));
const document = {
  readyState: "loading",
  getElementById(id) { return byId.get(id) || null; },
  createElement(tag) { return makeNode(tag); },
  createTextNode(text) { const n = makeNode("#text"); n.textContent = String(text); return n; },
  addEventListener() {},
  querySelectorAll() { return []; },
};

let restored = false;
const okResp = (data) => ({ ok: true, status: 200, text: async () => JSON.stringify(data) });
const fetch = async (url, opts = {}) => {
  if (url.endsWith("/transcript/restore-raw") && opts.method === "POST") {
    restored = true;
    return okResp({ session_id: "sess-1", restored_from_raw: true, segment_count: 1 });
  }
  if (url.includes("/transcript?")) {
    return okResp({
      session_id: "sess-1", page: 1, total_pages: 1, has_more: false,
      entries: [{ seq: 0, speaker_label: "spk_0", speaker: "spk_0", channel: "mixed", start_ms: 0, end_ms: 3000, text: "原始台词" }],
    });
  }
  return okResp({
    session_id: "sess-1", status: "done", has_raw_transcript: true, has_manual_edits: false,
    has_corrected_segments: false, refinement_summary: null,
    speakers: [{ speaker_label: "spk_0", talk_duration_ms: 3000, turn_count: 1, talk_ratio: 1 }],
    audio_assets: [],
  });
};

const ctx = { document, fetch, Headers, URLSearchParams, console, TextEncoder, TextDecoder, setTimeout, clearTimeout };
vm.createContext(ctx);
let source = fs.readFileSync("static/app.js", "utf8");
const marker = '  if (document.readyState === "loading") {';
source = source.replace(marker, "  globalThis.testAPI = { state, renderTranscriptEntries, handleConfirmRestoreRaw };\n" + marker);
vm.runInContext(source, ctx);

(async () => {
  const { state: st, renderTranscriptEntries, handleConfirmRestoreRaw } = ctx.testAPI;
  st.token = "tok";
  st.selectedSessionId = "sess-1";
  st.transcriptPage = 1;
  st.selectedSessionDetail = {
    session_id: "sess-1", status: "done", has_raw_transcript: true, has_manual_edits: true,
    refinement_summary: { rewritten: 1 }, speakers: [{ speaker_label: "spk_0" }], audio_assets: [],
  };
  st.transcriptEntries = [{
    seq: 0, speaker_label: "spk_0", speaker: "spk_0", channel: "mixed",
    start_ms: 0, end_ms: 3000, text: "改后台词", raw_text: "原始台词", refinement_kind: "rewrite",
  }];
  st.showAllCorrectionDiffs = true;
  renderTranscriptEntries();

  const toggleBtn = byId.get("transcript-diff-toggle");
  assert.equal(toggleBtn.classList.contains("hidden"), false, "toggle should be visible before restore");
  assert.equal(toggleBtn.textContent, "隐藏校对原文");

  await handleConfirmRestoreRaw();
  assert.equal(restored, true);
  assert.equal(st.showAllCorrectionDiffs, false, "showAllCorrectionDiffs must reset to false after restore");
  assert.equal(toggleBtn.classList.contains("hidden"), true, "toggle must be hidden after restore");
  assert.equal(toggleBtn.textContent, "显示校对原文");
  assert.equal(toggleBtn.getAttribute("aria-pressed"), "false");
})();
`
	cmd := exec.CommandContext(t.Context(), nodePath, "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node diff-toggle restore test failed: %v\n%s", err, string(out))
	}
}

func TestHandleGetStatsTimezoneAndRollingWindows(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	archiveDir := filepath.Join(dataDir, "archive")

	store, err := db.Open(ctx, filepath.Join(dataDir, "stats_tz.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	shLoc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	fixedNow := time.Date(2027, 1, 1, 19, 8, 0, 0, shLoc)

	appSvc, err := service.New(store, nil, service.WithNow(func() time.Time { return fixedNow }))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	// Seed December sessions (would be missed on Jan 1 under calendar month!) plus one Jan 1 session.
	for _, s := range []struct{ id, st, et string }{
		{"s-dec15", "2026-12-15T02:00:00Z", "2026-12-15T02:30:00Z"},
		{"s-dec29", "2026-12-29T02:00:00Z", "2026-12-29T02:30:00Z"},
		{"s-dec31-night", "2026-12-31T13:00:00Z", "2026-12-31T13:30:00Z"}, // 2026-12-31 21:00 +08
	} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES (?, ?, 'meeting', 'desktop_macos', 'feishu', ?, ?, 1800000, 'done', ?, ?)
		`, s.id, s.id, s.st, s.et, s.et, s.et); err != nil {
			t.Fatalf("seed %s: %v", s.id, err)
		}
	}

	const token = "stats-tz-token"
	h, err := New(Config{
		Service:    appSvc,
		ArchiveDir: archiveDir,
		AuthToken:  token,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)

	doGet := func(path string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, raw
	}

	// 1. Invalid timezone returns 400 Bad Request.
	if code, raw := doGet("/api/v1/stats?granularity=7d&timezone=Mars/Olympus_Mons"); code != http.StatusBadRequest {
		t.Fatalf("invalid timezone status = %d, want 400; body=%s", code, raw)
	}

	// 2. 30d on 2027-01-01 in Asia/Shanghai returns all 3 December sessions and ends at now (no future date).
	code, raw := doGet("/api/v1/stats?granularity=30d&timezone=Asia/Shanghai")
	if code != http.StatusOK {
		t.Fatalf("30d status = %d; body=%s", code, raw)
	}
	var out30d service.VoiceStatsOutput
	if err := json.Unmarshal(raw, &out30d); err != nil {
		t.Fatalf("unmarshal 30d: %v", err)
	}
	if out30d.From != "2026-12-03T00:00:00+08:00" || out30d.To != "2027-01-01T19:08:00+08:00" || out30d.SessionCount != 3 {
		t.Fatalf("unexpected 30d stats: %+v", out30d)
	}

	// 3. 7d on 2027-01-01 returns 2 sessions (Dec 29 + Dec 31 night) and ends at now.
	code, raw = doGet("/api/v1/stats?granularity=7d&timezone=%2B08%3A00")
	if code != http.StatusOK {
		t.Fatalf("7d status = %d; body=%s", code, raw)
	}
	var out7d service.VoiceStatsOutput
	if err := json.Unmarshal(raw, &out7d); err != nil {
		t.Fatalf("unmarshal 7d: %v", err)
	}
	if out7d.From != "2026-12-26T00:00:00+08:00" || out7d.To != "2027-01-01T19:08:00+08:00" || out7d.SessionCount != 2 {
		t.Fatalf("unexpected 7d stats: %+v", out7d)
	}

	// 4. 24h on 2027-01-01 19:08 +08 returns 1 session (Dec 31 21:00 +08).
	code, raw = doGet("/api/v1/stats?granularity=24h&timezone=Asia/Shanghai")
	if code != http.StatusOK {
		t.Fatalf("24h status = %d; body=%s", code, raw)
	}
	var out24h service.VoiceStatsOutput
	if err := json.Unmarshal(raw, &out24h); err != nil {
		t.Fatalf("unmarshal 24h: %v", err)
	}
	if out24h.From != "2026-12-31T19:08:00+08:00" || out24h.To != "2027-01-01T19:08:00+08:00" || out24h.SessionCount != 1 {
		t.Fatalf("unexpected 24h stats: %+v", out24h)
	}

	// 5. Legacy calendar granularity=month remains backward compatible (Jan 1..Feb 1, 0 sessions).
	code, raw = doGet("/api/v1/stats?granularity=month&timezone=Asia/Shanghai")
	if code != http.StatusOK {
		t.Fatalf("legacy month status = %d; body=%s", code, raw)
	}
	var outCalMonth service.VoiceStatsOutput
	if err := json.Unmarshal(raw, &outCalMonth); err != nil {
		t.Fatalf("unmarshal legacy month: %v", err)
	}
	if outCalMonth.From != "2027-01-01T00:00:00+08:00" || outCalMonth.To != "2027-02-01T00:00:00+08:00" || outCalMonth.SessionCount != 0 {
		t.Fatalf("unexpected legacy calendar month stats: %+v", outCalMonth)
	}
}

func TestStatsDashboardRollingGranularityAndTimezoneNodeVM(t *testing.T) {
	htmlBytes, err := staticEmbedFS.ReadFile("static/index.html")
	if err != nil {
		t.Fatalf("read embedded index.html: %v", err)
	}
	html := string(htmlBytes)
	for _, needle := range []string{
		`data-granularity="24h" type="button">近 24 小时</button>`,
		`data-granularity="7d" type="button">近 7 天</button>`,
		`data-granularity="30d" type="button">近 30 天</button>`,
	} {
		if !strings.Contains(html, needle) {
			t.Fatalf("embedded index.html missing %q", needle)
		}
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	script := `
const assert = require("node:assert/strict");
const fs = require("node:fs");
const vm = require("node:vm");

function makeClassList(initial = []) {
  const s = new Set(initial);
  return {
    add: (...c) => c.forEach((x) => s.add(x)),
    remove: (...c) => c.forEach((x) => s.delete(x)),
    toggle: (c, f) => (f === undefined ? (s.has(c) ? (s.delete(c), false) : (s.add(c), true)) : (f ? s.add(c) : s.delete(c), Boolean(f))),
    contains: (c) => s.has(c),
  };
}
function makeNode(id = "") {
  return {
    id, value: "", checked: false, disabled: false, textContent: "", className: "",
    dataset: {}, children: [], listeners: {}, style: {},
    classList: makeClassList(),
    setAttribute(k, v) { this[k] = v; },
    getAttribute(k) { return this[k] || ""; },
    removeAttribute(k) { delete this[k]; },
    addEventListener(t, fn) { (this.listeners[t] ||= []).push(fn); },
    appendChild(c) { this.children.push(c); return c; },
    replaceChildren(...n) { this.children = n; },
    querySelectorAll() { return []; },
    querySelector() { return null; },
    pause() {}, load() {}, reset() {}, focus() {},
  };
}
const byId = new Map();
const getEl = (id) => { if (!byId.has(id)) byId.set(id, makeNode(id)); return byId.get(id); };
const btn24h = makeNode("g-24h"); btn24h.dataset.granularity = "24h";
const btn7d = makeNode("g-7d"); btn7d.dataset.granularity = "7d"; btn7d.classList.add("active");
const btn30d = makeNode("g-30d"); btn30d.dataset.granularity = "30d";
const granButtons = [btn24h, btn7d, btn30d];

const document = {
  readyState: "complete",
  visibilityState: "visible",
  getElementById: getEl,
  createElement: (tag) => makeNode(tag),
  createTextNode: (text) => { const n = makeNode("#text"); n.textContent = String(text); return n; },
  addEventListener() {},
  querySelectorAll(sel) {
    if (sel === "[data-granularity]") return granButtons;
    return [];
  },
};

const statsRequests = [];
const okResp = (data) => ({ ok: true, status: 200, text: async () => JSON.stringify(data) });
const fetch = async (url) => {
  if (url.startsWith("/api/v1/stats?")) {
    statsRequests.push(url);
    const qs = new URLSearchParams(url.split("?")[1]);
    const g = qs.get("granularity");
    if (g === "24h") {
      return okResp({ period: "24h", from: "2026-12-31T19:08:00+08:00", to: "2027-01-01T19:08:00+08:00", total_duration_ms: 1800000, session_count: 1, total_turns: 4, self_talk_ratio: 0.5, self_talk_duration_ms: 900000, remote_talk_duration_ms: 900000, by_source_type: {}, by_source_app: {}, by_kind: {}, top_tags: [] });
    }
    if (g === "30d") {
      return okResp({ period: "30d", from: "2026-12-03T00:00:00+08:00", to: "2027-01-01T19:08:00+08:00", total_duration_ms: 5400000, session_count: 3, total_turns: 12, self_talk_ratio: 0.5, self_talk_duration_ms: 2700000, remote_talk_duration_ms: 2700000, by_source_type: {}, by_source_app: {}, by_kind: {}, top_tags: [] });
    }
    return okResp({ period: "7d", from: "2026-12-26T00:00:00+08:00", to: "2027-01-01T19:08:00+08:00", total_duration_ms: 3600000, session_count: 2, total_turns: 8, self_talk_ratio: 0.5, self_talk_duration_ms: 1800000, remote_talk_duration_ms: 1800000, by_source_type: {}, by_source_app: {}, by_kind: {}, top_tags: [] });
  }
  if (url.startsWith("/api/v1/drafts/count")) return okResp({ count: 0 });
  return okResp({});
};

const fakeIntl = {
  DateTimeFormat: () => ({ resolvedOptions: () => ({ timeZone: "Asia/Shanghai" }) }),
};
const makeStorage = () => {
  const m = new Map();
  return { getItem: (k) => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), removeItem: (k) => m.delete(k) };
};
const ctx = {
  document, fetch, Headers, URLSearchParams, Intl: fakeIntl, Date, console,
  sessionStorage: makeStorage(), localStorage: makeStorage(),
  TextEncoder, TextDecoder, setTimeout: () => 1, clearTimeout() {},
};
vm.createContext(ctx);
let source = fs.readFileSync("static/app.js", "utf8");
const marker = '  if (document.readyState === "loading") {';
source = source.replace(marker, "  globalThis.testAPI = { state, loadStats, buildStatsQuery, connectWithToken };\n" + marker);
vm.runInContext(source, ctx);

(async () => {
  const { state: st, loadStats, buildStatsQuery } = ctx.testAPI;
  assert.equal(st.granularity, "7d", "default granularity should be 7d");
  assert.equal(buildStatsQuery(), "/api/v1/stats?granularity=7d&timezone=Asia%2FShanghai");

  st.token = "tok";
  await loadStats();
  assert.equal(statsRequests.at(-1), "/api/v1/stats?granularity=7d&timezone=Asia%2FShanghai");
  assert.equal(byId.get("kpi-sessions").textContent, "2");
  assert.ok(!byId.get("kpi-range").textContent.includes("2027-01-04"), "7d range must not show future date");

  // Click 30d button (近 30 天)
  btn30d.listeners.click[0]();
  await new Promise((r) => setImmediate(r));
  assert.equal(st.granularity, "30d");
  assert.equal(statsRequests.at(-1), "/api/v1/stats?granularity=30d&timezone=Asia%2FShanghai");
  assert.equal(byId.get("kpi-sessions").textContent, "3");
  assert.ok(!byId.get("kpi-range").textContent.includes("2027-02-01"), "30d range must not show future date");

  // Click 24h button (近 24 小时)
  btn24h.listeners.click[0]();
  await new Promise((r) => setImmediate(r));
  assert.equal(st.granularity, "24h");
  assert.equal(statsRequests.at(-1), "/api/v1/stats?granularity=24h&timezone=Asia%2FShanghai");
  assert.equal(byId.get("kpi-sessions").textContent, "1");
})();
`
	cmd := exec.CommandContext(t.Context(), nodePath, "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node stats rolling granularity test failed: %v\n%s", err, string(out))
	}
}
