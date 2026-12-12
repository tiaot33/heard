package pipeline

import (
	"cmp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

const (
	DefaultCorrectionWindowSize  = 40
	DefaultCorrectionContextSize = 2
	DefaultCorrectionConcurrency = 3
	maxCorrectionEditRunes       = 32
	minRewriteGuardRunes         = 12
	maxShortSegmentNetGrowth     = 6
)

type CorrectionWindow struct {
	ContextBefore []db.TranscriptSegment
	Segments      []db.TranscriptSegment
	ContextAfter  []db.TranscriptSegment
}

func BuildCorrectionWindows(segments []db.TranscriptSegment, windowSize, contextSize int) []CorrectionWindow {
	if len(segments) == 0 {
		return nil
	}
	if windowSize <= 0 {
		windowSize = DefaultCorrectionWindowSize
	}
	if contextSize < 0 {
		contextSize = DefaultCorrectionContextSize
	}

	windows := make([]CorrectionWindow, 0, (len(segments)+windowSize-1)/windowSize)
	for start := 0; start < len(segments); start += windowSize {
		end := min(start+windowSize, len(segments))
		var before []db.TranscriptSegment
		if contextSize > 0 && start > 0 {
			before = segments[max(0, start-contextSize):start]
		}
		var after []db.TranscriptSegment
		if contextSize > 0 && end < len(segments) {
			after = segments[end:min(len(segments), end+contextSize)]
		}
		windows = append(windows, CorrectionWindow{
			ContextBefore: before,
			Segments:      segments[start:end],
			ContextAfter:  after,
		})
	}
	return windows
}

type correctionSpan struct {
	start        int
	end          int
	to           string
	fromRunes    int
	toRunes      int
	changedRunes int
}

func ApplySparseCorrections(window []db.TranscriptSegment, edits []provider.CorrectionEdit) (applied map[int]string, rejected int) {
	if len(edits) == 0 {
		return nil, 0
	}

	segBySeq := make(map[int]db.TranscriptSegment, len(window))
	for _, seg := range window {
		segBySeq[seg.Seq] = seg
	}

	bySeq := make(map[int][]correctionSpan)
	for _, edit := range edits {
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

		first := strings.Index(seg.Text, edit.From)
		if first < 0 {
			rejected++
			continue
		}
		if strings.Index(seg.Text[first+1:], edit.From) >= 0 {
			rejected++
			continue
		}

		changedRunes := max(fromRunes, toRunes)
		segRunes := utf8.RuneCountInString(seg.Text)
		if exceedsRewriteLimit(segRunes, fromRunes, toRunes, changedRunes) {
			rejected++
			continue
		}

		bySeq[edit.Seq] = append(bySeq[edit.Seq], correctionSpan{
			start:        first,
			end:          first + len(edit.From),
			to:           edit.To,
			fromRunes:    fromRunes,
			toRunes:      toRunes,
			changedRunes: changedRunes,
		})
	}

	for seq, spans := range bySeq {
		slices.SortFunc(spans, func(a, b correctionSpan) int {
			if c := cmp.Compare(a.start, b.start); c != 0 {
				return c
			}
			return cmp.Compare(a.end, b.end)
		})

		overlapping := make([]bool, len(spans))
		for i := range spans {
			for j := i + 1; j < len(spans); j++ {
				if spans[j].start < spans[i].end {
					overlapping[i] = true
					overlapping[j] = true
				} else {
					break
				}
			}
		}

		nonOverlapping := make([]correctionSpan, 0, len(spans))
		for i, sp := range spans {
			if overlapping[i] {
				rejected++
				continue
			}
			nonOverlapping = append(nonOverlapping, sp)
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
			rejected += len(nonOverlapping)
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
			rejected += len(nonOverlapping)
			continue
		}
		if applied == nil {
			applied = make(map[int]string)
		}
		applied[seq] = corrected
	}

	return applied, rejected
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
