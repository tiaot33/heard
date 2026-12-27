package db

import (
	"strings"
	"unicode"
)

const (
	// ponytail: cap per-clause LCS rune count so diff extraction stays sub-millisecond
	// and never allocates large DP tables on long summary paragraphs.
	maxHotwordDiffClauseRunes = 180
)

// ExtractHotwordCandidatesFromPairs trims redundant shared context from sparse edit pairs
// and keeps only clean domain-term replacement candidates (2-16 runes, no stopwords/punctuation/numbers).
func ExtractHotwordCandidatesFromPairs(pairs []CorrectionGlossaryHit) []CorrectionGlossaryHit {
	if len(pairs) == 0 {
		return nil
	}
	type pairKey struct {
		from string
		to   string
	}
	agg := make(map[pairKey]int, len(pairs))
	order := make([]pairKey, 0, len(pairs))

	for _, p := range pairs {
		from, to := trimSharedContext(strings.TrimSpace(p.From), strings.TrimSpace(p.To))
		if !IsHotwordSuggestionCandidate(from, to) {
			continue
		}
		k := pairKey{from: from, to: to}
		if _, exists := agg[k]; !exists {
			order = append(order, k)
		}
		agg[k] += max(1, p.Occurrences)
	}
	if len(order) == 0 {
		return nil
	}
	out := make([]CorrectionGlossaryHit, 0, len(order))
	for _, k := range order {
		out = append(out, CorrectionGlossaryHit{
			From:        k.from,
			To:          k.to,
			Occurrences: agg[k],
		})
	}
	return out
}

// ExtractHotwordCandidatesFromDiff compares before and after text (from manual transcript
// review or approved title/summary edits) and extracts short, clean replacement pairs while
// filtering out whole-sentence rewrites, punctuation-only fixes, numbers, and stopwords.
func ExtractHotwordCandidatesFromDiff(before, after string) []CorrectionGlossaryHit {
	before = strings.TrimSpace(before)
	after = strings.TrimSpace(after)
	if before == "" || after == "" || before == after {
		return nil
	}

	bClauses := splitDiffClauses(before)
	aClauses := splitDiffClauses(after)

	var rawPairs []CorrectionGlossaryHit
	if len(bClauses) == len(aClauses) && len(bClauses) > 1 {
		for i := range bClauses {
			if bClauses[i] == aClauses[i] {
				continue
			}
			rawPairs = append(rawPairs, extractClauseDiffPairs(bClauses[i], aClauses[i])...)
		}
	} else {
		rawPairs = extractClauseDiffPairs(before, after)
	}
	return ExtractHotwordCandidatesFromPairs(rawPairs)
}

func splitDiffClauses(s string) []string {
	var (
		clauses []string
		cur     strings.Builder
	)
	for _, r := range s {
		cur.WriteRune(r)
		switch r {
		case '。', '！', '？', '；', '\n', '!', '?', ';':
			if part := strings.TrimSpace(cur.String()); part != "" {
				clauses = append(clauses, part)
			}
			cur.Reset()
		}
	}
	if part := strings.TrimSpace(cur.String()); part != "" {
		clauses = append(clauses, part)
	}
	return clauses
}

