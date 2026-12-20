package dedup

import (
	"cmp"
	"slices"
	"strings"
)

// CrossSourceCandidate describes a non-dual session participating in
// cross-source deduplication (e.g. Plaud + Anker, or manual import + pullsync).
type CrossSourceCandidate struct {
	Input            SessionInput
	DurationMs       int64
	TimestampTrusted bool
	SpeakerCount     int
	EffectiveChars   int
}

// ComputeEffectiveChars returns the total normalized effective unit weight for
// a session's transcript segments, matching the weight metric used by Analyze.
func ComputeEffectiveChars(segs []Segment) int {
	total := 0
	for _, seg := range segs {
		for _, u := range tokenizeUnits(seg.Text) {
			total += unitWeight(u)
		}
	}
	return total
}

// CountDistinctSpeakers counts distinct non-empty speaker labels across segments.
func CountDistinctSpeakers(segs []Segment) int {
	seen := make(map[string]struct{}, 4)
	for _, seg := range segs {
		lbl := strings.TrimSpace(seg.SpeakerLabel)
		if lbl != "" {
			seen[lbl] = struct{}{}
		}
	}
	return len(seen)
}

// CompareCrossSourcePrimary returns < 0 when a should be elected primary over b,
// > 0 when b should be elected primary over a, and 0 when identical.
// Priority order (deterministic & order-independent):
//  1. Trusted timestamp over untrusted timestamp
//  2. Higher effective transcript richness (EffectiveChars)
//  3. Longer audio duration (DurationMs)
//  4. More distinct speakers (SpeakerCount)
//  5. Deterministic tie-break by SessionID ascending
func CompareCrossSourcePrimary(a, b CrossSourceCandidate) int {
	if a.TimestampTrusted != b.TimestampTrusted {
		if a.TimestampTrusted {
			return -1
		}
		return 1
	}
	if c := cmp.Compare(b.EffectiveChars, a.EffectiveChars); c != 0 {
		return c
	}
	if c := cmp.Compare(b.DurationMs, a.DurationMs); c != 0 {
		return c
	}
	if c := cmp.Compare(b.SpeakerCount, a.SpeakerCount); c != 0 {
		return c
	}
	return cmp.Compare(a.Input.SessionID, b.Input.SessionID)
}

// ResolveNonDualDuplicates deterministically elects primary sessions among a set of
// overlapping non-dual candidates and returns a map of duplicateSessionID -> primarySessionID.
//
// Candidates are sorted by CompareCrossSourcePrimary descending (highest quality first).
// Each candidate is evaluated against already-elected higher-priority primaries via Analyze;
// if covered, it is folded into the winning primary, guaranteeing:
//   - No cycles or transitive folding chains (every target is a primary)
//   - Order-independent convergence regardless of ingestion/completion order
//   - Superset recordings naturally beat subset recordings
func ResolveNonDualDuplicates(candidates []CrossSourceCandidate, opts Options) map[string]string {
	opts = normalizeOptions(opts)
	if len(candidates) < 2 {
		return nil
	}

	sorted := make([]CrossSourceCandidate, 0, len(candidates))
	for _, c := range candidates {
		if c.Input.SessionID == "" || c.Input.StartedAt.IsZero() || len(c.Input.Segments) == 0 {
			continue
		}
		if c.EffectiveChars <= 0 {
			c.EffectiveChars = ComputeEffectiveChars(c.Input.Segments)
		}
		if c.SpeakerCount <= 0 {
			c.SpeakerCount = CountDistinctSpeakers(c.Input.Segments)
		}
		if c.DurationMs <= 0 && c.Input.EndedAt.After(c.Input.StartedAt) {
			c.DurationMs = c.Input.EndedAt.Sub(c.Input.StartedAt).Milliseconds()
		}
		sorted = append(sorted, c)
	}
	if len(sorted) < 2 {
		return nil
	}

	slices.SortFunc(sorted, CompareCrossSourcePrimary)

	var (
		primaries []SessionInput
		folded    = make(map[string]string)
	)
	for _, cand := range sorted {
		if len(primaries) > 0 {
			res := Analyze(cand.Input, primaries, opts)
			if res.IsDuplicate && res.PrimaryDualSessionID != "" {
				folded[cand.Input.SessionID] = res.PrimaryDualSessionID
				continue
			}
		}
		primaries = append(primaries, cand.Input)
	}
	if len(folded) == 0 {
		return nil
	}
	return folded
}
