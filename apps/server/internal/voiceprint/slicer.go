package voiceprint

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/dedup"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/stats"
)

const (
	SpanBoundaryMarginMs  int64 = 150
	MinCleanSpanMs        int64 = 2000
	maxWordBoundarySnapMs int64 = 500
)

type CleanSpan struct {
	AssetID        string
	Channel        string
	SessionStartMs int64
	SessionEndMs   int64
}

type CleanSelection struct {
	SpeakerLabel  string
	Spans         []CleanSpan
	TotalMs       int64
	SampleStartMs int64
	SampleEndMs   int64
}

type PreparedSlice struct {
	SpeakerLabel  string
	AudioPath     string
	SourceType    string
	SelectedMs    int64
	SampleStartMs int64
	SampleEndMs   int64
	IsLeftTrack   bool
}

type interval struct {
	start int64
	end   int64
}

func normalizeSegmentChannel(ch string) string {
	return strings.ToLower(strings.TrimSpace(ch))
}

func channelsCanOverlap(chA, chB string) bool {
	a := normalizeSegmentChannel(chA)
	b := normalizeSegmentChannel(chB)
	if (a == "left" && b == "right") || (a == "right" && b == "left") {
		return false
	}
	return true
}

func SelectCleanSpans(segments []db.TranscriptSegment, targetLabels []string) map[string]CleanSelection {
	if len(segments) == 0 {
		return nil
	}
	var allowed map[string]bool
	if len(targetLabels) > 0 {
		allowed = make(map[string]bool, len(targetLabels))
		for _, lbl := range targetLabels {
			if t := strings.TrimSpace(lbl); t != "" {
				allowed[t] = true
			}
		}
	}

	bySpeaker := make(map[string][]db.TranscriptSegment)
	var speakerOrder []string
	for _, seg := range segments {
		lbl := strings.TrimSpace(seg.SpeakerLabel)
		if seg.StartMs < 0 {
			seg.StartMs = 0
		}
		if lbl == "" || seg.EndMs <= seg.StartMs {
			continue
		}
		if _, exists := bySpeaker[lbl]; !exists {
			speakerOrder = append(speakerOrder, lbl)
		}
		bySpeaker[lbl] = append(bySpeaker[lbl], seg)
	}

	out := make(map[string]CleanSelection)
	for _, lbl := range speakerOrder {
		if allowed != nil && !allowed[lbl] {
			continue
		}

		// Isolate overlap subtraction by channel so physically separate stereo
		// tracks (left [我] vs right spk_X) never subtract spans from each other.
		mergedOthersByChannel := make(map[string][]interval)
		getOthersForChannel := func(ch string) []interval {
			normCh := normalizeSegmentChannel(ch)
			if cached, ok := mergedOthersByChannel[normCh]; ok {
				return cached
			}
			var others []interval
			for otherLbl, otherSegs := range bySpeaker {
				if otherLbl == lbl {
					continue
				}
				for _, os := range otherSegs {
					if os.EndMs > os.StartMs && channelsCanOverlap(normCh, os.Channel) {
						others = append(others, interval{start: os.StartMs, end: os.EndMs})
					}
				}
			}
			merged := mergeIntervals(others)
			mergedOthersByChannel[normCh] = merged
			return merged
		}

		var clean []CleanSpan
		for _, seg := range bySpeaker[lbl] {
			others := getOthersForChannel(seg.Channel)
			words := parseSegmentWords(seg.WordsJSON)
			pieces := subtractIntervals(interval{start: seg.StartMs, end: seg.EndMs}, others)
			for _, p := range pieces {
				trimmed, ok := trimCleanSpan(p, words)
				if !ok {
					continue
				}
				clean = append(clean, CleanSpan{
					AssetID:        seg.AssetID,
					Channel:        seg.Channel,
					SessionStartMs: trimmed.start,
					SessionEndMs:   trimmed.end,
				})
			}
		}
		if len(clean) == 0 {
			continue
		}
		sel, ok := buildCleanSelection(lbl, clean)
		if !ok {
			continue
		}

		out[lbl] = sel
	}
	return out
}

