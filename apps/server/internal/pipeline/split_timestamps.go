package pipeline

import (
	json "encoding/json/v2"
	"fmt"
	"math"
	"strings"
	"unicode"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

// SplitPartInput describes a single target sub-segment when splitting a raw
// transcript segment into K >= 2 sub-segments.
type SplitPartInput struct {
	Text        string
	SplitAnchor string
}

// SplitPartTiming holds the computed timestamp bounds and optional word-level
// alignment subset for a single split sub-segment.
type SplitPartTiming struct {
	StartMs     int64
	EndMs       int64
	WordsJSON   string
	WordAligned bool
}

const (
	maxBoundaryAnchorRunes   = 16
	maxSeamWindowRunes       = 8
	fuzzyAnchorMinSim        = 0.60
	fuzzySeamMinAvgSim       = 0.70
	fuzzySeamMinSideSim      = 0.40
	fuzzySeamStrongSingleSim = 0.85
	fuzzyScoreTieEpsilon     = 0.02
)

// SplitSegmentTimestamps splits raw's time interval [raw.StartMs, raw.EndMs]
// across K = len(parts) sub-segments.
//
// Hard validation: requires K >= 2, raw.StartMs >= 0, and
// raw.EndMs - raw.StartMs >= K (at least 1ms per sub-segment).
//
// Priority 1: local word-level alignment against raw.WordsJSON (preferring
// SplitAnchor exact -> normalized -> local fuzzy match, or adjacent part
// boundary alignment when SplitAnchor is omitted), preserving inter-word
// silence pauses and retaining subset words_json only when normalized text
// matches the matched word slice.
//
// Priority 2: if raw.WordsJSON has insufficient valid words or any split point
// cannot be reliably and monotonically placed, the entire segment falls back
// uniformly to effective-character-count proportional splitting with empty
// words_json on all sub-segments.
//
// Invariant: for every non-error return,
//
//	raw.StartMs <= out[0].StartMs < out[0].EndMs <= ... <= out[K-1].StartMs < out[K-1].EndMs <= raw.EndMs.
func SplitSegmentTimestamps(raw db.TranscriptSegment, parts []SplitPartInput) ([]SplitPartTiming, error) {
	k := len(parts)
	if k < 2 {
		return nil, &db.ValidationError{Msg: fmt.Sprintf("split requires at least 2 parts, got %d", k)}
	}
	if raw.StartMs < 0 {
		return nil, &db.ValidationError{Msg: fmt.Sprintf("raw segment start_ms must be non-negative, got %d", raw.StartMs)}
	}
	if raw.EndMs-raw.StartMs < int64(k) {
		return nil, &db.ValidationError{Msg: fmt.Sprintf("raw segment duration %dms is too short to split into %d parts", raw.EndMs-raw.StartMs, k)}
	}

	weights := make([]int, k)
	totalWeight := 0
	for i, p := range parts {
		w := max(1, effectiveRuneCount(p.Text))
		weights[i] = w
		totalWeight += w
	}

	words := parseClampedSplitWords(raw.WordsJSON, raw.StartMs, raw.EndMs)
	if len(words) >= k {
		if aligned, ok := tryWordAlignedSplit(raw, parts, weights, totalWeight, words); ok {
			return aligned, nil
		}
	}

	return proportionalSplit(raw.StartMs, raw.EndMs, weights, totalWeight), nil
}

type wordSeqIndex struct {
	words          []provider.ASRWord
	exactRunes     []rune
	exactWordStart []int
	exactWordEnd   []int
	normRunes      []rune
	normWordStart  []int
	normWordEnd    []int
	wordIsPunct    []bool
}

func buildWordSeqIndex(words []provider.ASRWord) wordSeqIndex {
	wCount := len(words)
	idx := wordSeqIndex{
		words:          words,
		exactWordStart: make([]int, wCount),
		exactWordEnd:   make([]int, wCount),
		normWordStart:  make([]int, wCount),
		normWordEnd:    make([]int, wCount),
		wordIsPunct:    make([]bool, wCount),
	}
	for i, w := range words {
		er := stripWhitespaceRunes(w.Text)
		idx.exactWordStart[i] = len(idx.exactRunes)
		idx.exactRunes = append(idx.exactRunes, er...)
		idx.exactWordEnd[i] = len(idx.exactRunes)

		nr := normalizeForAlignmentRunes(w.Text)
		idx.normWordStart[i] = len(idx.normRunes)
		idx.normRunes = append(idx.normRunes, nr...)
		idx.normWordEnd[i] = len(idx.normRunes)
		idx.wordIsPunct[i] = len(nr) == 0
	}
	return idx
}

func parseClampedSplitWords(wordsJSON string, rawStartMs, rawEndMs int64) []provider.ASRWord {
	trimmed := strings.TrimSpace(wordsJSON)
	if trimmed == "" {
		return nil
	}
	var parsed []provider.ASRWord
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil || len(parsed) == 0 {
		return nil
	}
	out := make([]provider.ASRWord, 0, len(parsed))
	for _, w := range parsed {
		text := strings.TrimSpace(w.Text)
		if text == "" || w.EndMs <= w.StartMs {
			continue
		}
		ws := max(rawStartMs, min(rawEndMs, w.StartMs))
		we := max(ws, min(rawEndMs, w.EndMs))
		if we <= ws {
			continue
		}
		conf := w.Confidence
		if math.IsNaN(conf) || math.IsInf(conf, 0) || conf < 0 {
			conf = 0
		} else if conf > 1 {
			conf = 1
		}
		out = append(out, provider.ASRWord{
			Text:       text,
			StartMs:    ws,
			EndMs:      we,
			Speaker:    strings.TrimSpace(w.Speaker),
			Confidence: conf,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func tryWordAlignedSplit(
	raw db.TranscriptSegment,
	parts []SplitPartInput,
	weights []int,
	totalWeight int,
	words []provider.ASRWord,
) ([]SplitPartTiming, bool) {
	k := len(parts)
	wCount := len(words)
	idx := buildWordSeqIndex(words)

	boundaries := make([]int, k-1)
	prefixWeight := 0
	prevB := 0

	for i := range k - 1 {
		prefixWeight += weights[i]
		minB := prevB + 1
		maxB := wCount - (k - 1 - i)
		if minB > maxB {
			return nil, false
		}

		expectedFrac := float64(prefixWeight) / float64(totalWeight)
		b, ok := findSplitWordBoundary(idx, parts[i], parts[i+1], prevB, minB, maxB, expectedFrac)
		if !ok || b < minB || b > maxB {
			return nil, false
		}
		boundaries[i] = b
		prevB = b
	}

	out := make([]SplitPartTiming, k)
	lo := 0
	for i := range k {
		hi := wCount
		if i < k-1 {
			hi = boundaries[i]
		}
		if hi <= lo {
			return nil, false
		}
		sliceWords := words[lo:hi]
		startMs := sliceWords[0].StartMs
		endMs := sliceWords[0].EndMs
		for _, w := range sliceWords[1:] {
			if w.StartMs < startMs {
				startMs = w.StartMs
			}
			if w.EndMs > endMs {
				endMs = w.EndMs
			}
		}

		partWordsJSON := ""
		partNorm := string(normalizeForAlignmentRunes(parts[i].Text))
		if partNorm != "" && partNorm == string(idx.normRunes[idx.normWordStart[lo]:idx.normWordEnd[hi-1]]) {
			partWordsJSON = encodeASRWordsJSON(sliceWords)
		}

		out[i] = SplitPartTiming{
			StartMs:     startMs,
			EndMs:       endMs,
			WordsJSON:   partWordsJSON,
			WordAligned: true,
		}
		lo = hi
	}

	if !timingsSatisfyInvariant(raw.StartMs, raw.EndMs, out) {
		return nil, false
	}
	return out, true
}

func findSplitWordBoundary(
	idx wordSeqIndex,
	leftPart SplitPartInput,
	rightPart SplitPartInput,
	prevB, minB, maxB int,
	expectedFrac float64,
) (int, bool) {
	wCount := len(idx.words)
	minExactStart := 0
	minNormStart := 0
	if prevB > 0 {
		minExactStart = idx.exactWordEnd[prevB-1]
		minNormStart = idx.normWordEnd[prevB-1]
	}
	expectedExactPos := expectedFrac * float64(len(idx.exactRunes))
	expectedNormPos := expectedFrac * float64(len(idx.normRunes))
	expectedWordB := expectedFrac * float64(wCount)

	anchor := strings.TrimSpace(leftPart.SplitAnchor)
	if anchor != "" {
		// Tier 1: exact substring match (case & punctuation preserved, whitespace ignored).
		if exactNeedle := stripWhitespaceRunes(anchor); len(exactNeedle) > 0 {
			if b, ok := matchRunesEndingBoundary(idx, idx.exactRunes, idx.exactWordStart, idx.exactWordEnd, exactNeedle, minExactStart, minB, maxB, expectedExactPos, expectedWordB); ok {
				return b, true
			}
		}
		// Tier 2: punctuation-stripped normalized match.
		normNeedle := normalizeForAlignmentRunes(anchor)
		if len(normNeedle) == 0 {
			return 0, false
		}
		if b, ok := matchRunesEndingBoundary(idx, idx.normRunes, idx.normWordStart, idx.normWordEnd, normNeedle, minNormStart, minB, maxB, expectedNormPos, expectedWordB); ok {
			return b, true
		}
		// Tier 3: local fuzzy sliding-window match for minor ASR typos.
		return matchFuzzyAnchorBoundary(idx, normNeedle, normalizeForAlignmentRunes(rightPart.Text), minNormStart, minB, maxB, expectedNormPos, expectedWordB)
	}

	// No split_anchor provided: align using adjacent sub-segment boundary texts.
	return matchAdjacentBoundary(idx, leftPart.Text, rightPart.Text, minExactStart, minNormStart, minB, maxB, expectedExactPos, expectedNormPos, expectedWordB)
}

func consumeTrailingPunctBoundary(idx wordSeqIndex, b, maxB int) int {
	for b < maxB && idx.wordIsPunct[b] {
		b++
	}
	return b
}

func mapRuneEndToWordBoundary(idx wordSeqIndex, wordStart, wordEnd []int, matchEnd, minB, maxB int) (int, bool, bool) {
	// Prefer exact word boundary first.
	for b := minB; b <= maxB; b++ {
		if wordEnd[b-1] == matchEnd {
			return consumeTrailingPunctBoundary(idx, b, maxB), true, true
		}
	}
	// Fallback: matchEnd fell strictly inside a multi-character word token;
	// snap to the closer edge of that word if it lies within [minB, maxB].
	for w := 0; w < len(wordStart); w++ {
		if wordStart[w] < matchEnd && matchEnd < wordEnd[w] {
			leftDist := matchEnd - wordStart[w]
			rightDist := wordEnd[w] - matchEnd
			var cand int
			if rightDist <= leftDist {
				cand = w + 1
			} else {
				cand = w
			}
			if cand < minB || cand > maxB {
				alt := w + 1
				if cand == w+1 {
					alt = w
				}
				if alt >= minB && alt <= maxB {
					cand = alt
				} else {
					return 0, false, false
				}
			}
			return consumeTrailingPunctBoundary(idx, cand, maxB), false, true
		}
	}
	return 0, false, false
}

func mapRuneStartToWordBoundary(idx wordSeqIndex, wordStart, wordEnd []int, matchStart, minB, maxB int) (int, bool, bool) {
	for b := minB; b <= maxB; b++ {
		if wordStart[b] == matchStart {
			return consumeTrailingPunctBoundary(idx, b, maxB), true, true
		}
	}
	for w := 0; w < len(wordStart); w++ {
		if wordStart[w] < matchStart && matchStart < wordEnd[w] {
			leftDist := matchStart - wordStart[w]
			rightDist := wordEnd[w] - matchStart
			var cand int
			if leftDist <= rightDist {
				cand = w
			} else {
				cand = w + 1
			}
			if cand < minB || cand > maxB {
				alt := w
				if cand == w {
					alt = w + 1
				}
				if alt >= minB && alt <= maxB {
					cand = alt
				} else {
					return 0, false, false
				}
			}
			return consumeTrailingPunctBoundary(idx, cand, maxB), false, true
		}
	}
	return 0, false, false
}

func matchRunesEndingBoundary(
	idx wordSeqIndex,
	haystack []rune,
	wordStart, wordEnd []int,
	needle []rune,
	minStart, minB, maxB int,
	expectedPos, expectedWordB float64,
) (int, bool) {
	hits := findAllRuneSubslices(haystack, needle, minStart)
	if len(hits) == 0 {
		return 0, false
	}

	bestB := -1
	bestExact := false
	bestPosDist := math.Inf(1)
	bestWordDist := math.Inf(1)
	for _, startPos := range hits {
		endPos := startPos + len(needle)
		b, exactEdge, ok := mapRuneEndToWordBoundary(idx, wordStart, wordEnd, endPos, minB, maxB)
		if !ok {
			continue
		}
		posDist := math.Abs(float64(wordEnd[b-1]) - expectedPos)
		wordDist := math.Abs(float64(b) - expectedWordB)
		if bestB < 0 ||
			(exactEdge && !bestExact) ||
			(exactEdge == bestExact && (posDist < bestPosDist-1e-9 || (math.Abs(posDist-bestPosDist) <= 1e-9 && (wordDist < bestWordDist-1e-9 || (math.Abs(wordDist-bestWordDist) <= 1e-9 && b < bestB))))) {
			bestB = b
			bestExact = exactEdge
			bestPosDist = posDist
			bestWordDist = wordDist
		}
	}
	return bestB, bestB >= minB
}

func matchRunesStartingBoundary(
	idx wordSeqIndex,
	haystack []rune,
	wordStart, wordEnd []int,
	needle []rune,
	minStart, minB, maxB int,
	expectedPos, expectedWordB float64,
) (int, bool) {
	hits := findAllRuneSubslices(haystack, needle, minStart)
	if len(hits) == 0 {
		return 0, false
	}

	bestB := -1
	bestExact := false
	bestPosDist := math.Inf(1)
	bestWordDist := math.Inf(1)
	for _, startPos := range hits {
		b, exactEdge, ok := mapRuneStartToWordBoundary(idx, wordStart, wordEnd, startPos, minB, maxB)
		if !ok {
			continue
		}
		posDist := math.Abs(float64(wordStart[b]) - expectedPos)
		wordDist := math.Abs(float64(b) - expectedWordB)
		if bestB < 0 ||
			(exactEdge && !bestExact) ||
			(exactEdge == bestExact && (posDist < bestPosDist-1e-9 || (math.Abs(posDist-bestPosDist) <= 1e-9 && (wordDist < bestWordDist-1e-9 || (math.Abs(wordDist-bestWordDist) <= 1e-9 && b < bestB))))) {
			bestB = b
			bestExact = exactEdge
			bestPosDist = posDist
			bestWordDist = wordDist
		}
	}
	return bestB, bestB >= minB
}

func matchFuzzyAnchorBoundary(
	idx wordSeqIndex,
	normAnchor []rune,
	rightNorm []rune,
	minNormStart, minB, maxB int,
	expectedNormPos, expectedWordB float64,
) (int, bool) {
	tail := tailRunes(normAnchor, maxBoundaryAnchorRunes)
	if len(tail) < 3 {
		return 0, false
	}
	rightHead := headRunes(rightNorm, maxSeamWindowRunes)
	maxEdits := max(1, len(tail)*2/5)

	bestB := -1
	bestScore := -1.0
	bestPosDist := math.Inf(1)
	bestWordDist := math.Inf(1)

	for b := minB; b <= maxB; b++ {
		if idx.wordIsPunct[b-1] && b > minB && idx.normWordEnd[b-1] == idx.normWordEnd[b-2] {
			continue
		}
		endPos := idx.normWordEnd[b-1]
		if endPos <= minNormStart {
			continue
		}
		sim, dist := bestSuffixSimilarity(idx.normRunes[minNormStart:endPos], tail)
		if sim < fuzzyAnchorMinSim || dist > maxEdits {
			continue
		}

		// Slight tie-break boost when rightPart's prefix also aligns after endPos.
		score := sim
		if len(rightHead) >= 2 && endPos < len(idx.normRunes) {
			rSim, _ := bestPrefixSimilarity(idx.normRunes[endPos:], rightHead)
			if rSim >= 0.50 {
				score += 0.05 * rSim
			}
		}

		candB := consumeTrailingPunctBoundary(idx, b, maxB)
		posDist := math.Abs(float64(endPos) - expectedNormPos)
		wordDist := math.Abs(float64(candB) - expectedWordB)
		if betterFuzzyCandidate(score, posDist, wordDist, candB, bestScore, bestPosDist, bestWordDist, bestB) {
			bestB = candB
			bestScore = score
			bestPosDist = posDist
			bestWordDist = wordDist
		}
	}
	return bestB, bestB >= minB
}

func matchAdjacentBoundary(
	idx wordSeqIndex,
	leftText, rightText string,
	minExactStart, minNormStart, minB, maxB int,
	expectedExactPos, expectedNormPos, expectedWordB float64,
) (int, bool) {
	leftNorm := normalizeForAlignmentRunes(leftText)
	rightNorm := normalizeForAlignmentRunes(rightText)
	leftTail := tailRunes(leftNorm, maxSeamWindowRunes)
	rightHead := headRunes(rightNorm, maxSeamWindowRunes)

	// Step 1: Joint seam match (leftTail ends at boundary AND rightHead starts at boundary).
	if len(leftTail) > 0 && len(rightHead) > 0 {
		bestB := -1
		bestPosDist := math.Inf(1)
		bestWordDist := math.Inf(1)
		for b := minB; b <= maxB; b++ {
			endPos := idx.normWordEnd[b-1]
			if endPos < minNormStart+len(leftTail) || endPos+len(rightHead) > len(idx.normRunes) {
				continue
			}
			if !runesEqual(idx.normRunes[endPos-len(leftTail):endPos], leftTail) {
				continue
			}
			if !runesEqual(idx.normRunes[endPos:endPos+len(rightHead)], rightHead) {
				continue
			}
			candB := consumeTrailingPunctBoundary(idx, b, maxB)
			posDist := math.Abs(float64(endPos) - expectedNormPos)
			wordDist := math.Abs(float64(candB) - expectedWordB)
			if bestB < 0 || posDist < bestPosDist-1e-9 || (math.Abs(posDist-bestPosDist) <= 1e-9 && (wordDist < bestWordDist-1e-9 || candB < bestB)) {
				bestB = candB
				bestPosDist = posDist
				bestWordDist = wordDist
			}
		}
		if bestB >= minB {
			return bestB, true
		}
	}

	// Step 2: Single-side exact/normalized match (prefer side with >= 2 runes).
	if len(leftTail) >= 2 {
		if exactTail := tailRunes(stripWhitespaceRunes(leftText), maxBoundaryAnchorRunes); len(exactTail) >= 2 {
			if b, ok := matchRunesEndingBoundary(idx, idx.exactRunes, idx.exactWordStart, idx.exactWordEnd, exactTail, minExactStart, minB, maxB, expectedExactPos, expectedWordB); ok {
				return b, true
			}
		}
		if b, ok := matchRunesEndingBoundary(idx, idx.normRunes, idx.normWordStart, idx.normWordEnd, leftTail, minNormStart, minB, maxB, expectedNormPos, expectedWordB); ok {
			return b, true
		}
	}
	if len(rightHead) >= 2 {
		if exactHead := headRunes(stripWhitespaceRunes(rightText), maxBoundaryAnchorRunes); len(exactHead) >= 2 {
			if b, ok := matchRunesStartingBoundary(idx, idx.exactRunes, idx.exactWordStart, idx.exactWordEnd, exactHead, minExactStart, minB, maxB, expectedExactPos, expectedWordB); ok {
				return b, true
			}
		}
		if b, ok := matchRunesStartingBoundary(idx, idx.normRunes, idx.normWordStart, idx.normWordEnd, rightHead, minNormStart, minB, maxB, expectedNormPos, expectedWordB); ok {
			return b, true
		}
	}

	// Step 3: Local fuzzy seam match across candidate word boundaries.
	bestB := -1
	bestScore := -1.0
	bestPosDist := math.Inf(1)
	bestWordDist := math.Inf(1)
	for b := minB; b <= maxB; b++ {
		if idx.wordIsPunct[b-1] && b > minB && idx.normWordEnd[b-1] == idx.normWordEnd[b-2] {
			continue
		}
		endPos := idx.normWordEnd[b-1]
		if endPos <= minNormStart {
			continue
		}

		var (
			hasLeft  bool
			leftSim  float64
			hasRight bool
			rightSim float64
		)
		if len(leftTail) >= 2 {
			leftSim, _ = bestSuffixSimilarity(idx.normRunes[minNormStart:endPos], leftTail)
			hasLeft = true
		}
		if len(rightHead) >= 2 && endPos < len(idx.normRunes) {
			rightSim, _ = bestPrefixSimilarity(idx.normRunes[endPos:], rightHead)
			hasRight = true
		}

		var (
			accepted bool
			score    float64
		)
		switch {
		case hasLeft && hasRight:
			avg := 0.5 * (leftSim + rightSim)
			if avg >= fuzzySeamMinAvgSim && leftSim >= fuzzySeamMinSideSim && rightSim >= fuzzySeamMinSideSim {
				accepted = true
				score = avg
			} else if len(leftTail) >= 3 && leftSim >= fuzzySeamStrongSingleSim {
				accepted = true
				score = leftSim * 0.9
			} else if len(rightHead) >= 3 && rightSim >= fuzzySeamStrongSingleSim {
				accepted = true
				score = rightSim * 0.9
			}
		case hasLeft && len(leftTail) >= 3:
			if leftSim >= fuzzySeamMinAvgSim {
				accepted = true
				score = leftSim
			}
		case hasRight && len(rightHead) >= 3:
			if rightSim >= fuzzySeamMinAvgSim {
				accepted = true
				score = rightSim
			}
		}
		if !accepted {
			continue
		}

		candB := consumeTrailingPunctBoundary(idx, b, maxB)
		posDist := math.Abs(float64(endPos) - expectedNormPos)
		wordDist := math.Abs(float64(candB) - expectedWordB)
		if betterFuzzyCandidate(score, posDist, wordDist, candB, bestScore, bestPosDist, bestWordDist, bestB) {
			bestB = candB
			bestScore = score
			bestPosDist = posDist
			bestWordDist = wordDist
		}
	}
	return bestB, bestB >= minB
}

func betterFuzzyCandidate(
	score, posDist, wordDist float64, b int,
	bestScore, bestPosDist, bestWordDist float64, bestB int,
) bool {
	if bestB < 0 {
		return true
	}
	if score > bestScore+fuzzyScoreTieEpsilon {
		return true
	}
	if score < bestScore-fuzzyScoreTieEpsilon {
		return false
	}
	if posDist < bestPosDist-1e-9 {
		return true
	}
	if posDist > bestPosDist+1e-9 {
		return false
	}
	if wordDist < bestWordDist-1e-9 {
		return true
	}
	if wordDist > bestWordDist+1e-9 {
		return false
	}
	return b < bestB
}

func proportionalSplit(rawStartMs, rawEndMs int64, weights []int, totalWeight int) []SplitPartTiming {
	k := len(weights)
	totalMs := rawEndMs - rawStartMs
	cuts := make([]int64, k+1)
	cuts[0] = rawStartMs
	cuts[k] = rawEndMs

	cumWeight := 0
	for i := 1; i < k; i++ {
		cumWeight += weights[i-1]
		idealOffset := int64(math.Round(float64(totalMs) * (float64(cumWeight) / float64(totalWeight))))
		target := rawStartMs + idealOffset
		minCut := cuts[i-1] + 1
		maxCut := rawEndMs - int64(k-i)
		cuts[i] = max(minCut, min(maxCut, target))
	}

	out := make([]SplitPartTiming, k)
	for i := range k {
		out[i] = SplitPartTiming{
			StartMs:     cuts[i],
			EndMs:       cuts[i+1],
			WordsJSON:   "",
			WordAligned: false,
		}
	}
	return out
}

func timingsSatisfyInvariant(rawStartMs, rawEndMs int64, timings []SplitPartTiming) bool {
	if len(timings) < 2 {
		return false
	}
	prevEnd := rawStartMs
	for _, t := range timings {
		if t.StartMs < prevEnd || t.EndMs <= t.StartMs || t.EndMs > rawEndMs {
			return false
		}
		prevEnd = t.EndMs
	}
	return true
}

func stripWhitespaceRunes(s string) []rune {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if unicode.IsSpace(r) {
			continue
		}
		out = append(out, r)
	}
	return out
}

func normalizeForAlignmentRunes(s string) []rune {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r >= 0xFF01 && r <= 0xFF5E {
			r -= 0xFEE0
		}
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			out = append(out, unicode.ToLower(r))
		}
	}
	return out
}

func effectiveRuneCount(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0xFF01 && r <= 0xFF5E {
			r -= 0xFEE0
		}
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			n++
		}
	}
	return n
}

