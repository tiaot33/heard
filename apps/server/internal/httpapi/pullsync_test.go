package httpapi

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/pullsync"
)

type testPullAdapter struct {
	name   string
	pollFn func(ctx context.Context, cursor string) (pullsync.PollResult, error)
}

func (a *testPullAdapter) Name() string { return a.name }
func (a *testPullAdapter) Poll(ctx context.Context, cursor string) (pullsync.PollResult, error) {
	return a.pollFn(ctx, cursor)
}

func setupPullSyncHTTPTest(t *testing.T, plaudAdapter, ankerAdapter pullsync.SourceAdapter, plaudTokenFile, ankerBin string) (*httptest.Server, *db.Store, string) {
	t.Helper()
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

	if plaudTokenFile == "" {
		plaudTokenFile = filepath.Join(dataDir, "plaud-tokens.json")
	}

	runner, err := pullsync.NewRunner(pullsync.RunnerConfig{
		Store:          store,
		Ingest:         ingestSvc,
		Logger:         logger,
		SecretProvider: func() []string { return pullsync.PlaudTokenSecrets(plaudTokenFile) },
	})
	if err != nil {
		t.Fatalf("pullsync.NewRunner: %v", err)
	}

	var schedules []pullsync.AdapterSchedule
	if plaudAdapter != nil {
		schedules = append(schedules, pullsync.AdapterSchedule{
			Adapter:      plaudAdapter,
			PollInterval: 3 * time.Minute,
		})
	}
	if ankerAdapter != nil {
		schedules = append(schedules, pullsync.AdapterSchedule{
			Adapter:      ankerAdapter,
			PollInterval: 7 * time.Minute,
		})
	}
	var sched *pullsync.Scheduler
	if len(schedules) > 0 {
		sched, err = pullsync.NewScheduler(pullsync.SchedulerConfig{
			Runner:    runner,
			Schedules: schedules,
			Logger:    logger,
		})
		if err != nil {
			t.Fatalf("pullsync.NewScheduler: %v", err)
		}
	}

	mgr, err := pullsync.NewManager(pullsync.ManagerConfig{
		Store:     store,
		Runner:    runner,
		Scheduler: sched,
		Plaud: pullsync.SourceConfig{
			Adapter:      plaudAdapter,
			Enabled:      plaudAdapter != nil,
			PollInterval: 3 * time.Minute,
		},
		PlaudTokenFile: plaudTokenFile,
		AnkerLark: pullsync.SourceConfig{
			Adapter:      ankerAdapter,
			Enabled:      ankerAdapter != nil,
			PollInterval: 7 * time.Minute,
		},
		AnkerLarkBin: ankerBin,
	})
	if err != nil {
		t.Fatalf("pullsync.NewManager: %v", err)
	}

	const authToken = "pullsync-test-secret"
	handler := NewHandler(ingestSvc, authToken, 10<<20, logger, WithPullSync(mgr))
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts, store, authToken
}

func TestPullSyncHTTPAuthEnforcement(t *testing.T) {
	ts, _, _ := setupPullSyncHTTPTest(t, nil, nil, "", "nonexistent-lark-cli")

	endpoints := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/pullsync/status", ""},
		{http.MethodPost, "/api/v1/pullsync/plaud/sync", ""},
		{http.MethodPost, "/api/v1/pullsync/plaud/token", `{"access_token":"abc"}`},
	}

	for _, ep := range endpoints {
		for _, authHeader := range []string{"", "Bearer wrong"} {
			req, _ := http.NewRequest(ep.method, ts.URL+ep.path, strings.NewReader(ep.body))
			if authHeader != "" {
				req.Header.Set("Authorization", authHeader)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("%s %s: %v", ep.method, ep.path, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("%s %s (auth=%q) status = %d, want 401", ep.method, ep.path, authHeader, resp.StatusCode)
			}
		}
	}
}

