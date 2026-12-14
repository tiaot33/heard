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
