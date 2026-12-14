package search

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/pipeline"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

type fixedUnitEmbedder struct {
	calls atomic.Int64
}

func (e *fixedUnitEmbedder) Embed(_ context.Context, texts []string) (provider.EmbeddingResult, error) {
	e.calls.Add(1)
	vecs := make([][]float32, len(texts))
	for i := range texts {
		vecs[i] = []float32{1, 0, 0, 0}
	}
	return provider.EmbeddingResult{Model: "dedup-emb", Dim: 4, Vectors: vecs}, nil
}

func TestSearchExcludesFoldedDuplicatesAndRefreshesVectorIndex(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "search_dedup.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	blob := pipeline.EncodeFloat32Blob([]float32{1, 0, 0, 0})
	rows := []struct {
		id    string
		dupOf string
		text  string
	}{
		{"sess-primary", "", "今天评审季度预算方案和数据库扩容指标"},
		{"sess-dup", "sess-primary", "今天评审季度预算方案和数据库扩容指标"},
	}
	for _, r := range rows {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, duplicate_of_session_id, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES (?, ?, 'meeting', ?, 'offline_bean', '2026-12-14T01:00:00Z', '2026-12-14T01:10:00Z', 600000, 'done', '2026-12-14T01:10:00Z', '2026-12-14T01:10:00Z')
		`, r.id, r.id, r.dupOf); err != nil {
			t.Fatalf("seed session %s: %v", r.id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES (?, 0, 'spk_0', 'mixed', 1000, 5000, ?, 0.95, '2026-12-14T01:10:00Z')
		`, r.id, r.text); err != nil {
			t.Fatalf("seed segment %s: %v", r.id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
			VALUES (?, ?, 0, 1000, 5000, '["spk_0"]', ?, 'dedup-emb', 4, ?, '2026-12-14T01:10:00Z')
		`, "ch-"+r.id, r.id, r.text, blob); err != nil {
			t.Fatalf("seed chunk %s: %v", r.id, err)
		}
	}

	searcher := NewSearcher(store, &fixedUnitEmbedder{})

	for _, queryText := range []string{"预算", "季度预算方案", "semantic_only_probe_token"} {
		hits, err := searcher.Search(ctx, Query{Query: queryText, Limit: 10})
		if err != nil {
			t.Fatalf("Search(%q) default: %v", queryText, err)
		}
		if len(hits) != 1 || hits[0].SessionID != "sess-primary" || hits[0].DuplicateOfSessionID != "" {
			t.Fatalf("Search(%q) default = %+v, want only sess-primary", queryText, hits)
		}

		allHits, err := searcher.Search(ctx, Query{Query: queryText, IncludeDuplicates: true, Limit: 10})
		if err != nil {
			t.Fatalf("Search(%q) include_duplicates: %v", queryText, err)
		}
		if len(allHits) != 2 {
			t.Fatalf("Search(%q) include_duplicates count = %d, want 2: %+v", queryText, len(allHits), allHits)
		}
		foundDupMeta := false
		for _, h := range allHits {
			if h.SessionID == "sess-dup" && h.DuplicateOfSessionID == "sess-primary" {
				foundDupMeta = true
			}
		}
		if !foundDupMeta {
			t.Fatalf("Search(%q) include_duplicates missing duplicate_of_session_id: %+v", queryText, allHits)
		}

		onlyDup, err := searcher.Search(ctx, Query{Query: queryText, IncludeDuplicates: true, OnlyDuplicates: true, Limit: 10})
		if err != nil {
			t.Fatalf("Search(%q) only_duplicates: %v", queryText, err)
		}
		if len(onlyDup) != 1 || onlyDup[0].SessionID != "sess-dup" {
			t.Fatalf("Search(%q) only_duplicates = %+v, want only sess-dup", queryText, onlyDup)
		}
	}

	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE sessions SET duplicate_of_session_id = '', dedup_dismissed = 1, updated_at = '2026-12-14T01:20:00Z'
		WHERE id = 'sess-dup'
	`); err != nil {
		t.Fatalf("unfold sess-dup: %v", err)
	}

	semAfter, err := searcher.Search(ctx, Query{Query: "semantic_only_probe_token", Limit: 10})
	if err != nil {
		t.Fatalf("Search semantic after unfold: %v", err)
	}
	if len(semAfter) != 2 {
		t.Fatalf("semantic hits after unfold = %d, want 2: %+v", len(semAfter), semAfter)
	}
}

func TestSearchWithCountsSingleEmbedDistinctMultiSegmentAndOver100HiddenDuplicates(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "search_counts.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	blob := pipeline.EncodeFloat32Blob([]float32{1, 0, 0, 0})
	seedSession := func(id, kind, dupOf string, segCount, chunkCount int) {
		t.Helper()
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, duplicate_of_session_id, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'offline_bean', '2026-12-14T02:00:00Z', '2026-12-14T02:10:00Z', 600000, 'done', '2026-12-14T02:10:00Z', '2026-12-14T02:10:00Z')
		`, id, id, kind, dupOf); err != nil {
			t.Fatalf("seed session %s: %v", id, err)
		}
		for s := range segCount {
			if _, err := store.Writer().ExecContext(ctx, `
				INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
				VALUES (?, ?, 'spk_0', 'mixed', ?, ?, '批量隐藏重复检测关键词验证多片段去重计数', 0.95, '2026-12-14T02:10:00Z')
			`, id, s, int64(s*5000+1000), int64(s*5000+4000)); err != nil {
				t.Fatalf("seed seg %s/%d: %v", id, s, err)
			}
		}
		for c := range chunkCount {
			if _, err := store.Writer().ExecContext(ctx, `
				INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
				VALUES (?, ?, ?, ?, ?, '["spk_0"]', '批量隐藏重复检测关键词验证多片段去重计数', 'dedup-emb', 4, ?, '2026-12-14T02:10:00Z')
			`, fmt.Sprintf("ch-%s-%d", id, c), id, c, int64(c*5000+1000), int64(c*5000+4000), blob); err != nil {
				t.Fatalf("seed chunk %s/%d: %v", id, c, err)
			}
		}
	}

	seedSession("vis-primary", db.SessionKindMeeting, "", 1, 1)
	for i := range 105 {
		segs, chunks := 1, 1
		if i == 0 {
			segs, chunks = 4, 3
		}
		seedSession(fmt.Sprintf("dup-%03d", i), db.SessionKindMeeting, "vis-primary", segs, chunks)
	}
	seedSession("noise-1", db.SessionKindMediaOrNoise, "", 3, 2)
	seedSession("noise-2", db.SessionKindMediaOrNoise, "", 1, 1)

	emb := &fixedUnitEmbedder{}
	searcher := NewSearcher(store, emb)

	for _, qText := range []string{"批量隐藏重复检测", "semantic_only_over_100_probe"} {
		beforeCalls := emb.calls.Load()
		res, err := searcher.SearchWithCounts(ctx, Query{Query: qText, Limit: 10})
		if err != nil {
			t.Fatalf("SearchWithCounts(%q): %v", qText, err)
		}
		gotCalls := emb.calls.Load() - beforeCalls
		if gotCalls != 1 {
			t.Fatalf("SearchWithCounts(%q) called Embed %d times, want exactly 1", qText, gotCalls)
		}
		if len(res.Hits) != 1 || res.Hits[0].SessionID != "vis-primary" {
			t.Fatalf("SearchWithCounts(%q) visible hits = %+v, want only vis-primary", qText, res.Hits)
		}
		if res.HiddenDuplicateCount != 105 {
			t.Fatalf("SearchWithCounts(%q) HiddenDuplicateCount = %d, want 105", qText, res.HiddenDuplicateCount)
		}
		if res.HiddenNoiseCount != 2 {
			t.Fatalf("SearchWithCounts(%q) HiddenNoiseCount = %d, want 2", qText, res.HiddenNoiseCount)
		}
	}
}

func TestSearchWithCountsConcurrentStateFlipMaintainsDisjointSnapshot(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "search_race.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	blob := pipeline.EncodeFloat32Blob([]float32{1, 0, 0, 0})
	for _, id := range []string{"s-primary", "s-flip"} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, duplicate_of_session_id, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES (?, ?, 'meeting', '', 'offline_bean', '2026-12-14T03:00:00Z', '2026-12-14T03:10:00Z', 600000, 'done', '2026-12-14T03:10:00Z', '2026-12-14T03:10:00Z')
		`, id, id); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES (?, 0, 'spk_0', 'mixed', 1000, 5000, '并发快照一致性测试目标词', 0.95, '2026-12-14T03:10:00Z')
		`, id); err != nil {
			t.Fatalf("seed seg %s: %v", id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
			VALUES (?, ?, 0, 1000, 5000, '["spk_0"]', '并发快照一致性测试目标词', 'dedup-emb', 4, ?, '2026-12-14T03:10:00Z')
		`, "ch-"+id, id, blob); err != nil {
			t.Fatalf("seed chunk %s: %v", id, err)
		}
	}

	searcher := NewSearcher(store, &fixedUnitEmbedder{})
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		states := []struct {
			kind  string
			dupOf string
		}{
			{db.SessionKindMeeting, "s-primary"},
			{db.SessionKindMediaOrNoise, ""},
			{db.SessionKindMeeting, ""},
		}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			st := states[i%len(states)]
			_, _ = store.Writer().ExecContext(ctx, `
				UPDATE sessions SET kind = ?, duplicate_of_session_id = ? WHERE id = 's-flip'
			`, st.kind, st.dupOf)
		}
	})

	for i := range 60 {
		qText := "并发快照一致性"
		if i%2 == 1 {
			qText = "semantic_only_race_probe"
		}
		res, err := searcher.SearchWithCounts(ctx, Query{Query: qText, Limit: 10})
		if err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("SearchWithCounts iter %d: %v", i, err)
		}
		visSessions := make(map[string]struct{}, len(res.Hits))
		for _, h := range res.Hits {
			visSessions[h.SessionID] = struct{}{}
		}
		total := len(visSessions) + res.HiddenNoiseCount + res.HiddenDuplicateCount
		if total != 2 {
			close(stop)
			wg.Wait()
			t.Fatalf("iter %d inconsistent snapshot: visible=%d noise=%d dup=%d total=%d (want 2)", i, len(visSessions), res.HiddenNoiseCount, res.HiddenDuplicateCount, total)
		}
	}
	close(stop)
	wg.Wait()
}

