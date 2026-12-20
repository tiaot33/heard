package dedup

import (
	"cmp"
	"math"
	"slices"
	"strings"
)

const (
	defaultEchoMaxLagMs              = 1500
	defaultEchoMaxLeadMs             = 800
	defaultEchoMinOverlapRatio       = 0.50
	defaultEchoMinSegmentUnits       = 4
	defaultEchoMinRecall             = 0.85
	defaultEchoShortMaxUnits         = 6
	defaultEchoShortMinRecall        = 0.90
	defaultEchoMinRightSpanCoverage  = 0.75
	defaultEchoMaxUnmatchedRunWeight = 2
	defaultEchoSevereMinSegments     = 3
	defaultEchoSevereRatioMinSegs    = 2
	defaultEchoSevereMinBleedRatio   = 0.25
	defaultEchoSevereMinRemovedChars = 30
	defaultEchoSevereCharBleedRatio  = 0.20
)

// EchoOptions controls intra-session dual-track speakerphone echo bleed detection.
type EchoOptions struct {
	MaxLagMs              int64
	MaxLeadMs             int64
	MinOverlapRatio       float64
	MinSegmentUnits       int
	MinRecall             float64
	ShortMaxUnits         int
	ShortMinRecall        float64
	MinRightSpanCoverage  float64
	MaxUnmatchedRunWeight int
	SevereMinSegments     int
	SevereRatioMinSegs    int
	SevereMinBleedRatio   float64
	SevereMinRemovedChars int
	SevereCharBleedRatio  float64
}

func DefaultEchoOptions() EchoOptions {
	return EchoOptions{
		MaxLagMs:              defaultEchoMaxLagMs,
		MaxLeadMs:             defaultEchoMaxLeadMs,
		MinOverlapRatio:       defaultEchoMinOverlapRatio,
		MinSegmentUnits:       defaultEchoMinSegmentUnits,
		MinRecall:             defaultEchoMinRecall,
		ShortMaxUnits:         defaultEchoShortMaxUnits,
		ShortMinRecall:        defaultEchoShortMinRecall,
		MinRightSpanCoverage:  defaultEchoMinRightSpanCoverage,
		MaxUnmatchedRunWeight: defaultEchoMaxUnmatchedRunWeight,
		SevereMinSegments:     defaultEchoSevereMinSegments,
		SevereRatioMinSegs:    defaultEchoSevereRatioMinSegs,
		SevereMinBleedRatio:   defaultEchoSevereMinBleedRatio,
		SevereMinRemovedChars: defaultEchoSevereMinRemovedChars,
		SevereCharBleedRatio:  defaultEchoSevereCharBleedRatio,
	}
}

func normalizeEchoOptions(opts EchoOptions) EchoOptions {
	def := DefaultEchoOptions()
	if opts.MaxLagMs <= 0 {
		opts.MaxLagMs = def.MaxLagMs
	}
	if opts.MaxLeadMs <= 0 {
		opts.MaxLeadMs = def.MaxLeadMs
	}
	if opts.MinOverlapRatio <= 0 || opts.MinOverlapRatio > 1 {
		opts.MinOverlapRatio = def.MinOverlapRatio
	}
	if opts.MinSegmentUnits <= 0 {
		opts.MinSegmentUnits = def.MinSegmentUnits
	}
	if opts.MinRecall <= 0 || opts.MinRecall > 1 {
		opts.MinRecall = def.MinRecall
	}
	if opts.ShortMaxUnits <= 0 {
		opts.ShortMaxUnits = def.ShortMaxUnits
	}
	if opts.ShortMinRecall <= 0 || opts.ShortMinRecall > 1 {
		opts.ShortMinRecall = def.ShortMinRecall
	}
	if opts.MinRightSpanCoverage <= 0 || opts.MinRightSpanCoverage > 1 {
		opts.MinRightSpanCoverage = def.MinRightSpanCoverage
	}
	if opts.MaxUnmatchedRunWeight <= 0 {
		opts.MaxUnmatchedRunWeight = def.MaxUnmatchedRunWeight
	}
	if opts.SevereMinSegments <= 0 {
		opts.SevereMinSegments = def.SevereMinSegments
	}
	if opts.SevereRatioMinSegs <= 0 {
		opts.SevereRatioMinSegs = def.SevereRatioMinSegs
	}
	if opts.SevereMinBleedRatio <= 0 || opts.SevereMinBleedRatio > 1 {
		opts.SevereMinBleedRatio = def.SevereMinBleedRatio
	}
	if opts.SevereMinRemovedChars <= 0 {
		opts.SevereMinRemovedChars = def.SevereMinRemovedChars
	}
	if opts.SevereCharBleedRatio <= 0 || opts.SevereCharBleedRatio > 1 {
		opts.SevereCharBleedRatio = def.SevereCharBleedRatio
	}
	return opts
}