func extractClauseDiffPairs(before, after string) []CorrectionGlossaryHit {
	rb := []rune(strings.TrimSpace(before))
	ra := []rune(strings.TrimSpace(after))
	if len(rb) == 0 || len(ra) == 0 {
		return nil
	}

	pref := 0
	for pref < len(rb) && pref < len(ra) && rb[pref] == ra[pref] {
		pref++
	}
	suff := 0
	for suff < len(rb)-pref && suff < len(ra)-pref && rb[len(rb)-1-suff] == ra[len(ra)-1-suff] {
		suff++
	}
	if pref+suff == len(rb) && pref+suff == len(ra) {
		return nil
	}

	subB := rb[pref : len(rb)-suff]
	subA := ra[pref : len(ra)-suff]
	if len(subB) == 0 || len(subA) == 0 {
		return nil
	}

	maxClauseLen := max(len(rb), len(ra))
	if maxClauseLen > MaxHotwordSuggestionRunes && len(subB) > maxHotwordDiffClauseRunes {
		return nil
	}
	if len(subB) > maxHotwordDiffClauseRunes || len(subA) > maxHotwordDiffClauseRunes {
		from, to := expandASCIIBoundaries(rb, ra, pref, len(rb)-suff, pref, len(ra)-suff)
		return []CorrectionGlossaryHit{{From: from, To: to, Occurrences: 1}}
	}

	// Rune-level LCS on the changed span to split multi-term edits in one sentence
	// (e.g. "太瑞和欧神贝斯" -> "Tauri和OceanBase").
	m, n := len(subB), len(subA)
	dp := make([]int, (m+1)*(n+1))
	stride := n + 1
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if subB[i] == subA[j] {
				dp[i*stride+j] = dp[(i+1)*stride+(j+1)] + 1
			} else if dp[(i+1)*stride+j] >= dp[i*stride+(j+1)] {
				dp[i*stride+j] = dp[(i+1)*stride+j]
			} else {
				dp[i*stride+j] = dp[i*stride+(j+1)]
			}
		}
	}

	// Guard against whole-sentence rewrites: if > 55% of a long clause changed, discard.
	matchedRunes := pref + suff + dp[0]
	if maxClauseLen > MaxHotwordSuggestionRunes && float64(maxClauseLen-matchedRunes)/float64(maxClauseLen) > 0.55 {
		return nil
	}

	type hunk struct {
		bStart, bEnd int
		aStart, aEnd int
	}
	var hunks []hunk
	i, j := 0, 0
	for i < m || j < n {
		if i < m && j < n && subB[i] == subA[j] {
			i++
			j++
			continue
		}
		bs, as := i, j
		for i < m || j < n {
			if i < m && j < n && subB[i] == subA[j] {
				break
			}
			if i < m && (j == n || dp[(i+1)*stride+j] >= dp[i*stride+(j+1)]) {
				i++
			} else if j < n {
				j++
			}
		}
		if i > bs && j > as {
			hunks = append(hunks, hunk{
				bStart: pref + bs,
				bEnd:   pref + i,
				aStart: pref + as,
				aEnd:   pref + j,
			})
		}
	}

	if len(hunks) == 0 {
		return nil
	}

	out := make([]CorrectionGlossaryHit, 0, len(hunks))
	for _, h := range hunks {
		from, to := expandASCIIBoundaries(rb, ra, h.bStart, h.bEnd, h.aStart, h.aEnd)
		from = strings.TrimSpace(from)
		to = strings.TrimSpace(to)
		if from != "" && to != "" && from != to {
			out = append(out, CorrectionGlossaryHit{From: from, To: to, Occurrences: 1})
		}
	}
	return out
}

func trimSharedContext(from, to string) (string, string) {
	rb := []rune(from)
	ra := []rune(to)
	if len(rb) == 0 || len(ra) == 0 {
		return from, to
	}
	pref := 0
	for pref < len(rb) && pref < len(ra) && rb[pref] == ra[pref] {
		pref++
	}
	suff := 0
	for suff < len(rb)-pref && suff < len(ra)-pref && rb[len(rb)-1-suff] == ra[len(ra)-1-suff] {
		suff++
	}
	if pref == 0 && suff == 0 {
		return from, to
	}
	if pref+suff >= len(rb) || pref+suff >= len(ra) {
		return from, to
	}
	expandedFrom, expandedTo := expandASCIIBoundaries(rb, ra, pref, len(rb)-suff, pref, len(ra)-suff)
	trimmedFrom := strings.TrimSpace(expandedFrom)
	trimmedTo := strings.TrimSpace(expandedTo)
	// Preserve original short term when trimming would reduce a valid proper noun below 2 runes
	// (e.g. "飞书秒记" -> "飞书妙记" should stay "飞书秒记" -> "飞书妙记", not "秒" -> "妙").
	if len([]rune(trimmedTo)) < MinHotwordSuggestionRunes && IsHotwordSuggestionCandidate(from, to) {
		return from, to
	}
	return trimmedFrom, trimmedTo
}

func expandASCIIBoundaries(rb, ra []rune, bStart, bEnd, aStart, aEnd int) (string, string) {
	for bStart > 0 && aStart > 0 && isASCIIWordRune(rb[bStart-1]) && isASCIIWordRune(ra[aStart-1]) && rb[bStart-1] == ra[aStart-1] {
		bStart--
		aStart--
	}
	for bEnd < len(rb) && aEnd < len(ra) && isASCIIWordRune(rb[bEnd]) && isASCIIWordRune(ra[aEnd]) && rb[bEnd] == ra[aEnd] {
		bEnd++
		aEnd++
	}
	for bStart > 0 && isASCIIWordRune(rb[bStart-1]) && bStart < len(rb) && isASCIIWordRune(rb[bStart]) {
		bStart--
	}
	for bEnd < len(rb) && isASCIIWordRune(rb[bEnd]) && bEnd > 0 && isASCIIWordRune(rb[bEnd-1]) {
		bEnd++
	}
	for aStart > 0 && isASCIIWordRune(ra[aStart-1]) && aStart < len(ra) && isASCIIWordRune(ra[aStart]) {
		aStart--
	}
	for aEnd < len(ra) && isASCIIWordRune(ra[aEnd]) && aEnd > 0 && isASCIIWordRune(ra[aEnd-1]) {
		aEnd++
	}
	return string(rb[bStart:bEnd]), string(ra[aStart:aEnd])
}

func isASCIIWordRune(r rune) bool {
	return r <= 0x7F && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.')
}
