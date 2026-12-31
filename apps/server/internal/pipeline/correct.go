package pipeline

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/stats"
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

	minAudioSplitParts          = 2
	maxAudioSplitParts          = 8
	maxAudioDropDurationMs      = 15_000
	maxAudioDropEffectiveChars  = 40
	maxAudioSpeechCharsPerSec   = 15.0
	audioSpeechCharsAllowance   = 30
	repetitionMinPhraseRunes    = 4
	repetitionMinPhraseRepeats  = 4
	repetitionMinSingleRepeats  = 12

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

func computeAudioSegmentTokenTenths(segments []db.TranscriptSegment, assetOffsetMs int64, dualTrack bool) []int64 {
	tenths := make([]int64, len(segments))
	for i, seg := range segments {
		startMs := max(int64(0), seg.StartMs-assetOffsetMs)
		endMs := max(startMs, seg.EndMs-assetOffsetMs)
		tenths[i] = estimateTokenTenths(provider.FormatAudioCorrectionLine(provider.CorrectionLine{
			Seq:     seg.Seq,
			Speaker: seg.SpeakerLabel,
			Text:    seg.Text,
			StartMs: startMs,
			EndMs:   endMs,
			Channel: seg.Channel,
		}, 0, dualTrack))
	}
	return tenths
}

