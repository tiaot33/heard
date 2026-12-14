package dedup

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
)

const (
	defaultMaxClockOffset      = 5 * time.Minute
	defaultOffsetBin           = 2 * time.Second
	defaultLocalAlignTolerance = 15 * time.Second
	defaultMinEffectiveChars   = 20
	defaultMinCoveredChars     = 20
	defaultMinCoverageRatio    = 0.75
	defaultMaxUncoveredChars   = 80
	defaultMaxContiguousUncov  = 50
	defaultMinSegBigramRecall  = 0.45

	minEffectiveSegmentRunes = 3
	maxBigramPostingLen      = 40
	shortSegStrictMaxRunes   = 4
	shortSegMinRecall        = 0.65
)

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
	MaxClockOffset      time.Duration
	OffsetBin           time.Duration
	LocalAlignTolerance time.Duration
	MinEffectiveChars   int
	MinCoveredChars     int
	MinCoverageRatio    float64
	MaxUncoveredChars   int
	MaxContiguousUncov  int
	MinSegBigramRecall  float64
}

type Analysis struct {
	IsDuplicate                 bool
	PrimaryDualSessionID        string
	OffsetMs                    int64
	TotalEffectiveChars         int
	CoveredChars                int
	CoverageRatio               float64
	UncoveredChars              int
	MaxContiguousUncoveredChars int
	DualMatches                 []DualMatchSummary
	SelfSpeakerMatches          []SpeakerSelfMatch
}

func DefaultOptions() Options {
	return Options{
		MaxClockOffset:      defaultMaxClockOffset,
		OffsetBin:           defaultOffsetBin,
		LocalAlignTolerance: defaultLocalAlignTolerance,
		MinEffectiveChars:   defaultMinEffectiveChars,
		MinCoveredChars:     defaultMinCoveredChars,
		MinCoverageRatio:    defaultMinCoverageRatio,
		MaxUncoveredChars:   defaultMaxUncoveredChars,
		MaxContiguousUncov:  defaultMaxContiguousUncov,
		MinSegBigramRecall:  defaultMinSegBigramRecall,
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
	return opts
}

type bigram uint64

func makeBigram(a, b rune) bigram {
	return (bigram(uint32(a)) << 32) | bigram(uint32(b))
}

type normSeg struct {
	seg        Segment
	norm       []rune
	absStartMs int64
	absEndMs   int64
	isLeft     bool
}

type bigramPos struct {
	segIdx int
	timeMs int64
}

func normalizeRunes(text string) []rune {
	out := make([]rune, 0, len(text))
	for _, r := range text {
		if r >= 0xFF01 && r <= 0xFF5E {
			r = r - 0xFF01 + 0x21
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			out = append(out, unicode.ToLower(r))
		}
	}
	return out
}

func isLeftTrack(seg Segment) bool {
	return seg.Channel == "left" || seg.SpeakerLabel == "[我]"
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
		norm := normalizeRunes(seg.Text)
		if len(norm) == 0 {
			continue
		}
		sMs := max(int64(0), seg.StartMs)
		eMs := max(sMs, seg.EndMs)
		out = append(out, normSeg{
			seg:        seg,
			norm:       norm,
			absStartMs: baseMs + sMs,
			absEndMs:   baseMs + eMs,
			isLeft:     isLeftTrack(seg),
		})
	}
	return out
}

func interpolatedBigramTimeMs(ns normSeg, bigramIdx int) int64 {
	dur := ns.absEndMs - ns.absStartMs
	numBigrams := len(ns.norm) - 1
	if dur <= 0 || numBigrams <= 0 {
		return ns.absStartMs
	}
	return ns.absStartMs + dur*int64(2*bigramIdx+1)/int64(2*numBigrams)
}

