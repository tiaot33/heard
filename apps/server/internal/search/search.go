package search

import (
	"cmp"
	"context"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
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
	Query             string
	From              string
	To                string
	HalfOpen          bool
	SourceType        string
	SourceApp         string
	Speaker           string
	Kind              string
	IncludeNoise      bool
	IncludeDuplicates bool
	OnlyDuplicates    bool
	Limit             int
}

type Hit struct {
	SessionID            string  `json:"session_id"`
	Title                string  `json:"title"`
	Kind                 string  `json:"kind,omitempty"`
	SelfParticipated     bool    `json:"self_participated"`
	DuplicateOfSessionID string  `json:"duplicate_of_session_id,omitempty"`
	StartedAt            string  `json:"started_at"`
	SourceType           string  `json:"source_type"`
	SourceApp            string  `json:"source_app"`
	StartMs              int64   `json:"start_ms"`
	EndMs                int64   `json:"end_ms"`
	StartAt              string  `json:"start_at,omitempty"`
	EndAt                string  `json:"end_at,omitempty"`
	SegmentSeq           *int    `json:"segment_seq,omitempty"`
	Speaker              string  `json:"speaker"`
	SpeakerLabel         string  `json:"speaker_label"`
	Snippet              string  `json:"snippet"`
	Score                float64 `json:"score"`
	MatchType            string  `json:"match_type"`
}

type compiledFilter struct {
	hasFrom           bool
	fromSec           int64
	fromFrac          string
	fromNano          int64
	hasTo             bool
	toSec             int64
	toFrac            string
	toNano            int64
	halfOpen          bool
	sourceType        string
	sourceApp         string
	speaker           string
	kind              string
	includeNoise      bool
	includeDuplicates bool
	onlyDuplicates    bool
}

type Searcher struct {
	store         *db.Store
	embMu         sync.RWMutex
	embedder      provider.EmbeddingProvider
	usageRecorder func(ctx context.Context, ev db.UsageEvent)
	vectors       vectorIndex
}

func NewSearcher(store *db.Store, embedder provider.EmbeddingProvider) *Searcher {
	return &Searcher{
		store:    store,
		embedder: embedder,
	}
}

// SetUsageRecorder attaches a best-effort callback to record query embedding usage events.
func (s *Searcher) SetUsageRecorder(fn func(ctx context.Context, ev db.UsageEvent)) {
	if s == nil {
		return
	}
	s.embMu.Lock()
	s.usageRecorder = fn
	s.embMu.Unlock()
}

func (s *Searcher) currentUsageRecorder() func(ctx context.Context, ev db.UsageEvent) {
	if s == nil {
		return nil
	}
	s.embMu.RLock()
	fn := s.usageRecorder
	s.embMu.RUnlock()
	return fn
}

// SetEmbedder atomically replaces the query embedding provider used by semantic search.
func (s *Searcher) SetEmbedder(embedder provider.EmbeddingProvider) {
	if s == nil {
		return
	}
	s.embMu.Lock()
	s.embedder = embedder
	s.embMu.Unlock()
}

// CurrentEmbedder returns the active query/chunk embedding provider (or nil when disabled).
func (s *Searcher) CurrentEmbedder() provider.EmbeddingProvider {
	return s.currentEmbedder()
}

func (s *Searcher) currentEmbedder() provider.EmbeddingProvider {
	if s == nil {
		return nil
	}
	s.embMu.RLock()
	emb := s.embedder
	s.embMu.RUnlock()
	return emb
}

type SearchResult struct {
	Hits                 []Hit
	HiddenNoiseCount     int
	HiddenDuplicateCount int
}

func (s *Searcher) Search(ctx context.Context, q Query) ([]Hit, error) {
	res, err := s.search(ctx, q, false)
	if err != nil {
		return nil, err
	}
	return res.Hits, nil
}

func (s *Searcher) SearchWithCounts(ctx context.Context, q Query) (SearchResult, error) {
	return s.search(ctx, q, true)
}

