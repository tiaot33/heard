package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	json "encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/service"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
	"github.com/tiaot33/heard/apps/server/internal/web"
)

type spyEmbedder struct {
	mu    sync.Mutex
	calls [][]string
}

func (e *spyEmbedder) Embed(_ context.Context, texts []string) (provider.EmbeddingResult, error) {
	e.mu.Lock()
	e.calls = append(e.calls, slices.Clone(texts))
	e.mu.Unlock()
	vecs := make([][]float32, len(texts))
	for i := range texts {
		vecs[i] = []float32{0.5, 0.5, 0.5, 0.5}
	}
	return provider.EmbeddingResult{
		Model:   "test-embed-v1",
		Vectors: vecs,
		Usage:   provider.UsageMetadata{Provider: "gemini", Model: "test-embed-v1", InputTokens: int64(len(texts) * 5)},
	}, nil
}

func (e *spyEmbedder) CallCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.calls)
}

func setupRefinementHTTPTest(t *testing.T) (*httptest.Server, *db.Store, *service.Service, *spyEmbedder, *[]db.CancelledJobLease, *int) {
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
	ing, err := ingest.NewService(store, archiveDir, logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	emb := &spyEmbedder{}
	appSvc, err := service.New(store, emb, service.WithVoiceprint(service.VoiceprintConfig{
		Enabled:              true,
		Mode:                 "local",
		ModelID:              "wespeaker-v1",
		Thresholds:           voiceprint.DefaultMatchThresholds(),
		MaxSamplesPerSpeaker: 20,
	}))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	var (
		cancelledMu     sync.Mutex
		cancelledLeases []db.CancelledJobLease
		wakeCount       int
	)
	const token = "refinement-test-token"
	h := NewHandler(
		ing,
		token,
		10<<20,
		logger,
		WithService(appSvc),
		WithWebUI(archiveDir),
		WithJobsCancel(func(leases ...db.CancelledJobLease) {
			cancelledMu.Lock()
			cancelledLeases = append(cancelledLeases, leases...)
			cancelledMu.Unlock()
		}),
		WithJobsWake(func() {
			cancelledMu.Lock()
			wakeCount++
			cancelledMu.Unlock()
		}),
	)
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts, store, appSvc, emb, &cancelledLeases, &wakeCount
}

func doAuthJSONRequest(t *testing.T, method, url string, body any) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, url, reader)
	if err != nil {
		t.Fatalf("NewRequest %s %s: %v", method, url, err)
	}
	req.Header.Set("Authorization", "Bearer refinement-test-token")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do %s %s: %v", method, url, err)
	}
	return resp
}