func findAllRuneSubslices(haystack, needle []rune, minStart int) []int {
	if len(needle) == 0 || minStart < 0 || minStart+len(needle) > len(haystack) {
		return nil
	}
	var hits []int
	limit := len(haystack) - len(needle)
	for i := minStart; i <= limit; i++ {
		if runesEqual(haystack[i:i+len(needle)], needle) {
			hits = append(hits, i)
		}
	}
	return hits
}

func runesEqual(a, b []rune) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func headRunes(r []rune, maxLen int) []rune {
	if len(r) <= maxLen {
		return r
	}
	return r[:maxLen]
}

func tailRunes(r []rune, maxLen int) []rune {
	if len(r) <= maxLen {
		return r
	}
	return r[len(r)-maxLen:]
}

func bestSuffixSimilarity(text, target []rune) (float64, int) {
	if len(text) == 0 || len(target) == 0 {
		return 0, len(target)
	}
	minL := max(1, len(target)-2)
	maxL := min(len(text), len(target)+2)
	if minL > maxL {
		minL = maxL
	}
	bestSim := -1.0
	bestDist := len(target) + len(text)
	for l := minL; l <= maxL; l++ {
		sub := text[len(text)-l:]
		d := runeLevenshtein(sub, target)
		sim := 1.0 - float64(d)/float64(max(len(sub), len(target)))
		if sim > bestSim || (sim == bestSim && d < bestDist) {
			bestSim = sim
			bestDist = d
		}
	}
	return bestSim, bestDist
}

