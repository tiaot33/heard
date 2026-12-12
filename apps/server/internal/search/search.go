package search

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/stats"
)

const (
	DefaultLimit = 10
	MaxLimit     = 100
	rrfK         = 60.0
	rrfScale     = (rrfK + 1.0) / 2.0
)

type ValidationError struct {
	Msg string
}

func (e *ValidationError) Error() string {
	return e.Msg
}

type Query struct {
	Query      string
	From       string
	To         string
	SourceType string
	SourceApp  string
	Speaker    string
	Limit      int
}

type Hit struct {
	SessionID    string  `json:"session_id"`
	Title        string  `json:"title"`
	StartedAt    string  `json:"started_at"`
	SourceType   string  `json:"source_type"`
	SourceApp    string  `json:"source_app"`
	StartMs      int64   `json:"start_ms"`
	EndMs        int64   `json:"end_ms"`
	Speaker      string  `json:"speaker"`
	SpeakerLabel string  `json:"speaker_label"`
	Snippet      string  `json:"snippet"`
	Score        float64 `json:"score"`
	MatchType    string  `json:"match_type"`
}

type compiledFilter struct {
	hasFrom    bool
	fromISO    string
	fromUnix   float64
	hasTo      bool
	toISO      string
	toUnix     float64
	sourceType string
	sourceApp  string
	speaker    string
}

type Searcher struct {
	store    *db.Store
	embedder provider.EmbeddingProvider
	vectors  vectorIndex
}

func NewSearcher(store *db.Store, embedder provider.EmbeddingProvider) *Searcher {
	return &Searcher{
		store:    store,
		embedder: embedder,
	}
}

func (s *Searcher) Search(ctx context.Context, q Query) ([]Hit, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("searcher store is required")
	}

	trimmedQuery := strings.TrimSpace(q.Query)
	if trimmedQuery == "" {
		return nil, &ValidationError{Msg: "query is required"}
	}

	filter, err := compileFilter(q)
	if err != nil {
		return nil, err
	}

	limit := q.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	if limit > MaxLimit {
		limit = MaxLimit
	}
	candLimit := max(limit*3, 30)

	ftsHits, err := s.searchLexical(ctx, trimmedQuery, filter, candLimit)
	if err != nil {
		return nil, err
	}

	var semHits []Hit
	if s.embedder != nil {
		hasVecs, err := s.vectors.hasEmbeddedChunks(ctx, s.store)
		if err != nil {
			return nil, err
		}
		if hasVecs {
			semHits, err = s.searchSemantic(ctx, trimmedQuery, filter, candLimit)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				// Degrade gracefully to lexical results if the cloud embedding provider fails transiently.
				semHits = nil
			}
		}
	}

	return fuseHits(ftsHits, semHits, limit), nil
}

func compileFilter(q Query) (compiledFilter, error) {
	var (
		f        compiledFilter
		fromTime time.Time
		toTime   time.Time
	)
	if raw := strings.TrimSpace(q.From); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return compiledFilter{}, &ValidationError{Msg: fmt.Sprintf("invalid from timestamp (expected RFC 3339): %v", err)}
		}
		fromTime = parsed.UTC()
		f.hasFrom = true
		f.fromISO = db.FormatTimestamp(fromTime)
		f.fromUnix = float64(fromTime.UnixNano()) / 1e9
	}
	if raw := strings.TrimSpace(q.To); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return compiledFilter{}, &ValidationError{Msg: fmt.Sprintf("invalid to timestamp (expected RFC 3339): %v", err)}
		}
		toTime = parsed.UTC()
		f.hasTo = true
		f.toISO = db.FormatTimestamp(toTime)
		f.toUnix = float64(toTime.UnixNano()) / 1e9
	}
	if f.hasFrom && f.hasTo && fromTime.After(toTime) {
		return compiledFilter{}, &ValidationError{Msg: "from must be <= to"}
	}
	f.sourceType = strings.TrimSpace(q.SourceType)
	f.sourceApp = strings.TrimSpace(q.SourceApp)
	f.speaker = strings.TrimSpace(q.Speaker)
	return f, nil
}

