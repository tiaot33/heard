package pipeline

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

const (
	DefaultCorrectionMaxWindowTokens = 32000
	DefaultCorrectionContextTokens   = 800
	MinCorrectionContextSegments     = 6
	MaxCorrectionContextSegments     = 20
	maxSessionGlossaryEntries        = 100
	maxCorrectionEditRunes           = 32
	minRewriteGuardRunes             = 12
	maxShortUtteranceRunes           = 8
	maxShortSegmentNetGrowth         = 6
)

type CorrectionWindow struct {
	ContextBefore   []db.TranscriptSegment
	Segments        []db.TranscriptSegment
	ContextAfter    []db.TranscriptSegment
	Hotwords        []string
	SessionGlossary []provider.GlossaryEntry
}

type CorrectionWindowOptions struct {
	MaxWindowTokens int
	ContextTokens   int
	PromptOverhead  provider.CorrectTranscriptRequest
}

// EstimateTokens estimates prompt token usage using deterministic script weights:
// ASCII/Latin ~0.3, Han (CJK) ~1.2, and Kana/Hangul/other non-Latin ~2.0 tokens/rune.
func EstimateTokens(s string) int {
	if s == "" {
		return 0
	}
	return int((estimateTokenTenths(s) + 9) / 10)
}

func estimateTokenTenths(s string) int64 {
	var tenths int64
	for _, r := range s {
		tenths += runeTokenTenths(r)
	}
	return tenths
}

func runeTokenTenths(r rune) int64 {
	if r <= 0x7F || unicode.Is(unicode.Latin, r) {
		return 3
	}
	if unicode.Is(unicode.Han, r) {
		return 12
	}
	return 20
}

func EstimateCorrectionPromptTokens(req provider.CorrectTranscriptRequest) int {
	return EstimateTokens(provider.CorrectSystemPrompt) +
		EstimateTokens(provider.BuildCorrectUserPrompt(req))
}

func computeSegmentTokenTenths(segments []db.TranscriptSegment) []int64 {
	tenths := make([]int64, len(segments))
	for i, seg := range segments {
		tenths[i] = estimateTokenTenths(provider.FormatCorrectionLine(provider.CorrectionLine{
			Seq:     seg.Seq,
			Speaker: seg.SpeakerLabel,
			Text:    seg.EffectiveText(),
		}))
	}
	return tenths
}

func BuildCorrectionWindows(segments []db.TranscriptSegment, opts CorrectionWindowOptions) []CorrectionWindow {
	if len(segments) == 0 {
		return nil
	}
	segTenths := computeSegmentTokenTenths(segments)
	var windows []CorrectionWindow
	for start := 0; start < len(segments); {
		win, nextStart := nextCorrectionWindow(segments, segTenths, start, opts)
		windows = append(windows, win)
		start = nextStart
	}
	return windows
}

