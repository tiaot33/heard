package search

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/pipeline"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

func TestVectorIndexSessionMergeDeleteAndLowerIDInsert(t *testing.T) {
	ctx := t.Context()

	t.Run("SessionMergeAndDeleteNoPanic", func(t *testing.T) {
		store, err := db.Open(ctx, filepath.Join(t.TempDir(), "merge.db"))
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })

		w := store.Writer()
		if _, err := w.ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES
				('s1', 'Primary Session', 'desktop_macos', 'feishu', '2026-12-10T09:00:00Z', '2026-12-10T10:00:00Z', 3600000, 'done', '2026-12-10T10:00:00Z', '2026-12-10T10:00:00Z'),
				('s2', 'Absorbed Session', 'phone_memo', '', '2026-12-10T09:00:00Z', '2026-12-10T10:00:00Z', 3600000, 'done', '2026-12-10T10:00:00Z', '2026-12-10T10:00:00Z')
		`); err != nil {
			t.Fatalf("seed sessions: %v", err)
		}
		vec := pipeline.EncodeFloat32Blob([]float32{1, 0, 0, 0})
		if _, err := w.ExecContext(ctx, `
			INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
			VALUES ('c-s2', 's2', 0, 1000, 5000, '["[我]"]', '[我]: 合并前在 s2 的语义内容', 'test-emb', 4, ?, '2026-12-10T10:00:00Z')
		`, vec); err != nil {
			t.Fatalf("seed chunk: %v", err)
		}

		emb := stubEmbedder{
			fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
				return provider.EmbeddingResult{Model: "test-emb", Dim: 4, Vectors: [][]float32{{1, 0, 0, 0}}}, nil
			},
		}
		searcher := NewSearcher(store, emb)

		before, err := searcher.Search(ctx, Query{Query: "完全无词法命中"})
		if err != nil {
			t.Fatalf("warm Search: %v", err)
		}
		if len(before) != 1 || before[0].SessionID != "s2" {
			t.Fatalf("before merge expected s2, got %+v", before)
		}

		// Simulate ingest.absorbSession: reparent chunks from s2 -> s1 and delete s2.
		if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE semantic_chunks SET session_id = 's1' WHERE session_id = 's2'`); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = 's2'`)
			return err
		}); err != nil {
			t.Fatalf("simulate absorbSession: %v", err)
		}

		after, err := searcher.Search(ctx, Query{Query: "完全无词法命中"})
		if err != nil {
			t.Fatalf("Search after session merge: %v", err)
		}
		if len(after) != 1 || after[0].SessionID != "s1" || after[0].Title != "Primary Session" {
			t.Fatalf("expected hit attributed to merged s1, got %+v", after)
		}
	})

	t.Run("LowerIDEmptySessionInsertAndDeleteRemapsChunkSessIdx", func(t *testing.T) {
		store, err := db.Open(ctx, filepath.Join(t.TempDir(), "remap.db"))
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })

		w := store.Writer()
		if _, err := w.ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES ('sess-b', 'Session B', 'desktop_macos', 'tencent_meeting', '2026-12-12T10:00:00Z', '2026-12-12T11:00:00Z', 3600000, 'done', '2026-12-12T11:00:00Z', '2026-12-12T11:00:00Z')
		`); err != nil {
			t.Fatalf("seed sess-b: %v", err)
		}
		vec := pipeline.EncodeFloat32Blob([]float32{1, 0, 0, 0})
		if _, err := w.ExecContext(ctx, `
			INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
			VALUES ('c-b', 'sess-b', 0, 1000, 5000, '["[我]"]', '[我]: Session B 报价讨论', 'test-emb', 4, ?, '2026-12-12T11:00:00Z')
		`, vec); err != nil {
			t.Fatalf("seed chunk: %v", err)
		}

		emb := stubEmbedder{
			fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
				return provider.EmbeddingResult{Model: "test-emb", Dim: 4, Vectors: [][]float32{{1, 0, 0, 0}}}, nil
			},
		}
		searcher := NewSearcher(store, emb)

		if hits, err := searcher.Search(ctx, Query{Query: "无词法"}); err != nil || len(hits) != 1 || hits[0].SessionID != "sess-b" {
			t.Fatalf("warm Search = (%+v, %v), want sess-b", hits, err)
		}

		// Insert an empty session whose ID sorts BEFORE sess-b (chunkCount/chunkVersion unchanged!).
		if _, err := w.ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES ('sess-a', 'Session A (Queued)', 'phone_memo', 'wechat', '2026-12-12T10:00:00Z', '2026-12-12T10:10:00Z', 600000, 'queued', '2026-12-12T10:10:00Z', '2026-12-12T10:10:00Z')
		`); err != nil {
			t.Fatalf("insert sess-a: %v", err)
		}

		hits, err := searcher.Search(ctx, Query{Query: "无词法"})
		if err != nil {
			t.Fatalf("Search after lower-ID insert: %v", err)
		}
		if len(hits) != 1 || hits[0].SessionID != "sess-b" || hits[0].Title != "Session B" || hits[0].SourceApp != "tencent_meeting" {
			t.Fatalf("wrong session attribution after lower-ID insert: %+v", hits)
		}

		// Now delete empty sess-a so sessions shrinks from 2 -> 1 while chunkSessIdx was 1.
		if _, err := w.ExecContext(ctx, `DELETE FROM sessions WHERE id = 'sess-a'`); err != nil {
			t.Fatalf("delete sess-a: %v", err)
		}
		hitsAfterDel, err := searcher.Search(ctx, Query{Query: "无词法"})
		if err != nil {
			t.Fatalf("Search after empty session delete: %v", err)
		}
		if len(hitsAfterDel) != 1 || hitsAfterDel[0].SessionID != "sess-b" {
			t.Fatalf("expected sess-b after deleting empty sess-a, got %+v", hitsAfterDel)
		}
	})

	t.Run("ParallelScanSessionMergeNoPanic", func(t *testing.T) {
		store, err := db.Open(ctx, filepath.Join(t.TempDir(), "parallel-merge.db"))
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })

		if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
				VALUES
					('s1', 'Primary', 'desktop_macos', 'feishu', '2026-12-10T09:00:00Z', '2026-12-10T10:00:00Z', 3600000, 'done', '2026-12-10T10:00:00Z', '2026-12-10T10:00:00Z'),
					('s2', 'Absorbed', 'phone_memo', '', '2026-12-10T09:00:00Z', '2026-12-10T10:00:00Z', 3600000, 'done', '2026-12-10T10:00:00Z', '2026-12-10T10:00:00Z')
			`); err != nil {
				return err
			}
			stmt, err := tx.PrepareContext(ctx, `
				INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
				VALUES (?, 's2', ?, ?, ?, '["[我]"]', 'parallel merge chunk', 'test-emb', 4, ?, '2026-12-10T10:00:00Z')
			`)
			if err != nil {
				return err
			}
			defer stmt.Close()
			vec := pipeline.EncodeFloat32Blob([]float32{1, 0, 0, 0})
			for i := range 4200 {
				if _, err := stmt.ExecContext(ctx, fmt.Sprintf("pm-%05d", i), i, int64(i*1000), int64(i*1000+500), vec); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed parallel chunks: %v", err)
		}

		emb := stubEmbedder{
			fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
				return provider.EmbeddingResult{Model: "test-emb", Dim: 4, Vectors: [][]float32{{1, 0, 0, 0}}}, nil
			},
		}
		searcher := NewSearcher(store, emb)
		if hits, err := searcher.Search(ctx, Query{Query: "无词法", Limit: 5}); err != nil || len(hits) != 5 || hits[0].SessionID != "s2" {
			t.Fatalf("warm parallel Search = (%d, %v), want 5 from s2", len(hits), err)
		}

		if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE semantic_chunks SET session_id = 's1' WHERE session_id = 's2'`); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = 's2'`)
			return err
		}); err != nil {
			t.Fatalf("merge parallel session: %v", err)
		}

		after, err := searcher.Search(ctx, Query{Query: "无词法", Limit: 5})
		if err != nil || len(after) != 5 || after[0].SessionID != "s1" {
			t.Fatalf("parallel Search after merge = (%+v, %v), want 5 from s1", after, err)
		}
	})
}

