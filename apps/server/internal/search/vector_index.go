package search

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	json "encoding/json/v2"
	"fmt"
	"math"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/stats"
)

type dbFingerprint struct {
	chunkCount   int64
	chunkMaxID   int64
	sessionCount int64
	sessionMaxUp string
	speakerCount int64
	speakerMaxUp string
}

type cachedSession struct {
	id           string
	title        string
	startedAt    string
	endedAt      string
	startUnix    float64
	endUnix      float64
	sourceType   string
	sourceApp    string
	displayNames map[string]string
}

type vectorIndex struct {
	mu          sync.RWMutex
	fingerprint dbFingerprint
	loaded      bool

	dim           int
	chunkCount    int
	vecsQ         []int8    // flat symmetric-quantized unit vectors: chunkCount * dim (4x smaller than float32)
	vecScales     []float32 // per-vector dequantization scale: maxAbs / 127
	chunkRowIDs   []int64
	chunkSessIdx  []uint32
	chunkStartMs  []int64
	chunkEndMs    []int64
	chunkSpeakers [][]string
	sessions      []cachedSession
	sessionByID   map[string]uint32
	hasAnyVectors bool
}

type scoredChunk struct {
	slotIdx int
	score   float32
}

type vectorCandidate struct {
	rowID        int64
	sessionIdx   uint32
	startMs      int64
	endMs        int64
	speakerLabel string
	score        float64
}

func (idx *vectorIndex) readFingerprint(ctx context.Context, r *sql.DB) (dbFingerprint, error) {
	var fp dbFingerprint
	err := r.QueryRowContext(ctx, `
		SELECT
			(SELECT COUNT(*) FROM semantic_chunks),
			(SELECT COALESCE(MAX(rowid), 0) FROM semantic_chunks),
			(SELECT COUNT(*) FROM sessions),
			(SELECT COALESCE(MAX(updated_at), '') FROM sessions),
			(SELECT COUNT(*) FROM session_speakers),
			(SELECT COALESCE(MAX(updated_at), '') FROM session_speakers)
	`).Scan(
		&fp.chunkCount, &fp.chunkMaxID,
		&fp.sessionCount, &fp.sessionMaxUp,
		&fp.speakerCount, &fp.speakerMaxUp,
	)
	if err != nil {
		return dbFingerprint{}, fmt.Errorf("read vector index fingerprint: %w", err)
	}
	return fp, nil
}

