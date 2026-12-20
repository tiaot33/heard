package search

import (
	"context"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/pipeline"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

type stubEmbedder struct {
	fn func(ctx context.Context, texts []string) (provider.EmbeddingResult, error)
}

func (s stubEmbedder) Embed(ctx context.Context, texts []string) (provider.EmbeddingResult, error) {
	return s.fn(ctx, texts)
}

func seedSearchDB(t *testing.T) *db.Store {
	t.Helper()
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	w := store.Writer()
	if _, err := w.ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES
			('s1', 'Q4 报价评审会', 'desktop_macos', 'tencent_meeting', '2026-12-01T10:00:00Z', '2026-12-01T11:00:00Z', 3600000, 'done', '2026-12-01T11:00:00Z', '2026-12-01T11:00:00Z'),
			('s2', '产品路线图对齐', 'desktop_windows', 'feishu', '2026-12-10T09:00:00Z', '2026-12-10T10:00:00Z', 3600000, 'done', '2026-12-10T10:00:00Z', '2026-12-10T10:00:00Z')
	`); err != nil {
		t.Fatalf("insert sessions: %v", err)
	}

	if _, err := w.ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES
			('s1', '[我]', '我', 1800000, 10, 0.5, '2026-12-01T11:00:00Z'),
			('s1', 'spk_1', '张三', 1800000, 10, 0.5, '2026-12-01T11:00:00Z'),
			('s2', '[我]', '我', 1200000, 5, 0.4, '2026-12-10T10:00:00Z'),
			('s2', 'spk_1', '李四', 1800000, 8, 0.6, '2026-12-10T10:00:00Z')
	`); err != nil {
		t.Fatalf("insert session_speakers: %v", err)
	}

	if _, err := w.ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES
			('s1', 0, '[我]', 'left', 1000, 5000, '今天我们重点讨论年度采购报价方案，先确认硬件成本。', 0.95, '2026-12-01T11:00:00Z'),
			('s1', 1, 'spk_1', 'right', 6000, 12000, '收到，我这边把最终报价压缩到了十二万以内，支持分期付款。', 0.94, '2026-12-01T11:00:00Z'),
			('s1', 2, 'spk_1', 'right', 13000, 18000, '特殊字符测试：foo "bar" OR NOT:baz-qux* (ok) 100%_check。', 0.92, '2026-12-01T11:00:00Z'),
			('s2', 0, '[我]', 'left', 2000, 7000, 'OK 下周上线单文件 SQLite 语义记忆检索模块。', 0.96, '2026-12-10T10:00:00Z'),
			('s2', 1, 'spk_1', 'right', 8000, 15000, '我们在低配云主机上跑纯 Go 余弦相似度扫描非常稳。', 0.95, '2026-12-10T10:00:00Z')
	`); err != nil {
		t.Fatalf("insert transcript_segments: %v", err)
	}

	vecPricing := pipeline.EncodeFloat32Blob([]float32{1, 0, 0, 0})
	vecBudget := pipeline.EncodeFloat32Blob([]float32{0.9, 0.4, 0, 0})
	vecTech := pipeline.EncodeFloat32Blob([]float32{0, 0, 1, 0})

	if _, err := w.ExecContext(ctx, `
		INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
		VALUES
			('c1', 's1', 0, 5500, 12500, '["spk_1"]', 'spk_1: 收到，我这边把最终报价压缩到了十二万以内，支持分期付款。', 'test-emb', 4, ?, '2026-12-01T11:00:00Z'),
			('c2', 's1', 1, 20000, 26000, '["[我]","spk_1"]', '[我]: 合同商务条款和预算上限下周敲定。', 'test-emb', 4, ?, '2026-12-01T11:00:00Z'),
			('c3', 's2', 0, 2000, 15000, '["[我]","spk_1"]', 'spk_1: 我们在低配云主机上跑纯 Go 余弦相似度扫描非常稳。', 'test-emb', 4, ?, '2026-12-10T10:00:00Z')
	`, vecPricing, vecBudget, vecTech); err != nil {
		t.Fatalf("insert semantic_chunks: %v", err)
	}

	return store
}

func TestSearchFTS5AndShortQueryLikeFallback(t *testing.T) {
	ctx := t.Context()
	store := seedSearchDB(t)
	searcher := NewSearcher(store, nil)

	hits, err := searcher.Search(ctx, Query{Query: "报价方案"})
	if err != nil {
		t.Fatalf("Search 报价方案: %v", err)
	}
	if len(hits) != 1 || hits[0].SessionID != "s1" || hits[0].MatchType != "fts" || hits[0].Speaker != "我" || hits[0].SpeakerLabel != "[我]" {
		t.Fatalf("unexpected FTS5 hits: %+v", hits)
	}

	hits2, err := searcher.Search(ctx, Query{Query: "报价"})
	if err != nil {
		t.Fatalf("Search 报价: %v", err)
	}
	if len(hits2) != 2 {
		t.Fatalf("expected 2 LIKE hits for 报价, got %d: %+v", len(hits2), hits2)
	}

	hitsOK, err := searcher.Search(ctx, Query{Query: "OK"})
	if err != nil {
		t.Fatalf("Search OK: %v", err)
	}
	if len(hitsOK) != 2 || hitsOK[0].SessionID != "s2" {
		t.Fatalf("expected 2 LIKE hits for OK with s2 first, got %+v", hitsOK)
	}

	for _, tricky := range []string{
		`foo "bar" OR NOT:baz-qux*`,
		`100%_check`,
		`"unterminated`,
		`a-b:c (d) ^e +f`,
		`OR NOT AND NEAR`,
	} {
		if _, err := searcher.Search(ctx, Query{Query: tricky}); err != nil {
			t.Fatalf("tricky query %q returned error: %v", tricky, err)
		}
	}

	wildHits, err := searcher.Search(ctx, Query{Query: `100%_check`})
	if err != nil {
		t.Fatalf("wildcard search: %v", err)
	}
	if len(wildHits) != 1 || wildHits[0].StartMs != 13000 {
		t.Fatalf("expected 1 match for 100%%_check, got %+v", wildHits)
	}
}