func nextCorrectionWindow(segments []db.TranscriptSegment, segTenths []int64, startIdx int, opts CorrectionWindowOptions) (CorrectionWindow, int) {
	maxWindowTokens := opts.MaxWindowTokens
	if maxWindowTokens <= 0 {
		maxWindowTokens = DefaultCorrectionMaxWindowTokens
	}
	contextTokens := opts.ContextTokens
	if contextTokens == 0 {
		contextTokens = DefaultCorrectionContextTokens
	} else if contextTokens < 0 {
		contextTokens = 0
	}

	sysTokens := EstimateTokens(provider.CorrectSystemPrompt)
	userMaxTenths := int64(maxWindowTokens-sysTokens) * 10
	if userMaxTenths <= 0 {
		return CorrectionWindow{Segments: segments[startIdx : startIdx+1]}, startIdx + 1
	}

	metaOnlyReq := provider.CorrectTranscriptRequest{
		SessionTitle: opts.PromptOverhead.SessionTitle,
		SourceType:   opts.PromptOverhead.SourceType,
		SourceApp:    opts.PromptOverhead.SourceApp,
		Tags:         opts.PromptOverhead.Tags,
		Speakers:     opts.PromptOverhead.Speakers,
	}
	metaTenths := estimateTokenTenths(provider.BuildCorrectUserPrompt(metaOnlyReq))
	if metaTenths+segTenths[startIdx] > userMaxTenths {
		return CorrectionWindow{Segments: segments[startIdx : startIdx+1]}, startIdx + 1
	}

	var remTenths int64
	for i := startIdx; i < len(segments); i++ {
		remTenths += segTenths[i]
	}

	// Trim hotwords only when they exceed the remaining budget for this window.
	fittedHotwords := opts.PromptOverhead.Hotwords
	allHotwordsReq := metaOnlyReq
	allHotwordsReq.Hotwords = fittedHotwords
	withHotwordsTenths := estimateTokenTenths(provider.BuildCorrectUserPrompt(allHotwordsReq))
	if withHotwordsTenths+segTenths[startIdx] > userMaxTenths {
		bodyReserve := min(remTenths, max(segTenths[startIdx], (userMaxTenths-metaTenths)/4))
		hotwordsBudget := max(int64(0), userMaxTenths-metaTenths-bodyReserve)
		fittedHotwords = fitHotwordsToTenths(fittedHotwords, hotwordsBudget)
		allHotwordsReq.Hotwords = fittedHotwords
		withHotwordsTenths = estimateTokenTenths(provider.BuildCorrectUserPrompt(allHotwordsReq))
	}

	glossaryBudget := max(int64(0), userMaxTenths-withHotwordsTenths-segTenths[startIdx])
	fittedGlossary := fitGlossaryToTenths(opts.PromptOverhead.SessionGlossary, maxWindowTokens, glossaryBudget)

	baseReq := allHotwordsReq
	baseReq.SessionGlossary = fittedGlossary
	baseTenths := estimateTokenTenths(provider.BuildCorrectUserPrompt(baseReq))
	avail := max(int64(0), userMaxTenths-baseTenths)

	beforeHeaderTenths := estimateTokenTenths(provider.CorrectContextBeforeHeader + "\n")
	afterHeaderTenths := estimateTokenTenths(provider.CorrectContextAfterHeader)
	softTenthsBudget := int64(contextTokens) * 10

	var (
		before            []db.TranscriptSegment
		beforeTotalTenths int64
	)
	if startIdx > 0 && contextTokens > 0 {
		beforeHardLimit := min(avail/3, (avail-segTenths[startIdx])/2)
		before, beforeTotalTenths = selectContextBeforeBounded(
			segments, segTenths, startIdx, beforeHeaderTenths, softTenthsBudget, beforeHardLimit,
		)
	}

	if baseTenths+beforeTotalTenths+remTenths <= userMaxTenths {
		return CorrectionWindow{
			ContextBefore:   before,
			Segments:        segments[startIdx:],
			Hotwords:        fittedHotwords,
			SessionGlossary: fittedGlossary,
		}, len(segments)
	}

	endIdx := startIdx + 1
	bodyTenths := segTenths[startIdx]
	for endIdx < len(segments) && baseTenths+beforeTotalTenths+bodyTenths+segTenths[endIdx] <= userMaxTenths {
		bodyTenths += segTenths[endIdx]
		endIdx++
	}
	if endIdx >= len(segments) {
		return CorrectionWindow{
			ContextBefore:   before,
			Segments:        segments[startIdx:],
			Hotwords:        fittedHotwords,
			SessionGlossary: fittedGlossary,
		}, len(segments)
	}

	desiredAfterCap := min(avail/3, max(int64(0), avail-beforeTotalTenths-segTenths[startIdx]))
	for {
		if contextTokens <= 0 {
			return CorrectionWindow{
				ContextBefore:   before,
				Segments:        segments[startIdx:endIdx],
				Hotwords:        fittedHotwords,
				SessionGlossary: fittedGlossary,
			}, endIdx
		}
		idealAfter, idealAfterTotal := selectContextAfterBounded(
			segments, segTenths, endIdx, afterHeaderTenths, softTenthsBudget, desiredAfterCap,
		)
		if baseTenths+beforeTotalTenths+bodyTenths+idealAfterTotal <= userMaxTenths {
			return CorrectionWindow{
				ContextBefore:   before,
				Segments:        segments[startIdx:endIdx],
				ContextAfter:    idealAfter,
				Hotwords:        fittedHotwords,
				SessionGlossary: fittedGlossary,
			}, endIdx
		}
		if endIdx <= startIdx+1 {
			afterFree := max(int64(0), userMaxTenths-baseTenths-beforeTotalTenths-bodyTenths)
			after, _ := selectContextAfterBounded(
				segments, segTenths, endIdx, afterHeaderTenths, softTenthsBudget, min(desiredAfterCap, afterFree),
			)
			return CorrectionWindow{
				ContextBefore:   before,
				Segments:        segments[startIdx:endIdx],
				ContextAfter:    after,
				Hotwords:        fittedHotwords,
				SessionGlossary: fittedGlossary,
			}, endIdx
		}
		endIdx--
		bodyTenths -= segTenths[endIdx]
	}
}

