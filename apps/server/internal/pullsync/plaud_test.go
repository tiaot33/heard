package pullsync

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/service"
)

func makeFakeJWT(alg string, exp int64) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"alg":%q,"typ":"JWT"}`, alg)))
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"sub":"user-1","exp":%d}`, exp)))
	return hdr + "." + payload + ".fakesignature123456"
}

func writeTestPlaudToken(t *testing.T, dir string, tok PlaudTokenSet) string {
	t.Helper()
	path := filepath.Join(dir, "plaud-tokens.json")
	store, err := NewPlaudTokenStore(path)
	if err != nil {
		t.Fatalf("NewPlaudTokenStore: %v", err)
	}
	if err := store.Save(tok); err != nil {
		t.Fatalf("Save token: %v", err)
	}
	return path
}

func TestPlaudAdapterMultiPageChangesCursorAndDeduplication(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)

	wav1 := makeTestWAV(1, 16000, 2000, 0x11)
	wav2 := makeTestWAV(1, 16000, 2000, 0x22)
	deskWAV := makeTestWAV(2, 16000, 2000, 0x33)

	rec1Start := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	rec2Start := time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC)

	// Seed a desktop dual-track recording overlapping rec-1 to verify offline_bean backup merge.
	deskRes, err := ingestSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "desktop_macos",
		SourceApp:     "feishu",
		DeviceName:    "macbook",
		ChannelLayout: "dual_me_remote",
		Codec:         "wav",
		StartedAt:     rec1Start.Format(time.RFC3339),
		EndedAt:       rec1Start.Add(2 * time.Second).Format(time.RFC3339),
		DurationMs:    new(int64(2000)),
		SHA256:        sha256HexBytes(deskWAV),
	}, "desk.wav", bytes.NewReader(deskWAV))
	if err != nil {
		t.Fatalf("ingest desktop wav: %v", err)
	}

	var getRecCalls, downloadCalls atomic.Int32
	var cdnGotAuth atomic.Bool
	var srvURL string

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/read/get_changes", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer plaud-valid-access" {
			http.Error(w, `{"error":{"code":"AUTH_REQUIRED"}}`, http.StatusUnauthorized)
			return
		}
		var req plaudChangesRequest
		if err := json.UnmarshalRead(r.Body, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Cursor {
		case "":
			_, _ = fmt.Fprintf(w, `{
				"schema_version": "1",
				"nodes": [
					{"node_id": "n-1", "name": "Morning Standup", "is_deleted": false, "trash_info": null},
					{"node_id": "n-trashed", "name": "Deleted Note", "is_deleted": true, "trash_info": {"trashed_at": 1700000000}},
					{"node_id": "n-doc", "name": "Design Spec", "is_deleted": false}
				],
				"files": [
					{
						"meta": {
							"file_id": "rec-1",
							"node_id": "n-1",
							"file_type": "REC",
							"duration_ms": 2000,
							"start_time": %d
						},
						"objects": [
							{"object_id": "obj-1", "object_type": "AUDIO", "mime_type": "audio/wav", "object_size": %d}
						]
					},
					{
						"meta": {"file_id": "rec-trashed", "node_id": "n-trashed", "file_type": "REC", "start_time": %d},
						"objects": [{"object_id": "obj-t", "object_type": "AUDIO", "mime_type": "audio/wav", "object_size": %d}]
					},
					{
						"meta": {"file_id": "doc-1", "node_id": "n-doc", "file_type": "PDF"},
						"objects": [{"object_id": "obj-d", "object_type": "PDF", "mime_type": "application/pdf", "object_size": 100}]
					}
				],
				"has_more": true,
				"next_cursor": "cur-page-1",
				"checkpoint": "cur-page-1"
			}`, rec1Start.UnixMilli(), len(wav1), rec1Start.UnixMilli(), len(wav1))
		case "cur-page-1":
			_, _ = fmt.Fprintf(w, `{
				"schema_version": "1",
				"nodes": [
					{"node_id": "n-2", "name": "Client Demo", "is_deleted": false}
				],
				"files": [
					{
						"meta": {
							"file_id": "rec-1",
							"node_id": "n-1",
							"file_type": "REC",
							"duration_ms": 2000,
							"start_time": %d
						},
						"objects": [
							{"object_id": "obj-1", "object_type": "AUDIO", "mime_type": "audio/wav", "object_size": %d}
						]
					},
					{
						"meta": {
							"file_id": "rec-2",
							"node_id": "n-2",
							"file_type": "REC",
							"original_filename": "client-demo.wav",
							"duration": 2000,
							"created_at": %q
						},
						"objects": [
							{"object_id": "obj-2", "object_type": "AUDIO", "mime_type": "audio/wav", "object_size": %d}
						]
					}
				],
				"has_more": false,
				"next_cursor": null,
				"checkpoint": "ckpt-final"
			}`, rec1Start.UnixMilli(), len(wav1), rec2Start.Format(time.RFC3339), len(wav2))
		case "ckpt-final":
			_, _ = io.WriteString(w, `{"schema_version":"1","nodes":[],"files":[],"has_more":false,"next_cursor":null,"checkpoint":"ckpt-final"}`)
		default:
			http.Error(w, "unexpected cursor", http.StatusBadRequest)
		}
	})
	mux.HandleFunc("POST /api/v2/read/get_recording", func(w http.ResponseWriter, r *http.Request) {
		getRecCalls.Add(1)
		var req plaudGetRecordingRequest
		if err := json.UnmarshalRead(r.Body, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if !req.IncludeDownloads {
			http.Error(w, "expected include_downloads=true", http.StatusBadRequest)
			return
		}
		size := len(wav1)
		if req.FileID == "rec-2" {
			size = len(wav2)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{
			"schema_version": "1",
			"metadata": {"file_id": %q, "file_type": "REC"},
			"contents": [{
				"object_id": "obj-audio",
				"content_type": "AUDIO",
				"mime_type": "audio/wav",
				"object_size": %d,
				"download_available": true,
				"download_url": "%s/cdn/%s?X-Amz-Signature=topsecret-sig"
			}]
		}`, req.FileID, size, srvURL, req.FileID)
	})
	mux.HandleFunc("GET /cdn/{id}", func(w http.ResponseWriter, r *http.Request) {
		downloadCalls.Add(1)
		if r.Header.Get("Authorization") != "" {
			cdnGotAuth.Store(true)
		}
		w.Header().Set("Content-Type", "audio/wav")
		if r.PathValue("id") == "rec-2" {
			_, _ = w.Write(wav2)
			return
		}
		_, _ = w.Write(wav1)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	tokPath := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{
		AccessToken: "plaud-valid-access",
		ExpiresAt:   now.Add(time.Hour).UnixMilli(),
		AuthMode:    "oauth2",
	})

	adapter, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL: srv.URL,
		TokenFile:  tokPath,
		HTTPClient: srv.Client(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter: %v", err)
	}

	runner, err := NewRunner(RunnerConfig{
		Store:  store,
		Ingest: ingestSvc,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	stats, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	if stats.Pages != 2 || stats.Ingested != 2 || stats.Skipped != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if _, rawCur, err := decodeChangesCursor(stats.Cursor); err != nil || rawCur != "ckpt-final" {
		t.Fatalf("unexpected cursor %q (raw=%q err=%v)", stats.Cursor, rawCur, err)
	}
	if getRecCalls.Load() != 2 || downloadCalls.Load() != 2 {
		t.Fatalf("calls = (get_recording=%d, download=%d), want (2, 2)", getRecCalls.Load(), downloadCalls.Load())
	}
	if cdnGotAuth.Load() {
		t.Fatal("CDN download request must not receive Plaud Authorization header")
	}

	item1, ok, err := store.GetPullSyncItem(ctx, PlaudSourceName, "rec-1")
	if err != nil || !ok || item1.SessionID == "" || item1.SessionID == deskRes.SessionID {
		t.Fatalf("rec-1 item = (%+v, %v, %v), want distinct session from %q", item1, ok, err, deskRes.SessionID)
	}
	var role1 string
	if err := store.Reader().QueryRowContext(ctx, `SELECT role FROM audio_assets WHERE id = ?`, item1.AssetID).Scan(&role1); err != nil {
		t.Fatalf("query rec-1 role: %v", err)
	}
	if role1 != "primary" {
		t.Fatalf("rec-1 role = %q, want primary", role1)
	}

	// Verify rec-2 created its own offline_bean session with TitleHint.
	item2, ok, err := store.GetPullSyncItem(ctx, PlaudSourceName, "rec-2")
	if err != nil || !ok {
		t.Fatalf("rec-2 item = (%+v, %v, %v)", item2, ok, err)
	}
	var title2, srcType2, devName2, srcApp2 string
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT s.title, a.source_type, a.device_name, a.source_app
		FROM sessions s JOIN audio_assets a ON a.session_id = s.id
		WHERE a.id = ?
	`, item2.AssetID).Scan(&title2, &srcType2, &devName2, &srcApp2); err != nil {
		t.Fatalf("query rec-2 session: %v", err)
	}
	if title2 != "Client Demo" || srcType2 != "offline_bean" || devName2 != "plaud" || srcApp2 != "plaud" {
		t.Fatalf("unexpected rec-2 metadata: title=%q srcType=%q dev=%q app=%q", title2, srcType2, devName2, srcApp2)
	}

	// Subsequent empty poll at checkpoint must be a no-op with zero get_recording calls.
	stats2, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("second SyncOnce: %v", err)
	}
	if stats2.Pages != 1 || stats2.Ingested != 0 || stats2.Skipped != 0 || stats2.Cursor != stats.Cursor {
		t.Fatalf("unexpected empty poll stats: %+v", stats2)
	}
	if getRecCalls.Load() != 2 {
		t.Fatalf("get_recording calls increased on empty poll: %d", getRecCalls.Load())
	}
}

func TestPlaudAdapterPartialFailurePreservesCursor(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)

	wavA := makeTestWAV(1, 8000, 1000, 0x41)
	wavB := makeTestWAV(1, 8000, 1000, 0x42)
	var failB atomic.Bool
	failB.Store(true)
	var dlACount, dlBCount atomic.Int32
	var srvURL string

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/read/get_changes", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{
			"nodes": [],
			"files": [
				{"meta": {"file_id": "rec-a", "file_type": "REC", "start_time": 1765500000000}, "objects": [{"object_id": "oa", "object_type": "AUDIO", "mime_type": "audio/wav", "object_size": %d}]},
				{"meta": {"file_id": "rec-b", "file_type": "REC", "start_time": 1765503600000}, "objects": [{"object_id": "ob", "object_type": "AUDIO", "mime_type": "audio/wav", "object_size": %d}]}
			],
			"has_more": false,
			"next_cursor": null,
			"checkpoint": "ckpt-after-ab"
		}`, len(wavA), len(wavB))
	})
	mux.HandleFunc("POST /api/v2/read/get_recording", func(w http.ResponseWriter, r *http.Request) {
		var req plaudGetRecordingRequest
		_ = json.UnmarshalRead(r.Body, &req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"contents":[{"object_id":"o","content_type":"AUDIO","download_available":true,"download_url":"%s/dl/%s"}]}`, srvURL, req.FileID)
	})
	mux.HandleFunc("GET /dl/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == "rec-a" {
			dlACount.Add(1)
			_, _ = w.Write(wavA)
			return
		}
		dlBCount.Add(1)
		if failB.Load() {
			http.Error(w, "upstream failure", http.StatusBadGateway)
			return
		}
		_, _ = w.Write(wavB)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	tokPath := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{
		AccessToken: "tok-ok",
		ExpiresAt:   now.Add(time.Hour).UnixMilli(),
	})
	adapter, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL: srv.URL,
		TokenFile:  tokPath,
		HTTPClient: srv.Client(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter: %v", err)
	}
	runner, err := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	if _, err := runner.SyncOnce(ctx, adapter); err == nil {
		t.Fatal("expected SyncOnce failure when rec-b download fails")
	}
	cur, ok, err := store.GetPullSyncCursor(ctx, PlaudSourceName)
	if err != nil || !ok || cur.Cursor != "" {
		t.Fatalf("cursor advanced despite partial failure: (%+v, %v, %v)", cur, ok, err)
	}

	failB.Store(false)
	stats, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("retry SyncOnce: %v", err)
	}
	if stats.Ingested != 1 || stats.Skipped != 1 {
		t.Fatalf("unexpected retry stats: %+v", stats)
	}
	if _, rawCur, err := decodeChangesCursor(stats.Cursor); err != nil || rawCur != "ckpt-after-ab" {
		t.Fatalf("unexpected retry cursor %q (raw=%q err=%v)", stats.Cursor, rawCur, err)
	}
	if dlACount.Load() != 1 || dlBCount.Load() != 2 {
		t.Fatalf("download counts = (a=%d, b=%d), want (1, 2)", dlACount.Load(), dlBCount.Load())
	}
}