func TestHybridFusionAndSQLPreFilters(t *testing.T) {
	ctx := t.Context()
	store := seedSearchDB(t)

	emb := stubEmbedder{
		fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
			return provider.EmbeddingResult{
				Model:   "test-emb",
				Dim:     4,
				Vectors: [][]float32{{1, 0, 0, 0}},
			}, nil
		},
	}
	searcher := NewSearcher(store, emb)

	hits, err := searcher.Search(ctx, Query{Query: "分期付款"})
	if err != nil {
		t.Fatalf("hybrid Search: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("expected 2 fused hits, got %d: %+v", len(hits), hits)
	}
	if hits[0].MatchType != "hybrid" || hits[0].Speaker != "张三" || hits[0].SpeakerLabel != "spk_1" {
		t.Fatalf("expected rank-1 hybrid hit by 张三, got %+v", hits[0])
	}
	if hits[1].MatchType != "semantic" || hits[1].StartMs != 20000 {
		t.Fatalf("expected rank-2 semantic hit c2, got %+v", hits[1])
	}
	if hits[0].Score <= hits[1].Score {
		t.Fatalf("expected hybrid score (%f) > semantic-only score (%f)", hits[0].Score, hits[1].Score)
	}

	byName, err := searcher.Search(ctx, Query{Query: "报价", Speaker: "张三"})
	if err != nil {
		t.Fatalf("speaker display_name filter: %v", err)
	}
	if len(byName) == 0 {
		t.Fatalf("expected hits for speaker 张三")
	}
	for _, h := range byName {
		if h.Speaker != "张三" && h.SpeakerLabel != "spk_1" {
			t.Fatalf("unexpected speaker in filtered hit: %+v", h)
		}
	}

	for _, selfQuery := range []string{"我", "[我]"} {
		selfHits, err := searcher.Search(ctx, Query{Query: "报价", Speaker: selfQuery})
		if err != nil {
			t.Fatalf("self speaker filter %q: %v", selfQuery, err)
		}
		if len(selfHits) == 0 {
			t.Fatalf("expected hits for self speaker %q", selfQuery)
		}
		for _, h := range selfHits {
			if h.SpeakerLabel != "[我]" {
				t.Fatalf("expected [我] for self query %q, got %+v", selfQuery, h)
			}
		}
	}

	techEmb := stubEmbedder{
		fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
			return provider.EmbeddingResult{
				Model:   "test-emb",
				Dim:     4,
				Vectors: [][]float32{{0, 0, 1, 0}},
			}, nil
		},
	}
	searcher2 := NewSearcher(store, techEmb)
	filtered, err := searcher2.Search(ctx, Query{
		Query:      "余弦相似度",
		From:       "2026-12-05T00:00:00Z",
		To:         "2026-12-15T00:00:00Z",
		SourceType: "desktop_windows",
		SourceApp:  "feishu",
		Speaker:    "李四",
	})
	if err != nil {
		t.Fatalf("combined filter search: %v", err)
	}
	if len(filtered) != 1 || filtered[0].SessionID != "s2" || filtered[0].MatchType != "hybrid" {
		t.Fatalf("unexpected combined filter result: %+v", filtered)
	}
}