func TestVectorIndexChunkReplacementRowidReuseAndSameSecondEdit(t *testing.T) {
	ctx := t.Context()
	store := seedSearchDB(t)

	emb := stubEmbedder{
		fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
			return provider.EmbeddingResult{Model: "test-emb", Dim: 4, Vectors: [][]float32{{0, 0, 0, 1}}}, nil
		},
	}
	searcher := NewSearcher(store, emb)

	// Warm index (no chunks align with (0,0,0,1)).
	if hits, err := searcher.Search(ctx, Query{Query: "无词法匹配词"}); err != nil || len(hits) != 0 {
		t.Fatalf("initial search = (%+v, %v), want empty", hits, err)
	}

	// 1. Replace last chunk 'c3' with same count (reusing rowid=3 in SQLite!).
	vecNew := pipeline.EncodeFloat32Blob([]float32{0, 0, 0, 1})
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM semantic_chunks WHERE session_id = 's2'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
			VALUES ('c3-replaced', 's2', 0, 40000, 45000, '["[我]"]', '[我]: 重转写后的新切片', 'test-emb', 4, ?, '2026-12-10T10:00:00Z')
		`, vecNew)
		return err
	}); err != nil {
		t.Fatalf("replace last chunk: %v", err)
	}

	hits, err := searcher.Search(ctx, Query{Query: "无词法匹配词"})
	if err != nil {
		t.Fatalf("search after chunk replace: %v", err)
	}
	if len(hits) != 1 || hits[0].StartMs != 40000 {
		t.Fatalf("expected replaced chunk at 40000ms, got %+v", hits)
	}

	// 2. Same-second RFC3339 ('Z') -> RFC3339Nano ('.500000000Z') session title update.
	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE sessions SET title = '同秒更新后的标题', updated_at = '2026-12-10T10:00:00.500000000Z'
		WHERE id = 's2'
	`); err != nil {
		t.Fatalf("same-second title update: %v", err)
	}

	hits2, err := searcher.Search(ctx, Query{Query: "无词法匹配词"})
	if err != nil {
		t.Fatalf("search after same-second title edit: %v", err)
	}
	if len(hits2) != 1 || hits2[0].Title != "同秒更新后的标题" {
		t.Fatalf("expected refreshed title on same-second nano timestamp, got %+v", hits2)
	}

	// 3. In-place UPDATE of semantic_chunks embedding_blob.
	vecOther := pipeline.EncodeFloat32Blob([]float32{0, 1, 0, 0})
	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE semantic_chunks SET embedding_blob = ? WHERE id = 'c3-replaced'
	`, vecOther); err != nil {
		t.Fatalf("in-place update embedding_blob: %v", err)
	}
	hits3, err := searcher.Search(ctx, Query{Query: "无词法匹配词"})
	if err != nil {
		t.Fatalf("search after in-place blob update: %v", err)
	}
	if len(hits3) != 0 {
		t.Fatalf("expected 0 hits after in-place orthogonal embedding update, got %+v", hits3)
	}
}

func TestVectorIndexConcurrentRefreshNoCrossChunkAttribution(t *testing.T) {
	ctx := t.Context()
	store := seedSearchDB(t)

	emb := stubEmbedder{
		fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
			return provider.EmbeddingResult{Model: "test-emb", Dim: 4, Vectors: [][]float32{{0, 0, 1, 0}}}, nil
		},
	}
	searcher := NewSearcher(store, emb)

	// Warm index first.
	if _, err := searcher.Search(ctx, Query{Query: "无词法", Speaker: "李四"}); err != nil {
		t.Fatalf("warm Search: %v", err)
	}

	var stopFlag atomic.Bool
	errCh := make(chan error, 8)
	var wg sync.WaitGroup

	// Writer repeatedly deletes/replaces s2's chunk switching between spk_1 and [我].
	wg.Go(func() {
		vec := pipeline.EncodeFloat32Blob([]float32{0, 0, 1, 0})
		for i := range 40 {
			var (
				id, labels, text string
				startMs          int64
			)
			if i%2 == 0 {
				id = fmt.Sprintf("c3-me-%d", i)
				labels = `["[我]"]`
				text = "[我]: 新版只有本人发言"
				startMs = 2000
			} else {
				id = fmt.Sprintf("c3-lisi-%d", i)
				labels = `["spk_1"]`
				text = "spk_1: 我们在低配云主机上跑纯 Go 余弦相似度扫描非常稳。"
				startMs = 8000
			}
			_ = store.WriteTx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `DELETE FROM semantic_chunks WHERE session_id = 's2'`); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `
					INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
					VALUES (?, 's2', 0, ?, ?, ?, ?, 'test-emb', 4, ?, '2026-12-10T10:00:00Z')
				`, id, startMs, startMs+5000, labels, text, vec)
				return err
			})
		}
		stopFlag.Store(true)
	})

	for range 4 {
		wg.Go(func() {
			for !stopFlag.Load() {
				hits, err := searcher.Search(ctx, Query{Query: "无词法", Speaker: "李四"})
				if err != nil {
					errCh <- err
					return
				}
				for _, h := range hits {
					if strings.Contains(h.Snippet, "新版只有本人发言") {
						errCh <- fmt.Errorf("cross-chunk misattribution: speaker=%s snippet=%q", h.Speaker, h.Snippet)
						return
					}
				}
			}
		})
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestVectorIndexMultiModelAndMultiDimSeparation(t *testing.T) {
	ctx := t.Context()
	store := seedSearchDB(t)

	// Insert a competing embedding model with the SAME dimension (4) and higher cosine to (1,0,0,0).
	vecOther := pipeline.EncodeFloat32Blob([]float32{1, 0, 0, 0})
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
		VALUES ('c-other-model', 's2', 99, 50000, 55000, '["[我]"]', '[我]: 不相容旧模型切片', 'other-emb', 4, ?, '2026-12-10T10:00:00Z')
	`, vecOther); err != nil {
		t.Fatalf("insert other-model chunk: %v", err)
	}

	var (
		wantModel = "test-emb"
		wantVec   = []float32{0.9, 0.4, 0, 0}
	)
	emb := stubEmbedder{
		fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
			return provider.EmbeddingResult{
				Model:   wantModel,
				Dim:     len(wantVec),
				Vectors: [][]float32{wantVec},
			}, nil
		},
	}
	searcher := NewSearcher(store, emb)

	// 1. Model separation: querying test-emb must NEVER return other-emb chunks.
	hits, err := searcher.Search(ctx, Query{Query: "无词法"})
	if err != nil {
		t.Fatalf("search test-emb: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("expected hits for test-emb")
	}
	for _, h := range hits {
		if strings.Contains(h.Snippet, "不相容旧模型切片") {
			t.Fatalf("cross-model contamination: %+v", h)
		}
	}

	// 2. Unmatched dim=2 query must NOT poison subsequent dim=4 queries on the same Searcher!
	wantVec = []float32{1, 0}
	hitsDim2, err := searcher.Search(ctx, Query{Query: "无词法"})
	if err != nil {
		t.Fatalf("search unmatched dim=2: %v", err)
	}
	if len(hitsDim2) != 0 {
		t.Fatalf("expected 0 hits for unmatched dim=2, got %+v", hitsDim2)
	}

	wantVec = []float32{1, 0, 0, 0}
	hitsDim4, err := searcher.Search(ctx, Query{Query: "无词法"})
	if err != nil {
		t.Fatalf("search dim=4 after unmatched dim=2: %v", err)
	}
	if len(hitsDim4) < 2 {
		t.Fatalf("expected >= 2 dim=4 hits after unmatched dim=2, got %+v", hitsDim4)
	}
}

