package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	json "encoding/json/v2"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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

func makeMinimalTestWAV(channels uint16, sampleRate uint32, durationMs int, seed byte) []byte {
	bitsPerSample := uint16(16)
	blockAlign := channels * (bitsPerSample / 8)
	byteRate := sampleRate * uint32(blockAlign)
	numSamples := max(1, int(uint64(sampleRate)*uint64(durationMs)/1000))
	dataSize := uint32(numSamples) * uint32(blockAlign)

	buf := new(bytes.Buffer)
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36)+dataSize)
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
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

func TestUploadDedupPartOrderAndJobLookup(t *testing.T) {
	ts, token := setupTestServer(t, 10<<20)

	audio := makeMinimalTestWAV(2, 16000, 100, 0x21)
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

func TestTruncatedMultipartRejectedWith408(t *testing.T) {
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
			if resp.StatusCode != http.StatusRequestTimeout {
				t.Fatalf("%s status = %d, want 408; body=%s", tc.name, resp.StatusCode, raw)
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

	audio := makeMinimalTestWAV(2, 8000, 50, 0x31)
	sum := sha256.Sum256(audio)
	hash := hex.EncodeToString(sum[:])

	for i, sr := range []string{"8000", "8000.0", "8e3"} {
		payload := makeMinimalTestWAV(2, 8000, 50, byte(0x40+i))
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

	audio := makeMinimalTestWAV(2, 16000, 100, 0x51)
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

	appSvc, err := service.New(store, nil)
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

func TestHotwordsHTTPAPIAuthAndCRUD(t *testing.T) {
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
	appSvc, err := service.New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	const token = "hotwords-api-token"
	h := NewHandler(ingestSvc, token, 10<<20, logger, WithService(appSvc))

	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/api/v1/hotwords", strings.NewReader(`{"terms":["TiDB"]}`))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s /api/v1/hotwords without token = %d, want 401", method, rec.Code)
		}
	}

	doReq := func(method, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, "/api/v1/hotwords", r)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(rec, req)
		return rec
	}

	rec := doReq(http.MethodGet, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET empty hotwords = %d: %s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Hotwords []service.HotwordItem `json:"hotwords"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal GET empty: %v", err)
	}
	if len(listResp.Hotwords) != 0 {
		t.Fatalf("expected 0 hotwords initially, got %+v", listResp.Hotwords)
	}

	rec = doReq(http.MethodPost, `{"terms":["TiDB","OceanBase","TiDB"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST hotwords = %d: %s", rec.Code, rec.Body.String())
	}
	var addResp service.AddHotwordsOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &addResp); err != nil {
		t.Fatalf("unmarshal POST: %v", err)
	}
	if addResp.Added != 2 || addResp.Total != 2 {
		t.Fatalf("unexpected POST response: %+v", addResp)
	}

	rec = doReq(http.MethodGet, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET after POST = %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal GET after POST: %v", err)
	}
	if len(listResp.Hotwords) != 2 {
		t.Fatalf("expected 2 hotwords, got %+v", listResp.Hotwords)
	}

	rec = doReq(http.MethodDelete, `{"terms":["TiDB","Missing"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE hotwords = %d: %s", rec.Code, rec.Body.String())
	}
	var delResp service.DeleteHotwordsOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &delResp); err != nil {
		t.Fatalf("unmarshal DELETE: %v", err)
	}
	if delResp.Deleted != 1 || delResp.Total != 1 || len(delResp.Hotwords) != 1 || delResp.Hotwords[0].Term != "OceanBase" {
		t.Fatalf("unexpected DELETE response: %+v", delResp)
	}

	for _, badBody := range []string{
		``,
		`[]`,
		`{"terms":["TiDB"],"extra":1}`,
		`{"terms":[]}`,
		`{"terms":["bad\nterm"]}`,
		`{"terms":["` + strings.Repeat("a", 65) + `"]}`,
	} {
		rec = doReq(http.MethodPost, badBody)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST bad body %q = %d, want 400 (body=%s)", badBody, rec.Code, rec.Body.String())
		}
		rec = doReq(http.MethodDelete, badBody)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("DELETE bad body %q = %d, want 400 (body=%s)", badBody, rec.Code, rec.Body.String())
		}
	}
}

func TestDraftAudioPreviewHotwordSuggestionsAndSessionRerunAPI(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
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

	const token = "pr14-api-token"
	h := NewHandler(ingestSvc, token, 10<<20, logger, WithService(appSvc), WithWebUI(archiveDir))

	// Create a real 8-second WAV file in archiveDir so preview extraction returns real WAV audio.
	wavPath := filepath.Join(archiveDir, "2026", "12", "preview.wav")
	if err := os.MkdirAll(filepath.Dir(wavPath), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	wavBytes := makeMinimalTestWAV(1, 16000, 8000, 0x31)
	if err := os.WriteFile(wavPath, wavBytes, 0o600); err != nil {
		t.Fatalf("write wav: %v", err)
	}

	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES
			('s-done', '已完成会议', 'offline_bean', ?, ?, 8000, 'done', ?, ?),
			('s-queued', '排队会议', 'offline_bean', ?, ?, 8000, 'queued', ?, ?)
	`, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('a-done', 's-done', 'primary', 'offline_bean', 'mono_mixed', 'wav', ?, ?, 8000, 'sha-done', ?, 'archive/2026/12/preview.wav', '{}', ?)
	`, nowStr, nowStr, len(wavBytes), nowStr); err != nil {
		t.Fatalf("seed asset: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
		VALUES ('d-preview', 's-done', 'rename_speaker', '{"speaker_label":"spk_0","display_name":"张三","sample_start_ms":1000,"sample_end_ms":7500,"sample_asset_id":"a-done"}', 'spk_0 -> 张三', 'vp', 'pending_review', 'voiceprint', '{"display_name":""}', ?)
	`, nowStr); err != nil {
		t.Fatalf("seed preview draft: %v", err)
	}

	// Seed cross-session glossary hits for hotword suggestions.
	if err := store.RecordCorrectionGlossaryHits(ctx, "s-done", []db.CorrectionGlossaryHit{{From: "太瑞", To: "Tauri", Occurrences: 1}}, now); err != nil {
		t.Fatalf("RecordCorrectionGlossaryHits 1: %v", err)
	}
	if err := store.RecordCorrectionGlossaryHits(ctx, "s-queued", []db.CorrectionGlossaryHit{{From: "太瑞", To: "Tauri", Occurrences: 1}}, now); err != nil {
		t.Fatalf("RecordCorrectionGlossaryHits 2: %v", err)
	}

	authReq := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, r)
		req.Header.Set("Authorization", "Bearer "+token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Draft audio preview endpoint: auth, 404, and 200 WAV clamped to <= 5s.
	unauth := httptest.NewRecorder()
	h.ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, "/api/v1/drafts/d-preview/audio-preview", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated audio-preview = %d, want 401", unauth.Code)
	}
	notFound := authReq(http.MethodGet, "/api/v1/drafts/d-missing/audio-preview", "")
	if notFound.Code != http.StatusNotFound {
		t.Fatalf("missing draft audio-preview = %d, want 404", notFound.Code)
	}
	prevRec := authReq(http.MethodGet, "/api/v1/drafts/d-preview/audio-preview", "")
	if prevRec.Code != http.StatusOK {
		t.Fatalf("GET audio-preview = %d: %s", prevRec.Code, prevRec.Body.String())
	}
	if ct := prevRec.Header().Get("Content-Type"); !strings.Contains(ct, "audio/wav") {
		t.Fatalf("audio-preview Content-Type = %q, want audio/wav", ct)
	}
	if !bytes.HasPrefix(prevRec.Body.Bytes(), []byte("RIFF")) {
		t.Fatalf("audio-preview did not return valid RIFF WAV bytes")
	}
	if prevRec.Header().Get("X-Sample-Start-Ms") != "1000" || prevRec.Header().Get("X-Sample-End-Ms") != "6000" {
		t.Fatalf("expected 6500ms preview clamped to 5000ms (1000..6000), got headers start=%q end=%q",
			prevRec.Header().Get("X-Sample-Start-Ms"), prevRec.Header().Get("X-Sample-End-Ms"))
	}

	// 1b. Session audio preview endpoint: auth, validation, 404, and 200 WAV clamped to <= 10s.
	sessUnauth := httptest.NewRecorder()
	h.ServeHTTP(sessUnauth, httptest.NewRequest(http.MethodGet, "/api/v1/sessions/s-done/audio-preview?start_ms=1000&end_ms=5000", nil))
	if sessUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated session audio-preview = %d, want 401", sessUnauth.Code)
	}
	sessBad := authReq(http.MethodGet, "/api/v1/sessions/s-done/audio-preview?start_ms=5000&end_ms=3000", "")
	if sessBad.Code != http.StatusBadRequest {
		t.Fatalf("invalid range session audio-preview = %d, want 400", sessBad.Code)
	}
	sessMiss := authReq(http.MethodGet, "/api/v1/sessions/s-missing/audio-preview?start_ms=1000&end_ms=5000", "")
	if sessMiss.Code != http.StatusNotFound {
		t.Fatalf("missing session audio-preview = %d, want 404", sessMiss.Code)
	}
	sessPrev := authReq(http.MethodGet, "/api/v1/sessions/s-done/audio-preview?start_ms=1000&end_ms=25000&speaker_label=spk_0", "")
	if sessPrev.Code != http.StatusOK {
		t.Fatalf("GET session audio-preview = %d: %s", sessPrev.Code, sessPrev.Body.String())
	}
	if ct := sessPrev.Header().Get("Content-Type"); !strings.Contains(ct, "audio/wav") {
		t.Fatalf("session audio-preview Content-Type = %q, want audio/wav", ct)
	}
	if !bytes.HasPrefix(sessPrev.Body.Bytes(), []byte("RIFF")) {
		t.Fatalf("session audio-preview did not return valid RIFF WAV bytes")
	}
	if sessPrev.Header().Get("X-Sample-Start-Ms") != "1000" || sessPrev.Header().Get("X-Sample-End-Ms") != "11000" {
		t.Fatalf("expected 24000ms session preview clamped to 10000ms (1000..11000), got start=%q end=%q",
			sessPrev.Header().Get("X-Sample-Start-Ms"), sessPrev.Header().Get("X-Sample-End-Ms"))
	}

	// 2. Hotword suggestions + dismiss endpoints.
	sugRec := authReq(http.MethodGet, "/api/v1/hotwords/suggestions", "")
	if sugRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/hotwords/suggestions = %d: %s", sugRec.Code, sugRec.Body.String())
	}
	var sugResp struct {
		Suggestions []db.HotwordSuggestion `json:"suggestions"`
	}
	if err := json.Unmarshal(sugRec.Body.Bytes(), &sugResp); err != nil {
		t.Fatalf("unmarshal suggestions: %v", err)
	}
	if len(sugResp.Suggestions) != 1 || sugResp.Suggestions[0].Term != "Tauri" {
		t.Fatalf("unexpected suggestions response: %+v", sugResp)
	}
	disRec := authReq(http.MethodPost, "/api/v1/hotwords/suggestions/dismiss", `{"term":"Tauri"}`)
	if disRec.Code != http.StatusOK {
		t.Fatalf("POST dismiss suggestion = %d: %s", disRec.Code, disRec.Body.String())
	}
	sugRec2 := authReq(http.MethodGet, "/api/v1/hotwords/suggestions", "")
	if err := json.Unmarshal(sugRec2.Body.Bytes(), &sugResp); err != nil {
		t.Fatalf("unmarshal suggestions after dismiss: %v", err)
	}
	if len(sugResp.Suggestions) != 0 {
		t.Fatalf("expected 0 suggestions after dismiss, got %+v", sugResp.Suggestions)
	}

	// 3. Done-session stage rerun endpoint.
	badStage := authReq(http.MethodPost, "/api/v1/sessions/s-done/rerun", `{"stage":"invalid"}`)
	if badStage.Code != http.StatusBadRequest {
		t.Fatalf("invalid rerun stage = %d, want 400", badStage.Code)
	}
	notDone := authReq(http.MethodPost, "/api/v1/sessions/s-queued/rerun", `{"stage":"summarize"}`)
	if notDone.Code != http.StatusConflict {
		t.Fatalf("rerun on non-done session = %d, want 409", notDone.Code)
	}
	okRerun := authReq(http.MethodPost, "/api/v1/sessions/s-done/rerun", `{"stage":"summarize"}`)
	if okRerun.Code != http.StatusAccepted && okRerun.Code != http.StatusOK {
		t.Fatalf("POST rerun summarize = %d: %s", okRerun.Code, okRerun.Body.String())
	}
	dupRerun := authReq(http.MethodPost, "/api/v1/sessions/s-done/rerun", `{"stage":"embed"}`)
	if dupRerun.Code != http.StatusConflict {
		t.Fatalf("concurrent rerun while job active = %d, want 409", dupRerun.Code)
	}
}
