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

const maxCachedSlabs = 4

type indexVersion struct {
	chunkVersion int64
	metaVersion  int64
}

type slabKey struct {
	model string
	dim   int
}

type cachedSession struct {
	id                   string
	title                string
	kind                 string
	selfParticipated     bool
	duplicateOfSessionID string
	startedAt            string
	endedAt              string
	startNano            int64
	endNano              int64
	sourceType           string
	sourceApp            string
	displayNames         map[string]string
	speakerIDs           map[string]string
	selfLabels           map[string]bool
}

func (cs *cachedSession) isSelfLabel(label string) bool {
	if label == stats.SelfSpeakerLabel {
		return true
	}
	return cs != nil && cs.selfLabels != nil && cs.selfLabels[label]
}

type indexSnapshot struct {
	version indexVersion
	key     slabKey

	chunkCount    int
	vecsQ         []int8
	vecScales     []float32
	chunkIDBuf    string
	chunkIDOffs   []uint32
	chunkSessIdx  []uint32
	chunkStartMs  []int64
	chunkEndMs    []int64
	chunkSpeakers [][]string

	sessions      []cachedSession
	sessionByID   map[string]uint32
	hasAnyVectors bool
}

func (s *indexSnapshot) chunkID(slot int) string {
	return s.chunkIDBuf[s.chunkIDOffs[slot]:s.chunkIDOffs[slot+1]]
}

type vectorIndex struct {
	mu sync.RWMutex

	anyVecsKnown   bool
	anyVecsVersion int64
	anyVecs        bool

	slabs     map[slabKey]*indexSnapshot
	slabOrder []slabKey
}

type scoredChunk struct {
	slotIdx int
	score   float32
}

type vectorCandidate struct {
	chunkID      string
	session      cachedSession
	startMs      int64
	endMs        int64
	speakerLabel string
	score        float64
}

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func readIndexVersion(ctx context.Context, q queryRower) (indexVersion, error) {
	var ver indexVersion
	err := q.QueryRowContext(ctx, `
		SELECT chunk_version, meta_version
		FROM search_index_state
		WHERE id = 1
	`).Scan(&ver.chunkVersion, &ver.metaVersion)
	if err != nil {
		return indexVersion{}, fmt.Errorf("read search index state: %w", err)
	}
	return ver, nil
}