func SelectCleanSpansForAligned(
	segments []db.TranscriptSegment,
	targetLabel string,
	aligned []dedup.AlignedSegmentPair,
) (CleanSelection, bool) {
	targetLabel = strings.TrimSpace(targetLabel)
	if len(segments) == 0 || targetLabel == "" || len(aligned) == 0 {
		return CleanSelection{}, false
	}

	alignedIDs := make(map[int64]bool, len(aligned))
	var alignedIvs []interval
	for _, p := range aligned {
		if p.ExternalSegmentID > 0 {
			alignedIDs[p.ExternalSegmentID] = true
		}
		startMs := max(int64(0), p.ExternalStartMs)
		if p.ExternalEndMs > startMs {
			alignedIvs = append(alignedIvs, interval{start: startMs, end: p.ExternalEndMs})
		}
	}
	if len(alignedIvs) == 0 {
		return CleanSelection{}, false
	}
	alignedIvs = mergeIntervals(alignedIvs)

	var (
		targetSegs []db.TranscriptSegment
		otherSegs  []db.TranscriptSegment
	)
	for _, seg := range segments {
		lbl := strings.TrimSpace(seg.SpeakerLabel)
		if seg.StartMs < 0 {
			seg.StartMs = 0
		}
		if lbl == "" || seg.EndMs <= seg.StartMs {
			continue
		}
		if lbl == targetLabel {
			if seg.ID > 0 && len(alignedIDs) > 0 && !alignedIDs[seg.ID] {
				continue
			}
			targetSegs = append(targetSegs, seg)
		} else {
			otherSegs = append(otherSegs, seg)
		}
	}
	if len(targetSegs) == 0 {
		return CleanSelection{}, false
	}

	mergedOthersByChannel := make(map[string][]interval)
	getOthersForChannel := func(ch string) []interval {
		normCh := normalizeSegmentChannel(ch)
		if cached, ok := mergedOthersByChannel[normCh]; ok {
			return cached
		}
		var others []interval
		for _, os := range otherSegs {
			if channelsCanOverlap(normCh, os.Channel) {
				others = append(others, interval{start: os.StartMs, end: os.EndMs})
			}
		}
		merged := mergeIntervals(others)
		mergedOthersByChannel[normCh] = merged
		return merged
	}

	var clean []CleanSpan
	for _, seg := range targetSegs {
		others := getOthersForChannel(seg.Channel)
		words := parseSegmentWords(seg.WordsJSON)
		clipped := intersectIntervals(interval{start: seg.StartMs, end: seg.EndMs}, alignedIvs)
		for _, piece := range clipped {
			for _, p := range subtractIntervals(piece, others) {
				trimmed, ok := trimCleanSpan(p, words)
				if !ok {
					continue
				}
				clean = append(clean, CleanSpan{
					AssetID:        seg.AssetID,
					Channel:        seg.Channel,
					SessionStartMs: trimmed.start,
					SessionEndMs:   trimmed.end,
				})
			}
		}
	}
	sel, ok := buildCleanSelection(targetLabel, clean)
	if !ok || sel.TotalMs < MinCleanSpanMs {
		return CleanSelection{}, false
	}
	return sel, true
}

func parseSegmentWords(wordsJSON string) []provider.ASRWord {
	trimmed := strings.TrimSpace(wordsJSON)
	if trimmed == "" {
		return nil
	}
	var raw []provider.ASRWord
	if err := json.Unmarshal([]byte(trimmed), &raw); err != nil || len(raw) == 0 {
		return nil
	}
	words := make([]provider.ASRWord, 0, len(raw))
	for _, w := range raw {
		if w.EndMs <= w.StartMs || w.EndMs <= 0 {
			continue
		}
		if w.StartMs < 0 {
			w.StartMs = 0
		}
		words = append(words, w)
	}
	if len(words) == 0 {
		return nil
	}
	return words
}

