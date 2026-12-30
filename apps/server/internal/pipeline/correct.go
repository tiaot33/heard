package pipeline

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"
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
	maxHardSpeechAudioRestoreRunes   = 160
	minRewriteGuardRunes             = 12
	maxShortUtteranceRunes           = 8
	maxShortSegmentNetGrowth         = 6

	// ponytail: keep fixed 4-minute contiguous audio window; only expose as a config
	// knob if real-world multimodal gateways enforce tighter per-request audio caps.
	AudioCorrectionWindowDuration = 4 * time.Minute
)

type AudioCorrectionBucket struct {
	StartIdx     int
	EndIdx       int
	AudioStartMs int64
	AudioEndMs   int64
}

type AudioCorrectionWindow struct {
	CorrectionWindow
	AudioStartMs int64
	AudioEndMs   int64
}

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
	sysPrompt := provider.CorrectSystemPrompt
	if len(req.AudioData) > 0 || strings.TrimSpace(req.AudioFormat) != "" {
		sysPrompt = provider.CorrectAudioSystemPrompt
	}
	return EstimateTokens(sysPrompt) +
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

// BuildAudioCorrectionBuckets partitions asset segments into contiguous 4-minute
// time buckets, skipping any empty 4-minute bucket that contains zero segments.
// Bucket intervals are asset-local milliseconds (shifted by assetOffsetMs) and
// extended when the last segment straddles a 4-minute boundary.
func BuildAudioCorrectionBuckets(segments []db.TranscriptSegment, assetOffsetMs, assetDurationMs int64) []AudioCorrectionBucket {
	if len(segments) == 0 {
		return nil
	}
	windowMs := int64(AudioCorrectionWindowDuration / time.Millisecond)
	var buckets []AudioCorrectionBucket
	for i := 0; i < len(segments); {
		segStart := max(int64(0), segments[i].StartMs-assetOffsetMs)
		segEnd := max(segStart, segments[i].EndMs-assetOffsetMs)
		bucketIdx := segStart / windowMs
		audioStart := bucketIdx * windowMs
		audioEnd := (bucketIdx + 1) * windowMs
		maxSegEnd := segEnd

		j := i + 1
		for j < len(segments) {
			nextStart := max(int64(0), segments[j].StartMs-assetOffsetMs)
			if nextStart/windowMs != bucketIdx {
				break
			}
			nextEnd := max(nextStart, segments[j].EndMs-assetOffsetMs)
			if nextEnd > maxSegEnd {
				maxSegEnd = nextEnd
			}
			j++
		}

		if maxSegEnd > audioEnd {
			audioEnd = maxSegEnd
		}
		if assetDurationMs > audioStart && assetDurationMs >= maxSegEnd && audioEnd > assetDurationMs {
			audioEnd = assetDurationMs
		}
		if audioEnd <= audioStart {
			audioEnd = audioStart + 1000
		}

		buckets = append(buckets, AudioCorrectionBucket{
			StartIdx:     i,
			EndIdx:       j,
			AudioStartMs: audioStart,
			AudioEndMs:   audioEnd,
		})
		i = j
	}
	return buckets
}

func BuildAudioCorrectionWindows(segments []db.TranscriptSegment, assetOffsetMs, assetDurationMs int64, opts CorrectionWindowOptions) []AudioCorrectionWindow {
	if len(segments) == 0 {
		return nil
	}
	segTenths := computeSegmentTokenTenths(segments)
	buckets := BuildAudioCorrectionBuckets(segments, assetOffsetMs, assetDurationMs)
	windows := make([]AudioCorrectionWindow, 0, len(buckets))
	for _, bucket := range buckets {
		for start := bucket.StartIdx; start < bucket.EndIdx; {
			win, nextStart := nextAudioCorrectionWindowInBucket(segments, segTenths, start, bucket, assetOffsetMs, opts)
			windows = append(windows, win)
			start = nextStart
		}
	}
	return windows
}

