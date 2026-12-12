package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/service"
	"github.com/tiaot33/heard/apps/server/internal/web"
)

func setupTestServer(t *testing.T, maxUploadBytes int64) (*httptest.Server, string) {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()

	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	const token = "super-secret-token"
	handler := NewHandler(svc, token, maxUploadBytes, logger)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts, token
}

func makeMultipartUpload(t *testing.T, metaJSON string, filename string, audio []byte, audioFirst bool) (*bytes.Buffer, string) {
	t.Helper()
	body := new(bytes.Buffer)
	mw := multipart.NewWriter(body)

	writeMeta := func() {
		if err := mw.WriteField("meta", metaJSON); err != nil {
			t.Fatalf("write meta field: %v", err)
		}
	}
	writeAudio := func() {
		fw, err := mw.CreateFormFile("audio", filename)
		if err != nil {
			t.Fatalf("create audio form file: %v", err)
		}
		if _, err := fw.Write(audio); err != nil {
			t.Fatalf("write audio bytes: %v", err)
		}
	}

	if audioFirst {
		writeAudio()
		writeMeta()
	} else {
		writeMeta()
		writeAudio()
	}

	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	return body, mw.FormDataContentType()
}

func TestHealthzAndAuthEnforcement(t *testing.T) {
	ts, token := setupTestServer(t, 10<<20)

	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz status = %d, want 200", resp.StatusCode)
	}

	for _, authHeader := range []string{"", "Basic abc", "Bearer wrong-token", "Bearer " + token + "x"} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/jobs/nonexistent", nil)
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusUnauthorized {
			t.Errorf("auth %q -> status %d, want 401", authHeader, r.StatusCode)
		}
	}

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/jobs/does-not-exist", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET unknown job: %v", err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown job status = %d, want 404", r.StatusCode)
	}
}

func TestUploadDedupPartOrderAndJobLookup(t *testing.T) {
	ts, token := setupTestServer(t, 10<<20)

	audio := bytes.Repeat([]byte("RIFF-fake-wav-data"), 256)
	sum := sha256.Sum256(audio)
	hash := hex.EncodeToString(sum[:])

	metaJSON := `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","codec":"wav","started_at":"2026-12-12T11:00:00Z","duration_ms":5000,"sha256":"` + hash + `"}`

	body, ct := makeMultipartUpload(t, metaJSON, "meeting.wav", audio, false)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ingest/upload", body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", ct)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("upload 1: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload 1 status = %d, want 201; body=%s", resp.StatusCode, raw)
	}

	var res1 ingest.Result
	if err := json.Unmarshal(raw, &res1); err != nil {
		t.Fatalf("unmarshal upload 1: %v", err)
	}
	if res1.Deduplicated || res1.Role != "primary" || res1.JobID == "" || res1.SessionID == "" {
		t.Fatalf("unexpected upload 1 result: %+v", res1)
	}

	body2, ct2 := makeMultipartUpload(t, metaJSON, "meeting.wav", audio, true)
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ingest/upload", body2)
	req2.Header.Set("Authorization", "Bearer "+token)
	req2.Header.Set("Content-Type", ct2)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("upload 2: %v", err)
	}
	raw2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("upload 2 status = %d, want 200; body=%s", resp2.StatusCode, raw2)
	}

	var res2 ingest.Result
	if err := json.Unmarshal(raw2, &res2); err != nil {
		t.Fatalf("unmarshal upload 2: %v", err)
	}
	if !res2.Deduplicated || res2.AssetID != res1.AssetID || res2.JobID != res1.JobID {
		t.Fatalf("unexpected upload 2 result: %+v", res2)
	}

	jobReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/jobs/"+res1.JobID, nil)
	jobReq.Header.Set("Authorization", "Bearer "+token)
	jobResp, err := http.DefaultClient.Do(jobReq)
	if err != nil {
		t.Fatalf("GET job: %v", err)
	}
	jobRaw, _ := io.ReadAll(jobResp.Body)
	_ = jobResp.Body.Close()
	if jobResp.StatusCode != http.StatusOK {
		t.Fatalf("GET job status = %d, want 200; body=%s", jobResp.StatusCode, jobRaw)
	}

	var job db.Job
	if err := json.Unmarshal(jobRaw, &job); err != nil {
		t.Fatalf("unmarshal job: %v", err)
	}
	if job.ID != res1.JobID || job.SessionID != res1.SessionID || job.Status != "queued" {
		t.Fatalf("unexpected job payload: %+v", job)
	}
}

