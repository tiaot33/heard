package pullsync

import (
	"bytes"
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
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/ingest"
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
	if stats.Pages != 2 || stats.Ingested != 2 || stats.Skipped != 1 || stats.Cursor != "ckpt-final" {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if getRecCalls.Load() != 2 || downloadCalls.Load() != 2 {
		t.Fatalf("calls = (get_recording=%d, download=%d), want (2, 2)", getRecCalls.Load(), downloadCalls.Load())
	}
	if cdnGotAuth.Load() {
		t.Fatal("CDN download request must not receive Plaud Authorization header")
	}

	// Verify rec-1 merged as backup with desktop dual-track session.
	item1, ok, err := store.GetPullSyncItem(ctx, PlaudSourceName, "rec-1")
	if err != nil || !ok || item1.SessionID != deskRes.SessionID {
		t.Fatalf("rec-1 item = (%+v, %v, %v), want session %q", item1, ok, err, deskRes.SessionID)
	}
	var role1 string
	if err := store.Reader().QueryRowContext(ctx, `SELECT role FROM audio_assets WHERE id = ?`, item1.AssetID).Scan(&role1); err != nil {
		t.Fatalf("query rec-1 role: %v", err)
	}
	if role1 != "backup" {
		t.Fatalf("rec-1 role = %q, want backup", role1)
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
	if stats2.Pages != 1 || stats2.Ingested != 0 || stats2.Skipped != 0 || stats2.Cursor != "ckpt-final" {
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
	if stats.Ingested != 1 || stats.Skipped != 1 || stats.Cursor != "ckpt-after-ab" {
		t.Fatalf("unexpected retry stats: %+v", stats)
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
	if stats.Pages != 2 || stats.Ingested != 2 || stats.Cursor != "v2list:since=1765503600000" {
		t.Fatalf("unexpected fallback stats: %+v", stats)
	}

	// Second poll directly uses v2list watermark without calling get_changes again.
	stats2, err := runner.SyncOnce(ctx, adapter)
	if err != nil {
		t.Fatalf("second SyncOnce fallback: %v", err)
	}
	if stats2.Ingested != 0 || stats2.Cursor != "v2list:since=1765503600000" {
		t.Fatalf("unexpected second fallback stats: %+v", stats2)
	}
	if len(listStarts) != 3 || listStarts[2] != 1765503600000 {
		t.Fatalf("listStarts = %v, want last start_date=1765503600000", listStarts)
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

	if stats.Ingested != 1 || stats.Cursor != "ckpt-perf" {
		t.Fatalf("unexpected 64 MiB sync stats: %+v", stats)
	}

	var storedSize int64
	if err := store.Reader().QueryRowContext(ctx, `SELECT byte_size FROM audio_assets WHERE external_id = 'rec-64m'`).Scan(&storedSize); err != nil {
		t.Fatalf("query stored byte_size: %v", err)
	}
	if storedSize != totalBytes {
		t.Fatalf("stored byte_size = %d, want %d", storedSize, totalBytes)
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

	b.ReportAllocs()
	for b.Loop() {
		res, err := adapter.Poll(ctx, "ckpt-bench")
		if err != nil || res.HasMore || res.NextCursor != "ckpt-bench" {
			b.Fatalf("Poll = (%+v, %v)", res, err)
		}
	}
}