// trimCleanSpan shrinks a non-overlapping segment piece inward by SpanBoundaryMarginMs
// on both edges to avoid speaker-transition bleed and leading/trailing noise. When valid
// word-level timestamps are present, it prefers snapping boundaries inward to word edges
// (trimming leading/trailing silence and short straddling edge words) while always
// enforcing the safe margin and rejecting fragments shorter than MinCleanSpanMs.
func trimCleanSpan(piece interval, words []provider.ASRWord) (interval, bool) {
	if piece.start < 0 {
		piece.start = 0
	}
	safeStart := piece.start + SpanBoundaryMarginMs
	safeEnd := piece.end - SpanBoundaryMarginMs
	if safeEnd-safeStart < MinCleanSpanMs {
		return interval{}, false
	}
	if len(words) == 0 {
		return interval{start: safeStart, end: safeEnd}, true
	}

	hasPieceOverlap := false
	var (
		hasSafeOverlap bool
		overlapStart   int64
		overlapEnd     int64

		hasSnapStart bool
		snapStart    int64

		hasSnapEnd bool
		snapEnd    int64
	)
	for _, w := range words {
		if w.EndMs <= w.StartMs {
			continue
		}
		if w.EndMs > piece.start && w.StartMs < piece.end {
			hasPieceOverlap = true
		}
		if w.EndMs <= safeStart || w.StartMs >= safeEnd {
			continue
		}
		if !hasSafeOverlap {
			hasSafeOverlap = true
			overlapStart = w.StartMs
			overlapEnd = w.EndMs
		} else {
			if w.StartMs < overlapStart {
				overlapStart = w.StartMs
			}
			if w.EndMs > overlapEnd {
				overlapEnd = w.EndMs
			}
		}
		if w.StartMs >= safeStart && (!hasSnapStart || w.StartMs < snapStart) {
			hasSnapStart = true
			snapStart = w.StartMs
		}
		if w.EndMs <= safeEnd && (!hasSnapEnd || w.EndMs > snapEnd) {
			hasSnapEnd = true
			snapEnd = w.EndMs
		}
	}

	if !hasPieceOverlap {
		return interval{start: safeStart, end: safeEnd}, true
	}
	if !hasSafeOverlap {
		return interval{}, false
	}

	clampedStart := max(safeStart, overlapStart)
	clampedEnd := min(safeEnd, overlapEnd)
	if clampedEnd-clampedStart < MinCleanSpanMs {
		return interval{}, false
	}

	start := clampedStart
	if overlapStart < safeStart && hasSnapStart && snapStart-clampedStart <= maxWordBoundarySnapMs {
		start = snapStart
	}
	end := clampedEnd
	if overlapEnd > safeEnd && hasSnapEnd && clampedEnd-snapEnd <= maxWordBoundarySnapMs {
		end = snapEnd
	}
	if end-start >= MinCleanSpanMs {
		return interval{start: start, end: end}, true
	}
	return interval{start: clampedStart, end: clampedEnd}, true
}

func dedupeCleanSpans(clean []CleanSpan) []CleanSpan {
	if len(clean) == 0 {
		return nil
	}
	sorted := slices.Clone(clean)
	slices.SortFunc(sorted, func(a, b CleanSpan) int {
		if c := cmp.Compare(a.SessionStartMs, b.SessionStartMs); c != 0 {
			return c
		}
		// Prefer longer span first when starts match so covered duplicates drop cleanly.
		if c := cmp.Compare(b.SessionEndMs, a.SessionEndMs); c != 0 {
			return c
		}
		if c := cmp.Compare(a.AssetID, b.AssetID); c != 0 {
			return c
		}
		return cmp.Compare(normalizeSegmentChannel(a.Channel), normalizeSegmentChannel(b.Channel))
	})

	out := make([]CleanSpan, 0, len(sorted))
	for _, sp := range sorted {
		if sp.SessionStartMs < 0 {
			sp.SessionStartMs = 0
		}
		if sp.SessionEndMs-sp.SessionStartMs < MinCleanSpanMs {
			continue
		}
		if len(out) == 0 {
			out = append(out, sp)
			continue
		}
		prev := &out[len(out)-1]
		if sp.SessionStartMs >= prev.SessionEndMs {
			out = append(out, sp)
			continue
		}
		if sp.SessionEndMs <= prev.SessionEndMs {
			continue
		}
		if sp.AssetID == prev.AssetID && normalizeSegmentChannel(sp.Channel) == normalizeSegmentChannel(prev.Channel) {
			prev.SessionEndMs = sp.SessionEndMs
			continue
		}
		// Overlapping span on a different asset/channel: trim overlapping prefix instead of
		// extending prev past its own asset bounds.
		sp.SessionStartMs = prev.SessionEndMs
		if sp.SessionEndMs-sp.SessionStartMs >= MinCleanSpanMs {
			out = append(out, sp)
		}
	}
	return out
}