func TestUploadRejectsBadMetaAndOversizedBody(t *testing.T) {
	ts, token := setupTestServer(t, 4096)

	audio := []byte("small-audio")
	sum := sha256.Sum256(audio)
	badMeta := `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","started_at":"2026-12-12T11:00:00Z","sha256":"` + hex.EncodeToString(sum[:]) + `","bogus":1}`
	body, ct := makeMultipartUpload(t, badMeta, "a.wav", audio, false)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ingest/upload", body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", ct)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("bad meta upload: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad meta status = %d, want 400", resp.StatusCode)
	}

	bigAudio := bytes.Repeat([]byte("A"), 8192)
	bigSum := sha256.Sum256(bigAudio)
	goodMeta := `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","codec":"wav","started_at":"2026-12-12T11:00:00Z","sha256":"` + hex.EncodeToString(bigSum[:]) + `"}`
	body2, ct2 := makeMultipartUpload(t, goodMeta, "big.wav", bigAudio, false)
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ingest/upload", body2)
	req2.Header.Set("Authorization", "Bearer "+token)
	req2.Header.Set("Content-Type", ct2)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("oversized upload: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized upload status = %d, want 413", resp2.StatusCode)
	}
}

func TestEmptyAuthTokenFailsClosed(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	for _, tok := range []string{"", "   "} {
		h := NewHandler(svc, tok, 10<<20, logger)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/jobs/any-id", nil)
		req.Header.Set("Authorization", "Bearer ")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("token %q with empty bearer -> status %d, want 401", tok, rec.Code)
		}
	}
}

func TestTruncatedMultipartRejectedWith400(t *testing.T) {
	ts, token := setupTestServer(t, 10<<20)

	audio := bytes.Repeat([]byte("abcd"), 128)
	sum := sha256.Sum256(audio)
	hash := hex.EncodeToString(sum[:])
	metaJSON := `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","codec":"wav","started_at":"2026-12-12T11:00:00Z","duration_ms":5000,"sha256":"` + hash + `"}`

	const boundary = "testboundary123"
	ct := "multipart/form-data; boundary=" + boundary
	validPrefix := "--" + boundary + "\r\n" +
		`Content-Disposition: form-data; name="meta"` + "\r\n\r\n" +
		metaJSON + "\r\n" +
		"--" + boundary + "\r\n" +
		`Content-Disposition: form-data; name="audio"; filename="clip.wav"` + "\r\n" +
		"Content-Type: application/octet-stream\r\n\r\n" +
		string(audio)

	cases := []struct {
		name string
		body string
	}{
		{
			name: "no-final-dashes",
			body: validPrefix + "\r\n--" + boundary + "\r\n",
		},
		{
			name: "bad-headers",
			body: validPrefix + "\r\n--" + boundary + "\r\nContent-Disposition: form-data; name=\"extra\"\r\nIncomplete-Header",
		},
		{
			name: "extra-unclosed",
			body: validPrefix + "\r\n--" + boundary + "\r\n" +
				`Content-Disposition: form-data; name="extra"` + "\r\n\r\nunclosed trailing data",
		},
		{
			name: "mid-audio",
			body: "--" + boundary + "\r\n" +
				`Content-Disposition: form-data; name="meta"` + "\r\n\r\n" +
				metaJSON + "\r\n" +
				"--" + boundary + "\r\n" +
				`Content-Disposition: form-data; name="audio"; filename="clip.wav"` + "\r\n\r\n" +
				string(audio[:64]),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ingest/upload", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", ct)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("request %s failed: %v", tc.name, err)
			}
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("%s status = %d, want 400; body=%s", tc.name, resp.StatusCode, raw)
			}
		})
	}
}

func TestOversizedMultipartEpilogueReturns413(t *testing.T) {
	ts, token := setupTestServer(t, 1024)

	audio := []byte("small-wav-bytes")
	sum := sha256.Sum256(audio)
	hash := hex.EncodeToString(sum[:])
	metaJSON := `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","codec":"wav","started_at":"2026-12-12T11:00:00Z","duration_ms":1000,"sha256":"` + hash + `"}`

	bodyBuf, ct := makeMultipartUpload(t, metaJSON, "a.wav", audio, false)
	bodyBuf.Write(bytes.Repeat([]byte("X"), 4096))

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ingest/upload", bytes.NewReader(bodyBuf.Bytes()))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", ct)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("epilogue with content-length failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("epilogue with content-length status = %d, want 413", resp.StatusCode)
	}

	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write(bodyBuf.Bytes())
		_ = pw.Close()
	}()
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ingest/upload", pr)
	req2.ContentLength = -1
	req2.Header.Set("Authorization", "Bearer "+token)
	req2.Header.Set("Content-Type", ct)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("chunked epilogue failed: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked epilogue status = %d, want 413", resp2.StatusCode)
	}
}