func nextAudioCorrectionWindowInBucket(
	segments []db.TranscriptSegment,
	segTenths []int64,
	startIdx int,
	bucket AudioCorrectionBucket,
	assetOffsetMs int64,
	opts CorrectionWindowOptions,
) (AudioCorrectionWindow, int) {
	win, nextStart := nextBoundedCorrectionWindow(segments, segTenths, startIdx, bucket.EndIdx, opts, provider.CorrectAudioSystemPrompt)
	audioStart := bucket.AudioStartMs
	audioEnd := bucket.AudioEndMs
	if startIdx > bucket.StartIdx || nextStart < bucket.EndIdx {
		subStart := max(int64(0), segments[startIdx].StartMs-assetOffsetMs)
		subEnd := max(subStart, segments[startIdx].EndMs-assetOffsetMs)
		for idx := startIdx + 1; idx < nextStart; idx++ {
			s := max(int64(0), segments[idx].StartMs-assetOffsetMs)
			e := max(s, segments[idx].EndMs-assetOffsetMs)
			if s < subStart {
				subStart = s
			}
			if e > subEnd {
				subEnd = e
			}
		}
		audioStart = max(bucket.AudioStartMs, subStart)
		audioEnd = min(bucket.AudioEndMs, max(audioStart+1000, subEnd))
		if audioEnd <= audioStart {
			audioStart = bucket.AudioStartMs
			audioEnd = bucket.AudioEndMs
		}
	}
	return AudioCorrectionWindow{
		CorrectionWindow: win,
		AudioStartMs:     audioStart,
		AudioEndMs:       audioEnd,
	}, nextStart
}

func nextCorrectionWindow(segments []db.TranscriptSegment, segTenths []int64, startIdx int, opts CorrectionWindowOptions) (CorrectionWindow, int) {
	return nextBoundedCorrectionWindow(segments, segTenths, startIdx, len(segments), opts, provider.CorrectSystemPrompt)
}