func TestPlaudAdapterExpiredDownloadLinkRetriesAndRecovers(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)
	wav := makeTestWAV(1, 8000, 1000, 0x51)

	var linkGen atomic.Int32
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/read/get_changes", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{
			"files": [{"meta": {"file_id": "rec-exp", "file_type": "REC", "start_time": 1765500000000}, "objects": [{"object_id": "o1", "object_type": "AUDIO", "mime_type": "audio/wav"}]}],
			"has_more": false,
			"checkpoint": "ckpt-exp"
		}`)
	})
	mux.HandleFunc("POST /api/v2/read/get_recording", func(w http.ResponseWriter, r *http.Request) {
		n := linkGen.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"contents":[{"object_id":"o1","content_type":"AUDIO","download_available":true,"download_url":"%s/dl/%d?X-Amz-Signature=secret_sig_%d"}]}`, srvURL, n, n)
	})
	mux.HandleFunc("GET /dl/{attempt}", func(w http.ResponseWriter, r *http.Request) {
		switch r.PathValue("attempt") {
		case "1":
			http.Error(w, "expired", http.StatusForbidden)
		case "2":
			http.Error(w, "gone", http.StatusGone)
		default:
			_, _ = w.Write(wav)
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	tokPath := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{AccessToken: "tok", ExpiresAt: now.Add(time.Hour).UnixMilli()})
	adapter, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL:         srv.URL,
		TokenFile:          tokPath,
		MaxDownloadRetries: 2,
		HTTPClient:         srv.Client(),
		Now:                func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter: %v", err)
	}
	runner, err := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	stats, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("SyncOnce should recover after expired links: %v", err)
	}
	if stats.Ingested != 1 || linkGen.Load() != 3 {
		t.Fatalf("stats=%+v linkGen=%d, want ingested=1 linkGen=3", stats, linkGen.Load())
	}

	// Exhausted retries case: always returns 401 -> ErrPlaudDownloadExpired with zero leaked signature.
	always401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/read/get_recording" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"contents":[{"object_id":"o1","content_type":"AUDIO","download_available":true,"download_url":"http://%s/dl?X-Amz-Signature=LEAK_ME_NOT"}]}`, r.Host)
			return
		}
		http.Error(w, "expired", http.StatusUnauthorized)
	}))
	defer always401.Close()

	exhaustAdapter, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL:         always401.URL,
		TokenFile:          tokPath,
		MaxDownloadRetries: 1,
		HTTPClient:         always401.Client(),
		Now:                func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter exhaust: %v", err)
	}
	_, err = exhaustAdapter.openRecordingAudio(ctx, "rec-dead")
	if !errors.Is(err, ErrPlaudDownloadExpired) {
		t.Fatalf("err = %v, want ErrPlaudDownloadExpired", err)
	}
	if strings.Contains(err.Error(), "LEAK_ME_NOT") {
		t.Fatalf("download signature leaked in error: %v", err)
	}
}

func TestPlaudAdapterOversizedFileRejectedWithoutOOM(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	tokPath := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{AccessToken: "tok", ExpiresAt: now.Add(time.Hour).UnixMilli()})

	// Hard cap > 512 MiB must be rejected by constructor.
	if _, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL:   "https://example.test",
		TokenFile:    tokPath,
		MaxFileBytes: DefaultPlaudMaxFileBytes + 1,
	}); err == nil {
		t.Fatal("expected constructor error when MaxFileBytes > 512 MiB")
	}

	const limit = 1024
	var dlCalled atomic.Bool
	var mode atomic.Int32 // 1=object_size, 2=content-length, 3=chunked stream overflow
	var srvURL string

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/read/get_recording", func(w http.ResponseWriter, r *http.Request) {
		objSize := int64(512)
		if mode.Load() == 1 {
			objSize = DefaultPlaudMaxFileBytes + 10
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"contents":[{"object_id":"o1","content_type":"AUDIO","object_size":%d,"download_available":true,"download_url":"%s/dl"}]}`, objSize, srvURL)
	})
	mux.HandleFunc("GET /dl", func(w http.ResponseWriter, r *http.Request) {
		dlCalled.Store(true)
		switch mode.Load() {
		case 2:
			w.Header().Set("Content-Length", fmt.Sprintf("%d", limit+100))
			w.WriteHeader(http.StatusOK)
		case 3:
			// Force chunked transfer (unknown Content-Length) exceeding limit.
			flusher, _ := w.(http.Flusher)
			w.WriteHeader(http.StatusOK)
			chunk := bytes.Repeat([]byte("A"), 512)
			for range 4 {
				_, _ = w.Write(chunk)
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	adapter, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL:   srv.URL,
		TokenFile:    tokPath,
		MaxFileBytes: limit,
		HTTPClient:   srv.Client(),
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter: %v", err)
	}

	// 1. Metadata object_size > 512 MiB rejected before opening download connection.
	mode.Store(1)
	dlCalled.Store(false)
	if _, err := adapter.openRecordingAudio(ctx, "rec-huge-meta"); !errors.Is(err, ErrPlaudFileTooLarge) {
		t.Fatalf("mode 1 err = %v, want ErrPlaudFileTooLarge", err)
	}
	if dlCalled.Load() {
		t.Fatal("download endpoint should not be called when object_size already exceeds limit")
	}

	// 2. Content-Length > limit rejected before returning stream.
	mode.Store(2)
	if _, err := adapter.openRecordingAudio(ctx, "rec-huge-cl"); !errors.Is(err, ErrPlaudFileTooLarge) {
		t.Fatalf("mode 2 err = %v, want ErrPlaudFileTooLarge", err)
	}

	// 3. Chunked stream exceeding limit rejected mid-stream without buffering.
	mode.Store(3)
	rc, err := adapter.openRecordingAudio(ctx, "rec-huge-stream")
	if err != nil {
		t.Fatalf("mode 3 openRecordingAudio: %v", err)
	}
	defer rc.Close()
	_, copyErr := io.Copy(io.Discard, rc)
	if !errors.Is(copyErr, ErrPlaudFileTooLarge) {
		t.Fatalf("mode 3 copy err = %v, want ErrPlaudFileTooLarge", copyErr)
	}
}

func TestPlaudTokenImportPermissionsRefreshAndRevocation(t *testing.T) {
	ctx := t.Context()
	srcDir := t.TempDir()
	dstDir := t.TempDir()

	// Write source CLI token (with loose 0644) + companion oauth-client-cli.json.
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	srcTokenPath := filepath.Join(srcDir, "tokens-identity.json")
	if err := os.WriteFile(srcTokenPath, []byte(fmt.Sprintf(`{
		"access_token": "old-access-secret",
		"refresh_token": "old-refresh-secret",
		"token_type": "Bearer",
		"expires_at": %d,
		"scope": "files-all file-audio"
	}`, now.Add(30*time.Second).UnixMilli())), 0o644); err != nil {
		t.Fatalf("write src token: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "oauth-client-cli.json"), []byte(`{"client_id":"dcr-client-42"}`), 0o600); err != nil {
		t.Fatalf("write companion client: %v", err)
	}

	dstTokenPath := filepath.Join(dstDir, "plaud-tokens.json")
	summary, err := ImportPlaudTokenFile(srcTokenPath, dstTokenPath, "")
	if err != nil {
		t.Fatalf("ImportPlaudTokenFile: %v", err)
	}
	if !summary.Present || summary.AuthMode != "oauth2" || !summary.HasClientID || !summary.HasRefreshToken || summary.Permissions != "0600" {
		t.Fatalf("unexpected import summary: %+v", summary)
	}

	// Verify 0600 enforced on disk AND auto-tightened if loosened externally.
	if err := os.Chmod(dstTokenPath, 0o644); err != nil {
		t.Fatalf("loosen chmod: %v", err)
	}
	store, err := NewPlaudTokenStore(dstTokenPath)
	if err != nil {
		t.Fatalf("NewPlaudTokenStore: %v", err)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load after chmod 0644: %v", err)
	}
	if loaded.ClientID != "dcr-client-42" {
		t.Fatalf("ClientID = %q, want dcr-client-42", loaded.ClientID)
	}
	info, err := os.Stat(dstTokenPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token file perm after Load = %o (err=%v), want 0600", info.Mode().Perm(), err)
	}

	// Concurrent requests with near-expiry token must share ONE OAuth2 refresh and persist rotated token.
	var refreshCalls atomic.Int32
	var refreshGrant, refreshClientID, refreshRT string
	var mu sync.Mutex

	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		refreshCalls.Add(1)
		mu.Lock()
		refreshGrant = r.Form.Get("grant_type")
		refreshClientID = r.Form.Get("client_id")
		refreshRT = r.Form.Get("refresh_token")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"new-access-secret","refresh_token":"rotated-refresh-secret","token_type":"Bearer","expires_in":3600}`)
	})
	mux.HandleFunc("POST /api/v2/read/get_changes", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer new-access-secret" {
			http.Error(w, `{"error":{"code":"AUTH_REQUIRED"}}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"nodes":[],"files":[],"has_more":false,"checkpoint":"c1"}`)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	adapter, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL: srv.URL,
		TokenFile:  dstTokenPath,
		HTTPClient: srv.Client(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter: %v", err)
	}

	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = adapter.Poll(ctx, "")
		})
	}
	wg.Wait()
	for i, pollErr := range errs {
		if pollErr != nil {
			t.Fatalf("concurrent Poll[%d] failed: %v", i, pollErr)
		}
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("refreshCalls = %d, want 1 (deduplicated)", refreshCalls.Load())
	}
	if refreshGrant != "refresh_token" || refreshClientID != "dcr-client-42" || refreshRT != "old-refresh-secret" {
		t.Fatalf("unexpected refresh form: grant=%q client_id=%q rt=%q", refreshGrant, refreshClientID, refreshRT)
	}

	persisted, err := store.Load()
	if err != nil {
		t.Fatalf("Load persisted token: %v", err)
	}
	if persisted.AccessToken != "new-access-secret" || persisted.RefreshToken != "rotated-refresh-secret" {
		t.Fatalf("unexpected persisted token: %+v", persisted)
	}
	if info, err := os.Stat(dstTokenPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("persisted perm = %o (err=%v), want 0600", info.Mode().Perm(), err)
	}

	// Missing token file -> ErrPlaudAuthRequired.
	missingAdapter, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL: srv.URL,
		TokenFile:  filepath.Join(dstDir, "does-not-exist.json"),
		HTTPClient: srv.Client(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter missing: %v", err)
	}
	if _, err := missingAdapter.Poll(ctx, ""); !errors.Is(err, ErrPlaudAuthRequired) {
		t.Fatalf("missing token err = %v, want ErrPlaudAuthRequired", err)
	}

	// Expired JWT refresh_token -> fails locally with ErrPlaudAuthRequired.
	expRTPath := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{
		AccessToken:  "old-acc",
		RefreshToken: makeFakeJWT("RS256", now.Add(-time.Hour).Unix()),
		ExpiresAt:    now.Add(-time.Minute).UnixMilli(),
		ClientID:     "dcr-client-42",
		AuthMode:     "oauth2",
	})
	expRTAdapter, _ := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL: srv.URL,
		TokenFile:  expRTPath,
		HTTPClient: srv.Client(),
		Now:        func() time.Time { return now },
	})
	if _, err := expRTAdapter.Poll(ctx, ""); !errors.Is(err, ErrPlaudAuthRequired) {
		t.Fatalf("expired refresh JWT err = %v, want ErrPlaudAuthRequired", err)
	}

	// Revoked refresh_token (HTTP 400 invalid_grant) -> ErrPlaudAuthRequired with no leaked secrets.
	revokedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"revoked token secret_rt_999"}`)
	}))
	defer revokedSrv.Close()

	revokedPath := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{
		AccessToken:  "secret_at_999",
		RefreshToken: "secret_rt_999",
		ExpiresAt:    now.Add(-time.Minute).UnixMilli(),
		ClientID:     "dcr-client-42",
		AuthMode:     "oauth2",
	})
	revokedAdapter, _ := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL: revokedSrv.URL,
		TokenFile:  revokedPath,
		HTTPClient: revokedSrv.Client(),
		Now:        func() time.Time { return now },
	})
	_, err = revokedAdapter.Poll(ctx, "")
	if !errors.Is(err, ErrPlaudAuthRequired) {
		t.Fatalf("revoked err = %v, want ErrPlaudAuthRequired", err)
	}
	for _, secret := range []string{"secret_at_999", "secret_rt_999"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("secret %q leaked in revocation error: %v", secret, err)
		}
	}

	// Portal mode refresh uses /oauth/third-party/access-token/refresh without client_id.
	var portalRefreshHit atomic.Bool
	portalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/third-party/access-token/refresh":
			_ = r.ParseForm()
			if r.Form.Get("refresh_token") == "portal-rt-1" && r.Form.Get("client_id") == "" {
				portalRefreshHit.Store(true)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"portal-new-at","expires_in":3600}`)
		case "/api/v2/read/get_changes":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"nodes":[],"files":[],"has_more":false,"checkpoint":"p1"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer portalSrv.Close()

	portalTokPath := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{
		AccessToken:  makeFakeJWT("HS256", now.Add(-time.Minute).Unix()),
		RefreshToken: "portal-rt-1",
		ExpiresAt:    now.Add(-time.Minute).UnixMilli(),
		AuthMode:     "portal",
	})
	portalAdapter, _ := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL: portalSrv.URL,
		TokenFile:  portalTokPath,
		HTTPClient: portalSrv.Client(),
		Now:        func() time.Time { return now },
	})
	if _, err := portalAdapter.Poll(ctx, ""); err != nil {
		t.Fatalf("portal refresh Poll: %v", err)
	}
	if !portalRefreshHit.Load() {
		t.Fatal("expected portal refresh endpoint to be called without client_id")
	}
}

