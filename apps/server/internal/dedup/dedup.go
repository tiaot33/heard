package dedup

import (
	"cmp"
	"hash/fnv"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
)

const (
	defaultMaxClockOffset        = 5 * time.Minute
	defaultOffsetBin             = 2 * time.Second
	defaultLocalAlignTolerance   = 15 * time.Second
	defaultMinEffectiveChars     = 20
	defaultMinCoveredChars       = 20
	defaultMinCoverageRatio      = 0.75
	defaultMaxUncoveredChars     = 80
	defaultMaxContiguousUncov    = 50
	defaultMinSegBigramRecall    = 0.45
	defaultMaxOutsideDualUncov   = 15
	defaultOutsideDualPad        = 5 * time.Second
	defaultClusterOffsetMaxDelta = 30 * time.Second

	minEffectiveSegmentUnits = 3
	maxAnchorPostingLen      = 40
	maxLocalCandidatesPerPos = 8
	shortSegStrictMaxUnits   = 4
	shortSegMinRecall        = 0.65
	minMatchedIslandUnits    = 3
	mergeSameTrackMaxGapMs   = 1500
	minOffsetPeakWeight      = 3.0
	minOffsetDistinctAnchors = 2
	leftWinRecallMargin      = 0.15
	leftWinTimeMarginMs      = 500
	leftWinMaxTimeDistMs     = 5000
	minSegsForTimestampGuard = 5
	longMeetingUncovRatio    = 0.15
)

var englishStopWords = map[string]struct{}{
	"the": {}, "and": {}, "to": {}, "of": {}, "in": {}, "is": {}, "a": {}, "an": {},
	"for": {}, "on": {}, "that": {}, "it": {}, "we": {}, "you": {}, "i": {}, "be": {},
	"are": {}, "was": {}, "at": {}, "with": {}, "this": {}, "or": {}, "as": {}, "by": {},
	"from": {}, "not": {}, "have": {}, "but": {}, "they": {}, "so": {}, "if": {}, "my": {},
	"our": {}, "your": {}, "can": {}, "will": {}, "just": {}, "do": {}, "all": {}, "about": {},
	"up": {}, "out": {}, "no": {}, "yes": {}, "ok": {}, "okay": {},
}

type Segment struct {
	ID           int64
	SpeakerLabel string
	Channel      string
	StartMs      int64
	EndMs        int64
	Text         string
}

type SessionInput struct {
	SessionID string
	StartedAt time.Time
	EndedAt   time.Time
	Segments  []Segment
}

type AlignedSegmentPair struct {
	ExternalSegmentID int64
	DualSegmentID     int64
	ExternalStartMs   int64
	ExternalEndMs     int64
	MatchedChars      int
	Recall            float64
}

type SpeakerSelfMatch struct {
	SpeakerLabel    string
	MatchedChars    int
	TotalChars      int
	MatchRatio      float64
	AlignedSegments []AlignedSegmentPair
}

type DualMatchSummary struct {
	DualSessionID      string
	OffsetMs           int64
	CoveredChars       int
	LeftCoveredChars   int
	SpeakerSelfMatches []SpeakerSelfMatch
}

type Options struct {
	MaxClockOffset               time.Duration
	OffsetBin                    time.Duration
	LocalAlignTolerance          time.Duration
	MinEffectiveChars            int
	MinCoveredChars              int
	MinCoverageRatio             float64
	MaxUncoveredChars            int
	MaxContiguousUncov           int
	MinSegBigramRecall           float64
	MaxOutsideDualUncoveredChars int
}

type Analysis struct {
	IsDuplicate                  bool
	PrimaryDualSessionID         string
	OffsetMs                     int64
	TotalEffectiveChars          int
	CoveredChars                 int
	CoverageRatio                float64
	UncoveredChars               int
	MaxContiguousUncoveredChars  int
	OutsideDualUncoveredChars    int
	OutsideDualUncoveredSegments int
	DualMatches                  []DualMatchSummary
	SelfSpeakerMatches           []SpeakerSelfMatch
}

func DefaultOptions() Options {
	return Options{
		MaxClockOffset:               defaultMaxClockOffset,
		OffsetBin:                    defaultOffsetBin,
		LocalAlignTolerance:          defaultLocalAlignTolerance,
		MinEffectiveChars:            defaultMinEffectiveChars,
		MinCoveredChars:              defaultMinCoveredChars,
		MinCoverageRatio:             defaultMinCoverageRatio,
		MaxUncoveredChars:            defaultMaxUncoveredChars,
		MaxContiguousUncov:           defaultMaxContiguousUncov,
		MinSegBigramRecall:           defaultMinSegBigramRecall,
		MaxOutsideDualUncoveredChars: defaultMaxOutsideDualUncov,
	}
}

func normalizeOptions(opts Options) Options {
	def := DefaultOptions()
	if opts.MaxClockOffset <= 0 {
		opts.MaxClockOffset = def.MaxClockOffset
	}
	if opts.OffsetBin <= 0 {
		opts.OffsetBin = def.OffsetBin
	}
	if opts.LocalAlignTolerance <= 0 {
		opts.LocalAlignTolerance = def.LocalAlignTolerance
	}
	if opts.MinEffectiveChars <= 0 {
		opts.MinEffectiveChars = def.MinEffectiveChars
	}
	if opts.MinCoveredChars <= 0 {
		opts.MinCoveredChars = def.MinCoveredChars
	}
	if opts.MinCoverageRatio <= 0 || opts.MinCoverageRatio > 1 {
		opts.MinCoverageRatio = def.MinCoverageRatio
	}
	if opts.MaxUncoveredChars <= 0 {
		opts.MaxUncoveredChars = def.MaxUncoveredChars
	}
	if opts.MaxContiguousUncov <= 0 {
		opts.MaxContiguousUncov = def.MaxContiguousUncov
	}
	if opts.MinSegBigramRecall <= 0 || opts.MinSegBigramRecall > 1 {
		opts.MinSegBigramRecall = def.MinSegBigramRecall
	}
	if opts.MaxOutsideDualUncoveredChars <= 0 {
		opts.MaxOutsideDualUncoveredChars = def.MaxOutsideDualUncoveredChars
	}
	return opts
}

type unitKind uint8

const (
	unitCJK unitKind = iota + 1
	unitWord
)

type tokenUnit struct {
	kind        unitKind
	text        string
	key         uint64
	cjkRune     rune
	breakBefore bool
	hardBreak   bool
	isStopWord  bool
	timeMs      int64
}

type anchorKind uint8

const (
	anchorCJK2 anchorKind = iota + 1
	anchorCJK3
	anchorWord1
	anchorWord2
)

type anchorKey struct {
	kind anchorKind
	hash uint64
}

type anchorOcc struct {
	key    anchorKey
	timeMs int64
	weight float64
}

type normSeg struct {
	seg        Segment
	units      []tokenUnit
	anchors    []anchorOcc
	absStartMs int64
	absEndMs   int64
	isLeft     bool
}

type dualStreamUnit struct {
	tokenUnit
	runID      int
	segID      int64
	segStartMs int64
	segEndMs   int64
}