func TestTranscriptRefinementEditSplitRestoreAndBoundaries(t *testing.T) {
	ctx := t.Context()
	ts, store, _, emb, cancelledLeases, wakeCount := setupRefinementHTTPTest(t)
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	nowStr := db.FormatTimestamp(now)

	// Seed a dual-track session with words_json, a voiceprint job in processing,
	// a verified=1 embedding, a verified=0 embedding, semantic_chunks, and an
	// oversized segment to verify is_truncated_part.
	wordsJSON := `[{"text":"主持人","start_ms":1000,"end_ms":1600,"confidence":0.95},{"text":"开场","start_ms":1700,"end_ms":2200,"confidence":0.95},{"text":"嘉宾","start_ms":3000,"end_ms":3600,"confidence":0.95},{"text":"回应","start_ms":3700,"end_ms":4500,"confidence":0.95}]`
	oversizedText := strings.Repeat("这是一段非常长的连续发言用于触发分页截断标记。", 25)
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, correction_mode, created_at, updated_at)
			VALUES ('s-dual', '双轨精校测试', 'meeting', 'desktop_macos', ?, ?, 20000, 'a-dual', 'done', 'audio_grounded', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, asr_done, correction_done, created_at)
			VALUES ('a-dual', 's-dual', 'primary', 'desktop_macos', 'dual_me_remote', 'ogg_opus', 'sha-dual', 2048, 'archive/dual.ogg', '{}', ?, ?, 20000, 1, 1, ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		// Insert immutable raw_transcript_segments baseline.
		res0, err := tx.ExecContext(ctx, `
			INSERT INTO raw_transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, words_json, created_at)
			VALUES ('s-dual', 'a-dual', 0, '[我]', 'left', 0, 900, '我自己说的开场白', 0.95, '', ?)
		`, nowStr)
		if err != nil {
			return err
		}
		rawID0, _ := res0.LastInsertId()
		res1, err := tx.ExecContext(ctx, `
			INSERT INTO raw_transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, words_json, created_at)
			VALUES ('s-dual', 'a-dual', 1, 'spk_0', 'right', 1000, 4500, '主持人开场嘉宾回应', 0.92, ?, ?)
		`, wordsJSON, nowStr)
		if err != nil {
			return err
		}
		rawID1, _ := res1.LastInsertId()
		res2, err := tx.ExecContext(ctx, `
			INSERT INTO raw_transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, words_json, created_at)
			VALUES ('s-dual', 'a-dual', 2, 'spk_0', 'right', 5000, 5001, '短', 0.9, '', ?)
		`, nowStr)
		if err != nil {
			return err
		}
		rawID2, _ := res2.LastInsertId()
		res3, err := tx.ExecContext(ctx, `
			INSERT INTO raw_transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, words_json, created_at)
			VALUES ('s-dual', 'a-dual', 3, 'spk_0', 'right', 6000, 18000, ?, 0.9, '', ?)
		`, oversizedText, nowStr)
		if err != nil {
			return err
		}
		rawID3, _ := res3.LastInsertId()

		// Insert active segments matching raw initially.
		for _, seg := range []struct {
			seq       int
			spk, ch   string
			st, en    int64
			txt, wj   string
			rawID     int64
		}{
			{0, "[我]", "left", 0, 900, "我自己说的开场白", "", rawID0},
			{1, "spk_0", "right", 1000, 4500, "主持人开场嘉宾回应", wordsJSON, rawID1},
			{2, "spk_0", "right", 5000, 5001, "短", "", rawID2},
			{3, "spk_0", "right", 6000, 18000, oversizedText, "", rawID3},
		} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, words_json, source_raw_id, refinement_kind, manual_edited, created_at)
				VALUES ('s-dual', 'a-dual', ?, ?, ?, ?, ?, ?, '', 0.95, ?, ?, '', 0, ?)
			`, seg.seq, seg.spk, seg.ch, seg.st, seg.en, seg.txt, seg.wj, seg.rawID, nowStr); err != nil {
				return err
			}
		}

		// Confirmed zero-turn speaker spk_1 must never be hijacked by __new__!
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
			VALUES ('spk-alice', 'Alice', 0, '', ?, ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, speaker_id, display_name, talk_duration_ms, turn_count, talk_ratio, resolution_source, confidence, confirmed_at, updated_at)
			VALUES
				('s-dual', '[我]', NULL, '我', 900, 1, 0.06, 'dual_track', 1.0, ?, ?),
				('s-dual', 'spk_0', NULL, '', 15501, 1, 0.94, '', 0, '', ?),
				('s-dual', 'spk_1', 'spk-alice', 'Alice', 0, 0, 0, 'manual', 1.0, ?, ?)
		`, nowStr, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}

		// Seed existing semantic chunk so incremental re-embedding is exercised.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
			VALUES ('chk-0', 's-dual', 0, 0, 18000, '["[我]","spk_0"]', 'old-chunk', 'test-embed-v1', 4, ?, ?)
		`, voiceprint.EncodeVectorBlob([]float32{1, 0, 0, 0}), nowStr); err != nil {
			return err
		}

		// Seed an in-flight voiceprint job + unverified embedding + verified embedding.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, lease_token, lease_until, attempts, max_attempts, created_at, updated_at)
			VALUES ('job-vp-1', 's-dual', 'a-dual', 'voiceprint', 'processing', 'extracting', 'lease-vp-1', '2099-01-01T00:00:00Z', 1, 3, ?, ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO speaker_embeddings (id, speaker_id, session_id, speaker_label, source_type, model_id, dim, vector_blob, speech_ms, quality_score, verified, created_at)
			VALUES
				('emb-unv', NULL, 's-dual', 'spk_0', 'desktop_macos', 'wespeaker-v1', 4, ?, 4000, 0.9, 0, ?),
				('emb-ver', 'spk-alice', 's-dual', 'spk_1', 'desktop_macos', 'wespeaker-v1', 4, ?, 4000, 0.95, 1, ?)
		`, voiceprint.EncodeVectorBlob([]float32{0.1, 0.2, 0.3, 0.4}), nowStr, voiceprint.EncodeVectorBlob([]float32{0.4, 0.3, 0.2, 0.1}), nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed s-dual: %v", err)
	}

	// 1. Verify GET transcript with include_raw_sources=true returns channel, is_truncated_part, raw_sources;
	//    without include_raw_sources omits raw_sources.
	resp := doAuthJSONRequest(t, http.MethodGet, ts.URL+"/api/v1/sessions/s-dual/transcript?page=1&page_size=200", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET transcript status = %d", resp.StatusCode)
	}
	var pageNoRaw service.TranscriptPageOutput
	_ = json.UnmarshalRead(resp.Body, &pageNoRaw)
	_ = resp.Body.Close()
	if len(pageNoRaw.RawSources) != 0 {
		t.Fatalf("expected raw_sources omitted by default, got %+v", pageNoRaw.RawSources)
	}
	if len(pageNoRaw.Entries) < 2 || pageNoRaw.Entries[0].Channel != "left" || pageNoRaw.Entries[1].Channel != "right" {
		t.Fatalf("expected channel populated on entries, got %+v", pageNoRaw.Entries)
	}

	resp = doAuthJSONRequest(t, http.MethodGet, ts.URL+"/api/v1/sessions/s-dual/transcript?page=2&page_size=200&include_raw_sources=true", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET transcript page 2 status = %d", resp.StatusCode)
	}
	var pageWithRaw service.TranscriptPageOutput
	_ = json.UnmarshalRead(resp.Body, &pageWithRaw)
	_ = resp.Body.Close()
	if len(pageWithRaw.Entries) == 0 || !pageWithRaw.Entries[0].IsTruncatedPart {
		t.Fatalf("expected oversized segment slice to have is_truncated_part=true, got %+v", pageWithRaw.Entries)
	}
	if len(pageWithRaw.RawSources) == 0 {
		t.Fatalf("expected raw_sources populated when include_raw_sources=true")
	}

	// 2. Dual-track physical boundary checks on left channel ([我]) and right channel:
	// Left channel allows text-only PATCH:
	resp = doAuthJSONRequest(t, http.MethodPatch, ts.URL+"/api/v1/sessions/s-dual/transcript/0", map[string]any{
		"corrected_text": "我自己说的开场白修正",
	})
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("left channel text PATCH status = %d (%s)", resp.StatusCode, string(body))
	}
	_ = resp.Body.Close()

	// Left channel rejects speaker reassignment & __new__ & split:
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"left speaker reassign", http.MethodPatch, "/api/v1/sessions/s-dual/transcript/0", map[string]any{"speaker_label": "spk_0"}},
		{"left speaker __new__", http.MethodPatch, "/api/v1/sessions/s-dual/transcript/0", map[string]any{"speaker_label": "__new__"}},
		{"left split", http.MethodPost, "/api/v1/sessions/s-dual/transcript/0/split", map[string]any{
			"parts": []map[string]any{
				{"text": "我自己说", "speaker_label": "[我]"},
				{"text": "开场白", "speaker_label": "[我]"},
			},
		}},
		{"right assign [我]", http.MethodPatch, "/api/v1/sessions/s-dual/transcript/1", map[string]any{"speaker_label": "[我]"}},
		{"right split to [我]", http.MethodPost, "/api/v1/sessions/s-dual/transcript/1/split", map[string]any{
			"parts": []map[string]any{
				{"text": "主持人开场", "speaker_label": "spk_0"},
				{"text": "嘉宾回应", "speaker_label": "[我]"},
			},
		}},
		{"free-form speaker rejected", http.MethodPatch, "/api/v1/sessions/s-dual/transcript/1", map[string]any{"speaker_label": "自由字符串"}},
		{"cursor_offset rejected on split", http.MethodPost, "/api/v1/sessions/s-dual/transcript/1/split", map[string]any{
			"cursor_offset": 4,
			"parts": []map[string]any{
				{"text": "主持人开场", "speaker_label": "spk_0"},
				{"text": "嘉宾回应", "speaker_label": "__new__"},
			},
		}},
		{"short duration split rejected", http.MethodPost, "/api/v1/sessions/s-dual/transcript/2/split", map[string]any{
			"parts": []map[string]any{
				{"text": "前", "speaker_label": "spk_0"},
				{"text": "后", "speaker_label": "__new__"},
			},
		}},
	} {
		r := doAuthJSONRequest(t, tc.method, ts.URL+tc.path, tc.body)
		b, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400 (body=%s)", tc.name, r.StatusCode, string(b))
		}
	}

	// 3. Cursor split on seq=1 with words_json + __new__ (must skip confirmed spk_1 -> allocate spk_2!):
	resp = doAuthJSONRequest(t, http.MethodPost, ts.URL+"/api/v1/sessions/s-dual/transcript/1/split", map[string]any{
		"parts": []map[string]any{
			{"text": "主持人开场", "speaker_label": "spk_0"},
			{"text": "嘉宾回应", "speaker_label": "__new__"},
		},
		"split_anchor": "开场",
	})
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("POST split status = %d (%s)", resp.StatusCode, string(body))
	}
	var splitOut service.SplitTranscriptSegmentOutput
	_ = json.UnmarshalRead(resp.Body, &splitOut)
	_ = resp.Body.Close()
	if len(splitOut.Parts) != 2 {
		t.Fatalf("split parts len = %d, want 2", len(splitOut.Parts))
	}
	if splitOut.Parts[0].SpeakerLabel != "spk_0" || splitOut.Parts[1].SpeakerLabel != "spk_2" {
		t.Fatalf("expected __new__ to skip confirmed spk_1 and allocate spk_2, got %+v", splitOut.Parts)
	}
	if !splitOut.Parts[0].WordAligned || !splitOut.Parts[1].WordAligned {
		t.Fatalf("expected word-aligned split from words_json, got %+v", splitOut.Parts)
	}
	// Word alignment should preserve inter-word silence [1000..2200] and [3000..4500]!
	if splitOut.Parts[0].StartMs != 1000 || splitOut.Parts[0].EndMs != 2200 || splitOut.Parts[1].StartMs != 3000 || splitOut.Parts[1].EndMs != 4500 {
		t.Fatalf("unexpected word-aligned timings: %+v", splitOut.Parts)
	}
	if splitOut.Parts[0].RefinementKind != db.RefinementKindManualSplit || splitOut.Parts[1].RefinementKind != db.RefinementKindManualSplit {
		t.Fatalf("expected manual_split refinement_kind, got %+v", splitOut.Parts)
	}
	if len(*cancelledLeases) == 0 || (*cancelledLeases)[0].JobID != "job-vp-1" {
		t.Fatalf("expected in-flight voiceprint job lease cancelled on split, got %+v", *cancelledLeases)
	}
	if *wakeCount == 0 || !splitOut.VoiceprintEnqueued {
		t.Fatalf("expected fresh voiceprint job enqueued + wakeFn called, wake=%d out=%+v", *wakeCount, splitOut)
	}
	if emb.CallCount() == 0 {
		t.Fatalf("expected incremental chunk re-embedding to be triggered")
	}

	// Verify session detail exposes has_raw_transcript, has_manual_edits, and non-zero refinement_summary.
	resp = doAuthJSONRequest(t, http.MethodGet, ts.URL+"/api/v1/sessions/s-dual", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET session detail status = %d", resp.StatusCode)
	}
	var detailResp web.SessionDetailResponse
	_ = json.UnmarshalRead(resp.Body, &detailResp)
	_ = resp.Body.Close()
	if !detailResp.HasRawTranscript || !detailResp.HasManualEdits || detailResp.RefinementSummary == nil {
		t.Fatalf("unexpected session detail refinement fields: hasRaw=%v hasManual=%v summary=%+v",
			detailResp.HasRawTranscript, detailResp.HasManualEdits, detailResp.RefinementSummary)
	}
	if detailResp.RefinementSummary.SplitSources != 1 || detailResp.RefinementSummary.SplitSegments != 2 || detailResp.RefinementSummary.Rewritten != 1 || detailResp.RefinementSummary.SpeakerFixed != 1 {
		t.Fatalf("unexpected refinement_summary: %+v", detailResp.RefinementSummary)
	}

	// Verify GET transcript page 1 with include_raw_sources=true deduplicates raw_sources for the 2 split children!
	resp = doAuthJSONRequest(t, http.MethodGet, ts.URL+"/api/v1/sessions/s-dual/transcript?page=1&page_size=350&include_raw_sources=true", nil)
	var splitPage service.TranscriptPageOutput
	_ = json.UnmarshalRead(resp.Body, &splitPage)
	_ = resp.Body.Close()
	if splitPage.Entries[1].SourceRawID == 0 || splitPage.Entries[1].SourceRawID != splitPage.Entries[2].SourceRawID {
		t.Fatalf("split children must share the same source_raw_id: %+v vs %+v", splitPage.Entries[1], splitPage.Entries[2])
	}
	rawKey := strconv.FormatInt(splitPage.Entries[1].SourceRawID, 10)
	if rs, ok := splitPage.RawSources[rawKey]; !ok || rs.Text != "主持人开场嘉宾回应" {
		t.Fatalf("missing deduplicated raw_sources entry for source_raw_id=%s: %+v", rawKey, splitPage.RawSources)
	}

	// 4. Pure text edit on split child MUST preserve manual_split refinement_kind while setting manual_edited=1.
	resp = doAuthJSONRequest(t, http.MethodPatch, ts.URL+"/api/v1/sessions/s-dual/transcript/1", map[string]any{
		"corrected_text": "主持人开场修正",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH split child text status = %d", resp.StatusCode)
	}
	var patchSplitChild service.EditTranscriptSegmentOutput
	_ = json.UnmarshalRead(resp.Body, &patchSplitChild)
	_ = resp.Body.Close()
	if patchSplitChild.RefinementKind != db.RefinementKindManualSplit || !patchSplitChild.ManualEdited {
		t.Fatalf("editing split child must preserve manual_split: %+v", patchSplitChild)
	}

	// 5. Split a segment that already has corrected_text != '' -> MUST fall back to proportional split (word_aligned=false)!
	resp = doAuthJSONRequest(t, http.MethodPost, ts.URL+"/api/v1/sessions/s-dual/transcript/1/split", map[string]any{
		"parts": []map[string]any{
			{"text": "主持人", "speaker_label": "spk_0"},
			{"text": "开场修正", "speaker_label": "spk_2"},
		},
	})
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("split corrected segment status = %d (%s)", resp.StatusCode, string(b))
	}
	var corrSplitOut service.SplitTranscriptSegmentOutput
	_ = json.UnmarshalRead(resp.Body, &corrSplitOut)
	_ = resp.Body.Close()
	if corrSplitOut.Parts[0].WordAligned || corrSplitOut.Parts[1].WordAligned {
		t.Fatalf("expected proportional fallback (word_aligned=false) when splitting corrected_text != '', got %+v", corrSplitOut.Parts)
	}

	// 6. Pure speaker edit + text+speaker edit via PATCH:
	resp = doAuthJSONRequest(t, http.MethodPatch, ts.URL+"/api/v1/sessions/s-dual/transcript/4", map[string]any{
		"speaker_label": "spk_1",
	})
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("PATCH speaker-only status = %d (%s)", resp.StatusCode, string(b))
	}
	var spkPatchOut service.EditTranscriptSegmentOutput
	_ = json.UnmarshalRead(resp.Body, &spkPatchOut)
	_ = resp.Body.Close()
	if spkPatchOut.SpeakerLabel != "spk_1" || spkPatchOut.Speaker != "Alice" || spkPatchOut.RefinementKind != db.RefinementKindManualSpeaker {
		t.Fatalf("unexpected speaker-only PATCH output: %+v", spkPatchOut)
	}

	// 7. Active non-voiceprint job blocks PATCH, split, and restore-raw with 409 Conflict!
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
			VALUES ('job-rerun-1', 's-dual', 'a-dual', 'rerun_correct', 'queued', 'queued', 0, 3, ?, ?)
		`, nowStr, nowStr)
		return err
	}); err != nil {
		t.Fatalf("insert active rerun_correct job: %v", err)
	}
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPatch, "/api/v1/sessions/s-dual/transcript/1", map[string]any{"corrected_text": "冲突测试"}},
		{http.MethodPost, "/api/v1/sessions/s-dual/transcript/4/split", map[string]any{
			"parts": []map[string]any{{"text": "前", "speaker_label": "spk_0"}, {"text": "后", "speaker_label": "spk_2"}},
		}},
		{http.MethodPost, "/api/v1/sessions/s-dual/transcript/restore-raw", map[string]any{}},
	} {
		r := doAuthJSONRequest(t, tc.method, ts.URL+tc.path, tc.body)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusConflict {
			t.Fatalf("%s %s with active rerun_correct job: status = %d, want 409", tc.method, tc.path, r.StatusCode)
		}
	}
	// Mark rerun_correct done so restore can proceed.
	_ = store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE jobs SET status = 'done', stage = 'done' WHERE id = 'job-rerun-1'`)
		return err
	})

	// 8. One-click restore raw transcript!
	resp = doAuthJSONRequest(t, http.MethodPost, ts.URL+"/api/v1/sessions/s-dual/transcript/restore-raw", map[string]any{})
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("POST restore-raw status = %d (%s)", resp.StatusCode, string(b))
	}
	var restoreOut service.RestoreSessionRawOutput
	_ = json.UnmarshalRead(resp.Body, &restoreOut)
	_ = resp.Body.Close()
	if !restoreOut.RestoredFromRaw || restoreOut.SegmentCount != 4 {
		t.Fatalf("unexpected restore-raw output: %+v", restoreOut)
	}

	// Verify active segments match raw, manual_edited=false, refinement_summary=nil, correction_mode="".
	restoredSegs, err := store.ListTranscriptSegments(ctx, "s-dual")
	if err != nil || len(restoredSegs) != 4 {
		t.Fatalf("ListTranscriptSegments after restore = (%d, %v)", len(restoredSegs), err)
	}
	if restoredSegs[1].Text != "主持人开场嘉宾回应" || restoredSegs[1].SpeakerLabel != "spk_0" || restoredSegs[1].ManualEdited {
		t.Fatalf("segment 1 not restored to raw: %+v", restoredSegs[1])
	}
	resp = doAuthJSONRequest(t, http.MethodGet, ts.URL+"/api/v1/sessions/s-dual", nil)
	var afterRestoreDetail web.SessionDetailResponse
	_ = json.UnmarshalRead(resp.Body, &afterRestoreDetail)
	_ = resp.Body.Close()
	if afterRestoreDetail.HasManualEdits || afterRestoreDetail.RefinementSummary != nil || afterRestoreDetail.CorrectionMode != "" {
		t.Fatalf("expected clean detail state after restore, got hasManual=%v summary=%+v corrMode=%q",
			afterRestoreDetail.HasManualEdits, afterRestoreDetail.RefinementSummary, afterRestoreDetail.CorrectionMode)
	}
	// Verify verified=1 gallery prototype was NEVER deleted (detached instead).
	var verCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speaker_embeddings WHERE id = 'emb-ver' AND verified = 1`).Scan(&verCount); err != nil || verCount != 1 {
		t.Fatalf("verified=1 embedding must never be destroyed, count=%d err=%v", verCount, err)
	}
}

func TestSplitBothPartsNewSpeakerAndMultiChunkNamespace(t *testing.T) {
	ctx := t.Context()
	ts, store, _, _, _, _ := setupRefinementHTTPTest(t)
	nowStr := db.FormatTimestamp(time.Date(2026, 12, 31, 11, 30, 0, 0, time.UTC))

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s-chunk', '多分片命名空间测试', 'meeting', 'desktop_macos', ?, ?, 10000, 'a-c1', 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, chunk_index, role, source_type, channel_layout, codec, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, asr_done, correction_done, created_at)
			VALUES ('a-c1', 's-chunk', 1, 'primary', 'desktop_macos', 'mono_mixed', 'wav', 'sha-c1', 1024, 'archive/c1.wav', '{}', ?, ?, 10000, 1, 1, ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, created_at)
			VALUES ('s-chunk', 'a-c1', 0, 'c1_spk_0', 'mixed', 0, 6000, '甲说一句乙说一句', '', 0.9, ?)
		`, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed s-chunk: %v", err)
	}

	resp := doAuthJSONRequest(t, http.MethodPost, ts.URL+"/api/v1/sessions/s-chunk/transcript/0/split", map[string]any{
		"parts": []map[string]any{
			{"text": "甲说一句", "speaker_label": "__new__"},
			{"text": "乙说一句", "speaker_label": "__new__"},
		},
	})
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("multi-chunk split status = %d (%s)", resp.StatusCode, string(b))
	}
	var out service.SplitTranscriptSegmentOutput
	_ = json.UnmarshalRead(resp.Body, &out)
	_ = resp.Body.Close()
	if out.Parts[0].SpeakerLabel != "c1_spk_1" || out.Parts[1].SpeakerLabel != "c1_spk_2" {
		t.Fatalf("expected distinct multi-chunk canonical labels c1_spk_1 & c1_spk_2, got %+v", out.Parts)
	}
}