func TestPlaudSecretRedactionInErrorsAndLogs(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	runner, err := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: logger})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	const (
		secretAccess  = "plaud_live_access_SECRET_111"
		secretRefresh = "plaud_live_refresh_SECRET_222"
		secretSig     = "AMZ_SIGNATURE_SECRET_333"
	)

	// Return a signed download URL pointing to an unreachable port so http.Client.Do fails with *url.Error containing query params.
	deadSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadHost := deadSrv.URL
	deadSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/read/get_changes":
			_, _ = io.WriteString(w, `{"files":[{"meta":{"file_id":"rec-sec","file_type":"REC"}}],"has_more":false,"checkpoint":"c1"}`)
		case "/api/v2/read/get_recording":
			_, _ = fmt.Fprintf(w, `{"contents":[{"object_id":"o1","content_type":"AUDIO","download_available":true,"download_url":"%s/audio.wav?X-Amz-Signature=%s&access_token=%s"}]}`, deadHost, secretSig, secretAccess)
		}
	}))
	defer apiSrv.Close()

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	tokPath := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{
		AccessToken:  secretAccess,
		RefreshToken: secretRefresh,
		ExpiresAt:    now.Add(time.Hour).UnixMilli(),
	})
	adapter, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL: apiSrv.URL,
		TokenFile:  tokPath,
		HTTPClient: apiSrv.Client(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter: %v", err)
	}

	_, syncErr := runner.SyncOnce(ctx, adapter)
	if syncErr == nil {
		t.Fatal("expected SyncOnce error on unreachable download URL")
	}

	cur, _, _ := store.GetPullSyncCursor(ctx, PlaudSourceName)
	combined := syncErr.Error() + "\n" + cur.LastError + "\n" + logBuf.String()
	for _, secret := range []string{secretAccess, secretRefresh, secretSig} {
		if strings.Contains(combined, secret) {
			t.Fatalf("secret %q leaked into error/db/logs:\n%s", secret, combined)
		}
	}
}

func TestPlaudAdapterListRecordingsFallbackOnUnsupportedChanges(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)
	wav1 := makeTestWAV(1, 8000, 1000, 0x61)
	wav2 := makeTestWAV(1, 8000, 1000, 0x62)

	var srvURL string
	var listStarts []int64
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/read/get_changes", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = io.WriteString(w, `{"error":{"code":"UNSUPPORTED","message":"get_changes not connected on CLI gateway"}}`)
	})
	mux.HandleFunc("POST /api/v2/read/list_recordings", func(w http.ResponseWriter, r *http.Request) {
		var req plaudListRecordingsRequest
		_ = json.UnmarshalRead(r.Body, &req)
		listStarts = append(listStarts, req.StartDate)
		w.Header().Set("Content-Type", "application/json")
		if req.StartDate > 0 {
			_, _ = io.WriteString(w, `{"recordings":[],"next_cursor":null}`)
			return
		}
		if req.Cursor == "" {
			_, _ = io.WriteString(w, `{"recordings":[{"file_id":"f-2","name":"Second","created_at_ms":1765503600000,"duration_ms":1000}],"next_cursor":"p2"}`)
			return
		}
		_, _ = io.WriteString(w, `{"recordings":[{"file_id":"f-1","name":"First","created_at_ms":1765500000000,"duration_ms":1000}],"next_cursor":null}`)
	})
	mux.HandleFunc("POST /api/v2/read/get_recording", func(w http.ResponseWriter, r *http.Request) {
		var req plaudGetRecordingRequest
		_ = json.UnmarshalRead(r.Body, &req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"contents":[{"object_id":"o","content_type":"AUDIO","mime_type":"audio/wav","download_available":true,"download_url":"%s/dl/%s"}]}`, srvURL, req.FileID)
	})
	mux.HandleFunc("GET /dl/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == "f-2" {
			_, _ = w.Write(wav2)
			return
		}
		_, _ = w.Write(wav1)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	tokPath := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{AccessToken: "tok", ExpiresAt: now.Add(time.Hour).UnixMilli()})
	adapter, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL: srv.URL,
		TokenFile:  tokPath,
		HTTPClient: srv.Client(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter: %v", err)
	}
	runner, err := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	stats, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("SyncOnce fallback: %v", err)
	}
	if stats.Pages != 2 || stats.Ingested != 2 {
		t.Fatalf("unexpected fallback stats: %+v", stats)
	}
	if _, sinceMs, _, pageCur, _, err := decodeListCursor(stats.Cursor); err != nil || sinceMs != 1765503600000 || pageCur != "" {
		t.Fatalf("unexpected fallback cursor %q (since=%d page=%q err=%v)", stats.Cursor, sinceMs, pageCur, err)
	}

	// Second poll directly uses v2list watermark without calling get_changes again.
	stats2, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("second SyncOnce fallback: %v", err)
	}
	if stats2.Ingested != 0 || stats2.Cursor != stats.Cursor {
		t.Fatalf("unexpected second fallback stats: %+v", stats2)
	}
	wantStart := int64(1765503600000) - plaudListLookbackMs
	if len(listStarts) != 3 || listStarts[2] != wantStart {
		t.Fatalf("listStarts = %v, want last start_date=%d", listStarts, wantStart)
	}
}

type streamingWAVReader struct {
	header   []byte
	dataSize int64
	pos      int64
}

func newStreamingWAVReader(dataSize int64) *streamingWAVReader {
	var hdr bytes.Buffer
	const (
		channels      = uint16(1)
		sampleRate    = uint32(16000)
		bitsPerSample = uint16(16)
		blockAlign    = channels * (bitsPerSample / 8)
		byteRate      = sampleRate * uint32(blockAlign)
	)
	hdr.WriteString("RIFF")
	_ = binary.Write(&hdr, binary.LittleEndian, uint32(36)+uint32(dataSize))
	hdr.WriteString("WAVEfmt ")
	_ = binary.Write(&hdr, binary.LittleEndian, uint32(16))
	_ = binary.Write(&hdr, binary.LittleEndian, uint16(1))
	_ = binary.Write(&hdr, binary.LittleEndian, channels)
	_ = binary.Write(&hdr, binary.LittleEndian, sampleRate)
	_ = binary.Write(&hdr, binary.LittleEndian, byteRate)
	_ = binary.Write(&hdr, binary.LittleEndian, blockAlign)
	_ = binary.Write(&hdr, binary.LittleEndian, bitsPerSample)
	hdr.WriteString("data")
	_ = binary.Write(&hdr, binary.LittleEndian, uint32(dataSize))
	return &streamingWAVReader{header: hdr.Bytes(), dataSize: dataSize}
}

func (r *streamingWAVReader) Read(p []byte) (int, error) {
	total := int64(len(r.header)) + r.dataSize
	if r.pos >= total {
		return 0, io.EOF
	}
	var written int
	if r.pos < int64(len(r.header)) {
		n := copy(p, r.header[r.pos:])
		r.pos += int64(n)
		written += n
		p = p[n:]
	}
	if len(p) > 0 && r.pos < total {
		rem := total - r.pos
		n := int(min(int64(len(p)), rem))
		clear(p[:n])
		r.pos += int64(n)
		written += n
	}
	return written, nil
}

func TestPlaudPerfStreaming64MiBMemoryBudgetAndEmptyPollLatency(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)

	const pcmDataBytes = 64 << 20 // 64 MiB PCM WAV (~34 min @ 16kHz mono 16-bit)
	totalBytes := int64(44) + pcmDataBytes
	var srvURL string

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/read/get_changes", func(w http.ResponseWriter, r *http.Request) {
		var req plaudChangesRequest
		_ = json.UnmarshalRead(r.Body, &req)
		w.Header().Set("Content-Type", "application/json")
		if req.Cursor == "ckpt-perf" {
			_, _ = io.WriteString(w, `{"nodes":[],"files":[],"has_more":false,"checkpoint":"ckpt-perf"}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{
			"files": [{
				"meta": {"file_id": "rec-64m", "file_type": "REC", "start_time": 1765500000000},
				"objects": [{"object_id": "o-64m", "object_type": "AUDIO", "mime_type": "audio/wav", "object_size": %d}]
			}],
			"has_more": false,
			"checkpoint": "ckpt-perf"
		}`, totalBytes)
	})
	mux.HandleFunc("POST /api/v2/read/get_recording", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"contents":[{"object_id":"o-64m","content_type":"AUDIO","mime_type":"audio/wav","object_size":%d,"download_available":true,"download_url":"%s/dl-64m"}]}`, totalBytes, srvURL)
	})
	mux.HandleFunc("GET /dl-64m", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", totalBytes))
		_, _ = io.Copy(w, newStreamingWAVReader(pcmDataBytes))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	tokPath := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{AccessToken: "tok", ExpiresAt: now.Add(time.Hour).UnixMilli()})
	adapter, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL: srv.URL,
		TokenFile:  tokPath,
		HTTPClient: srv.Client(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter: %v", err)
	}
	runner, err := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	startDL := time.Now()
	stats, err := runner.SyncOnce(ctx, adapter)
	dlElapsed := time.Since(startDL)
	if err != nil {
		t.Fatalf("64 MiB streaming SyncOnce: %v", err)
	}
	runtime.ReadMemStats(&after)

	if stats.Ingested != 1 {
		t.Fatalf("unexpected 64 MiB sync stats: %+v", stats)
	}
	if _, rawCur, err := decodeChangesCursor(stats.Cursor); err != nil || rawCur != "ckpt-perf" {
		t.Fatalf("unexpected 64 MiB cursor %q (raw=%q err=%v)", stats.Cursor, rawCur, err)
	}

	var storedSize int64
	var storedCodec, storedPath string
	if err := store.Reader().QueryRowContext(ctx, `SELECT byte_size, codec, storage_path FROM raw_recordings WHERE external_id = 'rec-64m'`).Scan(&storedSize, &storedCodec, &storedPath); err != nil {
		t.Fatalf("query stored byte_size: %v", err)
	}
	if storedCodec != "ogg_opus" || !strings.HasSuffix(storedPath, ".ogg") || storedSize <= 28 || storedSize >= totalBytes {
		t.Fatalf("stored raw recording = (codec=%q path=%q bytes=%d), want transcoded ogg_opus < %d", storedCodec, storedPath, storedSize, totalBytes)
	}

	heapInuseMB := float64(after.HeapInuse) / (1024 * 1024)
	totalAllocDeltaMB := float64(after.TotalAlloc-before.TotalAlloc) / (1024 * 1024)
	if heapInuseMB >= 150 {
		t.Fatalf("streaming 64 MiB exceeded 150 MB red line: HeapInuse=%.2f MB", heapInuseMB)
	}

	// Measure 5 consecutive empty incremental polls.
	emptyStart := time.Now()
	for range 5 {
		if _, err := runner.SyncOnce(ctx, adapter); err != nil {
			t.Fatalf("empty poll SyncOnce: %v", err)
		}
	}
	avgEmptyPoll := time.Since(emptyStart) / 5
	if avgEmptyPoll > time.Second {
		t.Fatalf("empty poll average %v exceeded 1s budget (red line 10s)", avgEmptyPoll)
	}
	t.Logf("PERF_PLAUD: stream_64mib_elapsed=%v heap_inuse_mb=%.2f total_alloc_delta_mb=%.2f avg_empty_poll=%v",
		dlElapsed, heapInuseMB, totalAllocDeltaMB, avgEmptyPoll)
}