func TestPullSyncStatusRedactionAndChecks(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "plaud-tokens.json")
	futureMs := time.Now().UTC().Add(2 * time.Hour).UnixMilli()
	const (
		rawAccess  = "plaud_access_top_secret_98765"
		rawRefresh = "plaud_refresh_top_secret_54321"
	)
	if _, err := pullsync.ImportPlaudTokenJSON(
		[]byte(fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"expires_at":%d,"client_id":"cid-abc","scope":"files:read"}`, rawAccess, rawRefresh, futureMs)),
		tokenFile,
		"",
	); err != nil {
		t.Fatalf("seed token: %v", err)
	}

	fakeBin := filepath.Join(dir, "lark-cli")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write fake lark-cli: %v", err)
	}

	plaudAdapter := &testPullAdapter{
		name:   pullsync.PlaudSourceName,
		pollFn: func(context.Context, string) (pullsync.PollResult, error) { return pullsync.PollResult{}, nil },
	}
	ts, store, authToken := setupPullSyncHTTPTest(t, plaudAdapter, nil, tokenFile, fakeBin)

	// Seed DB cursor & error containing secret-looking material to verify defense-in-depth redaction.
	if err := store.SavePullSyncCursorSuccess(t.Context(), pullsync.PlaudSourceName, "v2chg:abc", time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("seed plaud cursor: %v", err)
	}
	if err := store.RecordPullSyncError(t.Context(), pullsync.AnkerLarkSourceName, `Authorization: Bearer super_secret_bearer_xyz {"refresh_token":"rt_hidden_999"}`, time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("seed anker error: %v", err)
	}

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/pullsync/status", nil)
	req.Header.Set("Authorization", "Bearer "+authToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET status: %v", err)
	}
	rawBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, want 200; body=%s", resp.StatusCode, rawBody)
	}

	bodyStr := string(rawBody)
	for _, secret := range []string{rawAccess, rawRefresh, "super_secret_bearer_xyz", "rt_hidden_999"} {
		if strings.Contains(bodyStr, secret) {
			t.Fatalf("secret %q leaked in GET /api/v1/pullsync/status response: %s", secret, bodyStr)
		}
	}

	var statusResp pullsync.StatusResponse
	if err := json.Unmarshal(rawBody, &statusResp); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if len(statusResp.Sources) != 2 {
		t.Fatalf("expected 2 sources, got %d", len(statusResp.Sources))
	}

	plaud := statusResp.Sources[0]
	if plaud.Source != pullsync.PlaudSourceName || !plaud.Enabled || plaud.PollInterval != "3m0s" || plaud.Cursor != "v2chg:abc" || plaud.LastSyncAt == "" {
		t.Fatalf("unexpected plaud status: %+v", plaud)
	}
	if plaud.Token == nil || !plaud.Token.Configured || !plaud.Token.Valid || !plaud.Token.HasRefreshToken || plaud.Token.ExpiresAt == "" {
		t.Fatalf("unexpected plaud token summary: %+v", plaud.Token)
	}

	anker := statusResp.Sources[1]
	if anker.Source != pullsync.AnkerLarkSourceName || anker.Enabled || anker.PollInterval != "7m0s" || anker.LastError == "" {
		t.Fatalf("unexpected anker status: %+v", anker)
	}
	if anker.Binary == nil || !anker.Binary.Available || anker.Binary.ResolvedPath == "" || anker.Binary.Error != "" {
		t.Fatalf("unexpected anker binary check: %+v", anker.Binary)
	}
}

func TestPullSyncManualTriggerAndConcurrencyLock(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var inFlight, maxInFlight, totalCalls atomic.Int32

	plaudAdapter := &testPullAdapter{
		name: pullsync.PlaudSourceName,
		pollFn: func(_ context.Context, cursor string) (pullsync.PollResult, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)

			n := totalCalls.Add(1)
			if n == 1 {
				close(entered)
				<-release
				return pullsync.PollResult{NextCursor: "cur-1"}, nil
			}
			return pullsync.PollResult{NextCursor: cursor + "-2"}, nil
		},
	}

	ts, _, authToken := setupPullSyncHTTPTest(t, plaudAdapter, nil, "", "/nonexistent/lark-cli")

	// Unknown source -> 404.
	reqUnknown, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/pullsync/unknown/sync", nil)
	reqUnknown.Header.Set("Authorization", "Bearer "+authToken)
	respUnknown, err := http.DefaultClient.Do(reqUnknown)
	if err != nil {
		t.Fatalf("POST unknown sync: %v", err)
	}
	_ = respUnknown.Body.Close()
	if respUnknown.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown source status = %d, want 404", respUnknown.StatusCode)
	}

	// Disabled built-in source -> 409.
	reqDisabled, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/pullsync/anker_lark/sync", nil)
	reqDisabled.Header.Set("Authorization", "Bearer "+authToken)
	respDisabled, err := http.DefaultClient.Do(reqDisabled)
	if err != nil {
		t.Fatalf("POST disabled sync: %v", err)
	}
	_ = respDisabled.Body.Close()
	if respDisabled.StatusCode != http.StatusConflict {
		t.Fatalf("disabled source status = %d, want 409", respDisabled.StatusCode)
	}

	// Concurrent manual triggers on enabled source must serialize via Runner mutex and report running=true while active.
	type syncResp struct {
		code  int
		stats pullsync.SyncStats
		err   error
	}
	results := make([]syncResp, 2)
	var wg sync.WaitGroup
	trigger := func(idx int) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/pullsync/plaud/sync", nil)
		req.Header.Set("Authorization", "Bearer "+authToken)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			results[idx] = syncResp{err: err}
			return
		}
		raw, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		var st pullsync.SyncStats
		_ = json.Unmarshal(raw, &st)
		results[idx] = syncResp{code: r.StatusCode, stats: st}
	}

	wg.Go(func() { trigger(0) })
	<-entered

	// Verify status endpoint observes running=true while sync is in flight and missing binary for anker_lark.
	statusReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/pullsync/status", nil)
	statusReq.Header.Set("Authorization", "Bearer "+authToken)
	statusResp, err := http.DefaultClient.Do(statusReq)
	if err != nil {
		t.Fatalf("GET status during sync: %v", err)
	}
	statusRaw, _ := io.ReadAll(statusResp.Body)
	_ = statusResp.Body.Close()
	var parsedStatus pullsync.StatusResponse
	if err := json.Unmarshal(statusRaw, &parsedStatus); err != nil {
		t.Fatalf("unmarshal status during sync: %v", err)
	}
	if !parsedStatus.Sources[0].Running {
		t.Fatalf("expected plaud running=true while SyncOnce is active, got %+v", parsedStatus.Sources[0])
	}
	if parsedStatus.Sources[1].Binary == nil || parsedStatus.Sources[1].Binary.Available || parsedStatus.Sources[1].Binary.Error == "" {
		t.Fatalf("expected missing lark-cli binary error, got %+v", parsedStatus.Sources[1].Binary)
	}

	wg.Go(func() { trigger(1) })
	time.Sleep(25 * time.Millisecond)
	close(release)
	wg.Wait()

	for i, res := range results {
		if res.err != nil || res.code != http.StatusOK {
			t.Fatalf("trigger[%d] = (code=%d err=%v), want 200", i, res.code, res.err)
		}
	}
	if maxInFlight.Load() != 1 {
		t.Fatalf("max concurrent Poll calls = %d, want 1 (per-source mutex violated)", maxInFlight.Load())
	}
	if totalCalls.Load() != 2 {
		t.Fatalf("total Poll calls = %d, want 2", totalCalls.Load())
	}
	if results[0].stats.Cursor != "cur-1" || results[1].stats.Cursor != "cur-1-2" {
		t.Fatalf("unexpected serialized cursors: first=%+v second=%+v", results[0].stats, results[1].stats)
	}
}

func TestPullSyncManualTriggerSanitizesUpstreamError(t *testing.T) {
	plaudAdapter := &testPullAdapter{
		name: pullsync.PlaudSourceName,
		pollFn: func(context.Context, string) (pullsync.PollResult, error) {
			return pullsync.PollResult{}, errors.New(`401 failed: Authorization: Bearer raw_bearer_leak_12345`)
		},
	}
	ts, _, authToken := setupPullSyncHTTPTest(t, plaudAdapter, nil, "", "lark-cli")

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/pullsync/plaud/sync", nil)
	req.Header.Set("Authorization", "Bearer "+authToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST sync: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("failed sync status = %d, want 502; body=%s", resp.StatusCode, raw)
	}
	if strings.Contains(string(raw), "raw_bearer_leak_12345") {
		t.Fatalf("raw secret leaked in error response: %s", raw)
	}
}

func TestPullSyncPlaudTokenImportValidationAndPermissions(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "plaud-tokens.json")
	ts, _, authToken := setupPullSyncHTTPTest(t, nil, nil, tokenFile, "lark-cli")

	// Valid import -> 200 OK, 0600 file on disk, safe metadata only.
	futureMs := time.Now().UTC().Add(time.Hour).UnixMilli()
	const (
		rawAccess  = "import_access_secret_alpha"
		rawRefresh = "import_refresh_secret_beta"
		rawScope   = "scope_never_echo_999"
	)
	payload := fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"expires_at":%d,"client_id":"cid-xyz","scope":%q}`, rawAccess, rawRefresh, futureMs, rawScope)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/pullsync/plaud/token", strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+authToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST plaud token: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST plaud token status = %d, want 200; body=%s", resp.StatusCode, raw)
	}
	for _, forbidden := range []string{rawAccess, rawRefresh, rawScope, `"scope"`} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("forbidden value %q echoed in POST /api/v1/pullsync/plaud/token response: %s", forbidden, raw)
		}
	}
	var tokStatus pullsync.PlaudTokenStatus
	if err := json.Unmarshal(raw, &tokStatus); err != nil {
		t.Fatalf("unmarshal token status: %v", err)
	}
	if !tokStatus.Configured || !tokStatus.Valid || !tokStatus.HasRefreshToken || !tokStatus.HasClientID || tokStatus.ExpiresAt == "" {
		t.Fatalf("unexpected token import status: %+v", tokStatus)
	}
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(tokenFile)
		if statErr != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 token file, got perm=%o err=%v", info.Mode().Perm(), statErr)
		}
	}

	// Invalid payloads (including unknown field typos) -> 400 and must NOT overwrite existing valid token file.
	for _, bad := range []string{"", "not-json", "[]", `{}`, `{"access_token":"a","auth_mode":"bogus"}`, `{"access_token":"a","refresh_toke":"typo"}`} {
		badReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/pullsync/plaud/token", strings.NewReader(bad))
		badReq.Header.Set("Authorization", "Bearer "+authToken)
		badResp, err := http.DefaultClient.Do(badReq)
		if err != nil {
			t.Fatalf("POST bad payload %q: %v", bad, err)
		}
		_ = badResp.Body.Close()
		if badResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad payload %q status = %d, want 400", bad, badResp.StatusCode)
		}
	}
	// Confirm existing valid token file was not overwritten by rejected typo request.
	if diskRaw, err := os.ReadFile(tokenFile); err != nil || !strings.Contains(string(diskRaw), rawAccess) {
		t.Fatalf("existing valid token file was clobbered after rejected import: err=%v", err)
	}

	// Oversized payload (> 64 KiB) -> 413.
	oversized := bytes.Repeat([]byte("a"), (64<<10)+100)
	overReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/pullsync/plaud/token", bytes.NewReader(oversized))
	overReq.Header.Set("Authorization", "Bearer "+authToken)
	overResp, err := http.DefaultClient.Do(overReq)
	if err != nil {
		t.Fatalf("POST oversized token: %v", err)
	}
	_ = overResp.Body.Close()
	if overResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized token status = %d, want 413", overResp.StatusCode)
	}

	// Misconfigured destination pointing to DB path must refuse without writing file or .lock.
	dbDest := filepath.Join(t.TempDir(), "heard.db")
	tsUnsafe, _, tokUnsafe := setupPullSyncHTTPTest(t, nil, nil, dbDest, "lark-cli")
	unsafeReq, _ := http.NewRequest(http.MethodPost, tsUnsafe.URL+"/api/v1/pullsync/plaud/token", strings.NewReader(payload))
	unsafeReq.Header.Set("Authorization", "Bearer "+tokUnsafe)
	unsafeResp, err := http.DefaultClient.Do(unsafeReq)
	if err != nil {
		t.Fatalf("POST unsafe dest: %v", err)
	}
	_ = unsafeResp.Body.Close()
	if unsafeResp.StatusCode == http.StatusOK {
		t.Fatalf("expected non-200 when PlaudTokenFile points to heard.db")
	}
	if _, statErr := os.Stat(dbDest); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("heard.db should not have been created by token import; statErr=%v", statErr)
	}
	if _, statErr := os.Stat(dbDest + ".lock"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("heard.db.lock should not have been created by rejected token import; statErr=%v", statErr)
	}
}