func buildDualBigramIndex(dualSegs []normSeg) map[bigram][]bigramPos {
	idx := make(map[bigram][]bigramPos, len(dualSegs)*8)
	for segIdx, ds := range dualSegs {
		if len(ds.norm) < minEffectiveSegmentRunes {
			continue
		}
		for i := range len(ds.norm) - 1 {
			bg := makeBigram(ds.norm[i], ds.norm[i+1])
			list := idx[bg]
			if len(list) > maxBigramPostingLen {
				continue
			}
			idx[bg] = append(list, bigramPos{
				segIdx: segIdx,
				timeMs: interpolatedBigramTimeMs(ds, i),
			})
		}
	}
	return idx
}

func estimateClockOffset(extSegs, dualSegs []normSeg, dualIdx map[bigram][]bigramPos, opts Options) (int64, bool) {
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
	}
	var samples []voteSample

	for _, es := range extSegs {
		if len(es.norm) < minEffectiveSegmentRunes {
			continue
		}
		for i := range len(es.norm) - 1 {
			bg := makeBigram(es.norm[i], es.norm[i+1])
			postings := dualIdx[bg]
			if len(postings) == 0 || len(postings) > maxBigramPostingLen {
				continue
			}
			tExt := interpolatedBigramTimeMs(es, i)
			w := 1.0 / float64(len(postings))
			for _, p := range postings {
				delta := tExt - p.timeMs
				if delta < -maxVoteMs || delta > maxVoteMs {
					continue
				}
				b := int64(math.Round(float64(delta) / float64(binMs)))
				bins[b] += w
				samples = append(samples, voteSample{deltaMs: delta, weight: w})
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
	for _, s := range samples {
		if abs64(s.deltaMs-centerMs) <= refineRadiusMs {
			sumWeighted += float64(s.deltaMs) * s.weight
			sumWeights += s.weight
		}
	}

	refinedMs := centerMs
	if sumWeights > 0 {
		refinedMs = int64(math.Round(sumWeighted / sumWeights))
	}
	if abs64(refinedMs) > maxOffsetMs {
		return 0, false
	}
	return refinedMs, true
}

func minRecallForLength(runeLen int, baseMin float64) float64 {
	if runeLen <= shortSegStrictMaxRunes {
		return max(baseMin, shortSegMinRecall)
	}
	return baseMin
}

func bigramMultisetRecall(extRunes []rune, targetCounts map[bigram]int) (float64, int) {
	totalBigrams := len(extRunes) - 1
	if totalBigrams <= 0 || len(targetCounts) == 0 {
		return 0, 0
	}
	extCounts := make(map[bigram]int, totalBigrams)
	for i := range totalBigrams {
		extCounts[makeBigram(extRunes[i], extRunes[i+1])]++
	}
	matchedBigrams := 0
	for bg, cnt := range extCounts {
		if tCnt := targetCounts[bg]; tCnt > 0 {
			matchedBigrams += min(cnt, tCnt)
		}
	}
	recall := float64(matchedBigrams) / float64(totalBigrams)
	matchedChars := int(math.Round(recall * float64(len(extRunes))))
	return recall, matchedChars
}

func buildBigramCountsFromRunes(runes []rune) map[bigram]int {
	if len(runes) < 2 {
		return nil
	}
	counts := make(map[bigram]int, len(runes)-1)
	for i := range len(runes) - 1 {
		counts[makeBigram(runes[i], runes[i+1])]++
	}
	return counts
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

type evaluatedDual struct {
	dualStart        time.Time
	summary          DualMatchSummary
	coveredExt       []bool
	bestLeftByExtIdx map[int]AlignedSegmentPair
}

func evaluateAgainstDual(extSegs []normSeg, dual SessionInput, opts Options) (evaluatedDual, bool) {
	dualSegs := prepareSegments(dual)
	if len(dualSegs) == 0 {
		return evaluatedDual{}, false
	}

	dualIdx := buildDualBigramIndex(dualSegs)
	if len(dualIdx) == 0 {
		return evaluatedDual{}, false
	}

	offsetMs, ok := estimateClockOffset(extSegs, dualSegs, dualIdx, opts)
	if !ok {
		return evaluatedDual{}, false
	}

	maxEndPrefix := make([]int64, len(dualSegs))
	var runningMax int64
	for i, ds := range dualSegs {
		if ds.absEndMs > runningMax {
			runningMax = ds.absEndMs
		}
		maxEndPrefix[i] = runningMax
	}

	tolMs := opts.LocalAlignTolerance.Milliseconds()
	coveredExt := make([]bool, len(extSegs))
	bestLeftByExtIdx := make(map[int]AlignedSegmentPair)

	var (
		coveredChars     int
		leftCoveredChars int
		leftCursor       int
	)

	speakerTotals := make(map[string]int)
	speakerMatched := make(map[string]int)
	speakerPairs := make(map[string][]AlignedSegmentPair)

	for extIdx, es := range extSegs {
		if len(es.norm) < minEffectiveSegmentRunes {
			continue
		}
		lbl := strings.TrimSpace(es.seg.SpeakerLabel)
		if lbl != "" {
			speakerTotals[lbl] += len(es.norm)
		}

		projStart := es.absStartMs - offsetMs
		projEnd := es.absEndMs - offsetMs
		projMid := (projStart + projEnd) / 2
		winStart := projStart - tolMs
		winEnd := projEnd + tolMs

		for leftCursor < len(dualSegs) && maxEndPrefix[leftCursor] < winStart {
			leftCursor++
		}

		var (
			fullRunes      []rune
			leftRunes      []rune
			leftCandidates []normSeg
		)
		for j := leftCursor; j < len(dualSegs); j++ {
			ds := dualSegs[j]
			if ds.absStartMs > winEnd {
				break
			}
			if ds.absEndMs < winStart {
				continue
			}
			fullRunes = append(fullRunes, ds.norm...)
			if ds.isLeft {
				leftRunes = append(leftRunes, ds.norm...)
				leftCandidates = append(leftCandidates, ds)
			}
		}

		if len(fullRunes) < 2 {
			continue
		}

		threshold := minRecallForLength(len(es.norm), opts.MinSegBigramRecall)
		fullCounts := buildBigramCountsFromRunes(fullRunes)
		fullRecall, _ := bigramMultisetRecall(es.norm, fullCounts)

		var (
			leftRecall  float64
			leftMatched int
		)
		if len(leftRunes) >= 2 {
			leftCounts := buildBigramCountsFromRunes(leftRunes)
			leftRecall, leftMatched = bigramMultisetRecall(es.norm, leftCounts)
		}

		bestRecall := max(fullRecall, leftRecall)
		if bestRecall >= threshold {
			coveredExt[extIdx] = true
			coveredChars += len(es.norm)
		}

		if leftRecall >= threshold {
			leftCoveredChars += len(es.norm)
			bestDualID := pickBestLeftDualSegment(es.norm, projMid, leftCandidates)
			pair := AlignedSegmentPair{
				ExternalSegmentID: es.seg.ID,
				DualSegmentID:     bestDualID,
				ExternalStartMs:   es.seg.StartMs,
				ExternalEndMs:     es.seg.EndMs,
				MatchedChars:      leftMatched,
				Recall:            leftRecall,
			}
			bestLeftByExtIdx[extIdx] = pair
			if lbl != "" {
				speakerMatched[lbl] += leftMatched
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
		dualStart: dual.StartedAt.UTC(),
		summary: DualMatchSummary{
			DualSessionID:      dual.SessionID,
			OffsetMs:           offsetMs,
			CoveredChars:       coveredChars,
			LeftCoveredChars:   leftCoveredChars,
			SpeakerSelfMatches: selfMatches,
		},
		coveredExt:       coveredExt,
		bestLeftByExtIdx: bestLeftByExtIdx,
	}, true
}

func pickBestLeftDualSegment(extNorm []rune, projMid int64, candidates []normSeg) int64 {
	if len(candidates) == 0 {
		return 0
	}
	var (
		bestID     int64
		bestRecall = -1.0
		bestDist   = int64(math.MaxInt64)
	)
	for _, ds := range candidates {
		counts := buildBigramCountsFromRunes(ds.norm)
		rec, _ := bigramMultisetRecall(extNorm, counts)
		mid := (ds.absStartMs + ds.absEndMs) / 2
		dist := abs64(mid - projMid)
		if rec > bestRecall || (rec == bestRecall && dist < bestDist) || (rec == bestRecall && dist == bestDist && ds.seg.ID < bestID) {
			bestRecall = rec
			bestDist = dist
			bestID = ds.seg.ID
		}
	}
	return bestID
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
		if len(es.norm) < minEffectiveSegmentRunes {
			continue
		}
		totalEffectiveChars += len(es.norm)
		if lbl := strings.TrimSpace(es.seg.SpeakerLabel); lbl != "" {
			speakerTotals[lbl] += len(es.norm)
		}
	}

	if totalEffectiveChars == 0 || len(duals) == 0 {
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

	slices.SortFunc(evaluated, func(a, b evaluatedDual) int {
		if c := cmp.Compare(b.summary.CoveredChars, a.summary.CoveredChars); c != 0 {
			return c
		}
		if c := a.dualStart.Compare(b.dualStart); c != 0 {
			return c
		}
		return cmp.Compare(a.summary.DualSessionID, b.summary.DualSessionID)
	})

	coveredByAny := make([]bool, len(extSegs))
	bestLeftPair := make(map[int]AlignedSegmentPair)
	dualMatches := make([]DualMatchSummary, 0, len(evaluated))

	for _, ev := range evaluated {
		dualMatches = append(dualMatches, ev.summary)
		for i, cov := range ev.coveredExt {
			if cov {
				coveredByAny[i] = true
			}
		}
		for extIdx, pair := range ev.bestLeftByExtIdx {
			cur, exists := bestLeftPair[extIdx]
			if !exists || pair.Recall > cur.Recall || (pair.Recall == cur.Recall && pair.MatchedChars > cur.MatchedChars) {
				bestLeftPair[extIdx] = pair
			}
		}
	}

	var (
		coveredChars   int
		uncoveredChars int
		curContig      int
		maxContig      int
	)
	for i, es := range extSegs {
		if len(es.norm) < minEffectiveSegmentRunes {
			continue
		}
		if coveredByAny[i] {
			coveredChars += len(es.norm)
			curContig = 0
		} else {
			uncoveredChars += len(es.norm)
			curContig += len(es.norm)
			if curContig > maxContig {
				maxContig = curContig
			}
		}
	}

	coverageRatio := float64(coveredChars) / float64(totalEffectiveChars)

	aggSpeakerMatched := make(map[string]int)
	aggSpeakerPairs := make(map[string][]AlignedSegmentPair)
	for i, es := range extSegs {
		pair, ok := bestLeftPair[i]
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

	primary := evaluated[0].summary
	isDup := totalEffectiveChars >= opts.MinEffectiveChars &&
		coveredChars >= opts.MinCoveredChars &&
		coverageRatio >= opts.MinCoverageRatio &&
		uncoveredChars <= opts.MaxUncoveredChars &&
		maxContig <= opts.MaxContiguousUncov &&
		primary.DualSessionID != ""

	return Analysis{
		IsDuplicate:                 isDup,
		PrimaryDualSessionID:        primary.DualSessionID,
		OffsetMs:                    primary.OffsetMs,
		TotalEffectiveChars:         totalEffectiveChars,
		CoveredChars:                coveredChars,
		CoverageRatio:               coverageRatio,
		UncoveredChars:              uncoveredChars,
		MaxContiguousUncoveredChars: maxContig,
		DualMatches:                 dualMatches,
		SelfSpeakerMatches:          aggSelfMatches,
	}
}