func BenchmarkPlaudEmptyPoll(b *testing.B) {
	ctx := b.Context()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"nodes":[],"files":[],"has_more":false,"checkpoint":"ckpt-bench"}`)
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	tokPath := filepath.Join(b.TempDir(), "plaud-tokens.json")
	store, err := NewPlaudTokenStore(tokPath)
	if err != nil {
		b.Fatalf("NewPlaudTokenStore: %v", err)
	}
	if err := store.Save(PlaudTokenSet{AccessToken: "tok", ExpiresAt: now.Add(time.Hour).UnixMilli()}); err != nil {
		b.Fatalf("Save: %v", err)
	}
	adapter, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL: srv.URL,
		TokenFile:  tokPath,
		HTTPClient: srv.Client(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		b.Fatalf("NewPlaudAdapter: %v", err)
	}

	initialCur := encodeChangesCursor(effectiveTokenScope(PlaudTokenSet{AccessToken: "tok", ExpiresAt: now.Add(time.Hour).UnixMilli()}), "ckpt-bench")
	b.ReportAllocs()
	for b.Loop() {
		res, err := adapter.Poll(ctx, initialCur)
		if err != nil || res.HasMore || res.NextCursor != initialCur {
			b.Fatalf("Poll = (%+v, %v)", res, err)
		}
	}
}

func TestPlaudAPIClientRefusesRedirects(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	var sinkHits atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sinkHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer sink.Close()

	// Cross-origin 307 on /token must not forward refresh_token or client_secret.
	refreshOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, strings.Replace(sink.URL, "127.0.0.1", "localhost", 1)+"/refresh-sink", http.StatusTemporaryRedirect)
	}))
	defer refreshOrigin.Close()

	tok1 := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{
		AccessToken:  "exp",
		RefreshToken: "SECRET_RT_999",
		ExpiresAt:    now.Add(-time.Minute).UnixMilli(),
		ClientID:     "cid",
		AuthMode:     "oauth2",
	})
	a1, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL:   refreshOrigin.URL,
		TokenFile:    tok1,
		ClientSecret: "SECRET_CS_888",
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter a1: %v", err)
	}
	if _, err := a1.Poll(ctx, ""); err == nil {
		t.Fatal("expected token refresh redirect to fail")
	}

	// HTTPS -> HTTP 307 downgrade on read API must not forward Authorization even with custom HTTPClient.
	tlsOrigin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, sink.URL+"/api-sink", http.StatusTemporaryRedirect)
	}))
	defer tlsOrigin.Close()

	tok2 := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{
		AccessToken: "SECRET_BEARER_777",
		ExpiresAt:   now.Add(time.Hour).UnixMilli(),
		AuthMode:    "oauth2",
	})
	a2, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL: tlsOrigin.URL,
		TokenFile:  tok2,
		HTTPClient: &http.Client{
			Timeout:   defaultPlaudAPITimeout,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter a2: %v", err)
	}
	if _, err := a2.Poll(ctx, ""); err == nil {
		t.Fatal("expected API redirect to fail")
	}
	if sinkHits.Load() != 0 {
		t.Fatalf("redirect sink received %d requests, want 0", sinkHits.Load())
	}
}

func TestPlaudDownloadRedirectRefererStrippingAndSSRFProtection(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	wav := makeTestWAV(1, 8000, 1000, 0x33)

	// 1. Download redirect must strip Referer (signed URL query), Authorization, and Cookie.
	var gotReferer, gotAuth, gotCookie atomic.Value
	finalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotReferer.Store(r.Header.Get("Referer"))
		gotAuth.Store(r.Header.Get("Authorization"))
		gotCookie.Store(r.Header.Get("Cookie"))
		_, _ = w.Write(wav)
	}))
	defer finalSrv.Close()

	var redirAPIURL string
	redirAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/read/get_recording":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"contents":[{"object_id":"o1","content_type":"AUDIO","mime_type":"audio/wav","download_available":true,"download_url":"%s/temp?X-Amz-Signature=SECRET_SIG"}]}`, redirAPIURL)
		case "/temp":
			http.Redirect(w, r, strings.Replace(finalSrv.URL, "127.0.0.1", "localhost", 1)+"/final", http.StatusFound)
		}
	}))
	defer redirAPI.Close()
	redirAPIURL = redirAPI.URL

	tok := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{AccessToken: "tok", ExpiresAt: now.Add(time.Hour).UnixMilli()})
	aLoop, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL: redirAPI.URL,
		TokenFile:  tok,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter loop: %v", err)
	}
	rc, err := aLoop.openRecordingAudio(ctx, "rec-redir")
	if err != nil {
		t.Fatalf("openRecordingAudio redirect: %v", err)
	}
	_, _ = io.Copy(io.Discard, rc)
	_ = rc.Close()
	if ref, _ := gotReferer.Load().(string); ref != "" {
		t.Fatalf("redirect leaked Referer header: %q", ref)
	}
	if auth, _ := gotAuth.Load().(string); auth != "" {
		t.Fatalf("redirect leaked Authorization header: %q", auth)
	}
	if cookie, _ := gotCookie.Load().(string); cookie != "" {
		t.Fatalf("redirect leaked Cookie header: %q", cookie)
	}

	// 2. HTTPS API rejects plaintext http:// download_url (scheme downgrade / SSRF).
	internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "INTERNAL_SECRET")
	}))
	defer internalSrv.Close()

	tlsAPI := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"contents":[{"object_id":"o1","content_type":"AUDIO","download_available":true,"download_url":%q}]}`, internalSrv.URL+"/meta")
	}))
	defer tlsAPI.Close()

	aTLS, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL:     tlsAPI.URL,
		TokenFile:      tok,
		HTTPClient:     tlsAPI.Client(),
		DownloadClient: defaultStreamingDownloadClient(),
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter tls: %v", err)
	}
	if _, err := aTLS.openRecordingAudio(ctx, "rec-ssrf"); err == nil {
		t.Fatal("expected HTTPS adapter to reject plaintext http:// download_url")
	}

	// 3. Production policy rejects loopback, link-local, RFC1918, CGNAT, and unspecified targets.
	for _, blocked := range []string{
		"http://cdn.plaud.ai/audio.wav",
		"https://127.0.0.1/audio.wav",
		"https://[::1]/audio.wav",
		"https://localhost/audio.wav",
		"https://169.254.169.254/latest/meta-data",
		"https://[fe80::1]/audio.wav",
		"https://10.0.0.1/audio.wav",
		"https://172.16.0.1/audio.wav",
		"https://192.168.1.1/audio.wav",
		"https://100.64.0.1/audio.wav",
		"https://0.0.0.0/audio.wav",
	} {
		if err := validateDownloadURLWithPolicy(blocked, true, true); err == nil {
			t.Errorf("expected production download policy to block %q", blocked)
		}
	}
	for _, addr := range []string{"127.0.0.1:443", "169.254.169.254:80", "10.0.0.5:443", "[::1]:443", "[fe80::1]:443"} {
		if err := blockNonPublicDialAddr("tcp", addr, nil); err == nil {
			t.Errorf("expected dial control to block %q", addr)
		}
	}
	if err := blockNonPublicDialAddr("tcp", "93.184.216.34:443", nil); err != nil {
		t.Errorf("expected dial control to allow public IP, got %v", err)
	}
}

func TestPlaudOpaqueTokenEchoRedactedInErrorsAndDB(t *testing.T) {
	ctx := t.Context()
	store, ingestSvc := newTestEnv(t)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprintf(w, `{"error":{"code":"DENIED","message":"Rejected value %s"}}`, tok)
	}))
	defer srv.Close()

	tokPath := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{
		AccessToken: "fixtureOpaqueToken999",
		ExpiresAt:   now.Add(time.Hour).UnixMilli(),
	})
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	adapter, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL: srv.URL,
		TokenFile:  tokPath,
		HTTPClient: srv.Client(),
		Logger:     logger,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter: %v", err)
	}
	runner, err := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: logger})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	_, err = runner.SyncOnce(ctx, adapter)
	if err == nil {
		t.Fatal("expected SyncOnce error on HTTP 403")
	}
	cur, _, _ := store.GetPullSyncCursor(ctx, PlaudSourceName)
	combined := err.Error() + "\n" + cur.LastError + "\n" + logBuf.String()
	if strings.Contains(combined, "fixtureOpaqueToken999") {
		t.Fatalf("opaque token leaked into error/db/logs:\n%s", combined)
	}
	if !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "DENIED") {
		t.Fatalf("expected status and code preserved, got: %v", err)
	}
}

func TestPlaudTokenStoreRejectsSQLiteFIFOAndTightens0700(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.json")
	if err := os.WriteFile(src, []byte(`{"access_token":"tok-1"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Refuse overwriting SQLite file header even under a non-standard filename.
	sqliteDst := filepath.Join(dir, "custom.db")
	if err := os.WriteFile(sqliteDst, []byte(sqliteHeaderMagic+"payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ImportPlaudTokenFile(src, sqliteDst, ""); err == nil {
		t.Fatal("expected ImportPlaudTokenFile to refuse overwriting SQLite file")
	}
	if raw, _ := os.ReadFile(sqliteDst); !strings.HasPrefix(string(raw), sqliteHeaderMagic) {
		t.Fatal("SQLite file was corrupted after rejected import")
	}

	// Refuse overwriting arbitrary non-JSON file.
	textDst := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(textDst, []byte("not json at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ImportPlaudTokenFile(src, textDst, ""); err == nil {
		t.Fatal("expected ImportPlaudTokenFile to refuse overwriting non-JSON file")
	}

	// InspectPlaudTokenFile must be strictly read-only (never chmods 0700), while Load() tightens 0700 -> 0600.
	if runtime.GOOS != "windows" {
		tokPath := filepath.Join(dir, "plaud-tokens.json")
		if err := os.WriteFile(tokPath, []byte(`{"access_token":"tok-0700"}`), 0o700); err != nil {
			t.Fatal(err)
		}
		summary, err := InspectPlaudTokenFile(tokPath, time.Now().UTC())
		if err != nil {
			t.Fatalf("InspectPlaudTokenFile 0700: %v", err)
		}
		info, err := os.Stat(tokPath)
		if err != nil || summary.Permissions != "0700" || info.Mode().Perm() != 0o700 {
			t.Fatalf("InspectPlaudTokenFile must not chmod 0700, got summary=%q perm=%o err=%v", summary.Permissions, info.Mode().Perm(), err)
		}
		store, err := NewPlaudTokenStore(tokPath)
		if err != nil {
			t.Fatalf("NewPlaudTokenStore: %v", err)
		}
		if _, err := store.Load(); err != nil {
			t.Fatalf("Load 0700: %v", err)
		}
		infoAfterLoad, err := os.Stat(tokPath)
		if err != nil || infoAfterLoad.Mode().Perm() != 0o600 {
			t.Fatalf("expected Load() to tighten 0700 to 0600, got perm=%o err=%v", infoAfterLoad.Mode().Perm(), err)
		}

		// Reject FIFO immediately without blocking.
		fifoPath := filepath.Join(dir, "token.fifo")
		if err := exec.Command("mkfifo", fifoPath).Run(); err == nil {
			done := make(chan error, 1)
			go func() {
				_, inspectErr := InspectPlaudTokenFile(fifoPath, time.Now().UTC())
				done <- inspectErr
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("expected InspectPlaudTokenFile to reject FIFO")
				}
			case <-time.After(time.Second):
				t.Fatal("InspectPlaudTokenFile hung on FIFO")
			}
		}
	}
}

func TestPlaudTokenRefreshLargePayloadAndLargeErrorBody(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	// 1. Valid HTTP 200 refresh response > 4 KiB (large RS256 JWTs) must succeed and persist.
	bigAT := "eyJhbGciOiJSUzI1NiJ9." + strings.Repeat("A", 2300) + ".sig"
	bigRT := "eyJhbGciOiJSUzI1NiJ9." + strings.Repeat("B", 2300) + ".sig"
	srv200 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/token" {
			_, _ = fmt.Fprintf(w, `{"access_token":%q,"refresh_token":%q,"token_type":"Bearer","expires_in":3600}`, bigAT, bigRT)
			return
		}
		_, _ = io.WriteString(w, `{"nodes":[],"files":[],"has_more":false,"checkpoint":"c-big"}`)
	}))
	defer srv200.Close()

	tokPath := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{
		AccessToken:  "old",
		RefreshToken: "rt-old",
		ExpiresAt:    now.Add(-time.Minute).UnixMilli(),
		ClientID:     "cid",
		AuthMode:     "oauth2",
	})
	a1, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL: srv200.URL,
		TokenFile:  tokPath,
		HTTPClient: srv200.Client(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter: %v", err)
	}
	if _, err := a1.Poll(ctx, ""); err != nil {
		t.Fatalf("HTTP 200 refresh >4KiB failed: %v", err)
	}
	store, _ := NewPlaudTokenStore(tokPath)
	persisted, err := store.Load()
	if err != nil || persisted.AccessToken != bigAT || persisted.RefreshToken != bigRT {
		t.Fatalf("large rotated tokens not persisted (err=%v lenAT=%d lenRT=%d)", err, len(persisted.AccessToken), len(persisted.RefreshToken))
	}

	// 2. HTTP 401 WAF page > 4 KiB and HTTP 400 invalid_grant with > 4 KiB error_description both return ErrPlaudAuthRequired.
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "401_large_html", status: http.StatusUnauthorized, body: "<html>401 " + strings.Repeat("x", 5000) + "</html>"},
		{name: "400_large_invalid_grant", status: http.StatusBadRequest, body: fmt.Sprintf(`{"error":"invalid_grant","error_description":%q}`, strings.Repeat("e", 5000))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			tp := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{
				AccessToken:  "old",
				RefreshToken: "rt",
				ExpiresAt:    now.Add(-time.Minute).UnixMilli(),
				ClientID:     "cid",
				AuthMode:     "oauth2",
			})
			a, _ := NewPlaudAdapter(PlaudAdapterConfig{
				APIBaseURL: srv.URL,
				TokenFile:  tp,
				HTTPClient: srv.Client(),
				Now:        func() time.Time { return now },
			})
			if _, err := a.Poll(ctx, ""); !errors.Is(err, ErrPlaudAuthRequired) {
				t.Fatalf("err = %v, want ErrPlaudAuthRequired", err)
			}
		})
	}
}