func TestCosineSimilarityNormalizedBlob(t *testing.T) {
	qNorm, ok := normalizeFloat32([]float32{3, 4, 0, 0})
	if !ok {
		t.Fatal("normalizeFloat32 failed")
	}
	blob := pipeline.EncodeFloat32Blob([]float32{6, 8, 0, 0})
	sim, ok := CosineSimilarityNormalizedBlob(qNorm, blob)
	if !ok || math.Abs(sim-1.0) > 1e-6 {
		t.Fatalf("CosineSimilarityNormalizedBlob = (%v, %v), want (~1.0, true)", sim, ok)
	}
}

func TestVectorIndexRefreshesOnSpeakerRenameAndNewChunks(t *testing.T) {
	ctx := t.Context()
	store := seedSearchDB(t)
	emb := stubEmbedder{
		fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
			return provider.EmbeddingResult{
				Model:   "test-emb",
				Dim:     4,
				Vectors: [][]float32{{0, 1, 0, 0}},
			}, nil
		},
	}
	searcher := NewSearcher(store, emb)

	if _, err := searcher.Search(ctx, Query{Query: "测试语义"}); err != nil {
		t.Fatalf("initial search: %v", err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE session_speakers SET display_name = '王五', updated_at = '2026-12-12T12:00:00Z'
		WHERE session_id = 's1' AND speaker_label = 'spk_1'
	`); err != nil {
		t.Fatalf("rename speaker: %v", err)
	}
	blob := pipeline.EncodeFloat32Blob([]float32{0, 1, 0, 0})
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
		VALUES ('c4', 's1', 2, 30000, 35000, '["spk_1"]', '王五补充的新议题', 'test-emb', 4, ?, '2026-12-12T12:00:00Z')
	`, blob); err != nil {
		t.Fatalf("insert new chunk: %v", err)
	}

	hits, err := searcher.Search(ctx, Query{Query: "完全不匹配的词组", Speaker: "王五"})
	if err != nil {
		t.Fatalf("post-update search: %v", err)
	}
	if len(hits) == 0 || hits[0].Speaker != "王五" || hits[0].StartMs != 30000 {
		t.Fatalf("expected refreshed semantic hit for 王五 at 30000ms, got %+v", hits)
	}
}