func selectContextBeforeBounded(segments []db.TranscriptSegment, segTenths []int64, startIdx int, headerTenths, softTenthsBudget, hardTenthsLimit int64) ([]db.TranscriptSegment, int64) {
	if startIdx <= 0 || hardTenthsLimit <= headerTenths {
		return nil, 0
	}
	maxBodyTenths := hardTenthsLimit - headerTenths
	var used int64
	ctxStart := startIdx
	for i := startIdx - 1; i >= 0; i-- {
		count := startIdx - i
		if count > MaxCorrectionContextSegments {
			break
		}
		if used+segTenths[i] > maxBodyTenths {
			break
		}
		if count > MinCorrectionContextSegments && used+segTenths[i] > softTenthsBudget {
			break
		}
		used += segTenths[i]
		ctxStart = i
	}
	if ctxStart == startIdx {
		return nil, 0
	}
	return segments[ctxStart:startIdx], headerTenths + used
}

func selectContextAfterBounded(segments []db.TranscriptSegment, segTenths []int64, endIdx int, headerTenths, softTenthsBudget, hardTenthsLimit int64) ([]db.TranscriptSegment, int64) {
	if endIdx >= len(segments) || hardTenthsLimit <= headerTenths {
		return nil, 0
	}
	maxBodyTenths := hardTenthsLimit - headerTenths
	var used int64
	ctxEnd := endIdx
	for i := endIdx; i < len(segments); i++ {
		count := i - endIdx + 1
		if count > MaxCorrectionContextSegments {
			break
		}
		if used+segTenths[i] > maxBodyTenths {
			break
		}
		if count > MinCorrectionContextSegments && used+segTenths[i] > softTenthsBudget {
			break
		}
		used += segTenths[i]
		ctxEnd = i + 1
	}
	if ctxEnd == endIdx {
		return nil, 0
	}
	return segments[endIdx:ctxEnd], headerTenths + used
}

