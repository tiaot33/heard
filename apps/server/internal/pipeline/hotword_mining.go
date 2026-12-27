package pipeline

import "github.com/tiaot33/heard/apps/server/internal/db"

// ExtractHotwordCandidatesFromPairs filters and trims pipeline correction replacement pairs
// into clean domain-term hotword suggestions.
func ExtractHotwordCandidatesFromPairs(pairs []db.CorrectionGlossaryHit) []db.CorrectionGlossaryHit {
	return db.ExtractHotwordCandidatesFromPairs(pairs)
}

// ExtractHotwordCandidatesFromDiff extracts clean domain-term replacement pairs from before/after text.
func ExtractHotwordCandidatesFromDiff(before, after string) []db.CorrectionGlossaryHit {
	return db.ExtractHotwordCandidatesFromDiff(before, after)
}