func TestPullSyncTokenImportBlockedMidSyncAndAbortsOnCanceledCtx(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "plaud-tokens.json")
	futureMs := time.Now().UTC().Add(time.Hour).UnixMilli()
	if _, err := pullsync.ImportPlaudTokenJSON(
		[]byte(fmt.Sprintf(`{"access_token":"account_a_secret_tok","refresh_token":"account_a_refresh","expires_at":%d,"client_id":"cid-a"}`, futureMs)),
		tokenFile,
		"",
	); err != nil {
		t.Fatalf("seed account A token: %v", err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var sawTokenAfterRelease atomic.Value

	plaudAdapter := &testPullAdapter{
		name: pullsync.PlaudSourceName,
		pollFn: func(context.Context, string) (pullsync.PollResult, error) {
			close(entered)
			<-release
			// Token on disk MUST still belong to account A until Poll finishes.
			raw, _ := os.ReadFile(tokenFile)
			sawTokenAfterRelease.Store(string(raw))
			return pullsync.PollResult{NextCursor: "cur-a"}, nil
		},
	}

	ts, _, authToken := setupPullSyncHTTPTest(t, plaudAdapter, nil, tokenFile, "lark-cli")

	syncDone := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/pullsync/plaud/sync", nil)
		req.Header.Set("Authorization", "Bearer "+authToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			syncDone <- -1
			return
		}
		_ = resp.Body.Close()
		syncDone <- resp.StatusCode
	}()
	<-entered

	// 1. A canceled token import waiting for the source lock must abort promptly and never write account C.
	cancelCtx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()
	cancelPayload := fmt.Sprintf(`{"access_token":"account_c_canceled","expires_at":%d}`, futureMs)
	cancelReq, _ := http.NewRequestWithContext(cancelCtx, http.MethodPost, ts.URL+"/api/v1/pullsync/plaud/token", strings.NewReader(cancelPayload))
	cancelReq.Header.Set("Authorization", "Bearer "+authToken)
	if resp, err := http.DefaultClient.Do(cancelReq); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected canceled token import to abort, got status %d", resp.StatusCode)
	}

	// 2. A canceled manual sync waiting for the source lock must also abort promptly without blocking.
	cancelSyncCtx, cancelSync := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancelSync()
	cancelSyncReq, _ := http.NewRequestWithContext(cancelSyncCtx, http.MethodPost, ts.URL+"/api/v1/pullsync/plaud/sync", nil)
	cancelSyncReq.Header.Set("Authorization", "Bearer "+authToken)
	if resp, err := http.DefaultClient.Do(cancelSyncReq); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected canceled manual sync to abort, got status %d", resp.StatusCode)
	}

	// 3. A live token import started mid-sync must wait for sync completion before replacing account A with account B.
	importDone := make(chan int, 1)
	importPayload := fmt.Sprintf(`{"access_token":"account_b_secret_tok","refresh_token":"account_b_refresh","expires_at":%d,"client_id":"cid-b"}`, futureMs)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/pullsync/plaud/token", strings.NewReader(importPayload))
		req.Header.Set("Authorization", "Bearer "+authToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			importDone <- -1
			return
		}
		_ = resp.Body.Close()
		importDone <- resp.StatusCode
	}()

	time.Sleep(40 * time.Millisecond)
	select {
	case code := <-importDone:
		t.Fatalf("token import finished mid-sync (code=%d) before plaud lock was released", code)
	default:
	}

	close(release)
	if code := <-syncDone; code != http.StatusOK {
		t.Fatalf("sync status = %d, want 200", code)
	}
	if code := <-importDone; code != http.StatusOK {
		t.Fatalf("queued token import status = %d, want 200", code)
	}

	if duringSync, _ := sawTokenAfterRelease.Load().(string); !strings.Contains(duringSync, "account_a_secret_tok") || strings.Contains(duringSync, "account_b_secret_tok") {
		t.Fatalf("token was swapped during in-flight sync: %q", duringSync)
	}
	afterDisk, err := os.ReadFile(tokenFile)
	if err != nil || !strings.Contains(string(afterDisk), "account_b_secret_tok") || strings.Contains(string(afterDisk), "account_c_canceled") {
		t.Fatalf("unexpected final token file contents: err=%v body=%q", err, string(afterDisk))
	}
}