func fitHotwordsToTenths(rawHotwords []string, maxTenths int64) []string {
	var cleaned []string
	for _, hw := range rawHotwords {
		if trimmed := strings.TrimSpace(hw); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	if len(cleaned) == 0 {
		return nil
	}
	headerTenths := estimateTokenTenths("个人热词词表（优先参考拼写）：\n\n")
	if maxTenths <= headerTenths {
		return nil
	}
	used := headerTenths
	out := make([]string, 0, len(cleaned))
	for _, hw := range cleaned {
		lineTenths := estimateTokenTenths("- " + hw + "\n")
		if used+lineTenths > maxTenths {
			break
		}
		used += lineTenths
		out = append(out, hw)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func fitGlossaryToTenths(glossary []provider.GlossaryEntry, maxWindowTokens int, maxTenths int64) []provider.GlossaryEntry {
	if len(glossary) == 0 {
		return nil
	}
	if maxWindowTokens <= 0 {
		maxWindowTokens = DefaultCorrectionMaxWindowTokens
	}
	glossaryCapTenths := min(maxTenths, int64(maxWindowTokens)*10/8)
	headerTenths := estimateTokenTenths("本场前序已确认术语（保持全场拼写一致）：\n\n")
	if glossaryCapTenths <= headerTenths {
		return nil
	}
	limit := min(len(glossary), maxSessionGlossaryEntries)
	used := headerTenths
	out := make([]provider.GlossaryEntry, 0, limit)
	for _, entry := range glossary[:limit] {
		from := strings.TrimSpace(entry.From)
		to := strings.TrimSpace(entry.To)
		if from == "" || to == "" || from == to {
			continue
		}
		lineTenths := estimateTokenTenths("- " + from + " -> " + to + "\n")
		if used+lineTenths > glossaryCapTenths {
			break
		}
		used += lineTenths
		out = append(out, provider.GlossaryEntry{From: from, To: to})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

type correctionSpan struct {
	editID       int
	start        int
	end          int
	from         string
	to           string
	fromRunes    int
	toRunes      int
	changedRunes int
}

func ApplySparseCorrections(window []db.TranscriptSegment, edits []provider.CorrectionEdit) (applied map[int]string, rejected int) {
	applied, _, rejected = applySparseCorrectionsWithGlossary(window, edits)
	return applied, rejected
}

func applySparseCorrectionsWithGlossary(window []db.TranscriptSegment, edits []provider.CorrectionEdit) (applied map[int]string, confirmed []provider.GlossaryEntry, rejected int) {
	if len(edits) == 0 {
		return nil, nil, 0
	}

	segBySeq := make(map[int]db.TranscriptSegment, len(window))
	for _, seg := range window {
		segBySeq[seg.Seq] = seg
	}

	bySeq := make(map[int][]correctionSpan)
	for editID, edit := range edits {
		seg, ok := segBySeq[edit.Seq]
		if !ok {
			rejected++
			continue
		}
		if strings.TrimSpace(edit.From) == "" || strings.TrimSpace(edit.To) == "" || edit.From == edit.To {
			rejected++
			continue
		}
		fromRunes := utf8.RuneCountInString(edit.From)
		toRunes := utf8.RuneCountInString(edit.To)
		if fromRunes > maxCorrectionEditRunes || toRunes > maxCorrectionEditRunes {
			rejected++
			continue
		}
		if hasControlOrNewline(edit.From) || hasControlOrNewline(edit.To) {
			rejected++
			continue
		}

		segText := seg.EffectiveText()
		starts, ok := findNonOverlappingMatches(segText, edit.From)
		if !ok {
			rejected++
			continue
		}
		if len(starts) > 1 && fromRunes < 2 {
			rejected++
			continue
		}

		changedRunes := max(fromRunes, toRunes)
		segRunes := utf8.RuneCountInString(segText)
		count := len(starts)
		if exceedsRewriteLimit(segRunes, count*fromRunes, count*toRunes, count*changedRunes, count) {
			rejected++
			continue
		}

		for _, pos := range starts {
			bySeq[edit.Seq] = append(bySeq[edit.Seq], correctionSpan{
				editID:       editID,
				start:        pos,
				end:          pos + len(edit.From),
				from:         edit.From,
				to:           edit.To,
				fromRunes:    fromRunes,
				toRunes:      toRunes,
				changedRunes: changedRunes,
			})
		}
	}

	for _, seq := range slices.Sorted(maps.Keys(bySeq)) {
		spans := bySeq[seq]
		slices.SortFunc(spans, func(a, b correctionSpan) int {
			if c := cmp.Compare(a.start, b.start); c != 0 {
				return c
			}
			return cmp.Compare(a.end, b.end)
		})

		conflictEdit := make(map[int]bool)
		for i := range spans {
			for j := i + 1; j < len(spans); j++ {
				if spans[j].start < spans[i].end {
					conflictEdit[spans[i].editID] = true
					conflictEdit[spans[j].editID] = true
				} else {
					break
				}
			}
		}
		rejected += len(conflictEdit)

		nonOverlapping := make([]correctionSpan, 0, len(spans))
		survivingEdits := make(map[int]struct{})
		for _, sp := range spans {
			if conflictEdit[sp.editID] {
				continue
			}
			nonOverlapping = append(nonOverlapping, sp)
			survivingEdits[sp.editID] = struct{}{}
		}
		if len(nonOverlapping) == 0 {
			continue
		}

		seg := segBySeq[seq]
		segText := seg.EffectiveText()
		segRunes := utf8.RuneCountInString(segText)
		var totalFrom, totalTo, totalChanged int
		for _, sp := range nonOverlapping {
			totalFrom += sp.fromRunes
			totalTo += sp.toRunes
			totalChanged += sp.changedRunes
		}
		if exceedsRewriteLimit(segRunes, totalFrom, totalTo, totalChanged, len(nonOverlapping)) {
			rejected += len(survivingEdits)
			continue
		}

		var b strings.Builder
		b.Grow(len(segText))
		pos := 0
		for _, sp := range nonOverlapping {
			b.WriteString(segText[pos:sp.start])
			b.WriteString(sp.to)
			pos = sp.end
		}
		b.WriteString(segText[pos:])

		corrected := b.String()
		if corrected == segText || strings.TrimSpace(corrected) == "" {
			rejected += len(survivingEdits)
			continue
		}
		if applied == nil {
			applied = make(map[int]string)
		}
		applied[seq] = corrected

		recordedEdit := make(map[int]bool, len(survivingEdits))
		for _, sp := range nonOverlapping {
			if recordedEdit[sp.editID] {
				continue
			}
			recordedEdit[sp.editID] = true
			normFrom := strings.TrimSpace(sp.from)
			normTo := strings.TrimSpace(sp.to)
			if normFrom == "" || normTo == "" || normFrom == normTo {
				continue
			}
			if utf8.RuneCountInString(normFrom) >= 2 || utf8.RuneCountInString(normTo) >= 2 {
				confirmed = append(confirmed, provider.GlossaryEntry{
					From: normFrom,
					To:   normTo,
				})
			}
		}
	}

	return applied, confirmed, rejected
}

func findNonOverlappingMatches(text, substr string) ([]int, bool) {
	first := strings.Index(text, substr)
	if first < 0 {
		return nil, false
	}
	subLen := len(substr)
	var starts []int
	pos := first
	for {
		if nextRel := strings.Index(text[pos+1:], substr); nextRel >= 0 && nextRel < subLen-1 {
			return nil, false
		}
		starts = append(starts, pos)
		nextSearch := pos + subLen
		if nextSearch >= len(text) {
			break
		}
		rel := strings.Index(text[nextSearch:], substr)
		if rel < 0 {
			break
		}
		pos = nextSearch + rel
	}
	return starts, true
}

func exceedsRewriteLimit(segRunes, fromRunes, toRunes, changedRunes, spanCount int) bool {
	// Allow valid single-word / short-utterance corrections (where fromRunes may equal
	// or exceed half of segRunes) while still blocking hallucinated expansion or deletion.
	if segRunes <= maxShortUtteranceRunes && spanCount == 1 {
		if toRunes-fromRunes > maxShortSegmentNetGrowth {
			return true
		}
		if fromRunes-toRunes > maxShortSegmentNetGrowth {
			return true
		}
		return toRunes > segRunes+maxShortSegmentNetGrowth
	}
	if fromRunes >= segRunes {
		return true
	}
	if segRunes > minRewriteGuardRunes {
		return changedRunes*2 > segRunes
	}
	if fromRunes*2 > segRunes {
		return true
	}
	if toRunes-fromRunes > maxShortSegmentNetGrowth {
		return true
	}
	return toRunes > segRunes/2+maxShortSegmentNetGrowth
}

func hasControlOrNewline(s string) bool {
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\u2028' || r == '\u2029' || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func toCorrectionLines(segs []db.TranscriptSegment) []provider.CorrectionLine {
	if len(segs) == 0 {
		return nil
	}
	lines := make([]provider.CorrectionLine, len(segs))
	for i, seg := range segs {
		lines[i] = provider.CorrectionLine{
			Seq:     seg.Seq,
			Speaker: seg.SpeakerLabel,
			Text:    seg.EffectiveText(),
		}
	}
	return lines
}