func TestPlaudConcurrentRefreshCoalescingCancelAndImportRace(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	// 1. 6 concurrent Polls hitting 400 invalid_grant coalesce to 1 refresh; canceled caller returns immediately.
	var failHits atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failHits.Add(1) == 1 {
			close(started)
		}
		<-release
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
	}))
	defer failSrv.Close()

	tokFail := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{
		AccessToken:  "old",
		RefreshToken: "rt-1",
		ExpiresAt:    1,
		ClientID:     "cid",
		AuthMode:     "oauth2",
	})
	aFail, _ := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL: failSrv.URL,
		TokenFile:  tokFail,
		HTTPClient: failSrv.Client(),
		Now:        func() time.Time { return now },
	})
	var wg sync.WaitGroup
	var authCount atomic.Int32
	for range 6 {
		wg.Go(func() {
			_, err := aFail.Poll(ctx, "")
			if errors.Is(err, ErrPlaudAuthRequired) {
				authCount.Add(1)
			}
		})
	}
	<-started
	waitDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitDeadline) {
		aFail.refreshMu.Lock()
		waiters := 0
		if aFail.refreshFlight != nil {
			waiters = aFail.refreshFlight.waiters
		}
		aFail.refreshMu.Unlock()
		if waiters >= 5 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	cancelDone := make(chan error, 1)
	go func() {
		_, err := aFail.Poll(canceledCtx, "")
		cancelDone <- err
	}()
	select {
	case err := <-cancelDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Poll err = %v, want context.Canceled", err)
		}
	case <-time.After(150 * time.Millisecond):
		close(release)
		t.Fatal("canceled Poll blocked behind in-flight refresh")
	}
	close(release)
	wg.Wait()
	if failHits.Load() != 1 || authCount.Load() != 6 {
		t.Fatalf("coalesced failure refresh=%d auth=%d, want (1, 6)", failHits.Load(), authCount.Load())
	}

	// 2. Two independent adapters sharing the same token file serialize single-use refresh via file lock.
	var twoProcHits atomic.Int32
	twoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/token" {
			if twoProcHits.Add(1) > 1 {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
				return
			}
			time.Sleep(60 * time.Millisecond)
			_, _ = io.WriteString(w, `{"access_token":"renewed","refresh_token":"rotated","expires_in":3600}`)
			return
		}
		_, _ = io.WriteString(w, `{"nodes":[],"files":[],"has_more":false,"checkpoint":"c1"}`)
	}))
	defer twoSrv.Close()

	sharedTok := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{
		AccessToken:  "old",
		RefreshToken: "single-use-rt",
		ExpiresAt:    1,
		ClientID:     "cid",
		AuthMode:     "oauth2",
	})
	aProc1, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: twoSrv.URL, TokenFile: sharedTok, HTTPClient: twoSrv.Client(), Now: func() time.Time { return now }})
	aProc2, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: twoSrv.URL, TokenFile: sharedTok, HTTPClient: twoSrv.Client(), Now: func() time.Time { return now }})

	errs := make([]error, 2)
	var wg2 sync.WaitGroup
	wg2.Go(func() { _, errs[0] = aProc1.Poll(ctx, "") })
	wg2.Go(func() { _, errs[1] = aProc2.Poll(ctx, "") })
	wg2.Wait()
	if errs[0] != nil || errs[1] != nil || twoProcHits.Load() != 1 {
		t.Fatalf("two-adapter refresh errs=%v hits=%d, want (nil, nil, 1)", errs, twoProcHits.Load())
	}

	// 3. ImportPlaudTokenFile during in-flight refresh succeeds immediately and is NOT overwritten by stale refresh response.
	raceReceived := make(chan struct{})
	raceRelease := make(chan struct{})
	raceSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/token" {
			close(raceReceived)
			<-raceRelease
			_, _ = io.WriteString(w, `{"access_token":"late","refresh_token":"lateR","expires_in":3600}`)
			return
		}
		_, _ = io.WriteString(w, `{"nodes":[],"files":[],"has_more":false,"checkpoint":"c1"}`)
	}))
	defer raceSrv.Close()

	raceDir := t.TempDir()
	raceTok := writeTestPlaudToken(t, raceDir, PlaudTokenSet{
		AccessToken:  "old",
		RefreshToken: "oldR",
		ExpiresAt:    1,
		ClientID:     "cid",
		AuthMode:     "oauth2",
	})
	aRace, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: raceSrv.URL, TokenFile: raceTok, HTTPClient: raceSrv.Client(), Now: func() time.Time { return now }})

	pollDone := make(chan error, 1)
	go func() {
		_, err := aRace.Poll(ctx, "")
		pollDone <- err
	}()
	<-raceReceived

	freshSrc := filepath.Join(raceDir, "fresh.json")
	if err := os.WriteFile(freshSrc, []byte(`{"access_token":"fresh","refresh_token":"freshR"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ImportPlaudTokenFile(freshSrc, raceTok, ""); err != nil {
		close(raceRelease)
		t.Fatalf("ImportPlaudTokenFile during refresh: %v", err)
	}
	close(raceRelease)
	if err := <-pollDone; err != nil {
		t.Fatalf("in-flight Poll err: %v", err)
	}
	store, _ := NewPlaudTokenStore(raceTok)
	afterTok, err := store.Load()
	if err != nil || afterTok.AccessToken != "fresh" || afterTok.RefreshToken != "freshR" {
		t.Fatalf("stale refresh overwrote imported token: %+v (err=%v)", afterTok, err)
	}
}

func TestPlaudAuthModePortalHS256ClientIDOverrideAndShortLivedNoRefresh(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	// 1. HS256 Portal tokens.json with sibling oauth-client-cli.json retains portal mode.
	plaudDir := t.TempDir()
	dst1 := filepath.Join(t.TempDir(), "plaud-tokens.json")
	portalJWT := makeFakeJWT("HS256", now.Add(-time.Minute).Unix())
	srcPortal := filepath.Join(plaudDir, "tokens.json")
	_ = os.WriteFile(srcPortal, []byte(fmt.Sprintf(`{"access_token":%q,"refresh_token":"portal-rt"}`, portalJWT)), 0o600)
	_ = os.WriteFile(filepath.Join(plaudDir, "oauth-client-cli.json"), []byte(`{"client_id":"leftover-dcr-id"}`), 0o600)

	summary1, err := ImportPlaudTokenFile(srcPortal, dst1, "")
	if err != nil {
		t.Fatalf("ImportPlaudTokenFile portal: %v", err)
	}
	var hitPath atomic.Value
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitPath.Store(r.URL.Path)
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
	}))
	defer srv1.Close()
	a1, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: srv1.URL, TokenFile: dst1, HTTPClient: srv1.Client(), Now: func() time.Time { return now }})
	_, _ = a1.Poll(ctx, "")
	if summary1.AuthMode != "portal" || hitPath.Load() != "/oauth/third-party/access-token/refresh" {
		t.Fatalf("HS256 portal misclassified: summary=%+v hitPath=%v", summary1, hitPath.Load())
	}

	// 2. Opaque token imported without --client-id honors later ClientID override -> /token.
	srcOpaque := filepath.Join(t.TempDir(), "tokens-identity.json")
	dst2 := filepath.Join(t.TempDir(), "plaud-tokens.json")
	_ = os.WriteFile(srcOpaque, []byte(`{"access_token":"expired","refresh_token":"rt-opaque","expires_at":1}`), 0o600)
	if _, err := ImportPlaudTokenFile(srcOpaque, dst2, ""); err != nil {
		t.Fatalf("ImportPlaudTokenFile opaque: %v", err)
	}
	var gotTokenCID atomic.Value
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/token" {
			_ = r.ParseForm()
			gotTokenCID.Store(r.Form.Get("client_id"))
			_, _ = io.WriteString(w, `{"access_token":"ok","expires_in":3600}`)
			return
		}
		_, _ = io.WriteString(w, `{"nodes":[],"files":[],"has_more":false,"checkpoint":"c1"}`)
	}))
	defer srv2.Close()
	a2, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: srv2.URL, TokenFile: dst2, ClientID: "dcr-fixture", HTTPClient: srv2.Client(), Now: func() time.Time { return now }})
	if _, err := a2.Poll(ctx, ""); err != nil {
		t.Fatalf("Poll with later ClientID failed: %v", err)
	}
	if gotTokenCID.Load() != "dcr-fixture" {
		t.Fatalf("token endpoint client_id = %v, want dcr-fixture", gotTokenCID.Load())
	}

	// 3. Short-lived access token (50s left < 60s margin) with no refresh_token is still used.
	dst3 := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{
		AccessToken: "stillValid",
		ExpiresAt:   now.Add(50 * time.Second).UnixMilli(),
	})
	a3, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: srv2.URL, TokenFile: dst3, HTTPClient: srv2.Client(), Now: func() time.Time { return now }})
	if _, err := a3.Poll(ctx, ""); err != nil {
		t.Fatalf("short-lived token without refresh_token failed prematurely: %v", err)
	}
}

func TestPlaudCursorPrefixCollisionInvalidCursor501FallbackAndAccountSwitch(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	wav := makeTestWAV(1, 8000, 1000, 0x29)

	// 1. Remote cursor "v2list:token" must stay on get_changes and never switch to list_recordings.
	var listCalled atomic.Bool
	var srv1URL string
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/read/get_changes":
			var req plaudChangesRequest
			_ = json.UnmarshalRead(r.Body, &req)
			if req.Cursor == "v2list:token" {
				_, _ = io.WriteString(w, `{"files":[{"meta":{"file_id":"a","file_type":"REC","start_time":1765500000000},"objects":[{"object_type":"AUDIO","mime_type":"audio/wav"}]}],"has_more":false,"checkpoint":"c-done"}`)
				return
			}
			_, _ = io.WriteString(w, `{"files":[],"has_more":true,"next_cursor":"v2list:token"}`)
		case "/api/v2/read/list_recordings":
			listCalled.Store(true)
			_, _ = io.WriteString(w, `{"recordings":[]}`)
		case "/api/v2/read/get_recording":
			_, _ = fmt.Fprintf(w, `{"metadata":{"file_id":"a"},"contents":[{"content_type":"AUDIO","mime_type":"audio/wav","download_available":true,"download_url":"%s/dl"}]}`, srv1URL)
		case "/dl":
			_, _ = w.Write(wav)
		}
	}))
	defer srv1.Close()
	srv1URL = srv1.URL

	store1, ingest1 := newTestEnv(t)
	tok1 := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{AccessToken: "tok", ExpiresAt: now.Add(time.Hour).UnixMilli()})
	a1, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: srv1.URL, TokenFile: tok1, HTTPClient: srv1.Client(), Now: func() time.Time { return now }})
	r1, _ := NewRunner(RunnerConfig{Store: store1, Ingest: ingest1, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	stats1, err := r1.SyncOnce(ctx, a1)
	if err != nil || stats1.Ingested != 1 || listCalled.Load() {
		t.Fatalf("cursor prefix collision: stats=%+v listCalled=%v err=%v", stats1, listCalled.Load(), err)
	}

	// 2. INVALID_CURSOR recovers cleanly after re-login, and 501 with existing checkpoint falls back to list_recordings.
	var mode atomic.Int32 // 0=grant1, 1=invalid_cursor_grant2, 2=501_fallback
	var srv2URL string
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/read/get_changes":
			var req plaudChangesRequest
			_ = json.UnmarshalRead(r.Body, &req)
			switch mode.Load() {
			case 0:
				_, _ = io.WriteString(w, `{"files":[],"has_more":false,"checkpoint":"grant1-ckpt"}`)
			case 1:
				if req.Cursor == "grant1-ckpt" {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":{"code":"INVALID_CURSOR","message":"Restart baseline"}}`)
					return
				}
				_, _ = io.WriteString(w, `{"files":[],"has_more":false,"checkpoint":"grant2-ckpt"}`)
			case 2:
				w.WriteHeader(http.StatusNotImplemented)
				_, _ = io.WriteString(w, `{"error":{"code":"UNSUPPORTED"}}`)
			}
		case "/api/v2/read/list_recordings":
			_, _ = io.WriteString(w, `{"recordings":[{"file_id":"fallback-rec","created_at_ms":1765500000000}]}`)
		case "/api/v2/read/get_recording":
			_, _ = fmt.Fprintf(w, `{"metadata":{"file_id":"fallback-rec"},"contents":[{"content_type":"AUDIO","mime_type":"audio/wav","download_available":true,"download_url":"%s/dl"}]}`, srv2URL)
		case "/dl":
			_, _ = w.Write(wav)
		}
	}))
	defer srv2.Close()
	srv2URL = srv2.URL

	store2, ingest2 := newTestEnv(t)
	tok2 := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{AccessToken: "tok", ExpiresAt: now.Add(time.Hour).UnixMilli()})
	a2, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: srv2.URL, TokenFile: tok2, HTTPClient: srv2.Client(), Now: func() time.Time { return now }})
	r2, _ := NewRunner(RunnerConfig{Store: store2, Ingest: ingest2, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	if _, err := r2.SyncOnce(ctx, a2); err != nil {
		t.Fatalf("grant1 sync: %v", err)
	}
	mode.Store(1)
	statsGrant2, err := r2.SyncOnce(ctx, a2)
	if err != nil {
		t.Fatalf("INVALID_CURSOR recovery failed: %v", err)
	}
	if _, rawCur, err := decodeChangesCursor(statsGrant2.Cursor); err != nil || rawCur != "grant2-ckpt" {
		t.Fatalf("expected grant2-ckpt, got %q (err=%v)", statsGrant2.Cursor, err)
	}
	mode.Store(2)
	stats501, err := r2.SyncOnce(ctx, a2)
	if err != nil || stats501.Ingested != 1 || !strings.HasPrefix(stats501.Cursor, plaudListCursorPrefix) {
		t.Fatalf("501 fallback with existing cursor failed: stats=%+v err=%v", stats501, err)
	}

	// 3. Switching accounts via ImportPlaudTokenFile must not pass account A's cursor to account B.
	var seenCursors []string
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var req plaudChangesRequest
		_ = json.UnmarshalRead(r.Body, &req)
		seenCursors = append(seenCursors, r.Header.Get("Authorization")+":"+req.Cursor)
		_, _ = io.WriteString(w, `{"files":[],"has_more":false,"checkpoint":"c1"}`)
	}))
	defer srv3.Close()

	store3, ingest3 := newTestEnv(t)
	accDir := t.TempDir()
	accTok := writeTestPlaudToken(t, accDir, PlaudTokenSet{AccessToken: "alice", ExpiresAt: now.Add(time.Hour).UnixMilli()})
	a3, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: srv3.URL, TokenFile: accTok, HTTPClient: srv3.Client(), Now: func() time.Time { return now }})
	r3, _ := NewRunner(RunnerConfig{Store: store3, Ingest: ingest3, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if _, err := r3.SyncOnce(ctx, a3); err != nil {
		t.Fatalf("alice sync: %v", err)
	}
	bobSrc := filepath.Join(accDir, "bob.json")
	_ = os.WriteFile(bobSrc, []byte(`{"access_token":"bob"}`), 0o600)
	if _, err := ImportPlaudTokenFile(bobSrc, accTok, ""); err != nil {
		t.Fatalf("import bob: %v", err)
	}
	if _, err := r3.SyncOnce(ctx, a3); err != nil {
		t.Fatalf("bob sync: %v", err)
	}
	if len(seenCursors) != 2 || seenCursors[1] != "Bearer bob:" {
		t.Fatalf("bob received stale cursor from alice: %v", seenCursors)
	}
}

func TestPlaudListRecordingsWatermarkDeterminismOfflineLookbackAndZeroEmptyPollRPCs(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	wav1 := makeTestWAV(1, 8000, 1000, 0x71)
	wav2 := makeTestWAV(1, 8000, 1000, 0x72)
	wav3 := makeTestWAV(1, 8000, 1000, 0x73)

	// 1. Watermark determinism regardless of response order, when b.start_at_ms > a.created_at_ms.
	for _, reversed := range []bool{false, true} {
		t.Run(fmt.Sprintf("order_reversed_%v", reversed), func(t *testing.T) {
			var round atomic.Int32
			var srvURL string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v2/read/get_changes":
					w.WriteHeader(http.StatusNotImplemented)
					_, _ = io.WriteString(w, `{"error":{"code":"UNSUPPORTED"}}`)
				case "/api/v2/read/list_recordings":
					var req plaudListRecordingsRequest
					_ = json.UnmarshalRead(r.Body, &req)
					type item struct {
						id             string
						created, start int64
					}
					rows := []item{
						{id: "a", created: 1765503600000},
						{id: "b", created: 1765500000000, start: 1765510000000},
					}
					if reversed {
						rows[0], rows[1] = rows[1], rows[0]
					}
					if round.Load() >= 2 {
						rows = append(rows, item{id: "c", created: 1765507200000})
					}
					var parts []string
					for _, row := range rows {
						if req.StartDate == 0 || row.created >= req.StartDate {
							if row.start > 0 {
								parts = append(parts, fmt.Sprintf(`{"file_id":%q,"created_at_ms":%d,"start_at_ms":%d}`, row.id, row.created, row.start))
							} else {
								parts = append(parts, fmt.Sprintf(`{"file_id":%q,"created_at_ms":%d}`, row.id, row.created))
							}
						}
					}
					_, _ = fmt.Fprintf(w, `{"recordings":[%s]}`, strings.Join(parts, ","))
				case "/api/v2/read/get_recording":
					var req plaudGetRecordingRequest
					_ = json.UnmarshalRead(r.Body, &req)
					_, _ = fmt.Fprintf(w, `{"metadata":{"file_id":%q},"contents":[{"content_type":"AUDIO","mime_type":"audio/wav","download_available":true,"download_url":"%s/dl/%s"}]}`, req.FileID, srvURL, req.FileID)
				case "/dl/a":
					_, _ = w.Write(wav1)
				case "/dl/b":
					_, _ = w.Write(wav2)
				case "/dl/c":
					_, _ = w.Write(wav3)
				}
			}))
			defer srv.Close()
			srvURL = srv.URL

			store, ingestSvc := newTestEnv(t)
			tok := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{AccessToken: "tok", ExpiresAt: now.Add(time.Hour).UnixMilli()})
			a, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: srv.URL, TokenFile: tok, HTTPClient: srv.Client(), Now: func() time.Time { return now }})
			runner, _ := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

			round.Store(1)
			st1, err := runner.SyncOnce(ctx, a)
			if err != nil || st1.Ingested != 2 {
				t.Fatalf("round 1: stats=%+v err=%v", st1, err)
			}
			_, since1, _, _, _, _ := decodeListCursor(st1.Cursor)
			if since1 != 1765503600000 {
				t.Fatalf("round 1 watermark = %d, want 1765503600000", since1)
			}
			round.Store(2)
			st2, err := runner.SyncOnce(ctx, a)
			if err != nil || st2.Ingested != 1 {
				t.Fatalf("round 2 missed c: stats=%+v err=%v", st2, err)
			}
		})
	}

	// 2. Late-synced offline bean + zero get_recording RPCs on empty poll + boundary 404 doesn't block new item.
	var round, getRecCalls atomic.Int32
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/read/get_changes":
			w.WriteHeader(http.StatusNotImplemented)
			_, _ = io.WriteString(w, `{"error":{"code":"UNSUPPORTED"}}`)
		case "/api/v2/read/list_recordings":
			var req plaudListRecordingsRequest
			_ = json.UnmarshalRead(r.Body, &req)
			type row struct {
				id                 string
				startMs, createdMs int64
			}
			all := []row{{id: "memo-10-00", startMs: 1765500000000, createdMs: 1765500600000}}
			if round.Load() >= 2 {
				all = append([]row{{id: "bean-10-05", startMs: 1765500300000, createdMs: 1765500900000}}, all...)
			}
			var out []string
			for _, rec := range all {
				if req.StartDate == 0 || rec.startMs >= req.StartDate {
					out = append(out, fmt.Sprintf(`{"file_id":%q,"start_at_ms":%d,"created_at_ms":%d}`, rec.id, rec.startMs, rec.createdMs))
				}
			}
			_, _ = fmt.Fprintf(w, `{"recordings":[%s]}`, strings.Join(out, ","))
		case "/api/v2/read/get_recording":
			getRecCalls.Add(1)
			var req plaudGetRecordingRequest
			_ = json.UnmarshalRead(r.Body, &req)
			if round.Load() >= 2 && req.FileID == "memo-10-00" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"code":"NOT_FOUND"}}`)
				return
			}
			_, _ = fmt.Fprintf(w, `{"metadata":{"file_id":%q},"contents":[{"content_type":"AUDIO","mime_type":"audio/wav","download_available":true,"download_url":"%s/dl/%s"}]}`, req.FileID, srvURL, req.FileID)
		case "/dl/memo-10-00":
			_, _ = w.Write(wav1)
		case "/dl/bean-10-05":
			_, _ = w.Write(wav2)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	store, ingestSvc := newTestEnv(t)
	tok := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{AccessToken: "tok", ExpiresAt: now.Add(time.Hour).UnixMilli()})
	runner, _ := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	// Simulate separate process instances across rounds (fresh PlaudAdapter each round).
	round.Store(1)
	a1, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: srv.URL, TokenFile: tok, HTTPClient: srv.Client(), Now: func() time.Time { return now }})
	if st, err := runner.SyncOnce(ctx, a1); err != nil || st.Ingested != 1 {
		t.Fatalf("round 1: stats=%+v err=%v", st, err)
	}
	round.Store(2)
	a2, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: srv.URL, TokenFile: tok, HTTPClient: srv.Client(), Now: func() time.Time { return now }})
	if st, err := runner.SyncOnce(ctx, a2); err != nil || st.Ingested != 1 {
		t.Fatalf("round 2 late-synced bean missed or blocked by boundary 404: stats=%+v err=%v", st, err)
	}
	beforeEmpty := getRecCalls.Load()
	a3, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: srv.URL, TokenFile: tok, HTTPClient: srv.Client(), Now: func() time.Time { return now }})
	if st, err := runner.SyncOnce(ctx, a3); err != nil || st.Ingested != 0 {
		t.Fatalf("round 3 empty poll: stats=%+v err=%v", st, err)
	}
	if afterEmpty := getRecCalls.Load(); afterEmpty != beforeEmpty {
		t.Fatalf("empty poll fired %d redundant get_recording RPC(s)", afterEmpty-beforeEmpty)
	}
}

func TestPlaudTrashWhitespaceEmptyFileID404AndOversizedSkip(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	wav1 := makeTestWAV(1, 8000, 1000, 0x81)
	wav2 := makeTestWAV(1, 8000, 1000, 0x82)

	// 1. Empty file_id on REC audio item returns error and preserves cursor.
	emptyIDSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"files":[{"meta":{"file_id":"","file_type":"REC"},"objects":[{"object_type":"AUDIO","mime_type":"audio/wav"}]}],"has_more":false,"checkpoint":"c-bad"}`)
	}))
	defer emptyIDSrv.Close()
	store1, ingest1 := newTestEnv(t)
	tok1 := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{AccessToken: "tok", ExpiresAt: now.Add(time.Hour).UnixMilli()})
	a1, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: emptyIDSrv.URL, TokenFile: tok1, HTTPClient: emptyIDSrv.Client(), Now: func() time.Time { return now }})
	r1, _ := NewRunner(RunnerConfig{Store: store1, Ingest: ingest1, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if _, err := r1.SyncOnce(ctx, a1); err == nil {
		t.Fatal("expected SyncOnce error on empty file_id")
	}
	if cur, _, _ := store1.GetPullSyncCursor(ctx, PlaudSourceName); cur.Cursor != "" {
		t.Fatalf("cursor advanced despite empty file_id: %q", cur.Cursor)
	}

	// 2. trash_info="{ }" is NOT trashed; system_folder_type=4 IS trashed; 404 and oversized items skip without blocking healthy items.
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/read/get_changes":
			_, _ = io.WriteString(w, `{
				"nodes": [
					{"node_id":"n-ok","is_deleted":false,"trash_info":{ }},
					{"node_id":"n-sys-trash","is_deleted":false,"system_folder_type":4}
				],
				"files": [
					{"meta":{"file_id":"rec-sys-trash","node_id":"n-sys-trash","file_type":"REC","start_time":1765500000000},"objects":[{"object_type":"AUDIO","mime_type":"audio/wav"}]},
					{"meta":{"file_id":"rec-404","file_type":"REC","start_time":1765500500000},"objects":[{"object_type":"AUDIO","mime_type":"audio/wav"}]},
					{"meta":{"file_id":"rec-huge","file_type":"REC","start_time":1765501000000},"objects":[{"object_type":"AUDIO","mime_type":"audio/wav"}]},
					{"meta":{"file_id":"rec-space-trash","node_id":"n-ok","file_type":"REC","start_time":1765502000000},"objects":[{"object_type":"AUDIO","mime_type":"audio/wav"}]},
					{"meta":{"file_id":"rec-healthy","file_type":"REC","start_time":1765503600000},"objects":[{"object_type":"AUDIO","mime_type":"audio/wav"}]}
				],
				"has_more": false,
				"checkpoint": "c-ok"
			}`)
		case "/api/v2/read/get_recording":
			var req plaudGetRecordingRequest
			_ = json.UnmarshalRead(r.Body, &req)
			switch req.FileID {
			case "rec-404":
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"code":"NOT_FOUND","message":"Not found"}}`)
			case "rec-huge":
				_, _ = fmt.Fprintf(w, `{"metadata":{"file_id":"rec-huge"},"contents":[{"content_type":"AUDIO","mime_type":"audio/wav","object_size":%d,"download_available":true,"download_url":"%s/dl/huge"}]}`, DefaultPlaudMaxFileBytes+1, srvURL)
			default:
				_, _ = fmt.Fprintf(w, `{"metadata":{"file_id":%q},"contents":[{"content_type":"AUDIO","mime_type":"audio/wav","download_available":true,"download_url":"%s/dl/%s"}]}`, req.FileID, srvURL, req.FileID)
			}
		case "/dl/rec-space-trash":
			_, _ = w.Write(wav1)
		case "/dl/rec-healthy":
			_, _ = w.Write(wav2)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	store2, ingest2 := newTestEnv(t)
	var warnBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&warnBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	a2, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: srv.URL, TokenFile: tok1, HTTPClient: srv.Client(), Logger: logger, Now: func() time.Time { return now }})
	r2, _ := NewRunner(RunnerConfig{Store: store2, Ingest: ingest2, Logger: logger})
	stats, err := r2.SyncOnce(ctx, a2)
	if err != nil || stats.Ingested != 2 {
		t.Fatalf("expected 2 healthy recordings ingested (skipping sys-trash, 404, huge): stats=%+v err=%v", stats, err)
	}
	if _, rawCur, err := decodeChangesCursor(stats.Cursor); err != nil || rawCur != "c-ok" {
		t.Fatalf("expected cursor c-ok, got %q (err=%v)", stats.Cursor, err)
	}
	if !strings.Contains(warnBuf.String(), "rec-huge") || !strings.Contains(warnBuf.String(), "rec-404") {
		t.Fatalf("expected skipped items logged in warnings, got: %s", warnBuf.String())
	}
}

func TestPlaudRecordingIdentityIncludeDownloadsTimingCodecPre2001AndStrictDownload(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	wavA := makeTestWAV(1, 8000, 1000, 0x91)
	wavB := makeTestWAV(1, 8000, 1000, 0x92)

	// 1. Mismatched metadata.file_id rejected; recovery ingests true file a.
	var fixed atomic.Bool
	var srv1URL string
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/read/get_changes":
			_, _ = io.WriteString(w, `{"files":[{"meta":{"file_id":"a","file_type":"REC","start_at_ms":978307200000},"objects":[{"object_type":"AUDIO","mime_type":"audio/wav"}]}],"has_more":false,"checkpoint":"c1"}`)
		case "/api/v2/read/get_recording":
			if !fixed.Load() {
				_, _ = fmt.Fprintf(w, `{"metadata":{"file_id":"b"},"contents":[{"content_type":"AUDIO","mime_type":"audio/wav","download_available":true,"download_url":"%s/dl/b"}]}`, srv1URL)
				return
			}
			_, _ = fmt.Fprintf(w, `{"metadata":{"file_id":"a"},"contents":[{"content_type":"AUDIO","mime_type":"audio/wav","download_available":true,"download_url":"%s/dl/a"}]}`, srv1URL)
		case "/dl/a":
			_, _ = w.Write(wavA)
		case "/dl/b":
			_, _ = w.Write(wavB)
		}
	}))
	defer srv1.Close()
	srv1URL = srv1.URL

	store1, ingest1 := newTestEnv(t)
	tok := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{AccessToken: "tok", ExpiresAt: now.Add(time.Hour).UnixMilli()})
	a1, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: srv1.URL, TokenFile: tok, HTTPClient: srv1.Client(), Now: func() time.Time { return now }})
	r1, _ := NewRunner(RunnerConfig{Store: store1, Ingest: ingest1, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	if _, err := r1.SyncOnce(ctx, a1); err == nil {
		t.Fatal("expected SyncOnce to reject mismatched metadata.file_id")
	}
	fixed.Store(true)
	if st, err := r1.SyncOnce(ctx, a1); err != nil || st.Ingested != 1 {
		t.Fatalf("recovery SyncOnce failed: stats=%+v err=%v", st, err)
	}
	var gotSHA, gotStarted string
	if err := store1.Reader().QueryRowContext(ctx, `SELECT sha256, started_at FROM audio_assets WHERE external_id = 'a'`).Scan(&gotSHA, &gotStarted); err != nil {
		t.Fatalf("query a: %v", err)
	}
	if gotSHA != sha256HexBytes(wavA) {
		t.Fatalf("a archived wrong bytes: sha=%s want=%s", gotSHA, sha256HexBytes(wavA))
	}
	// Pre-2001 explicit start_at_ms=978307200000 -> 2001-01-01T00:00:00Z.
	if gotStarted != "2001-01-01T00:00:00Z" {
		t.Fatalf("pre-2001 start_at_ms parsed as %q, want 2001-01-01T00:00:00Z", gotStarted)
	}

	// 2. include_downloads=true resolves original_filename when mime_type is null, start_at_ms overrides created_at,
	// and multi-object fallback matches actual downloaded codec & extension.
	var srv2URL string
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/read/get_changes":
			_, _ = io.WriteString(w, `{
				"files": [
					{"meta":{"file_id":"rec-nullmime","file_type":"REC","created_at":1765503600000},"objects":[{"object_type":"AUDIO","mime_type":null}]},
					{"meta":{"file_id":"rec-fallback","file_type":"REC","start_time":1765500000000},"objects":[{"object_type":"AUDIO","mime_type":"audio/mpeg"},{"object_type":"ORIGINAL_AUDIO","mime_type":"audio/wav"}]}
				],
				"has_more": false,
				"checkpoint": "c2"
			}`)
		case "/api/v2/read/get_recording":
			var req plaudGetRecordingRequest
			_ = json.UnmarshalRead(r.Body, &req)
			if !req.IncludeDownloads {
				http.Error(w, "include_downloads required", http.StatusBadRequest)
				return
			}
			if req.FileID == "rec-nullmime" {
				_, _ = fmt.Fprintf(w, `{"metadata":{"file_id":"rec-nullmime","original_filename":"standup.wav","start_at_ms":1765500000000,"created_at_ms":1765503600000},"contents":[{"content_type":"AUDIO","mime_type":null,"download_available":true,"download_url":"%s/dl/a"}]}`, srv2URL)
				return
			}
			_, _ = fmt.Fprintf(w, `{"metadata":{"file_id":"rec-fallback"},"contents":[{"content_type":"AUDIO","mime_type":"audio/mpeg","download_available":false},{"content_type":"ORIGINAL_AUDIO","mime_type":"audio/wav","download_available":true,"download_url":"%s/dl/b"}]}`, srv2URL)
		case "/dl/a":
			_, _ = w.Write(wavA)
		case "/dl/b":
			_, _ = w.Write(wavB)
		}
	}))
	defer srv2.Close()
	srv2URL = srv2.URL

	store2, ingest2 := newTestEnv(t)
	a2, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: srv2.URL, TokenFile: tok, HTTPClient: srv2.Client(), Now: func() time.Time { return now }})
	r2, _ := NewRunner(RunnerConfig{Store: store2, Ingest: ingest2, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if st, err := r2.SyncOnce(ctx, a2); err != nil || st.Ingested != 2 {
		t.Fatalf("metadata/codec SyncOnce failed: stats=%+v err=%v", st, err)
	}
	var nullStart, nullCodec string
	_ = store2.Reader().QueryRowContext(ctx, `SELECT started_at, codec FROM audio_assets WHERE external_id = 'rec-nullmime'`).Scan(&nullStart, &nullCodec)
	if nullStart != "2025-12-12T00:40:00Z" || nullCodec != "ogg_opus" {
		t.Fatalf("rec-nullmime = (started=%q codec=%q), want (2025-12-12T00:40:00Z, ogg_opus)", nullStart, nullCodec)
	}
	var fbCodec, fbOrig, fbPath string
	_ = store2.Reader().QueryRowContext(ctx, `SELECT codec, original_filename, storage_path FROM audio_assets WHERE external_id = 'rec-fallback'`).Scan(&fbCodec, &fbOrig, &fbPath)
	if fbCodec != "ogg_opus" || fbOrig != "rec-fallback.wav" || !strings.HasSuffix(fbPath, ".ogg") {
		t.Fatalf("rec-fallback = (codec=%q orig=%q path=%q), want ogg_opus / rec-fallback.wav / .ogg", fbCodec, fbOrig, fbPath)
	}

	// 3. Reject unrequested HTTP 206 Partial Content and truncated HTTP 200 (< object_size).
	for _, partialMode := range []string{"206", "truncated_chunked", "content_range_on_200"} {
		t.Run("partial_"+partialMode, func(t *testing.T) {
			var serveFull atomic.Bool
			var srvPURL string
			srvP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v2/read/get_changes":
					_, _ = io.WriteString(w, `{"files":[{"meta":{"file_id":"p1","file_type":"REC","start_at_ms":1765500000000},"objects":[{"object_type":"AUDIO","mime_type":"audio/wav"}]}],"has_more":false,"checkpoint":"cp"}`)
				case "/api/v2/read/get_recording":
					_, _ = fmt.Fprintf(w, `{"metadata":{"file_id":"p1"},"contents":[{"content_type":"AUDIO","mime_type":"audio/wav","object_size":%d,"download_available":true,"download_url":"%s/dl"}]}`, len(wavA), srvPURL)
				case "/dl":
					if serveFull.Load() {
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write(wavA)
						return
					}
					half := wavA[:len(wavA)/2]
					switch partialMode {
					case "206":
						w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(half)-1, len(wavA)))
						w.WriteHeader(http.StatusPartialContent)
						_, _ = w.Write(half)
					case "content_range_on_200":
						w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(wavA)-1, len(wavA)))
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write(wavA)
					case "truncated_chunked":
						flusher, _ := w.(http.Flusher)
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write(half)
						if flusher != nil {
							flusher.Flush()
						}
					}
				}
			}))
			defer srvP.Close()
			srvPURL = srvP.URL

			st, ing := newTestEnv(t)
			ap, _ := NewPlaudAdapter(PlaudAdapterConfig{APIBaseURL: srvP.URL, TokenFile: tok, HTTPClient: srvP.Client(), Now: func() time.Time { return now }})
			rp, _ := NewRunner(RunnerConfig{Store: st, Ingest: ing, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

			if _, err := rp.SyncOnce(ctx, ap); err == nil {
				t.Fatalf("expected SyncOnce to reject %s response", partialMode)
			}
			serveFull.Store(true)
			res, err := rp.SyncOnce(ctx, ap)
			if err != nil || res.Ingested != 1 {
				t.Fatalf("full recovery after %s failed: stats=%+v err=%v", partialMode, res, err)
			}
			var storedBytes int64
			var storedCodec, storedSHA string
			_ = st.Reader().QueryRowContext(ctx, `SELECT byte_size, codec, sha256 FROM audio_assets WHERE external_id = 'p1'`).Scan(&storedBytes, &storedCodec, &storedSHA)
			if storedCodec != "ogg_opus" || storedSHA != sha256HexBytes(wavA) || storedBytes <= 28 || storedBytes >= int64(len(wavA)) {
				t.Fatalf("stored = (codec=%q sha=%q bytes=%d), want transcoded ogg_opus from wavA (%d bytes)", storedCodec, storedSHA, storedBytes, len(wavA))
			}
		})
	}
}

func TestImportPlaudTokenJSONValidationAndPathGuards(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "plaud-tokens.json")
	futureMs := time.Now().UTC().Add(time.Hour).UnixMilli()

	validJSON := fmt.Sprintf(`{"access_token":"tok-secret-123","refresh_token":"rt-secret-456","expires_at":%d,"client_id":"cid-1","scope":"files:read"}`, futureMs)
	summary, err := ImportPlaudTokenJSON([]byte(validJSON), dst, "")
	if err != nil {
		t.Fatalf("ImportPlaudTokenJSON valid: %v", err)
	}
	if !summary.Present || !summary.HasRefreshToken || !summary.HasClientID || summary.AuthMode != "oauth2" || summary.Expired {
		t.Fatalf("unexpected import summary: %+v", summary)
	}
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(dst)
		if statErr != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 permissions, got perm=%o err=%v", info.Mode().Perm(), statErr)
		}
	}

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"empty", "   "},
		{"not_json", "not-json"},
		{"array", `["a"]`},
		{"missing_tokens", `{"token_type":"Bearer"}`},
		{"negative_expires", `{"access_token":"a","expires_at":-5}`},
		{"bad_auth_mode", `{"access_token":"a","auth_mode":"invalid"}`},
		{"control_char", "{\"access_token\":\"abc\\ndef\"}"},
		{"unknown_field_typo", `{"access_token":"a","refresh_toke":"typo"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ImportPlaudTokenJSON([]byte(tc.raw), filepath.Join(dir, tc.name+".json"), "")
			if _, ok := errors.AsType[*PlaudTokenValidationError](err); !ok {
				t.Fatalf("expected PlaudTokenValidationError for %s, got %v", tc.name, err)
			}
		})
	}

	// Path traversal and database paths must be rejected BEFORE creating any .lock file.
	travDst := filepath.Join(dir, "sub") + "/../plaud-tokens.json"
	if _, err := ImportPlaudTokenJSON([]byte(validJSON), travDst, ""); err == nil {
		t.Fatal("expected path traversal destination to be rejected")
	}
	if _, err := os.Stat(travDst + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path traversal destination created unexpected .lock file: err=%v", err)
	}
	dbDst := filepath.Join(dir, "heard.db")
	if _, err := ImportPlaudTokenJSON([]byte(validJSON), dbDst, ""); err == nil {
		t.Fatal("expected heard.db destination to be rejected")
	}
	if _, err := os.Stat(dbDst + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("heard.db destination created unexpected .lock file: err=%v", err)
	}

	// InspectPlaudTokenFile must reject DB paths, traversal, and oversized files without reading/modifying.
	if _, err := InspectPlaudTokenFile(dbDst, time.Now().UTC()); err == nil {
		t.Fatal("expected InspectPlaudTokenFile to reject heard.db path")
	}
	if _, err := InspectPlaudTokenFile(travDst, time.Now().UTC()); err == nil {
		t.Fatal("expected InspectPlaudTokenFile to reject path traversal")
	}
	hugeTok := filepath.Join(dir, "huge.json")
	if err := os.WriteFile(hugeTok, bytes.Repeat([]byte("a"), maxPlaudTokenFileBytes+10), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectPlaudTokenFile(hugeTok, time.Now().UTC()); err == nil {
		t.Fatal("expected InspectPlaudTokenFile to reject oversized token file")
	}

	// Expired access token validity checks: requires non-expired refresh token AND client_id.
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	expiredMs := now.Add(-time.Hour).UnixMilli()
	expNoCID := filepath.Join(dir, "exp-no-cid.json")
	if _, err := ImportPlaudTokenJSON([]byte(fmt.Sprintf(`{"access_token":"old","refresh_token":"rt-opaque","expires_at":%d}`, expiredMs)), expNoCID, ""); err != nil {
		t.Fatalf("import expNoCID: %v", err)
	}
	sumNoCID, err := InspectPlaudTokenFile(expNoCID, now)
	if err != nil {
		t.Fatalf("inspect expNoCID: %v", err)
	}
	if sumNoCID.Valid || !sumNoCID.Expired || !sumNoCID.HasRefreshToken || sumNoCID.HasClientID {
		t.Fatalf("expired token without client_id must report valid=false, got %+v", sumNoCID)
	}
	sumWithCIDOverride, err := InspectPlaudTokenFile(expNoCID, now, "configured-client-id")
	if err != nil {
		t.Fatalf("inspect expNoCID with override: %v", err)
	}
	if !sumWithCIDOverride.Valid || !sumWithCIDOverride.HasClientID {
		t.Fatalf("expired token with refresh_token and client_id override must report valid=true, got %+v", sumWithCIDOverride)
	}

	expiredRefreshJWT := makeFakeJWT("RS256", now.Add(-time.Minute).Unix())
	expRTFile := filepath.Join(dir, "exp-rt.json")
	if _, err := ImportPlaudTokenJSON([]byte(fmt.Sprintf(`{"access_token":"old","refresh_token":%q,"expires_at":%d,"client_id":"cid-1"}`, expiredRefreshJWT, expiredMs)), expRTFile, ""); err != nil {
		t.Fatalf("import expRTFile: %v", err)
	}
	sumExpRT, err := InspectPlaudTokenFile(expRTFile, now)
	if err != nil {
		t.Fatalf("inspect expRTFile: %v", err)
	}
	if sumExpRT.Valid {
		t.Fatalf("expired access + expired JWT refresh_token must report valid=false, got %+v", sumExpRT)
	}

	// Missing token error message must point solely to POST /api/v1/pullsync/plaud/token (not removed CLI or unbuilt Web UI).
	missingStore, err := NewPlaudTokenStore(filepath.Join(dir, "missing.json"))
	if err != nil {
		t.Fatalf("NewPlaudTokenStore: %v", err)
	}
	_, loadErr := missingStore.Load()
	if !errors.Is(loadErr, ErrPlaudAuthRequired) || strings.Contains(loadErr.Error(), "heard plaud") || strings.Contains(loadErr.Error(), "Web Console") || !strings.Contains(loadErr.Error(), "/api/v1/pullsync/plaud/token") {
		t.Fatalf("unexpected missing token error: %v", loadErr)
	}
}

