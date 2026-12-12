package search

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

func readProcessRSSMB(t *testing.T) float64 {
	t.Helper()
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		t.Fatalf("read process RSS: %v", err)
	}
	kb, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		t.Fatalf("parse process RSS %q: %v", string(out), err)
	}
	return float64(kb) / 1024.0
}

func TestPerf50kVectorsCosineSearch(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 50k vector perf test in short mode")
	}
	if raceDetectorEnabled {
		t.Skip("skipping strict latency/RSS perf gate under -race (TSAN adds ~30x CPU and ~200MB shadow RAM); run without -race to verify perf gate")
	}

	const (
		totalChunks   = 50_000
		dim           = 512
		totalSessions = 200
		numQueries    = 25
	)

	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "perf-50k.db")
	store, err := db.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Seed 200 sessions and 50,000 512-dim float32 semantic chunks in SQLite.
	rng := rand.New(rand.NewPCG(42, 99))
	blobBuf := make([]byte, dim*4)
	targetVec := make([]float32, dim)
	for d := range dim {
		targetVec[d] = float32(math.Sin(float64(d+1) * 0.13))
	}

	seedStart := time.Now()
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		sessStmt, err := tx.PrepareContext(ctx, `
			INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES (?, ?, 'desktop_macos', 'tencent_meeting', ?, ?, 1800000, 'done', ?, ?)
		`)
		if err != nil {
			return err
		}
		defer sessStmt.Close()

		baseTime := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
		for s := range totalSessions {
			ts := baseTime.Add(time.Duration(s) * 24 * time.Hour)
			st := ts.Format(time.RFC3339)
			et := ts.Add(30 * time.Minute).Format(time.RFC3339)
			if _, err := sessStmt.ExecContext(ctx,
				fmt.Sprintf("perf-s-%03d", s),
				fmt.Sprintf("会议 #%d", s),
				st, et, st, st,
			); err != nil {
				return err
			}
		}

		chunkStmt, err := tx.PrepareContext(ctx, `
			INSERT INTO semantic_chunks (
				id, session_id, chunk_index, start_ms, end_ms,
				speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at
			) VALUES (?, ?, ?, ?, ?, '["[我]","spk_1"]', ?, 'perf-512', ?, ?, '2026-12-01T00:00:00Z')
		`)
		if err != nil {
			return err
		}
		defer chunkStmt.Close()

		for i := range totalChunks {
			sessID := fmt.Sprintf("perf-s-%03d", i%totalSessions)
			if i == 12345 {
				for d := range dim {
					binary.LittleEndian.PutUint32(blobBuf[d*4:d*4+4], math.Float32bits(targetVec[d]))
				}
			} else {
				for d := range dim {
					v := rng.Float32()*2 - 1
					binary.LittleEndian.PutUint32(blobBuf[d*4:d*4+4], math.Float32bits(v))
				}
			}
			chunkIdx := i / totalSessions
			startMs := int64(chunkIdx * 10_000)
			if _, err := chunkStmt.ExecContext(ctx,
				fmt.Sprintf("perf-c-%05d", i),
				sessID,
				chunkIdx,
				startMs,
				startMs+9_500,
				fmt.Sprintf("语义记忆测试切片编号 %d", i),
				dim,
				blobBuf,
			); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed 50k chunks: %v", err)
	}
	t.Logf("seeded %d x %d-dim float32 chunks into SQLite in %v", totalChunks, dim, time.Since(seedStart))

	queryVec := slices.Clone(targetVec)
	emb := stubEmbedder{
		fn: func(_ context.Context, _ []string) (provider.EmbeddingResult, error) {
			return provider.EmbeddingResult{
				Model:   "perf-512",
				Dim:     dim,
				Vectors: [][]float32{queryVec},
			}, nil
		},
	}
	searcher := NewSearcher(store, emb)

	// Warmup load of the read-through vector index from SQLite.
	warmStart := time.Now()
	warmHits, err := searcher.Search(ctx, Query{Query: "语义检索压测", Limit: 10})
	if err != nil {
		t.Fatalf("warmup Search: %v", err)
	}
	warmElapsed := time.Since(warmStart)
	if len(warmHits) != 10 || warmHits[0].SessionID != fmt.Sprintf("perf-s-%03d", 12345%totalSessions) {
		t.Fatalf("expected top hit from chunk 12345, got %+v", warmHits[:min(3, len(warmHits))])
	}
	t.Logf("cold index load + first search: %v", warmElapsed)

	durations := make([]time.Duration, 0, numQueries)
	peakRSSMB := readProcessRSSMB(t)

	for i := range numQueries {
		// Slightly vary query vector on non-zero queries while keeping deterministic cosine scan work.
		qStart := time.Now()
		hits, err := searcher.Search(ctx, Query{Query: "语义检索压测", Limit: 10})
		elapsed := time.Since(qStart)
		if err != nil {
			t.Fatalf("query %d failed: %v", i, err)
		}
		if len(hits) != 10 {
			t.Fatalf("query %d returned %d hits, want 10", i, len(hits))
		}
		durations = append(durations, elapsed)
		if rss := readProcessRSSMB(t); rss > peakRSSMB {
			peakRSSMB = rss
		}
	}

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	sorted := slices.Clone(durations)
	slices.Sort(sorted)
	p50 := sorted[len(sorted)/2]
	p95Idx := int(math.Ceil(float64(len(sorted))*0.95)) - 1
	p95 := sorted[min(p95Idx, len(sorted)-1)]
	maxLat := sorted[len(sorted)-1]

	t.Logf("50k x 512-dim cosine search (%d queries): p50=%v p95=%v max=%v (gate p95 < 20ms)",
		numQueries, p50, p95, maxLat)
	t.Logf("memory: peak_rss=%.2f MB heap_alloc=%.2f MB heap_inuse=%.2f MB sys=%.2f MB (gate peak_rss < 150 MB)",
		peakRSSMB,
		float64(ms.HeapAlloc)/(1024*1024),
		float64(ms.HeapInuse)/(1024*1024),
		float64(ms.Sys)/(1024*1024),
	)

	if p95 >= 20*time.Millisecond {
		t.Fatalf("perf gate FAILED: p95 latency %v >= 20ms", p95)
	}
	if peakRSSMB >= 150.0 {
		t.Fatalf("perf gate FAILED: peak RSS %.2f MB >= 150 MB", peakRSSMB)
	}
}