type trackStream struct {
	units      []dualStreamUnit
	cjk2Idx    map[uint64][]int
	wordIdx    map[uint64][]int
	word2Idx   map[uint64][]int
	used       []bool
	matchMarks []trackMatchMark
}

type trackMatchMark struct {
	extEndMs   int64
	maxDualIdx int
}

type anchorPosting struct {
	timeMs int64
}

func isCJKUnit(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

func normalizeFullWidth(r rune) rune {
	if r >= 0xFF01 && r <= 0xFF5E {
		return r - 0xFF01 + 0x21
	}
	if r == 0x3000 {
		return ' '
	}
	return r
}

func hashString(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

func packRune2(a, b rune) uint64 {
	return (uint64(uint32(a)) << 32) | uint64(uint32(b))
}

func hashRune3(a, b, c rune) uint64 {
	var buf [12]byte
	ua, ub, uc := uint32(a), uint32(b), uint32(c)
	buf[0], buf[1], buf[2], buf[3] = byte(ua), byte(ua>>8), byte(ua>>16), byte(ua>>24)
	buf[4], buf[5], buf[6], buf[7] = byte(ub), byte(ub>>8), byte(ub>>16), byte(ub>>24)
	buf[8], buf[9], buf[10], buf[11] = byte(uc), byte(uc>>8), byte(uc>>16), byte(uc>>24)
	h := fnv.New64a()
	_, _ = h.Write(buf[:])
	return h.Sum64()
}

func combineHash2(a, b uint64) uint64 {
	return (a * 1099511628211) ^ (b + 0x9e3779b97f4a7c15 + (a << 6) + (a >> 2))
}

func tokenizeUnits(text string) []tokenUnit {
	var (
		out         []tokenUnit
		wordBuf     strings.Builder
		sawSpace    bool
		sawPunct    bool
		inWord      bool
		wordHasHard bool
	)

	flushWord := func() {
		if !inWord {
			return
		}
		w := wordBuf.String()
		wordBuf.Reset()
		inWord = false
		_, isStop := englishStopWords[w]
		out = append(out, tokenUnit{
			kind:        unitWord,
			text:        w,
			key:         hashString(w),
			breakBefore: true,
			hardBreak:   wordHasHard,
			isStopWord:  isStop,
		})
		wordHasHard = false
	}

	for _, raw := range text {
		r := normalizeFullWidth(raw)
		if isCJKUnit(r) {
			flushWord()
			out = append(out, tokenUnit{
				kind:        unitCJK,
				text:        string(r),
				key:         uint64(uint32(r)),
				cjkRune:     r,
				breakBefore: len(out) == 0 || sawSpace || sawPunct || out[len(out)-1].kind != unitCJK,
				hardBreak:   len(out) == 0 || sawPunct,
			})
			sawSpace = false
			sawPunct = false
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if !inWord {
				inWord = true
				wordHasHard = len(out) == 0 || sawPunct
				sawSpace = false
				sawPunct = false
			}
			wordBuf.WriteRune(unicode.ToLower(r))
			continue
		}
		flushWord()
		if unicode.IsSpace(r) {
			sawSpace = true
		} else {
			sawPunct = true
		}
	}
	flushWord()
	return out
}

func assignUnitTimes(units []tokenUnit, absStartMs, absEndMs int64) {
	n := len(units)
	if n == 0 {
		return
	}
	dur := absEndMs - absStartMs
	if dur <= 0 {
		for i := range units {
			units[i].timeMs = absStartMs
		}
		return
	}
	for i := range units {
		units[i].timeMs = absStartMs + dur*int64(2*i+1)/int64(2*n)
	}
}

func extractAnchorsFromUnits(units []tokenUnit, runBreaks []bool) []anchorOcc {
	n := len(units)
	if n == 0 {
		return nil
	}
	out := make([]anchorOcc, 0, n*2)
	for i := range n {
		u := units[i]
		if u.kind == unitCJK {
			if i+1 < n && units[i+1].kind == unitCJK && !units[i+1].breakBefore && (runBreaks == nil || !runBreaks[i+1]) {
				out = append(out, anchorOcc{
					key:    anchorKey{kind: anchorCJK2, hash: packRune2(u.cjkRune, units[i+1].cjkRune)},
					timeMs: (u.timeMs + units[i+1].timeMs) / 2,
					weight: 1.0,
				})
				if i+2 < n && units[i+2].kind == unitCJK && !units[i+2].breakBefore && (runBreaks == nil || !runBreaks[i+2]) {
					out = append(out, anchorOcc{
						key:    anchorKey{kind: anchorCJK3, hash: hashRune3(u.cjkRune, units[i+1].cjkRune, units[i+2].cjkRune)},
						timeMs: units[i+1].timeMs,
						weight: 1.5,
					})
				}
			}
			continue
		}
		if u.kind == unitWord {
			if !u.isStopWord && len(u.text) >= 3 {
				out = append(out, anchorOcc{
					key:    anchorKey{kind: anchorWord1, hash: u.key},
					timeMs: u.timeMs,
					weight: 1.0,
				})
			}
			if i+1 < n && units[i+1].kind == unitWord && !units[i+1].hardBreak && (runBreaks == nil || !runBreaks[i+1]) {
				if !u.isStopWord || !units[i+1].isStopWord {
					out = append(out, anchorOcc{
						key:    anchorKey{kind: anchorWord2, hash: combineHash2(u.key, units[i+1].key)},
						timeMs: (u.timeMs + units[i+1].timeMs) / 2,
						weight: 1.5,
					})
				}
			}
		}
	}
	return out
}

func isLeftTrack(seg Segment) bool {
	return seg.Channel == "left" || seg.SpeakerLabel == "[我]"
}

func hasUsableTimestamps(segs []Segment) bool {
	if len(segs) <= minSegsForTimestampGuard {
		return true
	}
	zeroCount := 0
	var (
		minStart int64 = math.MaxInt64
		maxEnd   int64 = math.MinInt64
	)
	for _, seg := range segs {
		if seg.StartMs <= 0 && seg.EndMs <= 0 {
			zeroCount++
		}
		if seg.StartMs < minStart {
			minStart = seg.StartMs
		}
		if seg.EndMs > maxEnd {
			maxEnd = seg.EndMs
		}
	}
	if zeroCount*2 > len(segs) {
		return false
	}
	return maxEnd > minStart
}

func prepareSegments(sess SessionInput) []normSeg {
	if sess.StartedAt.IsZero() || len(sess.Segments) == 0 {
		return nil
	}
	baseMs := sess.StartedAt.UTC().UnixMilli()
	sorted := slices.Clone(sess.Segments)
	slices.SortFunc(sorted, func(a, b Segment) int {
		if c := cmp.Compare(a.StartMs, b.StartMs); c != 0 {
			return c
		}
		if c := cmp.Compare(a.EndMs, b.EndMs); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})

	out := make([]normSeg, 0, len(sorted))
	for _, seg := range sorted {
		units := tokenizeUnits(seg.Text)
		if len(units) == 0 {
			continue
		}
		sMs := max(int64(0), seg.StartMs)
		eMs := max(sMs, seg.EndMs)
		absStart := baseMs + sMs
		absEnd := baseMs + eMs
		assignUnitTimes(units, absStart, absEnd)
		out = append(out, normSeg{
			seg:        seg,
			units:      units,
			anchors:    extractAnchorsFromUnits(units, nil),
			absStartMs: absStart,
			absEndMs:   absEnd,
			isLeft:     isLeftTrack(seg),
		})
	}
	return out
}

func startsWithPunct(text string) bool {
	for _, raw := range text {
		r := normalizeFullWidth(raw)
		if unicode.IsSpace(r) {
			continue
		}
		return !isCJKUnit(r) && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}
	return false
}

func endsWithPunct(text string) bool {
	runes := []rune(text)
	for i := len(runes) - 1; i >= 0; i-- {
		r := normalizeFullWidth(runes[i])
		if unicode.IsSpace(r) {
			continue
		}
		return !isCJKUnit(r) && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}
	return false
}

func buildTrackStream(dualSegs []normSeg, wantLeft bool) *trackStream {
	var (
		units        []dualStreamUnit
		runBreaks    []bool
		runID        int
		hasPrev      bool
		prevEndMs    int64
		prevSpk      string
		prevKind     unitKind
		prevEndPunct bool
	)
	for _, ds := range dualSegs {
		if ds.isLeft != wantLeft {
			continue
		}
		gap := ds.absStartMs - prevEndMs
		sameRun := hasPrev && gap <= mergeSameTrackMaxGapMs && (wantLeft || ds.seg.SpeakerLabel == prevSpk)
		if !sameRun && hasPrev {
			runID++
		}
		curStartPunct := startsWithPunct(ds.seg.Text)
		for i, u := range ds.units {
			tu := u
			isRunBreak := false
			if i == 0 {
				if !sameRun {
					isRunBreak = true
					tu.breakBefore = true
					tu.hardBreak = true
				} else if hasPrev && !prevEndPunct && !curStartPunct {
					if tu.kind == unitCJK && prevKind == unitCJK {
						tu.breakBefore = false
						tu.hardBreak = false
					} else if tu.kind == unitWord && prevKind == unitWord {
						tu.hardBreak = false
					}
				}
			}
			units = append(units, dualStreamUnit{
				tokenUnit:  tu,
				runID:      runID,
				segID:      ds.seg.ID,
				segStartMs: ds.absStartMs,
				segEndMs:   ds.absEndMs,
			})
			runBreaks = append(runBreaks, isRunBreak)
			prevKind = tu.kind
		}
		hasPrev = true
		prevEndMs = ds.absEndMs
		prevSpk = ds.seg.SpeakerLabel
		prevEndPunct = endsWithPunct(ds.seg.Text)
	}

	if len(units) == 0 {
		return &trackStream{}
	}

	cjk2Idx := make(map[uint64][]int, len(units))
	wordIdx := make(map[uint64][]int, len(units)/2)
	word2Idx := make(map[uint64][]int, len(units)/2)

	for i := range units {
		u := units[i]
		if u.kind == unitCJK {
			if i+1 < len(units) && units[i+1].kind == unitCJK && !units[i+1].breakBefore && !runBreaks[i+1] {
				k := packRune2(u.cjkRune, units[i+1].cjkRune)
				cjk2Idx[k] = append(cjk2Idx[k], i)
			}
		} else if u.kind == unitWord {
			wordIdx[u.key] = append(wordIdx[u.key], i)
			if i+1 < len(units) && units[i+1].kind == unitWord && !units[i+1].hardBreak && !runBreaks[i+1] {
				if !u.isStopWord || !units[i+1].isStopWord {
					k := combineHash2(u.key, units[i+1].key)
					word2Idx[k] = append(word2Idx[k], i)
				}
			}
		}
	}

	return &trackStream{
		units:    units,
		cjk2Idx:  cjk2Idx,
		wordIdx:  wordIdx,
		word2Idx: word2Idx,
		used:     make([]bool, len(units)),
	}
}

func buildDualAnchorIndex(left, right *trackStream) map[anchorKey][]anchorPosting {
	idx := make(map[anchorKey][]anchorPosting)
	addTrack := func(tr *trackStream) {
		if tr == nil || len(tr.units) == 0 {
			return
		}
		toks := make([]tokenUnit, len(tr.units))
		breaks := make([]bool, len(tr.units))
		for i, u := range tr.units {
			toks[i] = u.tokenUnit
			if i > 0 && u.runID != tr.units[i-1].runID {
				breaks[i] = true
			}
		}
		for _, occ := range extractAnchorsFromUnits(toks, breaks) {
			idx[occ.key] = append(idx[occ.key], anchorPosting{timeMs: occ.timeMs})
		}
	}
	addTrack(left)
	addTrack(right)

	for k, list := range idx {
		if len(list) > maxAnchorPostingLen {
			slices.SortFunc(list, func(a, b anchorPosting) int {
				return cmp.Compare(a.timeMs, b.timeMs)
			})
			sampled := make([]anchorPosting, maxAnchorPostingLen)
			n := len(list)
			for i := range maxAnchorPostingLen {
				pos := i * (n - 1) / (maxAnchorPostingLen - 1)
				sampled[i] = list[pos]
			}
			idx[k] = sampled
		}
	}
	return idx
}

func estimateClockOffset(extSegs []normSeg, dualIdx map[anchorKey][]anchorPosting, opts Options) (int64, bool) {
	binMs := opts.OffsetBin.Milliseconds()
	if binMs <= 0 {
		binMs = defaultOffsetBin.Milliseconds()
	}
	maxOffsetMs := opts.MaxClockOffset.Milliseconds()
	maxVoteMs := maxOffsetMs + opts.LocalAlignTolerance.Milliseconds()

	bins := make(map[int64]float64)
	type voteSample struct {
		deltaMs int64
		weight  float64
		key     anchorKey
	}
	var samples []voteSample

	for _, es := range extSegs {
		if len(es.units) < minEffectiveSegmentUnits {
			continue
		}
		for _, occ := range es.anchors {
			postings := dualIdx[occ.key]
			if len(postings) == 0 {
				continue
			}
			w := occ.weight / float64(len(postings))
			for _, p := range postings {
				delta := occ.timeMs - p.timeMs
				if delta < -maxVoteMs || delta > maxVoteMs {
					continue
				}
				b := int64(math.Round(float64(delta) / float64(binMs)))
				bins[b] += w
				samples = append(samples, voteSample{deltaMs: delta, weight: w, key: occ.key})
			}
		}
	}

	if len(bins) == 0 {
		return 0, false
	}

	candidateBins := make(map[int64]struct{}, len(bins)*3)
	for b := range bins {
		candidateBins[b-1] = struct{}{}
		candidateBins[b] = struct{}{}
		candidateBins[b+1] = struct{}{}
	}

	var (
		bestBin   int64
		bestScore float64
		found     bool
	)
	for b := range candidateBins {
		score := 0.5*bins[b-1] + bins[b] + 0.5*bins[b+1]
		if !found || score > bestScore || (score == bestScore && abs64(b) < abs64(bestBin)) || (score == bestScore && abs64(b) == abs64(bestBin) && b < bestBin) {
			found = true
			bestBin = b
			bestScore = score
		}
	}
	if !found || bestScore <= 0 {
		return 0, false
	}

	centerMs := bestBin * binMs
	refineRadiusMs := 2 * binMs
	var (
		sumWeighted float64
		sumWeights  float64
	)
	distinctPeakAnchors := make(map[anchorKey]struct{})
	for _, s := range samples {
		if abs64(s.deltaMs-centerMs) <= refineRadiusMs {
			sumWeighted += float64(s.deltaMs) * s.weight
			sumWeights += s.weight
			distinctPeakAnchors[s.key] = struct{}{}
		}
	}

	if sumWeights < minOffsetPeakWeight || len(distinctPeakAnchors) < minOffsetDistinctAnchors {
		return 0, false
	}

	refinedMs := int64(math.Round(sumWeighted / sumWeights))
	if abs64(refinedMs) > maxOffsetMs+2*binMs {
		return 0, false
	}
	if refinedMs > maxOffsetMs {
		refinedMs = maxOffsetMs
	} else if refinedMs < -maxOffsetMs {
		refinedMs = -maxOffsetMs
	}
	return refinedMs, true
}

func minRecallForLength(unitLen int, baseMin float64) float64 {
	if unitLen <= shortSegStrictMaxUnits {
		return max(baseMin, shortSegMinRecall)
	}
	return baseMin
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

type unitPair struct {
	extIdx  int
	dualIdx int
}

type trackSegAlignment struct {
	matchedPairs    []unitPair
	coveredMask     []bool
	matchedUnits    int
	bestDualSegID   int64
	meanTimeDistMs  int64
	maxMatchedDualI int
}

type bitEntry struct {
	score   float64
	seedIdx int
}

type maxBIT struct {
	tree []bitEntry
}

func newMaxBIT(n int) *maxBIT {
	tree := make([]bitEntry, n+1)
	for i := range tree {
		tree[i].seedIdx = -1
	}
	return &maxBIT{tree: tree}
}

func (b *maxBIT) update(idx int, entry bitEntry) {
	for ; idx < len(b.tree); idx += idx & -idx {
		if b.tree[idx].seedIdx == -1 || entry.score > b.tree[idx].score {
			b.tree[idx] = entry
		}
	}
}

func (b *maxBIT) query(idx int) bitEntry {
	best := bitEntry{seedIdx: -1}
	for ; idx > 0; idx -= idx & -idx {
		if b.tree[idx].seedIdx != -1 && (best.seedIdx == -1 || b.tree[idx].score > best.score) {
			best = b.tree[idx]
		}
	}
	return best
}

func (tr *trackStream) minAllowedDualIdx(extStartMs int64) int {
	minIdx := 0
	for _, m := range tr.matchMarks {
		if m.extEndMs <= extStartMs && m.maxDualIdx+1 > minIdx {
			minIdx = m.maxDualIdx + 1
		}
	}
	return minIdx
}

func (tr *trackStream) recordConsumed(extEndMs int64, pairs []unitPair) {
	if len(pairs) == 0 {
		return
	}
	maxDual := -1
	for _, p := range pairs {
		if p.dualIdx >= 0 && p.dualIdx < len(tr.used) {
			tr.used[p.dualIdx] = true
			if p.dualIdx > maxDual {
				maxDual = p.dualIdx
			}
		}
	}
	if maxDual >= 0 {
		tr.matchMarks = append(tr.matchMarks, trackMatchMark{
			extEndMs:   extEndMs,
			maxDualIdx: maxDual,
		})
	}
}

func filterIndicesInRange(sorted []int, lo, hi int) []int {
	if len(sorted) == 0 || lo >= hi {
		return nil
	}
	start := sort.SearchInts(sorted, lo)
	if start >= len(sorted) || sorted[start] >= hi {
		return nil
	}
	end := sort.SearchInts(sorted[start:], hi) + start
	return sorted[start:end]
}

func pickClosestDualIndices(candidates []int, tr *trackStream, targetTimeMs, tolMs int64, spanLen int) []int {
	var valid []int
	for _, di := range candidates {
		if di+spanLen > len(tr.units) {
			continue
		}
		usedAny := false
		for k := range spanLen {
			if tr.used[di+k] {
				usedAny = true
				break
			}
		}
		if usedAny {
			continue
		}
		if abs64(tr.units[di].timeMs-targetTimeMs) > tolMs {
			continue
		}
		valid = append(valid, di)
	}
	if len(valid) <= maxLocalCandidatesPerPos {
		return valid
	}
	slices.SortFunc(valid, func(a, b int) int {
		da := abs64(tr.units[a].timeMs - targetTimeMs)
		db := abs64(tr.units[b].timeMs - targetTimeMs)
		if c := cmp.Compare(da, db); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	valid = valid[:maxLocalCandidatesPerPos]
	slices.Sort(valid)
	return valid
}

func alignSegmentToTrack(es normSeg, tr *trackStream, offsetMs, tolMs int64) trackSegAlignment {
	m := len(es.units)
	if tr == nil || len(tr.units) == 0 || m == 0 {
		return trackSegAlignment{}
	}

	projStart := es.absStartMs - offsetMs
	projEnd := es.absEndMs - offsetMs
	winStart := projStart - tolMs
	winEnd := projEnd + tolMs

	lo := sort.Search(len(tr.units), func(i int) bool {
		return tr.units[i].timeMs >= winStart
	})
	minMono := tr.minAllowedDualIdx(es.absStartMs)
	if lo < minMono {
		lo = minMono
	}
	hi := sort.Search(len(tr.units), func(i int) bool {
		return tr.units[i].timeMs > winEnd
	})
	if lo >= hi {
		return trackSegAlignment{}
	}

	type seedMatch struct {
		ei      int
		rdi     int
		spanLen int
		endE    int
		endD    int
		timePen float64
	}
	var seeds []seedMatch

	for ei := range m {
		u := es.units[ei]
		targetMs := u.timeMs - offsetMs
		if u.kind == unitCJK {
			if ei+1 < m && es.units[ei+1].kind == unitCJK && !es.units[ei+1].breakBefore {
				k := packRune2(u.cjkRune, es.units[ei+1].cjkRune)
				inRange := filterIndicesInRange(tr.cjk2Idx[k], lo, hi)
				for _, di := range pickClosestDualIndices(inRange, tr, targetMs, tolMs, 2) {
					dist := float64(abs64(tr.units[di].timeMs - targetMs))
					seeds = append(seeds, seedMatch{
						ei:      ei,
						rdi:     di - lo,
						spanLen: 2,
						endE:    ei + 2,
						endD:    di - lo + 2,
						timePen: dist * 1e-7,
					})
				}
			}
			continue
		}
		if u.kind == unitWord {
			if ei+1 < m && es.units[ei+1].kind == unitWord && !es.units[ei+1].hardBreak && (!u.isStopWord || !es.units[ei+1].isStopWord) {
				k := combineHash2(u.key, es.units[ei+1].key)
				inRange := filterIndicesInRange(tr.word2Idx[k], lo, hi)
				for _, di := range pickClosestDualIndices(inRange, tr, targetMs, tolMs, 2) {
					dist := float64(abs64(tr.units[di].timeMs - targetMs))
					seeds = append(seeds, seedMatch{
						ei:      ei,
						rdi:     di - lo,
						spanLen: 2,
						endE:    ei + 2,
						endD:    di - lo + 2,
						timePen: dist * 1e-7,
					})
				}
			}
			if !u.isStopWord {
				inRange := filterIndicesInRange(tr.wordIdx[u.key], lo, hi)
				for _, di := range pickClosestDualIndices(inRange, tr, targetMs, tolMs, 1) {
					dist := float64(abs64(tr.units[di].timeMs - targetMs))
					seeds = append(seeds, seedMatch{
						ei:      ei,
						rdi:     di - lo,
						spanLen: 1,
						endE:    ei + 1,
						endD:    di - lo + 1,
						timePen: dist * 1e-7,
					})
				}
			}
		}
	}

	if len(seeds) == 0 {
		return trackSegAlignment{}
	}

	slices.SortFunc(seeds, func(a, b seedMatch) int {
		if c := cmp.Compare(a.ei, b.ei); c != 0 {
			return c
		}
		if c := cmp.Compare(a.rdi, b.rdi); c != 0 {
			return c
		}
		return cmp.Compare(b.spanLen, a.spanLen)
	})

	dpScore := make([]float64, len(seeds))
	dpParent := make([]int, len(seeds))
	dpOverlap := make([]bool, len(seeds))
	for i := range dpParent {
		dpParent[i] = -1
	}

	finishAt := make([][]int, m+2)
	bit := newMaxBIT(hi - lo + 2)
	type posKey struct {
		ei  int
		rdi int
	}
	span2At := make(map[posKey]int, len(seeds))

	bestOverallIdx := -1
	bestOverallScore := -1.0

	seedIdx := 0
	for curE := range m {
		for _, finIdx := range finishAt[curE] {
			s := seeds[finIdx]
			bit.update(s.endD, bitEntry{score: dpScore[finIdx], seedIdx: finIdx})
		}
		for seedIdx < len(seeds) && seeds[seedIdx].ei == curE {
			s := seeds[seedIdx]
			bestSc := float64(s.spanLen) - s.timePen
			bestPar := -1
			bestOv := false

			if s.rdi > 0 {
				if pred := bit.query(s.rdi); pred.seedIdx != -1 {
					candSc := pred.score + float64(s.spanLen) - s.timePen
					if candSc > bestSc {
						bestSc = candSc
						bestPar = pred.seedIdx
						bestOv = false
					}
				}
			}

			if s.spanLen == 2 && curE > 0 && s.rdi > 0 {
				if prevIdx, ok := span2At[posKey{ei: curE - 1, rdi: s.rdi - 1}]; ok {
					candSc := dpScore[prevIdx] + 1.0 + 0.05 - s.timePen
					if candSc > bestSc {
						bestSc = candSc
						bestPar = prevIdx
						bestOv = true
					}
				}
			}

			dpScore[seedIdx] = bestSc
			dpParent[seedIdx] = bestPar
			dpOverlap[seedIdx] = bestOv
			finishAt[s.endE] = append(finishAt[s.endE], seedIdx)
			if s.spanLen == 2 {
				span2At[posKey{ei: s.ei, rdi: s.rdi}] = seedIdx
			}

			if bestOverallIdx == -1 || bestSc > bestOverallScore {
				bestOverallIdx = seedIdx
				bestOverallScore = bestSc
			}
			seedIdx++
		}
	}

	if bestOverallIdx == -1 {
		return trackSegAlignment{}
	}

	var chain []int
	for cur := bestOverallIdx; cur != -1; cur = dpParent[cur] {
		chain = append(chain, cur)
	}
	slices.Reverse(chain)

	rawPairs := make([]unitPair, 0, len(chain)*2)
	for i, idx := range chain {
		s := seeds[idx]
		startOffset := 0
		if i > 0 && dpOverlap[idx] {
			startOffset = 1
		}
		for k := startOffset; k < s.spanLen; k++ {
			rawPairs = append(rawPairs, unitPair{
				extIdx:  s.ei + k,
				dualIdx: lo + s.rdi + k,
			})
		}
	}

	var keptPairs []unitPair
	islandStart := 0
	for i := range len(rawPairs) + 1 {
		endOfIsland := i == len(rawPairs) || (i > islandStart && (rawPairs[i].extIdx-rawPairs[i-1].extIdx > 3 || rawPairs[i].dualIdx-rawPairs[i-1].dualIdx > 6))
		if endOfIsland {
			island := rawPairs[islandStart:i]
			keep := len(island) >= minMatchedIslandUnits
			if !keep && m <= shortSegStrictMaxUnits && float64(len(island))/float64(m) >= shortSegMinRecall {
				keep = true
			}
			if keep {
				keptPairs = append(keptPairs, island...)
			}
			islandStart = i
		}
	}

	if len(keptPairs) == 0 {
		return trackSegAlignment{}
	}

	coveredMask := make([]bool, m)
	claimedDual := make(map[int]bool, len(keptPairs)+8)
	finalPairs := make([]unitPair, 0, len(keptPairs)+8)
	for _, p := range keptPairs {
		coveredMask[p.extIdx] = true
		claimedDual[p.dualIdx] = true
		finalPairs = append(finalPairs, p)
	}

	for _, p := range keptPairs {
		runID := tr.units[p.dualIdx].runID
		for ei, di := p.extIdx-1, p.dualIdx-1; ei >= 0 && di >= lo; ei, di = ei-1, di-1 {
			if coveredMask[ei] || tr.used[di] || claimedDual[di] || tr.units[di].runID != runID {
				break
			}
			if es.units[ei].kind != tr.units[di].kind || es.units[ei].key != tr.units[di].key {
				break
			}
			coveredMask[ei] = true
			claimedDual[di] = true
			finalPairs = append(finalPairs, unitPair{extIdx: ei, dualIdx: di})
		}
		for ei, di := p.extIdx+1, p.dualIdx+1; ei < m && di < hi; ei, di = ei+1, di+1 {
			if coveredMask[ei] || tr.used[di] || claimedDual[di] || tr.units[di].runID != runID {
				break
			}
			if es.units[ei].kind != tr.units[di].kind || es.units[ei].key != tr.units[di].key {
				break
			}
			coveredMask[ei] = true
			claimedDual[di] = true
			finalPairs = append(finalPairs, unitPair{extIdx: ei, dualIdx: di})
		}
	}

	slices.SortFunc(finalPairs, func(a, b unitPair) int {
		if c := cmp.Compare(a.extIdx, b.extIdx); c != 0 {
			return c
		}
		return cmp.Compare(a.dualIdx, b.dualIdx)
	})

	baseLen := len(finalPairs)
	for i := range baseLen - 1 {
		p := finalPairs[i]
		next := finalPairs[i+1]
		eGap := next.extIdx - p.extIdx - 1
		dGap := next.dualIdx - p.dualIdx - 1
		if eGap <= 0 || dGap < 0 {
			continue
		}
		if tr.units[p.dualIdx].runID != tr.units[next.dualIdx].runID {
			continue
		}

		if eGap <= 4 && dGap <= 4 {
			dCur := p.dualIdx + 1
			for ei := p.extIdx + 1; ei < next.extIdx; ei++ {
				if coveredMask[ei] || es.units[ei].kind != unitWord {
					continue
				}
				for di := dCur; di < next.dualIdx; di++ {
					if !tr.used[di] && !claimedDual[di] && tr.units[di].kind == unitWord && tr.units[di].key == es.units[ei].key {
						coveredMask[ei] = true
						claimedDual[di] = true
						finalPairs = append(finalPairs, unitPair{extIdx: ei, dualIdx: di})
						dCur = di + 1
						break
					}
				}
			}
		}

		if eGap == 1 && dGap <= 2 && !coveredMask[p.extIdx+1] {
			coveredMask[p.extIdx+1] = true
			if dGap == 1 && !tr.used[p.dualIdx+1] && !claimedDual[p.dualIdx+1] {
				claimedDual[p.dualIdx+1] = true
				finalPairs = append(finalPairs, unitPair{extIdx: p.extIdx + 1, dualIdx: p.dualIdx + 1})
			}
		}
	}

	matchedUnits := 0
	for _, cov := range coveredMask {
		if cov {
			matchedUnits++
		}
	}

	var (
		sumTimeDist int64
		maxDualIdx  = -1
	)
	segCounts := make(map[int64]int)
	segMidDist := make(map[int64]int64)
	projMid := (projStart + projEnd) / 2
	for _, p := range finalPairs {
		du := tr.units[p.dualIdx]
		sumTimeDist += abs64(du.timeMs - (es.units[p.extIdx].timeMs - offsetMs))
		if p.dualIdx > maxDualIdx {
			maxDualIdx = p.dualIdx
		}
		segCounts[du.segID]++
		if _, exists := segMidDist[du.segID]; !exists {
			segMidDist[du.segID] = abs64((du.segStartMs+du.segEndMs)/2 - projMid)
		}
	}

	var (
		bestSegID    int64
		bestSegCount int
		bestSegDist  int64 = math.MaxInt64
	)
	for sid, cnt := range segCounts {
		dist := segMidDist[sid]
		if cnt > bestSegCount || (cnt == bestSegCount && dist < bestSegDist) || (cnt == bestSegCount && dist == bestSegDist && sid < bestSegID) {
			bestSegID = sid
			bestSegCount = cnt
			bestSegDist = dist
		}
	}

	meanDist := int64(math.MaxInt64)
	if len(finalPairs) > 0 {
		meanDist = sumTimeDist / int64(len(finalPairs))
	}

	return trackSegAlignment{
		matchedPairs:    finalPairs,
		coveredMask:     coveredMask,
		matchedUnits:    matchedUnits,
		bestDualSegID:   bestSegID,
		meanTimeDistMs:  meanDist,
		maxMatchedDualI: maxDualIdx,
	}
}

type evaluatedDual struct {
	dualStart             time.Time
	dualEnd               time.Time
	summary               DualMatchSummary
	coveredUnits          [][]bool
	firstCoveredExtTimeMs int64
	lastCoveredExtTimeMs  int64
	bestLeftByExtIdx      map[int]AlignedSegmentPair
}

func evaluateAgainstDual(extSegs []normSeg, dual SessionInput, opts Options) (evaluatedDual, bool) {
	if !hasUsableTimestamps(dual.Segments) {
		return evaluatedDual{}, false
	}
	dualSegs := prepareSegments(dual)
	if len(dualSegs) == 0 {
		return evaluatedDual{}, false
	}

	leftTrack := buildTrackStream(dualSegs, true)
	rightTrack := buildTrackStream(dualSegs, false)
	dualIdx := buildDualAnchorIndex(leftTrack, rightTrack)
	if len(dualIdx) == 0 {
		return evaluatedDual{}, false
	}

	offsetMs, ok := estimateClockOffset(extSegs, dualIdx, opts)
	if !ok {
		return evaluatedDual{}, false
	}

	dualStart := dual.StartedAt.UTC()
	dualEnd := dual.EndedAt.UTC()
	if dualEnd.Before(dualStart) {
		dualEnd = dualStart
	}
	for _, ds := range dualSegs {
		segEnd := time.UnixMilli(ds.absEndMs).UTC()
		if segEnd.After(dualEnd) {
			dualEnd = segEnd
		}
	}

	tolMs := opts.LocalAlignTolerance.Milliseconds()
	coveredUnits := make([][]bool, len(extSegs))
	bestLeftByExtIdx := make(map[int]AlignedSegmentPair)

	var (
		coveredChars          int
		leftCoveredChars      int
		hasCovered            bool
		firstCoveredExtTimeMs int64
		lastCoveredExtTimeMs  int64
	)

	speakerTotals := make(map[string]int)
	speakerMatched := make(map[string]int)
	speakerPairs := make(map[string][]AlignedSegmentPair)

	for extIdx, es := range extSegs {
		if len(es.units) < minEffectiveSegmentUnits {
			continue
		}
		lbl := strings.TrimSpace(es.seg.SpeakerLabel)
		if lbl != "" {
			speakerTotals[lbl] += len(es.units)
		}

		leftAlign := alignSegmentToTrack(es, leftTrack, offsetMs, tolMs)
		rightAlign := alignSegmentToTrack(es, rightTrack, offsetMs, tolMs)

		if leftAlign.matchedUnits == 0 && rightAlign.matchedUnits == 0 {
			continue
		}

		nUnits := len(es.units)
		leftRecall := float64(leftAlign.matchedUnits) / float64(nUnits)
		rightRecall := float64(rightAlign.matchedUnits) / float64(nUnits)
		threshold := minRecallForLength(nUnits, opts.MinSegBigramRecall)

		preferLeft := false
		switch {
		case leftAlign.matchedUnits > rightAlign.matchedUnits:
			preferLeft = true
		case rightAlign.matchedUnits > leftAlign.matchedUnits:
			preferLeft = false
		default:
			preferLeft = leftAlign.meanTimeDistMs < rightAlign.meanTimeDistMs
		}

		segMask := make([]bool, nUnits)
		var (
			consumeLeft  []unitPair
			consumeRight []unitPair
		)

		addSecondary := func(primaryMask []bool, sec trackSegAlignment) []unitPair {
			if sec.matchedUnits == 0 {
				return nil
			}
			var extra []unitPair
			for _, p := range sec.matchedPairs {
				if !primaryMask[p.extIdx] {
					extra = append(extra, p)
				}
			}
			if len(extra) < minMatchedIslandUnits {
				return nil
			}
			for _, p := range extra {
				primaryMask[p.extIdx] = true
			}
			return extra
		}

		if preferLeft {
			copy(segMask, leftAlign.coveredMask)
			consumeLeft = leftAlign.matchedPairs
			consumeRight = addSecondary(segMask, rightAlign)
		} else {
			copy(segMask, rightAlign.coveredMask)
			consumeRight = rightAlign.matchedPairs
			consumeLeft = addSecondary(segMask, leftAlign)
		}

		leftTrack.recordConsumed(es.absEndMs, consumeLeft)
		rightTrack.recordConsumed(es.absEndMs, consumeRight)

		segCovered := 0
		for i, cov := range segMask {
			if cov {
				segCovered++
				t := es.units[i].timeMs
				if !hasCovered {
					firstCoveredExtTimeMs = t
					lastCoveredExtTimeMs = t
					hasCovered = true
				} else {
					if t < firstCoveredExtTimeMs {
						firstCoveredExtTimeMs = t
					}
					if t > lastCoveredExtTimeMs {
						lastCoveredExtTimeMs = t
					}
				}
			}
		}
		if segCovered > 0 {
			coveredUnits[extIdx] = segMask
			coveredChars += segCovered
		}

		leftWins := leftRecall >= threshold &&
			(leftRecall >= rightRecall+leftWinRecallMargin ||
				(leftRecall >= rightRecall &&
					leftAlign.meanTimeDistMs+leftWinTimeMarginMs < rightAlign.meanTimeDistMs &&
					leftAlign.meanTimeDistMs <= leftWinMaxTimeDistMs))

		if leftWins {
			leftCoveredChars += leftAlign.matchedUnits
			pair := AlignedSegmentPair{
				ExternalSegmentID: es.seg.ID,
				DualSegmentID:     leftAlign.bestDualSegID,
				ExternalStartMs:   es.seg.StartMs,
				ExternalEndMs:     es.seg.EndMs,
				MatchedChars:      leftAlign.matchedUnits,
				Recall:            leftRecall,
			}
			bestLeftByExtIdx[extIdx] = pair
			if lbl != "" {
				speakerMatched[lbl] += leftAlign.matchedUnits
				speakerPairs[lbl] = append(speakerPairs[lbl], pair)
			}
		}
	}

	if coveredChars == 0 {
		return evaluatedDual{}, false
	}

	var selfMatches []SpeakerSelfMatch
	for lbl, matched := range speakerMatched {
		if matched <= 0 {
			continue
		}
		total := speakerTotals[lbl]
		ratio := 0.0
		if total > 0 {
			ratio = min(1.0, float64(matched)/float64(total))
		}
		selfMatches = append(selfMatches, SpeakerSelfMatch{
			SpeakerLabel:    lbl,
			MatchedChars:    matched,
			TotalChars:      total,
			MatchRatio:      ratio,
			AlignedSegments: speakerPairs[lbl],
		})
	}
	sortSpeakerSelfMatches(selfMatches)

	return evaluatedDual{
		dualStart: dualStart,
		dualEnd:   dualEnd,
		summary: DualMatchSummary{
			DualSessionID:      dual.SessionID,
			OffsetMs:           offsetMs,
			CoveredChars:       coveredChars,
			LeftCoveredChars:   leftCoveredChars,
			SpeakerSelfMatches: selfMatches,
		},
		coveredUnits:          coveredUnits,
		firstCoveredExtTimeMs: firstCoveredExtTimeMs,
		lastCoveredExtTimeMs:  lastCoveredExtTimeMs,
		bestLeftByExtIdx:      bestLeftByExtIdx,
	}, true
}

func dualsCompatible(a, b evaluatedDual) bool {
	if abs64(a.summary.OffsetMs-b.summary.OffsetMs) > defaultClusterOffsetMaxDelta.Milliseconds() {
		return false
	}
	aStart := a.dualStart.UnixMilli()
	aEnd := a.dualEnd.UnixMilli()
	bStart := b.dualStart.UnixMilli()
	bEnd := b.dualEnd.UnixMilli()

	if aEnd <= bStart {
		aMid := (a.firstCoveredExtTimeMs + a.lastCoveredExtTimeMs) / 2
		bMid := (b.firstCoveredExtTimeMs + b.lastCoveredExtTimeMs) / 2
		if aMid > bMid || a.firstCoveredExtTimeMs > b.firstCoveredExtTimeMs+5000 {
			return false
		}
	} else if bEnd <= aStart {
		aMid := (a.firstCoveredExtTimeMs + a.lastCoveredExtTimeMs) / 2
		bMid := (b.firstCoveredExtTimeMs + b.lastCoveredExtTimeMs) / 2
		if bMid > aMid || b.firstCoveredExtTimeMs > a.firstCoveredExtTimeMs+5000 {
			return false
		}
	}
	return true
}

type clusterEval struct {
	members          []evaluatedDual
	coveredUnits     [][]bool
	coveredChars     int
	uncoveredChars   int
	maxContig        int
	outsideChars     int
	outsideSegCount  int
	bestLeftByExtIdx map[int]AlignedSegmentPair
}

func evaluateCluster(extSegs []normSeg, members []evaluatedDual) clusterEval {
	coveredByAny := make([][]bool, len(extSegs))
	bestLeftPair := make(map[int]AlignedSegmentPair)

	type projectedSpan struct {
		startMs int64
		endMs   int64
	}
	padMs := defaultOutsideDualPad.Milliseconds()
	spans := make([]projectedSpan, 0, len(members))

	for _, ev := range members {
		spans = append(spans, projectedSpan{
			startMs: ev.dualStart.UnixMilli() + ev.summary.OffsetMs - padMs,
			endMs:   ev.dualEnd.UnixMilli() + ev.summary.OffsetMs + padMs,
		})
		for i, mask := range ev.coveredUnits {
			if len(mask) == 0 {
				continue
			}
			if coveredByAny[i] == nil {
				coveredByAny[i] = make([]bool, len(mask))
			}
			for uIdx, cov := range mask {
				if cov {
					coveredByAny[i][uIdx] = true
				}
			}
		}
		for extIdx, pair := range ev.bestLeftByExtIdx {
			cur, exists := bestLeftPair[extIdx]
			if !exists || pair.Recall > cur.Recall || (pair.Recall == cur.Recall && pair.MatchedChars > cur.MatchedChars) {
				bestLeftPair[extIdx] = pair
			}
		}
	}

	inAnyDualSpan := func(tMs int64) bool {
		for _, sp := range spans {
			if tMs >= sp.startMs && tMs <= sp.endMs {
				return true
			}
		}
		return false
	}

	var (
		coveredChars    int
		uncoveredChars  int
		curContig       int
		maxContig       int
		outsideChars    int
		outsideSegCount int
	)

	for i, es := range extSegs {
		if len(es.units) < minEffectiveSegmentUnits {
			continue
		}
		mask := coveredByAny[i]
		segHasOutside := false
		for uIdx, u := range es.units {
			if len(mask) > uIdx && mask[uIdx] {
				coveredChars++
				curContig = 0
			} else {
				uncoveredChars++
				curContig++
				if curContig > maxContig {
					maxContig = curContig
				}
				if !inAnyDualSpan(u.timeMs) {
					outsideChars++
					segHasOutside = true
				}
			}
		}
		if segHasOutside {
			outsideSegCount++
		}
	}

	return clusterEval{
		members:          members,
		coveredUnits:     coveredByAny,
		coveredChars:     coveredChars,
		uncoveredChars:   uncoveredChars,
		maxContig:        maxContig,
		outsideChars:     outsideChars,
		outsideSegCount:  outsideSegCount,
		bestLeftByExtIdx: bestLeftPair,
	}
}

func selectBestCompatibleCluster(extSegs []normSeg, evaluated []evaluatedDual) clusterEval {
	var (
		best    clusterEval
		hasBest bool
	)
	for i := range evaluated {
		clique := []evaluatedDual{evaluated[i]}
		for j := range evaluated {
			if i == j {
				continue
			}
			ok := true
			for _, m := range clique {
				if !dualsCompatible(m, evaluated[j]) {
					ok = false
					break
				}
			}
			if ok {
				clique = append(clique, evaluated[j])
			}
		}
		slices.SortFunc(clique, compareEvaluatedDual)
		cand := evaluateCluster(extSegs, clique)
		if !hasBest ||
			cand.coveredChars > best.coveredChars ||
			(cand.coveredChars == best.coveredChars && cand.outsideChars < best.outsideChars) ||
			(cand.coveredChars == best.coveredChars && cand.outsideChars == best.outsideChars && cand.maxContig < best.maxContig) {
			best = cand
			hasBest = true
		}
	}
	return best
}

func compareEvaluatedDual(a, b evaluatedDual) int {
	if c := cmp.Compare(b.summary.CoveredChars, a.summary.CoveredChars); c != 0 {
		return c
	}
	if c := a.dualStart.Compare(b.dualStart); c != 0 {
		return c
	}
	return cmp.Compare(a.summary.DualSessionID, b.summary.DualSessionID)
}

func sortSpeakerSelfMatches(items []SpeakerSelfMatch) {
	slices.SortFunc(items, func(a, b SpeakerSelfMatch) int {
		if c := cmp.Compare(b.MatchedChars, a.MatchedChars); c != 0 {
			return c
		}
		if c := cmp.Compare(b.MatchRatio, a.MatchRatio); c != 0 {
			return c
		}
		return cmp.Compare(a.SpeakerLabel, b.SpeakerLabel)
	})
}

func Analyze(ext SessionInput, duals []SessionInput, opts Options) Analysis {
	opts = normalizeOptions(opts)
	extSegs := prepareSegments(ext)
	if len(extSegs) == 0 {
		return Analysis{}
	}

	var totalEffectiveChars int
	speakerTotals := make(map[string]int)
	for _, es := range extSegs {
		if len(es.units) < minEffectiveSegmentUnits {
			continue
		}
		totalEffectiveChars += len(es.units)
		if lbl := strings.TrimSpace(es.seg.SpeakerLabel); lbl != "" {
			speakerTotals[lbl] += len(es.units)
		}
	}

	if totalEffectiveChars == 0 || len(duals) == 0 || !hasUsableTimestamps(ext.Segments) {
		return Analysis{
			TotalEffectiveChars:         totalEffectiveChars,
			UncoveredChars:              totalEffectiveChars,
			MaxContiguousUncoveredChars: totalEffectiveChars,
		}
	}

	var evaluated []evaluatedDual
	for _, d := range duals {
		if d.SessionID == "" || d.SessionID == ext.SessionID || d.StartedAt.IsZero() {
			continue
		}
		if ev, ok := evaluateAgainstDual(extSegs, d, opts); ok {
			evaluated = append(evaluated, ev)
		}
	}

	if len(evaluated) == 0 {
		return Analysis{
			TotalEffectiveChars:         totalEffectiveChars,
			UncoveredChars:              totalEffectiveChars,
			MaxContiguousUncoveredChars: totalEffectiveChars,
		}
	}

	slices.SortFunc(evaluated, compareEvaluatedDual)
	best := selectBestCompatibleCluster(extSegs, evaluated)

	dualMatches := make([]DualMatchSummary, 0, len(best.members))
	for _, ev := range best.members {
		dualMatches = append(dualMatches, ev.summary)
	}

	coverageRatio := float64(best.coveredChars) / float64(totalEffectiveChars)

	aggSpeakerMatched := make(map[string]int)
	aggSpeakerPairs := make(map[string][]AlignedSegmentPair)
	for i, es := range extSegs {
		pair, ok := best.bestLeftByExtIdx[i]
		if !ok {
			continue
		}
		lbl := strings.TrimSpace(es.seg.SpeakerLabel)
		if lbl == "" {
			continue
		}
		aggSpeakerMatched[lbl] += pair.MatchedChars
		aggSpeakerPairs[lbl] = append(aggSpeakerPairs[lbl], pair)
	}
	var aggSelfMatches []SpeakerSelfMatch
	for lbl, matched := range aggSpeakerMatched {
		if matched <= 0 {
			continue
		}
		total := speakerTotals[lbl]
		ratio := 0.0
		if total > 0 {
			ratio = min(1.0, float64(matched)/float64(total))
		}
		aggSelfMatches = append(aggSelfMatches, SpeakerSelfMatch{
			SpeakerLabel:    lbl,
			MatchedChars:    matched,
			TotalChars:      total,
			MatchRatio:      ratio,
			AlignedSegments: aggSpeakerPairs[lbl],
		})
	}
	sortSpeakerSelfMatches(aggSelfMatches)

	primary := best.members[0].summary
	maxAllowedUncovered := max(opts.MaxUncoveredChars, int(math.Round(longMeetingUncovRatio*float64(totalEffectiveChars))))
	isDup := totalEffectiveChars >= opts.MinEffectiveChars &&
		best.coveredChars >= opts.MinCoveredChars &&
		coverageRatio >= opts.MinCoverageRatio &&
		best.uncoveredChars <= maxAllowedUncovered &&
		best.maxContig <= opts.MaxContiguousUncov &&
		best.outsideChars < opts.MaxOutsideDualUncoveredChars &&
		primary.DualSessionID != ""

	return Analysis{
		IsDuplicate:                  isDup,
		PrimaryDualSessionID:         primary.DualSessionID,
		OffsetMs:                     primary.OffsetMs,
		TotalEffectiveChars:          totalEffectiveChars,
		CoveredChars:                 best.coveredChars,
		CoverageRatio:                coverageRatio,
		UncoveredChars:               best.uncoveredChars,
		MaxContiguousUncoveredChars:  best.maxContig,
		OutsideDualUncoveredChars:    best.outsideChars,
		OutsideDualUncoveredSegments: best.outsideSegCount,
		DualMatches:                  dualMatches,
		SelfSpeakerMatches:           aggSelfMatches,
	}
}
