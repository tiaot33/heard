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
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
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

	// /healthz does not require auth.
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz status = %d, want 200", resp.StatusCode)
	}

	// Missing & invalid tokens must be rejected with 401.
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

	// Valid auth on unknown job -> 404.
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

	// First upload (meta before audio) -> 201 Created.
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

	// Second upload (audio before meta, same sha256) -> 200 OK deduplicated: true.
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

	// GET /api/v1/jobs/{job_id} returns the queued job.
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

	// Bad meta (unknown field) -> 400.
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

	// Oversized audio -> 413.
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