func TestSubnormalFloat32VectorsAndQuantizedShortlistRecall(t *testing.T) {
	ctx := t.Context()

	t.Run("SubnormalFloat32Normalization", func(t *testing.T) {
		subVec := []float32{1e-40, 0, 0, 0}
		norm, ok := normalizeFloat32(subVec)
		if !ok {
			t.Fatal("normalizeFloat32 rejected subnormal finite vector")
		}
		for i, v := range norm {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				t.Fatalf("norm[%d] is non-finite: %v (full=%v)", i, v, norm)
			}
		}
		if math.Abs(float64(norm[0])-1.0) > 1e-6 {
			t.Fatalf("expected unit vector [1,0,0,0], got %v", norm)
		}

		store := seedSearchDB(t)
		emb := stubEmbedder{
			fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
				return provider.EmbeddingResult{Model: "test-emb", Dim: 4, Vectors: [][]float32{subVec}}, nil
			},
		}
		searcher := NewSearcher(store, emb)
		hits, err := searcher.Search(ctx, Query{Query: "无词法"})
		if err != nil {
			t.Fatalf("Search with subnormal query vector: %v", err)
		}
		if len(hits) == 0 || hits[0].StartMs != 5500 {
			t.Fatalf("expected subnormal query [1e-40,0,0,0] to match [1,0,0,0] chunk at 5500ms, got %+v", hits)
		}
	})

	t.Run("QuantizedShortlistPreservesExactTop1AmongDecoys", func(t *testing.T) {
		store, err := db.Open(ctx, filepath.Join(t.TempDir(), "recall.db"))
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })

		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES ('s-rec', 'Recall', 'desktop_macos', 'zoom', '2026-12-12T10:00:00Z', '2026-12-12T11:00:00Z', 3600000, 'done', '2026-12-12T11:00:00Z', '2026-12-12T11:00:00Z')
		`); err != nil {
			t.Fatalf("seed session: %v", err)
		}

		// Craft query and 100 near-identical decoy vectors (~0.996 cosine) plus 1 exact 1.0 vector.
		queryVec := []float32{0.80, 0.59, 0.10, 0.02}
		decoyVec := []float32{0.85, 0.52, 0.08, 0.00}
		decoyBlob := pipeline.EncodeFloat32Blob(decoyVec)
		exactBlob := pipeline.EncodeFloat32Blob(queryVec)

		if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
			for i := range 100 {
				startMs := int64(i * 1000)
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
					VALUES (?, 's-rec', ?, ?, ?, '["[我]"]', 'decoy', 'test-emb', 4, ?, '2026-12-12T11:00:00Z')
				`, fmt.Sprintf("decoy-%03d", i), i, startMs, startMs+500, decoyBlob); err != nil {
					return err
				}
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
				VALUES ('exact-best', 's-rec', 200, 200000, 200500, '["[我]"]', 'exact match', 'test-emb', 4, ?, '2026-12-12T11:00:00Z')
			`, exactBlob)
			return err
		}); err != nil {
			t.Fatalf("seed recall chunks: %v", err)
		}

		emb := stubEmbedder{
			fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
				return provider.EmbeddingResult{Model: "test-emb", Dim: 4, Vectors: [][]float32{queryVec}}, nil
			},
		}
		searcher := NewSearcher(store, emb)
		hits, err := searcher.Search(ctx, Query{Query: "无词法", Limit: 1})
		if err != nil {
			t.Fatalf("Search limit=1: %v", err)
		}
		if len(hits) != 1 || hits[0].StartMs != 200000 {
			t.Fatalf("expected exact best at 200000ms with Limit=1, got %+v", hits)
		}
	})
}

func TestTouchingAdjacentBoundariesNotDroppedOrFalselyFused(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "adj.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	w := store.Writer()
	if _, err := w.ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-adj', '相邻边界测试', 'desktop_macos', 'feishu', '2026-12-12T10:00:00Z', '2026-12-12T10:30:00Z', 1800000, 'done', '2026-12-12T10:30:00Z', '2026-12-12T10:30:00Z')
	`); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := w.ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES ('s-adj', 0, '[我]', 'left', 0, 5000, '开场寒暄测试连接正常', 0.98, '2026-12-12T10:30:00Z')
	`); err != nil {
		t.Fatalf("seed segment: %v", err)
	}

	v1 := pipeline.EncodeFloat32Blob([]float32{1, 0, 0, 0})
	v2 := pipeline.EncodeFloat32Blob([]float32{0.95, 0.31, 0, 0})
	if _, err := w.ExecContext(ctx, `
		INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
		VALUES
			('adj-1', 's-adj', 0, 5000, 15000, '["spk_1"]', 'spk_1: 上半段讨论硬件BOM成本拆解', 'test-emb', 4, ?, '2026-12-12T10:30:00Z'),
			('adj-2', 's-adj', 1, 15000, 30000, '["spk_1"]', 'spk_1: 下半段讨论云服务年度预算上限', 'test-emb', 4, ?, '2026-12-12T10:30:00Z')
	`, v1, v2); err != nil {
		t.Fatalf("seed adjacent chunks: %v", err)
	}

	emb := stubEmbedder{
		fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
			return provider.EmbeddingResult{Model: "test-emb", Dim: 4, Vectors: [][]float32{{1, 0, 0, 0}}}, nil
		},
	}
	searcher := NewSearcher(store, emb)

	// 1. Both adjacent semantic chunks [5000,15000] and [15000,30000] must be kept.
	semOnly, err := searcher.Search(ctx, Query{Query: "无词法命中"})
	if err != nil {
		t.Fatalf("semantic-only Search: %v", err)
	}
	if len(semOnly) != 2 {
		t.Fatalf("expected 2 adjacent semantic hits, got %d: %+v", len(semOnly), semOnly)
	}

	// 2. Touching FTS [0,5000] and semantic [5000,15000] must NOT be falsely fused into hybrid.
	both, err := searcher.Search(ctx, Query{Query: "连接正常"})
	if err != nil {
		t.Fatalf("hybrid boundary Search: %v", err)
	}
	if len(both) != 3 {
		t.Fatalf("expected 3 distinct hits (1 fts + 2 semantic), got %d: %+v", len(both), both)
	}
	for _, h := range both {
		if h.MatchType == "hybrid" {
			t.Fatalf("touching boundary 5000ms was falsely fused into hybrid: %+v", h)
		}
	}
}

func TestSpeakerFilterSelfAliasAndMultiSpeakerChunkNarrowing(t *testing.T) {
	ctx := t.Context()
	store := seedSearchDB(t)

	// Rename remote spk_1 in s2 to display_name="我" (is_self=0).
	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE session_speakers SET display_name = '我' WHERE session_id = 's2' AND speaker_label = 'spk_1'
	`); err != nil {
		t.Fatalf("rename remote speaker to 我: %v", err)
	}

	// Insert a multi-speaker chunk in s1 spanning both [我] (1000..5000) and spk_1/张三 (6000..12000).
	vecMulti := pipeline.EncodeFloat32Blob([]float32{0, 0, 0, 1})
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
		VALUES (
			'c-multi', 's1', 5, 1000, 12000, '["[我]","spk_1"]',
			'[我]: 今天我们重点讨论年度采购报价方案，先确认硬件成本。' || char(10) || 'spk_1: 收到，我这边把最终报价压缩到了十二万以内，支持分期付款。',
			'test-emb', 4, ?, '2026-12-01T11:00:00Z'
		)
	`, vecMulti); err != nil {
		t.Fatalf("insert multi-speaker chunk: %v", err)
	}

	// 1. Filtering by "[我]" or "我" must NEVER match remote spk_1 renamed "我" (lexical or semantic).
	embS2 := stubEmbedder{
		fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
			return provider.EmbeddingResult{Model: "test-emb", Dim: 4, Vectors: [][]float32{{0, 0, 1, 0}}}, nil
		},
	}
	searcherS2 := NewSearcher(store, embS2)
	for _, selfFilter := range []string{"[我]", "我"} {
		hits, err := searcherS2.Search(ctx, Query{Query: "余弦相似度", Speaker: selfFilter})
		if err != nil {
			t.Fatalf("Search Speaker=%q: %v", selfFilter, err)
		}
		for _, h := range hits {
			if h.SpeakerLabel == "spk_1" {
				t.Fatalf("Speaker=%q wrongly matched remote spk_1 renamed 我: %+v", selfFilter, h)
			}
		}
	}

	// 2. Filtering multi-speaker chunk by Speaker="张三" must narrow StartMs/EndMs and Snippet to 张三 only.
	embMulti := stubEmbedder{
		fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
			return provider.EmbeddingResult{Model: "test-emb", Dim: 4, Vectors: [][]float32{{0, 0, 0, 1}}}, nil
		},
	}
	searcherMulti := NewSearcher(store, embMulti)
	hits, err := searcherMulti.Search(ctx, Query{Query: "无词法命中", Speaker: "张三"})
	if err != nil {
		t.Fatalf("Search multi-speaker Speaker=张三: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("expected 1 narrowed hit for 张三, got %+v", hits)
	}
	h := hits[0]
	if h.StartMs != 6000 || h.EndMs != 12000 || h.Speaker != "张三" || h.SpeakerLabel != "spk_1" {
		t.Fatalf("expected narrowed range 6000..12000 for 张三, got %+v", h)
	}
	if strings.Contains(h.Snippet, "硬件成本") || !strings.Contains(h.Snippet, "十二万以内") {
		t.Fatalf("expected snippet scoped only to 张三, got %q", h.Snippet)
	}
}