func TestPullSyncOpaqueTokenSecretsRedactedInErrorsAndStatus(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "plaud-tokens.json")
	futureMs := time.Now().UTC().Add(time.Hour).UnixMilli()
	const (
		opaqueAccess  = "opaque_plaud_acc_99182736"
		opaqueRefresh = "opaque_plaud_ref_66554433"
		sensitiveScope = "private_scope_value_xyz"
	)
	if _, err := pullsync.ImportPlaudTokenJSON(
		[]byte(fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"expires_at":%d,"client_id":"cid-1","scope":%q}`, opaqueAccess, opaqueRefresh, futureMs, sensitiveScope)),
		tokenFile,
		"",
	); err != nil {
		t.Fatalf("seed opaque token: %v", err)
	}

	plaudAdapter := &testPullAdapter{
		name: pullsync.PlaudSourceName,
		pollFn: func(context.Context, string) (pullsync.PollResult, error) {
			return pullsync.PollResult{}, fmt.Errorf("upstream rejected %s and %s", opaqueAccess, opaqueRefresh)
		},
	}

	ts, store, authToken := setupPullSyncHTTPTest(t, plaudAdapter, nil, tokenFile, "lark-cli")

	syncReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/pullsync/plaud/sync", nil)
	syncReq.Header.Set("Authorization", "Bearer "+authToken)
	syncResp, err := http.DefaultClient.Do(syncReq)
	if err != nil {
		t.Fatalf("POST sync: %v", err)
	}
	syncRaw, _ := io.ReadAll(syncResp.Body)
	_ = syncResp.Body.Close()
	if syncResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("failed sync status = %d, want 502; body=%s", syncResp.StatusCode, syncRaw)
	}

	cur, _, err := store.GetPullSyncCursor(t.Context(), pullsync.PlaudSourceName)
	if err != nil {
		t.Fatalf("GetPullSyncCursor: %v", err)
	}

	statusReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/pullsync/status", nil)
	statusReq.Header.Set("Authorization", "Bearer "+authToken)
	statusResp, err := http.DefaultClient.Do(statusReq)
	if err != nil {
		t.Fatalf("GET status: %v", err)
	}
	statusRaw, _ := io.ReadAll(statusResp.Body)
	_ = statusResp.Body.Close()

	for _, secret := range []string{opaqueAccess, opaqueRefresh} {
		if strings.Contains(string(syncRaw), secret) {
			t.Fatalf("opaque secret %q leaked in sync error response: %s", secret, syncRaw)
		}
		if strings.Contains(cur.LastError, secret) {
			t.Fatalf("opaque secret %q leaked in stored last_error: %q", secret, cur.LastError)
		}
		if strings.Contains(string(statusRaw), secret) {
			t.Fatalf("opaque secret %q leaked in status response: %s", secret, statusRaw)
		}
	}
	if strings.Contains(string(statusRaw), sensitiveScope) || strings.Contains(string(statusRaw), `"scope"`) {
		t.Fatalf("scope field leaked in status response: %s", statusRaw)
	}
}