func buildCleanSelection(lbl string, clean []CleanSpan) (CleanSelection, bool) {
	clean = dedupeCleanSpans(clean)
	if len(clean) == 0 {
		return CleanSelection{}, false
	}
	bestSample := clean[0]
	for _, sp := range clean[1:] {
		if (sp.SessionEndMs - sp.SessionStartMs) > (bestSample.SessionEndMs - bestSample.SessionStartMs) {
			bestSample = sp
		}
	}

	ranked := slices.Clone(clean)
	slices.SortFunc(ranked, func(a, b CleanSpan) int {
		da := a.SessionEndMs - a.SessionStartMs
		db := b.SessionEndMs - b.SessionStartMs
		if c := cmp.Compare(db, da); c != 0 {
			return c
		}
		return cmp.Compare(a.SessionStartMs, b.SessionStartMs)
	})

	var (
		selected []CleanSpan
		totalMs  int64
	)
	for _, sp := range ranked {
		if totalMs >= TargetSliceMaxMs {
			break
		}
		dur := sp.SessionEndMs - sp.SessionStartMs
		remain := TargetSliceMaxMs - totalMs
		if dur > remain {
			if remain < MinCleanSpanMs {
				if totalMs >= TargetSliceMinMs {
					break
				}
				continue
			}
			sp.SessionEndMs = sp.SessionStartMs + remain
			dur = remain
		}
		selected = append(selected, sp)
		totalMs += dur
	}
	if len(selected) == 0 {
		return CleanSelection{}, false
	}

	slices.SortFunc(selected, func(a, b CleanSpan) int {
		if c := cmp.Compare(a.SessionStartMs, b.SessionStartMs); c != 0 {
			return c
		}
		return cmp.Compare(a.SessionEndMs, b.SessionEndMs)
	})

	return CleanSelection{
		SpeakerLabel:  lbl,
		Spans:         selected,
		TotalMs:       totalMs,
		SampleStartMs: bestSample.SessionStartMs,
		SampleEndMs:   bestSample.SessionEndMs,
	}, true
}

func intersectIntervals(base interval, allowed []interval) []interval {
	if base.end <= base.start || len(allowed) == 0 {
		return nil
	}
	var out []interval
	for _, al := range allowed {
		if al.end <= base.start {
			continue
		}
		if al.start >= base.end {
			break
		}
		s := max(base.start, al.start)
		e := min(base.end, al.end)
		if e > s {
			out = append(out, interval{start: s, end: e})
		}
	}
	return out
}

func mergeIntervals(ivs []interval) []interval {
	if len(ivs) <= 1 {
		return ivs
	}
	sorted := slices.Clone(ivs)
	slices.SortFunc(sorted, func(a, b interval) int {
		if c := cmp.Compare(a.start, b.start); c != 0 {
			return c
		}
		return cmp.Compare(a.end, b.end)
	})
	merged := make([]interval, 0, len(sorted))
	for _, iv := range sorted {
		if len(merged) == 0 || iv.start > merged[len(merged)-1].end {
			merged = append(merged, iv)
		} else if iv.end > merged[len(merged)-1].end {
			merged[len(merged)-1].end = iv.end
		}
	}
	return merged
}

func subtractIntervals(base interval, cuts []interval) []interval {
	if base.end <= base.start {
		return nil
	}
	if len(cuts) == 0 {
		return []interval{base}
	}
	var out []interval
	cur := base.start
	for _, c := range cuts {
		if c.end <= cur {
			continue
		}
		if c.start >= base.end {
			break
		}
		if c.start > cur {
			out = append(out, interval{start: cur, end: min(c.start, base.end)})
		}
		if c.end > cur {
			cur = c.end
		}
		if cur >= base.end {
			break
		}
	}
	if cur < base.end {
		out = append(out, interval{start: cur, end: base.end})
	}
	return out
}