func TestConcurrentVectorSearchRace(t *testing.T) {
	ctx := t.Context()
	store := seedSearchDB(t)

	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
		VALUES (?, 's1', ?, ?, ?, '["spk_1"]', '并行扫描测试切片', 'test-emb', 4, ?, '2026-12-01T11:00:00Z')
	`)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("prepare: %v", err)
	}
	blob := pipeline.EncodeFloat32Blob([]float32{0.5, 0.5, 0.5, 0.5})
	for i := range 4200 {
		if _, err := stmt.ExecContext(ctx, "race-c-"+string(rune('a'+i%26))+string(rune('0'+i/26)), i+10, int64(i*1000), int64(i*1000+500), blob); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatalf("insert race chunk %d: %v", i, err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	emb := stubEmbedder{
		fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
			return provider.EmbeddingResult{Model: "test-emb", Dim: 4, Vectors: [][]float32{{1, 0, 0, 0}}}, nil
		},
	}
	searcher := NewSearcher(store, emb)

	errCh := make(chan error, 4)
	for range 4 {
		go func() {
			_, sErr := searcher.Search(ctx, Query{Query: "报价", Limit: 5})
			errCh <- sErr
		}()
	}
	for range 4 {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent search failed: %v", err)
		}
	}
}

func TestLexicalSearchUsesEffectiveCorrectedText(t *testing.T) {
	ctx := t.Context()
	store := seedSearchDB(t)

	rawText := "今天评估飞数妙计与太瑞客户端。"
	correctedText := "今天评估飞书妙记与Tauri客户端。"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES ('s1', 99, '[我]', 'left', 90000, 95000, ?, 0.95, '2026-12-01T10:30:00Z')
	`, rawText); err != nil {
		t.Fatalf("insert raw segment: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE transcript_segments SET corrected_text = ? WHERE session_id = 's1' AND seq = 99
	`, correctedText); err != nil {
		t.Fatalf("update corrected_text: %v", err)
	}

	searcher := NewSearcher(store, nil)

	for _, q := range []string{"飞书妙记", "Tauri", "飞书"} {
		hits, err := searcher.Search(ctx, Query{Query: q, Limit: 5})
		if err != nil {
			t.Fatalf("Search(%q): %v", q, err)
		}
		if len(hits) != 1 {
			t.Fatalf("Search(%q) returned %d hits, want 1: %+v", q, len(hits), hits)
		}
		if hits[0].Snippet != correctedText {
			t.Fatalf("Search(%q) snippet = %q, want %q", q, hits[0].Snippet, correctedText)
		}
	}

	staleHits, err := searcher.Search(ctx, Query{Query: "飞数妙计", Limit: 5})
	if err != nil {
		t.Fatalf("Search(stale): %v", err)
	}
	if len(staleHits) != 0 {
		t.Fatalf("expected 0 hits for replaced raw typo, got %+v", staleHits)
	}

	var storedRaw string
	if err := store.Reader().QueryRowContext(ctx, `SELECT text FROM transcript_segments WHERE session_id = 's1' AND seq = 99`).Scan(&storedRaw); err != nil {
		t.Fatalf("select raw text: %v", err)
	}
	if storedRaw != rawText || !strings.Contains(storedRaw, "飞数妙计") {
		t.Fatalf("raw text column mutated: got %q, want %q", storedRaw, rawText)
	}
}

func TestSingleSpeakerSemanticHitPopulatesSegmentSeq(t *testing.T) {
	ctx := t.Context()
	store := seedSearchDB(t)

	const ts = "2026-12-03T10:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-sem-seq', '双轨纯语义序号测试', 'desktop_macos', 'feishu', ?, ?, 60000, 'done', ?, ?)
	`, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES
			('s-sem-seq', 0, '[我]', 'left', 5000, 9000, '左声道开场白内容。', 0.99, ?),
			('s-sem-seq', 1, 'spk_1', 'right', 5000, 11000, '右声道远端关键结论内容。', 0.98, ?)
	`, ts, ts); err != nil {
		t.Fatalf("seed segments: %v", err)
	}
	vecBlob := pipeline.EncodeFloat32Blob([]float32{0, 0, 0, 1})
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
		VALUES ('chk-sem-seq', 's-sem-seq', 0, 5000, 11000, '["spk_1"]', '右声道远端关键结论内容。', 'test-emb', 4, ?, ?)
	`, vecBlob, ts); err != nil {
		t.Fatalf("seed semantic chunk: %v", err)
	}

	searcher := NewSearcher(store, stubEmbedder{
		fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
			return provider.EmbeddingResult{
				Model:   "test-emb",
				Dim:     4,
				Vectors: [][]float32{{0, 0, 0, 1}},
			}, nil
		},
	})
	// Query has no lexical match so the result is a pure single-speaker semantic hit.
	hits, err := searcher.Search(ctx, Query{Query: "semantic-only-probe", SourceApp: "feishu", Limit: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("expected 1 semantic hit, got %+v", hits)
	}
	hit := hits[0]
	if hit.MatchType != "semantic" || hit.SessionID != "s-sem-seq" || hit.SpeakerLabel != "spk_1" {
		t.Fatalf("unexpected hit metadata: %+v", hit)
	}
	if hit.SegmentSeq == nil || *hit.SegmentSeq != 1 {
		t.Fatalf("expected SegmentSeq=1 for spk_1 dual-track semantic hit, got %v", hit.SegmentSeq)
	}
}