func (s *Searcher) search(ctx context.Context, q Query, includeHiddenCounts bool) (SearchResult, error) {
	if s == nil || s.store == nil {
		return SearchResult{}, errors.New("searcher store is required")
	}

	trimmedQuery := strings.TrimSpace(q.Query)
	if trimmedQuery == "" {
		return SearchResult{}, &ValidationError{Msg: "query is required"}
	}

	filter, err := compileFilter(q)
	if err != nil {
		return SearchResult{}, err
	}

	limit := q.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	if limit > MaxLimit {
		limit = MaxLimit
	}
	candLimit := max(limit*3, 30)

	var (
		qNorm     []float32
		wantModel string
		wantDim   int
	)
	embedder := s.currentEmbedder()
	if embedder != nil {
		hasVecs, err := s.vectors.hasEmbeddedChunks(ctx, s.store)
		if err != nil {
			return SearchResult{}, err
		}
		if hasVecs {
			embStart := time.Now()
			embRes, embErr := embedder.Embed(ctx, []string{trimmedQuery})
			if rec := s.currentUsageRecorder(); rec != nil {
				provName, modelName := "", ""
				if id, ok := embedder.(provider.ProviderIdentity); ok {
					provName = strings.TrimSpace(id.ProviderName())
					modelName = strings.TrimSpace(id.ModelName())
				}
				status, errCode := provider.ClassifyUsageError(embErr)
				latencyMs := embRes.Usage.LatencyMs
				if latencyMs <= 0 {
					latencyMs = time.Since(embStart).Milliseconds()
				}
				rec(ctx, db.UsageEvent{
					Stage:           db.UsageStageEmbedding,
					Provider:        cmp.Or(embRes.Usage.Provider, provName, "openai_compat"),
					Model:           cmp.Or(embRes.Usage.Model, embRes.Model, modelName),
					InputTokens:     embRes.Usage.InputTokens,
					OutputTokens:    embRes.Usage.OutputTokens,
					ReasoningTokens: embRes.Usage.ReasoningTokens,
					CachedTokens:    embRes.Usage.CachedTokens,
					LatencyMs:       latencyMs,
					Status:          status,
					ErrorCode:       errCode,
				})
			}
			if embErr != nil {
				if ctx.Err() != nil {
					return SearchResult{}, ctx.Err()
				}
			} else if len(embRes.Vectors) > 0 && len(embRes.Vectors[0]) > 0 {
				if normalized, ok := normalizeFloat32(embRes.Vectors[0]); ok {
					qNorm = normalized
					wantModel = strings.TrimSpace(embRes.Model)
					wantDim = len(qNorm)
				}
			}
		}
	}

	tx, err := s.store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SearchResult{}, fmt.Errorf("begin search read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	ftsHits, err := s.searchLexical(ctx, tx, trimmedQuery, filter, candLimit)
	if err != nil {
		return SearchResult{}, err
	}

	var (
		snap    *indexSnapshot
		semHits []Hit
	)
	if len(qNorm) > 0 {
		snap, err = s.vectors.ensureFreshInTx(ctx, tx, wantModel, wantDim)
		if err != nil {
			return SearchResult{}, err
		}
		if snap != nil && snap.hasAnyVectors {
			semHits, err = s.searchSemanticWithSnap(ctx, tx, qNorm, wantModel, wantDim, snap, filter, limit, candLimit)
			if err != nil {
				return SearchResult{}, err
			}
		}
	}

	hits := fuseHits(ftsHits, semHits, limit)
	if !includeHiddenCounts || filter.onlyDuplicates {
		return SearchResult{Hits: hits}, nil
	}

	wantNoise := filter.kind == "" && !filter.includeNoise
	wantDup := !filter.includeDuplicates
	if !wantNoise && !wantDup {
		return SearchResult{Hits: hits}, nil
	}

	noiseSessions := make(map[string]struct{})
	dupSessions := make(map[string]struct{})

	if wantNoise {
		noiseFilter := filter
		noiseFilter.kind = db.SessionKindMediaOrNoise
		noiseFilter.includeNoise = true
		noiseFilter.includeDuplicates = true
		noiseFilter.onlyDuplicates = false
		ids, err := s.searchLexicalDistinctSessions(ctx, tx, trimmedQuery, noiseFilter, false)
		if err != nil {
			return SearchResult{}, fmt.Errorf("count hidden noise lexical sessions: %w", err)
		}
		for _, id := range ids {
			noiseSessions[id] = struct{}{}
		}
	}

	if wantDup {
		dupFilter := filter
		dupFilter.includeDuplicates = true
		dupFilter.onlyDuplicates = true
		excludeNoise := dupFilter.kind == ""
		if dupFilter.kind == db.SessionKindMediaOrNoise {
			wantDup = false
		} else {
			ids, err := s.searchLexicalDistinctSessions(ctx, tx, trimmedQuery, dupFilter, excludeNoise)
			if err != nil {
				return SearchResult{}, fmt.Errorf("count hidden duplicate lexical sessions: %w", err)
			}
			for _, id := range ids {
				dupSessions[id] = struct{}{}
			}
		}
	}

	if snap != nil && snap.hasAnyVectors && (wantNoise || wantDup) {
		hiddenCands := snap.hiddenSessionCandidates(qNorm, filter, wantNoise, wantDup, noiseSessions, dupSessions)
		if len(hiddenCands) > 0 {
			verified, err := s.verifyHiddenSemanticCandidates(ctx, tx, qNorm, wantModel, wantDim, hiddenCands)
			if err != nil {
				return SearchResult{}, err
			}
			for _, hc := range verified {
				switch hc.bucket {
				case hiddenBucketNoise:
					noiseSessions[hc.sessionID] = struct{}{}
				case hiddenBucketDuplicate:
					if _, inNoise := noiseSessions[hc.sessionID]; !inNoise {
						dupSessions[hc.sessionID] = struct{}{}
					}
				}
			}
		}
	}

	for _, h := range hits {
		delete(noiseSessions, h.SessionID)
		delete(dupSessions, h.SessionID)
	}

	return SearchResult{
		Hits:                 hits,
		HiddenNoiseCount:     len(noiseSessions),
		HiddenDuplicateCount: len(dupSessions),
	}, nil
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
		f.fromSec, f.fromFrac = db.SplitTimestampSecFrac(fromTime)
		f.fromNano = fromTime.UnixNano()
	}
	if raw := strings.TrimSpace(q.To); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return compiledFilter{}, &ValidationError{Msg: fmt.Sprintf("invalid to timestamp (expected RFC 3339): %v", err)}
		}
		toTime = parsed.UTC()
		f.hasTo = true
		f.toSec, f.toFrac = db.SplitTimestampSecFrac(toTime)
		f.toNano = toTime.UnixNano()
	}
	if f.hasFrom && f.hasTo && fromTime.After(toTime) {
		return compiledFilter{}, &ValidationError{Msg: "from must be <= to"}
	}
	f.halfOpen = q.HalfOpen
	f.sourceType = strings.TrimSpace(q.SourceType)
	f.sourceApp = strings.TrimSpace(q.SourceApp)
	f.speaker = strings.TrimSpace(q.Speaker)
	f.kind = strings.ToLower(strings.TrimSpace(q.Kind))
	if f.kind != "" && !db.IsValidSessionKind(f.kind) {
		return compiledFilter{}, &ValidationError{Msg: fmt.Sprintf("invalid kind %q (expected meeting, conversation, voice_note, or media_or_noise)", q.Kind)}
	}
	f.includeNoise = q.IncludeNoise
	f.includeDuplicates = q.IncludeDuplicates
	f.onlyDuplicates = q.OnlyDuplicates
	return f, nil
}