func bestPrefixSimilarity(text, target []rune) (float64, int) {
	if len(text) == 0 || len(target) == 0 {
		return 0, len(target)
	}
	minL := max(1, len(target)-2)
	maxL := min(len(text), len(target)+2)
	if minL > maxL {
		minL = maxL
	}
	bestSim := -1.0
	bestDist := len(target) + len(text)
	for l := minL; l <= maxL; l++ {
		sub := text[:l]
		d := runeLevenshtein(sub, target)
		sim := 1.0 - float64(d)/float64(max(len(sub), len(target)))
		if sim > bestSim || (sim == bestSim && d < bestDist) {
			bestSim = sim
			bestDist = d
		}
	}
	return bestSim, bestDist
}

func runeLevenshtein(a, b []rune) int {
	na, nb := len(a), len(b)
	if na == 0 {
		return nb
	}
	if nb == 0 {
		return na
	}
	prev := make([]int, nb+1)
	curr := make([]int, nb+1)
	for j := 0; j <= nb; j++ {
		prev[j] = j
	}
	for i := 1; i <= na; i++ {
		curr[0] = i
		for j := 1; j <= nb; j++ {
			cost := 0
			if a[i-1] != b[j-1] {
				cost = 1
			}
			curr[j] = min(
				prev[j]+1,
				min(curr[j-1]+1, prev[j-1]+cost),
			)
		}
		prev, curr = curr, prev
	}
	return prev[nb]
}