func TestPlaud64KiBImportPrettyPrintReadbackRefreshRedactionAndPreLockPathValidation(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	// 1. A 64 KiB import payload grows past 64 KiB when pretty-printed with metadata,
	//    and must still persist cleanly and read back via InspectPlaudTokenFile and Load().
	dir := t.TempDir()
	dst64K := filepath.Join(dir, "plaud-64k.json")
	prefix := `{"access_token":"`
	suffix := fmt.Sprintf(`","refresh_token":"rt-64k","expires_at":%d,"client_id":"cid-64k"}`, now.Add(time.Hour).UnixMilli())
	padLen := MaxPlaudTokenImportBytes - len(prefix) - len(suffix)
	payload64K := []byte(prefix + strings.Repeat("x", padLen) + suffix)
	if len(payload64K) != MaxPlaudTokenImportBytes {
		t.Fatalf("payload64K len = %d, want %d", len(payload64K), MaxPlaudTokenImportBytes)
	}
	summary64K, err := ImportPlaudTokenJSON(payload64K, dst64K, "")
	if err != nil {
		t.Fatalf("ImportPlaudTokenJSON(64 KiB): %v", err)
	}
	if !summary64K.Present || !summary64K.Valid {
		t.Fatalf("unexpected 64 KiB summary: %+v", summary64K)
	}
	info64K, err := os.Stat(dst64K)
	if err != nil || info64K.Size() <= MaxPlaudTokenImportBytes {
		t.Fatalf("expected pretty-printed file > 64 KiB, got size=%d err=%v", info64K.Size(), err)
	}
	store64K, err := NewPlaudTokenStore(dst64K)
	if err != nil {
		t.Fatalf("NewPlaudTokenStore: %v", err)
	}
	if loaded, err := store64K.Load(); err != nil || len(loaded.AccessToken) != padLen {
		t.Fatalf("Load(64 KiB) failed: len=%d err=%v", len(loaded.AccessToken), err)
	}

	// 2. Refresh error echoing the active refresh_token in OAuth error code must be redacted directly in-place.
	const activeRefresh = "rt_active_secret_987654321"
	const activeAccess = "at_active_secret_123456789"
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"error":%q}`, activeRefresh)
		}))
		defer srv.Close()

		tokPath := filepath.Join(t.TempDir(), "tokens.json")
		adapter, err := NewPlaudAdapter(PlaudAdapterConfig{
			APIBaseURL: srv.URL,
			TokenFile:  tokPath,
			ClientID:   "cid-redact",
			HTTPClient: srv.Client(),
			Now:        func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("NewPlaudAdapter: %v", err)
		}
		// Note: tokPath does not even exist on disk; redaction must happen directly from in-memory tok.
		_, refreshErr := adapter.refreshTokenHTTP(ctx, PlaudTokenSet{
			AccessToken:  activeAccess,
			RefreshToken: activeRefresh,
			ClientID:     "cid-redact",
			AuthMode:     "oauth2",
		}, now)
		if refreshErr == nil {
			t.Fatalf("expected refresh error for HTTP %d", status)
		}
		if strings.Contains(refreshErr.Error(), activeRefresh) || strings.Contains(refreshErr.Error(), activeAccess) {
			t.Fatalf("active token leaked in HTTP %d refresh error: %v", status, refreshErr)
		}
	}

	// 3. Existing token file configured via relative traversal path (sub/../tokens.json) must fail
	//    BEFORE creating .refresh.lock or making any upstream HTTP call.
	travDir := t.TempDir()
	subDir := filepath.Join(travDir, "sub")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	realTok := filepath.Join(travDir, "tokens.json")
	if err := os.WriteFile(realTok, []byte(fmt.Sprintf(`{"access_token":"expired","refresh_token":"rt-1","expires_at":%d,"client_id":"cid-1"}`, now.Add(-time.Hour).UnixMilli())), 0o600); err != nil {
		t.Fatal(err)
	}
	travPath := subDir + string(filepath.Separator) + ".." + string(filepath.Separator) + "tokens.json"

	var upstreamHits atomic.Int32
	srvNoHit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		http.Error(w, `{"error":"should_not_be_called"}`, http.StatusInternalServerError)
	}))
	defer srvNoHit.Close()

	travAdapter, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL: srvNoHit.URL,
		TokenFile:  travPath,
		HTTPClient: srvNoHit.Client(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter(trav): %v", err)
	}
	if _, err := travAdapter.Poll(ctx, ""); err == nil {
		t.Fatal("expected Poll on traversal token path to fail")
	}
	if _, err := travAdapter.refreshAccessToken(ctx, ""); err == nil {
		t.Fatal("expected refreshAccessToken on traversal token path to fail")
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("upstream OAuth server received %d calls for traversal token path, want 0", upstreamHits.Load())
	}
	for _, lockPath := range []string{travPath + ".refresh.lock", realTok + ".refresh.lock", travPath + ".lock", realTok + ".lock"} {
		if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected lock file created at %s: err=%v", lockPath, err)
		}
	}
}

func TestPlaudDeleteSessionThenListRecordingsFallbackAdvancesCursor(t *testing.T) {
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
	appSvc, err := service.New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	wav1 := makeTestWAV(1, 8000, 1000, 0x71)
	wav2 := makeTestWAV(1, 8000, 1000, 0x72)

	var (
		srvURL         string
		phase          atomic.Int32
		getRec1Calls   atomic.Int32
		download1Calls atomic.Int32
	)
	phase.Store(1)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/read/get_changes", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = io.WriteString(w, `{"error":{"code":"UNSUPPORTED","message":"get_changes unavailable"}}`)
	})
	mux.HandleFunc("POST /api/v2/read/list_recordings", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if phase.Load() == 1 {
			_, _ = io.WriteString(w, `{"recordings":[{"file_id":"f-del","name":"To Be Deleted","created_at_ms":1765500000000,"duration_ms":1000}],"next_cursor":null}`)
			return
		}
		_, _ = io.WriteString(w, `{"recordings":[{"file_id":"f-new","name":"Brand New","created_at_ms":1765503600000,"duration_ms":1000},{"file_id":"f-del","name":"To Be Deleted","created_at_ms":1765500000000,"duration_ms":1000}],"next_cursor":null}`)
	})
	mux.HandleFunc("POST /api/v2/read/get_recording", func(w http.ResponseWriter, r *http.Request) {
		var req plaudGetRecordingRequest
		_ = json.UnmarshalRead(r.Body, &req)
		if req.FileID == "f-del" {
			getRec1Calls.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"contents":[{"object_id":"o","content_type":"AUDIO","mime_type":"audio/wav","download_available":true,"download_url":"%s/dl/%s"}]}`, srvURL, req.FileID)
	})
	mux.HandleFunc("GET /dl/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == "f-del" {
			download1Calls.Add(1)
			_, _ = w.Write(wav1)
			return
		}
		_, _ = w.Write(wav2)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	tokenFile := writeTestPlaudToken(t, t.TempDir(), PlaudTokenSet{
		AccessToken: "plaud-fallback-del-access",
		ExpiresAt:   now.Add(2 * time.Hour).UnixMilli(),
	})

	adapter, err := NewPlaudAdapter(PlaudAdapterConfig{
		APIBaseURL:     srv.URL,
		ReadAPIBaseURL: srv.URL,
		TokenFile:      tokenFile,
		HTTPClient:     srv.Client(),
		DownloadClient: srv.Client(),
		IsSynced: func(checkCtx context.Context, externalID string) bool {
			existing, ok, err := store.GetPullSyncItem(checkCtx, PlaudSourceName, externalID)
			if err != nil || !ok {
				return false
			}
			if existing.Status == db.PullSyncItemStatusDeleted {
				return true
			}
			intact, checkErr := ingestSvc.IsPullSyncItemArchiveIntact(checkCtx, existing)
			return checkErr == nil && intact
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlaudAdapter: %v", err)
	}
	runner, err := NewRunner(RunnerConfig{Store: store, Ingest: ingestSvc, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	st1, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("initial SyncOnce: %v", err)
	}
	if st1.Ingested != 1 || st1.Cursor == "" {
		t.Fatalf("unexpected initial sync stats: %+v", st1)
	}

	itemBefore, ok, err := store.GetPullSyncItem(ctx, PlaudSourceName, "f-del")
	if err != nil || !ok || itemBefore.SessionID == "" {
		t.Fatalf("GetPullSyncItem f-del before delete: item=%+v ok=%v err=%v", itemBefore, ok, err)
	}

	delOut, err := appSvc.DeleteSession(ctx, itemBefore.SessionID, archiveDir)
	if err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if !delOut.Deleted || delOut.FilesDeleted != 1 {
		t.Fatalf("unexpected DeleteSession output: %+v", delOut)
	}

	itemAfter, ok, err := store.GetPullSyncItem(ctx, PlaudSourceName, "f-del")
	if err != nil || !ok || itemAfter.Status != db.PullSyncItemStatusDeleted {
		t.Fatalf("expected pull_sync_items status='deleted', got item=%+v ok=%v err=%v", itemAfter, ok, err)
	}

	phase.Store(2)
	st2, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("second SyncOnce after DeleteSession failed: %v", err)
	}
	if st2.Ingested != 1 || st2.Skipped != 1 {
		t.Fatalf("second SyncOnce stats = %+v, want ingested=1 skipped=1", st2)
	}
	if st2.Cursor == st1.Cursor {
		t.Fatalf("expected list_recordings cursor to advance after f-new, stayed %q", st2.Cursor)
	}
	if getRec1Calls.Load() != 1 || download1Calls.Load() != 1 {
		t.Fatalf("deleted recording f-del was unexpectedly re-fetched: get_recording=%d download=%d", getRec1Calls.Load(), download1Calls.Load())
	}
	var sessCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessCount); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if sessCount != 1 {
		t.Fatalf("sessions count = %d, want 1 (only f-new, f-del not resurrected)", sessCount)
	}
}