// EchoAnalysis summarizes dual-track speakerphone echo detection and removal.
type EchoAnalysis struct {
	TotalLeftSegments   int     `json:"total_left_segments"`
	EchoSegmentsRemoved int     `json:"echo_segments_removed"`
	TotalLeftChars      int     `json:"total_left_chars"`
	RemovedLeftChars    int     `json:"removed_left_chars"`
	EchoBleedRatio      float64 `json:"echo_bleed_ratio"`
	EchoDetected        bool    `json:"echo_detected"`
	RemovedLeftIndices  []int   `json:"-"`
}

// AnalyzeDualTrackEcho compares left-track ([我]) segments against right-track (spk_X)
// segments from the same dual-track recording to detect speakerphone echo crosstalk.
// Left segments whose normalized text strongly matches right-track speech within the
// acoustic echo time window are flagged for removal; real overlapping user speech
// with distinct content or non-echo timing is preserved.
func AnalyzeDualTrackEcho(left, right []Segment, opts EchoOptions) EchoAnalysis {
	opts = normalizeEchoOptions(opts)

	totalLeft := 0
	totalLeftWeight := 0
	type indexedNormSeg struct {
		origIdx int
		ns      normSeg
		weight  int
	}
	leftNorms := make([]indexedNormSeg, 0, len(left))
	for i, seg := range left {
		if strings.TrimSpace(seg.Text) == "" {
			continue
		}
		totalLeft++
		units := tokenizeUnits(seg.Text)
		if len(units) == 0 {
			continue
		}
		sMs := max(int64(0), seg.StartMs)
		eMs := max(sMs, seg.EndMs)
		assignUnitTimes(units, sMs, eMs)
		w := 0
		for _, u := range units {
			w += unitWeight(u)
		}
		totalLeftWeight += w
		leftNorms = append(leftNorms, indexedNormSeg{
			origIdx: i,
			ns: normSeg{
				seg:        seg,
				units:      units,
				absStartMs: sMs,
				absEndMs:   eMs,
				isLeft:     true,
			},
			weight: w,
		})
	}

	if totalLeft == 0 || len(right) == 0 {
		return EchoAnalysis{
			TotalLeftSegments: totalLeft,
			TotalLeftChars:    totalLeftWeight,
		}
	}

	rightNorms := prepareRelativeSegments(right)
	if len(rightNorms) == 0 {
		return EchoAnalysis{
			TotalLeftSegments: totalLeft,
			TotalLeftChars:    totalLeftWeight,
		}
	}

	// Build a unified right-track stream (merging adjacent remote turns across speaker switches
	// when the time gap is small, because speakerphone bleed into the local mic does not care
	// about remote diarization speaker label boundaries).
	rightStream := buildEchoTrackStream(rightNorms)
	if len(rightStream.units) == 0 {
		return EchoAnalysis{
			TotalLeftSegments: totalLeft,
			TotalLeftChars:    totalLeftWeight,
		}
	}

	slices.SortFunc(leftNorms, func(a, b indexedNormSeg) int {
		if c := cmp.Compare(a.ns.absStartMs, b.ns.absStartMs); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ns.absEndMs, b.ns.absEndMs); c != 0 {
			return c
		}
		return cmp.Compare(a.origIdx, b.origIdx)
	})

	tolMs := max(opts.MaxLagMs, opts.MaxLeadMs)
	var (
		removedIndices []int
		removedWeight  int
	)

	for _, item := range leftNorms {
		if item.weight < opts.MinSegmentUnits {
			continue
		}
		run := buildSingleSegmentExtRun(item.origIdx, item.ns)
		align := alignRunToTrack(run, rightStream, 0, tolMs)
		if align.matchedWeight == 0 || len(align.matchedPairs) == 0 {
			continue
		}

		// Verify acoustic echo timing: left mic receives speakerphone bleed roughly at or
		// slightly after remote playback (with bounded ASR timestamp jitter on either side),
		// and genuine acoustic echo overlaps in time with the matched right-track playback.
		var (
			validPairs     []unitPair
			validMask      = make([]bool, len(run.units))
			matchedDualIdx = make(map[int]bool, len(align.matchedPairs))
			sumSignedLagMs int64
			minDualIdx     = -1
			maxDualIdx     = -1
		)
		for _, p := range align.matchedPairs {
			signedLag := run.units[p.extIdx].timeMs - rightStream.units[p.dualIdx].timeMs
			if signedLag < -opts.MaxLeadMs || signedLag > opts.MaxLagMs {
				continue
			}
			validPairs = append(validPairs, p)
			validMask[p.extIdx] = true
			matchedDualIdx[p.dualIdx] = true
			sumSignedLagMs += signedLag
			if minDualIdx < 0 || p.dualIdx < minDualIdx {
				minDualIdx = p.dualIdx
			}
			if p.dualIdx > maxDualIdx {
				maxDualIdx = p.dualIdx
			}
		}
		if len(validPairs) == 0 || minDualIdx < 0 || maxDualIdx < minDualIdx {
			continue
		}

		// Require genuine temporal overlap between the left segment and the matched right-track
		// span so a separate reply turn spoken after remote stops is never misclassified as echo.
		rightSpanStartMs := rightStream.units[minDualIdx].timeMs
		if minDualIdx == 0 || rightStream.units[minDualIdx-1].segID != rightStream.units[minDualIdx].segID {
			rightSpanStartMs = rightStream.units[minDualIdx].segStartMs
		}
		rightSpanEndMs := rightStream.units[maxDualIdx].timeMs
		if maxDualIdx+1 == len(rightStream.units) || rightStream.units[maxDualIdx+1].segID != rightStream.units[maxDualIdx].segID {
			rightSpanEndMs = rightStream.units[maxDualIdx].segEndMs
		}
		rightSpanEndMs = max(rightSpanStartMs, rightSpanEndMs)

		startLagMs := item.ns.absStartMs - rightSpanStartMs
		endLagMs := item.ns.absEndMs - rightSpanEndMs
		if startLagMs < -opts.MaxLeadMs || startLagMs > opts.MaxLagMs {
			continue
		}
		if endLagMs < -opts.MaxLeadMs || endLagMs > opts.MaxLagMs {
			continue
		}

		leftDurMs := item.ns.absEndMs - item.ns.absStartMs
		if leftDurMs > 0 {
			overlapMs := min(item.ns.absEndMs, rightSpanEndMs) - max(item.ns.absStartMs, rightSpanStartMs)
			if overlapMs <= 0 || float64(overlapMs)/float64(leftDurMs) < opts.MinOverlapRatio {
				continue
			}
		} else if item.ns.absStartMs > rightSpanEndMs {
			continue
		}

		matchedWeight := 0
		maxUnmatchedRun := 0
		curUnmatchedRun := 0
		for i, cov := range validMask {
			w := run.units[i].weight
			if cov {
				matchedWeight += w
				curUnmatchedRun = 0
			} else {
				curUnmatchedRun += w
				if curUnmatchedRun > maxUnmatchedRun {
					maxUnmatchedRun = curUnmatchedRun
				}
			}
		}
		if matchedWeight < opts.MinSegmentUnits {
			continue
		}
		// Never drop an entire left-track segment that contains a coherent unmatched local clause
		// (e.g. echo prefix + "但我坚决反对").
		if maxUnmatchedRun > opts.MaxUnmatchedRunWeight {
			continue
		}

		recall := float64(matchedWeight) / float64(item.weight)
		minRecall := opts.MinRecall
		if item.weight <= opts.ShortMaxUnits {
			minRecall = max(minRecall, opts.ShortMinRecall)
		}
		if recall < minRecall {
			continue
		}

		// Verify right-span coverage (length ratio / precision against the matched right span)
		// so sparse accidental matches over a longer remote utterance are never dropped.
		rightSpanWeight := 0
		for di := minDualIdx; di <= maxDualIdx; di++ {
			rightSpanWeight += unitWeight(rightStream.units[di].tokenUnit)
		}
		if rightSpanWeight <= 0 || float64(matchedWeight)/float64(rightSpanWeight) < opts.MinRightSpanCoverage {
			continue
		}

		// Never drop a left segment when negation or polarity markers differ from the matched
		// right-track span (e.g. "一定要完成" vs "一定不要完成", "can" vs "can't").
		if hasEchoNegationMismatch(run.units, validMask, rightStream.units[minDualIdx:maxDualIdx+1], minDualIdx, matchedDualIdx) {
			continue
		}

		meanLagMs := sumSignedLagMs / int64(len(validPairs))
		if meanLagMs < -opts.MaxLeadMs || meanLagMs > opts.MaxLagMs {
			continue
		}

		// Confirmed speakerphone echo segment: consume matched right-track units so each
		// remote phrase only explains its own echo occurrence.
		rightStream.recordConsumed(validPairs)
		removedIndices = append(removedIndices, item.origIdx)
		removedWeight += item.weight
	}

	slices.Sort(removedIndices)
	removedCount := len(removedIndices)

	segRatio := 0.0
	if totalLeft > 0 {
		segRatio = float64(removedCount) / float64(totalLeft)
	}
	charRatio := 0.0
	if totalLeftWeight > 0 {
		charRatio = float64(removedWeight) / float64(totalLeftWeight)
	}
	bleedRatio := math.Round(segRatio*10000) / 10000

	severe := removedCount >= opts.SevereMinSegments ||
		(removedCount >= opts.SevereRatioMinSegs && segRatio >= opts.SevereMinBleedRatio) ||
		(removedWeight >= opts.SevereMinRemovedChars && charRatio >= opts.SevereCharBleedRatio)

	return EchoAnalysis{
		TotalLeftSegments:   totalLeft,
		EchoSegmentsRemoved: removedCount,
		TotalLeftChars:      totalLeftWeight,
		RemovedLeftChars:    removedWeight,
		EchoBleedRatio:      bleedRatio,
		EchoDetected:        severe,
		RemovedLeftIndices:  removedIndices,
	}
}