func (idx *vectorIndex) hasEmbeddedChunks(ctx context.Context, store *db.Store) (bool, error) {
	ver, err := readIndexVersion(ctx, store.Reader())
	if err != nil {
		return false, err
	}

	idx.mu.RLock()
	if idx.anyVecsKnown && idx.anyVecsVersion == ver.chunkVersion {
		has := idx.anyVecs
		idx.mu.RUnlock()
		return has, nil
	}
	idx.mu.RUnlock()

	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, fmt.Errorf("begin read tx for embedded chunks check: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	snapVer, err := readIndexVersion(ctx, tx)
	if err != nil {
		return false, err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM semantic_chunks
			WHERE embedding_blob IS NOT NULL AND embedding_dim > 0
			LIMIT 1
		)
	`).Scan(&exists); err != nil {
		return false, fmt.Errorf("check embedded chunks: %w", err)
	}

	idx.mu.Lock()
	if !idx.anyVecsKnown || snapVer.chunkVersion >= idx.anyVecsVersion {
		idx.anyVecsKnown = true
		idx.anyVecsVersion = snapVer.chunkVersion
		idx.anyVecs = exists
	}
	idx.mu.Unlock()

	return exists, nil
}

func (idx *vectorIndex) ensureFresh(ctx context.Context, store *db.Store, wantModel string, wantDim int) (*indexSnapshot, error) {
	if wantDim <= 0 {
		return nil, nil
	}
	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin read tx for vector index refresh: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return idx.ensureFreshInTx(ctx, tx, wantModel, wantDim)
}

func (idx *vectorIndex) ensureFreshInTx(ctx context.Context, tx *sql.Tx, wantModel string, wantDim int) (*indexSnapshot, error) {
	if wantDim <= 0 {
		return nil, nil
	}
	key := slabKey{model: wantModel, dim: wantDim}

	snapVer, err := readIndexVersion(ctx, tx)
	if err != nil {
		return nil, err
	}

	idx.mu.RLock()
	if snap := idx.slabs[key]; snap != nil && snap.version == snapVer {
		idx.mu.RUnlock()
		return snap, nil
	}
	idx.mu.RUnlock()

	idx.mu.Lock()
	defer idx.mu.Unlock()

	prev := idx.slabs[key]
	if prev != nil && prev.version == snapVer {
		return prev, nil
	}

	sessions, sessionByID, err := loadSessionMeta(ctx, tx)
	if err != nil {
		return nil, err
	}

	var next *indexSnapshot
	if prev != nil && prev.version.chunkVersion == snapVer.chunkVersion {
		if remapped, ok := remapChunkSessions(prev, sessions, sessionByID); ok {
			next = &indexSnapshot{
				version:       snapVer,
				key:           key,
				chunkCount:    prev.chunkCount,
				vecsQ:         prev.vecsQ,
				vecScales:     prev.vecScales,
				chunkIDBuf:    prev.chunkIDBuf,
				chunkIDOffs:   prev.chunkIDOffs,
				chunkSessIdx:  remapped,
				chunkStartMs:  prev.chunkStartMs,
				chunkEndMs:    prev.chunkEndMs,
				chunkSpeakers: prev.chunkSpeakers,
				sessions:      sessions,
				sessionByID:   sessionByID,
				hasAnyVectors: prev.hasAnyVectors,
			}
		}
	}
	if next == nil {
		next, err = loadChunkSnapshot(ctx, tx, snapVer, key, sessions, sessionByID)
		if err != nil {
			return nil, err
		}
	}

	if prev == nil || snapVer.chunkVersion > prev.version.chunkVersion || (snapVer.chunkVersion == prev.version.chunkVersion && snapVer.metaVersion >= prev.version.metaVersion) {
		idx.putSlabLocked(key, next)
	}
	return next, nil
}

func (idx *vectorIndex) putSlabLocked(key slabKey, snap *indexSnapshot) {
	if idx.slabs == nil {
		idx.slabs = make(map[slabKey]*indexSnapshot)
	}
	if _, exists := idx.slabs[key]; !exists {
		if len(idx.slabOrder) >= maxCachedSlabs {
			evictKey := idx.slabOrder[0]
			idx.slabOrder = idx.slabOrder[1:]
			delete(idx.slabs, evictKey)
		}
		idx.slabOrder = append(idx.slabOrder, key)
	} else {
		if pos := slices.Index(idx.slabOrder, key); pos >= 0 {
			idx.slabOrder = append(idx.slabOrder[:pos], idx.slabOrder[pos+1:]...)
			idx.slabOrder = append(idx.slabOrder, key)
		}
	}
	idx.slabs[key] = snap
}

func remapChunkSessions(prev *indexSnapshot, newSessions []cachedSession, newByID map[string]uint32) ([]uint32, bool) {
	if prev.chunkCount == 0 {
		return nil, true
	}
	remapped := make([]uint32, prev.chunkCount)
	for i := range prev.chunkCount {
		oldSIdx := int(prev.chunkSessIdx[i])
		if oldSIdx < 0 || oldSIdx >= len(prev.sessions) {
			return nil, false
		}
		newSIdx, ok := newByID[prev.sessions[oldSIdx].id]
		if !ok {
			return nil, false
		}
		remapped[i] = newSIdx
	}
	return remapped, true
}

func loadSessionMeta(ctx context.Context, q queryRower) ([]cachedSession, map[string]uint32, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, title, kind, self_participated, duplicate_of_session_id, started_at, ended_at, source_type, source_app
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
		var (
			cs                  cachedSession
			selfParticipatedInt int
		)
		if err := rows.Scan(&cs.id, &cs.title, &cs.kind, &selfParticipatedInt, &cs.duplicateOfSessionID, &cs.startedAt, &cs.endedAt, &cs.sourceType, &cs.sourceApp); err != nil {
			return nil, nil, fmt.Errorf("scan session meta: %w", err)
		}
		cs.selfParticipated = selfParticipatedInt != 0
		if st, ok := parseRFC3339Nano(cs.startedAt); ok {
			cs.startNano = st
		}
		if et, ok := parseRFC3339Nano(cs.endedAt); ok {
			cs.endNano = et
		} else {
			cs.endNano = cs.startNano
		}
		byID[cs.id] = uint32(len(sessions))
		sessions = append(sessions, cs)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate session meta: %w", err)
	}

	spRows, err := q.QueryContext(ctx, `
		SELECT ss.session_id, ss.speaker_label, ss.display_name, COALESCE(ss.speaker_id, ''), COALESCE(spk.display_name, ''), COALESCE(spk.is_self, 0)
		FROM session_speakers ss
		LEFT JOIN speakers spk ON spk.id = ss.speaker_id
	`)
	if err != nil {
		return nil, nil, fmt.Errorf("load session speakers for vector index: %w", err)
	}
	defer spRows.Close()

	for spRows.Next() {
		var (
			sessID, label, displayName, speakerID, spkDisplayName string
			isSelf                                                int
		)
		if err := spRows.Scan(&sessID, &label, &displayName, &speakerID, &spkDisplayName, &isSelf); err != nil {
			return nil, nil, fmt.Errorf("scan session speaker meta: %w", err)
		}
		sIdx, ok := byID[sessID]
		if !ok {
			continue
		}
		cs := &sessions[sIdx]
		resolvedName := cmp.Or(displayName, spkDisplayName)
		if resolvedName != "" {
			if cs.displayNames == nil {
				cs.displayNames = make(map[string]string)
			}
			cs.displayNames[label] = resolvedName
		}
		if speakerID != "" {
			if cs.speakerIDs == nil {
				cs.speakerIDs = make(map[string]string)
			}
			cs.speakerIDs[label] = speakerID
		}
		if label == stats.SelfSpeakerLabel || isSelf != 0 {
			if cs.selfLabels == nil {
				cs.selfLabels = make(map[string]bool)
			}
			cs.selfLabels[label] = true
		}
	}
	if err := spRows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate session speaker meta: %w", err)
	}

	return sessions, byID, nil
}

func loadChunkSnapshot(
	ctx context.Context,
	q queryRower,
	ver indexVersion,
	key slabKey,
	sessions []cachedSession,
	sessionByID map[string]uint32,
) (*indexSnapshot, error) {
	var (
		estimatedCount int64
		countErr       error
	)
	if key.model != "" {
		countErr = q.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM semantic_chunks
			WHERE embedding_blob IS NOT NULL
			  AND embedding_dim = ?
			  AND (embedding_model = ? OR embedding_model = '')
		`, key.dim, key.model).Scan(&estimatedCount)
	} else {
		countErr = q.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM semantic_chunks
			WHERE embedding_blob IS NOT NULL AND embedding_dim = ?
		`, key.dim).Scan(&estimatedCount)
	}
	if countErr != nil {
		return nil, fmt.Errorf("count matching semantic chunks: %w", countErr)
	}

	if estimatedCount == 0 || key.dim <= 0 {
		return &indexSnapshot{
			version:       ver,
			key:           key,
			sessions:      sessions,
			sessionByID:   sessionByID,
			hasAnyVectors: false,
		}, nil
	}

	vecsQ := make([]int8, 0, int(estimatedCount)*key.dim)
	scales := make([]float32, 0, estimatedCount)
	var idBuf strings.Builder
	idBuf.Grow(int(estimatedCount) * 16)
	idOffs := make([]uint32, 1, estimatedCount+1)
	idOffs[0] = 0
	sessIdxs := make([]uint32, 0, estimatedCount)
	startMs := make([]int64, 0, estimatedCount)
	endMs := make([]int64, 0, estimatedCount)
	speakers := make([][]string, 0, estimatedCount)

	speakerIntern := make(map[string][]string, 64)

	var (
		rows *sql.Rows
		err  error
	)
	if key.model != "" {
		rows, err = q.QueryContext(ctx, `
			SELECT id, session_id, start_ms, end_ms, speaker_labels_json, embedding_blob
			FROM semantic_chunks
			WHERE embedding_blob IS NOT NULL
			  AND embedding_dim = ?
			  AND (embedding_model = ? OR embedding_model = '')
			ORDER BY rowid ASC
		`, key.dim, key.model)
	} else {
		rows, err = q.QueryContext(ctx, `
			SELECT id, session_id, start_ms, end_ms, speaker_labels_json, embedding_blob
			FROM semantic_chunks
			WHERE embedding_blob IS NOT NULL AND embedding_dim = ?
			ORDER BY rowid ASC
		`, key.dim)
	}
	if err != nil {
		return nil, fmt.Errorf("load semantic chunk vectors: %w", err)
	}
	defer rows.Close()

	vecF32 := make([]float32, key.dim)
	vecQ := make([]int8, key.dim)
	for rows.Next() {
		var (
			chunkID      string
			sessID       string
			sMs          int64
			eMs          int64
			speakersJSON string
			blob         sql.RawBytes
		)
		if err := rows.Scan(&chunkID, &sessID, &sMs, &eMs, &speakersJSON, &blob); err != nil {
			return nil, fmt.Errorf("scan semantic chunk vector: %w", err)
		}
		sIdx, ok := sessionByID[sessID]
		if !ok {
			continue
		}
		scale, ok := decodeNormalizeQuantizeFloat32Blob(blob, vecF32, vecQ)
		if !ok {
			continue
		}
		vecsQ = append(vecsQ, vecQ...)
		scales = append(scales, scale)
		idBuf.WriteString(chunkID)
		idOffs = append(idOffs, uint32(idBuf.Len()))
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
		return nil, fmt.Errorf("iterate semantic chunk vectors: %w", err)
	}

	return &indexSnapshot{
		version:       ver,
		key:           key,
		chunkCount:    len(scales),
		vecsQ:         vecsQ,
		vecScales:     scales,
		chunkIDBuf:    idBuf.String(),
		chunkIDOffs:   idOffs,
		chunkSessIdx:  sessIdxs,
		chunkStartMs:  startMs,
		chunkEndMs:    endMs,
		chunkSpeakers: speakers,
		sessions:      sessions,
		sessionByID:   sessionByID,
		hasAnyVectors: len(scales) > 0,
	}, nil
}

func sessionMatchesNonFoldFilters(cs *cachedSession, f compiledFilter) bool {
	if f.halfOpen {
		if f.hasTo && cs.startNano >= f.toNano {
			return false
		}
		if f.hasFrom {
			if cs.endNano > cs.startNano {
				if cs.endNano <= f.fromNano {
					return false
				}
			} else if cs.startNano < f.fromNano {
				return false
			}
		}
	} else {
		if f.hasFrom && cs.endNano < f.fromNano {
			return false
		}
		if f.hasTo && cs.startNano > f.toNano {
			return false
		}
	}
	if f.sourceType != "" && cs.sourceType != f.sourceType {
		return false
	}
	if f.sourceApp != "" {
		if strings.EqualFold(f.sourceApp, "unknown") {
			trimmed := strings.TrimSpace(cs.sourceApp)
			if trimmed != "" && !strings.EqualFold(trimmed, "unknown") {
				return false
			}
		} else if cs.sourceApp != f.sourceApp {
			return false
		}
	}
	return true
}

func (snap *indexSnapshot) search(qNorm []float32, f compiledFilter, topK int) []vectorCandidate {
	if snap == nil || !snap.hasAnyVectors || snap.chunkCount == 0 || len(qNorm) != snap.key.dim {
		return nil
	}

	sessionCount := len(snap.sessions)
	sessionAllowed := make([]bool, sessionCount)
	anySessionAllowed := false
	for i := range sessionCount {
		cs := &snap.sessions[i]
		if !sessionMatchesNonFoldFilters(cs, f) {
			continue
		}
		if f.kind != "" {
			if cs.kind != f.kind {
				continue
			}
		} else if !f.includeNoise && cs.kind == db.SessionKindMediaOrNoise {
			continue
		}
		if f.onlyDuplicates {
			if cs.duplicateOfSessionID == "" {
				continue
			}
		} else if !f.includeDuplicates && cs.duplicateOfSessionID != "" {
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

	n := snap.chunkCount
	dim := snap.key.dim
	workers := min(max(1, runtime.GOMAXPROCS(0)), 4)
	if n < 4096 {
		workers = 1
	}

	scanRange := func(lo, hi int) []scoredChunk {
		best := make([]scoredChunk, 0, topK+1)
		minScore := float32(0)
		for i := lo; i < hi; i++ {
			sIdx := int(snap.chunkSessIdx[i])
			if sIdx < 0 || sIdx >= sessionCount || !sessionAllowed[sIdx] {
				continue
			}
			if f.speaker != "" && !chunkMatchesSpeaker(&snap.sessions[sIdx], snap.chunkSpeakers[i], f.speaker) {
				continue
			}
			base := i * dim
			dot := dotInt8(qQ, snap.vecsQ[base:base+dim])
			if dot <= 0 {
				continue
			}
			sim := float32(dot) * qScale * snap.vecScales[i]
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

	out := make([]vectorCandidate, 0, len(merged))
	for _, sc := range merged {
		slot := sc.slotIdx
		sIdx := int(snap.chunkSessIdx[slot])
		if sIdx < 0 || sIdx >= sessionCount {
			continue
		}
		cs := snap.sessions[sIdx]
		lbl := pickChunkSpeakerLabel(&cs, snap.chunkSpeakers[slot], f.speaker)
		out = append(out, vectorCandidate{
			chunkID:      snap.chunkID(slot),
			session:      cs,
			startMs:      snap.chunkStartMs[slot],
			endMs:        snap.chunkEndMs[slot],
			speakerLabel: lbl,
			score:        float64(sc.score),
		})
	}
	return out
}

type hiddenBucket uint8

const (
	hiddenBucketNone hiddenBucket = iota
	hiddenBucketNoise
	hiddenBucketDuplicate
)

type hiddenVectorCandidate struct {
	chunkID   string
	sessionID string
	bucket    hiddenBucket
}

type hiddenSessionCandGroup struct {
	sessionID string
	bucket    hiddenBucket
	chunkIDs  []string
}

func (snap *indexSnapshot) hiddenSessionCandidates(
	qNorm []float32,
	f compiledFilter,
	wantNoise, wantDup bool,
	alreadyNoise, alreadyDup map[string]struct{},
) []hiddenSessionCandGroup {
	if snap == nil || !snap.hasAnyVectors || snap.chunkCount == 0 || len(qNorm) != snap.key.dim || (!wantNoise && !wantDup) {
		return nil
	}

	sessionCount := len(snap.sessions)
	sessionBucket := make([]hiddenBucket, sessionCount)
	anyHidden := false
	for i := range sessionCount {
		cs := &snap.sessions[i]
		if !sessionMatchesNonFoldFilters(cs, f) {
			continue
		}
		if wantNoise && cs.kind == db.SessionKindMediaOrNoise {
			if _, seen := alreadyNoise[cs.id]; !seen {
				sessionBucket[i] = hiddenBucketNoise
				anyHidden = true
			}
			continue
		}
		if wantDup && cs.duplicateOfSessionID != "" && cs.kind != db.SessionKindMediaOrNoise {
			if f.kind != "" && cs.kind != f.kind {
				continue
			}
			if _, seen := alreadyDup[cs.id]; !seen {
				sessionBucket[i] = hiddenBucketDuplicate
				anyHidden = true
			}
		}
	}
	if !anyHidden {
		return nil
	}

	qQ, qScale := quantizeUnitFloat32(qNorm)
	if qScale == 0 {
		return nil
	}

	bySession := make([][]scoredChunk, sessionCount)
	dim := snap.key.dim
	for i := range snap.chunkCount {
		sIdx := int(snap.chunkSessIdx[i])
		if sIdx < 0 || sIdx >= sessionCount || sessionBucket[sIdx] == hiddenBucketNone {
			continue
		}
		if f.speaker != "" && !chunkMatchesSpeaker(&snap.sessions[sIdx], snap.chunkSpeakers[i], f.speaker) {
			continue
		}
		base := i * dim
		dot := dotInt8(qQ, snap.vecsQ[base:base+dim])
		if dot <= 0 {
			continue
		}
		sim := float32(dot) * qScale * snap.vecScales[i]
		bySession[sIdx] = append(bySession[sIdx], scoredChunk{slotIdx: i, score: sim})
	}

	var out []hiddenSessionCandGroup
	for sIdx, items := range bySession {
		if len(items) == 0 {
			continue
		}
		slices.SortFunc(items, func(a, b scoredChunk) int {
			if c := cmp.Compare(b.score, a.score); c != 0 {
				return c
			}
			return cmp.Compare(a.slotIdx, b.slotIdx)
		})
		ids := make([]string, len(items))
		for i, sc := range items {
			ids[i] = snap.chunkID(sc.slotIdx)
		}
		out = append(out, hiddenSessionCandGroup{
			sessionID: snap.sessions[sIdx].id,
			bucket:    sessionBucket[sIdx],
			chunkIDs:  ids,
		})
	}
	return out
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

func speakerLabelMatchesQuery(cs *cachedSession, lbl, want string) bool {
	if want == "" {
		return true
	}
	if want == stats.SelfSpeakerLabel || want == stats.SelfDisplayName {
		return cs.isSelfLabel(lbl)
	}
	if lbl == want {
		return true
	}
	if cs != nil && cs.displayNames != nil && cs.displayNames[lbl] == want {
		return true
	}
	if cs != nil && cs.speakerIDs != nil && cs.speakerIDs[lbl] == want {
		return true
	}
	return false
}

func chunkMatchesSpeaker(cs *cachedSession, labels []string, want string) bool {
	for _, lbl := range labels {
		if speakerLabelMatchesQuery(cs, lbl, want) {
			return true
		}
	}
	return false
}

func matchingChunkSpeakerLabels(cs *cachedSession, labels []string, want string) []string {
	var matched []string
	for _, lbl := range labels {
		if speakerLabelMatchesQuery(cs, lbl, want) && !slices.Contains(matched, lbl) {
			matched = append(matched, lbl)
		}
	}
	return matched
}

func pickChunkSpeakerLabel(cs *cachedSession, labels []string, want string) string {
	if len(labels) == 0 {
		return ""
	}
	if want != "" {
		for _, lbl := range labels {
			if speakerLabelMatchesQuery(cs, lbl, want) {
				return lbl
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

func parseRFC3339Nano(raw string) (int64, bool) {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil {
		return 0, false
	}
	return t.UTC().UnixNano(), true
}

func isFinite64(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func decodeNormalizeQuantizeFloat32Blob(blob []byte, f32Buf []float32, qBuf []int8) (float32, bool) {
	dim := len(f32Buf)
	if dim == 0 || len(blob) != dim*4 || len(qBuf) != dim {
		return 0, false
	}
	var sumSq float64
	for i := range dim {
		v := math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4 : i*4+4]))
		v64 := float64(v)
		if !isFinite64(v64) {
			return 0, false
		}
		f32Buf[i] = v
		sumSq += v64 * v64
	}
	if sumSq <= 0 || !isFinite64(sumSq) {
		return 0, false
	}
	norm := math.Sqrt(sumSq)
	if norm <= 0 || !isFinite64(norm) {
		return 0, false
	}
	invNorm := 1.0 / norm
	if !isFinite64(invNorm) {
		return 0, false
	}
	var maxAbs float32
	for i := range dim {
		u64 := float64(f32Buf[i]) * invNorm
		if !isFinite64(u64) {
			return 0, false
		}
		u := float32(u64)
		if !isFinite64(float64(u)) {
			return 0, false
		}
		f32Buf[i] = u
		a := u
		if a < 0 {
			a = -a
		}
		if a > maxAbs {
			maxAbs = a
		}
	}
	if maxAbs <= 0 || !isFinite64(float64(maxAbs)) {
		return 0, false
	}
	scale := maxAbs / 127.0
	invScale := 127.0 / maxAbs
	if !isFinite64(float64(scale)) || !isFinite64(float64(invScale)) {
		return 0, false
	}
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
		if !isFinite64(float64(v)) {
			return nil, 0
		}
		a := v
		if a < 0 {
			a = -a
		}
		if a > maxAbs {
			maxAbs = a
		}
	}
	if maxAbs <= 0 || !isFinite64(float64(maxAbs)) {
		return nil, 0
	}
	scale := maxAbs / 127.0
	invScale := 127.0 / maxAbs
	if !isFinite64(float64(scale)) || !isFinite64(float64(invScale)) {
		return nil, 0
	}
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
		v64 := float64(v)
		if !isFinite64(v64) {
			return nil, false
		}
		sumSq += v64 * v64
	}
	if sumSq <= 0 || !isFinite64(sumSq) {
		return nil, false
	}
	norm := math.Sqrt(sumSq)
	if norm <= 0 || !isFinite64(norm) {
		return nil, false
	}
	invNorm := 1.0 / norm
	if !isFinite64(invNorm) {
		return nil, false
	}
	out := make([]float32, len(vec))
	for i, v := range vec {
		u64 := float64(v) * invNorm
		if !isFinite64(u64) {
			return nil, false
		}
		u := float32(u64)
		if !isFinite64(float64(u)) {
			return nil, false
		}
		out[i] = u
	}
	return out, true
}

func CosineSimilarityNormalizedBlob(queryNorm []float32, blob []byte) (float64, bool) {
	dim := len(queryNorm)
	if dim == 0 || len(blob) != dim*4 {
		return 0, false
	}
	var dot, normSq float64
	for i := range dim {
		v := float64(math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4 : i*4+4])))
		if !isFinite64(v) {
			return 0, false
		}
		dot += float64(queryNorm[i]) * v
		normSq += v * v
	}
	if normSq <= 0 || !isFinite64(normSq) {
		return 0, false
	}
	norm := math.Sqrt(normSq)
	if norm <= 0 || !isFinite64(norm) {
		return 0, false
	}
	sim := dot / norm
	if !isFinite64(sim) {
		return 0, false
	}
	return sim, true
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
