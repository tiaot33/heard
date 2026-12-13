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
	maxShortSegmentNetGrowth         = 6
)

type CorrectionWindow struct {
	ContextBefore []db.TranscriptSegment
	Segments      []db.TranscriptSegment
	ContextAfter  []db.TranscriptSegment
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
	tenths := estimateTokenTenths(provider.CorrectSystemPrompt) +
		estimateTokenTenths(provider.BuildCorrectUserPrompt(req))
	if tenths == 0 {
		return 0
	}
	return int((tenths + 9) / 10)
}

func computeSegmentTokenTenths(segments []db.TranscriptSegment) []int64 {
	tenths := make([]int64, len(segments))
	for i, seg := range segments {
		tenths[i] = estimateTokenTenths(provider.FormatCorrectionLine(provider.CorrectionLine{
			Seq:     seg.Seq,
			Speaker: seg.SpeakerLabel,
			Text:    seg.Text,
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

	baseReq := opts.PromptOverhead
	baseReq.ContextBefore = nil
	baseReq.Window = nil
	baseReq.ContextAfter = nil
	baseTenths := estimateTokenTenths(provider.CorrectSystemPrompt) +
		estimateTokenTenths(provider.BuildCorrectUserPrompt(baseReq))
	beforeHeaderTenths := estimateTokenTenths(provider.CorrectContextBeforeHeader + "\n")
	afterHeaderTenths := estimateTokenTenths(provider.CorrectContextAfterHeader)
	maxTenths := int64(maxWindowTokens) * 10

	ctxTenthsBudget := int64(contextTokens) * 10
	if availTenths := max(int64(0), maxTenths-baseTenths); availTenths > 0 && ctxTenthsBudget > availTenths/4 {
		ctxTenthsBudget = availTenths / 4
	}

	var (
		before            []db.TranscriptSegment
		beforeTotalTenths int64
	)
	if startIdx > 0 && contextTokens > 0 {
		var beforeBodyTenths int64
		before, beforeBodyTenths = selectContextBefore(segments, segTenths, startIdx, ctxTenthsBudget)
		if len(before) > 0 {
			beforeTotalTenths = beforeHeaderTenths + beforeBodyTenths
		}
	}

	var remTenths int64
	for i := startIdx; i < len(segments); i++ {
		remTenths += segTenths[i]
	}
	if baseTenths+beforeTotalTenths+remTenths <= maxTenths {
		return CorrectionWindow{
			ContextBefore: before,
			Segments:      segments[startIdx:],
		}, len(segments)
	}

	endIdx := startIdx + 1
	bodyTenths := segTenths[startIdx]
	for endIdx < len(segments) && baseTenths+beforeTotalTenths+bodyTenths+segTenths[endIdx] <= maxTenths {
		bodyTenths += segTenths[endIdx]
		endIdx++
	}
	if endIdx >= len(segments) {
		return CorrectionWindow{
			ContextBefore: before,
			Segments:      segments[startIdx:],
		}, len(segments)
	}

	for {
		var (
			after            []db.TranscriptSegment
			afterTotalTenths int64
		)
		if contextTokens > 0 {
			var afterBodyTenths int64
			after, afterBodyTenths = selectContextAfter(segments, segTenths, endIdx, ctxTenthsBudget)
			if len(after) > 0 {
				afterTotalTenths = afterHeaderTenths + afterBodyTenths
			}
		}
		if baseTenths+beforeTotalTenths+bodyTenths+afterTotalTenths <= maxTenths || endIdx <= startIdx+1 {
			return CorrectionWindow{
				ContextBefore: before,
				Segments:      segments[startIdx:endIdx],
				ContextAfter:  after,
			}, endIdx
		}
		endIdx--
		bodyTenths -= segTenths[endIdx]
	}
}

func selectContextBefore(segments []db.TranscriptSegment, segTenths []int64, startIdx int, tokenTenthsBudget int64) ([]db.TranscriptSegment, int64) {
	if startIdx <= 0 {
		return nil, 0
	}
	var used int64
	ctxStart := startIdx
	for i := startIdx - 1; i >= 0; i-- {
		count := startIdx - i
		if count > MaxCorrectionContextSegments {
			break
		}
		if count > MinCorrectionContextSegments && used+segTenths[i] > tokenTenthsBudget {
			break
		}
		used += segTenths[i]
		ctxStart = i
	}
	if ctxStart == startIdx {
		return nil, 0
	}
	return segments[ctxStart:startIdx], used
}

func selectContextAfter(segments []db.TranscriptSegment, segTenths []int64, endIdx int, tokenTenthsBudget int64) ([]db.TranscriptSegment, int64) {
	if endIdx >= len(segments) {
		return nil, 0
	}
	var used int64
	ctxEnd := endIdx
	for i := endIdx; i < len(segments); i++ {
		count := i - endIdx + 1
		if count > MaxCorrectionContextSegments {
			break
		}
		if count > MinCorrectionContextSegments && used+segTenths[i] > tokenTenthsBudget {
			break
		}
		used += segTenths[i]
		ctxEnd = i + 1
	}
	if ctxEnd == endIdx {
		return nil, 0
	}
	return segments[endIdx:ctxEnd], used
}

func capSessionGlossary(glossary []provider.GlossaryEntry, maxWindowTokens int) []provider.GlossaryEntry {
	if len(glossary) == 0 {
		return nil
	}
	if maxWindowTokens <= 0 {
		maxWindowTokens = DefaultCorrectionMaxWindowTokens
	}
	maxGlossaryTenths := int64(maxWindowTokens) * 10 / 8
	limit := min(len(glossary), maxSessionGlossaryEntries)
	out := make([]provider.GlossaryEntry, 0, limit)
	var usedTenths int64
	for _, entry := range glossary[:limit] {
		lineTenths := estimateTokenTenths("- " + entry.From + " -> " + entry.To + "\n")
		if usedTenths+lineTenths > maxGlossaryTenths {
			break
		}
		usedTenths += lineTenths
		out = append(out, entry)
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

		starts, ok := findNonOverlappingMatches(seg.Text, edit.From)
		if !ok {
			rejected++
			continue
		}
		if len(starts) > 1 && fromRunes < 2 {
			rejected++
			continue
		}

		changedRunes := max(fromRunes, toRunes)
		segRunes := utf8.RuneCountInString(seg.Text)
		count := len(starts)
		if exceedsRewriteLimit(segRunes, count*fromRunes, count*toRunes, count*changedRunes) {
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
		segRunes := utf8.RuneCountInString(seg.Text)
		var totalFrom, totalTo, totalChanged int
		for _, sp := range nonOverlapping {
			totalFrom += sp.fromRunes
			totalTo += sp.toRunes
			totalChanged += sp.changedRunes
		}
		if exceedsRewriteLimit(segRunes, totalFrom, totalTo, totalChanged) {
			rejected += len(survivingEdits)
			continue
		}

		var b strings.Builder
		b.Grow(len(seg.Text))
		pos := 0
		for _, sp := range nonOverlapping {
			b.WriteString(seg.Text[pos:sp.start])
			b.WriteString(sp.to)
			pos = sp.end
		}
		b.WriteString(seg.Text[pos:])

		corrected := b.String()
		if corrected == seg.Text || strings.TrimSpace(corrected) == "" {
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
			if sp.fromRunes >= 2 || sp.toRunes >= 2 {
				confirmed = append(confirmed, provider.GlossaryEntry{
					From: sp.from,
					To:   sp.to,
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

func exceedsRewriteLimit(segRunes, fromRunes, toRunes, changedRunes int) bool {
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
			Text:    seg.Text,
		}
	}
	return lines
}
