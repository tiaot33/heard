package search

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/pipeline"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

type fixedUnitEmbedder struct{}

func (fixedUnitEmbedder) Embed(_ context.Context, texts []string) (provider.EmbeddingResult, error) {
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

	searcher := NewSearcher(store, fixedUnitEmbedder{})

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

	// Unfolding in DB must bump meta_version and refresh vector index snapshot immediately.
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