func (idx *vectorIndex) hasEmbeddedChunks(ctx context.Context, store *db.Store) (bool, error) {
	fp, err := idx.readFingerprint(ctx, store.Reader())
	if err != nil {
		return false, err
	}
	if fp.chunkCount == 0 {
		return false, nil
	}
	idx.mu.RLock()
	if idx.loaded && idx.fingerprint == fp {
		has := idx.hasAnyVectors
		idx.mu.RUnlock()
		return has, nil
	}
	idx.mu.RUnlock()

	var exists bool
	err = store.Reader().QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM semantic_chunks
			WHERE embedding_blob IS NOT NULL AND embedding_dim > 0
			LIMIT 1
		)
	`).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check embedded chunks: %w", err)
	}
	return exists, nil
}

func (idx *vectorIndex) ensureFresh(ctx context.Context, store *db.Store, wantDim int) (bool, error) {
	if wantDim <= 0 {
		return false, nil
	}
	fp, err := idx.readFingerprint(ctx, store.Reader())
	if err != nil {
		return false, err
	}

	idx.mu.RLock()
	if idx.loaded && idx.fingerprint == fp && idx.dim == wantDim {
		has := idx.hasAnyVectors
		idx.mu.RUnlock()
		return has, nil
	}
	idx.mu.RUnlock()

	idx.mu.Lock()
	defer idx.mu.Unlock()

	if idx.loaded && idx.fingerprint == fp && idx.dim == wantDim {
		return idx.hasAnyVectors, nil
	}

	needChunks := !idx.loaded || idx.dim != wantDim || idx.fingerprint.chunkCount != fp.chunkCount || idx.fingerprint.chunkMaxID != fp.chunkMaxID
	needSessions := !idx.loaded ||
		idx.fingerprint.sessionCount != fp.sessionCount ||
		idx.fingerprint.sessionMaxUp != fp.sessionMaxUp ||
		idx.fingerprint.speakerCount != fp.speakerCount ||
		idx.fingerprint.speakerMaxUp != fp.speakerMaxUp ||
		needChunks

	if needSessions {
		sessions, sessionByID, err := loadSessionMeta(ctx, store.Reader())
		if err != nil {
			return false, err
		}
		idx.sessions = sessions
		idx.sessionByID = sessionByID
	}

	if needChunks {
		if err := idx.reloadChunksLocked(ctx, store.Reader(), fp.chunkCount, wantDim); err != nil {
			return false, err
		}
	}

	idx.fingerprint = fp
	idx.loaded = true
	return idx.hasAnyVectors, nil
}

func loadSessionMeta(ctx context.Context, r *sql.DB) ([]cachedSession, map[string]uint32, error) {
	rows, err := r.QueryContext(ctx, `
		SELECT id, title, started_at, ended_at, source_type, source_app
		FROM sessions
		ORDER BY id ASC
	`)
	if err != nil {
		return nil, nil, fmt.Errorf("load sessions for vector index: %w", err)
	}
	defer rows.Close()

	var sessions []cachedSession
	byID := make(map[string]uint32)
	for rows.Next() {
		var cs cachedSession
		if err := rows.Scan(&cs.id, &cs.title, &cs.startedAt, &cs.endedAt, &cs.sourceType, &cs.sourceApp); err != nil {
			return nil, nil, fmt.Errorf("scan session meta: %w", err)
		}
		if st, ok := parseRFC3339Unix(cs.startedAt); ok {
			cs.startUnix = st
		}
		if et, ok := parseRFC3339Unix(cs.endedAt); ok {
			cs.endUnix = et
		} else {
			cs.endUnix = cs.startUnix
		}
		byID[cs.id] = uint32(len(sessions))
		sessions = append(sessions, cs)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate session meta: %w", err)
	}

	spRows, err := r.QueryContext(ctx, `
		SELECT session_id, speaker_label, display_name
		FROM session_speakers
	`)
	if err != nil {
		return nil, nil, fmt.Errorf("load session speakers for vector index: %w", err)
	}
	defer spRows.Close()

	for spRows.Next() {
		var sessID, label, displayName string
		if err := spRows.Scan(&sessID, &label, &displayName); err != nil {
			return nil, nil, fmt.Errorf("scan session speaker meta: %w", err)
		}
		sIdx, ok := byID[sessID]
		if !ok {
			continue
		}
		if displayName != "" {
			cs := &sessions[sIdx]
			if cs.displayNames == nil {
				cs.displayNames = make(map[string]string)
			}
			cs.displayNames[label] = displayName
		}
	}
	if err := spRows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate session speaker meta: %w", err)
	}

	return sessions, byID, nil
}

func (idx *vectorIndex) reloadChunksLocked(ctx context.Context, r *sql.DB, estimatedCount int64, wantDim int) error {
	if estimatedCount == 0 || wantDim <= 0 {
		idx.dim = wantDim
		idx.chunkCount = 0
		idx.vecsQ = nil
		idx.vecScales = nil
		idx.chunkRowIDs = nil
		idx.chunkSessIdx = nil
		idx.chunkStartMs = nil
		idx.chunkEndMs = nil
		idx.chunkSpeakers = nil
		idx.hasAnyVectors = false
		return nil
	}

	neededElems := int(estimatedCount) * wantDim
	if cap(idx.vecsQ) >= neededElems {
		idx.vecsQ = idx.vecsQ[:0]
	} else {
		idx.vecsQ = nil
		idx.vecsQ = make([]int8, 0, neededElems)
	}

	scales := make([]float32, 0, estimatedCount)
	rowIDs := make([]int64, 0, estimatedCount)
	sessIdxs := make([]uint32, 0, estimatedCount)
	startMs := make([]int64, 0, estimatedCount)
	endMs := make([]int64, 0, estimatedCount)
	speakers := make([][]string, 0, estimatedCount)

	speakerIntern := make(map[string][]string, 64)

	rows, err := r.QueryContext(ctx, `
		SELECT rowid, session_id, start_ms, end_ms, speaker_labels_json, embedding_blob
		FROM semantic_chunks
		WHERE embedding_blob IS NOT NULL AND embedding_dim = ?
		ORDER BY rowid ASC
	`, wantDim)
	if err != nil {
		return fmt.Errorf("load semantic chunk vectors: %w", err)
	}
	defer rows.Close()

	vecF32 := make([]float32, wantDim)
	vecQ := make([]int8, wantDim)
	for rows.Next() {
		var (
			rowID        int64
			sessID       string
			sMs          int64
			eMs          int64
			speakersJSON string
			blob         sql.RawBytes
		)
		if err := rows.Scan(&rowID, &sessID, &sMs, &eMs, &speakersJSON, &blob); err != nil {
			return fmt.Errorf("scan semantic chunk vector: %w", err)
		}
		sIdx, ok := idx.sessionByID[sessID]
		if !ok {
			continue
		}
		scale, ok := decodeNormalizeQuantizeFloat32Blob(blob, vecF32, vecQ)
		if !ok {
			continue
		}
		idx.vecsQ = append(idx.vecsQ, vecQ...)
		scales = append(scales, scale)
		rowIDs = append(rowIDs, rowID)
		sessIdxs = append(sessIdxs, sIdx)
		startMs = append(startMs, sMs)
		endMs = append(endMs, eMs)

		labels, ok := speakerIntern[speakersJSON]
		if !ok {
			labels = parseSpeakerLabelsJSON(speakersJSON)
			speakerIntern[speakersJSON] = labels
		}
		speakers = append(speakers, labels)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate semantic chunk vectors: %w", err)
	}

	idx.dim = wantDim
	idx.chunkCount = len(rowIDs)
	idx.vecScales = scales
	idx.chunkRowIDs = rowIDs
	idx.chunkSessIdx = sessIdxs
	idx.chunkStartMs = startMs
	idx.chunkEndMs = endMs
	idx.chunkSpeakers = speakers
	idx.hasAnyVectors = idx.chunkCount > 0
	return nil
}

func (idx *vectorIndex) search(qNorm []float32, f compiledFilter, topK int) []vectorCandidate {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	if !idx.hasAnyVectors || idx.chunkCount == 0 || len(qNorm) != idx.dim {
		return nil
	}

	sessionCount := len(idx.sessions)
	sessionAllowed := make([]bool, sessionCount)
	anySessionAllowed := false
	for i := range sessionCount {
		cs := &idx.sessions[i]
		if f.hasFrom && cs.endUnix < f.fromUnix {
			continue
		}
		if f.hasTo && cs.startUnix > f.toUnix {
			continue
		}
		if f.sourceType != "" && cs.sourceType != f.sourceType {
			continue
		}
		if f.sourceApp != "" && cs.sourceApp != f.sourceApp {
			continue
		}
		sessionAllowed[i] = true
		anySessionAllowed = true
	}
	if !anySessionAllowed {
		return nil
	}

	qQ, qScale := quantizeUnitFloat32(qNorm)
	if qScale == 0 {
		return nil
	}

	n := idx.chunkCount
	dim := idx.dim
	workers := min(max(1, runtime.GOMAXPROCS(0)), 4)
	if n < 4096 {
		workers = 1
	}

	scanRange := func(lo, hi int) []scoredChunk {
		best := make([]scoredChunk, 0, topK+1)
		minScore := float32(0)
		for i := lo; i < hi; i++ {
			sIdx := idx.chunkSessIdx[i]
			if !sessionAllowed[sIdx] {
				continue
			}
			if f.speaker != "" && !chunkMatchesSpeaker(&idx.sessions[sIdx], idx.chunkSpeakers[i], f.speaker) {
				continue
			}
			base := i * dim
			dot := dotInt8(qQ, idx.vecsQ[base:base+dim])
			if dot <= 0 {
				continue
			}
			sim := float32(dot) * qScale * idx.vecScales[i]
			if len(best) == topK && sim <= minScore {
				continue
			}
			best = insertTopK(best, scoredChunk{slotIdx: i, score: sim}, topK)
			if len(best) == topK {
				minScore = best[len(best)-1].score
			}
		}
		return best
	}

	var merged []scoredChunk
	if workers == 1 {
		merged = scanRange(0, n)
	} else {
		partials := make([][]scoredChunk, workers)
		chunkPerWorker := (n + workers - 1) / workers
		var wg sync.WaitGroup
		for w := range workers {
			lo := w * chunkPerWorker
			hi := min(n, lo+chunkPerWorker)
			if lo >= hi {
				continue
			}
			wg.Go(func() {
				partials[w] = scanRange(lo, hi)
			})
		}
		wg.Wait()
		for _, p := range partials {
			for _, sc := range p {
				merged = insertTopK(merged, sc, topK)
			}
		}
	}

	out := make([]vectorCandidate, len(merged))
	for i, sc := range merged {
		slot := sc.slotIdx
		sIdx := idx.chunkSessIdx[slot]
		lbl := pickChunkSpeakerLabel(&idx.sessions[sIdx], idx.chunkSpeakers[slot], f.speaker)
		out[i] = vectorCandidate{
			rowID:        idx.chunkRowIDs[slot],
			sessionIdx:   sIdx,
			startMs:      idx.chunkStartMs[slot],
			endMs:        idx.chunkEndMs[slot],
			speakerLabel: lbl,
			score:        float64(sc.score),
		}
	}
	return out
}

func (idx *vectorIndex) sessionSnapshot(sessionIdx uint32) (cachedSession, bool) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	if int(sessionIdx) >= len(idx.sessions) {
		return cachedSession{}, false
	}
	return idx.sessions[sessionIdx], true
}

func insertTopK(best []scoredChunk, item scoredChunk, k int) []scoredChunk {
	pos := len(best)
	for pos > 0 && (item.score > best[pos-1].score || (item.score == best[pos-1].score && item.slotIdx < best[pos-1].slotIdx)) {
		pos--
	}
	if pos >= k {
		return best
	}
	if len(best) < k {
		best = append(best, scoredChunk{})
	}
	copy(best[pos+1:], best[pos:])
	best[pos] = item
	return best
}

func chunkMatchesSpeaker(cs *cachedSession, labels []string, want string) bool {
	isSelfQuery := want == stats.SelfSpeakerLabel || want == stats.SelfDisplayName
	for _, lbl := range labels {
		if lbl == want {
			return true
		}
		if isSelfQuery && lbl == stats.SelfSpeakerLabel {
			return true
		}
		if cs.displayNames != nil {
			if dn := cs.displayNames[lbl]; dn == want || (isSelfQuery && (dn == stats.SelfDisplayName || dn == stats.SelfSpeakerLabel)) {
				return true
			}
		}
	}
	return false
}

func pickChunkSpeakerLabel(cs *cachedSession, labels []string, want string) string {
	if len(labels) == 0 {
		return ""
	}
	if want != "" {
		isSelfQuery := want == stats.SelfSpeakerLabel || want == stats.SelfDisplayName
		for _, lbl := range labels {
			if lbl == want || (isSelfQuery && lbl == stats.SelfSpeakerLabel) {
				return lbl
			}
			if cs.displayNames != nil {
				if dn := cs.displayNames[lbl]; dn == want || (isSelfQuery && (dn == stats.SelfDisplayName || dn == stats.SelfSpeakerLabel)) {
					return lbl
				}
			}
		}
	}
	return labels[0]
}

func resolveSpeakerDisplay(cs *cachedSession, label string) string {
	if cs != nil && cs.displayNames != nil {
		if dn := cs.displayNames[label]; dn != "" {
			return dn
		}
	}
	return label
}

func parseSpeakerLabelsJSON(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return nil
	}
	var labels []string
	if err := json.Unmarshal([]byte(trimmed), &labels); err != nil {
		return nil
	}
	return slices.Clip(labels)
}

func parseRFC3339Unix(raw string) (float64, bool) {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil {
		return 0, false
	}
	return float64(t.UTC().UnixNano()) / 1e9, true
}

func decodeNormalizeQuantizeFloat32Blob(blob []byte, f32Buf []float32, qBuf []int8) (float32, bool) {
	dim := len(f32Buf)
	if dim == 0 || len(blob) != dim*4 || len(qBuf) != dim {
		return 0, false
	}
	var sumSq float64
	for i := range dim {
		v := math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4 : i*4+4]))
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return 0, false
		}
		f32Buf[i] = v
		sumSq += float64(v) * float64(v)
	}
	if sumSq <= 0 {
		return 0, false
	}
	invNorm := float32(1.0 / math.Sqrt(sumSq))
	var maxAbs float32
	for i := range dim {
		u := f32Buf[i] * invNorm
		f32Buf[i] = u
		a := u
		if a < 0 {
			a = -a
		}
		if a > maxAbs {
			maxAbs = a
		}
	}
	if maxAbs <= 0 {
		return 0, false
	}
	scale := maxAbs / 127.0
	invScale := 127.0 / maxAbs
	for i := range dim {
		q := int32(math.Round(float64(f32Buf[i] * invScale)))
		if q > 127 {
			q = 127
		} else if q < -127 {
			q = -127
		}
		qBuf[i] = int8(q)
	}
	return scale, true
}

func quantizeUnitFloat32(unitVec []float32) ([]int8, float32) {
	var maxAbs float32
	for _, v := range unitVec {
		a := v
		if a < 0 {
			a = -a
		}
		if a > maxAbs {
			maxAbs = a
		}
	}
	if maxAbs <= 0 {
		return nil, 0
	}
	scale := maxAbs / 127.0
	invScale := 127.0 / maxAbs
	out := make([]int8, len(unitVec))
	for i, v := range unitVec {
		q := int32(math.Round(float64(v * invScale)))
		if q > 127 {
			q = 127
		} else if q < -127 {
			q = -127
		}
		out[i] = int8(q)
	}
	return out, scale
}

func normalizeFloat32(vec []float32) ([]float32, bool) {
	if len(vec) == 0 {
		return nil, false
	}
	var sumSq float64
	for _, v := range vec {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return nil, false
		}
		sumSq += float64(v) * float64(v)
	}
	if sumSq <= 0 {
		return nil, false
	}
	invNorm := float32(1.0 / math.Sqrt(sumSq))
	out := make([]float32, len(vec))
	for i, v := range vec {
		out[i] = v * invNorm
	}
	return out, true
}

// CosineSimilarityNormalizedBlob computes exact cosine similarity between a pre-normalized
// query vector and a raw little-endian float32 BLOB without allocating per-row slices.
func CosineSimilarityNormalizedBlob(queryNorm []float32, blob []byte) (float64, bool) {
	dim := len(queryNorm)
	if dim == 0 || len(blob) != dim*4 {
		return 0, false
	}
	var dot, normSq float64
	for i := range dim {
		v := float64(math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4 : i*4+4])))
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		dot += float64(queryNorm[i]) * v
		normSq += v * v
	}
	if normSq <= 0 {
		return 0, false
	}
	return dot / math.Sqrt(normSq), true
}

func dotInt8(a, b []int8) int32 {
	n := len(a)
	var s0, s1, s2, s3, s4, s5, s6, s7 int32
	i := 0
	for ; i+7 < n; i += 8 {
		_ = b[i+7]
		s0 += int32(a[i]) * int32(b[i])
		s1 += int32(a[i+1]) * int32(b[i+1])
		s2 += int32(a[i+2]) * int32(b[i+2])
		s3 += int32(a[i+3]) * int32(b[i+3])
		s4 += int32(a[i+4]) * int32(b[i+4])
		s5 += int32(a[i+5]) * int32(b[i+5])
		s6 += int32(a[i+6]) * int32(b[i+6])
		s7 += int32(a[i+7]) * int32(b[i+7])
	}
	sum := (s0 + s1) + (s2 + s3) + (s4 + s5) + (s6 + s7)
	for ; i < n; i++ {
		sum += int32(a[i]) * int32(b[i])
	}
	return sum
}

func sortHitsByExactScore(hits []Hit) {
	slices.SortFunc(hits, func(a, b Hit) int {
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		if c := cmp.Compare(a.SessionID, b.SessionID); c != 0 {
			return c
		}
		return cmp.Compare(a.StartMs, b.StartMs)
	})
}