func prepareRelativeSegments(segs []Segment) []normSeg {
	sorted := slices.Clone(segs)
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
		assignUnitTimes(units, sMs, eMs)
		out = append(out, normSeg{
			seg:        seg,
			units:      units,
			absStartMs: sMs,
			absEndMs:   eMs,
			isLeft:     false,
		})
	}
	return out
}

func buildSingleSegmentExtRun(origIdx int, ns normSeg) extRun {
	units := make([]extStreamUnit, 0, len(ns.units))
	totalWeight := 0
	for _, u := range ns.units {
		w := unitWeight(u)
		units = append(units, extStreamUnit{
			tokenUnit:   u,
			weight:      w,
			origSegIdx:  origIdx,
			origSegID:   ns.seg.ID,
			origStartMs: ns.seg.StartMs,
			origEndMs:   ns.seg.EndMs,
			segStartMs:  ns.absStartMs,
			segEndMs:    ns.absEndMs,
		})
		totalWeight += w
	}
	return extRun{
		speakerLabel: ns.seg.SpeakerLabel,
		units:        units,
		absStartMs:   ns.absStartMs,
		absEndMs:     ns.absEndMs,
		totalWeight:  totalWeight,
	}
}

func buildEchoTrackStream(rightSegs []normSeg) *trackStream {
	var (
		units        []dualStreamUnit
		runBreaks    []bool
		runID        int
		hasPrev      bool
		prevEndMs    int64
		prevKind     unitKind
		prevEndPunct bool
	)
	for _, ds := range rightSegs {
		gap := ds.absStartMs - prevEndMs
		sameRun := hasPrev && gap <= mergeSameTrackMaxGapMs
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
		prevEndMs = max(prevEndMs, ds.absEndMs)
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

var echoEnglishNegationWords = map[string]struct{}{
	"no": {}, "not": {}, "never": {}, "none": {}, "nothing": {}, "neither": {}, "nor": {},
	"cannot": {}, "cant": {}, "dont": {}, "doesnt": {}, "didnt": {}, "wont": {}, "wouldnt": {},
	"shouldnt": {}, "couldnt": {}, "isnt": {}, "arent": {}, "wasnt": {}, "werent": {},
	"hasnt": {}, "havent": {}, "hadnt": {}, "mustnt": {}, "neednt": {},
	"don": {}, "doesn": {}, "didn": {}, "won": {}, "wouldn": {}, "shouldn": {}, "couldn": {},
	"isn": {}, "aren": {}, "wasn": {}, "weren": {}, "hasn": {}, "haven": {}, "hadn": {},
	"disagree": {}, "oppose": {}, "reject": {}, "cancel": {}, "refuse": {}, "stop": {},
}

func isNegationUnit(u tokenUnit, next *tokenUnit) bool {
	if u.kind == unitCJK {
		switch u.cjkRune {
		case '不', '没', '别', '勿', '非', '未', '无', '否', '反', '莫':
			return true
		}
		return false
	}
	if u.kind == unitWord {
		if _, ok := echoEnglishNegationWords[u.text]; ok {
			return true
		}
		// Handle apostrophe-split contractions such as "can't" -> ["can", "t"].
		if next != nil && next.kind == unitWord && next.text == "t" && (u.text == "can" || strings.HasSuffix(u.text, "n")) {
			return true
		}
	}
	return false
}

func hasEchoNegationMismatch(leftUnits []extStreamUnit, leftMatched []bool, rightSpan []dualStreamUnit, rightBaseIdx int, matchedDualIdx map[int]bool) bool {
	leftNegCount := 0
	for i := range leftUnits {
		var next *tokenUnit
		if i+1 < len(leftUnits) {
			next = &leftUnits[i+1].tokenUnit
		}
		if isNegationUnit(leftUnits[i].tokenUnit, next) {
			leftNegCount++
			if !leftMatched[i] {
				return true
			}
			// If this is an apostrophe-split contraction like "can't" where "t" was unmatched,
			// treat it as a polarity difference too.
			if next != nil && next.kind == unitWord && next.text == "t" && !leftMatched[i+1] {
				return true
			}
		}
	}

	rightNegCount := 0
	for i := range rightSpan {
		var next *tokenUnit
		if i+1 < len(rightSpan) {
			next = &rightSpan[i+1].tokenUnit
		}
		if isNegationUnit(rightSpan[i].tokenUnit, next) {
			rightNegCount++
			if !matchedDualIdx[rightBaseIdx+i] {
				return true
			}
			if next != nil && next.kind == unitWord && next.text == "t" && !matchedDualIdx[rightBaseIdx+i+1] {
				return true
			}
		}
	}

	return leftNegCount != rightNegCount
}