func nextBoundedCorrectionWindow(segments []db.TranscriptSegment, segTenths []int64, startIdx, limitIdx int, opts CorrectionWindowOptions, systemPrompt string) (CorrectionWindow, int) {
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

	sysTokens := EstimateTokens(systemPrompt)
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
	for i := startIdx; i < limitIdx; i++ {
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

	if limitIdx >= len(segments) && baseTenths+beforeTotalTenths+remTenths <= userMaxTenths {
		return CorrectionWindow{
			ContextBefore:   before,
			Segments:        segments[startIdx:limitIdx],
			Hotwords:        fittedHotwords,
			SessionGlossary: fittedGlossary,
		}, limitIdx
	}

	endIdx := startIdx + 1
	bodyTenths := segTenths[startIdx]
	for endIdx < limitIdx && baseTenths+beforeTotalTenths+bodyTenths+segTenths[endIdx] <= userMaxTenths {
		bodyTenths += segTenths[endIdx]
		endIdx++
	}
	if endIdx >= len(segments) {
		return CorrectionWindow{
			ContextBefore:   before,
			Segments:        segments[startIdx:endIdx],
			Hotwords:        fittedHotwords,
			SessionGlossary: fittedGlossary,
		}, endIdx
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
	editID            int
	start             int
	end               int
	from              string
	to                string
	fromRunes         int
	toRunes           int
	changedRunes      int
	hardSpeech        bool
	touchesHardSpeech bool
}

func ApplySparseCorrections(window []db.TranscriptSegment, edits []provider.CorrectionEdit) (applied map[int]string, rejected int) {
	applied, _, rejected = applySparseCorrectionsWithGlossary(window, edits, false)
	return applied, rejected
}

func ApplyAudioSparseCorrections(window []db.TranscriptSegment, edits []provider.CorrectionEdit) (applied map[int]string, rejected int) {
	applied, _, rejected = applySparseCorrectionsWithGlossary(window, edits, true)
	return applied, rejected
}

func applySparseCorrectionsWithGlossary(window []db.TranscriptSegment, edits []provider.CorrectionEdit, audioAttached bool) (applied map[int]string, confirmed []provider.GlossaryEntry, rejected int) {
	if len(edits) == 0 {
		return nil, nil, 0
	}

	segBySeq := make(map[int]db.TranscriptSegment, len(window))
	windowSpeakers := make(map[string]struct{}, len(window))
	for _, seg := range window {
		segBySeq[seg.Seq] = seg
		if lbl := strings.TrimSpace(seg.SpeakerLabel); lbl != "" {
			windowSpeakers[lbl] = struct{}{}
		}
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
		hardSpeech := audioAttached && isHardSpeechPlaceholder(edit.From)
		fromRunes := utf8.RuneCountInString(edit.From)
		toRunes := utf8.RuneCountInString(edit.To)
		maxToRunes := maxCorrectionEditRunes
		if hardSpeech {
			maxToRunes = maxHardSpeechAudioRestoreRunes
		}
		if fromRunes > maxCorrectionEditRunes || toRunes > maxToRunes {
			rejected++
			continue
		}
		if hasControlOrNewline(edit.From) || hasControlOrNewline(edit.To) {
			rejected++
			continue
		}
		if introducesSpeakerOrSeqPrefix(edit.From, edit.To, windowSpeakers) {
			rejected++
			continue
		}

		segText := seg.EffectiveText()
		starts, ok := findNonOverlappingMatches(segText, edit.From)
		if !ok {
			rejected++
			continue
		}
		hardSpeechRanges := findHardSpeechByteRanges(segText)
		touchesHardSpeech := hardSpeech || containsHardSpeechPlaceholder(edit.From)
		if !touchesHardSpeech && len(hardSpeechRanges) > 0 {
			for _, pos := range starts {
				if overlapsAnyByteRange(pos, pos+len(edit.From), hardSpeechRanges) {
					touchesHardSpeech = true
					break
				}
			}
		}
		if !audioAttached && touchesHardSpeech {
			rejected++
			continue
		}
		if hardSpeech && len(starts) != 1 {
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
		if !hardSpeech && exceedsRewriteLimit(segRunes, count*fromRunes, count*toRunes, count*changedRunes, count) {
			rejected++
			continue
		}

		for _, pos := range starts {
			bySeq[edit.Seq] = append(bySeq[edit.Seq], correctionSpan{
				editID:            editID,
				start:             pos,
				end:               pos + len(edit.From),
				from:              edit.From,
				to:                edit.To,
				fromRunes:         fromRunes,
				toRunes:           toRunes,
				changedRunes:      changedRunes,
				hardSpeech:        hardSpeech,
				touchesHardSpeech: touchesHardSpeech,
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
		var totalFrom, totalTo, totalChanged, nonHardCount, hardFromRunes int
		for _, sp := range nonOverlapping {
			if sp.hardSpeech {
				hardFromRunes += sp.fromRunes
				continue
			}
			nonHardCount++
			totalFrom += sp.fromRunes
			totalTo += sp.toRunes
			totalChanged += sp.changedRunes
		}
		if nonHardCount > 0 && exceedsRewriteLimit(max(1, segRunes-hardFromRunes), totalFrom, totalTo, totalChanged, nonHardCount) {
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
		if introducesSpeakerOrSeqPrefix(segText, corrected, windowSpeakers) {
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
			if sp.touchesHardSpeech {
				continue
			}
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

const (
	hardSpeechPlaceholderLower           = "[hard speech]"
	unintelligibleSpeechPlaceholderLower = "[unintelligible speech]"
)

var speechUnintelligiblePlaceholdersLower = [...]string{
	hardSpeechPlaceholderLower,
	unintelligibleSpeechPlaceholderLower,
}

func isHardSpeechPlaceholder(s string) bool {
	trimmed := strings.TrimSpace(s)
	for _, ph := range speechUnintelligiblePlaceholdersLower {
		if equalFoldASCII(trimmed, ph) {
			return true
		}
	}
	return false
}

func containsHardSpeechPlaceholder(s string) bool {
	return len(findHardSpeechByteRanges(s)) > 0
}

func equalFoldASCII(s, lowerASCII string) bool {
	if len(s) != len(lowerASCII) {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerASCII[i] {
			return false
		}
	}
	return true
}

func findHardSpeechByteRanges(s string) [][2]int {
	if len(s) < len(hardSpeechPlaceholderLower) {
		return nil
	}
	var ranges [][2]int
	for i := 0; i < len(s); i++ {
		if s[i] != '[' {
			continue
		}
		for _, ph := range speechUnintelligiblePlaceholdersLower {
			n := len(ph)
			if i+n <= len(s) && equalFoldASCII(s[i:i+n], ph) {
				ranges = append(ranges, [2]int{i, i + n})
				i += n - 1
				break
			}
		}
	}
	return ranges
}

func overlapsAnyByteRange(start, end int, ranges [][2]int) bool {
	for _, r := range ranges {
		if start < r[1] && end > r[0] {
			return true
		}
	}
	return false
}

func introducesSpeakerOrSeqPrefix(from, to string, windowSpeakers map[string]struct{}) bool {
	lowerFrom := strings.ToLower(from)
	lowerTo := strings.ToLower(to)
	if strings.Contains(lowerTo, "[seq=") && !strings.Contains(lowerFrom, "[seq=") {
		return true
	}
	toLabel, ok := detectLeadingSpeakerPrefix(to, windowSpeakers)
	if !ok {
		return false
	}
	if fromLabel, fromHasPrefix := detectLeadingSpeakerPrefix(from, windowSpeakers); fromHasPrefix && strings.EqualFold(toLabel, fromLabel) {
		return false
	}
	return true
}

func stripLeadingQuoteWrappers(s string) string {
	return strings.TrimLeftFunc(s, func(r rune) bool {
		if unicode.IsSpace(r) {
			return true
		}
		switch r {
		case '"', '\'', '“', '”', '‘', '’', '「', '『', '（', '(':
			return true
		default:
			return false
		}
	})
}

const trailingQuoteWrappers = "\"'”’」』)）"

func detectLeadingSpeakerPrefix(s string, windowSpeakers map[string]struct{}) (string, bool) {
	trimmed := stripLeadingQuoteWrappers(s)
	if trimmed == "" {
		return "", false
	}
	if prefix, ok := extractLeadingColonPrefix(trimmed); ok {
		cleanPrefix := strings.TrimRight(prefix, trailingQuoteWrappers)
		if _, known := windowSpeakers[cleanPrefix]; known {
			return cleanPrefix, true
		}
		if isStandardSpeakerLabel(cleanPrefix) {
			return cleanPrefix, true
		}
	}
	// Also catch whitespace-separated synthetic speaker labels without a colon
	// (e.g. "[我] 已经布好了", "spk_0 已经布好了", "\"[我] 已经布好了\"").
	if idx := strings.IndexFunc(trimmed, unicode.IsSpace); idx > 0 {
		tok := strings.TrimRight(trimmed[:idx], trailingQuoteWrappers)
		if isStandardSpeakerLabel(tok) && strings.TrimSpace(trimmed[idx:]) != "" {
			return tok, true
		}
	}
	// Catch bracket-bounded canonical speaker labels immediately followed by text
	// without colon or whitespace (e.g. "[我]已经布好了", "[spk_0]已经布好了").
	if strings.HasPrefix(trimmed, "[") {
		if closeIdx := strings.IndexByte(trimmed, ']'); closeIdx > 1 && closeIdx <= 24 {
			bracketed := trimmed[:closeIdx+1]
			inner := trimmed[1:closeIdx]
			if strings.TrimSpace(trimmed[closeIdx+1:]) != "" && (isStandardSpeakerLabel(bracketed) || isStandardSpeakerLabel(inner)) {
				return bracketed, true
			}
		}
	}
	return "", false
}

func extractLeadingColonPrefix(s string) (string, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", false
	}
	runes := 0
	for i, r := range trimmed {
		if r == ':' || r == '：' {
			prefix := strings.TrimSpace(trimmed[:i])
			if prefix == "" {
				return "", false
			}
			return prefix, true
		}
		runes++
		if runes > 24 {
			return "", false
		}
	}
	return "", false
}

func isStandardSpeakerLabel(label string) bool {
	s := strings.ToLower(strings.TrimSpace(label))
	if s == "[我]" {
		return true
	}
	for len(s) >= 3 && (s[0] == 'c' || s[0] == 'w') {
		i := 1
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i > 1 && i < len(s) && s[i] == '_' {
			s = s[i+1:]
			continue
		}
		break
	}
	var rest string
	switch {
	case strings.HasPrefix(s, "spk_"):
		rest = s[len("spk_"):]
	case strings.HasPrefix(s, "speaker_"):
		rest = s[len("speaker_"):]
	default:
		return false
	}
	if rest == "" {
		return false
	}
	for i := range len(rest) {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	return true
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