type FileAudioSpan struct {
	AssetID     string
	AudioPath   string
	ChannelMode string
	FileStartMs int64
	FileEndMs   int64
}

type resolvedAsset struct {
	asset         db.AudioAsset
	audioPath     string
	sessionOffMs  int64
	channelCount  int
	channelProbed bool
}

func ResolveFileSpans(
	ctx context.Context,
	dataDir string,
	sess db.Session,
	assets []db.AudioAsset,
	speakerLabel string,
	cleanSpans []CleanSpan,
) ([]FileAudioSpan, error) {
	if len(cleanSpans) == 0 || len(assets) == 0 {
		return nil, nil
	}

	primaries := make([]*resolvedAsset, 0, len(assets))
	byID := make(map[string]*resolvedAsset, len(assets))
	for _, a := range assets {
		if a.Role != "primary" {
			continue
		}
		audioPath, err := resolveConfinedArchivePath(dataDir, a.StoragePath)
		if err != nil {
			return nil, fmt.Errorf("resolve asset %s audio path: %w", a.ID, err)
		}
		ra := &resolvedAsset{
			asset:        a,
			audioPath:    audioPath,
			sessionOffMs: computeAssetOffsetMs(sess.StartedAt, a.StartedAt),
		}
		primaries = append(primaries, ra)
		byID[a.ID] = ra
	}
	if len(primaries) == 0 {
		return nil, errors.New("session has no primary audio assets")
	}

	pickAsset := func(sp CleanSpan) *resolvedAsset {
		if sp.AssetID != "" {
			if ra, ok := byID[sp.AssetID]; ok {
				return ra
			}
		}
		for _, ra := range primaries {
			if ra.asset.DurationMs > 0 && sp.SessionStartMs >= ra.sessionOffMs && sp.SessionStartMs < ra.sessionOffMs+ra.asset.DurationMs {
				return ra
			}
		}
		for i := len(primaries) - 1; i >= 0; i-- {
			if primaries[i].sessionOffMs <= sp.SessionStartMs {
				return primaries[i]
			}
		}
		return primaries[0]
	}

	var out []FileAudioSpan
	for _, sp := range cleanSpans {
		ra := pickAsset(sp)
		localStart := max(int64(0), sp.SessionStartMs-ra.sessionOffMs)
		localEnd := max(localStart, sp.SessionEndMs-ra.sessionOffMs)
		if localEnd <= localStart {
			continue
		}

		channelMode := ""
		if ra.asset.ChannelLayout == "dual_me_remote" {
			if !ra.channelProbed {
				ra.channelProbed = true
				if probe, err := ingest.ProbeAudio(ctx, ra.audioPath); err == nil && probe.Channels > 0 {
					ra.channelCount = probe.Channels
				} else {
					ra.channelCount = 2
				}
			}
			if ra.channelCount == 2 {
				if speakerLabel == stats.SelfSpeakerLabel || sp.Channel == "left" {
					channelMode = "left"
				} else {
					channelMode = "right"
				}
			}
		}

		if iv, ok := mapEpisodeIntervalToFile(ra.asset.SourceOffsetMs, ra.asset.SourceEndMs, localStart, localEnd); ok {
			out = append(out, FileAudioSpan{
				AssetID:     ra.asset.ID,
				AudioPath:   ra.audioPath,
				ChannelMode: channelMode,
				FileStartMs: iv.start,
				FileEndMs:   iv.end,
			})
		}
	}
	return out, nil
}

func mapEpisodeIntervalToFile(sourceOffsetMs, sourceEndMs, localStart, localEnd int64) (interval, bool) {
	if sourceOffsetMs < 0 {
		sourceOffsetMs = 0
	}
	fs := sourceOffsetMs + localStart
	fe := sourceOffsetMs + localEnd
	if sourceEndMs > sourceOffsetMs {
		fs = max(sourceOffsetMs, min(sourceEndMs, fs))
		fe = max(fs, min(sourceEndMs, fe))
	}
	if fe <= fs {
		return interval{}, false
	}
	return interval{start: fs, end: fe}, true
}

