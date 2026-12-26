package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/service"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

type stubHTTPVPExtractor struct{}

func (stubHTTPVPExtractor) Extract(context.Context, []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
	return voiceprint.ExtractResponse{}, nil
}

func (stubHTTPVPExtractor) Health(context.Context) voiceprint.HealthStatus {
	return voiceprint.HealthStatus{OK: true, Mode: "http", ModelID: "campplus-http-v1", Message: "ok"}
}

func TestVoiceprintAndSpeakerHTTPEndpoints(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ingSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	appSvc, err := service.New(store, nil, service.WithVoiceprint(service.VoiceprintConfig{
		Enabled:              true,
		Mode:                 "http",
		ModelID:              "campplus-http-v1",
		Extractor:            stubHTTPVPExtractor{},
		Thresholds:           voiceprint.DefaultMatchThresholds(),
		MaxSamplesPerSpeaker: 20,
	}))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	const tok = "vp-http-secret"
	h := NewHandler(ingSvc, tok, 64<<20, nil, WithService(appSvc))
	ts := httptest.NewServer(h)
	defer ts.Close()

	nowStr := db.FormatTimestamp(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s1', 'API Session', 'conversation', 'offline_bean', ?, ?, 30000, 'a1', 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES ('a1', 's1', 'primary', 'offline_bean', 'mono_mixed', ?, ?, 30000, 'sha-api-1', 100, 'archive/a1.wav', '{}', ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
			VALUES ('s1', 'a1', 0, 'spk_0', 'mixed', 0, 5000, '测试语音接口。', ?),
			       ('s1', 'a1', 1, 'spk_1', 'mixed', 6000, 12000, '确认批量草稿审核。', ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
			VALUES ('s1', 'spk_0', '', 5000, 1, 0.5, ?), ('s1', 'spk_1', '', 6000, 1, 0.5, ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
			ID: "emb-1", SessionID: "s1", SpeakerLabel: "spk_0", SourceType: "offline_bean",
			ModelID: "campplus-http-v1", Dim: 4, VectorBlob: voiceprint.EncodeVectorBlob([]float32{1, 0, 0, 0}),
			SpeechMs: 5000, QualityScore: 0.9, CreatedAt: nowStr,
		}, 20); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
			VALUES ('d-batch-1', 's1', 'rename_speaker', '{"speaker_label":"spk_1","display_name":"李四","confidence":0.82,"speech_ms":6000}', 'spk_1 -> 李四', 'voiceprint match', 'pending_review', 'voiceprint', '{"display_name":""}', ?)
		`, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed httpapi test: %v", err)
	}

	doReq := func(method, path string, body any) (int, []byte) {
		t.Helper()
		var reader io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			reader = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, ts.URL+path, reader)
		req.Header.Set("Authorization", "Bearer "+tok)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, raw
	}

	code, raw := doReq(http.MethodPut, "/api/v1/sessions/s1/speakers/spk_0", map[string]any{"mark_self": true})
	if code != http.StatusOK {
		t.Fatalf("mark_self status = %d: %s", code, raw)
	}
	var selfAssign service.RenameSpeakerOutput
	_ = json.Unmarshal(raw, &selfAssign)
	if !selfAssign.IsSelf || selfAssign.SpeakerID == "" {
		t.Fatalf("unexpected mark_self response: %+v", selfAssign)
	}

	code, raw = doReq(http.MethodPost, "/api/v1/drafts/batch-review", map[string]any{
		"draft_ids": []string{"d-batch-1"},
		"action":    "approve",
	})
	if code != http.StatusOK {
		t.Fatalf("batch-review status = %d: %s", code, raw)
	}
	var batchRes service.BatchReviewDraftsOutput
	_ = json.Unmarshal(raw, &batchRes)
	if batchRes.Processed != 1 {
		t.Fatalf("unexpected batch-review: %+v", batchRes)
	}

	code, raw = doReq(http.MethodGet, "/api/v1/speakers", nil)
	if code != http.StatusOK {
		t.Fatalf("list speakers status = %d: %s", code, raw)
	}
	var spkResp struct {
		Speakers []service.SpeakerDirectoryItem `json:"speakers"`
	}
	_ = json.Unmarshal(raw, &spkResp)
	if len(spkResp.Speakers) != 2 || !spkResp.Speakers[0].IsSelf {
		t.Fatalf("unexpected speakers list: %+v", spkResp.Speakers)
	}
	otherID := spkResp.Speakers[1].SpeakerID

	code, raw = doReq(http.MethodPatch, "/api/v1/speakers/"+otherID, map[string]any{
		"display_name": "李四（产品）",
		"notes":        "核心协作者",
	})
	if code != http.StatusOK {
		t.Fatalf("patch speaker status = %d: %s", code, raw)
	}

	code, raw = doReq(http.MethodGet, "/api/v1/speakers/"+selfAssign.SpeakerID+"/embeddings", nil)
	if code != http.StatusOK {
		t.Fatalf("list embeddings status = %d: %s", code, raw)
	}
	var embResp struct {
		Embeddings []service.SpeakerEmbeddingItem `json:"embeddings"`
	}
	_ = json.Unmarshal(raw, &embResp)
	if len(embResp.Embeddings) != 1 || embResp.Embeddings[0].ID != "emb-1" {
		t.Fatalf("unexpected speaker embeddings: %+v", embResp.Embeddings)
	}

	code, raw = doReq(http.MethodDelete, "/api/v1/voiceprint/embeddings/emb-1", nil)
	if code != http.StatusOK {
		t.Fatalf("delete embedding status = %d: %s", code, raw)
	}

	code, raw = doReq(http.MethodGet, "/api/v1/voiceprint/status", nil)
	if code != http.StatusOK {
		t.Fatalf("voiceprint status = %d: %s", code, raw)
	}
	var st service.VoiceprintStatusOutput
	_ = json.Unmarshal(raw, &st)
	if !st.Enabled || !st.Health.OK || st.Mode != "http" {
		t.Fatalf("unexpected voiceprint status: %+v", st)
	}

	code, raw = doReq(http.MethodPost, "/api/v1/voiceprint/backfill", map[string]any{"force": false})
	if code != http.StatusOK {
		t.Fatalf("voiceprint backfill status = %d: %s", code, raw)
	}
	var bf service.VoiceprintBackfillOutput
	_ = json.Unmarshal(raw, &bf)
	if bf.EnqueuedCount != 1 {
		t.Fatalf("unexpected backfill result: %+v", bf)
	}
}

func TestVoiceprintClustersAndSpeakerPreviewSpansHTTP(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ingSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	appSvc, err := service.New(store, nil, service.WithVoiceprint(service.VoiceprintConfig{
		Enabled:              true,
		Mode:                 "http",
		ModelID:              "wespeaker-v1",
		Extractor:            stubHTTPVPExtractor{},
		Thresholds:           voiceprint.DefaultMatchThresholds(),
		MaxSamplesPerSpeaker: 20,
	}))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	const tok = "vp-clusters-secret"
	h := NewHandler(ingSvc, tok, 64<<20, nil, WithService(appSvc))
	ts := httptest.NewServer(h)
	defer ts.Close()

	nowStr := db.FormatTimestamp(time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC))
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		for i, sid := range []string{"s1", "s2", "s3"} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
				VALUES (?, ?, 'conversation', 'offline_bean', ?, ?, 30000, ?, 'done', ?, ?)
			`, sid, "Bean "+sid, nowStr, nowStr, "a-"+sid, nowStr, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
				VALUES (?, ?, 'primary', 'offline_bean', 'mono_mixed', ?, ?, 30000, ?, 100, 'archive/a.ogg', '{}', ?)
			`, "a-"+sid, sid, nowStr, nowStr, "sha-cl-"+sid, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
				VALUES (?, ?, 0, 'spk_0', 'mixed', 1000, 7000, '我们今天对齐一下方案。', ?),
				       (?, ?, 1, 'spk_1', 'mixed', 8000, 14000, '好的，我补充两点。', ?)
			`, sid, "a-"+sid, nowStr, sid, "a-"+sid, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
				VALUES (?, 'spk_0', '', 6000, 1, 0.5, ?), (?, 'spk_1', '', 6000, 1, 0.5, ?)
			`, sid, nowStr, sid, nowStr); err != nil {
				return err
			}
			// Recurring speaker A across s1, s2, s3; s2 has best quality.
			q := 0.80
			if i == 1 {
				q = 0.95
			}
			if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
				ID: "emb-a-" + sid, SessionID: sid, SpeakerLabel: "spk_0", SourceType: "offline_bean",
				ModelID: "wespeaker-v1", Dim: 4, VectorBlob: voiceprint.EncodeVectorBlob([]float32{0.99, float32(i) * 0.03, 0, 0}),
				SpeechMs: 12000, QualityScore: q, SampleStartMs: 1200, SampleEndMs: 6800, CreatedAt: nowStr,
			}, 20); err != nil {
				return err
			}
		}
		// Singleton speaker B in s2 (spk_1). Note s1 spk_1 intentionally has NO embedding to verify transcript span fallback.
		if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
			ID: "emb-b-s2", SessionID: "s2", SpeakerLabel: "spk_1", SourceType: "offline_bean",
			ModelID: "wespeaker-v1", Dim: 4, VectorBlob: voiceprint.EncodeVectorBlob([]float32{0, 1, 0, 0}),
			SpeechMs: 9000, QualityScore: 0.88, SampleStartMs: 8200, SampleEndMs: 13500, CreatedAt: nowStr,
		}, 20); err != nil {
			return err
		}
		// Speaker in s3 spk_1 already covered by a pending rename_speaker draft -> excluded from clusters, counted in pending_draft_samples.
		if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
			ID: "emb-p-s3", SessionID: "s3", SpeakerLabel: "spk_1", SourceType: "offline_bean",
			ModelID: "wespeaker-v1", Dim: 4, VectorBlob: voiceprint.EncodeVectorBlob([]float32{0, 0, 1, 0}),
			SpeechMs: 9000, QualityScore: 0.86, SampleStartMs: 8000, SampleEndMs: 13000, CreatedAt: nowStr,
		}, 20); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
			VALUES ('d-pending-s3', 's3', 'rename_speaker', '{"speaker_label":"spk_1","display_name":"王五"}', 'spk_1 -> 王五', 'pending', 'pending_review', 'voiceprint', '{"display_name":""}', ?)
		`, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed clusters test: %v", err)
	}

	doReq := func(method, path string, body any) (int, []byte) {
		t.Helper()
		var reader io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			reader = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, ts.URL+path, reader)
		req.Header.Set("Authorization", "Bearer "+tok)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, raw
	}

	// 1. Session detail must include speaker preview spans (both embedding and transcript fallback).
	detail, err := appSvc.GetSessionOverview(ctx, "s1")
	if err != nil {
		t.Fatalf("GetSessionOverview(s1): %v", err)
	}
	spans := map[string][2]int64{}
	for _, sp := range detail.Speakers {
		spans[sp.SpeakerLabel] = [2]int64{sp.SampleStartMs, sp.SampleEndMs}
	}
	if spans["spk_0"] != [2]int64{1200, 6800} {
		t.Fatalf("spk_0 preview span = %v, want [1200 6800] (from embedding)", spans["spk_0"])
	}
	if spans["spk_1"][1] <= spans["spk_1"][0] {
		t.Fatalf("spk_1 preview span = %v, want non-empty transcript fallback", spans["spk_1"])
	}

	// 2. Clusters endpoint groups recurring speaker A (3 sessions) and singleton speaker B (1 session).
	code, raw := doReq(http.MethodGet, "/api/v1/voiceprint/clusters", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/voiceprint/clusters status = %d: %s", code, raw)
	}
	var cl service.UnmatchedClustersOutput
	if err := json.Unmarshal(raw, &cl); err != nil {
		t.Fatalf("decode clusters: %v", err)
	}
	if !cl.Enabled || cl.MultiSessionClusters != 1 || cl.SingletonClusters != 1 || cl.PendingDraftSamples != 1 {
		t.Fatalf("unexpected cluster summary: %+v", cl)
	}
	rep := cl.Clusters[0].Representative
	if rep.SessionID != "s2" || rep.SpeakerLabel != "spk_0" || cl.Clusters[0].SessionCount != 3 {
		t.Fatalf("unexpected primary cluster: %+v", cl.Clusters[0])
	}

	// 3. Labeling the representative triggers retroactive drafts for the other 2 sessions and removes the cluster.
	code, raw = doReq(http.MethodPut, "/api/v1/sessions/"+rep.SessionID+"/speakers/"+rep.SpeakerLabel, map[string]any{"mark_self": true})
	if code != http.StatusOK {
		t.Fatalf("PUT representative mark_self status = %d: %s", code, raw)
	}
	var assignOut service.RenameSpeakerOutput
	_ = json.Unmarshal(raw, &assignOut)
	if assignOut.RetroactiveDraftsCreated != 2 {
		t.Fatalf("retroactive_drafts_created = %d, want 2", assignOut.RetroactiveDraftsCreated)
	}

	code, raw = doReq(http.MethodGet, "/api/v1/voiceprint/clusters", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/voiceprint/clusters after label status = %d: %s", code, raw)
	}
	var clAfter service.UnmatchedClustersOutput
	_ = json.Unmarshal(raw, &clAfter)
	if clAfter.MultiSessionClusters != 0 || clAfter.SingletonClusters != 1 || clAfter.PendingDraftSamples != 3 {
		t.Fatalf("unexpected clusters after labeling representative: %+v", clAfter)
	}
}