func TestStaleTranscriptVersionRejectedAfterSplit(t *testing.T) {
	ctx := t.Context()
	ts, store, _, _, _, _ := setupRefinementHTTPTest(t)
	nowStr := db.FormatTimestamp(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s-ver', '版本冲突测试', 'meeting', 'offline_bean', ?, ?, 10000, 'a-ver', 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, asr_done, correction_done, created_at)
			VALUES ('a-ver', 's-ver', 'primary', 'offline_bean', 'mono_mixed', 'wav', 'sha-ver', 1024, 'archive/ver.wav', '{}', ?, ?, 10000, 1, 1, ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, created_at)
			VALUES
				('s-ver', 'a-ver', 0, 'spk_0', 'mixed', 0, 4000, '甲方预算乙方排期', '', 0.9, ?),
				('s-ver', 'a-ver', 1, 'spk_0', 'mixed', 4000, 8000, '第二句需要改字', '', 0.9, ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed s-ver: %v", err)
	}

	// Load initial page with include_raw_sources=true to capture transcript_version.
	pageResp := doAuthJSONRequest(t, http.MethodGet, ts.URL+"/api/v1/sessions/s-ver/transcript?page=1&include_raw_sources=true", nil)
	var page service.TranscriptPageOutput
	_ = json.UnmarshalRead(pageResp.Body, &page)
	_ = pageResp.Body.Close()
	if page.TranscriptVersion == "" {
		t.Fatal("expected non-empty transcript_version when include_raw_sources=true")
	}

	// Split seq=0 using current transcript_version -> succeeds and reindexes seq=1 to seq=2.
	splitResp := doAuthJSONRequest(t, http.MethodPost, ts.URL+"/api/v1/sessions/s-ver/transcript/0/split", map[string]any{
		"parts": []map[string]any{
			{"text": "甲方预算", "speaker_label": "spk_0"},
			{"text": "乙方排期", "speaker_label": "__new__"},
		},
		"expected_transcript_version": page.TranscriptVersion,
	})
	if splitResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(splitResp.Body)
		_ = splitResp.Body.Close()
		t.Fatalf("split with valid version status = %d (%s)", splitResp.StatusCode, string(b))
	}
	_ = splitResp.Body.Close()

	// Stale PATCH targeting old seq=1 with pre-split transcript_version MUST return 409 Conflict
	// and MUST NOT corrupt the newly created split child at seq=1!
	stalePatch := doAuthJSONRequest(t, http.MethodPatch, ts.URL+"/api/v1/sessions/s-ver/transcript/1", map[string]any{
		"corrected_text":              "第二句已修正",
		"expected_transcript_version": page.TranscriptVersion,
	})
	_ = stalePatch.Body.Close()
	if stalePatch.StatusCode != http.StatusConflict {
		t.Fatalf("stale PATCH status = %d, want 409 Conflict", stalePatch.StatusCode)
	}

	// Stale split with pre-split transcript_version MUST also return 409 Conflict.
	staleSplit := doAuthJSONRequest(t, http.MethodPost, ts.URL+"/api/v1/sessions/s-ver/transcript/1/split", map[string]any{
		"parts": []map[string]any{
			{"text": "乙", "speaker_label": "spk_0"},
			{"text": "方排期", "speaker_label": "spk_0"},
		},
		"expected_transcript_version": page.TranscriptVersion,
	})
	_ = staleSplit.Body.Close()
	if staleSplit.StatusCode != http.StatusConflict {
		t.Fatalf("stale split status = %d, want 409 Conflict", staleSplit.StatusCode)
	}

	segs, err := store.ListTranscriptSegments(ctx, "s-ver")
	if err != nil || len(segs) != 3 {
		t.Fatalf("ListTranscriptSegments = (%+v, %v)", segs, err)
	}
	if segs[1].Text != "乙方排期" || segs[1].CorrectedText != "" || segs[2].Text != "第二句需要改字" {
		t.Fatalf("stale PATCH corrupted split child: %+v", segs)
	}
}