func TestStrictMetaAndSchemaNumbersOverHTTP(t *testing.T) {
	ts, token := setupTestServer(t, 10<<20)

	audio := []byte("fake-audio-payload")
	sum := sha256.Sum256(audio)
	hash := hex.EncodeToString(sum[:])

	for i, sr := range []string{"8000", "8000.0", "8e3"} {
		payload := append(bytes.Clone(audio), byte(i))
		hSum := sha256.Sum256(payload)
		metaJSON := `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","codec":"wav","sample_rate_hz":` + sr + `,"started_at":"2026-12-12T11:00:00Z","duration_ms":1e3,"sha256":"` + hex.EncodeToString(hSum[:]) + `"}`
		body, ct := makeMultipartUpload(t, metaJSON, "a.wav", payload, false)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ingest/upload", body)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", ct)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("sample_rate_hz=%s request failed: %v", sr, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("sample_rate_hz=%s status = %d, want 201; body=%s", sr, resp.StatusCode, raw)
		}
	}

	badMetas := []string{
		`{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","codec":"","started_at":"2026-12-12T11:00:00Z","sha256":"` + hash + `"}`,
		`{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","ended_at":"","started_at":"2026-12-12T11:00:00Z","sha256":"` + hash + `"}`,
		`{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","started_at":"2026-12-12T1:00:00Z","sha256":"` + hash + `"}`,
		`{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","started_at":"2026-12-12T10:00:00+24:00","sha256":"` + hash + `"}`,
		`{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","started_at":"2026-12-12T10:00:00+01:60","sha256":"` + hash + `"}`,
		`{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","started_at":"2026-12-12T10:00:00,123Z","sha256":"` + hash + `"}`,
		`{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","sample_rate_hz":8000.5,"started_at":"2026-12-12T11:00:00Z","sha256":"` + hash + `"}`,
	}
	for idx, metaJSON := range badMetas {
		body, ct := makeMultipartUpload(t, metaJSON, "a.wav", audio, false)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ingest/upload", body)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", ct)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("bad meta %d failed: %v", idx, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad meta %d (%s) status = %d, want 400", idx, metaJSON, resp.StatusCode)
		}
	}
}

func TestSlowStreamingUploadReceivesResponseWithUnsetWriteTimeout(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	const token = "slow-test-token"
	h := NewHandler(svc, token, 10<<20, logger)
	ts := httptest.NewUnstartedServer(h)
	ts.Config.ReadHeaderTimeout = 10 * time.Second
	ts.Config.WriteTimeout = 0
	ts.Start()
	t.Cleanup(ts.Close)

	audio := bytes.Repeat([]byte("slow-chunk"), 128)
	sum := sha256.Sum256(audio)
	metaJSON := `{"schema_version":"1.0","source_type":"desktop_macos","channel_layout":"dual_me_remote","codec":"wav","started_at":"2026-12-12T11:00:00Z","duration_ms":2000,"sha256":"` + hex.EncodeToString(sum[:]) + `"}`
	fullBody, ct := makeMultipartUpload(t, metaJSON, "slow.wav", audio, false)
	payload := fullBody.Bytes()

	pr, pw := io.Pipe()
	go func() {
		half := len(payload) / 2
		_, _ = pw.Write(payload[:half])
		time.Sleep(150 * time.Millisecond)
		_, _ = pw.Write(payload[half:])
		_ = pw.Close()
	}()

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ingest/upload", pr)
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", ct)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("slow upload failed: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("slow upload status = %d, want 201; body=%s", resp.StatusCode, raw)
	}
}

func TestWithWebHandlerAndWithWebUIWarning(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	archiveDir := filepath.Join(dataDir, "archive")

	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	ingestSvc, err := ingest.NewService(store, archiveDir, logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	hNoSvc := NewHandler(ingestSvc, "tok", 10<<20, logger, WithWebUI(archiveDir))
	rec := httptest.NewRecorder()
	hNoSvc.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET / without service status = %d, want 404", rec.Code)
	}
	if !strings.Contains(logBuf.String(), "WithWebUI configured without WithService") {
		t.Fatalf("expected warning log when WithWebUI used without WithService, got %q", logBuf.String())
	}

	appSvc, err := service.New(store, ingestSvc, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	webHandler, err := web.New(web.Config{
		Service:    appSvc,
		ArchiveDir: archiveDir,
		AuthToken:  "tok",
		Logger:     logger,
	})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	hWithWeb := NewHandler(ingestSvc, "tok", 10<<20, logger, WithService(appSvc), WithWebHandler(webHandler))
	rec2 := httptest.NewRecorder()
	hWithWeb.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET / with WithWebHandler status = %d, want 200", rec2.Code)
	}
	if !strings.Contains(rec2.Body.String(), "heard") {
		t.Fatalf("expected web index HTML body")
	}
}