func TestSearchSessionsFTSMetadataAndHiddenCountsExclusivity(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "search_sessions_fts.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	const ts = "2026-12-16T08:00:00Z"
	seed := []struct {
		id, title, kind, dupOf, summary, conclusions, transcript string
	}{
		{
			id:          "s-visible",
			title:       "年度供应链峰会",
			kind:        db.SessionKindMeeting,
			dupOf:       "",
			summary:     "本次会议重点对齐晶圆代工备货策略与弹性排产。",
			conclusions: `["确定第三季度优先保障主控芯片产能","启动备用封装厂评审"]`,
			transcript:  "大家好，今天按议程先过一下交付时间表。",
		},
		{
			id:          "s-noise",
			title:       "播客：晶圆代工行业观察",
			kind:        db.SessionKindMediaOrNoise,
			dupOf:       "",
			summary:     "外部播客讨论晶圆代工备货策略与行业周期。",
			conclusions: `["确定第三季度优先保障主控芯片产能"]`,
			transcript:  "欢迎收听今天的科技播客节目。",
		},
		{
			id:          "s-dup",
			title:       "录音豆副本：年度供应链峰会",
			kind:        db.SessionKindMeeting,
			dupOf:       "s-visible",
			summary:     "副本摘要包含晶圆代工备货策略。",
			conclusions: `["确定第三季度优先保障主控芯片产能"]`,
			transcript:  "大家好，今天按议程先过一下交付时间表。",
		},
		{
			id:          "s-noise-dup",
			title:       "噪声兼副本",
			kind:        db.SessionKindMediaOrNoise,
			dupOf:       "s-visible",
			summary:     "这条同时是噪声且被标记为副本，包含晶圆代工备货策略。",
			conclusions: `[]`,
			transcript:  "杂音片段。",
		},
	}

	for _, r := range seed {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, duplicate_of_session_id, source_type, source_app, started_at, ended_at, duration_ms, status, summary, key_conclusions_json, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'desktop_macos', 'feishu', ?, ?, 600000, 'done', ?, ?, ?, ?)
		`, r.id, r.title, r.kind, r.dupOf, ts, ts, r.summary, r.conclusions, ts, ts); err != nil {
			t.Fatalf("seed session %s: %v", r.id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES (?, 0, 'spk_1', 'right', 1000, 5000, ?, 0.95, ?)
		`, r.id, r.transcript, ts); err != nil {
			t.Fatalf("seed segment %s: %v", r.id, err)
		}
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES ('s-visible', 'spk_1', '赵六', 5000, 1, 1.0, ?)
	`, ts); err != nil {
		t.Fatalf("seed speaker: %v", err)
	}

	searcher := NewSearcher(store, nil)

	// 1. Title-only keyword (>= 3 runes FTS5)
	resTitle, err := searcher.SearchWithCounts(ctx, Query{Query: "供应链峰会", Limit: 10})
	if err != nil {
		t.Fatalf("SearchWithCounts title: %v", err)
	}
	if len(resTitle.Hits) != 1 || resTitle.Hits[0].SessionID != "s-visible" || resTitle.Hits[0].SegmentSeq != nil {
		t.Fatalf("title search hits = %+v, want only s-visible metadata hit", resTitle.Hits)
	}
	if resTitle.HiddenDuplicateCount != 1 || resTitle.HiddenNoiseCount != 0 {
		t.Fatalf("title search hidden counts = (noise=%d dup=%d), want (0, 1)", resTitle.HiddenNoiseCount, resTitle.HiddenDuplicateCount)
	}

	// 2. Summary-only keyword with noise + duplicate + noise-and-duplicate exclusivity
	resSummary, err := searcher.SearchWithCounts(ctx, Query{Query: "晶圆代工备货策略", Limit: 10})
	if err != nil {
		t.Fatalf("SearchWithCounts summary: %v", err)
	}
	if len(resSummary.Hits) != 1 || resSummary.Hits[0].SessionID != "s-visible" || !strings.Contains(resSummary.Hits[0].Snippet, "晶圆代工备货策略") {
		t.Fatalf("summary search hits = %+v", resSummary.Hits)
	}
	// s-noise and s-noise-dup are both counted in hidden_noise_count (2), while s-dup is counted in hidden_duplicate_count (1) — strictly disjoint!
	if resSummary.HiddenNoiseCount != 2 || resSummary.HiddenDuplicateCount != 1 {
		t.Fatalf("summary search hidden counts = (noise=%d dup=%d), want (2, 1)", resSummary.HiddenNoiseCount, resSummary.HiddenDuplicateCount)
	}

	// 3. Key conclusions-only keyword
	resKC, err := searcher.SearchWithCounts(ctx, Query{Query: "备用封装厂评审", Limit: 10})
	if err != nil {
		t.Fatalf("SearchWithCounts key_conclusions: %v", err)
	}
	if len(resKC.Hits) != 1 || resKC.Hits[0].SessionID != "s-visible" || !strings.Contains(resKC.Hits[0].Snippet, "备用封装厂评审") {
		t.Fatalf("key_conclusions search hits = %+v", resKC.Hits)
	}

	// 4. Short (< 3 runes) metadata-only keyword via LIKE fallback
	resShort, err := searcher.SearchWithCounts(ctx, Query{Query: "晶圆", Limit: 10})
	if err != nil {
		t.Fatalf("SearchWithCounts short: %v", err)
	}
	if len(resShort.Hits) != 1 || resShort.Hits[0].SessionID != "s-visible" || resShort.HiddenNoiseCount != 2 || resShort.HiddenDuplicateCount != 1 {
		t.Fatalf("short metadata search = %+v", resShort)
	}

	// 5. Speaker filter applies to metadata-only hits
	resSpkMatch, err := searcher.SearchWithCounts(ctx, Query{Query: "备用封装厂评审", Speaker: "赵六", Limit: 10})
	if err != nil || len(resSpkMatch.Hits) != 1 || resSpkMatch.Hits[0].SessionID != "s-visible" {
		t.Fatalf("speaker-filtered metadata search = (%+v, %v), want s-visible", resSpkMatch, err)
	}
	resSpkMiss, err := searcher.SearchWithCounts(ctx, Query{Query: "备用封装厂评审", Speaker: "不存在的人", Limit: 10})
	if err != nil || len(resSpkMiss.Hits) != 0 {
		t.Fatalf("non-matching speaker metadata search = (%+v, %v), want 0 hits", resSpkMiss, err)
	}

	// 6. IncludeNoise + IncludeDuplicates reveals all 4 sessions and zeros hidden counts
	resAll, err := searcher.SearchWithCounts(ctx, Query{Query: "晶圆代工备货策略", IncludeNoise: true, IncludeDuplicates: true, Limit: 10})
	if err != nil {
		t.Fatalf("SearchWithCounts include all: %v", err)
	}
	if len(resAll.Hits) != 4 || resAll.HiddenNoiseCount != 0 || resAll.HiddenDuplicateCount != 0 {
		t.Fatalf("include all = (hits=%d noise=%d dup=%d), want (4, 0, 0)", len(resAll.Hits), resAll.HiddenNoiseCount, resAll.HiddenDuplicateCount)
	}
}

func TestHybridFusionMetadataHitPreservesTopSemanticLocationAndStartMsZeroChunk(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "search_meta_hybrid.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	const ts = "2026-12-16T09:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, source_app, started_at, ended_at, duration_ms, status, summary, key_conclusions_json, created_at, updated_at)
		VALUES ('s-hyb', '存储演进复盘', 'meeting', 'desktop_macos', 'feishu', ?, ?, 600000, 'done', '摘要仅出现：弹性分层缓存策略', '[]', ?, ?);
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES
			('s-hyb', 'spk_1', 'Alice', 30000, 1, 0.5, ?),
			('s-hyb', 'spk_2', 'Bob', 30000, 1, 0.5, ?);
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES
			('s-hyb', 0, 'spk_2', 'right', 0, 30000, '开场先同步一下旧系统的读写瓶颈。', 0.95, ?),
			('s-hyb', 18, 'spk_1', 'right', 120000, 150000, '核心方案是把冷热数据按访问频率切分到不同介质。', 0.96, ?);
	`, ts, ts, ts, ts, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed session/segments: %v", err)
	}

	topVec := pipeline.EncodeFloat32Blob([]float32{1, 0, 0, 0})
	overlapVec := pipeline.EncodeFloat32Blob([]float32{0.95, 0.31, 0, 0})
	zeroStartVec := pipeline.EncodeFloat32Blob([]float32{0.8, 0.6, 0, 0})
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
		VALUES
			('ch-zero', 's-hyb', 0, 0, 30000, '["spk_2"]', '开场先同步一下旧系统的读写瓶颈。', 'test-emb', 4, ?, ?),
			('ch-top', 's-hyb', 1, 120000, 150000, '["spk_1"]', '核心方案是把冷热数据按访问频率切分到不同介质。', 'test-emb', 4, ?, ?),
			('ch-overlap', 's-hyb', 2, 130000, 160000, '["spk_1"]', '重叠片段补充冷热切分细节。', 'test-emb', 4, ?, ?)
	`, zeroStartVec, ts, topVec, ts, overlapVec, ts); err != nil {
		t.Fatalf("seed chunks: %v", err)
	}

	searcher := NewSearcher(store, stubEmbedder{
		fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
			return provider.EmbeddingResult{Model: "test-emb", Dim: 4, Vectors: [][]float32{{1, 0, 0, 0}}}, nil
		},
	})

	hits, err := searcher.Search(ctx, Query{Query: "弹性分层缓存策略", Limit: 10})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("expected 2 hits (hybrid top + non-overlapping StartMs==0 semantic), got %d: %+v", len(hits), hits)
	}
	top := hits[0]
	if top.MatchType != "hybrid" || top.StartMs != 120000 || top.EndMs != 150000 || top.SegmentSeq == nil || *top.SegmentSeq != 18 || top.Speaker != "Alice" || top.SpeakerLabel != "spk_1" {
		t.Fatalf("top hybrid hit did not preserve #1 semantic location/speaker: %+v", top)
	}
	if !strings.Contains(top.Snippet, "弹性分层缓存策略") {
		t.Fatalf("top hybrid hit lost metadata snippet: %+v", top)
	}
	second := hits[1]
	if second.MatchType != "semantic" || second.StartMs != 0 || second.EndMs != 30000 || second.SegmentSeq == nil || *second.SegmentSeq != 0 || second.Speaker != "Bob" {
		t.Fatalf("StartMs==0 second semantic chunk was dropped or corrupted: %+v", second)
	}
}

func TestSearchLexicalLimitBoundAndNoStarvationByChattySession(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "search_no_starve.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	const ts = "2026-12-16T10:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, summary, created_at, updated_at)
		VALUES
			('s-chatty', '普通例会', 'meeting', 'desktop_macos', ?, ?, 3600000, 'done', '日常沟通', ?, ?),
			('s-title', '年度预算核对专场', 'meeting', 'desktop_macos', ?, ?, 1800000, 'done', '敲定明年部门支出', ?, ?),
			('s-summary', '高管闭门会', 'meeting', 'desktop_macos', ?, ?, 1800000, 'done', '重点完成年度预算核对与资源重配', ?, ?)
	`, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}
	for i := range 35 {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES ('s-chatty', ?, 'spk_1', 'right', ?, ?, ?, 0.95, ?)
		`, i, int64(i*2000), int64(i*2000+1500), "第"+string(rune('A'+i%26))+"轮继续年度预算核对细节", ts); err != nil {
			t.Fatalf("seed chatty seg %d: %v", i, err)
		}
	}

	searcher := NewSearcher(store, nil)

	// 1. Direct searchLexical must strictly honor limit (never limit+1).
	lexHits, err := searcher.searchLexical(ctx, store.Reader(), "年度预算核对", compiledFilter{}, 30)
	if err != nil {
		t.Fatalf("searchLexical: %v", err)
	}
	if len(lexHits) != 30 {
		t.Fatalf("searchLexical returned %d hits, want exactly 30 (must never exceed limit)", len(lexHits))
	}

	// 2. Top-10 Search results must not let s-chatty starve s-title or s-summary.
	hits, err := searcher.Search(ctx, Query{Query: "年度预算核对", Limit: 10})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 10 {
		t.Fatalf("Search returned %d hits, want 10", len(hits))
	}
	if hits[0].SessionID != "s-chatty" {
		t.Fatalf("expected exact transcript hit s-chatty at rank 1, got %+v", hits[0])
	}
	foundTitle, foundSummary := false, false
	for _, h := range hits {
		if h.SessionID == "s-title" {
			foundTitle = true
		}
		if h.SessionID == "s-summary" {
			foundSummary = true
		}
	}
	if !foundTitle || !foundSummary {
		t.Fatalf("chatty session starved metadata hits in top 10 (foundTitle=%v foundSummary=%v): %+v", foundTitle, foundSummary, hits)
	}
}