func hasDualTrackChannel(segments []db.TranscriptSegment) bool {
	for _, seg := range segments {
		if seg.Channel == ChannelLeft || seg.Channel == ChannelRight {
			return true
		}
	}
	return false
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
	dualTrack := opts.PromptOverhead.DualTrack || hasDualTrackChannel(segments)
	segTenths := computeAudioSegmentTokenTenths(segments, assetOffsetMs, dualTrack)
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
	audioOpts := opts
	audioOpts.PromptOverhead.AudioFormat = cmp.Or(strings.TrimSpace(audioOpts.PromptOverhead.AudioFormat), provider.DefaultAudioGroundedFormat)
	audioOpts.PromptOverhead.DualTrack = audioOpts.PromptOverhead.DualTrack || hasDualTrackChannel(segments)
	audioOpts.PromptOverhead.AudioWindowStartMs = bucket.AudioStartMs
	audioOpts.PromptOverhead.AudioWindowEndMs = bucket.AudioEndMs
	win, nextStart := nextBoundedCorrectionWindow(segments, segTenths, startIdx, bucket.EndIdx, audioOpts, provider.CorrectAudioSystemPrompt)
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
		SessionTitle:       opts.PromptOverhead.SessionTitle,
		SourceType:         opts.PromptOverhead.SourceType,
		SourceApp:          opts.PromptOverhead.SourceApp,
		Tags:               opts.PromptOverhead.Tags,
		Speakers:           opts.PromptOverhead.Speakers,
		AudioFormat:        opts.PromptOverhead.AudioFormat,
		AudioWindowStartMs: opts.PromptOverhead.AudioWindowStartMs,
		AudioWindowEndMs:   opts.PromptOverhead.AudioWindowEndMs,
		DualTrack:          opts.PromptOverhead.DualTrack,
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

func toAudioCorrectionLines(segs []db.TranscriptSegment, assetOffsetMs int64) []provider.CorrectionLine {
	if len(segs) == 0 {
		return nil
	}
	lines := make([]provider.CorrectionLine, len(segs))
	for i, seg := range segs {
		startMs := max(int64(0), seg.StartMs-assetOffsetMs)
		endMs := max(startMs, seg.EndMs-assetOffsetMs)
		lines[i] = provider.CorrectionLine{
			Seq:     seg.Seq,
			Speaker: seg.SpeakerLabel,
			Text:    seg.Text,
			StartMs: startMs,
			EndMs:   endMs,
			Channel: seg.Channel,
		}
	}
	return lines
}

type AudioRefinementOptions struct {
	DualTrack     bool
	KnownSpeakers []string
	// ReservedSpeakers lists labels (such as human-confirmed session_speakers from
	// prior refinements) that must never be allocated to newly minted spk_new_*
	// speakers, while not being added to AllowedCanonical unless also in KnownSpeakers.
	ReservedSpeakers []string
	ChunkIndex       int
	NextSpeakerNum   int
	// AllowDropAll permits dropping every segment in this window when sibling
	// windows of the same asset still hold surviving segments. The caller MUST
	// still enforce that an asset never drops to zero total segments.
	AllowDropAll bool
}

type AudioRefinementResult struct {
	Segments           []db.TranscriptSegment
	NextSpeakerNum     int
	AllocatedNewLabels map[string]string
	HotwordDiffPairs   []db.CorrectionGlossaryHit
	Rewritten          int
	SplitSources       int
	SplitSegments      int
	SpeakerFixed       int
	Dropped            int
	Rejected           int
	StructuralChanged  bool
}

// ComputeNextSpeakerNumber scans canonical speaker labels (including chunk/window
// namespaced labels like c1_spk_2 or w0_spk_3) and returns max(N)+1 so newly
// minted spk_<N> labels never collide with existing labels.
func ComputeNextSpeakerNumber(labels []string) int {
	maxNum := -1
	for _, raw := range labels {
		if n, ok := extractSpeakerNumber(raw); ok && n > maxNum {
			maxNum = n
		}
	}
	return maxNum + 1
}

func extractSpeakerNumber(label string) (int, bool) {
	s := strings.ToLower(strings.TrimSpace(label))
	if s == "" || s == stats.SelfSpeakerLabel {
		return 0, false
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
		return 0, false
	}
	if rest == "" {
		return 0, false
	}
	for i := range len(rest) {
		if rest[i] < '0' || rest[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func parseNewSpeakerTempLabel(label string) (int, bool) {
	if !strings.HasPrefix(label, "spk_new_") {
		return 0, false
	}
	rest := label[len("spk_new_"):]
	if rest == "" {
		return 0, false
	}
	for i := range len(rest) {
		if rest[i] < '0' || rest[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

func maxAudioRefinementEffectiveChars(startMs, endMs int64) int {
	durMs := max(int64(0), endMs-startMs)
	durSec := float64(durMs) / 1000.0
	return int(math.Ceil(durSec*maxAudioSpeechCharsPerSec)) + audioSpeechCharsAllowance
}

func hasRepetitionLoop(s string) bool {
	compact := make([]rune, 0, len(s))
	for _, r := range s {
		if r >= 0xFF01 && r <= 0xFF5E {
			r -= 0xFEE0
		}
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			compact = append(compact, unicode.ToLower(r))
		}
	}
	n := len(compact)
	if n == 0 {
		return false
	}

	// Single-rune consecutive repetition >= 12.
	run := 1
	for i := 1; i < n; i++ {
		if compact[i] == compact[i-1] {
			run++
			if run >= repetitionMinSingleRepeats {
				return true
			}
		} else {
			run = 1
		}
	}

	// Phrase (len >= 4, up to full n/4) consecutive repetition >= 4.
	// Using a per-period equality run scan keeps worst-case runtime O(N^2) with
	// zero allocations while catching arbitrarily long repeated sentences.
	maxL := n / repetitionMinPhraseRepeats
	if maxL < repetitionMinPhraseRunes {
		return false
	}
	for l := repetitionMinPhraseRunes; l <= maxL; l++ {
		need := (repetitionMinPhraseRepeats - 1) * l
		matchRun := 0
		limit := n - l
		for i := 0; i < limit; i++ {
			if compact[i] == compact[i+l] {
				matchRun++
				if matchRun >= need {
					return true
				}
			} else {
				matchRun = 0
			}
		}
	}
	return false
}

func buildUntouchedAudioSegment(seg db.TranscriptSegment) db.TranscriptSegment {
	out := seg
	out.SourceRawID = cmp.Or(seg.SourceRawID, seg.ID)
	out.CorrectedText = ""
	out.RefinementKind = db.RefinementKindNone
	out.ManualEdited = false
	return out
}

// ApplyAudioRefinementOps validates and applies structured multimodal audio
// refinement ops (rewrite, split, drop) onto an immutable window of raw
// transcript segments without mutating the input slice.
//
// Pure-text guardrails (32 runes / 50% / no whole-sentence rewrite) do NOT
// apply here; instead physical channel boundaries, canonical/isolated speaker
// labels, speaking-rate upper bounds, anti-repetition detection, drop limits,
// word-aligned/proportional split timestamps, and per-op rejection isolation
// are strictly enforced.
func ApplyAudioRefinementOps(
	window []db.TranscriptSegment,
	ops []provider.AudioRefinementOp,
	opts AudioRefinementOptions,
) AudioRefinementResult {
	dualTrack := opts.DualTrack || hasDualTrackChannel(window)

	allowedCanonical := make(map[string]struct{}, len(opts.KnownSpeakers)+len(window))
	windowSpeakers := make(map[string]struct{}, len(opts.KnownSpeakers)+len(window))
	allLabels := make([]string, 0, len(opts.KnownSpeakers)+len(window))
	addKnown := func(lbl string) {
		lbl = strings.TrimSpace(lbl)
		if lbl == "" {
			return
		}
		windowSpeakers[lbl] = struct{}{}
		allowedCanonical[lbl] = struct{}{}
		allLabels = append(allLabels, lbl)
	}
	for _, lbl := range opts.KnownSpeakers {
		addKnown(lbl)
	}
	for _, seg := range window {
		addKnown(seg.SpeakerLabel)
	}

	nextSpeakerNum := max(opts.NextSpeakerNum, ComputeNextSpeakerNumber(allLabels), ComputeNextSpeakerNumber(opts.ReservedSpeakers))
	usedLabels := make(map[string]struct{}, len(allowedCanonical)+len(opts.ReservedSpeakers)+4)
	maps.Copy(usedLabels, allowedCanonical)
	for _, lbl := range opts.ReservedSpeakers {
		if trimmed := strings.TrimSpace(lbl); trimmed != "" {
			usedLabels[trimmed] = struct{}{}
		}
	}

	if len(window) == 0 {
		return AudioRefinementResult{
			NextSpeakerNum: nextSpeakerNum,
			Rejected:       len(ops),
		}
	}

	segBySeq := make(map[int]db.TranscriptSegment, len(window))
	for _, seg := range window {
		segBySeq[seg.Seq] = seg
	}

	res := AudioRefinementResult{
		Segments:       make([]db.TranscriptSegment, 0, len(window)),
		NextSpeakerNum: nextSpeakerNum,
	}

	opsBySeq := make(map[int][]provider.AudioRefinementOp, len(ops))
	for _, op := range ops {
		if _, ok := segBySeq[op.Seq]; !ok {
			res.Rejected++
			continue
		}
		opsBySeq[op.Seq] = append(opsBySeq[op.Seq], op)
	}

	// Reject all conflicting ops targeting the same seq.
	singleOpBySeq := make(map[int]provider.AudioRefinementOp, len(opsBySeq))
	for seq, list := range opsBySeq {
		if len(list) > 1 {
			res.Rejected += len(list)
			continue
		}
		singleOpBySeq[seq] = list[0]
	}

	tempToCanonical := make(map[string]string)
	validateTargetSpeaker := func(rawTarget string, seg db.TranscriptSegment) (string, bool, bool) {
		if hasControlOrNewline(rawTarget) {
			return "", false, false
		}
		target := strings.TrimSpace(rawTarget)
		if target == "" {
			return "", false, false
		}
		if dualTrack {
			if seg.Channel == ChannelLeft {
				if target != seg.SpeakerLabel {
					return "", false, false
				}
				return target, false, true
			}
			if target == stats.SelfSpeakerLabel {
				return "", false, false
			}
		} else if target == stats.SelfSpeakerLabel {
			return "", false, false
		}
		if _, ok := allowedCanonical[target]; ok {
			return target, false, true
		}
		if _, ok := parseNewSpeakerTempLabel(target); ok {
			return target, true, true
		}
		return "", false, false
	}

	materializeSpeaker := func(target string, isTemp bool) string {
		if !isTemp {
			return target
		}
		if mapped, ok := tempToCanonical[target]; ok {
			return mapped
		}
		for {
			cand := namespaceChunkSpeakerLabel(opts.ChunkIndex, fmt.Sprintf("spk_%d", nextSpeakerNum))
			nextSpeakerNum++
			if _, exists := usedLabels[cand]; exists {
				continue
			}
			usedLabels[cand] = struct{}{}
			tempToCanonical[target] = cand
			if res.AllocatedNewLabels == nil {
				res.AllocatedNewLabels = make(map[string]string)
			}
			res.AllocatedNewLabels[target] = cand
			return cand
		}
	}

	validateAudioText := func(rawOriginText, candidate string) (string, bool) {
		if hasControlOrNewline(candidate) {
			return "", false
		}
		trimmed := strings.TrimSpace(candidate)
		if trimmed == "" {
			return "", false
		}
		if introducesSpeakerOrSeqPrefix(rawOriginText, trimmed, windowSpeakers) {
			return "", false
		}
		if hasRepetitionLoop(trimmed) {
			return "", false
		}
		return trimmed, true
	}

	for _, seg := range window {
		op, hasOp := singleOpBySeq[seg.Seq]
		if !hasOp {
			res.Segments = append(res.Segments, buildUntouchedAudioSegment(seg))
			continue
		}

		action := strings.ToLower(strings.TrimSpace(op.Action))
		switch action {
		case provider.AudioRefinementActionRewrite:
			newText, ok := validateAudioText(seg.Text, op.Text)
			if !ok {
				res.Rejected++
				res.Segments = append(res.Segments, buildUntouchedAudioSegment(seg))
				continue
			}
			if effectiveRuneCount(newText) > maxAudioRefinementEffectiveChars(seg.StartMs, seg.EndMs) {
				res.Rejected++
				res.Segments = append(res.Segments, buildUntouchedAudioSegment(seg))
				continue
			}

			rawTargetSpeaker := op.Speaker
			if strings.TrimSpace(rawTargetSpeaker) == "" {
				rawTargetSpeaker = seg.SpeakerLabel
			}
			validatedSpk, isTemp, spkOK := validateTargetSpeaker(rawTargetSpeaker, seg)
			if !spkOK {
				res.Rejected++
				res.Segments = append(res.Segments, buildUntouchedAudioSegment(seg))
				continue
			}

			resolvedSpk := materializeSpeaker(validatedSpk, isTemp)
			textChanged := newText != seg.Text
			speakerChanged := resolvedSpk != seg.SpeakerLabel

			if !textChanged && !speakerChanged {
				res.Segments = append(res.Segments, buildUntouchedAudioSegment(seg))
				continue
			}

			updated := buildUntouchedAudioSegment(seg)
			updated.SpeakerLabel = resolvedSpk
			switch {
			case textChanged && speakerChanged:
				updated.CorrectedText = newText
				updated.WordsJSON = ""
				updated.RefinementKind = db.RefinementKindRewriteSpeaker
				res.Rewritten++
				res.SpeakerFixed++
				res.StructuralChanged = true
			case textChanged:
				updated.CorrectedText = newText
				updated.WordsJSON = ""
				updated.RefinementKind = db.RefinementKindRewrite
				res.Rewritten++
			default:
				// Pure speaker fix: preserve raw Text, empty CorrectedText, and original WordsJSON.
				updated.CorrectedText = ""
				updated.RefinementKind = db.RefinementKindSpeakerFixed
				res.SpeakerFixed++
				res.StructuralChanged = true
			}

			if textChanged && !containsHardSpeechPlaceholder(seg.Text) {
				if hits := ExtractHotwordCandidatesFromDiff(seg.Text, newText); len(hits) > 0 {
					res.HotwordDiffPairs = append(res.HotwordDiffPairs, hits...)
				}
			}
			res.Segments = append(res.Segments, updated)

		case provider.AudioRefinementActionSplit:
			if dualTrack && seg.Channel == ChannelLeft {
				res.Rejected++
				res.Segments = append(res.Segments, buildUntouchedAudioSegment(seg))
				continue
			}
			if len(op.Segments) < minAudioSplitParts || len(op.Segments) > maxAudioSplitParts {
				res.Rejected++
				res.Segments = append(res.Segments, buildUntouchedAudioSegment(seg))
				continue
			}

			type validatedPart struct {
				text        string
				splitAnchor string
				rawSpeaker  string
				isTemp      bool
			}
			parts := make([]validatedPart, len(op.Segments))
			splitInputs := make([]SplitPartInput, len(op.Segments))
			var (
				totalEffChars int
				combinedText  strings.Builder
				valid         = true
			)
			for i, p := range op.Segments {
				partText, textOK := validateAudioText(seg.Text, p.Text)
				if !textOK {
					valid = false
					break
				}
				if hasControlOrNewline(p.SplitAnchor) {
					valid = false
					break
				}
				spk, isTemp, spkOK := validateTargetSpeaker(p.Speaker, seg)
				if !spkOK {
					valid = false
					break
				}
				totalEffChars += effectiveRuneCount(partText)
				combinedText.WriteString(partText)
				parts[i] = validatedPart{
					text:        partText,
					splitAnchor: strings.TrimSpace(p.SplitAnchor),
					rawSpeaker:  spk,
					isTemp:      isTemp,
				}
				splitInputs[i] = SplitPartInput{
					Text:        partText,
					SplitAnchor: parts[i].splitAnchor,
				}
			}
			if !valid ||
				totalEffChars > maxAudioRefinementEffectiveChars(seg.StartMs, seg.EndMs) ||
				hasRepetitionLoop(combinedText.String()) {
				res.Rejected++
				res.Segments = append(res.Segments, buildUntouchedAudioSegment(seg))
				continue
			}

			timings, err := SplitSegmentTimestamps(seg, splitInputs)
			if err != nil || len(timings) != len(parts) {
				res.Rejected++
				res.Segments = append(res.Segments, buildUntouchedAudioSegment(seg))
				continue
			}

			rawID := cmp.Or(seg.SourceRawID, seg.ID)
			for i, p := range parts {
				resolvedSpk := materializeSpeaker(p.rawSpeaker, p.isTemp)
				if resolvedSpk != seg.SpeakerLabel {
					res.SpeakerFixed++
				}
				res.Segments = append(res.Segments, db.TranscriptSegment{
					SessionID:      seg.SessionID,
					AssetID:        seg.AssetID,
					Seq:            seg.Seq,
					SpeakerLabel:   resolvedSpk,
					Channel:        seg.Channel,
					StartMs:        timings[i].StartMs,
					EndMs:          timings[i].EndMs,
					Text:           p.text,
					CorrectedText:  "",
					Confidence:     seg.Confidence,
					WordsJSON:      timings[i].WordsJSON,
					SourceRawID:    rawID,
					RefinementKind: db.RefinementKindSplit,
					ManualEdited:   false,
					CreatedAt:      seg.CreatedAt,
				})
			}
			res.SplitSources++
			res.SplitSegments += len(parts)
			res.StructuralChanged = true

		case provider.AudioRefinementActionDrop:
			durMs := max(int64(0), seg.EndMs-seg.StartMs)
			if durMs > maxAudioDropDurationMs || effectiveRuneCount(seg.Text) > maxAudioDropEffectiveChars {
				res.Rejected++
				res.Segments = append(res.Segments, buildUntouchedAudioSegment(seg))
				continue
			}
			res.Dropped++
			res.StructuralChanged = true

		default:
			res.Rejected++
			res.Segments = append(res.Segments, buildUntouchedAudioSegment(seg))
		}
	}

	// Guard against dropping every segment in the asset/window to zero rows.
	if !opts.AllowDropAll && len(window) > 0 && len(res.Segments) == 0 {
		res.Rejected += res.Dropped
		res.Dropped = 0
		res.Segments = make([]db.TranscriptSegment, len(window))
		for i, seg := range window {
			res.Segments[i] = buildUntouchedAudioSegment(seg)
		}
		res.StructuralChanged = res.SplitSources > 0 || res.SpeakerFixed > 0 || res.Dropped > 0
	}

	res.NextSpeakerNum = nextSpeakerNum
	return res
}
