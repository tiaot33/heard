package httpapi

import (
	"context"
	json "encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/service"
)

type stubNamedEmbedder struct {
	model string
}

func (s stubNamedEmbedder) ModelName() string { return s.model }

func (s stubNamedEmbedder) Embed(_ context.Context, texts []string) (provider.EmbeddingResult, error) {
	vecs := make([][]float32, len(texts))
	for i := range texts {
		vecs[i] = []float32{1, 0, 0, 0}
	}
	return provider.EmbeddingResult{Model: s.model, Vectors: vecs}, nil
}

func TestOpsEmbeddingStatusAndBackfillAPI(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "emb-ops.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ing, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	appSvc, err := service.New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	var wakeCalls atomic.Int32
	token := "emb-ops-secret"
	h := NewHandler(ing, token, 10<<20, logger,
		WithService(appSvc),
		WithJobsWake(func() { wakeCalls.Add(1) }),
	)

	nowStr := db.FormatTimestamp(time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC))
	seedDoneSession := func(sid, chunkModel string, withChunk, withBlob bool) {
		t.Helper()
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES (?, ?, 'offline_bean', ?, ?, 30000, ?, 'done', ?, ?)
		`, sid, sid, nowStr, nowStr, "a-"+sid, nowStr, nowStr); err != nil {
			t.Fatalf("seed session %s: %v", sid, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES (?, ?, 'primary', 'offline_bean', 'mono_mixed', ?, ?, 30000, ?, 1024, 'archive/a.ogg', '{}', ?)
		`, "a-"+sid, sid, nowStr, nowStr, "sha-"+sid, nowStr); err != nil {
			t.Fatalf("seed asset %s: %v", sid, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, start_ms, end_ms, speaker_label, text, created_at)
			VALUES (?, ?, 1, 0, 5000, 'spk_0', '讨论一下向量索引重建流程。', ?)
		`, sid, "a-"+sid, nowStr); err != nil {
			t.Fatalf("seed segment %s: %v", sid, err)
		}
		if withChunk {
			var blob any
			dim := 0
			if withBlob {
				blob = []byte{0, 0, 128, 63, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
				dim = 4
			}
			if _, err := store.Writer().ExecContext(ctx, `
				INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
				VALUES (?, ?, 0, 0, 5000, '["spk_0"]', '讨论一下向量索引重建流程。', ?, ?, ?, ?)
			`, "ch-"+sid, sid, chunkModel, dim, blob, nowStr); err != nil {
				t.Fatalf("seed chunk %s: %v", sid, err)
			}
		}
	}

	// s-synced: already indexed with new model "emb-v2".
	seedDoneSession("s-synced", "emb-v2", true, true)
	// s-stale: indexed with old model "emb-v1".
	seedDoneSession("s-stale", "emb-v1", true, true)
	// s-missing-blob: chunk exists but embedding_blob IS NULL.
	seedDoneSession("s-missing-blob", "", true, false)
	// s-no-chunk: no semantic_chunks at all.
	seedDoneSession("s-no-chunk", "", false, false)

	authReq := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Auth required.
	unauth := httptest.NewRecorder()
	h.ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, "/api/v1/ops/embeddings/status", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauth.Code)
	}

	// 2. Disabled embedding provider -> enabled=false, backfill returns 409 Conflict.
	stRec := authReq(http.MethodGet, "/api/v1/ops/embeddings/status", "")
	if stRec.Code != http.StatusOK {
		t.Fatalf("GET status (disabled) = %d: %s", stRec.Code, stRec.Body.String())
	}
	var st service.EmbeddingStatusOutput
	if err := json.Unmarshal(stRec.Body.Bytes(), &st); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if st.Enabled || st.TotalDoneSessions != 4 || st.MissingVectorSessions != 2 {
		t.Fatalf("unexpected disabled status: %+v", st)
	}
	disBF := authReq(http.MethodPost, "/api/v1/ops/embeddings/backfill", `{}`)
	if disBF.Code != http.StatusConflict {
		t.Fatalf("POST backfill when disabled = %d, want 409", disBF.Code)
	}

	// 3. Hot-swap to embedder "emb-v2" -> status reports 1 synced, 2 missing, 1 stale (pending=3).
	appSvc.UpdateEmbedder(stubNamedEmbedder{model: "emb-v2"})
	stRec2 := authReq(http.MethodGet, "/api/v1/ops/embeddings/status", "")
	if stRec2.Code != http.StatusOK {
		t.Fatalf("GET status (enabled) = %d: %s", stRec2.Code, stRec2.Body.String())
	}
	if err := json.Unmarshal(stRec2.Body.Bytes(), &st); err != nil {
		t.Fatalf("unmarshal enabled status: %v", err)
	}
	if !st.Enabled || st.Model != "emb-v2" || st.TotalDoneSessions != 4 || st.IndexedSessions != 1 || st.MissingVectorSessions != 2 || st.StaleModelSessions != 1 || st.PendingBackfillSessions != 3 || st.IndexedChunks != 1 || st.TotalChunks != 3 {
		t.Fatalf("unexpected enabled status: %+v", st)
	}

	// 4. Invalid backfill body rejected with 400.
	badBF := authReq(http.MethodPost, "/api/v1/ops/embeddings/backfill", `{"force":"yes"}`)
	if badBF.Code != http.StatusBadRequest {
		t.Fatalf("POST invalid backfill = %d, want 400", badBF.Code)
	}

	// 5. Incremental backfill (force=false) enqueues 3 jobs (s-stale, s-missing-blob, s-no-chunk) and wakes worker.
	bfRec := authReq(http.MethodPost, "/api/v1/ops/embeddings/backfill", `{"force":false}`)
	if bfRec.Code != http.StatusOK {
		t.Fatalf("POST backfill(false) = %d: %s", bfRec.Code, bfRec.Body.String())
	}
	var bfOut service.EmbeddingBackfillOutput
	if err := json.Unmarshal(bfRec.Body.Bytes(), &bfOut); err != nil {
		t.Fatalf("unmarshal backfill: %v", err)
	}
	if bfOut.EnqueuedCount != 3 || bfOut.SkippedCount != 0 || bfOut.Model != "emb-v2" || bfOut.Force {
		t.Fatalf("unexpected backfill(false) output: %+v", bfOut)
	}
	if wakeCalls.Load() != 1 {
		t.Fatalf("expected jobsWakeFn called once, got %d", wakeCalls.Load())
	}

	// 6. Calling force=true while those 3 are queued skips the 3 active ones and enqueues only s-synced.
	forceRec := authReq(http.MethodPost, "/api/v1/ops/embeddings/backfill", `{"force":true}`)
	if forceRec.Code != http.StatusOK {
		t.Fatalf("POST backfill(true) = %d: %s", forceRec.Code, forceRec.Body.String())
	}
	if err := json.Unmarshal(forceRec.Body.Bytes(), &bfOut); err != nil {
		t.Fatalf("unmarshal force backfill: %v", err)
	}
	if bfOut.EnqueuedCount != 1 || bfOut.SkippedCount != 3 || !bfOut.Force {
		t.Fatalf("unexpected backfill(true) output: %+v", bfOut)
	}

	// 7. Status reflects 4 active rerun_embed jobs.
	stRec3 := authReq(http.MethodGet, "/api/v1/ops/embeddings/status", "")
	if err := json.Unmarshal(stRec3.Body.Bytes(), &st); err != nil {
		t.Fatalf("unmarshal status after backfill: %v", err)
	}
	if st.ActiveJobs != 4 {
		t.Fatalf("active_jobs = %d, want 4", st.ActiveJobs)
	}
}
