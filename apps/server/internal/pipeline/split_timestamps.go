package pipeline

import (
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/transcriptsplit"
)

// SplitPartInput describes a single target sub-segment when splitting a raw
// transcript segment into K >= 2 sub-segments.
type SplitPartInput = transcriptsplit.SplitPartInput

// SplitPartTiming holds the computed timestamp bounds and optional word-level
// alignment subset for a single split sub-segment.
type SplitPartTiming = transcriptsplit.SplitPartTiming

// SplitSegmentTimestamps splits raw's time interval [raw.StartMs, raw.EndMs]
// across K = len(parts) sub-segments.
func SplitSegmentTimestamps(raw db.TranscriptSegment, parts []SplitPartInput) ([]SplitPartTiming, error) {
	return transcriptsplit.SplitSegmentTimestamps(raw, parts)
}

func effectiveRuneCount(s string) int {
	return transcriptsplit.EffectiveRuneCount(s)
}

func normalizeForAlignmentRunes(s string) []rune {
	return transcriptsplit.NormalizeForAlignmentRunes(s)
}