func TestTextOnlyRestoreWithInFlightVoiceprintReenqueuesAndIdleRestoreDoesNot(t *testing.T) {
	ctx := t.Context()
	ts, store, _, _, cancelledLeases, wakeCount := setupRefinementHTTPTest(t)
	now := time.Date(2026, 12, 31, 12, 10, 0, 0, time.UTC)
	nowStr := db.FormatTimestamp(now)

	// Seed 2 sessions with raw baseline and text-only edits:
	// - s-vp-active: has an in-flight processing voiceprint job
	// - s-vp-idle: has NO active voiceprint job
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, sid := range []string{"s-vp-active", "s-vp-idle"} {
			aid := "a-" + sid
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
				VALUES (?, ?, 'meeting', 'offline_bean', ?, ?, 8000, ?, 'done', ?, ?)
			`, sid, sid, nowStr, nowStr, aid, nowStr, nowStr); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, asr_done, correction_done, created_at)
				VALUES (?, ?, 'primary', 'offline_bean', 'mono_mixed', 'wav', ?, 1024, 'archive/vp.wav', '{}', ?, ?, 8000, 1, 1, ?)
			`, aid, sid, "sha-"+sid, nowStr, nowStr, nowStr); err != nil {
				return err
			}
			rawRes, err := tx.ExecContext(ctx, `
				INSERT INTO raw_transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, words_json, created_at)
				VALUES (?, ?, 0, 'spk_0', 'mixed', 0, 8000, '原始文字内容', 0.95, '', ?)
			`, sid, aid, nowStr)
			if err != nil {
				return err
			}
			rawID, _ := rawRes.LastInsertId()
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, words_json, source_raw_id, refinement_kind, manual_edited, created_at)
				VALUES (?, ?, 0, 'spk_0', 'mixed', 0, 8000, '原始文字内容', '手工改字内容', 0.95, '', ?, '', 1, ?)
			`, sid, aid, rawID, nowStr); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, lease_token, lease_until, attempts, max_attempts, created_at, updated_at)
			VALUES ('job-vp-inflight', 's-vp-active', 'a-s-vp-active', 'voiceprint', 'processing', 'extracting', 'lease-vp-inflight', '2099-01-01T00:00:00Z', 1, 3, ?, ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed vp restore sessions: %v", err)
	}

	// Case 1: Idle session text-only restore must NOT trigger needless voiceprint churn.
	rIdle := doAuthJSONRequest(t, http.MethodPost, ts.URL+"/api/v1/sessions/s-vp-idle/transcript/restore-raw", map[string]any{})
	if rIdle.StatusCode != http.StatusOK {
		t.Fatalf("idle restore status = %d", rIdle.StatusCode)
	}
	var idleOut service.RestoreSessionRawOutput
	_ = json.UnmarshalRead(rIdle.Body, &idleOut)
	_ = rIdle.Body.Close()
	if idleOut.VoiceprintEnqueued || *wakeCount != 0 || len(*cancelledLeases) != 0 {
		t.Fatalf("idle text-only restore should not enqueue voiceprint: out=%+v wake=%d cancelled=%+v", idleOut, *wakeCount, *cancelledLeases)
	}

	// Case 2: In-flight voiceprint session text-only restore MUST supersede the stale job,
	// cancel its lease, enqueue a replacement voiceprint job, and wake the worker!
	rAct := doAuthJSONRequest(t, http.MethodPost, ts.URL+"/api/v1/sessions/s-vp-active/transcript/restore-raw", map[string]any{})
	if rAct.StatusCode != http.StatusOK {
		t.Fatalf("active restore status = %d", rAct.StatusCode)
	}
	var actOut service.RestoreSessionRawOutput
	_ = json.UnmarshalRead(rAct.Body, &actOut)
	_ = rAct.Body.Close()
	if !actOut.VoiceprintEnqueued || *wakeCount != 1 || len(*cancelledLeases) != 1 || (*cancelledLeases)[0].JobID != "job-vp-inflight" {
		t.Fatalf("in-flight voiceprint must be superseded and replaced on text-only restore: out=%+v wake=%d cancelled=%+v", actOut, *wakeCount, *cancelledLeases)
	}

	var oldStatus, oldStage string
	if err := store.Reader().QueryRowContext(ctx, `SELECT status, stage FROM jobs WHERE id = 'job-vp-inflight'`).Scan(&oldStatus, &oldStage); err != nil {
		t.Fatalf("query old voiceprint job: %v", err)
	}
	if oldStatus != "done" || oldStage != "superseded" {
		t.Fatalf("old voiceprint job = (%s/%s), want done/superseded", oldStatus, oldStage)
	}
	var queuedCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE session_id = 's-vp-active' AND job_type = 'voiceprint' AND status = 'queued'`).Scan(&queuedCount); err != nil || queuedCount != 1 {
		t.Fatalf("expected 1 replacement queued voiceprint job, got count=%d err=%v", queuedCount, err)
	}
}