type customVecEmbedder struct {
	vec []float32
}

func (e *customVecEmbedder) Embed(_ context.Context, texts []string) (provider.EmbeddingResult, error) {
	vecs := make([][]float32, len(texts))
	for i := range texts {
		vecs[i] = e.vec
	}
	return provider.EmbeddingResult{Model: "quant-emb", Dim: len(e.vec), Vectors: vecs}, nil
}

func TestSearchWithCountsHiddenSemanticFallbackWhenTop1ExactNonPositive(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "search_hidden_fallback.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	qVec := []float32{0.004, 0.004, 0.004, 0.004, 0.004, 0.004, 0.004, 1.0}
	qNorm, ok := normalizeFloat32(qVec)
	if !ok {
		t.Fatal("normalize query failed")
	}

	falsePosVec := []float32{1, 1, 1, 1, 1, 1, 1, -0.03}
	truePosVec := []float32{1, 0, 0, 0, 0, 0, 0, -0.001}

	falsePosBlob := pipeline.EncodeFloat32Blob(falsePosVec)
	truePosBlob := pipeline.EncodeFloat32Blob(truePosVec)

	exactFP, ok := CosineSimilarityNormalizedBlob(qNorm, falsePosBlob)
	if !ok || exactFP > 0 {
		t.Fatalf("expected falsePosVec exact cosine <= 0, got %v (ok=%v)", exactFP, ok)
	}
	exactTP, ok := CosineSimilarityNormalizedBlob(qNorm, truePosBlob)
	if !ok || exactTP <= 0 {
		t.Fatalf("expected truePosVec exact cosine > 0, got %v (ok=%v)", exactTP, ok)
	}

	qQ, qScale := quantizeUnitFloat32(qNorm)
	f32Buf := make([]float32, 8)
	fpQ := make([]int8, 8)
	tpQ := make([]int8, 8)
	fpScale, _ := decodeNormalizeQuantizeFloat32Blob(falsePosBlob, f32Buf, fpQ)
	tpScale, _ := decodeNormalizeQuantizeFloat32Blob(truePosBlob, f32Buf, tpQ)
	approxFP := float32(dotInt8(qQ, fpQ)) * qScale * fpScale
	approxTP := float32(dotInt8(qQ, tpQ)) * qScale * tpScale
	if !(approxFP > approxTP && approxTP > 0) {
		t.Fatalf("expected approxFP (%v) > approxTP (%v) > 0", approxFP, approxTP)
	}

	seed := func(id, kind, dupOf string, blobs [][]byte) {
		t.Helper()
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, duplicate_of_session_id, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'offline_bean', '2026-12-14T04:00:00Z', '2026-12-14T04:10:00Z', 600000, 'done', '2026-12-14T04:10:00Z', '2026-12-14T04:10:00Z')
		`, id, id, kind, dupOf); err != nil {
			t.Fatalf("seed session %s: %v", id, err)
		}
		for i, b := range blobs {
			if _, err := store.Writer().ExecContext(ctx, `
				INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
				VALUES (?, ?, ?, ?, ?, '["spk_0"]', 'unrelated lexical text', 'quant-emb', 8, ?, '2026-12-14T04:10:00Z')
			`, fmt.Sprintf("ch-%s-%d", id, i), id, i, int64(i*5000), int64(i*5000+4000), b); err != nil {
				t.Fatalf("seed chunk %s/%d: %v", id, i, err)
			}
		}
	}

	seed("vis-1", db.SessionKindMeeting, "", [][]byte{truePosBlob})
	seed("dup-fallback", db.SessionKindMeeting, "vis-1", [][]byte{falsePosBlob, truePosBlob})
	seed("noise-fallback", db.SessionKindMediaOrNoise, "", [][]byte{falsePosBlob, truePosBlob})
	seed("dup-only-neg", db.SessionKindMeeting, "vis-1", [][]byte{falsePosBlob})

	searcher := NewSearcher(store, &customVecEmbedder{vec: qVec})
	res, err := searcher.SearchWithCounts(ctx, Query{Query: "semantic_only_fallback_probe", Limit: 10})
	if err != nil {
		t.Fatalf("SearchWithCounts: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].SessionID != "vis-1" {
		t.Fatalf("visible hits = %+v, want only vis-1", res.Hits)
	}
	if res.HiddenDuplicateCount != 1 {
		t.Fatalf("HiddenDuplicateCount = %d, want 1 (dup-fallback counted, dup-only-neg excluded)", res.HiddenDuplicateCount)
	}
	if res.HiddenNoiseCount != 1 {
		t.Fatalf("HiddenNoiseCount = %d, want 1 (noise-fallback counted)", res.HiddenNoiseCount)
	}
}
