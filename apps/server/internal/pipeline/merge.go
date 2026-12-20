package pipeline

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/dedup"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/stats"
)

const (
	ChannelLeft  = "left"
	ChannelRight = "right"
	ChannelMixed = "mixed"
)

func MergeDualTrackSegments(sessionID string, left, right []provider.ASRSegment, createdAt string) []db.TranscriptSegment {
	merged, _ := MergeDualTrackSegmentsWithEchoDedup(sessionID, left, right, createdAt)
	return merged
}

func MergeDualTrackSegmentsWithEchoDedup(sessionID string, left, right []provider.ASRSegment, createdAt string) ([]db.TranscriptSegment, dedup.EchoAnalysis) {
	var (
		leftDedup  = make([]dedup.Segment, 0, len(left))
		rightDedup = make([]dedup.Segment, 0, len(right))
		leftOrig   = make([]int, 0, len(left))
	)
	for i, seg := range left {
		text := strings.TrimSpace(seg.Text)
		if text == "" {
			continue
		}
		startMs := max(int64(0), seg.StartMs)
		endMs := max(startMs, seg.EndMs)
		leftDedup = append(leftDedup, dedup.Segment{
			ID:           int64(i + 1),
			SpeakerLabel: stats.SelfSpeakerLabel,
			Channel:      ChannelLeft,
			StartMs:      startMs,
			EndMs:        endMs,
			Text:         text,
		})
		leftOrig = append(leftOrig, i)
	}
	remoteNorm := normalizeSpeakerLabels(right)
	for i, seg := range right {
		text := strings.TrimSpace(seg.Text)
		if text == "" {
			continue
		}
		startMs := max(int64(0), seg.StartMs)
		endMs := max(startMs, seg.EndMs)
		rightDedup = append(rightDedup, dedup.Segment{
			ID:           int64(i + 1),
			SpeakerLabel: remoteNorm[i],
			Channel:      ChannelRight,
			StartMs:      startMs,
			EndMs:        endMs,
			Text:         text,
		})
	}

	echoRes := dedup.AnalyzeDualTrackEcho(leftDedup, rightDedup, dedup.DefaultEchoOptions())
	removedOrig := make(map[int]bool, len(echoRes.RemovedLeftIndices))
	for _, idx := range echoRes.RemovedLeftIndices {
		if idx >= 0 && idx < len(leftOrig) {
			removedOrig[leftOrig[idx]] = true
		}
	}

	merged := make([]db.TranscriptSegment, 0, len(left)+len(right)-len(removedOrig))

	for i, seg := range left {
		if removedOrig[i] {
			continue
		}
		text := strings.TrimSpace(seg.Text)
		if text == "" {
			continue
		}
		startMs := max(int64(0), seg.StartMs)
		endMs := max(startMs, seg.EndMs)
		merged = append(merged, db.TranscriptSegment{
			SessionID:    sessionID,
			SpeakerLabel: stats.SelfSpeakerLabel,
			Channel:      ChannelLeft,
			StartMs:      startMs,
			EndMs:        endMs,
			Text:         text,
			Confidence:   seg.Confidence,
			CreatedAt:    createdAt,
		})
	}

	for i, seg := range right {
		text := strings.TrimSpace(seg.Text)
		if text == "" {
			continue
		}
		startMs := max(int64(0), seg.StartMs)
		endMs := max(startMs, seg.EndMs)
		merged = append(merged, db.TranscriptSegment{
			SessionID:    sessionID,
			SpeakerLabel: remoteNorm[i],
			Channel:      ChannelRight,
			StartMs:      startMs,
			EndMs:        endMs,
			Text:         text,
			Confidence:   seg.Confidence,
			CreatedAt:    createdAt,
		})
	}

	slices.SortStableFunc(merged, func(a, b db.TranscriptSegment) int {
		if c := cmp.Compare(a.StartMs, b.StartMs); c != 0 {
			return c
		}
		if c := cmp.Compare(a.EndMs, b.EndMs); c != 0 {
			return c
		}
		return cmp.Compare(a.Channel, b.Channel)
	})

	for i := range merged {
		merged[i].Seq = i
	}
	return merged, echoRes
}

func NormalizeMixedSegments(sessionID string, segs []provider.ASRSegment, createdAt string) []db.TranscriptSegment {
	norm := normalizeSpeakerLabels(segs)
	out := make([]db.TranscriptSegment, 0, len(segs))

	for i, seg := range segs {
		text := strings.TrimSpace(seg.Text)
		if text == "" {
			continue
		}
		startMs := max(int64(0), seg.StartMs)
		endMs := max(startMs, seg.EndMs)
		out = append(out, db.TranscriptSegment{
			SessionID:    sessionID,
			SpeakerLabel: norm[i],
			Channel:      ChannelMixed,
			StartMs:      startMs,
			EndMs:        endMs,
			Text:         text,
			Confidence:   seg.Confidence,
			CreatedAt:    createdAt,
		})
	}

	slices.SortStableFunc(out, func(a, b db.TranscriptSegment) int {
		if c := cmp.Compare(a.StartMs, b.StartMs); c != 0 {
			return c
		}
		return cmp.Compare(a.EndMs, b.EndMs)
	})

	for i := range out {
		out[i].Seq = i
	}
	return out
}

func normalizeSpeakerLabels(segs []provider.ASRSegment) []string {
	used := make(map[string]bool)
	for _, seg := range segs {
		raw := strings.TrimSpace(seg.Speaker)
		if isCanonicalSpeakerLabel(raw) {
			used[raw] = true
		}
	}

	assigned := make(map[string]string)
	nextIdx := 0
	alloc := func() string {
		for {
			cand := fmt.Sprintf("spk_%d", nextIdx)
			nextIdx++
			if !used[cand] {
				used[cand] = true
				return cand
			}
		}
	}

	out := make([]string, len(segs))
	for i, seg := range segs {
		raw := strings.TrimSpace(seg.Speaker)
		if isCanonicalSpeakerLabel(raw) {
			out[i] = raw
			continue
		}
		if mapped, ok := assigned[raw]; ok {
			out[i] = mapped
			continue
		}
		label := alloc()
		assigned[raw] = label
		out[i] = label
	}
	return out
}

func isCanonicalSpeakerLabel(s string) bool {
	rest, ok := strings.CutPrefix(s, "spk_")
	if !ok || rest == "" {
		return false
	}
	n, err := strconv.Atoi(rest)
	return err == nil && n >= 0 && strconv.Itoa(n) == rest
}