func TestMonoTrackForbidsLiteralSelfAndLegacyRestoreIsIdempotent(t *testing.T) {
	ctx := t.Context()
	ts, store, _, _, _, _ := setupRefinementHTTPTest(t)
	nowStr := db.FormatTimestamp(time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC))

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s-mono', '单轨历史会话', 'meeting', 'offline_bean', ?, ?, 8000, 'a-mono', 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, asr_done, correction_done, created_at)
			VALUES ('a-mono', 's-mono', 'primary', 'offline_bean', 'mono_mixed', 'wav', 'sha-mono', 1024, 'archive/mono.wav', '{}', ?, ?, 8000, 1, 1, ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		// Legacy session WITHOUT raw_transcript_segments, only corrected_text.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, created_at)
			VALUES ('s-mono', 'a-mono', 0, 'spk_0', 'mixed', 0, 8000, '原始单轨句', '历史校对句', 0.9, ?)
		`, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed s-mono: %v", err)
	}

	// Mono-track forbids literal [我] on PATCH and split.
	r1 := doAuthJSONRequest(t, http.MethodPatch, ts.URL+"/api/v1/sessions/s-mono/transcript/0", map[string]any{"speaker_label": "[我]"})
	_ = r1.Body.Close()
	if r1.StatusCode != http.StatusBadRequest {
		t.Fatalf("mono PATCH [我] status = %d, want 400", r1.StatusCode)
	}
	r2 := doAuthJSONRequest(t, http.MethodPost, ts.URL+"/api/v1/sessions/s-mono/transcript/0/split", map[string]any{
		"parts": []map[string]any{
			{"text": "原始", "speaker_label": "[我]"},
			{"text": "单轨句", "speaker_label": "spk_0"},
		},
	})
	_ = r2.Body.Close()
	if r2.StatusCode != http.StatusBadRequest {
		t.Fatalf("mono split [我] status = %d, want 400", r2.StatusCode)
	}

	// Legacy session overview has_raw_transcript=true because corrected_text != ''.
	detResp := doAuthJSONRequest(t, http.MethodGet, ts.URL+"/api/v1/sessions/s-mono", nil)
	var det web.SessionDetailResponse
	_ = json.UnmarshalRead(detResp.Body, &det)
	_ = detResp.Body.Close()
	if !det.HasRawTranscript || !det.HasCorrectedSegments {
		t.Fatalf("expected legacy corrected session to expose has_raw_transcript & has_corrected_segments, got %+v", det)
	}

	// Restore raw idempotently clears legacy corrected_text without raw_transcript_segments.
	for attempt := range 2 {
		rr := doAuthJSONRequest(t, http.MethodPost, ts.URL+"/api/v1/sessions/s-mono/transcript/restore-raw", map[string]any{})
		if rr.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(rr.Body)
			_ = rr.Body.Close()
			t.Fatalf("legacy restore attempt %d status = %d (%s)", attempt, rr.StatusCode, string(b))
		}
		var out service.RestoreSessionRawOutput
		_ = json.UnmarshalRead(rr.Body, &out)
		_ = rr.Body.Close()
		if out.RestoredFromRaw || out.SegmentCount != 1 {
			t.Fatalf("legacy restore attempt %d unexpected out: %+v", attempt, out)
		}
	}
	segs, _ := store.ListTranscriptSegments(ctx, "s-mono")
	if len(segs) != 1 || segs[0].CorrectedText != "" || segs[0].Text != "原始单轨句" {
		t.Fatalf("expected legacy corrected_text cleared, got %+v", segs)
	}
}