func ExtractSpeakerSlices(
	ctx context.Context,
	ffmpegBin string,
	dataDir string,
	sess db.Session,
	assets []db.AudioAsset,
	segments []db.TranscriptSegment,
	targetLabels []string,
	outDir string,
) ([]PreparedSlice, error) {
	ffmpegBin = cmp.Or(strings.TrimSpace(ffmpegBin), "ffmpeg")
	selections := SelectCleanSpans(segments, targetLabels)
	if len(selections) == 0 {
		return nil, nil
	}

	labels := make([]string, 0, len(selections))
	for lbl := range selections {
		labels = append(labels, lbl)
	}
	slices.Sort(labels)

	var prepared []PreparedSlice
	for idx, lbl := range labels {
		sel := selections[lbl]
		fileSpans, err := ResolveFileSpans(ctx, dataDir, sess, assets, lbl, sel.Spans)
		if err != nil {
			return nil, fmt.Errorf("resolve audio spans for speaker %q: %w", lbl, err)
		}
		if len(fileSpans) == 0 {
			continue
		}
		var (
			totalFileMs int64
			allLeft     = true
		)
		for _, fs := range fileSpans {
			totalFileMs += fs.FileEndMs - fs.FileStartMs
			if fs.ChannelMode != "left" {
				allLeft = false
			}
		}
		if totalFileMs < MinUsableSpeechMs {
			continue
		}

		outPath := filepath.Join(outDir, fmt.Sprintf("speaker_%03d.wav", idx))
		if err := renderFileSpansWAV(ctx, ffmpegBin, fileSpans, outPath); err != nil {
			return nil, fmt.Errorf("render voiceprint slice for speaker %q: %w", lbl, err)
		}
		prepared = append(prepared, PreparedSlice{
			SpeakerLabel:  lbl,
			AudioPath:     outPath,
			SourceType:    sess.SourceType,
			SelectedMs:    totalFileMs,
			SampleStartMs: sel.SampleStartMs,
			SampleEndMs:   sel.SampleEndMs,
			IsLeftTrack:   allLeft,
		})
	}
	return prepared, nil
}

func ExtractAlignedSpeakerSlice(
	ctx context.Context,
	ffmpegBin string,
	dataDir string,
	sess db.Session,
	assets []db.AudioAsset,
	segments []db.TranscriptSegment,
	targetLabel string,
	aligned []dedup.AlignedSegmentPair,
	outDir string,
) (PreparedSlice, bool, error) {
	ffmpegBin = cmp.Or(strings.TrimSpace(ffmpegBin), "ffmpeg")
	sel, ok := SelectCleanSpansForAligned(segments, targetLabel, aligned)
	if !ok {
		return PreparedSlice{}, false, nil
	}

	fileSpans, err := ResolveFileSpans(ctx, dataDir, sess, assets, sel.SpeakerLabel, sel.Spans)
	if err != nil {
		return PreparedSlice{}, false, fmt.Errorf("resolve aligned audio spans for speaker %q: %w", sel.SpeakerLabel, err)
	}
	if len(fileSpans) == 0 {
		return PreparedSlice{}, false, nil
	}
	var (
		totalFileMs int64
		allLeft     = true
	)
	for _, fs := range fileSpans {
		totalFileMs += fs.FileEndMs - fs.FileStartMs
		if fs.ChannelMode != "left" {
			allLeft = false
		}
	}
	if totalFileMs < MinUsableSpeechMs {
		return PreparedSlice{}, false, nil
	}

	outPath := filepath.Join(outDir, "speaker_aligned_self.wav")
	if err := renderFileSpansWAV(ctx, ffmpegBin, fileSpans, outPath); err != nil {
		return PreparedSlice{}, false, fmt.Errorf("render aligned voiceprint slice for speaker %q: %w", sel.SpeakerLabel, err)
	}
	return PreparedSlice{
		SpeakerLabel:  sel.SpeakerLabel,
		AudioPath:     outPath,
		SourceType:    sess.SourceType,
		SelectedMs:    totalFileMs,
		SampleStartMs: sel.SampleStartMs,
		SampleEndMs:   sel.SampleEndMs,
		IsLeftTrack:   allLeft,
	}, true, nil
}