func (s *Searcher) searchLexical(ctx context.Context, rawQuery string, f compiledFilter, limit int) ([]Hit, error) {
	tokens := strings.Fields(rawQuery)
	if len(tokens) == 0 {
		return nil, nil
	}

	var (
		ftsTokens  []string
		likeTokens []string
	)
	for _, tok := range tokens {
		if utf8.RuneCountInString(tok) >= 3 {
			ftsTokens = append(ftsTokens, quoteFTS5Literal(tok))
		} else {
			likeTokens = append(likeTokens, tok)
		}
	}

	var (
		sqlBuf strings.Builder
		args   []any
	)

	useFTS := len(ftsTokens) > 0
	if useFTS {
		sqlBuf.WriteString(`
			SELECT
				ts.session_id, s.title, s.started_at, s.source_type, s.source_app,
				ts.start_ms, ts.end_ms, ts.speaker_label, COALESCE(ss.display_name, ''), ts.text
			FROM transcript_segments_fts
			JOIN transcript_segments ts ON ts.id = transcript_segments_fts.rowid
			JOIN sessions s ON s.id = ts.session_id
			LEFT JOIN session_speakers ss
				ON ss.session_id = ts.session_id AND ss.speaker_label = ts.speaker_label
			WHERE transcript_segments_fts MATCH ?
		`)
		args = append(args, strings.Join(ftsTokens, " "))
	} else {
		sqlBuf.WriteString(`
			SELECT
				ts.session_id, s.title, s.started_at, s.source_type, s.source_app,
				ts.start_ms, ts.end_ms, ts.speaker_label, COALESCE(ss.display_name, ''), ts.text
			FROM transcript_segments ts
			JOIN sessions s ON s.id = ts.session_id
			LEFT JOIN session_speakers ss
				ON ss.session_id = ts.session_id AND ss.speaker_label = ts.speaker_label
			WHERE 1 = 1
		`)
	}

	for _, tok := range likeTokens {
		sqlBuf.WriteString(` AND ts.text LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeLikePattern(tok)+"%")
	}

	appendSessionAndSpeakerWhere(&sqlBuf, &args, f)

	if useFTS {
		sqlBuf.WriteString(` ORDER BY bm25(transcript_segments_fts) ASC, s.started_at DESC, ts.start_ms ASC LIMIT ?`)
	} else {
		sqlBuf.WriteString(` ORDER BY s.started_at DESC, ts.start_ms ASC LIMIT ?`)
	}
	args = append(args, limit)

	rows, err := s.store.Reader().QueryContext(ctx, sqlBuf.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("lexical search query: %w", err)
	}
	defer rows.Close()

	var hits []Hit
	for rows.Next() {
		var (
			h           Hit
			displayName string
		)
		if err := rows.Scan(
			&h.SessionID, &h.Title, &h.StartedAt, &h.SourceType, &h.SourceApp,
			&h.StartMs, &h.EndMs, &h.SpeakerLabel, &displayName, &h.Snippet,
		); err != nil {
			return nil, fmt.Errorf("scan lexical search hit: %w", err)
		}
		h.Speaker = cmp.Or(displayName, h.SpeakerLabel)
		h.MatchType = "fts"
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate lexical search hits: %w", err)
	}
	return hits, nil
}

func (s *Searcher) searchSemantic(ctx context.Context, rawQuery string, f compiledFilter, limit int) ([]Hit, error) {
	embRes, err := s.embedder.Embed(ctx, []string{rawQuery})
	if err != nil {
		return nil, err
	}
	if len(embRes.Vectors) == 0 || len(embRes.Vectors[0]) == 0 {
		return nil, nil
	}
	qNorm, ok := normalizeFloat32(embRes.Vectors[0])
	if !ok {
		return nil, nil
	}

	hasVecs, err := s.vectors.ensureFresh(ctx, s.store, len(qNorm))
	if err != nil {
		return nil, err
	}
	if !hasVecs {
		return nil, nil
	}

	rerankK := max(limit*2, 48)
	cands := s.vectors.search(qNorm, f, rerankK)
	if len(cands) == 0 {
		return nil, nil
	}

	details, err := s.loadAndExactScoreChunks(ctx, qNorm, cands)
	if err != nil {
		return nil, err
	}

	hits := make([]Hit, 0, len(cands))
	for _, c := range cands {
		cs, ok := s.vectors.sessionSnapshot(c.sessionIdx)
		if !ok {
			continue
		}
		det, ok := details[c.rowID]
		if !ok || det.score <= 0 {
			continue
		}
		hits = append(hits, Hit{
			SessionID:    cs.id,
			Title:        cs.title,
			StartedAt:    cs.startedAt,
			SourceType:   cs.sourceType,
			SourceApp:    cs.sourceApp,
			StartMs:      c.startMs,
			EndMs:        c.endMs,
			Speaker:      resolveSpeakerDisplay(&cs, c.speakerLabel),
			SpeakerLabel: c.speakerLabel,
			Snippet:      det.text,
			Score:        det.score,
			MatchType:    "semantic",
		})
	}
	sortHitsByExactScore(hits)
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

type scoredChunkDetail struct {
	text  string
	score float64
}

func (s *Searcher) loadAndExactScoreChunks(ctx context.Context, qNorm []float32, cands []vectorCandidate) (map[int64]scoredChunkDetail, error) {
	if len(cands) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(cands))
	args := make([]any, len(cands))
	for i, c := range cands {
		placeholders[i] = "?"
		args[i] = c.rowID
	}
	query := "SELECT rowid, text, embedding_blob FROM semantic_chunks WHERE rowid IN (" + strings.Join(placeholders, ",") + ")"
	rows, err := s.store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("load matched chunk details: %w", err)
	}
	defer rows.Close()

	details := make(map[int64]scoredChunkDetail, len(cands))
	for rows.Next() {
		var (
			rowID int64
			text  string
			blob  []byte
		)
		if err := rows.Scan(&rowID, &text, &blob); err != nil {
			return nil, fmt.Errorf("scan matched chunk detail: %w", err)
		}
		exactScore, ok := CosineSimilarityNormalizedBlob(qNorm, blob)
		if !ok {
			continue
		}
		details[rowID] = scoredChunkDetail{
			text:  text,
			score: exactScore,
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate matched chunk details: %w", err)
	}
	return details, nil
}

func appendSessionAndSpeakerWhere(sqlBuf *strings.Builder, args *[]any, f compiledFilter) {
	if f.hasFrom {
		sqlBuf.WriteString(` AND unixepoch(s.ended_at, 'subsec') >= unixepoch(?, 'subsec')`)
		*args = append(*args, f.fromISO)
	}
	if f.hasTo {
		sqlBuf.WriteString(` AND unixepoch(s.started_at, 'subsec') <= unixepoch(?, 'subsec')`)
		*args = append(*args, f.toISO)
	}
	if f.sourceType != "" {
		sqlBuf.WriteString(` AND s.source_type = ?`)
		*args = append(*args, f.sourceType)
	}
	if f.sourceApp != "" {
		sqlBuf.WriteString(` AND s.source_app = ?`)
		*args = append(*args, f.sourceApp)
	}
	if f.speaker != "" {
		if f.speaker == stats.SelfSpeakerLabel || f.speaker == stats.SelfDisplayName {
			sqlBuf.WriteString(` AND (ts.speaker_label = ? OR ss.display_name IN (?, ?))`)
			*args = append(*args, stats.SelfSpeakerLabel, stats.SelfDisplayName, stats.SelfSpeakerLabel)
		} else {
			sqlBuf.WriteString(` AND (ts.speaker_label = ? OR ss.display_name = ?)`)
			*args = append(*args, f.speaker, f.speaker)
		}
	}
}

func quoteFTS5Literal(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func escapeLikePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func fuseHits(ftsHits, semHits []Hit, limit int) []Hit {
	if len(ftsHits) == 0 && len(semHits) == 0 {
		return []Hit{}
	}

	fused := make([]Hit, 0, len(ftsHits)+len(semHits))
	for rank, h := range ftsHits {
		h.Score = rrfScale / (rrfK + float64(rank+1))
		h.MatchType = "fts"
		fused = append(fused, h)
	}

	for rank, sh := range semHits {
		semContribution := rrfScale / (rrfK + float64(rank+1))
		// Incorporate a tiny tie-breaker from cosine similarity so equal-rank semantic hits preserve similarity order.
		if sh.Score > 0 {
			semContribution += sh.Score * 1e-4
		}

		merged := false
		for i := range fused {
			if fused[i].SessionID == sh.SessionID && rangesOverlap(fused[i].StartMs, fused[i].EndMs, sh.StartMs, sh.EndMs) {
				if fused[i].MatchType == "fts" {
					fused[i].Score += semContribution
					fused[i].MatchType = "hybrid"
				}
				merged = true
				break
			}
		}
		if !merged {
			sh.Score = semContribution
			sh.MatchType = "semantic"
			fused = append(fused, sh)
		}
	}

	slices.SortFunc(fused, func(a, b Hit) int {
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		if c := cmp.Compare(b.StartedAt, a.StartedAt); c != 0 {
			return c
		}
		if c := cmp.Compare(a.SessionID, b.SessionID); c != 0 {
			return c
		}
		return cmp.Compare(a.StartMs, b.StartMs)
	})

	if len(fused) > limit {
		fused = fused[:limit]
	}
	for i := range fused {
		fused[i].Score = math.Round(fused[i].Score*1e6) / 1e6
	}
	return fused
}

func rangesOverlap(aStart, aEnd, bStart, bEnd int64) bool {
	if aEnd < aStart {
		aEnd = aStart
	}
	if bEnd < bStart {
		bEnd = bStart
	}
	return aStart <= bEnd && bStart <= aEnd
}