func splitLexicalTokens(rawQuery string) (tokens, ftsTokens, likeTokens []string) {
	tokens = strings.Fields(rawQuery)
	for _, tok := range tokens {
		if utf8.RuneCountInString(tok) >= 3 {
			ftsTokens = append(ftsTokens, quoteFTS5Literal(tok))
		} else {
			likeTokens = append(likeTokens, tok)
		}
	}
	return tokens, ftsTokens, likeTokens
}

func (s *Searcher) searchLexical(ctx context.Context, qr queryRower, rawQuery string, f compiledFilter, limit int) ([]Hit, error) {
	tokens, ftsTokens, likeTokens := splitLexicalTokens(rawQuery)
	if len(tokens) == 0 {
		return nil, nil
	}

	var (
		sqlBuf strings.Builder
		args   []any
	)

	useFTS := len(ftsTokens) > 0
	if useFTS {
		sqlBuf.WriteString(`
			SELECT
				ts.session_id, s.title, s.kind, s.self_participated, s.duplicate_of_session_id, s.started_at, s.source_type, s.source_app,
				ts.seq, ts.start_ms, ts.end_ms, ts.speaker_label, COALESCE(ss.display_name, ''),
				COALESCE(NULLIF(ts.corrected_text, ''), ts.text)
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
				ts.session_id, s.title, s.kind, s.self_participated, s.duplicate_of_session_id, s.started_at, s.source_type, s.source_app,
				ts.seq, ts.start_ms, ts.end_ms, ts.speaker_label, COALESCE(ss.display_name, ''),
				COALESCE(NULLIF(ts.corrected_text, ''), ts.text)
			FROM transcript_segments ts
			JOIN sessions s ON s.id = ts.session_id
			LEFT JOIN session_speakers ss
				ON ss.session_id = ts.session_id AND ss.speaker_label = ts.speaker_label
			WHERE 1 = 1
		`)
	}

	for _, tok := range likeTokens {
		sqlBuf.WriteString(` AND COALESCE(NULLIF(ts.corrected_text, ''), ts.text) LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeLikePattern(tok)+"%")
	}

	appendSessionWhere(&sqlBuf, &args, f)
	appendSegmentSpeakerWhere(&sqlBuf, &args, f)

	if useFTS {
		sqlBuf.WriteString(` ORDER BY bm25(transcript_segments_fts) ASC, s.started_at DESC, ts.start_ms ASC LIMIT ?`)
	} else {
		sqlBuf.WriteString(` ORDER BY s.started_at DESC, ts.start_ms ASC LIMIT ?`)
	}
	args = append(args, limit)

	rows, err := qr.QueryContext(ctx, sqlBuf.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("lexical search query: %w", err)
	}
	defer rows.Close()

	var segHits []Hit
	seenSessions := make(map[string]struct{})
	for rows.Next() {
		var (
			h                   Hit
			selfParticipatedInt int
			segSeq              int
			displayName         string
		)
		if err := rows.Scan(
			&h.SessionID, &h.Title, &h.Kind, &selfParticipatedInt, &h.DuplicateOfSessionID, &h.StartedAt, &h.SourceType, &h.SourceApp,
			&segSeq, &h.StartMs, &h.EndMs, &h.SpeakerLabel, &displayName, &h.Snippet,
		); err != nil {
			return nil, fmt.Errorf("scan lexical search hit: %w", err)
		}
		h.SelfParticipated = selfParticipatedInt != 0
		h.StartAt = db.ComputeWallClockRFC3339(h.StartedAt, h.StartMs)
		h.EndAt = db.ComputeWallClockRFC3339(h.StartedAt, h.EndMs)
		h.SegmentSeq = new(segSeq)
		h.Speaker = cmp.Or(displayName, h.SpeakerLabel)
		h.MatchType = "fts"
		segHits = append(segHits, h)
		seenSessions[h.SessionID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate lexical search hits: %w", err)
	}

	rawMetaHits, err := s.searchSessionMetadataLexical(ctx, qr, tokens, ftsTokens, likeTokens, f, limit+len(seenSessions))
	if err != nil {
		return nil, err
	}
	var uniqueMetaHits []Hit
	for _, mh := range rawMetaHits {
		if _, exists := seenSessions[mh.SessionID]; exists {
			continue
		}
		seenSessions[mh.SessionID] = struct{}{}
		uniqueMetaHits = append(uniqueMetaHits, mh)
		if len(uniqueMetaHits) >= limit {
			break
		}
	}

	if len(uniqueMetaHits) == 0 {
		if len(segHits) > limit {
			return segHits[:limit], nil
		}
		return segHits, nil
	}
	if len(segHits) == 0 {
		if len(uniqueMetaHits) > limit {
			return uniqueMetaHits[:limit], nil
		}
		return uniqueMetaHits, nil
	}

	// Interleave segment hits and distinct session-metadata hits (2:1) up to limit
	// so exact transcript hits stay rank-1 while a single long chatty session cannot
	// starve title/summary/conclusion matches from other sessions.
	hits := make([]Hit, 0, min(limit, len(segHits)+len(uniqueMetaHits)))
	si, mi := 0, 0
	for len(hits) < limit && (si < len(segHits) || mi < len(uniqueMetaHits)) {
		for k := 0; k < 2 && si < len(segHits) && len(hits) < limit; k++ {
			hits = append(hits, segHits[si])
			si++
		}
		if mi < len(uniqueMetaHits) && len(hits) < limit {
			hits = append(hits, uniqueMetaHits[mi])
			mi++
		}
	}
	return hits, nil
}

func (s *Searcher) searchSessionMetadataLexical(
	ctx context.Context,
	qr queryRower,
	tokens, ftsTokens, likeTokens []string,
	f compiledFilter,
	limit int,
) ([]Hit, error) {
	if limit <= 0 {
		return nil, nil
	}
	var (
		sqlBuf strings.Builder
		args   []any
	)
	useFTS := len(ftsTokens) > 0
	if useFTS {
		sqlBuf.WriteString(`
			SELECT
				s.id, s.title, s.kind, s.self_participated, s.duplicate_of_session_id, s.started_at, s.source_type, s.source_app,
				s.summary, s.key_conclusions_json
			FROM sessions_fts
			JOIN sessions s ON s.rowid = sessions_fts.rowid
			WHERE sessions_fts MATCH ?
		`)
		args = append(args, strings.Join(ftsTokens, " "))
	} else {
		sqlBuf.WriteString(`
			SELECT
				s.id, s.title, s.kind, s.self_participated, s.duplicate_of_session_id, s.started_at, s.source_type, s.source_app,
				s.summary, s.key_conclusions_json
			FROM sessions s
			WHERE 1 = 1
		`)
	}

	for _, tok := range likeTokens {
		pat := "%" + escapeLikePattern(tok) + "%"
		sqlBuf.WriteString(` AND (s.title LIKE ? ESCAPE '\' OR s.summary LIKE ? ESCAPE '\' OR s.key_conclusions_json LIKE ? ESCAPE '\')`)
		args = append(args, pat, pat, pat)
	}

	appendSessionWhere(&sqlBuf, &args, f)
	appendSessionSpeakerWhere(&sqlBuf, &args, f)

	if useFTS {
		sqlBuf.WriteString(` ORDER BY bm25(sessions_fts) ASC, s.started_at DESC, s.id ASC LIMIT ?`)
	} else {
		sqlBuf.WriteString(` ORDER BY s.started_at DESC, s.id ASC LIMIT ?`)
	}
	args = append(args, limit)

	rows, err := qr.QueryContext(ctx, sqlBuf.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("session metadata lexical search query: %w", err)
	}
	defer rows.Close()

	var hits []Hit
	for rows.Next() {
		var (
			h                   Hit
			selfParticipatedInt int
			summary             string
			keyConclusionsJSON  string
		)
		if err := rows.Scan(
			&h.SessionID, &h.Title, &h.Kind, &selfParticipatedInt, &h.DuplicateOfSessionID, &h.StartedAt, &h.SourceType, &h.SourceApp,
			&summary, &keyConclusionsJSON,
		); err != nil {
			return nil, fmt.Errorf("scan session metadata lexical hit: %w", err)
		}
		h.SelfParticipated = selfParticipatedInt != 0
		h.StartAt = db.ComputeWallClockRFC3339(h.StartedAt, 0)
		h.EndAt = h.StartAt
		h.Snippet = buildSessionMetadataSnippet(h.Title, summary, keyConclusionsJSON, tokens)
		h.MatchType = "fts"
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate session metadata lexical hits: %w", err)
	}
	return hits, nil
}

func buildSessionMetadataSnippet(title, summary, keyConclusionsJSON string, tokens []string) string {
	title = strings.TrimSpace(title)
	summary = strings.TrimSpace(summary)

	containsAnyToken := func(text string) bool {
		if text == "" {
			return false
		}
		lower := strings.ToLower(text)
		for _, tok := range tokens {
			if tok != "" && strings.Contains(lower, strings.ToLower(tok)) {
				return true
			}
		}
		return false
	}

	if summary != "" && containsAnyToken(summary) {
		return summary
	}
	if rawKC := strings.TrimSpace(keyConclusionsJSON); rawKC != "" && rawKC != "[]" {
		var conclusions []string
		if err := json.Unmarshal([]byte(rawKC), &conclusions); err == nil {
			var matched []string
			for _, item := range conclusions {
				trimmed := strings.TrimSpace(item)
				if trimmed != "" && containsAnyToken(trimmed) {
					matched = append(matched, trimmed)
				}
			}
			if len(matched) > 0 {
				return strings.Join(matched, "; ")
			}
		}
	}
	if title != "" && containsAnyToken(title) {
		if summary != "" {
			return title + " — " + summary
		}
		return title
	}
	return cmp.Or(summary, title, strings.TrimSpace(keyConclusionsJSON))
}

func (s *Searcher) searchLexicalDistinctSessions(ctx context.Context, qr queryRower, rawQuery string, f compiledFilter, excludeNoise bool) ([]string, error) {
	tokens, ftsTokens, likeTokens := splitLexicalTokens(rawQuery)
	if len(tokens) == 0 {
		return nil, nil
	}

	var (
		sqlBuf strings.Builder
		args   []any
	)
	if len(ftsTokens) > 0 {
		sqlBuf.WriteString(`
			SELECT DISTINCT ts.session_id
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
			SELECT DISTINCT ts.session_id
			FROM transcript_segments ts
			JOIN sessions s ON s.id = ts.session_id
			LEFT JOIN session_speakers ss
				ON ss.session_id = ts.session_id AND ss.speaker_label = ts.speaker_label
			WHERE 1 = 1
		`)
	}

	for _, tok := range likeTokens {
		sqlBuf.WriteString(` AND COALESCE(NULLIF(ts.corrected_text, ''), ts.text) LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeLikePattern(tok)+"%")
	}

	appendSessionWhere(&sqlBuf, &args, f)
	appendSegmentSpeakerWhere(&sqlBuf, &args, f)
	if excludeNoise {
		sqlBuf.WriteString(` AND s.kind != ?`)
		args = append(args, db.SessionKindMediaOrNoise)
	}

	rows, err := qr.QueryContext(ctx, sqlBuf.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("lexical distinct sessions query: %w", err)
	}
	defer rows.Close()

	seen := make(map[string]struct{})
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan lexical distinct session: %w", err)
		}
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate lexical distinct sessions: %w", err)
	}

	var (
		metaBuf  strings.Builder
		metaArgs []any
	)
	if len(ftsTokens) > 0 {
		metaBuf.WriteString(`
			SELECT DISTINCT s.id
			FROM sessions_fts
			JOIN sessions s ON s.rowid = sessions_fts.rowid
			WHERE sessions_fts MATCH ?
		`)
		metaArgs = append(metaArgs, strings.Join(ftsTokens, " "))
	} else {
		metaBuf.WriteString(`
			SELECT DISTINCT s.id
			FROM sessions s
			WHERE 1 = 1
		`)
	}
	for _, tok := range likeTokens {
		pat := "%" + escapeLikePattern(tok) + "%"
		metaBuf.WriteString(` AND (s.title LIKE ? ESCAPE '\' OR s.summary LIKE ? ESCAPE '\' OR s.key_conclusions_json LIKE ? ESCAPE '\')`)
		metaArgs = append(metaArgs, pat, pat, pat)
	}
	appendSessionWhere(&metaBuf, &metaArgs, f)
	appendSessionSpeakerWhere(&metaBuf, &metaArgs, f)
	if excludeNoise {
		metaBuf.WriteString(` AND s.kind != ?`)
		metaArgs = append(metaArgs, db.SessionKindMediaOrNoise)
	}

	metaRows, err := qr.QueryContext(ctx, metaBuf.String(), metaArgs...)
	if err != nil {
		return nil, fmt.Errorf("session metadata lexical distinct sessions query: %w", err)
	}
	defer metaRows.Close()

	for metaRows.Next() {
		var id string
		if err := metaRows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan session metadata lexical distinct session: %w", err)
		}
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	if err := metaRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate session metadata lexical distinct sessions: %w", err)
	}
	return ids, nil
}

type verifiedHiddenSession struct {
	sessionID string
	bucket    hiddenBucket
}

func (s *Searcher) verifyHiddenSemanticCandidates(
	ctx context.Context,
	qr queryRower,
	qNorm []float32,
	wantModel string,
	wantDim int,
	groups []hiddenSessionCandGroup,
) ([]verifiedHiddenSession, error) {
	const batchSize = 500
	var out []verifiedHiddenSession
	pending := groups

	for round := 0; len(pending) > 0; round++ {
		batchCands := make([]hiddenVectorCandidate, 0, len(pending))
		nextPending := make([]hiddenSessionCandGroup, 0, len(pending))
		for _, g := range pending {
			if round < len(g.chunkIDs) {
				batchCands = append(batchCands, hiddenVectorCandidate{
					chunkID:   g.chunkIDs[round],
					sessionID: g.sessionID,
					bucket:    g.bucket,
				})
				nextPending = append(nextPending, g)
			}
		}
		if len(batchCands) == 0 {
			break
		}

		matched := make(map[string]struct{})
		for start := 0; start < len(batchCands); start += batchSize {
			end := min(len(batchCands), start+batchSize)
			batch := batchCands[start:end]
			byID := make(map[string]hiddenVectorCandidate, len(batch))
			placeholders := make([]string, len(batch))
			args := make([]any, len(batch))
			for i, c := range batch {
				byID[c.chunkID] = c
				placeholders[i] = "?"
				args[i] = c.chunkID
			}
			query := `
				SELECT id, session_id, embedding_model, embedding_dim, embedding_blob
				FROM semantic_chunks
				WHERE id IN (` + strings.Join(placeholders, ",") + `)`
			rows, err := qr.QueryContext(ctx, query, args...)
			if err != nil {
				return nil, fmt.Errorf("verify hidden semantic candidates: %w", err)
			}
			for rows.Next() {
				var (
					chunkID   string
					sessionID string
					model     string
					dim       int
					blob      []byte
				)
				if err := rows.Scan(&chunkID, &sessionID, &model, &dim, &blob); err != nil {
					_ = rows.Close()
					return nil, fmt.Errorf("scan hidden semantic candidate: %w", err)
				}
				hc, ok := byID[chunkID]
				if !ok || hc.sessionID != sessionID || dim != wantDim {
					continue
				}
				if wantModel != "" && model != "" && model != wantModel {
					continue
				}
				if score, ok := CosineSimilarityNormalizedBlob(qNorm, blob); ok && score > 0 {
					if _, already := matched[hc.sessionID]; !already {
						matched[hc.sessionID] = struct{}{}
						out = append(out, verifiedHiddenSession{
							sessionID: hc.sessionID,
							bucket:    hc.bucket,
						})
					}
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("iterate hidden semantic candidates: %w", err)
			}
			if err := rows.Close(); err != nil {
				return nil, fmt.Errorf("close hidden semantic candidates: %w", err)
			}
		}

		filtered := nextPending[:0]
		for _, g := range nextPending {
			if _, ok := matched[g.sessionID]; ok {
				continue
			}
			if round+1 < len(g.chunkIDs) {
				filtered = append(filtered, g)
			}
		}
		pending = filtered
	}
	return out, nil
}

func (s *Searcher) searchSemanticWithSnap(
	ctx context.Context,
	qr queryRower,
	qNorm []float32,
	wantModel string,
	wantDim int,
	snap *indexSnapshot,
	f compiledFilter,
	userLimit, candLimit int,
) ([]Hit, error) {
	rerankK := max(userLimit*32, 256)
	cands := snap.search(qNorm, f, rerankK)
	if len(cands) == 0 {
		return nil, nil
	}

	details, err := s.loadAndExactScoreChunks(ctx, qr, qNorm, wantModel, wantDim, cands)
	if err != nil {
		return nil, err
	}

	type pendingHit struct {
		hit    Hit
		cs     cachedSession
		labels []string
	}
	pending := make([]pendingHit, 0, len(cands))
	for _, c := range cands {
		det, ok := details[c.chunkID]
		if !ok || det.score <= 0 {
			continue
		}
		if det.sessionID != c.session.id {
			continue
		}
		if f.speaker != "" && !chunkMatchesSpeaker(&c.session, det.speakerLabels, f.speaker) {
			continue
		}
		lbl := pickChunkSpeakerLabel(&c.session, det.speakerLabels, f.speaker)
		pending = append(pending, pendingHit{
			hit: Hit{
				SessionID:            c.session.id,
				Title:                c.session.title,
				Kind:                 c.session.kind,
				SelfParticipated:     c.session.selfParticipated,
				DuplicateOfSessionID: c.session.duplicateOfSessionID,
				StartedAt:            c.session.startedAt,
				SourceType:           c.session.sourceType,
				SourceApp:            c.session.sourceApp,
				StartMs:              det.startMs,
				EndMs:                det.endMs,
				StartAt:              db.ComputeWallClockRFC3339(c.session.startedAt, det.startMs),
				EndAt:                db.ComputeWallClockRFC3339(c.session.startedAt, det.endMs),
				Speaker:              resolveSpeakerDisplay(&c.session, lbl),
				SpeakerLabel:         lbl,
				Snippet:              det.text,
				Score:                det.score,
				MatchType:            "semantic",
			},
			cs:     c.session,
			labels: det.speakerLabels,
		})
	}

	slices.SortFunc(pending, func(a, b pendingHit) int {
		if c := cmp.Compare(b.hit.Score, a.hit.Score); c != 0 {
			return c
		}
		if c := cmp.Compare(a.hit.SessionID, b.hit.SessionID); c != 0 {
			return c
		}
		return cmp.Compare(a.hit.StartMs, b.hit.StartMs)
	})
	if len(pending) > candLimit {
		pending = pending[:candLimit]
	}

	hits := make([]Hit, len(pending))
	for i, p := range pending {
		h := p.hit
		if f.speaker != "" && len(p.labels) > 1 {
			narrowed, err := s.narrowMultiSpeakerHit(ctx, qr, h, &p.cs, p.labels, f.speaker)
			if err != nil {
				return nil, err
			}
			h = narrowed
		}
		if h.SegmentSeq == nil {
			seq, ok, err := s.resolveSemanticHitSegmentSeq(ctx, qr, h)
			if err != nil {
				return nil, err
			}
			if ok {
				h.SegmentSeq = new(seq)
			}
		}
		hits[i] = h
	}
	sortHitsByExactScore(hits)
	return hits, nil
}

func (s *Searcher) resolveSemanticHitSegmentSeq(ctx context.Context, qr queryRower, h Hit) (int, bool, error) {
	rows, err := qr.QueryContext(ctx, `
		SELECT seq, start_ms, end_ms, speaker_label
		FROM transcript_segments
		WHERE session_id = ?
		  AND start_ms <= ?
		  AND end_ms >= ?
		ORDER BY seq ASC, id ASC
	`, h.SessionID, h.EndMs, h.StartMs)
	if err != nil {
		return 0, false, fmt.Errorf("resolve semantic hit segment seq: %w", err)
	}
	defer rows.Close()

	var (
		bestSeq  int
		bestRank int
	)
	for rows.Next() {
		var (
			segSeq   int
			sMs, eMs int64
			lbl      string
		)
		if err := rows.Scan(&segSeq, &sMs, &eMs, &lbl); err != nil {
			return 0, false, fmt.Errorf("scan semantic hit segment seq: %w", err)
		}
		if !rangesOverlap(h.StartMs, h.EndMs, sMs, eMs) {
			continue
		}
		rank := 1
		sameSpeaker := h.SpeakerLabel != "" && lbl == h.SpeakerLabel
		sameStart := sMs == h.StartMs
		switch {
		case sameSpeaker && sameStart:
			return segSeq, true, nil
		case sameSpeaker:
			rank = 3
		case sameStart:
			rank = 2
		}
		if rank > bestRank {
			bestRank = rank
			bestSeq = segSeq
		}
	}
	if err := rows.Err(); err != nil {
		return 0, false, fmt.Errorf("iterate semantic hit segment seq: %w", err)
	}
	return bestSeq, bestRank > 0, nil
}

type scoredChunkDetail struct {
	sessionID     string
	startMs       int64
	endMs         int64
	speakerLabels []string
	text          string
	score         float64
}

func (s *Searcher) loadAndExactScoreChunks(ctx context.Context, qr queryRower, qNorm []float32, wantModel string, wantDim int, cands []vectorCandidate) (map[string]scoredChunkDetail, error) {
	if len(cands) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(cands))
	args := make([]any, len(cands))
	for i, c := range cands {
		placeholders[i] = "?"
		args[i] = c.chunkID
	}
	query := `
		SELECT id, session_id, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob
		FROM semantic_chunks
		WHERE id IN (` + strings.Join(placeholders, ",") + `)`
	rows, err := qr.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("load matched chunk details: %w", err)
	}
	defer rows.Close()

	details := make(map[string]scoredChunkDetail, len(cands))
	for rows.Next() {
		var (
			chunkID      string
			sessionID    string
			startMs      int64
			endMs        int64
			speakersJSON string
			text         string
			model        string
			dim          int
			blob         []byte
		)
		if err := rows.Scan(&chunkID, &sessionID, &startMs, &endMs, &speakersJSON, &text, &model, &dim, &blob); err != nil {
			return nil, fmt.Errorf("scan matched chunk detail: %w", err)
		}
		if dim != wantDim {
			continue
		}
		if wantModel != "" && model != "" && model != wantModel {
			continue
		}
		exactScore, ok := CosineSimilarityNormalizedBlob(qNorm, blob)
		if !ok {
			continue
		}
		details[chunkID] = scoredChunkDetail{
			sessionID:     sessionID,
			startMs:       startMs,
			endMs:         endMs,
			speakerLabels: parseSpeakerLabelsJSON(speakersJSON),
			text:          text,
			score:         exactScore,
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate matched chunk details: %w", err)
	}
	return details, nil
}

func (s *Searcher) narrowMultiSpeakerHit(ctx context.Context, qr queryRower, h Hit, cs *cachedSession, chunkLabels []string, wantSpeaker string) (Hit, error) {
	matchedLabels := matchingChunkSpeakerLabels(cs, chunkLabels, wantSpeaker)
	if len(matchedLabels) == 0 {
		return h, nil
	}

	placeholders := make([]string, len(matchedLabels))
	args := make([]any, 0, len(matchedLabels)+3)
	args = append(args, h.SessionID, h.EndMs, h.StartMs)
	for i, lbl := range matchedLabels {
		placeholders[i] = "?"
		args = append(args, lbl)
	}

	query := `
		SELECT seq, speaker_label, start_ms, end_ms, COALESCE(NULLIF(corrected_text, ''), text)
		FROM transcript_segments
		WHERE session_id = ?
		  AND start_ms <= ?
		  AND end_ms >= ?
		  AND speaker_label IN (` + strings.Join(placeholders, ",") + `)
		ORDER BY seq ASC, id ASC
	`
	rows, err := qr.QueryContext(ctx, query, args...)
	if err != nil {
		return h, fmt.Errorf("narrow multi-speaker semantic hit: %w", err)
	}
	defer rows.Close()

	var (
		firstSeg = true
		firstSeq int
		minStart int64
		maxEnd   int64
		firstLbl string
		segTexts []string
	)
	for rows.Next() {
		var (
			segSeq   int
			lbl      string
			sMs, eMs int64
			segText  string
		)
		if err := rows.Scan(&segSeq, &lbl, &sMs, &eMs, &segText); err != nil {
			return h, fmt.Errorf("scan narrowed segment: %w", err)
		}
		if !rangesOverlap(h.StartMs, h.EndMs, sMs, eMs) {
			continue
		}
		if firstSeg {
			firstSeq = segSeq
			minStart = sMs
			maxEnd = eMs
			firstLbl = lbl
			firstSeg = false
		} else {
			if sMs < minStart {
				minStart = sMs
			}
			if eMs > maxEnd {
				maxEnd = eMs
			}
		}
		if t := strings.TrimSpace(segText); t != "" {
			segTexts = append(segTexts, t)
		}
	}
	if err := rows.Err(); err != nil {
		return h, fmt.Errorf("iterate narrowed segments: %w", err)
	}

	if !firstSeg && len(segTexts) > 0 {
		h.SegmentSeq = new(firstSeq)
		h.StartMs = minStart
		h.EndMs = maxEnd
		h.StartAt = db.ComputeWallClockRFC3339(h.StartedAt, minStart)
		h.EndAt = db.ComputeWallClockRFC3339(h.StartedAt, maxEnd)
		h.SpeakerLabel = firstLbl
		h.Speaker = resolveSpeakerDisplay(cs, firstLbl)
		h.Snippet = strings.Join(segTexts, "\n")
		return h, nil
	}

	h.Snippet = filterChunkLinesBySpeaker(h.Snippet, cs, matchedLabels)
	return h, nil
}

func filterChunkLinesBySpeaker(snippet string, cs *cachedSession, matchedLabels []string) string {
	var prefixes []string
	for _, lbl := range matchedLabels {
		prefixes = append(prefixes, lbl+":")
		if dn := resolveSpeakerDisplay(cs, lbl); dn != "" && dn != lbl {
			prefixes = append(prefixes, dn+":")
		}
	}
	var keptLines []string
	for line := range strings.SplitSeq(snippet, "\n") {
		trimmed := strings.TrimSpace(line)
		for _, pfx := range prefixes {
			if strings.HasPrefix(trimmed, pfx) {
				keptLines = append(keptLines, trimmed)
				break
			}
		}
	}
	if len(keptLines) > 0 {
		return strings.Join(keptLines, "\n")
	}
	return snippet
}

func appendSessionWhere(sqlBuf *strings.Builder, args *[]any, f compiledFilter) {
	startSub := db.SQLSubsecExpr("s.started_at")
	endSub := db.SQLSubsecExpr("s.ended_at")
	if f.halfOpen {
		if f.hasFrom {
			sqlBuf.WriteString(` AND ((unixepoch(s.ended_at), ` + endSub + `) > (?, ?) OR ((unixepoch(s.ended_at), ` + endSub + `) = (unixepoch(s.started_at), ` + startSub + `) AND (unixepoch(s.started_at), ` + startSub + `) >= (?, ?)))`)
			*args = append(*args, f.fromSec, f.fromFrac, f.fromSec, f.fromFrac)
		}
		if f.hasTo {
			sqlBuf.WriteString(` AND (unixepoch(s.started_at), ` + startSub + `) < (?, ?)`)
			*args = append(*args, f.toSec, f.toFrac)
		}
	} else {
		if f.hasFrom {
			sqlBuf.WriteString(` AND (unixepoch(s.ended_at), ` + endSub + `) >= (?, ?)`)
			*args = append(*args, f.fromSec, f.fromFrac)
		}
		if f.hasTo {
			sqlBuf.WriteString(` AND (unixepoch(s.started_at), ` + startSub + `) <= (?, ?)`)
			*args = append(*args, f.toSec, f.toFrac)
		}
	}
	if f.sourceType != "" {
		sqlBuf.WriteString(` AND s.source_type = ?`)
		*args = append(*args, f.sourceType)
	}
	if f.sourceApp != "" {
		if strings.EqualFold(f.sourceApp, "unknown") {
			sqlBuf.WriteString(` AND (TRIM(s.source_app) = '' OR LOWER(TRIM(s.source_app)) = 'unknown')`)
		} else {
			sqlBuf.WriteString(` AND s.source_app = ?`)
			*args = append(*args, f.sourceApp)
		}
	}
	if f.kind != "" {
		sqlBuf.WriteString(` AND s.kind = ?`)
		*args = append(*args, f.kind)
	} else if !f.includeNoise {
		sqlBuf.WriteString(` AND s.kind != ?`)
		*args = append(*args, db.SessionKindMediaOrNoise)
	}
	if f.onlyDuplicates {
		sqlBuf.WriteString(` AND s.duplicate_of_session_id != ''`)
	} else if !f.includeDuplicates {
		sqlBuf.WriteString(` AND s.duplicate_of_session_id = ''`)
	}
}

func appendSegmentSpeakerWhere(sqlBuf *strings.Builder, args *[]any, f compiledFilter) {
	if f.speaker == "" {
		return
	}
	switch f.speaker {
	case stats.SelfSpeakerLabel, stats.SelfDisplayName:
		sqlBuf.WriteString(` AND (ts.speaker_label = ? OR EXISTS(SELECT 1 FROM speakers spk WHERE spk.id = ss.speaker_id AND spk.is_self = 1))`)
		*args = append(*args, stats.SelfSpeakerLabel)
	default:
		sqlBuf.WriteString(` AND (ts.speaker_label = ? OR ss.display_name = ? OR ss.speaker_id = ? OR EXISTS(SELECT 1 FROM speakers spk WHERE spk.id = ss.speaker_id AND spk.display_name = ?))`)
		*args = append(*args, f.speaker, f.speaker, f.speaker, f.speaker)
	}
}

func appendSessionSpeakerWhere(sqlBuf *strings.Builder, args *[]any, f compiledFilter) {
	if f.speaker == "" {
		return
	}
	switch f.speaker {
	case stats.SelfSpeakerLabel, stats.SelfDisplayName:
		sqlBuf.WriteString(` AND (EXISTS(SELECT 1 FROM session_speakers ss LEFT JOIN speakers spk ON spk.id = ss.speaker_id WHERE ss.session_id = s.id AND (ss.speaker_label = ? OR spk.is_self = 1)) OR EXISTS(SELECT 1 FROM transcript_segments ts WHERE ts.session_id = s.id AND ts.speaker_label = ?))`)
		*args = append(*args, stats.SelfSpeakerLabel, stats.SelfSpeakerLabel)
	default:
		sqlBuf.WriteString(` AND (EXISTS(SELECT 1 FROM session_speakers ss LEFT JOIN speakers spk ON spk.id = ss.speaker_id WHERE ss.session_id = s.id AND (ss.speaker_label = ? OR ss.display_name = ? OR ss.speaker_id = ? OR spk.display_name = ?)) OR EXISTS(SELECT 1 FROM transcript_segments ts WHERE ts.session_id = s.id AND ts.speaker_label = ?))`)
		*args = append(*args, f.speaker, f.speaker, f.speaker, f.speaker, f.speaker)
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
	isSessionMeta := make([]bool, len(ftsHits))
	metaMerged := make([]bool, len(ftsHits))
	for rank, h := range ftsHits {
		h.Score = rrfScale / (rrfK + float64(rank+1))
		h.MatchType = "fts"
		isSessionMeta[rank] = h.SegmentSeq == nil
		fused = append(fused, h)
	}

	for rank, sh := range semHits {
		semContribution := rrfScale / (rrfK + float64(rank+1))
		if sh.Score > 0 {
			semContribution += sh.Score * 1e-4
		}

		merged := false
		for i := range fused {
			if fused[i].SessionID != sh.SessionID {
				continue
			}
			if i < len(isSessionMeta) && isSessionMeta[i] {
				if !metaMerged[i] {
					fused[i].Score += semContribution
					fused[i].MatchType = "hybrid"
					fused[i].StartMs = sh.StartMs
					fused[i].EndMs = sh.EndMs
					fused[i].StartAt = sh.StartAt
					fused[i].EndAt = sh.EndAt
					fused[i].SegmentSeq = sh.SegmentSeq
					if fused[i].Speaker == "" {
						fused[i].Speaker = sh.Speaker
					}
					if fused[i].SpeakerLabel == "" {
						fused[i].SpeakerLabel = sh.SpeakerLabel
					}
					metaMerged[i] = true
					merged = true
					break
				}
				if fused[i].EndMs > fused[i].StartMs && rangesOverlap(fused[i].StartMs, fused[i].EndMs, sh.StartMs, sh.EndMs) {
					merged = true
					break
				}
				continue
			}
			if rangesOverlap(fused[i].StartMs, fused[i].EndMs, sh.StartMs, sh.EndMs) {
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
	if aStart == aEnd && bStart == bEnd {
		return aStart == bStart
	}
	if aStart == aEnd {
		return aStart >= bStart && aStart < bEnd
	}
	if bStart == bEnd {
		return bStart >= aStart && bStart < aEnd
	}
	return aStart < bEnd && bStart < aEnd
}