// ExtractPreviewClipWAV renders a single short representative audio preview clip
// (with dual-track channel isolation and source offsets applied) into a 16kHz mono WAV file.
func ExtractPreviewClipWAV(
	ctx context.Context,
	ffmpegBin string,
	dataDir string,
	sess db.Session,
	assets []db.AudioAsset,
	speakerLabel string,
	channel string,
	startMs int64,
	endMs int64,
	outPath string,
) error {
	if endMs <= startMs {
		return errors.New("preview clip requires end_ms > start_ms")
	}
	ffmpegBin = cmp.Or(strings.TrimSpace(ffmpegBin), "ffmpeg")
	spans, err := ResolveFileSpans(ctx, dataDir, sess, assets, speakerLabel, []CleanSpan{{
		Channel:        channel,
		SessionStartMs: startMs,
		SessionEndMs:   endMs,
	}})
	if err != nil {
		return err
	}
	if len(spans) == 0 {
		return errors.New("no resolvable audio span for preview clip")
	}
	return renderFileSpansWAV(ctx, ffmpegBin, spans, outPath)
}

func renderFileSpansWAV(ctx context.Context, ffmpegBin string, spans []FileAudioSpan, outPath string) error {
	if len(spans) == 0 {
		return errors.New("no file spans to render")
	}

	sameSource := true
	firstPath := spans[0].AudioPath
	firstChannel := spans[0].ChannelMode
	for _, sp := range spans[1:] {
		if sp.AudioPath != firstPath || sp.ChannelMode != firstChannel {
			sameSource = false
			break
		}
	}

	if sameSource && len(spans) <= 32 {
		if err := renderSingleFileSpans(ctx, ffmpegBin, firstPath, firstChannel, spans, outPath); err != nil {
			return err
		}
	} else {
		partDir, err := os.MkdirTemp(filepath.Dir(outPath), "heard-vp-parts-*")
		if err != nil {
			return fmt.Errorf("create voiceprint slice part dir: %w", err)
		}
		defer os.RemoveAll(partDir)

		var concatBuf strings.Builder
		for i, sp := range spans {
			partPath := filepath.Join(partDir, fmt.Sprintf("part_%04d.wav", i))
			if err := renderSingleFileSpans(ctx, ffmpegBin, sp.AudioPath, sp.ChannelMode, []FileAudioSpan{sp}, partPath); err != nil {
				return err
			}
			fmt.Fprintf(&concatBuf, "file '%s'\n", strings.ReplaceAll(partPath, "'", `'\''`))
		}
		listPath := filepath.Join(partDir, "concat.txt")
		if err := os.WriteFile(listPath, []byte(concatBuf.String()), 0o600); err != nil {
			return fmt.Errorf("write voiceprint concat list: %w", err)
		}
		args := []string{
			"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
			"-f", "concat", "-safe", "0", "-i", listPath,
			"-c", "copy", outPath,
		}
		if err := runFFmpegSlice(ctx, ffmpegBin, args); err != nil {
			return err
		}
	}

	info, err := os.Stat(outPath)
	if err != nil || info.Size() <= 44 {
		return fmt.Errorf("ffmpeg produced invalid voiceprint slice %s", filepath.Base(outPath))
	}
	return nil
}

