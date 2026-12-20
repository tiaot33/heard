package dedup

import (
	"cmp"
	"math"
	"slices"
	"strings"
)

const (
	defaultEchoMaxLagMs              = 3500
	defaultEchoMaxLeadMs             = 1500
	defaultEchoMinSegmentUnits       = 4
	defaultEchoMinRecall             = 0.65
	defaultEchoShortMaxUnits         = 5
	defaultEchoShortMinRecall        = 0.75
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
	MinSegmentUnits       int
	MinRecall             float64
	ShortMaxUnits         int
	ShortMinRecall        float64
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
		MinSegmentUnits:       defaultEchoMinSegmentUnits,
		MinRecall:             defaultEchoMinRecall,
		ShortMaxUnits:         defaultEchoShortMaxUnits,
		ShortMinRecall:        defaultEchoShortMinRecall,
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
		// slightly after remote playback (with bounded ASR timestamp jitter on either side).
		var (
			validPairs     []unitPair
			validMask      = make([]bool, len(run.units))
			sumSignedLagMs int64
		)
		for _, p := range align.matchedPairs {
			signedLag := run.units[p.extIdx].timeMs - rightStream.units[p.dualIdx].timeMs
			if signedLag < -opts.MaxLeadMs || signedLag > opts.MaxLagMs {
				continue
			}
			validPairs = append(validPairs, p)
			validMask[p.extIdx] = true
			sumSignedLagMs += signedLag
		}
		if len(validPairs) == 0 {
			continue
		}

		matchedWeight := 0
		for i, cov := range validMask {
			if cov {
				matchedWeight += run.units[i].weight
			}
		}
		if matchedWeight < opts.MinSegmentUnits {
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