func renderSingleFileSpans(ctx context.Context, ffmpegBin, audioPath, channelMode string, spans []FileAudioSpan, outPath string) error {
	minStart := spans[0].FileStartMs
	maxEnd := spans[0].FileEndMs
	for _, sp := range spans[1:] {
		if sp.FileStartMs < minStart {
			minStart = sp.FileStartMs
		}
		if sp.FileEndMs > maxEnd {
			maxEnd = sp.FileEndMs
		}
	}
	windowDur := maxEnd - minStart
	if windowDur <= 0 {
		return errors.New("invalid non-positive audio span window")
	}

	args := []string{
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
	}
	if minStart > 0 {
		args = append(args, "-ss", formatSeconds(minStart))
	}
	args = append(args, "-t", formatSeconds(windowDur), "-i", audioPath, "-vn")

	channelFilter := ""
	switch channelMode {
	case "left":
		channelFilter = "pan=mono|c0=c0"
	case "right":
		channelFilter = "pan=mono|c0=c1"
	}

	if len(spans) == 1 {
		if channelFilter != "" {
			args = append(args, "-af", channelFilter)
		}
		args = append(args, "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", outPath)
		return runFFmpegSlice(ctx, ffmpegBin, args)
	}

	var filter, labels strings.Builder
	for i, sp := range spans {
		chain := fmt.Sprintf("[0:a]atrim=start=%s:end=%s,asetpts=PTS-STARTPTS",
			formatSeconds(sp.FileStartMs-minStart),
			formatSeconds(sp.FileEndMs-minStart),
		)
		if channelFilter != "" {
			chain += "," + channelFilter
		}
		fmt.Fprintf(&filter, "%s[s%d];", chain, i)
		fmt.Fprintf(&labels, "[s%d]", i)
	}
	fmt.Fprintf(&filter, "%sconcat=n=%d:v=0:a=1[out]", labels.String(), len(spans))
	args = append(args, "-filter_complex", filter.String(), "-map", "[out]", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", outPath)
	return runFFmpegSlice(ctx, ffmpegBin, args)
}

func runFFmpegSlice(ctx context.Context, ffmpegBin string, args []string) error {
	cmd := exec.CommandContext(ctx, ffmpegBin, args...)
	var stderr limitedBuffer
	stderr.limit = maxVoiceprintStderrBytes
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("ffmpeg voiceprint slice failed: %w: %s", err, msg)
		}
		return fmt.Errorf("ffmpeg voiceprint slice failed: %w", err)
	}
	return nil
}

func formatSeconds(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	return strconv.FormatFloat(float64(ms)/1000.0, 'f', 3, 64)
}

func computeAssetOffsetMs(sessionStartedAt, assetStartedAt string) int64 {
	sessStart, err1 := time.Parse(time.RFC3339Nano, strings.TrimSpace(sessionStartedAt))
	assetStart, err2 := time.Parse(time.RFC3339Nano, strings.TrimSpace(assetStartedAt))
	if err1 != nil || err2 != nil {
		return 0
	}
	return max(int64(0), assetStart.Sub(sessStart).Milliseconds())
}

func resolveConfinedArchivePath(dataDir, storagePath string) (string, error) {
	if strings.TrimSpace(dataDir) == "" {
		return "", errors.New("data directory is empty")
	}
	if strings.TrimSpace(storagePath) == "" {
		return "", errors.New("audio storage_path is empty")
	}
	if strings.ContainsRune(storagePath, '\x00') || strings.Contains(storagePath, "\\") {
		return "", fmt.Errorf("invalid audio storage_path %q", storagePath)
	}
	if strings.HasPrefix(storagePath, "/") || filepath.IsAbs(storagePath) {
		return "", fmt.Errorf("audio storage_path must be relative: %q", storagePath)
	}
	if slices.Contains(strings.Split(storagePath, "/"), "..") {
		return "", fmt.Errorf("audio storage_path must not contain '..': %q", storagePath)
	}
	cleanRel := path.Clean(storagePath)
	subRel, ok := strings.CutPrefix(cleanRel, "archive/")
	if !ok || subRel == "" || subRel == "." || subRel == ".." || strings.HasPrefix(subRel, "../") {
		return "", fmt.Errorf("audio storage_path must reside under archive/: %q", storagePath)
	}
	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return "", fmt.Errorf("resolve data_dir: %w", err)
	}
	absArchiveDir := filepath.Join(absDataDir, "archive")
	root, err := os.OpenRoot(absArchiveDir)
	if err != nil {
		return "", fmt.Errorf("open archive root: %w", err)
	}
	defer root.Close()

	info, err := root.Lstat(subRel)
	if err != nil {
		return "", fmt.Errorf("stat archived audio %q: %w", cleanRel, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() <= 0 {
		return "", fmt.Errorf("archived audio %q is invalid", cleanRel)
	}
	return filepath.Join(absArchiveDir, filepath.FromSlash(subRel)), nil
}
